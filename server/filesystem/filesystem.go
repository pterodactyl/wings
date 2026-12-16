package filesystem

import (
	"fmt"
	"io"
	iofs "io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"emperror.dev/errors"
	"github.com/apex/log"
	"github.com/gabriel-vasile/mimetype"
	ignore "github.com/sabhiram/go-gitignore"

	"github.com/pterodactyl/wings/config"
)

// rootCheckInterval is how often openRoot verifies that the open root directory
// still corresponds to the directory currently at rootPath on disk.
const rootCheckInterval = 50 * time.Millisecond

type Filesystem struct {
	quota diskQuota

	root     atomic.Pointer[os.Root]
	rootPath string
	rootMu   sync.Mutex
	replaced []*os.Root
	checked  atomic.Int64

	// mu guards changes to the disk usage that must be checked against the
	// limit, along with the fields tracking reservations below.
	mu sync.RWMutex
	// reserved is the space reserved by writes that have not finished yet.
	reserved int64
	// walking is set while the disk usage is being calculated, during which
	// walkReserved is the space reserved by writes in progress at any point and
	// walkDirty tracks whether any write completed during the walk.
	walking      bool
	walkDirty    bool
	walkReserved int64

	// lookupMu prevents the disk usage from being calculated more than once
	// at the same time.
	lookupMu          sync.Mutex
	lastLookupTime    *usageLookupTime
	lookupInProgress  atomic.Bool
	walkFailed        atomic.Bool
	diskCheckInterval time.Duration
	denylist          *ignore.GitIgnore

	isTest bool
}

// New creates a new Filesystem instance for a given server.
func New(root string, size int64, denylist []string) (*Filesystem, error) {
	if err := os.MkdirAll(root, 0o755); err != nil { //nolint:gosec // mounted as the container's home directory; the parent data directory is 0700
		return nil, err
	}
	r, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}

	fs := &Filesystem{
		rootPath:          root,
		diskCheckInterval: time.Duration(config.Get().System.DiskCheckInterval),
		lastLookupTime:    &usageLookupTime{},
		denylist:          ignore.CompileIgnoreLines(denylist...),
	}
	fs.root.Store(r)
	fs.quota.SetLimit(size)
	return fs, nil
}

// openRoot returns the server's open os.Root, reopening it if the directory at
// rootPath was replaced on disk (e.g., deleted and recreated, or mounted over).
func (fs *Filesystem) openRoot() (*os.Root, error) {
	return fs.openRootChecked(false)
}

func (fs *Filesystem) openRootChecked(force bool) (*os.Root, error) {
	r := fs.root.Load()
	now := time.Now().UnixNano()
	if !force && now-fs.checked.Load() < int64(rootCheckInterval) {
		return r, nil
	}
	open, err := r.Stat(".")
	if err != nil {
		return nil, err
	}
	current, err := os.Stat(fs.rootPath)
	if err != nil {
		return nil, err
	}
	if os.SameFile(open, current) && !isUnlinked(open) {
		fs.checked.Store(now)
		return r, nil
	}

	fs.rootMu.Lock()
	defer fs.rootMu.Unlock()
	if r2 := fs.root.Load(); r2 != r {
		return r2, nil
	}
	nr, err := os.OpenRoot(fs.rootPath)
	if err != nil {
		return nil, err
	}
	fs.replaced = append(fs.replaced, r)
	fs.root.Store(nr)
	fs.checked.Store(now)
	log.WithField("path", fs.rootPath).Info("server/filesystem: server folder was replaced, opened the new one")
	return nr, nil
}

// Close closes the underlying os.Root and any previously replaced root handles.
func (fs *Filesystem) Close() error {
	fs.rootMu.Lock()
	defer fs.rootMu.Unlock()
	for _, r := range fs.replaced {
		_ = r.Close()
	}
	fs.replaced = nil
	if r := fs.root.Load(); r != nil {
		return r.Close()
	}
	return nil
}

// cleanRelative normalizes a server-relative path for os.Root. Leading slashes
// are stripped before cleaning so traversal sequences such as "/../foo" or
// "/a/../../b" are rejected rather than silently clamped to the root.
func cleanRelative(p string) (string, error) {
	trimmed := strings.TrimLeft(p, "/")
	if trimmed == "" {
		return ".", nil
	}
	cleaned := path.Clean(trimmed)
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") || path.IsAbs(cleaned) {
		return "", NewBadPathResolution(p, cleaned)
	}
	return cleaned, nil
}

// Path returns the root path for the Filesystem instance.
func (fs *Filesystem) Path() string {
	return fs.rootPath
}

// rootDirFS adapts an *os.Root to io/fs.FS, io/fs.ReadDirFS, and io/fs.StatFS,
// always opening paths with O_NONBLOCK (and directories with O_DIRECTORY) so a
// named pipe can never block directory listing or tree walks.
type rootDirFS struct {
	root *os.Root
}

func (r rootDirFS) Open(name string) (iofs.File, error) {
	if !iofs.ValidPath(name) {
		return nil, &os.PathError{Op: "open", Path: name, Err: os.ErrInvalid}
	}
	return r.root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}

func (r rootDirFS) Stat(name string) (iofs.FileInfo, error) {
	if !iofs.ValidPath(name) {
		return nil, &os.PathError{Op: "stat", Path: name, Err: os.ErrInvalid}
	}
	return r.root.Stat(name)
}

func (r rootDirFS) ReadDir(name string) ([]iofs.DirEntry, error) {
	if !iofs.ValidPath(name) {
		return nil, &os.PathError{Op: "readdir", Path: name, Err: os.ErrInvalid}
	}
	f, err := r.root.OpenFile(name, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	entries, err := f.ReadDir(-1)
	slices.SortFunc(entries, func(a, b iofs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	return entries, err
}

// openRegular opens a regular file inside the server root without blocking on
// named pipes. Directories return ErrCodeIsDirectory and other non-regular
// files return ErrCodeNotRegular.
func (fs *Filesystem) openRegular(clean string) (*os.File, error) {
	root, err := fs.openRoot()
	if err != nil {
		return nil, err
	}
	st, err := root.Stat(clean)
	if err != nil {
		return nil, mapRootError(clean, err)
	}
	if st.IsDir() {
		return nil, errors.WithStack(&Error{code: ErrCodeIsDirectory, resolved: clean})
	}
	if !st.Mode().IsRegular() {
		return nil, errors.WithStack(&Error{code: ErrCodeNotRegular, resolved: clean, err: ErrNotRegular})
	}
	f, err := root.OpenFile(clean, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, mapRootError(clean, err)
	}
	fst, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if fst.IsDir() {
		_ = f.Close()
		return nil, errors.WithStack(&Error{code: ErrCodeIsDirectory, resolved: clean})
	}
	if !fst.Mode().IsRegular() {
		_ = f.Close()
		return nil, errors.WithStack(&Error{code: ErrCodeNotRegular, resolved: clean, err: ErrNotRegular})
	}
	return f, nil
}

// ReadDir reads directory entries.
func (fs *Filesystem) ReadDir(p string) ([]os.DirEntry, error) {
	clean, err := cleanRelative(p)
	if err != nil {
		return nil, err
	}
	root, err := fs.openRoot()
	if err != nil {
		return nil, err
	}
	entries, err := rootDirFS{root}.ReadDir(clean)
	return entries, mapRootError(p, err)
}

// ReadDirStat is like ReadDir except that it returns FileInfo for each entry
// instead of just a DirEntry.
func (fs *Filesystem) ReadDirStat(p string) ([]os.FileInfo, error) {
	entries, err := fs.ReadDir(p)
	if err != nil {
		return nil, err
	}
	out := make([]os.FileInfo, 0, len(entries))
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, err
		}
		out = append(out, info)
	}
	return out, nil
}

// File returns a reader for a regular file instance as well as its stat
// information. Directories return ErrCodeIsDirectory and non-regular files
// (such as named pipes) return ErrCodeNotRegular without opening them.
func (fs *Filesystem) File(p string) (*os.File, Stat, error) {
	clean, err := cleanRelative(p)
	if err != nil {
		return nil, Stat{}, err
	}
	f, err := fs.openRegular(clean)
	if err != nil {
		return nil, Stat{}, err
	}
	st, err := statFromFile(f)
	if err != nil {
		_ = f.Close()
		return nil, Stat{}, err
	}
	return f, st, nil
}

// Touch acts by creating the given file and path on the disk if it is not present
// already. If it is present, the file is opened using the given flags. The opened
// file is wrapped for disk quota tracking and returned to the caller.
func (fs *Filesystem) Touch(p string, flag int) (File, error) {
	file, currentSize, err := fs.openForWrite(p, flag, 0o644)
	if err != nil {
		return nil, err
	}
	return newQuotaFile(fs, file, currentSize), nil
}

// openForWrite opens p with the given flags, creating it and any missing parent
// directories if it does not exist, and returns it along with the size it had
// when it was opened. The size is read from the opened file rather than from
// the path, since the path can change between being checked and being opened.
// If flag includes O_TRUNC the file is truncated after its size is read.
func (fs *Filesystem) openForWrite(p string, flag int, mode os.FileMode) (*os.File, int64, error) {
	clean, err := cleanRelative(p)
	if err != nil {
		return nil, 0, err
	}
	if clean == "." {
		return nil, 0, errors.WithStack(&Error{code: ErrCodeIsDirectory, resolved: clean})
	}
	root, err := fs.openRoot()
	if err != nil {
		return nil, 0, err
	}

	if st, err := root.Stat(clean); err == nil {
		if st.IsDir() {
			return nil, 0, errors.WithStack(&Error{code: ErrCodeIsDirectory, resolved: clean})
		}
		if !st.Mode().IsRegular() {
			return nil, 0, errors.WithStack(&Error{code: ErrCodeNotRegular, resolved: clean, err: ErrNotRegular})
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, 0, mapRootError(p, err)
	} else if dir := path.Dir(clean); dir != "." {
		if err := fs.mkdirAll(dir, 0o755); err != nil {
			return nil, 0, err
		}
	}

	openFlags := (flag &^ os.O_TRUNC) | os.O_CREATE | syscall.O_NONBLOCK
	file, err := openFileRetryBusy(root, clean, openFlags, mode)
	if err != nil {
		return nil, 0, mapRootError(p, err)
	}
	st, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, 0, err
	}
	if st.IsDir() {
		_ = file.Close()
		return nil, 0, errors.WithStack(&Error{code: ErrCodeIsDirectory, resolved: clean})
	}
	if !st.Mode().IsRegular() {
		_ = file.Close()
		return nil, 0, errors.WithStack(&Error{code: ErrCodeNotRegular, resolved: clean, err: ErrNotRegular})
	}
	size := st.Size()
	if flag&os.O_TRUNC != 0 {
		if err := file.Truncate(0); err != nil {
			_ = file.Close()
			return nil, 0, err
		}
	}
	return file, size, nil
}

// openFileRetryBusy retries OpenFile up to 3 times on ETXTBSY.
func openFileRetryBusy(root *os.Root, name string, flags int, mode os.FileMode) (*os.File, error) {
	for attempt := uint(0); ; attempt++ {
		f, err := root.OpenFile(name, flags, mode)
		if err != nil && attempt < 3 && errors.Is(err, syscall.ETXTBSY) {
			time.Sleep(100 * time.Millisecond << attempt)
			continue
		}
		return f, err
	}
}

// checkNotDirectory returns an error if p is a directory.
func (fs *Filesystem) checkNotDirectory(p string) error {
	clean, err := cleanRelative(p)
	if err != nil {
		return err
	}
	root, err := fs.openRoot()
	if err != nil {
		return err
	}
	if st, err := root.Lstat(clean); err == nil && st.IsDir() {
		return errors.WithStack(&Error{code: ErrCodeIsDirectory, resolved: clean})
	}
	return nil
}

// Writefile writes a file to the system. If the file does not already exist one
// will be created. This will also properly recalculate the disk space used by
// the server when writing new files or modifying existing ones.
//
// DEPRECATED: use `Write` instead.
func (fs *Filesystem) Writefile(p string, r io.Reader) error {
	if err := fs.checkNotDirectory(p); err != nil {
		return err
	}

	// Touch the file and return the handle to it at this point. This will
	// create or truncate the file, and create any necessary parent directories
	// if they are missing.
	file, currentSize, err := fs.openForWrite(p, os.O_RDWR|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Errorf("error touching file: %w", err)
	}

	// Do not use CopyBuffer here, it is wasteful as the file implements
	// io.ReaderFrom, which causes it to not use the buffer anyways.
	n, err := io.Copy(file, r)
	if cerr := file.Close(); err == nil {
		err = cerr
	}

	// Adjust the disk usage to account for the old size and the new size of the file.
	fs.adjustDisk(n - currentSize)

	if err := fs.chownFile(p); err != nil {
		return fmt.Errorf("error chowning file: %w", err)
	}
	// Return the error from io.Copy or Close.
	return err
}

func (fs *Filesystem) Write(p string, r io.Reader, newSize int64, mode os.FileMode) error {
	clean, err := cleanRelative(p)
	if err != nil {
		return err
	}
	if err := fs.checkNotDirectory(p); err != nil {
		return err
	}

	// Ensure the parent directories exist and are owned by the server user
	// before creating the file.
	if dir := path.Dir(clean); dir != "." {
		if err := fs.mkdirAll(dir, 0o755); err != nil {
			return err
		}
	}

	root, err := fs.openRoot()
	if err != nil {
		return err
	}
	_, statErr := root.Lstat(clean)
	existed := statErr == nil

	// Open the file before reserving space, so that the size being replaced is the
	// size of the file that is written to.
	file, currentSize, err := fs.openForWrite(p, os.O_RDWR, mode)
	if err != nil {
		return err
	}
	closed := false
	defer func() {
		if !closed {
			_ = file.Close()
		}
	}()

	// Check that the new size we're writing to the disk can fit, and reserve it so that
	// writes happening at the same time cannot each use the space that is left.
	if err := fs.reserveDisk(newSize - currentSize); err != nil {
		if !existed {
			_ = root.Remove(clean)
		}
		return err
	}
	reserved := max(newSize-currentSize, 0)
	// Release the reservation even if reading r panics, since the panic is
	// recovered and the reservation would otherwise last until Wings restarts.
	var used int64
	defer func() { fs.releaseDisk(reserved, used) }()

	if err := file.Truncate(0); err != nil {
		return err
	}
	// The file is now empty.
	used = -currentSize

	var n int64
	if newSize > 0 {
		// Do not use CopyBuffer here, it is wasteful as the file implements
		// io.ReaderFrom, which causes it to not use the buffer anyways.
		n, err = io.Copy(file, io.LimitReader(r, newSize))
	}
	closed = true
	if cerr := file.Close(); err == nil {
		err = cerr
	}

	// Adjust the disk usage to account for the old size and the new size of the file.
	used = n - currentSize

	if err := fs.chownFile(p); err != nil {
		return err
	}
	// Return any remaining error.
	return err
}

// WriteFrom writes the contents of r to p, creating the file or truncating it
// if it exists, and returns the number of bytes written. Unlike Write, the size
// of the contents does not need to be known ahead of time: each write is counted
// against the disk limit as it happens. If writing fails the file is removed.
func (fs *Filesystem) WriteFrom(p string, r io.Reader) (int64, error) {
	clean, err := cleanRelative(p)
	if err != nil {
		return 0, err
	}
	if err := fs.checkNotDirectory(p); err != nil {
		return 0, err
	}

	if dir := path.Dir(clean); dir != "." {
		if err := fs.mkdirAll(dir, 0o755); err != nil {
			return 0, err
		}
	}

	file, err := fs.Touch(p, os.O_RDWR|os.O_TRUNC)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(file, r)
	if cerr := file.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = fs.chownFile(p)
	}
	if err != nil {
		_ = fs.Delete(clean)
		return n, err
	}
	return n, nil
}

// CreateDirectory creates a new directory (name) at a specified path (p) for
// the server.
func (fs *Filesystem) CreateDirectory(name string, p string) error {
	base := strings.TrimLeft(p, "/")
	child := strings.TrimLeft(name, "/")
	joined := child
	if base != "" {
		if child != "" {
			joined = base + "/" + child
		} else {
			joined = base
		}
	}
	return fs.mkdirAll(joined, 0o755)
}

func (fs *Filesystem) Rename(oldpath, newpath string) error {
	from, err := cleanRelative(oldpath)
	if err != nil {
		return err
	}
	to, err := cleanRelative(newpath)
	if err != nil {
		return err
	}
	if from == "." {
		return NewBadPathResolution(oldpath, from)
	}
	if to == "." {
		return NewBadPathResolution(newpath, to)
	}
	if from == to {
		return nil
	}

	root, err := fs.openRoot()
	if err != nil {
		return err
	}

	// Refuse to overwrite an existing destination (including a dangling symlink).
	if _, err := root.Lstat(to); err == nil {
		return os.ErrExist
	} else if !errors.Is(err, os.ErrNotExist) {
		return mapRootError(newpath, err)
	}

	if dir := path.Dir(to); dir != "." {
		if err := fs.mkdirAll(dir, 0o755); err != nil {
			return err
		}
	}

	return mapRootError(newpath, renameNoReplace(root, from, to))
}

func (fs *Filesystem) Symlink(oldpath, newpath string) error {
	clean, err := cleanRelative(newpath)
	if err != nil {
		return err
	}
	if clean == "." {
		return NewBadPathResolution(newpath, clean)
	}
	root, err := fs.openRoot()
	if err != nil {
		return err
	}
	return mapRootError(newpath, root.Symlink(oldpath, clean))
}

func (fs *Filesystem) chownFile(name string) error {
	if fs.isTest {
		return nil
	}
	clean, err := cleanRelative(name)
	if err != nil {
		return err
	}
	root, err := fs.openRoot()
	if err != nil {
		return err
	}

	uid := config.Get().System.User.Uid
	gid := config.Get().System.User.Gid
	return mapRootError(name, root.Lchown(clean, uid, gid))
}

// mkdirAll creates the directory p along with any missing parents, chowning
// every directory it creates to the server user so they are not left owned by
// the user Wings runs as.
func (fs *Filesystem) mkdirAll(p string, mode os.FileMode) error {
	clean, err := cleanRelative(p)
	if err != nil {
		return err
	}
	if clean == "." {
		return nil
	}
	root, err := fs.openRoot()
	if err != nil {
		return err
	}

	// Record which parent directories do not yet exist so only newly created
	// directories are chowned afterwards.
	var missing []string
	for dir := clean; dir != "." && dir != "/"; dir = path.Dir(dir) {
		if _, err := root.Lstat(dir); err == nil {
			break
		} else if !errors.Is(err, os.ErrNotExist) {
			return mapRootError(p, err)
		}
		missing = append(missing, dir)
	}

	if err := root.MkdirAll(clean, mode); err != nil {
		return mapRootError(p, err)
	}
	for i := len(missing) - 1; i >= 0; i-- {
		if err := fs.chownFile(missing[i]); err != nil {
			return err
		}
	}
	return nil
}

// ChownOne sets ownership on a single file or directory entry without
// recursively walking its descendants.
func (fs *Filesystem) ChownOne(p string) error {
	if fs.isTest {
		return nil
	}
	if err := fs.chownFile(p); err != nil {
		return errors.Wrap(err, "server/filesystem: chown: failed to chown path")
	}
	return nil
}

// Chown recursively iterates over a file or directory and sets ownership on all
// underlying files and directories without following symlinks.
func (fs *Filesystem) Chown(p string) error {
	if fs.isTest {
		return nil
	}
	clean, err := cleanRelative(p)
	if err != nil {
		return err
	}
	root, err := fs.openRoot()
	if err != nil {
		return err
	}

	st, err := root.Lstat(clean)
	if err != nil {
		return mapRootError(p, err)
	}

	if err := fs.chownFile(clean); err != nil {
		return errors.Wrap(err, "server/filesystem: chown: failed to chown path")
	}
	if !st.IsDir() {
		return nil
	}

	uid := config.Get().System.User.Uid
	gid := config.Get().System.User.Gid
	if err := iofs.WalkDir(rootDirFS{root}, clean, func(name string, _ iofs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, iofs.ErrNotExist) {
				return nil
			}
			return err
		}
		if name == clean {
			return nil
		}
		if err := root.Lchown(name, uid, gid); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}); err != nil {
		return fmt.Errorf("server/filesystem: chown: failed to chown during walk function: %w", err)
	}
	return nil
}

// Chmod changes the permission bits of a file or directory inside the server
// root without following symbolic links.
func (fs *Filesystem) Chmod(p string, mode os.FileMode) error {
	clean, err := cleanRelative(p)
	if err != nil {
		return err
	}
	root, err := fs.openRoot()
	if err != nil {
		return err
	}
	st, err := root.Lstat(clean)
	if err != nil {
		return mapRootError(p, err)
	}
	if st.Mode()&os.ModeSymlink != 0 {
		return errors.New("server/filesystem: chmod: cannot change mode of symbolic link")
	}
	return mapRootError(p, root.Chmod(clean, mode))
}

// findCopySuffix generates a unique copy file name in dir (e.g. "file copy.txt",
// "file copy 1.txt", ... up to 50 before falling back to a timestamp suffix).
func (fs *Filesystem) findCopySuffix(root *os.Root, dir, name, extension string) (string, error) {
	suffix := " copy"

	for i := 0; i < 51; i++ {
		if i > 0 {
			suffix = " copy " + strconv.Itoa(i)
		}

		n := name + suffix + extension
		candidate := n
		if dir != "." {
			candidate = path.Join(dir, n)
		}
		if _, err := root.Lstat(candidate); err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return "", mapRootError(candidate, err)
			}
			break
		}

		if i == 50 {
			suffix = "copy." + time.Now().Format(time.RFC3339)
		}
	}

	return name + suffix + extension, nil
}

// Copy copies a given file to the same location and appends a suffix to the
// file to indicate that it has been copied.
func (fs *Filesystem) Copy(p string) error {
	clean, err := cleanRelative(p)
	if err != nil {
		return err
	}
	root, err := fs.openRoot()
	if err != nil {
		return err
	}

	st, err := root.Stat(clean)
	if err != nil {
		return mapRootError(p, err)
	}
	if st.IsDir() {
		// If this is a directory, return ErrNotExist to match historical API expectations.
		return os.ErrNotExist
	}
	if !st.Mode().IsRegular() {
		return errors.WithStack(&Error{code: ErrCodeNotRegular, resolved: clean, err: ErrNotRegular})
	}

	source, err := root.OpenFile(clean, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return mapRootError(p, err)
	}
	defer source.Close()

	info, err := source.Stat()
	if err != nil {
		return err
	}
	if info.IsDir() || !info.Mode().IsRegular() {
		return os.ErrNotExist
	}
	currentSize := info.Size()

	// Check that copying this file wouldn't put the server over its limit, and reserve
	// the space so that copies happening at the same time cannot each use it.
	if err := fs.reserveDisk(currentSize); err != nil {
		return err
	}
	// Release the reservation even if the copy panics, see Write.
	var used int64
	defer func() { fs.releaseDisk(currentSize, used) }()

	dir := path.Dir(clean)
	base := path.Base(clean)
	extension := filepath.Ext(base)
	baseName := strings.TrimSuffix(base, extension)

	// Ensure that ".tar" is also counted as part of the file extension.
	if strings.HasSuffix(baseName, ".tar") {
		extension = ".tar" + extension
		baseName = strings.TrimSuffix(baseName, ".tar")
	}

	// Never write into an existing file, such as a copy made by another request
	// at the same time.
	var (
		dstPath string
		dst     *os.File
	)
	for i := 0; ; i++ {
		var newName string
		newName, err = fs.findCopySuffix(root, dir, baseName, extension)
		if err == nil {
			dstPath = newName
			if dir != "." {
				dstPath = path.Join(dir, newName)
			}
			dst, err = root.OpenFile(dstPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NONBLOCK, info.Mode().Perm())
		}
		if err == nil {
			break
		}
		if !errors.Is(err, os.ErrExist) || i >= 10 {
			return mapRootError(dstPath, err)
		}
	}
	// Do not use CopyBuffer here, it is wasteful as the file implements
	// io.ReaderFrom, which causes it to not use the buffer anyways.
	n, err := io.Copy(dst, io.LimitReader(source, currentSize))
	if cerr := dst.Close(); err == nil {
		err = cerr
	}
	used = n

	if err := fs.chownFile(dstPath); err != nil {
		return err
	}
	return err
}

// TruncateRootDirectory removes _all_ files and directories from a server's
// data directory and resets the used disk space to zero. The directory itself
// is kept, since it is mounted into the server's container.
func (fs *Filesystem) TruncateRootDirectory() error {
	root, err := fs.openRoot()
	if err != nil {
		return err
	}
	entries, err := rootDirFS{root}.ReadDir(".")
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := root.RemoveAll(e.Name()); err != nil {
			return err
		}
	}

	fs.mu.Lock()
	defer fs.mu.Unlock()
	// Space reserved by writes that are still in progress remains in use.
	fs.quota.SetUsage(fs.reserved)
	if fs.isTest {
		fs.quota.SetLimit(0)
	}
	return nil
}

// Delete removes a file or folder from the system. Prevents the user from
// accidentally (or maliciously) removing their root server data directory.
func (fs *Filesystem) Delete(p string) error {
	clean, err := cleanRelative(p)
	if err != nil {
		return err
	}
	if clean == "." {
		return NewBadPathResolution(p, clean)
	}
	root, err := fs.openRoot()
	if err != nil {
		return err
	}

	st, err := root.Lstat(clean)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return mapRootError(p, err)
	}

	var size int64
	if st.IsDir() {
		size, _ = fs.freedByDirectory(root, clean)
	} else {
		size = freedBy(st)
	}

	if err := root.RemoveAll(clean); err != nil {
		var remaining int64
		if rst, rerr := root.Lstat(clean); rerr == nil {
			if rst.IsDir() {
				remaining, _ = fs.freedByDirectory(root, clean)
			} else {
				remaining = freedBy(rst)
			}
		}
		if remaining < size {
			fs.adjustDisk(remaining - size)
		}
		return mapRootError(p, err)
	}

	if size > 0 {
		fs.adjustDisk(-size)
	}
	return nil
}

// ListDirectory lists the contents of a given directory and returns stat
// information about each file and folder within it.
func (fs *Filesystem) ListDirectory(p string) ([]Stat, error) {
	clean, err := cleanRelative(p)
	if err != nil {
		return nil, err
	}
	root, err := fs.openRoot()
	if err != nil {
		return nil, err
	}
	entries, err := rootDirFS{root}.ReadDir(clean)
	if err != nil {
		return nil, mapRootError(p, err)
	}

	out := make([]Stat, 0, len(entries))
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, err
		}

		var d string
		if e.Type().IsDir() {
			d = "inode/directory"
		} else {
			d = "application/octet-stream"
		}

		var m *mimetype.MIME
		if e.Type().IsRegular() {
			entryPath := e.Name()
			if clean != "." {
				entryPath = path.Join(clean, e.Name())
			}
			if f, err := root.OpenFile(entryPath, os.O_RDONLY|syscall.O_NONBLOCK, 0); err == nil {
				if fst, serr := f.Stat(); serr == nil && fst.Mode().IsRegular() {
					m, err = mimetype.DetectReader(f)
					if err != nil {
						log.Error(err.Error())
					}
				}
				_ = f.Close()
			} else if !errors.Is(err, os.ErrNotExist) {
				return nil, mapRootError(entryPath, err)
			}
		}

		st := Stat{FileInfo: info, Mimetype: d}
		if m != nil {
			st.Mimetype = m.String()
		}
		out = append(out, st)
	}

	// Sort entries alphabetically.
	slices.SortStableFunc(out, func(a, b Stat) int {
		return strings.Compare(a.Name(), b.Name())
	})

	// Sort folders before other file types.
	slices.SortStableFunc(out, func(a, b Stat) int {
		switch {
		case a.IsDir() == b.IsDir():
			return 0
		case a.IsDir():
			return -1
		default:
			return 1
		}
	})

	return out, nil
}

func (fs *Filesystem) Chtimes(p string, atime, mtime time.Time) error {
	if fs.isTest {
		return nil
	}
	clean, err := cleanRelative(p)
	if err != nil {
		return err
	}
	root, err := fs.openRoot()
	if err != nil {
		return err
	}
	return mapRootError(p, root.Chtimes(clean, atime, mtime))
}
