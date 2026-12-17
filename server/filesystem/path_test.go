package filesystem

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Confirm symlinked files pointing outside the server root are blocked across
// write, directory creation, rename, and copy operations.
func TestFilesystem_Blocks_Symlinks(t *testing.T) {
	fs, rfs := NewFs()
	t.Cleanup(func() { _ = os.RemoveAll(rfs.root) })

	require.NoError(t, rfs.CreateServerFileFromString("/../malicious.txt", "external content"))
	require.NoError(t, os.Mkdir(filepath.Join(rfs.root, "/malicious_dir"), 0o777))
	require.NoError(t, os.Symlink(filepath.Join(rfs.root, "malicious.txt"), filepath.Join(rfs.root, "/server/symlinked.txt")))
	require.NoError(t, os.Symlink(filepath.Join(rfs.root, "malicious_does_not_exist.txt"), filepath.Join(rfs.root, "/server/symlinked_does_not_exist.txt")))
	require.NoError(t, os.Symlink(filepath.Join(rfs.root, "/server/symlinked_does_not_exist.txt"), filepath.Join(rfs.root, "/server/symlinked_does_not_exist2.txt")))
	require.NoError(t, os.Symlink(filepath.Join(rfs.root, "/malicious_dir"), filepath.Join(rfs.root, "/server/external_dir")))

	t.Run("Write", func(t *testing.T) {
		payload := []byte("testing")

		t.Run("cannot write to a file symlinked outside the root", func(t *testing.T) {
			err := fs.Write("symlinked.txt", bytes.NewReader(payload), int64(len(payload)), 0o644)
			require.ErrorIs(t, err, ErrBadPathResolution)
		})

		t.Run("cannot write to a non-existent file symlinked outside the root", func(t *testing.T) {
			err := fs.Write("symlinked_does_not_exist.txt", bytes.NewReader(payload), int64(len(payload)), 0o644)
			require.ErrorIs(t, err, ErrBadPathResolution)
		})

		t.Run("cannot write to chained symlinks with target that does not exist outside the root", func(t *testing.T) {
			err := fs.Write("symlinked_does_not_exist2.txt", bytes.NewReader(payload), int64(len(payload)), 0o644)
			require.ErrorIs(t, err, ErrBadPathResolution)
		})

		t.Run("cannot write a file to a directory symlinked outside the root", func(t *testing.T) {
			err := fs.Write("external_dir/foo.txt", bytes.NewReader(payload), int64(len(payload)), 0o644)
			require.ErrorIs(t, err, ErrBadPathResolution)
		})
	})

	t.Run("CreateDirectory", func(t *testing.T) {
		t.Run("cannot create a directory outside the root", func(t *testing.T) {
			err := fs.CreateDirectory("my_dir", "external_dir")
			require.ErrorIs(t, err, ErrBadPathResolution)
		})

		t.Run("cannot create a nested directory outside the root", func(t *testing.T) {
			err := fs.CreateDirectory("my/nested/dir", "external_dir/foo/bar")
			require.ErrorIs(t, err, ErrBadPathResolution)
		})
	})

	t.Run("Rename", func(t *testing.T) {
		t.Run("can rename a file symlinked outside the directory root", func(t *testing.T) {
			_, err := os.Lstat(filepath.Join(rfs.root, "server", "symlinked.txt"))
			require.NoError(t, err)
			require.NoError(t, fs.Rename("symlinked.txt", "foo.txt"))
			_, err = os.Lstat(filepath.Join(rfs.root, "server", "foo.txt"))
			require.NoError(t, err)
		})

		t.Run("can rename a symlinked directory outside the root", func(t *testing.T) {
			_, err := os.Lstat(filepath.Join(rfs.root, "server", "external_dir"))
			require.NoError(t, err)
			require.NoError(t, fs.Rename("external_dir", "foo"))
			_, err = os.Lstat(filepath.Join(rfs.root, "server", "foo"))
			require.NoError(t, err)
		})

		t.Run("cannot rename a file to a location outside the directory root", func(t *testing.T) {
			require.NoError(t, rfs.CreateServerFileFromString("my_file.txt", "internal content"))

			st, err := os.Lstat(filepath.Join(rfs.root, "server", "foo"))
			require.NoError(t, err)
			assert.NotZero(t, st.Mode()&os.ModeSymlink)

			err = fs.Rename("my_file.txt", "foo/my_file.txt")
			require.ErrorIs(t, err, ErrBadPathResolution)

			_, err = os.Lstat(filepath.Join(rfs.root, "malicious_dir", "my_file.txt"))
			assert.ErrorIs(t, err, os.ErrNotExist)
		})
	})

	t.Run("Copy", func(t *testing.T) {
		t.Run("cannot copy a file symlinked outside the directory root", func(t *testing.T) {
			err := fs.Copy("foo.txt")
			require.ErrorIs(t, err, ErrBadPathResolution)
		})
	})
}
