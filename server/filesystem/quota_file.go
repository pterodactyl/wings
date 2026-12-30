package filesystem

import (
	"io"
	"math"
	"os"
	"sync"
)

// File is an open file handle returned by Filesystem write operations.
type File interface {
	io.ReadWriteCloser
	io.ReaderAt
	io.WriterAt
	io.Seeker
	Stat() (os.FileInfo, error)
	Truncate(size int64) error
	Name() string
}

type quotaFile struct {
	*os.File

	fs   *Filesystem
	mu   sync.Mutex
	size int64
}

func newQuotaFile(fs *Filesystem, file *os.File, size int64) *quotaFile {
	return &quotaFile{File: file, fs: fs, size: size}
}

func (f *quotaFile) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return f.File.Write(p)
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	off, err := f.File.Seek(0, io.SeekCurrent)
	if err != nil {
		return 0, err
	}

	return f.writeAtLocked(p, off, func() (int, error) {
		return f.File.Write(p)
	})
}

func (f *quotaFile) WriteAt(p []byte, off int64) (int, error) {
	if off < 0 || len(p) == 0 {
		return f.File.WriteAt(p, off)
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	return f.writeAtLocked(p, off, func() (int, error) {
		return f.File.WriteAt(p, off)
	})
}

func (f *quotaFile) writeAtLocked(p []byte, off int64, write func() (int, error)) (int, error) {
	previousSize := f.size
	end, ok := quotaWriteEnd(off, len(p))
	if !ok {
		return 0, newFilesystemError(ErrCodeDiskSpace, nil)
	}
	reserved := end - previousSize
	if reserved > 0 {
		if err := f.fs.reserveDisk(reserved); err != nil {
			return 0, err
		}
	}

	n, err := write()
	writtenEnd := previousSize
	if n > 0 {
		writtenEnd, _ = quotaWriteEnd(off, n)
		if writtenEnd > previousSize {
			f.size = writtenEnd
		}
	}

	if reserved > 0 {
		actual := int64(0)
		if writtenEnd > previousSize {
			actual = writtenEnd - previousSize
		}
		f.fs.releaseDisk(reserved, actual)
	}

	return n, err
}

// CheckSize returns an error if growing the file to size bytes would exceed the
// disk limit.
func (f *quotaFile) CheckSize(size int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if size <= f.size {
		return nil
	}
	return f.fs.HasSpaceFor(size - f.size)
}

func quotaWriteEnd(off int64, size int) (int64, bool) {
	if size < 0 || off > math.MaxInt64-int64(size) {
		return 0, false
	}
	return off + int64(size), true
}

func (f *quotaFile) ReadFrom(r io.Reader) (int64, error) {
	return io.Copy(quotaFileWriter{file: f}, r)
}

func (f *quotaFile) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()

	st, statErr := f.File.Stat()
	closeErr := f.File.Close()
	if statErr == nil {
		f.fs.adjustDisk(st.Size() - f.size)
	}
	if statErr != nil {
		return statErr
	}
	return closeErr
}

type quotaFileWriter struct {
	file *quotaFile
}

func (w quotaFileWriter) Write(p []byte) (int, error) {
	return w.file.Write(p)
}
