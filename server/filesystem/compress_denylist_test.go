package filesystem

import (
	"archive/tar"
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestCompressFilesSkipsDenylistedFiles(t *testing.T) {
	NewFs()
	root := t.TempDir()
	fs, err := New(root, 0, []string{"blocked.txt", "protected/"})
	if err != nil {
		t.Fatal(err)
	}
	fs.isTest = true

	for name, content := range map[string]string{
		"blocked.txt":     "secret",
		"protected/a.txt": "secret",
		"open.txt":        "public",
		"sub/blocked.txt": "secret",
		"sub/ok.txt":      "public",
	} {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	info, err := fs.CompressFiles("/", []string{"blocked.txt", "protected", "open.txt", "sub"})
	if err != nil {
		t.Fatal(err)
	}

	f, err := os.Open(filepath.Join(root, info.Name()))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, h.Name)
	}

	want := map[string]bool{"open.txt": true, "sub/ok.txt": true}
	if len(got) != len(want) {
		t.Fatalf("unexpected archive entries: %v", got)
	}
	for _, n := range got {
		if !want[n] {
			t.Fatalf("unexpected archive entry %q in %v", n, got)
		}
	}
}
