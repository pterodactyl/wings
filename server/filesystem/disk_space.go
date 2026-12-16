package filesystem

import (
	"fmt"
	iofs "io/fs"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"errors"
)

type SpaceCheckingOpts struct {
	AllowStaleResponse bool
}

type usageLookupTime struct {
	sync.RWMutex
	value time.Time
}

// Set sets the last time that a disk space lookup was performed.
func (ult *usageLookupTime) Set(t time.Time) {
	ult.Lock()
	ult.value = t
	ult.Unlock()
}

// Get the last time that we performed a disk space usage lookup.
func (ult *usageLookupTime) Get() time.Time {
	ult.RLock()
	defer ult.RUnlock()

	return ult.value
}

// MaxDisk returns the maximum amount of disk space that this Filesystem
// instance is allowed to use.
func (fs *Filesystem) MaxDisk() int64 {
	return fs.quota.Limit()
}

// SetDiskLimit sets the disk space limit for this Filesystem instance.
func (fs *Filesystem) SetDiskLimit(i int64) {
	fs.quota.SetLimit(i)
}

// The same concept as HasSpaceAvailable however this will return an error if there is
// no space, rather than a boolean value.
func (fs *Filesystem) HasSpaceErr(allowStaleValue bool) error {
	if !fs.HasSpaceAvailable(allowStaleValue) {
		return newFilesystemError(ErrCodeDiskSpace, nil)
	}
	return nil
}

// Determines if the directory a file is trying to be added to has enough space available
// for the file to be written to.
//
// Because determining the amount of space being used by a server is a taxing operation we
// will load it all up into a cache and pull from that as long as the key is not expired.
//
// This operation will potentially block unless allowStaleValue is set to true. See the
// documentation on DiskUsage for how this affects the call.
func (fs *Filesystem) HasSpaceAvailable(allowStaleValue bool) bool {
	size, err := fs.DiskUsage(allowStaleValue)
	if err != nil {
		slog.Warn("failed to determine root fs directory size", "root", fs.Path(), "error", err)
	}

	// If space is 0 just return true, meaning unlimited.
	if fs.MaxDisk() == 0 {
		return true
	}

	if err != nil || fs.walkFailed.Load() {
		return false
	}

	return size <= fs.MaxDisk()
}

// Returns the cached value for the amount of disk space used by the filesystem. Do not rely on this
// function for critical logical checks. It should only be used in areas where the actual disk usage
// does not need to be perfect, e.g. API responses for server resource usage.
func (fs *Filesystem) CachedUsage() int64 {
	return fs.quota.Usage()
}

// DiskUsage returns the total used disk space for the server, prioritizing the
// cached value to avoid excessive I/O.
func (fs *Filesystem) DiskUsage(allowStaleValue bool) (int64, error) {
	// A disk check interval of 0 means this functionality is completely disabled.
	if fs.diskCheckInterval == 0 {
		return 0, nil
	}

	if !fs.lastLookupTime.Get().After(time.Now().Add(time.Second * fs.diskCheckInterval * -1)) {
		if !allowStaleValue {
			return fs.refreshDiskUsage()
		} else if fs.lookupInProgress.CompareAndSwap(false, true) {
			go func(fs *Filesystem) {
				defer fs.lookupInProgress.Store(false)
				if _, err := fs.refreshDiskUsage(); err != nil {
					slog.Warn("failed to update fs disk usage from within routine", "root", fs.Path(), "error", err)
				}
			}(fs)
		}
	}

	return fs.quota.Usage(), nil
}

// refreshDiskUsage updates the currently used disk space for a server, unless
// another lookup finished while this one was waiting for it.
func (fs *Filesystem) refreshDiskUsage() (int64, error) {
	fs.lookupMu.Lock()
	defer fs.lookupMu.Unlock()

	if fs.lastLookupTime.Get().After(time.Now().Add(time.Second * fs.diskCheckInterval * -1)) {
		return fs.quota.Usage(), nil
	}
	return fs.walkDiskUsage()
}

// Updates the currently used disk space for a server.
func (fs *Filesystem) updateCachedDiskUsage() (int64, error) {
	fs.lookupMu.Lock()
	defer fs.lookupMu.Unlock()

	return fs.walkDiskUsage()
}

// walkDiskUsage walks the disk and updates the cached usage. The caller must
// hold lookupMu.
func (fs *Filesystem) walkDiskUsage() (int64, error) {
	fs.lookupInProgress.Store(true)
	defer fs.lookupInProgress.Store(false)

	var (
		usage int64
		err   error
	)
	for attempt := 0; attempt < 2; attempt++ {
		// Writes are not blocked while walking the directory, so keep track of the space reserved for
		// writes that are in progress at any point during the walk.
		fs.mu.Lock()
		fs.walking = true
		fs.walkDirty = false
		fs.walkReserved = fs.reserved
		fs.mu.Unlock()

		var size int64
		size, err = fs.DirectorySize("/")

		fs.mu.Lock()
		usage = size + fs.walkReserved
		dirty := fs.walkDirty
		if err != nil {
			// A walk that failed part of the way through has only counted some of the files, so
			// never lower the usage because of one.
			usage = max(usage, fs.quota.Usage())
		} else if dirty && attempt == 0 {
			// A write completed while the walk was running and may have landed
			// in a directory the walk had already visited; retry once to settle.
			fs.walking = false
			fs.mu.Unlock()
			continue
		} else if dirty {
			// Writes are still completing continuously during the retry walk;
			// avoid lowering cached usage below what was tracked.
			usage = max(usage, fs.quota.Usage())
		}
		fs.walkFailed.Store(err != nil)
		fs.quota.SetUsage(usage)
		fs.walking = false
		fs.mu.Unlock()
		break
	}

	// Always record the lookup, even if there is an error, so that a persistent error does not
	// cause the disk to be walked on every call.
	fs.lastLookupTime.Set(time.Now())

	return usage, err
}

// fileDiskSize returns the larger of a regular file's logical size and its
// allocated block size, matching du-like accounting for sparse and non-sparse files.
func fileDiskSize(info os.FileInfo) int64 {
	size := info.Size()
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		allocated := st.Blocks * 512
		if allocated > size {
			size = allocated
		}
	}
	return size
}

// freedBy returns the space freed by removing a single file entry. A regular
// file with additional hard links keeps occupying its disk space until its last
// link is removed.
func freedBy(info os.FileInfo) int64 {
	if !info.Mode().IsRegular() {
		return 0
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Nlink > 1 {
		return 0
	}
	return info.Size()
}

// freedByDirectory returns the space freed by removing dir and its contents. A
// hard-linked file is only counted if all of its links reside inside dir.
func (fs *Filesystem) freedByDirectory(root *os.Root, dir string) (int64, error) {
	type inode struct {
		size  int64
		links uint64
		seen  uint64
	}
	var size int64
	linked := make(map[uint64]*inode)

	err := iofs.WalkDir(rootDirFS{root}, dir, func(_ string, d iofs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, iofs.ErrNotExist) {
				return nil
			}
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			if errors.Is(err, iofs.ErrNotExist) {
				return nil
			}
			return err
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok || st.Nlink <= 1 {
			size += info.Size()
			return nil
		}
		in, ok := linked[st.Ino]
		if !ok {
			in = &inode{size: info.Size(), links: uint64(st.Nlink)}
			linked[st.Ino] = in
		}
		in.seen++
		return nil
	})
	for _, in := range linked {
		if in.seen >= in.links {
			size += in.size
		}
	}
	if err != nil {
		return size, fmt.Errorf("server/filesystem: failed to walk directory: %w", err)
	}
	return size, nil
}

// DirectorySize calculates the size of a directory and its descendants without
// following symlinks.
func (fs *Filesystem) DirectorySize(dir string) (int64, error) {
	clean, err := cleanRelative(dir)
	if err != nil {
		return 0, err
	}
	root, err := fs.openRootChecked(true)
	if err != nil {
		return 0, err
	}

	hardLinks := make(map[uint64]struct{})
	var size atomic.Int64

	err = iofs.WalkDir(rootDirFS{root}, clean, func(_ string, d iofs.DirEntry, err error) error {
		// Files can be removed while the walk is running, which is not an error.
		if errors.Is(err, iofs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("walkdir err: %w", err)
		}

		// Only calculate the size of regular files.
		if !d.Type().IsRegular() {
			return nil
		}

		info, err := d.Info()
		if errors.Is(err, iofs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("stat err: %w", err)
		}

		if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Nlink > 1 {
			if _, seen := hardLinks[st.Ino]; seen {
				return nil
			}
			hardLinks[st.Ino] = struct{}{}
		}

		size.Add(fileDiskSize(info))
		return nil
	})
	if err = mapRootError(dir, err); err != nil {
		return size.Load(), fmt.Errorf("server/filesystem: directorysize: failed to walk directory: %w", err)
	}
	return size.Load(), nil
}

func (fs *Filesystem) HasSpaceFor(size int64) error {
	if !fs.quota.CanFit(size) {
		return newFilesystemError(ErrCodeDiskSpace, nil)
	}
	return nil
}

// reserveDisk reserves space for a write that is about to happen, returning an
// error if there is not enough space available. Writes happening at the same time
// therefore cannot each use the space that is left. Every reservation must be
// followed by a call to releaseDisk once the write is finished.
func (fs *Filesystem) reserveDisk(size int64) error {
	if size <= 0 {
		return nil
	}

	fs.mu.Lock()
	defer fs.mu.Unlock()

	if err := fs.HasSpaceFor(size); err != nil {
		return err
	}
	fs.quota.Add(size)
	fs.reserved += size
	if fs.walking {
		fs.walkReserved += size
	}
	return nil
}

// releaseDisk finishes a write that reserved space with reserveDisk, replacing
// the reserved space with the amount the write actually changed the disk usage
// by.
func (fs *Filesystem) releaseDisk(reserved int64, used int64) {
	if reserved < 0 {
		reserved = 0
	}

	fs.mu.Lock()
	defer fs.mu.Unlock()

	fs.reserved -= reserved
	if fs.walking {
		fs.walkReserved = max(fs.walkReserved-reserved, 0)
		if used > 0 {
			fs.walkDirty = true
		}
	}
	fs.quota.Add(used - reserved)
}

func (fs *Filesystem) adjustDisk(size int64) int64 {
	if size == 0 {
		return fs.CachedUsage()
	}

	fs.mu.Lock()
	defer fs.mu.Unlock()

	if fs.walking && size > 0 {
		fs.walkDirty = true
	}
	return fs.quota.Add(size)
}
