package filesystem

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Given an archive named test.{ext}, with the following file structure:
//
//	test/
//	|──inside/
//	|────finside.txt
//	|──outside.txt
//
// this test ensures that it's being decompressed as expected.
func TestFilesystem_DecompressFile(t *testing.T) {
	fs, rfs := NewFs()
	t.Cleanup(func() { _ = os.RemoveAll(rfs.root) })

	for _, ext := range []string{"zip", "rar", "tar", "tar.gz"} {
		t.Run("decompress "+ext, func(t *testing.T) {
			t.Cleanup(func() { _ = fs.TruncateRootDirectory() })

			c, err := os.ReadFile("./testdata/test." + ext)
			require.NoError(t, err)
			require.NoError(t, rfs.CreateServerFile("./test."+ext, c))

			require.NoError(t, fs.DecompressFile(context.Background(), "/", "test."+ext))

			_, err = rfs.StatServerFile("test/outside.txt")
			require.NoError(t, err)

			st, err := rfs.StatServerFile("test/inside")
			require.NoError(t, err)
			assert.True(t, st.IsDir())

			st, err = rfs.StatServerFile("test/inside/finside.txt")
			require.NoError(t, err)
			assert.False(t, st.IsDir())
		})
	}
}

// Empty directories have no file to create them implicitly, so extraction must
// create them explicitly or they are dropped.
func TestFilesystem_DecompressFileEmptyDirectory(t *testing.T) {
	fs, rfs := NewFs()
	t.Cleanup(func() { _ = os.RemoveAll(rfs.root) })

	tests := []struct {
		name  string
		build func() ([]byte, error)
	}{
		{"empty.zip", zipWithEmptyDir},
		{"empty.tar.gz", tarGzWithEmptyDir},
	}

	for _, tc := range tests {
		t.Run("preserves empty directory in "+tc.name, func(t *testing.T) {
			t.Cleanup(func() { _ = fs.TruncateRootDirectory() })

			content, err := tc.build()
			require.NoError(t, err)
			require.NoError(t, rfs.CreateServerFile("./"+tc.name, content))

			require.NoError(t, fs.DecompressFile(context.Background(), "/", tc.name))

			st, err := rfs.StatServerFile("empty")
			require.NoError(t, err)
			assert.True(t, st.IsDir())

			_, err = rfs.StatServerFile("outside.txt")
			require.NoError(t, err)
		})
	}
}

// deepArchive builds a zip or tar.gz archive holding the given number of files,
// all nested in the same deep directory.
func deepArchive(format string, entries int, depth int) ([]byte, error) {
	var buf bytes.Buffer
	prefix := strings.Repeat("a/", depth)
	content := []byte("hello")
	if format == "zip" {
		zw := zip.NewWriter(&buf)
		for i := 0; i < entries; i++ {
			w, err := zw.Create(prefix + "f" + strconv.Itoa(i) + ".txt")
			if err != nil {
				return nil, err
			}
			if _, err := w.Write(content); err != nil {
				return nil, err
			}
		}
		if err := zw.Close(); err != nil {
			return nil, err
		}
		return buf.Bytes(), nil
	}
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	for i := 0; i < entries; i++ {
		h := &tar.Header{Name: prefix + "f" + strconv.Itoa(i) + ".txt", Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(content)), Format: tar.FormatPAX}
		if err := tw.WriteHeader(h); err != nil {
			return nil, err
		}
		if _, err := tw.Write(content); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// Checking the size of an archive takes time in proportion to the archive, however
// deeply nested its entries are.
func TestFilesystem_SpaceAvailableForDecompressionDeepArchive(t *testing.T) {
	fs, rfs := NewFs()
	t.Cleanup(func() { _ = os.RemoveAll(rfs.root) })

	reset := func(t *testing.T) {
		t.Cleanup(func() {
			fs.SetDiskLimit(0)
			_ = fs.TruncateRootDirectory()
		})
	}

	for _, ext := range []string{"zip", "rar", "tar", "tar.gz"} {
		t.Run("reads files in "+ext, func(t *testing.T) {
			reset(t)
			c, err := os.ReadFile("./testdata/test." + ext)
			require.NoError(t, err)
			require.NoError(t, rfs.CreateServerFile("./test."+ext, c))

			fs.SetDiskLimit(1024 * 1024 * 1024)
			require.NoError(t, fs.SpaceAvailableForDecompression(context.Background(), "/", "test."+ext))
		})
	}

	for _, format := range []string{"zip", "tar.gz"} {
		t.Run("rejects "+format+" exceeding available space", func(t *testing.T) {
			reset(t)
			b, err := deepArchive(format, 10, 1)
			require.NoError(t, err)
			require.NoError(t, rfs.CreateServerFile("full."+format, b))

			usage, err := fs.DiskUsage(false)
			require.NoError(t, err)
			fs.SetDiskLimit(usage + 49)
			err = fs.SpaceAvailableForDecompression(context.Background(), "/", "full."+format)
			assert.True(t, IsErrorCode(err, ErrCodeDiskSpace))

			fs.SetDiskLimit(usage + 50)
			require.NoError(t, fs.SpaceAvailableForDecompression(context.Background(), "/", "full."+format))
		})

		t.Run("checks deeply nested entries in "+format+" in linear time", func(t *testing.T) {
			reset(t)
			fs.SetDiskLimit(1024 * 1024 * 1024)

			b, err := deepArchive(format, 400, 2000)
			require.NoError(t, err)
			require.NoError(t, rfs.CreateServerFile("deep."+format, b))

			start := time.Now()
			require.NoError(t, fs.SpaceAvailableForDecompression(context.Background(), "/", "deep."+format))
			assert.LessOrEqual(t, time.Since(start), time.Second, "checking deeply nested archive took too long")
		})

		t.Run("rejects entries in "+format+" with names that are too long", func(t *testing.T) {
			reset(t)
			fs.SetDiskLimit(1024 * 1024 * 1024)

			b, err := deepArchive(format, 1, 4000)
			require.NoError(t, err)
			require.NoError(t, rfs.CreateServerFile("long."+format, b))

			require.Error(t, fs.SpaceAvailableForDecompression(context.Background(), "/", "long."+format))
		})
	}
}

// zipWithEmptyDir builds a zip holding one file and an empty directory ("empty/").
func zipWithEmptyDir() ([]byte, error) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)

	dh := &zip.FileHeader{Name: "empty/"}
	dh.SetMode(os.ModeDir | 0o755)
	if _, err := zw.CreateHeader(dh); err != nil {
		return nil, err
	}

	w, err := zw.Create("outside.txt")
	if err != nil {
		return nil, err
	}
	if _, err := w.Write([]byte("hello")); err != nil {
		return nil, err
	}

	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// tarGzWithEmptyDir builds a tar.gz holding one file and an empty directory ("empty/").
func tarGzWithEmptyDir() ([]byte, error) {
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)

	if err := tw.WriteHeader(&tar.Header{Name: "empty/", Typeflag: tar.TypeDir, Mode: 0o755}); err != nil {
		return nil, err
	}

	content := []byte("hello")
	if err := tw.WriteHeader(&tar.Header{Name: "outside.txt", Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(content))}); err != nil {
		return nil, err
	}
	if _, err := tw.Write(content); err != nil {
		return nil, err
	}

	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func TestFilesystem_DecompressRejectsLzip(t *testing.T) {
	fs, rfs := NewFs()
	t.Cleanup(func() { _ = os.RemoveAll(rfs.root) })

	data := make([]byte, 4<<20)
	copy(data, "LZIP\x01\x16")
	require.NoError(t, rfs.CreateServerFile("./big.lz", data))

	err := fs.DecompressFile(context.Background(), "/", "big.lz")
	assert.True(t, IsErrorCode(err, ErrCodeUnknownArchive))

	fs.SetDiskLimit(1 << 30)
	err = fs.SpaceAvailableForDecompression(context.Background(), "/", "big.lz")
	assert.True(t, IsErrorCode(err, ErrCodeUnknownArchive))
}
