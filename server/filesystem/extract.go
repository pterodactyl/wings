package filesystem

import (
	"archive/tar"
	"context"
	"fmt"
	"io"
	iofs "io/fs"
	"path/filepath"
	"slices"
	"strings"

	"emperror.dev/errors"
	"github.com/mholt/archives"

	"github.com/pterodactyl/wings/internal/ufs"
)

const (
	// ErrCodeExtractConflict is the code of an ExtractConflictError for an
	// extraction that would replace files that already exist. It can be
	// authorized by asking for existing files to be overwritten.
	ErrCodeExtractConflict ErrorCode = "E_EXTRACT_CONFLICT"
	// ErrCodeExtractBlocked is the code of an ExtractConflictError for an
	// extraction that needs a file where a directory exists, or the reverse.
	// Overwriting does not replace a directory with a file or the reverse, so
	// this can not be authorized.
	ErrCodeExtractBlocked ErrorCode = "E_EXTRACT_BLOCKED"
)

// ExtractConflictError is returned when an extraction would run into entries
// that already exist.
type ExtractConflictError struct {
	// Code is either ErrCodeExtractConflict or ErrCodeExtractBlocked.
	Code ErrorCode
	// Conflicts are the paths that conflict, relative to the destination. This
	// may be shorter than Total.
	Conflicts []string
	// Total is the number of conflicting entries.
	Total int
}

func (e *ExtractConflictError) Error() string {
	if e.Code == ErrCodeExtractBlocked {
		return fmt.Sprintf("filesystem: archive entries cannot replace %d existing entries of a different type", e.Total)
	}
	return fmt.Sprintf("filesystem: extracting the archive would overwrite %d existing entries", e.Total)
}

// ExtractOptions are the options for ExtractFile.
type ExtractOptions struct {
	// Directory the request is made from. This is the destination when no
	// destination is given.
	Directory string
	// File is the name of the archive within Directory.
	File string
	// Destination is the directory to extract into. It is created if it does
	// not exist. A destination starting with a slash is relative to the root of
	// the server, any other is relative to Directory.
	Destination string
	// Overwrite allows files that already exist to be replaced. When it is not
	// set an extraction never replaces a file.
	Overwrite bool
}

// ExtractFile extracts an archive into a destination directory.
//
// Unlike DecompressFile this looks at the whole archive before anything is
// written. If the archive holds entries that would replace what already exists
// an *ExtractConflictError is returned and nothing is modified, unless
// Overwrite is set, in which case only the entries that can not be replaced at
// all (a file where there is a directory, or the reverse) stop the extraction.
//
// What was found while looking is not relied on while writing. Without
// Overwrite every file is created exclusively, so a file that appears after the
// archive was looked at is never replaced, and everything that was created is
// removed again if the extraction fails halfway. With Overwrite a failure can
// leave the archive partly extracted.
func (fs *Filesystem) ExtractFile(ctx context.Context, opts ExtractOptions) error {
	dest, err := resolveExtractDestination(opts.Directory, opts.Destination)
	if err != nil {
		return err
	}
	switch st, err := fs.probePath(dest); {
	case errors.Is(err, ufs.ErrNotDirectory):
		return ErrDestinationNotDirectory
	case err != nil:
		return wrapError(err, dest)
	case st == pathOccupied:
		return ErrDestinationNotDirectory
	}

	conflicts, err := fs.scanExtractConflicts(ctx, opts, dest)
	if err != nil {
		return err
	}
	if conflicts.TotalBlocking > 0 {
		return &ExtractConflictError{Code: ErrCodeExtractBlocked, Conflicts: conflicts.Blocking, Total: conflicts.TotalBlocking}
	}
	if conflicts.TotalOverwrites > 0 && !opts.Overwrite {
		return &ExtractConflictError{Code: ErrCodeExtractConflict, Conflicts: conflicts.Overwrites, Total: conflicts.TotalOverwrites}
	}

	if err := fs.SpaceAvailableForDecompression(ctx, opts.Directory, opts.File); err != nil {
		return err
	}

	var tracker *extractTracker
	if !opts.Overwrite {
		tracker = &extractTracker{}
	}
	if err := fs.extractArchive(ctx, opts, dest, tracker); err != nil {
		fs.rollbackExtract(tracker)
		return err
	}
	return nil
}

// openArchive opens the archive of the options and identifies its format. The
// returned reader is to be used rather than the file, and the file must be
// closed by the caller.
func (fs *Filesystem) openArchive(ctx context.Context, opts ExtractOptions) (ufs.File, archives.Format, io.Reader, error) {
	f, err := fs.unixFS.Open(filepath.Join(opts.Directory, opts.File))
	if err != nil {
		return nil, nil, nil, err
	}
	if isLzip(f) {
		_ = f.Close()
		return nil, nil, nil, newFilesystemError(ErrCodeUnknownArchive, archives.NoMatch)
	}
	format, input, err := archives.Identify(ctx, filepath.Base(opts.File), f)
	if err != nil {
		_ = f.Close()
		if errors.Is(err, archives.NoMatch) {
			return nil, nil, nil, newFilesystemError(ErrCodeUnknownArchive, err)
		}
		return nil, nil, nil, err
	}
	return f, format, input, nil
}

// scanExtractConflicts reads every entry of the archive and returns what would
// conflict with the destination. Nothing is written.
func (fs *Filesystem) scanExtractConflicts(ctx context.Context, opts ExtractOptions, dest string) (extractConflicts, error) {
	f, format, input, err := fs.openArchive(ctx, opts)
	if err != nil {
		return extractConflicts{}, err
	}
	defer f.Close()

	scanner := newConflictScanner(dest, fs.probePath, maxReportedConflicts)

	ex, ok := format.(archives.Extractor)
	if !ok {
		// Mirror extractStream: a single compressed file is written to the
		// destination without its compression suffix, and anything that is not
		// an archive at all is not extracted.
		if _, ok := format.(archives.Decompressor); !ok {
			return extractConflicts{}, nil
		}
		p := filepath.Join(dest, strings.TrimSuffix(opts.File, format.Extension()))
		if err := fs.IsIgnored(p); err == nil {
			scanner.AddFile(p)
		}
		return scanner.Result(), nil
	}

	err = ex.Extract(ctx, input, func(ctx context.Context, e archives.FileInfo) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		if len(e.NameInArchive) > maxArchiveEntryNameLength {
			return errors.New("filesystem: archive contains an entry with a name that is too long")
		}
		if entryEscapesDestination(e.NameInArchive) {
			return ErrEntryOutsideDestination
		}
		kind, p := fs.classifyEntry(dest, false, e)
		switch kind {
		case entryDirectory:
			scanner.AddDirectory(p)
		case entrySymlink:
			scanner.AddSymlink(p)
		case entryFile:
			scanner.AddFile(p)
		}
		return nil
	})
	if err != nil {
		return extractConflicts{}, err
	}
	return scanner.Result(), nil
}

// extractArchive extracts the archive into the destination, creating the
// destination if it does not exist.
func (fs *Filesystem) extractArchive(ctx context.Context, opts ExtractOptions, dest string, tracker *extractTracker) error {
	f, format, input, err := fs.openArchive(ctx, opts)
	if err != nil {
		return err
	}
	defer f.Close()

	if dest != "/" {
		if err := fs.mkdirTracked(dest, tracker); err != nil {
			return wrapError(err, dest)
		}
	}
	return fs.extractStream(ctx, extractStreamOptions{
		FileName:  opts.File,
		Directory: dest,
		Format:    format,
		Reader:    input,
		Confine:   true,
		tracker:   tracker,
	})
}

// probePath looks at what exists at p without following a link at its end. A
// symlink that resolves to a directory is reported as a directory.
func (fs *Filesystem) probePath(p string) (pathState, error) {
	st, err := fs.unixFS.Lstat(p)
	if err != nil {
		if errors.Is(err, ufs.ErrNotExist) {
			return pathMissing, nil
		}
		return pathOccupied, err
	}
	if st.IsDir() {
		return pathDirectory, nil
	}
	if st.Mode()&iofs.ModeSymlink != 0 {
		if target, err := fs.unixFS.Stat(p); err == nil && target.IsDir() {
			return pathDirectory, nil
		}
	}
	return pathOccupied, nil
}

type entryKind uint8

const (
	// entrySkip is an entry that is not extracted.
	entrySkip entryKind = iota
	entryDirectory
	entrySymlink
	entryFile
)

// classifyEntry decides what is done with an entry of an archive that is
// extracted into dir, and returns the path it is written to. The extraction and
// the look at what it would conflict with both use this, so that they agree.
func (fs *Filesystem) classifyEntry(dir string, keepDenylist bool, f archives.FileInfo) (entryKind, string) {
	p := filepath.Join(dir, f.NameInArchive)
	// If it is ignored, just don't do anything with the entry and skip over it.
	if !keepDenylist {
		if err := fs.IsIgnored(p); err != nil {
			return entrySkip, p
		}
	}
	if f.IsDir() {
		return entryDirectory, p
	}
	if f.Mode()&iofs.ModeSymlink != 0 {
		if f.LinkTarget == "" {
			return entrySkip, p
		}
		return entrySymlink, p
	}
	// Hard links, devices and other special files are not extracted.
	if !f.Mode().IsRegular() {
		return entrySkip, p
	}
	if h, ok := f.Header.(*tar.Header); ok && h.Typeflag == tar.TypeLink {
		return entrySkip, p
	}
	return entryFile, p
}

// extractTracker records what an extraction created, so that it can be removed
// again. It is only used when files are created exclusively, which means that
// everything in it was created by the extraction and nothing was replaced. All
// of its methods can be called on a nil tracker, which records nothing.
type extractTracker struct {
	files []string
	dirs  []string
	// written is the set of files, for finding a path that was written already.
	written map[string]struct{}
}

func (t *extractTracker) addFile(p string) {
	if t == nil {
		return
	}
	if t.written == nil {
		t.written = make(map[string]struct{})
	}
	if _, ok := t.written[p]; !ok {
		t.written[p] = struct{}{}
		t.files = append(t.files, p)
	}
}

func (t *extractTracker) addDirs(dirs []string) {
	if t != nil {
		t.dirs = append(t.dirs, dirs...)
	}
}

func (t *extractTracker) hasFile(p string) bool {
	if t == nil {
		return false
	}
	_, ok := t.written[p]
	return ok
}

// rollbackExtract removes everything that the tracker recorded. Directories
// are only removed if they are empty, so anything that was put in them since is
// kept.
func (fs *Filesystem) rollbackExtract(t *extractTracker) {
	if t == nil {
		return
	}
	for i := len(t.files) - 1; i >= 0; i-- {
		_ = fs.unixFS.Remove(t.files[i])
	}
	dirs := slices.Clone(t.dirs)
	// The deepest directories first.
	slices.SortFunc(dirs, func(a, b string) int { return len(b) - len(a) })
	for _, d := range dirs {
		_ = fs.unixFS.Remove(d)
	}
}

// mkdirTracked creates a directory and its parents, recording the ones that
// were created in the tracker.
func (fs *Filesystem) mkdirTracked(p string, t *extractTracker) error {
	created, err := fs.mkdirAllCreated(p, 0o755)
	t.addDirs(created)
	return err
}

// writeNew writes a file that must not exist yet. It fails if something exists
// at p, even if it was created after the archive was looked at.
func (fs *Filesystem) writeNew(p string, r io.Reader, size int64, mode ufs.FileMode, t *extractTracker) error {
	// A later entry for a path the extraction already wrote replaces it, which
	// is how archives with the same path twice are extracted.
	if t.hasFile(p) {
		return fs.Write(p, r, size, mode)
	}
	if err := fs.mkdirTracked(filepath.Dir(p), t); err != nil {
		return err
	}

	file, _, err := fs.openForWrite(p, ufs.O_RDWR|ufs.O_EXCL, mode)
	if err != nil {
		return err
	}
	// The file is recorded as soon as it exists, so that it is removed even
	// when writing to it fails.
	t.addFile(p)
	defer file.Close()

	// Reserve the space the file needs, so that writes happening at the same
	// time cannot each use the space that is left.
	reserved := max(size, 0)
	if err := fs.reserveDisk(reserved); err != nil {
		return err
	}
	var used int64
	defer func() { fs.releaseDisk(reserved, used) }()

	var n int64
	if size > 0 {
		n, err = io.Copy(file, io.LimitReader(r, size))
	}
	used = n
	if err != nil {
		return err
	}
	return fs.chownFile(p)
}

// writeNewFrom is writeNew for a file of unknown size, which is counted against
// the disk limit as it is written.
func (fs *Filesystem) writeNewFrom(p string, r io.Reader, t *extractTracker) (int64, error) {
	if err := fs.mkdirTracked(filepath.Dir(p), t); err != nil {
		return 0, err
	}
	file, err := fs.Touch(p, ufs.O_RDWR|ufs.O_EXCL)
	if err != nil {
		return 0, err
	}
	t.addFile(p)
	n, err := io.Copy(file, r)
	if cerr := file.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = fs.chownFile(p)
	}
	return n, err
}

// wrapExtractError wraps an error from writing the path p, which is a conflict
// when files were being created exclusively and something got there first.
func wrapExtractError(err error, opts extractStreamOptions, p string) error {
	if opts.tracker != nil {
		switch {
		case errors.Is(err, ufs.ErrExist):
			return &ExtractConflictError{Code: ErrCodeExtractConflict, Conflicts: []string{relativePath(opts.Directory, p)}, Total: 1}
		case errors.Is(err, ufs.ErrNotDirectory):
			return &ExtractConflictError{Code: ErrCodeExtractBlocked, Conflicts: []string{relativePath(opts.Directory, p)}, Total: 1}
		}
	}
	return wrapError(err, opts.FileName)
}
