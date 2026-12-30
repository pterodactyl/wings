package filesystem

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Writing through a link to a file outside the root fails and leaves that file
// unchanged.
func TestWriteThroughLinkOutsideRootFails(t *testing.T) {
	fs, rfs := NewFs()
	t.Cleanup(func() { _ = os.RemoveAll(rfs.root) })
	fs.SetDiskLimit(100)

	target := filepath.Join(rfs.root, "file.bin")
	require.NoError(t, os.WriteFile(target, nil, 0o644))
	require.NoError(t, os.Symlink(target, filepath.Join(rfs.root, "server", "link")))

	err := fs.Write("link", bytes.NewReader(make([]byte, 200)), 200, 0o644)
	require.ErrorIs(t, err, ErrBadPathResolution)

	content, err := os.ReadFile(target)
	require.NoError(t, err)
	require.Empty(t, content)
}

// Creating a directory where the name is a link to a directory outside the root
// fails.
func TestCreateDirectoryThroughLinkRefusesOutsideDirectory(t *testing.T) {
	fs, rfs := NewFs()
	t.Cleanup(func() { _ = os.RemoveAll(rfs.root) })

	outsideDir := filepath.Join(rfs.root, "outside-dir")
	require.NoError(t, os.Mkdir(outsideDir, 0o755))
	require.NoError(t, os.Symlink(outsideDir, filepath.Join(rfs.root, "server", "dir-link")))

	require.Error(t, fs.CreateDirectory("dir-link", "/"))
}

// newLinkedFilesystem returns a filesystem whose root holds symlinks to a
// directory and a file outside the root.
func newLinkedFilesystem(t *testing.T) (*Filesystem, string) {
	t.Helper()

	fs, rfs := NewFs()
	t.Cleanup(func() {
		_ = fs.Close()
		_ = os.RemoveAll(rfs.root)
	})

	outside := filepath.Join(rfs.root, "outside")
	require.NoError(t, os.MkdirAll(filepath.Join(outside, "sub"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(outside, "file.txt"), []byte("outside"), 0o644))
	require.NoError(t, os.Symlink(outside, filepath.Join(fs.Path(), "link")))
	require.NoError(t, os.Symlink(filepath.Join(outside, "file.txt"), filepath.Join(fs.Path(), "filelink")))
	return fs, outside
}

// Stat does not describe a file outside the root that a symlink points at,
// while still following symlinks that stay inside the root.
func TestStatLinkContainment(t *testing.T) {
	fs, _ := newLinkedFilesystem(t)

	for _, name := range []string{"link", "filelink"} {
		_, err := fs.Stat(name)
		require.ErrorIs(t, err, ErrBadPathResolution, name)
	}

	root := fs.Path()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "shared", "plugins"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "shared", "data.txt"), []byte("12345"), 0o644))
	require.NoError(t, os.Mkdir(filepath.Join(root, "server"), 0o755))
	require.NoError(t, os.Symlink("../shared/plugins", filepath.Join(root, "server", "plugins")))
	require.NoError(t, os.Symlink("shared/data.txt", filepath.Join(root, "rel-link")))

	st, err := fs.Stat("server/plugins")
	require.NoError(t, err)
	require.True(t, st.IsDir())

	st, err = fs.Stat("rel-link")
	require.NoError(t, err)
	require.Equal(t, int64(5), st.Size())
}

// Touch, File, MkdirAll, Chmod, and Delete never modify or traverse files
// outside the root via symlinks.
func TestOperationsThroughLinksStayContained(t *testing.T) {
	fs, outside := newLinkedFilesystem(t)
	require.NoError(t, os.WriteFile(filepath.Join(outside, "sub", "existing.txt"), []byte("outside"), 0o644))

	_, err := fs.Touch("link/sub/new.txt", os.O_RDWR|os.O_TRUNC)
	require.Error(t, err)
	require.NoFileExists(t, filepath.Join(outside, "sub", "new.txt"))

	_, _, err = fs.File("link/sub/existing.txt")
	require.Error(t, err)

	_, err = fs.Touch("link/sub/existing.txt", os.O_RDWR|os.O_TRUNC)
	require.Error(t, err)
	content, err := os.ReadFile(filepath.Join(outside, "sub", "existing.txt"))
	require.NoError(t, err)
	require.Equal(t, "outside", string(content))

	require.Error(t, fs.CreateDirectory("child", "link/newdir"))
	require.NoDirExists(t, filepath.Join(outside, "newdir"))

	require.Error(t, fs.Chmod("filelink", 0o600))
	st, err := os.Stat(filepath.Join(outside, "file.txt"))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o644), st.Mode().Perm())

	require.Error(t, fs.Delete("link/sub"))
	require.DirExists(t, filepath.Join(outside, "sub"))

	require.NoError(t, fs.Delete("link"))
	_, err = fs.Lstat("link")
	require.ErrorIs(t, err, os.ErrNotExist)
	require.FileExists(t, filepath.Join(outside, "file.txt"))
	require.DirExists(t, filepath.Join(outside, "sub"))
}

// If the server directory is deleted and recreated on disk, the Filesystem
// transparently reopens the new root directory.
func TestFilesystemReopensReplacedRoot(t *testing.T) {
	fs, rfs := NewFs()
	t.Cleanup(func() {
		_ = fs.Close()
		_ = os.RemoveAll(rfs.root)
	})

	rootPath := fs.Path()
	require.NoError(t, os.WriteFile(filepath.Join(rootPath, "old.txt"), []byte("old"), 0o644))
	_, _, err := fs.File("old.txt")
	require.NoError(t, err)

	// Replace the root directory on disk and expire the check interval.
	require.NoError(t, os.RemoveAll(rootPath))
	require.NoError(t, os.MkdirAll(rootPath, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(rootPath, "new.txt"), []byte("fresh"), 0o644))
	fs.checked.Store(time.Now().Add(-time.Second).UnixNano())

	f, _, err := fs.File("new.txt")
	require.NoError(t, err)
	defer f.Close()
	require.Equal(t, "fresh", getFileContent(f))
}
