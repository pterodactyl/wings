package filesystem

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"math"
	"os"
	"path/filepath"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pterodactyl/wings/config"
	"github.com/pterodactyl/wings/internal/ufs"
)

func NewFs() (*Filesystem, *rootFs) {
	config.Set(&config.Configuration{
		AuthenticationToken: "abc",
		System: config.SystemConfiguration{
			RootDirectory:     "/server",
			DiskCheckInterval: 150,
		},
	})

	tmpDir, err := os.MkdirTemp(os.TempDir(), "pterodactyl")
	if err != nil {
		panic(err)
	}

	rfs := rootFs{root: tmpDir}

	p := filepath.Join(tmpDir, "server")
	if err := os.Mkdir(p, 0o755); err != nil {
		panic(err)
	}

	fs, _ := New(p, 0, []string{})
	fs.isTest = true
	if err := fs.TruncateRootDirectory(); err != nil {
		panic(err)
	}

	return fs, &rfs
}

type rootFs struct {
	root string
}

func getFileContent(file ufs.File) string {
	var w bytes.Buffer
	if _, err := bufio.NewReader(file).WriteTo(&w); err != nil {
		panic(err)
	}
	return w.String()
}

func (rfs *rootFs) CreateServerFile(p string, c []byte) error {
	f, err := os.Create(filepath.Join(rfs.root, "server", p))
	if err == nil {
		_, _ = f.Write(c)
		_ = f.Close()
	}
	return err
}

func (rfs *rootFs) CreateServerFileFromString(p string, c string) error {
	return rfs.CreateServerFile(p, []byte(c))
}

func (rfs *rootFs) StatServerFile(p string) (os.FileInfo, error) {
	return os.Stat(filepath.Join(rfs.root, "server", p))
}

func TestFilesystem_Openfile(t *testing.T) {
	fs, rfs := NewFs()
	t.Cleanup(func() { _ = os.RemoveAll(rfs.root) })

	t.Run("returns not exist error when file does not exist", func(t *testing.T) {
		t.Cleanup(func() { _ = fs.TruncateRootDirectory() })
		_, _, err := fs.File("foo/bar.txt")
		require.ErrorIs(t, err, ufs.ErrNotExist)
	})

	t.Run("returns file stat information", func(t *testing.T) {
		t.Cleanup(func() { _ = fs.TruncateRootDirectory() })
		require.NoError(t, rfs.CreateServerFile("foo.txt", []byte("hello world")))

		f, st, err := fs.File("foo.txt")
		require.NoError(t, err)
		defer f.Close()
		assert.Equal(t, "foo.txt", st.Name())
		assert.NotNil(t, f)
	})
}

func TestFilesystem_Touch(t *testing.T) {
	fs, rfs := NewFs()
	t.Cleanup(func() { _ = os.RemoveAll(rfs.root) })

	reset := func(t *testing.T) {
		t.Cleanup(func() {
			fs.SetDiskLimit(0)
			_ = fs.TruncateRootDirectory()
		})
	}

	t.Run("enforces disk limits while writing to the returned handle", func(t *testing.T) {
		reset(t)
		fs.SetDiskLimit(10)

		f, err := fs.Touch("quota.txt", ufs.O_RDWR|ufs.O_TRUNC)
		require.NoError(t, err)
		defer f.Close()

		n, err := f.WriteAt([]byte("1234567890"), 0)
		require.NoError(t, err)
		assert.Equal(t, 10, n)
		assert.Equal(t, int64(10), fs.CachedUsage())

		n, err = f.WriteAt([]byte("1"), 10)
		require.Error(t, err)
		assert.Equal(t, 0, n)
		assert.True(t, IsErrorCode(err, ErrCodeDiskSpace))
		assert.Equal(t, int64(10), fs.CachedUsage())
	})

	t.Run("enforces disk limits while sequentially writing to the returned handle", func(t *testing.T) {
		reset(t)
		fs.SetDiskLimit(10)

		f, err := fs.Touch("quota.txt", ufs.O_RDWR|ufs.O_TRUNC)
		require.NoError(t, err)
		defer f.Close()

		n, err := f.Write([]byte("1234567890"))
		require.NoError(t, err)
		assert.Equal(t, 10, n)

		n, err = f.Write([]byte("1"))
		require.Error(t, err)
		assert.Equal(t, 0, n)
		assert.True(t, IsErrorCode(err, ErrCodeDiskSpace))
		assert.Equal(t, int64(10), fs.CachedUsage())
	})

	t.Run("updates disk usage when a truncated file is closed smaller", func(t *testing.T) {
		reset(t)
		r := bytes.NewReader([]byte("1234567890"))
		require.NoError(t, fs.Write("quota.txt", r, r.Size(), 0o644))
		assert.Equal(t, int64(10), fs.CachedUsage())

		f, err := fs.Touch("quota.txt", ufs.O_RDWR|ufs.O_TRUNC)
		require.NoError(t, err)

		n, err := f.WriteAt([]byte("1234"), 0)
		require.NoError(t, err)
		assert.Equal(t, 4, n)

		require.NoError(t, f.Close())
		assert.Equal(t, int64(4), fs.CachedUsage())
	})

	t.Run("does not reset disk usage after a failed huge-offset write", func(t *testing.T) {
		reset(t)
		const usage = int64(5 * 1024 * 1024)
		fs.SetDiskLimit(10 * 1024 * 1024)
		fs.unixFS.SetUsage(usage)

		f, err := fs.Touch("quota.txt", ufs.O_RDWR|ufs.O_TRUNC)
		require.NoError(t, err)

		n, err := f.WriteAt([]byte("x"), math.MaxInt64)
		require.Error(t, err)
		assert.Equal(t, 0, n)

		require.NoError(t, f.Close())
		assert.Equal(t, usage, fs.CachedUsage())
	})
}

func TestFilesystem_Writefile(t *testing.T) {
	fs, rfs := NewFs()
	t.Cleanup(func() { _ = os.RemoveAll(rfs.root) })

	reset := func(t *testing.T) {
		t.Cleanup(func() {
			fs.SetDiskLimit(0)
			_ = fs.TruncateRootDirectory()
		})
	}

	t.Run("can create a new file", func(t *testing.T) {
		reset(t)
		r := bytes.NewReader([]byte("test file content"))
		assert.Equal(t, int64(0), fs.CachedUsage())

		require.NoError(t, fs.Write("test.txt", r, r.Size(), 0o644))

		f, _, err := fs.File("test.txt")
		require.NoError(t, err)
		defer f.Close()
		assert.Equal(t, "test file content", getFileContent(f))
		assert.Equal(t, r.Size(), fs.CachedUsage())
	})

	t.Run("can create a new file inside a nested directory with leading slash", func(t *testing.T) {
		reset(t)
		r := bytes.NewReader([]byte("test file content"))
		require.NoError(t, fs.Write("/some/nested/test.txt", r, r.Size(), 0o644))

		f, _, err := fs.File("/some/nested/test.txt")
		require.NoError(t, err)
		defer f.Close()
		assert.Equal(t, "test file content", getFileContent(f))
	})

	t.Run("can create a new file inside a nested directory without a trailing slash", func(t *testing.T) {
		reset(t)
		r := bytes.NewReader([]byte("test file content"))
		require.NoError(t, fs.Write("some/../foo/bar/test.txt", r, r.Size(), 0o644))

		f, _, err := fs.File("foo/bar/test.txt")
		require.NoError(t, err)
		defer f.Close()
		assert.Equal(t, "test file content", getFileContent(f))
	})

	t.Run("cannot create a file outside the root directory", func(t *testing.T) {
		reset(t)
		r := bytes.NewReader([]byte("test file content"))
		err := fs.Write("/some/../foo/../../test.txt", r, r.Size(), 0o644)
		require.ErrorIs(t, err, ufs.ErrBadPathResolution)
	})

	t.Run("cannot write a file that exceeds the disk limits", func(t *testing.T) {
		reset(t)
		fs.SetDiskLimit(1024)

		b := make([]byte, 1025)
		_, err := rand.Read(b)
		require.NoError(t, err)

		r := bytes.NewReader(b)
		err = fs.Write("test.txt", r, int64(len(b)), 0o644)
		require.Error(t, err)
		assert.True(t, IsErrorCode(err, ErrCodeDiskSpace))
	})

	t.Run("cannot write a file whose claimed size overflows the quota check", func(t *testing.T) {
		reset(t)
		fs.SetDiskLimit(1024)
		fs.unixFS.SetUsage(1)

		r := bytes.NewReader([]byte("small body"))
		err := fs.Write("overflow.txt", r, math.MaxInt64, 0o644)
		require.Error(t, err)
		assert.True(t, IsErrorCode(err, ErrCodeDiskSpace))

		_, err = rfs.StatServerFile("overflow.txt")
		assert.ErrorIs(t, err, os.ErrNotExist)
	})

	t.Run("truncates the file when writing new contents", func(t *testing.T) {
		reset(t)
		r := bytes.NewReader([]byte("original data"))
		require.NoError(t, fs.Write("test.txt", r, r.Size(), 0o644))

		r = bytes.NewReader([]byte("new data"))
		require.NoError(t, fs.Write("test.txt", r, r.Size(), 0o644))

		f, _, err := fs.File("test.txt")
		require.NoError(t, err)
		defer f.Close()
		assert.Equal(t, "new data", getFileContent(f))
	})
}

func TestFilesystem_CreateDirectory(t *testing.T) {
	fs, rfs := NewFs()
	t.Cleanup(func() { _ = os.RemoveAll(rfs.root) })

	reset := func(t *testing.T) {
		t.Cleanup(func() { _ = fs.TruncateRootDirectory() })
	}

	t.Run("should create missing directories automatically", func(t *testing.T) {
		reset(t)
		require.NoError(t, fs.CreateDirectory("test", "foo/bar/baz"))

		st, err := rfs.StatServerFile("foo/bar/baz/test")
		require.NoError(t, err)
		assert.True(t, st.IsDir())
		assert.Equal(t, "test", st.Name())
	})

	t.Run("should work with leading and trailing slashes", func(t *testing.T) {
		reset(t)
		require.NoError(t, fs.CreateDirectory("test", "/foozie/barzie/bazzy/"))

		st, err := rfs.StatServerFile("foozie/barzie/bazzy/test")
		require.NoError(t, err)
		assert.True(t, st.IsDir())
		assert.Equal(t, "test", st.Name())
	})

	t.Run("should not allow the creation of directories outside the root", func(t *testing.T) {
		reset(t)
		err := fs.CreateDirectory("test", "e/../../something")
		require.ErrorIs(t, err, ufs.ErrBadPathResolution)
	})

	t.Run("should not increment the disk usage", func(t *testing.T) {
		reset(t)
		require.NoError(t, fs.CreateDirectory("test", "/"))
		assert.Equal(t, int64(0), fs.CachedUsage())
	})
}

func TestFilesystem_Rename(t *testing.T) {
	fs, rfs := NewFs()
	t.Cleanup(func() { _ = os.RemoveAll(rfs.root) })

	setup := func(t *testing.T) {
		require.NoError(t, rfs.CreateServerFileFromString("source.txt", "text content"))
		t.Cleanup(func() { _ = fs.TruncateRootDirectory() })
	}

	t.Run("returns an error if the target already exists", func(t *testing.T) {
		setup(t)
		require.NoError(t, rfs.CreateServerFileFromString("target.txt", "target content"))
		require.ErrorIs(t, fs.Rename("source.txt", "target.txt"), ufs.ErrExist)
	})

	t.Run("returns an error if the final destination is the root directory", func(t *testing.T) {
		setup(t)
		require.ErrorIs(t, fs.Rename("source.txt", "/"), ufs.ErrBadPathResolution)
	})

	t.Run("returns an error if the source destination is the root directory", func(t *testing.T) {
		setup(t)
		require.ErrorIs(t, fs.Rename("/", "target.txt"), ufs.ErrBadPathResolution)
	})

	t.Run("does not allow renaming to a location outside the root", func(t *testing.T) {
		setup(t)
		require.ErrorIs(t, fs.Rename("source.txt", "../target.txt"), ufs.ErrBadPathResolution)
	})

	t.Run("does not allow renaming from a location outside the root", func(t *testing.T) {
		setup(t)
		require.NoError(t, rfs.CreateServerFileFromString("/../ext-source.txt", "target content"))
		require.ErrorIs(t, fs.Rename("/../ext-source.txt", "target.txt"), ufs.ErrBadPathResolution)
	})

	t.Run("allows a file to be renamed", func(t *testing.T) {
		setup(t)
		require.NoError(t, fs.Rename("source.txt", "target.txt"))

		_, err := rfs.StatServerFile("source.txt")
		assert.ErrorIs(t, err, ufs.ErrNotExist)

		st, err := rfs.StatServerFile("target.txt")
		require.NoError(t, err)
		assert.Equal(t, "target.txt", st.Name())
		assert.NotZero(t, st.Size())
	})

	t.Run("allows a folder to be renamed", func(t *testing.T) {
		setup(t)
		require.NoError(t, os.Mkdir(filepath.Join(rfs.root, "/server/source_dir"), 0o755))
		require.NoError(t, fs.Rename("source_dir", "target_dir"))

		_, err := rfs.StatServerFile("source_dir")
		assert.ErrorIs(t, err, ufs.ErrNotExist)

		st, err := rfs.StatServerFile("target_dir")
		require.NoError(t, err)
		assert.True(t, st.IsDir())
	})

	t.Run("returns an error if the source does not exist", func(t *testing.T) {
		setup(t)
		require.ErrorIs(t, fs.Rename("missing.txt", "target.txt"), ufs.ErrNotExist)
	})

	t.Run("creates directories if they are missing", func(t *testing.T) {
		setup(t)
		require.NoError(t, fs.Rename("source.txt", "nested/folder/target.txt"))

		st, err := rfs.StatServerFile("nested/folder/target.txt")
		require.NoError(t, err)
		assert.Equal(t, "target.txt", st.Name())
	})
}

func TestFilesystem_Copy(t *testing.T) {
	fs, rfs := NewFs()
	t.Cleanup(func() { _ = os.RemoveAll(rfs.root) })

	setup := func(t *testing.T) {
		require.NoError(t, rfs.CreateServerFileFromString("source.txt", "text content"))
		fs.unixFS.SetUsage(int64(utf8.RuneCountInString("test content")))
		t.Cleanup(func() {
			fs.SetDiskLimit(0)
			_ = fs.TruncateRootDirectory()
		})
	}

	t.Run("returns an error if the source does not exist", func(t *testing.T) {
		setup(t)
		require.ErrorIs(t, fs.Copy("foo.txt"), ufs.ErrNotExist)
	})

	t.Run("returns an error if the source is outside the root", func(t *testing.T) {
		setup(t)
		require.NoError(t, rfs.CreateServerFileFromString("/../ext-source.txt", "text content"))
		require.ErrorIs(t, fs.Copy("../ext-source.txt"), ufs.ErrBadPathResolution)
	})

	t.Run("returns an error if the source directory is outside the root", func(t *testing.T) {
		setup(t)
		require.NoError(t, os.MkdirAll(filepath.Join(rfs.root, "nested/in/dir"), 0o755))
		require.NoError(t, rfs.CreateServerFileFromString("/../nested/in/dir/ext-source.txt", "external content"))

		require.ErrorIs(t, fs.Copy("../nested/in/dir/ext-source.txt"), ufs.ErrBadPathResolution)
		require.ErrorIs(t, fs.Copy("nested/in/../../../nested/in/dir/ext-source.txt"), ufs.ErrBadPathResolution)
	})

	t.Run("returns an error if the source is a directory", func(t *testing.T) {
		setup(t)
		require.NoError(t, os.Mkdir(filepath.Join(rfs.root, "server/dir"), 0o755))
		require.ErrorIs(t, fs.Copy("dir"), ufs.ErrNotExist)
	})

	t.Run("returns an error if there is not space to copy the file", func(t *testing.T) {
		setup(t)
		fs.SetDiskLimit(2)

		err := fs.Copy("source.txt")
		require.Error(t, err)
		assert.True(t, IsErrorCode(err, ErrCodeDiskSpace))
	})

	t.Run("creates a copy of the file and increments disk used", func(t *testing.T) {
		setup(t)
		before := fs.CachedUsage()

		require.NoError(t, fs.Copy("source.txt"))

		st, err := rfs.StatServerFile("source.txt")
		require.NoError(t, err)
		_, err = rfs.StatServerFile("source copy.txt")
		require.NoError(t, err)
		assert.Equal(t, before+st.Size(), fs.CachedUsage())
	})

	t.Run("creates a copy with suffix if a copy already exists", func(t *testing.T) {
		setup(t)
		require.NoError(t, fs.Copy("source.txt"))
		require.NoError(t, fs.Copy("source.txt"))

		for _, name := range []string{"source.txt", "source copy.txt", "source copy 1.txt"} {
			_, err := rfs.StatServerFile(name)
			require.NoError(t, err)
		}
		assert.Equal(t, int64(utf8.RuneCountInString("test content"))*3, fs.CachedUsage())
	})

	t.Run("creates a copy inside of a directory", func(t *testing.T) {
		setup(t)
		require.NoError(t, os.MkdirAll(filepath.Join(rfs.root, "/server/nested/in/dir"), 0o755))
		require.NoError(t, rfs.CreateServerFileFromString("nested/in/dir/source.txt", "test content"))

		require.NoError(t, fs.Copy("nested/in/dir/source.txt"))
		_, err := rfs.StatServerFile("nested/in/dir/source.txt")
		require.NoError(t, err)
		_, err = rfs.StatServerFile("nested/in/dir/source copy.txt")
		require.NoError(t, err)
	})
}

func TestFilesystem_Delete(t *testing.T) {
	fs, rfs := NewFs()
	t.Cleanup(func() { _ = os.RemoveAll(rfs.root) })

	setup := func(t *testing.T) {
		require.NoError(t, rfs.CreateServerFileFromString("source.txt", "test content"))
		fs.unixFS.SetUsage(int64(utf8.RuneCountInString("test content")))
		t.Cleanup(func() { _ = fs.TruncateRootDirectory() })
	}

	t.Run("does not delete files outside the root directory", func(t *testing.T) {
		setup(t)
		require.NoError(t, rfs.CreateServerFileFromString("/../ext-source.txt", "external content"))
		require.ErrorIs(t, fs.Delete("../ext-source.txt"), ufs.ErrBadPathResolution)
	})

	t.Run("does not allow the deletion of the root directory", func(t *testing.T) {
		setup(t)
		require.ErrorIs(t, fs.Delete("/"), ufs.ErrBadPathResolution)
	})

	t.Run("does not return an error if the target does not exist", func(t *testing.T) {
		setup(t)
		require.NoError(t, fs.Delete("missing.txt"))
		st, err := rfs.StatServerFile("source.txt")
		require.NoError(t, err)
		assert.Equal(t, "source.txt", st.Name())
	})

	t.Run("deletes files and subtracts their size from disk usage", func(t *testing.T) {
		setup(t)
		require.NoError(t, fs.Delete("source.txt"))
		_, err := rfs.StatServerFile("source.txt")
		assert.ErrorIs(t, err, ufs.ErrNotExist)
		assert.Equal(t, int64(0), fs.CachedUsage())
	})

	t.Run("deletes all items inside a directory if the directory is deleted", func(t *testing.T) {
		setup(t)
		sources := []string{
			"foo/source.txt",
			"foo/bar/source.txt",
			"foo/bar/baz/source.txt",
		}
		require.NoError(t, os.MkdirAll(filepath.Join(rfs.root, "/server/foo/bar/baz"), 0o755))
		for _, s := range sources {
			require.NoError(t, rfs.CreateServerFileFromString(s, "test content"))
		}
		fs.unixFS.SetUsage(int64(utf8.RuneCountInString("test content") * 3))

		require.NoError(t, fs.Delete("foo"))
		assert.Equal(t, int64(0), fs.unixFS.Usage())
		for _, s := range sources {
			_, err := rfs.StatServerFile(s)
			assert.ErrorIs(t, err, ufs.ErrNotExist)
		}
	})

	t.Run("deletes a symlink but not its target within the root directory", func(t *testing.T) {
		setup(t)
		require.NoError(t, os.Symlink(filepath.Join(rfs.root, "server/source.txt"), filepath.Join(rfs.root, "server/symlink.txt")))
		require.NoError(t, fs.Delete("symlink.txt"))

		_, err := os.Lstat(filepath.Join(rfs.root, "server/symlink.txt"))
		assert.Error(t, err)
		_, err = os.Lstat(filepath.Join(rfs.root, "server/source.txt"))
		require.NoError(t, err)
	})

	t.Run("does not delete files symlinked outside of the root directory", func(t *testing.T) {
		setup(t)
		require.NoError(t, rfs.CreateServerFileFromString("/../source.txt", "test content"))
		require.NoError(t, os.Symlink(filepath.Join(rfs.root, "source.txt"), filepath.Join(rfs.root, "/server/symlink.txt")))

		require.NoError(t, fs.Delete("symlink.txt"))
		_, err := os.Lstat(filepath.Join(rfs.root, "source.txt"))
		require.NoError(t, err)
	})

	t.Run("does not delete files symlinked through a directory outside of the root directory", func(t *testing.T) {
		setup(t)
		require.NoError(t, os.Mkdir(filepath.Join(rfs.root, "foo"), 0o755))
		require.NoError(t, rfs.CreateServerFileFromString("/../foo/source.txt", "test content"))
		require.NoError(t, os.Symlink(filepath.Join(rfs.root, "foo"), filepath.Join(rfs.root, "server/symlink")))

		require.ErrorIs(t, fs.Delete("symlink/source.txt"), ufs.ErrBadPathResolution)
		_, err := os.Lstat(filepath.Join(rfs.root, "foo/source.txt"))
		require.NoError(t, err)
	})

	t.Run("returns an error when deleting a non-existent file symlinked through an external directory", func(t *testing.T) {
		setup(t)
		require.NoError(t, os.Mkdir(filepath.Join(rfs.root, "foo2"), 0o755))
		require.NoError(t, os.Symlink(filepath.Join(rfs.root, "foo2"), filepath.Join(rfs.root, "server/symlink")))

		require.ErrorIs(t, fs.Delete("symlink/source.txt"), ufs.ErrBadPathResolution)
	})
}
