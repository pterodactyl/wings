package sftp

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/apex/log"
	pkgsftp "github.com/pkg/sftp"

	"github.com/pterodactyl/wings/config"
	"github.com/pterodactyl/wings/server"
	"github.com/pterodactyl/wings/server/filesystem"
)

func newDenylistHandler(t *testing.T) (*Handler, string) {
	t.Helper()
	config.Set(&config.Configuration{
		AuthenticationToken: "abc",
		System:              config.SystemConfiguration{DiskCheckInterval: 150},
	})

	root := t.TempDir()
	fs, err := filesystem.New(root, 0, []string{"blocked.txt", "protected/"})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := server.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"blocked.txt":     "secret",
		"protected/a.txt": "secret",
		"open.txt":        "public",
	} {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return &Handler{
		server:      srv,
		fs:          fs,
		permissions: []string{"*"},
		logger:      log.WithField("test", t.Name()),
		events:      &eventHandler{},
	}, root
}

func TestHandlerRefusesDenylistedPaths(t *testing.T) {
	h, root := newDenylistHandler(t)

	if _, err := h.Fileread(&pkgsftp.Request{Filepath: "/blocked.txt"}); !errors.Is(err, pkgsftp.ErrSSHFxPermissionDenied) {
		t.Fatalf("read: expected permission denied, got %v", err)
	}
	if _, err := h.Fileread(&pkgsftp.Request{Filepath: "/protected/a.txt"}); !errors.Is(err, pkgsftp.ErrSSHFxPermissionDenied) {
		t.Fatalf("read in denied directory: expected permission denied, got %v", err)
	}
	if _, err := h.Filewrite(&pkgsftp.Request{Filepath: "/blocked.txt"}); !errors.Is(err, pkgsftp.ErrSSHFxPermissionDenied) {
		t.Fatalf("write: expected permission denied, got %v", err)
	}
	for _, method := range []string{"Remove", "Rmdir", "Mkdir"} {
		if err := h.Filecmd(&pkgsftp.Request{Method: method, Filepath: "/blocked.txt"}); !errors.Is(err, pkgsftp.ErrSSHFxPermissionDenied) {
			t.Fatalf("%s: expected permission denied, got %v", method, err)
		}
	}
	if err := h.Filecmd(&pkgsftp.Request{Method: "Setstat", Filepath: "/blocked.txt"}); !errors.Is(err, pkgsftp.ErrSSHFxPermissionDenied) {
		t.Fatalf("setstat: expected permission denied, got %v", err)
	}
	for _, method := range []string{"Rename", "Symlink"} {
		if err := h.Filecmd(&pkgsftp.Request{Method: method, Filepath: "/open.txt", Target: "/blocked.txt"}); !errors.Is(err, pkgsftp.ErrSSHFxPermissionDenied) {
			t.Fatalf("%s to denied target: expected permission denied, got %v", method, err)
		}
		if err := h.Filecmd(&pkgsftp.Request{Method: method, Filepath: "/blocked.txt", Target: "/other.txt"}); !errors.Is(err, pkgsftp.ErrSSHFxPermissionDenied) {
			t.Fatalf("%s from denied source: expected permission denied, got %v", method, err)
		}
	}

	if b, err := os.ReadFile(filepath.Join(root, "blocked.txt")); err != nil || string(b) != "secret" {
		t.Fatalf("denied file changed: %q %v", b, err)
	}

	entries, err := h.Filelist(&pkgsftp.Request{Method: "List", Filepath: "/"})
	if err != nil {
		t.Fatal(err)
	}
	infos := make([]os.FileInfo, 8)
	n, _ := entries.ListAt(infos, 0)
	if n != 1 || infos[0].Name() != "open.txt" {
		t.Fatalf("expected only open.txt in the listing, got %d entries", n)
	}
}

func TestHandlerAllowsOtherPaths(t *testing.T) {
	h, _ := newDenylistHandler(t)

	r, err := h.Fileread(&pkgsftp.Request{Filepath: "/open.txt"})
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	_ = r.(interface{ Close() error }).Close()

	if err := h.Filecmd(&pkgsftp.Request{Method: "Setstat", Filepath: "/open.txt"}); err != nil && !errors.Is(err, pkgsftp.ErrSSHFxOk) {
		t.Fatalf("setstat: %v", err)
	}
}
