package filesystem

import (
	"archive/tar"
	"context"
	"fmt"
	"io"
	iofs "io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"errors"
	"github.com/klauspost/pgzip"

	"github.com/pterodactyl/wings/config"
	"github.com/pterodactyl/wings/internal/progress"
	"github.com/pterodactyl/wings/system"
)

const memory = 4 * 1024

var pool = sync.Pool{
	New: func() any {
		b := make([]byte, memory)
		return &b
	},
}

// TarProgress wraps a tar.Writer with optional progress tracking.
type TarProgress struct {
	*tar.Writer
	p *progress.Progress
}

// NewTarProgress returns a TarProgress writing through p when non-nil.
func NewTarProgress(w *tar.Writer, p *progress.Progress) *TarProgress {
	if p != nil {
		p.Writer = w
	}
	return &TarProgress{
		Writer: w,
		p:      p,
	}
}

// Write implements io.Writer.
func (p *TarProgress) Write(v []byte) (int, error) {
	if p.p == nil {
		return p.Writer.Write(v)
	}
	return p.p.Write(v)
}

type Archive struct {
	// Filesystem to create the archive with.
	Filesystem *Filesystem

	// Ignore is a gitignore string (most likely read from a file) of files to ignore
	// from the archive.
	Ignore string

	// BaseDirectory is the directory inside the filesystem to archive.
	BaseDirectory string

	// Files specifies the files to archive; this takes priority over Ignore.
	Files []string

	// SkipDenylisted leaves files that match the server's file denylist out of
	// the archive.
	SkipDenylisted bool

	// Progress wraps the writer of the archive to pass through the progress tracker.
	Progress *progress.Progress

	w *TarProgress
}

// Create creates an archive at dst with all the files defined in the
// included Files array.
//
// THIS IS UNSAFE TO USE IF `dst` IS PROVIDED BY A USER! ONLY USE THIS WITH
// CONTROLLED PATHS!
func (a *Archive) Create(ctx context.Context, dst string) error {
	// Using os.OpenFile here is expected, as long as `dst` is not a user
	// provided path.
	f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600) //nolint:gosec // dst is never user provided, see above
	if err != nil {
		return err
	}
	defer f.Close()

	// Select a writer based off of the WriteLimit configuration option. If there is no
	// write limit, use the file as the writer.
	var writer io.Writer = f
	if writeLimit := int64(config.Get().System.Backups.WriteLimit * 1024 * 1024); writeLimit > 0 {
		writer = system.NewRateLimitWriter(ctx, f, writeLimit)
	}

	if err := a.Stream(ctx, writer); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

type walkFunc func(root *os.Root, fullPath, relative string, d iofs.DirEntry) error

// Stream streams the creation of the archive to the given writer.
func (a *Archive) Stream(ctx context.Context, w io.Writer) error {
	if a.Filesystem == nil {
		return errors.New("filesystem: archive.Filesystem is unset")
	}

	a.BaseDirectory = strings.TrimPrefix(a.BaseDirectory, "/")
	baseDir, err := cleanRelative(a.BaseDirectory)
	if err != nil {
		return err
	}

	if filesLen := len(a.Files); filesLen > 0 {
		files := make([]string, filesLen)
		for i, f := range a.Files {
			if !strings.HasPrefix(f, a.Filesystem.Path()) {
				files[i] = f
				continue
			}
			files[i] = strings.TrimPrefix(strings.TrimPrefix(f, a.Filesystem.Path()), "/")
		}
		a.Files = files
	}

	// Compile ignore patterns before writing anything so an invalid list does
	// not leave an empty archive behind.
	var callback walkFunc
	if len(a.Files) == 0 && len(a.Ignore) > 0 {
		i, err := compileIgnore(a.Ignore)
		if err != nil {
			return fmt.Errorf("filesystem: unable to compile archive ignore patterns: %w", err)
		}
		budget := newIgnoreMatchBudget(ignorePatternCount(a.Ignore))
		callback = a.callback(baseDir, func(_ *os.Root, _, relative string, _ iofs.DirEntry) error {
			start := time.Now()
			skip := i.MatchesPath(relative)
			if err := budget.track(time.Since(start)); err != nil {
				return err
			}
			if skip {
				return SkipThis
			}
			return nil
		})
	} else if len(a.Files) > 0 {
		callback = a.withFilesCallback(baseDir)
	} else {
		callback = a.callback(baseDir)
	}
	if a.SkipDenylisted {
		next := callback
		callback = func(root *os.Root, fullPath, relative string, d iofs.DirEntry) error {
			if a.Filesystem.IsIgnored(fullPath) != nil {
				return nil
			}
			return next(root, fullPath, relative, d)
		}
	}

	var compressionLevel int
	switch config.Get().System.Backups.CompressionLevel {
	case "none":
		compressionLevel = pgzip.NoCompression
	case "best_compression":
		compressionLevel = pgzip.BestCompression
	default:
		compressionLevel = pgzip.BestSpeed
	}

	gw, err := pgzip.NewWriterLevel(w, compressionLevel)
	if err != nil {
		return err
	}
	_ = gw.SetConcurrency(1<<20, 1)

	tw := tar.NewWriter(gw)
	a.w = NewTarProgress(tw, a.Progress)

	root, err := a.Filesystem.openRoot()
	if err != nil {
		_ = tw.Close()
		_ = gw.Close()
		return err
	}

	walkErr := iofs.WalkDir(rootDirFS{root}, baseDir, func(fullPath string, d iofs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, iofs.ErrNotExist) {
				return nil
			}
			return mapRootError(fullPath, err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
			relative := fullPath
			if baseDir != "." {
				relative = strings.TrimPrefix(fullPath, baseDir+"/")
			}
			return callback(root, fullPath, relative, d)
		}
	})

	twErr := tw.Close()
	gwErr := gw.Close()
	if walkErr != nil {
		return walkErr
	}
	if twErr != nil {
		return twErr
	}
	return gwErr
}

// callback determines whether a walked entry should be included in the archive.
func (a *Archive) callback(baseDir string, opts ...walkFunc) walkFunc {
	return func(root *os.Root, fullPath, relative string, d iofs.DirEntry) error {
		// Skip directories because we are walking them recursively.
		if d.IsDir() || fullPath == baseDir {
			return nil
		}

		for _, opt := range opts {
			if err := opt(root, fullPath, relative, d); err != nil {
				if errors.Is(err, SkipThis) {
					return nil
				}
				return err
			}
		}

		return a.addToArchive(root, fullPath, relative, d)
	}
}

var SkipThis = errors.New("skip this") //nolint:staticcheck // exported sentinel kept for v1.x compatibility

// withFilesCallback pushes only files defined in a.Files to the archive.
func (a *Archive) withFilesCallback(baseDir string) walkFunc {
	return a.callback(baseDir, func(_ *os.Root, _, relative string, _ iofs.DirEntry) error {
		for _, f := range a.Files {
			if f != relative && !strings.HasPrefix(strings.TrimSuffix(relative, "/")+"/", strings.TrimSuffix(f, "/")+"/") {
				continue
			}
			return nil
		}
		return SkipThis
	})
}

// addToArchive adds a single file or symlink entry to the archive.
func (a *Archive) addToArchive(root *os.Root, fullPath, relative string, entry iofs.DirEntry) error {
	s, err := entry.Info()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("failed executing Lstat on '%s': %w", fullPath, err)
	}

	// Skip socket files as they are unsupported by archive/tar.
	if s.Mode()&iofs.ModeSocket != 0 {
		return nil
	}

	var target string
	if s.Mode()&iofs.ModeSymlink != 0 {
		target, err = root.Readlink(fullPath)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				slog.Warn("failed reading symlink for target path; skipping...", "name", fullPath, "readlink_err", err.Error())
			}
			return nil
		}
	}

	header, err := tar.FileInfoHeader(s, filepath.ToSlash(target))
	if err != nil {
		return fmt.Errorf("failed to get tar#FileInfoHeader for '%s': %w", fullPath, err)
	}
	header.Name = relative

	if err := a.w.WriteHeader(header); err != nil {
		return fmt.Errorf("failed to write tar#FileInfoHeader for '%s': %w", fullPath, err)
	}

	// If the size of the file is less than 1 (or not a regular file, e.g. symlink/fifo), skip copying body.
	if header.Size < 1 || !s.Mode().IsRegular() {
		return nil
	}

	bp := pool.Get().(*[]byte)
	defer pool.Put(bp)
	buf := *bp

	f, err := root.OpenFile(fullPath, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("failed to open '%s' for copying: %w", header.Name, err)
	}
	defer f.Close()

	if fst, serr := f.Stat(); serr != nil || !fst.Mode().IsRegular() {
		return nil
	}

	if _, err := io.CopyBuffer(a.w, io.LimitReader(f, header.Size), buf); err != nil {
		return fmt.Errorf("failed to copy '%s' to archive: %w", header.Name, err)
	}
	return nil
}
