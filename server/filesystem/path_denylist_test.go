package filesystem

import (
	"os"
	"path/filepath"
	"testing"
)

func TestIsIgnoredMatchesTheResolvedPath(t *testing.T) {
	NewFs()
	root := t.TempDir()
	fs, err := New(root, 0, []string{"/server.jar", "config/"})
	if err != nil {
		t.Fatal(err)
	}
	defer fs.Close()

	for _, p := range []string{
		"server.jar", "/server.jar", "./server.jar", "/./server.jar", "//server.jar",
		"/sub/../server.jar", "../server.jar", "config/a.yml", "/x/../config/a.yml",
		"/config/", "config/", "/x/../config/",
	} {
		if err := fs.IsIgnored(p); !IsErrorCode(err, ErrCodeDenylistFile) {
			t.Errorf("expected %q to be denied, got %v", p, err)
		}
	}
	for _, p := range []string{"sub/server.jar", "/server.jar.bak", "/configs/a.yml"} {
		if err := fs.IsIgnored(p); err != nil {
			t.Errorf("expected %q to be allowed, got %v", p, err)
		}
	}

	// Internal symlinks targeting denylisted files or directories must also be denied.
	if err := os.WriteFile(filepath.Join(root, "server.jar"), []byte("jar"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "config", "secret.yml"), []byte("k: v"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("server.jar", filepath.Join(root, "alias.jar")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("config", filepath.Join(root, "cfglink")); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"alias.jar", "/alias.jar", "cfglink/secret.yml", "/cfglink/secret.yml"} {
		if err := fs.IsIgnored(p); !IsErrorCode(err, ErrCodeDenylistFile) {
			t.Errorf("expected symlinked denylist path %q to be denied, got %v", p, err)
		}
	}
}
