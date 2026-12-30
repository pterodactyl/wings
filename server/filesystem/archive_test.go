package filesystem

import (
	"context"
	iofs "io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/mholt/archives"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestArchive_Stream(t *testing.T) {
	fs, rfs := NewFs()
	t.Cleanup(func() { _ = os.RemoveAll(rfs.root) })

	t.Run("creates archive with intended files", func(t *testing.T) {
		t.Cleanup(func() { _ = fs.TruncateRootDirectory() })

		require.NoError(t, fs.CreateDirectory("test", "/"))
		require.NoError(t, fs.CreateDirectory("test2", "/"))

		for _, p := range []string{"test/file.txt", "test2/file.txt", "test_file.txt", "test_file.txt.old"} {
			r := strings.NewReader("hello, world!\n")
			require.NoError(t, fs.Write(p, r, r.Size(), 0o644))
		}

		a := &Archive{
			Filesystem: fs,
			Files: []string{
				"test",
				"test_file.txt",
			},
		}

		archivePath := filepath.Join(rfs.root, "archive.tar.gz")
		require.NoError(t, a.Create(context.Background(), archivePath))
		_, err := os.Stat(archivePath)
		require.NoError(t, err)

		genericFs, err := archives.FileSystem(context.Background(), archivePath, nil)
		require.NoError(t, err)
		afs, ok := genericFs.(iofs.ReadDirFS)
		require.True(t, ok)

		files, err := getFiles(afs, ".")
		require.NoError(t, err)

		expected := []string{
			"test_file.txt",
			"test/file.txt",
		}
		sort.Strings(expected)
		sort.Strings(files)
		assert.Equal(t, expected, files)
	})

	t.Run("treats regular expression metacharacters in ignore patterns literally", func(t *testing.T) {
		t.Cleanup(func() { _ = fs.TruncateRootDirectory() })

		require.NoError(t, fs.CreateDirectory("world (copy)", "/"))
		require.NoError(t, fs.CreateDirectory("logs", "/"))
		for _, name := range []string{"world (copy)/level.dat", "logs/latest.log", "server.jar"} {
			r := strings.NewReader("hello, world!\n")
			require.NoError(t, fs.Write(name, r, r.Size(), 0o644))
		}

		a := &Archive{
			Filesystem: fs,
			Ignore:     "world (copy)/\n*.log\n",
		}

		archivePath := filepath.Join(rfs.root, "archive.tar.gz")
		require.NoError(t, a.Create(context.Background(), archivePath))

		genericFs, err := archives.FileSystem(context.Background(), archivePath, nil)
		require.NoError(t, err)
		afs, ok := genericFs.(iofs.ReadDirFS)
		require.True(t, ok)

		files, err := getFiles(afs, ".")
		require.NoError(t, err)
		assert.Equal(t, []string{"server.jar"}, files)
	})

	t.Run("rejects an ignore list that exceeds the limits", func(t *testing.T) {
		t.Cleanup(func() { _ = fs.TruncateRootDirectory() })

		r := strings.NewReader("hello, world!\n")
		require.NoError(t, fs.Write("server.jar", r, r.Size(), 0o644))

		a := &Archive{
			Filesystem: fs,
			Ignore:     strings.Repeat("*a", MaxIgnorePatternWildcards+1),
		}

		archivePath := filepath.Join(rfs.root, "archive.tar.gz")
		require.Error(t, a.Create(context.Background(), archivePath))
	})
}

func getFiles(f iofs.ReadDirFS, name string) ([]string, error) {
	var v []string

	entries, err := f.ReadDir(name)
	if err != nil {
		return nil, err
	}

	for _, e := range entries {
		entryName := e.Name()
		if name != "." {
			entryName = filepath.Join(name, entryName)
		}

		if e.IsDir() {
			files, err := getFiles(f, entryName)
			if err != nil {
				return nil, err
			}

			if files == nil {
				return nil, nil
			}

			v = append(v, files...)
			continue
		}

		v = append(v, entryName)
	}

	return v, nil
}
