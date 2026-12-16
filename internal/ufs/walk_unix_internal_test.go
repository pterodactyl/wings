//go:build unix

package ufs

import (
	"bytes"
	"testing"

	"golang.org/x/sys/unix"
)

func TestNameFromDirentBounds(t *testing.T) {
	t.Parallel()

	t.Run("normal null-terminated name", func(t *testing.T) {
		var de unix.Dirent
		copyBytes := []byte("example.txt\x00")
		for i, b := range copyBytes {
			de.Name[i] = int8(b)
		}
		de.Reclen = uint16(nameOffset + len(copyBytes) + 4)

		if got := string(nameFromDirent(&de)); got != "example.txt" {
			t.Fatalf("expected example.txt, got %q", got)
		}
	})

	t.Run("maximum 255 byte name", func(t *testing.T) {
		var de unix.Dirent
		want := bytes.Repeat([]byte{'a'}, 255)
		for i, b := range want {
			de.Name[i] = int8(b)
		}
		de.Name[255] = 0
		de.Reclen = uint16(nameOffset + 256 + 8)

		if got := nameFromDirent(&de); !bytes.Equal(got, want) {
			t.Fatalf("expected %d-byte name, got %d bytes", len(want), len(got))
		}
	})

	t.Run("oversized reclen without null is clamped to field length", func(t *testing.T) {
		var de unix.Dirent
		for i := range de.Name {
			de.Name[i] = 'x'
		}
		de.Reclen = uint16(nameOffset + len(de.Name) + 64)

		got := nameFromDirent(&de)
		if len(got) != len(de.Name) {
			t.Fatalf("expected length %d, got %d", len(de.Name), len(got))
		}
	})

	t.Run("short reclen returns empty slice", func(t *testing.T) {
		var de unix.Dirent
		de.Reclen = uint16(nameOffset)
		if got := nameFromDirent(&de); len(got) != 0 {
			t.Fatalf("expected empty slice, got %q", got)
		}

		de.Reclen = 0
		if got := nameFromDirent(&de); len(got) != 0 {
			t.Fatalf("expected empty slice for zero reclen, got %q", got)
		}
	})
}
