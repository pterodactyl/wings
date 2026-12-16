package sftp

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/apex/log"
	pkgsftp "github.com/pkg/sftp"

	"github.com/pterodactyl/wings/config"
	"github.com/pterodactyl/wings/internal/database"
	"github.com/pterodactyl/wings/remote"
	"github.com/pterodactyl/wings/server"
	"github.com/pterodactyl/wings/server/filesystem"
)

var sftpDBOnce sync.Once

func ensureSFTPTestDB(t *testing.T) {
	t.Helper()
	sftpDBOnce.Do(func() {
		dir, err := os.MkdirTemp("", "wings-sftp-test-db-")
		if err != nil {
			panic(err)
		}
		config.Set(&config.Configuration{
			AuthenticationToken: "abc",
			System: config.SystemConfiguration{
				RootDirectory:     dir,
				DiskCheckInterval: 150,
			},
		})
		if err := database.Initialize(); err != nil {
			panic(err)
		}
	})
}

type writeAtFunc func([]byte, int64) (int, error)

func (f writeAtFunc) WriteAt(p []byte, off int64) (int, error) {
	return f(p, off)
}

func TestHandlerDeniesAccessWhenServerIsInProtectedState(t *testing.T) {
	tests := []struct {
		name string
		set  func(*server.Server)
	}{
		{
			name: "installing",
			set: func(s *server.Server) {
				s.SetInstalling(true)
			},
		},
		{
			name: "transferring",
			set: func(s *server.Server) {
				s.SetTransferring(true)
			},
		},
		{
			name: "restoring",
			set: func(s *server.Server) {
				s.SetRestoring(true)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, err := server.New(nil)
			if err != nil {
				t.Fatal(err)
			}
			tt.set(srv)

			h := Handler{
				server:      srv,
				permissions: []string{"*"},
			}

			if h.can(PermissionFileCreate) {
				t.Fatal("expected SFTP access to be denied")
			}
		})
	}
}

func TestWriterDeniesWritesWhenServerEntersProtectedState(t *testing.T) {
	tests := []struct {
		name string
		set  func(*server.Server)
	}{
		{
			name: "installing",
			set: func(s *server.Server) {
				s.SetInstalling(true)
			},
		},
		{
			name: "transferring",
			set: func(s *server.Server) {
				s.SetTransferring(true)
			},
		},
		{
			name: "restoring",
			set: func(s *server.Server) {
				s.SetRestoring(true)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, err := server.New(nil)
			if err != nil {
				t.Fatal(err)
			}

			var called bool
			writer := quotaWriterAt{
				server: srv,
				WriterAt: writeAtFunc(func(_ []byte, _ int64) (int, error) {
					called = true
					return 1, nil
				}),
			}
			tt.set(srv)

			n, err := writer.WriteAt([]byte("x"), 0)
			if !errors.Is(err, pkgsftp.ErrSSHFxPermissionDenied) {
				t.Fatalf("expected permission denied, got %v", err)
			}
			if n != 0 {
				t.Fatalf("expected zero bytes written, got %d", n)
			}
			if called {
				t.Fatal("expected underlying writer not to be called")
			}
		})
	}
}

// sendSetstatPacket sends a real SSH_FXP_SETSTAT packet over an in-memory pipe
// to a pkgsftp.RequestServer backed by h and returns the SFTP status code.
func sendSetstatPacket(t *testing.T, h *Handler, target string, flags uint32, attrs []byte) uint32 {
	t.Helper()

	clientConn, serverConn := net.Pipe()
	t.Cleanup(func() {
		_ = clientConn.Close()
		_ = serverConn.Close()
	})

	rs := pkgsftp.NewRequestServer(serverConn, h.Handlers())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = rs.Serve()
	}()
	t.Cleanup(func() {
		_ = clientConn.Close()
		_ = rs.Close()
		<-done
	})

	writePacket := func(payload []byte) {
		var hdr [4]byte
		binary.BigEndian.PutUint32(hdr[:], uint32(len(payload)))
		if _, err := clientConn.Write(hdr[:]); err != nil {
			t.Fatal(err)
		}
		if _, err := clientConn.Write(payload); err != nil {
			t.Fatal(err)
		}
	}
	readPacket := func() []byte {
		var hdr [4]byte
		if _, err := io.ReadFull(clientConn, hdr[:]); err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, binary.BigEndian.Uint32(hdr[:]))
		if _, err := io.ReadFull(clientConn, buf); err != nil {
			t.Fatal(err)
		}
		return buf
	}

	// SSH_FXP_INIT (type=1, version=3)
	writePacket([]byte{1, 0, 0, 0, 3})
	resp := readPacket()
	if len(resp) < 5 || resp[0] != 2 {
		t.Fatalf("expected SSH_FXP_VERSION, got %x", resp)
	}

	// SSH_FXP_SETSTAT (type=9, id=1, path, flags, attrs)
	pkt := make([]byte, 0, 1+4+4+len(target)+4+len(attrs))
	pkt = append(pkt, 9)
	pkt = binary.BigEndian.AppendUint32(pkt, 1)
	pkt = binary.BigEndian.AppendUint32(pkt, uint32(len(target)))
	pkt = append(pkt, target...)
	pkt = binary.BigEndian.AppendUint32(pkt, flags)
	pkt = append(pkt, attrs...)
	writePacket(pkt)

	statusPkt := readPacket()
	if len(statusPkt) < 9 || statusPkt[0] != 101 {
		t.Fatalf("expected SSH_FXP_STATUS, got %x", statusPkt)
	}
	return binary.BigEndian.Uint32(statusPkt[5:9])
}

func TestHandlerRejectsMalformedSetstatAttributes(t *testing.T) {
	srv, err := server.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	h := &Handler{
		server:      srv,
		permissions: []string{PermissionFileUpdate},
		logger:      log.WithField("test", t.Name()),
	}

	// SSH_FX_BAD_MESSAGE = 5
	const sshFxBadMessage = 5

	// SSH_FILEXFER_ATTR_SIZE (1) with empty attrs payload.
	if code := sendSetstatPacket(t, h, "/", 1, nil); code != sshFxBadMessage {
		t.Fatalf("expected SSH_FX_BAD_MESSAGE (%d), got %d", sshFxBadMessage, code)
	}

	// SSH_FILEXFER_ATTR_EXTENDED with huge extended count.
	extAttrs := make([]byte, 4)
	binary.BigEndian.PutUint32(extAttrs, ^uint32(0))
	if code := sendSetstatPacket(t, h, "/", sftpAttributeExtended, extAttrs); code != sshFxBadMessage {
		t.Fatalf("expected extended attributes to return SSH_FX_BAD_MESSAGE (%d), got %d", sshFxBadMessage, code)
	}
}

func TestSetstatMode(t *testing.T) {
	setSessionTestConfig(t)

	tests := []struct {
		name     string
		mode     uint32
		expected os.FileMode
	}{
		{name: "file permissions", mode: 0o600, expected: 0o600},
		{name: "default permissions", mode: 0o000, expected: 0o644},
		{name: "directory permissions", mode: 0o040700, expected: 0o755},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			filePath := filepath.Join(root, "test")
			if err := os.WriteFile(filePath, []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
			fsys, err := filesystem.New(root, 0, nil)
			if err != nil {
				t.Fatal(err)
			}
			srv, err := server.New(nil)
			if err != nil {
				t.Fatal(err)
			}
			h := &Handler{
				server:      srv,
				fs:          fsys,
				permissions: []string{PermissionFileUpdate},
				logger:      log.WithField("test", t.Name()),
			}

			attrs := make([]byte, 4)
			binary.BigEndian.PutUint32(attrs, tt.mode)
			if code := sendSetstatPacket(t, h, "/test", 4, attrs); code != 0 {
				t.Fatalf("expected SSH_FX_OK (0), got %d", code)
			}
			st, err := os.Stat(filePath)
			if err != nil {
				t.Fatal(err)
			}
			if st.Mode().Perm() != tt.expected {
				t.Fatalf("expected mode %04o, got %04o", tt.expected, st.Mode().Perm())
			}
		})
	}
}

func TestSetstatAcmodtimePreservesFileAndDirectoryMode(t *testing.T) {
	setSessionTestConfig(t)

	root := t.TempDir()
	dirPath := filepath.Join(root, "subdir")
	filePath := filepath.Join(root, "run.sh")
	if err := os.Mkdir(dirPath, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filePath, []byte("#!/bin/sh\n"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filePath, 0o750); err != nil {
		t.Fatal(err)
	}

	fsys, err := filesystem.New(root, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := server.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	h := &Handler{
		server:      srv,
		fs:          fsys,
		permissions: []string{PermissionFileUpdate},
		logger:      log.WithField("test", t.Name()),
	}

	for _, tc := range []struct {
		rel  string
		abs  string
		want os.FileMode
	}{
		{rel: "/subdir", abs: dirPath, want: 0o755},
		{rel: "/run.sh", abs: filePath, want: 0o750},
	} {
		attrs := make([]byte, 8)
		binary.BigEndian.PutUint32(attrs[0:4], 1700000000)
		binary.BigEndian.PutUint32(attrs[4:8], 1700000000)

		if code := sendSetstatPacket(t, h, tc.rel, 8, attrs); code != 0 {
			t.Fatalf("Setstat(%s) returned status %d", tc.rel, code)
		}
		st, err := os.Stat(tc.abs)
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != tc.want {
			t.Fatalf("expected %s mode %04o to be preserved, got %04o", tc.rel, tc.want, st.Mode().Perm())
		}
		if st.ModTime().Unix() != 1700000000 {
			t.Fatalf("expected %s mtime to be updated to 1700000000, got %d", tc.rel, st.ModTime().Unix())
		}
	}
}

func newTestSFTPHandler(t *testing.T, diskLimit int64, ro bool, perms ...string) (*Handler, *server.Server, string) {
	t.Helper()
	setSessionTestConfig(t)

	root := t.TempDir()
	fsys, err := filesystem.New(root, diskLimit, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := server.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	h := &Handler{
		server:      srv,
		fs:          fsys,
		events:      &eventHandler{server: srv.ID(), user: "user-1", ip: "127.0.0.1"},
		permissions: perms,
		logger:      log.WithField("test", t.Name()),
		ro:          ro,
	}
	return h, srv, root
}

func TestHandlerReadOnlyRejectsMutations(t *testing.T) {
	h, _, root := newTestSFTPHandler(t, 0, true, "*")
	if err := os.WriteFile(filepath.Join(root, "existing.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Reads and listings must still succeed in read-only mode.
	r, err := h.Fileread(&pkgsftp.Request{Filepath: "/existing.txt"})
	if err != nil {
		t.Fatalf("expected Fileread to succeed in read-only mode, got %v", err)
	}
	_ = r.(io.Closer).Close()

	l, err := h.Filelist(&pkgsftp.Request{Method: "List", Filepath: "/"})
	if err != nil {
		t.Fatalf("expected Filelist(List) to succeed in read-only mode, got %v", err)
	}
	_ = l.(io.Closer).Close()

	if _, err := h.Filelist(&pkgsftp.Request{Method: "Stat", Filepath: "/existing.txt"}); err != nil {
		t.Fatalf("expected Filelist(Stat) to succeed in read-only mode, got %v", err)
	}

	// Write and all mutating commands must fail with OpUnsupported.
	if _, err := h.Filewrite(&pkgsftp.Request{Filepath: "/existing.txt"}); !errors.Is(err, pkgsftp.ErrSSHFxOpUnsupported) {
		t.Fatalf("expected Filewrite to return OpUnsupported, got %v", err)
	}
	for _, req := range []*pkgsftp.Request{
		{Method: "Setstat", Filepath: "/existing.txt"},
		{Method: "Rename", Filepath: "/existing.txt", Target: "/moved.txt"},
		{Method: "Mkdir", Filepath: "/newdir"},
		{Method: "Remove", Filepath: "/existing.txt"},
		{Method: "Rmdir", Filepath: "/newdir"},
		{Method: "Symlink", Filepath: "/existing.txt", Target: "/link.txt"},
	} {
		if err := h.Filecmd(req); !errors.Is(err, pkgsftp.ErrSSHFxOpUnsupported) {
			t.Fatalf("expected Filecmd(%s) in read-only mode to return OpUnsupported, got %v", req.Method, err)
		}
	}
}

func TestHandlerPermissionMatrix(t *testing.T) {
	t.Run("each operation requires its matching permission", func(t *testing.T) {
		h, _, root := newTestSFTPHandler(t, 0, false) // no permissions
		if err := os.WriteFile(filepath.Join(root, "existing.txt"), []byte("data"), 0o644); err != nil {
			t.Fatal(err)
		}

		// Filelist requires PermissionFileRead
		if _, err := h.Filelist(&pkgsftp.Request{Method: "List", Filepath: "/"}); !errors.Is(err, pkgsftp.ErrSSHFxPermissionDenied) {
			t.Fatalf("expected List without %s to be denied, got %v", PermissionFileRead, err)
		}
		if _, err := h.Filelist(&pkgsftp.Request{Method: "Stat", Filepath: "/existing.txt"}); !errors.Is(err, pkgsftp.ErrSSHFxPermissionDenied) {
			t.Fatalf("expected Stat without %s to be denied, got %v", PermissionFileRead, err)
		}

		// Fileread requires PermissionFileReadContent
		h.permissions = []string{PermissionFileRead}
		if _, err := h.Fileread(&pkgsftp.Request{Filepath: "/existing.txt"}); !errors.Is(err, pkgsftp.ErrSSHFxPermissionDenied) {
			t.Fatalf("expected Fileread without %s to be denied, got %v", PermissionFileReadContent, err)
		}

		// Creating a new file requires PermissionFileCreate (update alone is not enough)
		h.permissions = []string{PermissionFileUpdate}
		if _, err := h.Filewrite(&pkgsftp.Request{Filepath: "/brand-new.txt"}); !errors.Is(err, pkgsftp.ErrSSHFxPermissionDenied) {
			t.Fatalf("expected new Filewrite without %s to be denied, got %v", PermissionFileCreate, err)
		}
		if err := h.Filecmd(&pkgsftp.Request{Method: "Mkdir", Filepath: "/newdir"}); !errors.Is(err, pkgsftp.ErrSSHFxPermissionDenied) {
			t.Fatalf("expected Mkdir without %s to be denied, got %v", PermissionFileCreate, err)
		}
		if err := h.Filecmd(&pkgsftp.Request{Method: "Symlink", Filepath: "/existing.txt", Target: "/link"}); !errors.Is(err, pkgsftp.ErrSSHFxPermissionDenied) {
			t.Fatalf("expected Symlink without %s to be denied, got %v", PermissionFileCreate, err)
		}

		// Updating an existing file / renaming / setstat requires PermissionFileUpdate (create alone is not enough)
		h.permissions = []string{PermissionFileCreate}
		if _, err := h.Filewrite(&pkgsftp.Request{Filepath: "/existing.txt"}); !errors.Is(err, pkgsftp.ErrSSHFxPermissionDenied) {
			t.Fatalf("expected existing Filewrite without %s to be denied, got %v", PermissionFileUpdate, err)
		}
		if err := h.Filecmd(&pkgsftp.Request{Method: "Rename", Filepath: "/existing.txt", Target: "/renamed.txt"}); !errors.Is(err, pkgsftp.ErrSSHFxPermissionDenied) {
			t.Fatalf("expected Rename without %s to be denied, got %v", PermissionFileUpdate, err)
		}
		if err := h.Filecmd(&pkgsftp.Request{Method: "Setstat", Filepath: "/existing.txt"}); !errors.Is(err, pkgsftp.ErrSSHFxPermissionDenied) {
			t.Fatalf("expected Setstat without %s to be denied, got %v", PermissionFileUpdate, err)
		}

		// Removing files/dirs requires PermissionFileDelete
		h.permissions = []string{PermissionFileCreate, PermissionFileUpdate}
		if err := h.Filecmd(&pkgsftp.Request{Method: "Remove", Filepath: "/existing.txt"}); !errors.Is(err, pkgsftp.ErrSSHFxPermissionDenied) {
			t.Fatalf("expected Remove without %s to be denied, got %v", PermissionFileDelete, err)
		}
		if err := h.Filecmd(&pkgsftp.Request{Method: "Rmdir", Filepath: "/dir"}); !errors.Is(err, pkgsftp.ErrSSHFxPermissionDenied) {
			t.Fatalf("expected Rmdir without %s to be denied, got %v", PermissionFileDelete, err)
		}
	})

	t.Run("suspended server denies wildcard access", func(t *testing.T) {
		h, srv, root := newTestSFTPHandler(t, 0, false, "*")
		if err := os.WriteFile(filepath.Join(root, "existing.txt"), []byte("data"), 0o644); err != nil {
			t.Fatal(err)
		}
		settings, err := json.Marshal(map[string]any{
			"uuid":      "11111111-1111-4111-8111-111111111111",
			"suspended": true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := srv.SyncWithConfiguration(remote.ServerConfigurationResponse{
			Settings:             settings,
			ProcessConfiguration: &remote.ProcessConfiguration{},
		}); err != nil {
			t.Fatal(err)
		}

		if _, err := h.Filelist(&pkgsftp.Request{Method: "List", Filepath: "/"}); !errors.Is(err, pkgsftp.ErrSSHFxPermissionDenied) {
			t.Fatalf("expected suspended server List to be denied, got %v", err)
		}
		if _, err := h.Fileread(&pkgsftp.Request{Filepath: "/existing.txt"}); !errors.Is(err, pkgsftp.ErrSSHFxPermissionDenied) {
			t.Fatalf("expected suspended server Fileread to be denied, got %v", err)
		}
	})
}

func TestQuotaExceededMapsToSSHQuotaExceededOverWire(t *testing.T) {
	ensureSFTPTestDB(t)

	// Limit disk to 4 KiB; writing more must return SSH_FX_QUOTA_EXCEEDED (15)
	// over the real SFTP wire protocol via fxErr.As.
	h, _, _ := newTestSFTPHandler(t, 4096, false, "*")

	clientConn, serverConn := net.Pipe()
	t.Cleanup(func() {
		_ = clientConn.Close()
		_ = serverConn.Close()
	})

	rs := pkgsftp.NewRequestServer(serverConn, h.Handlers())
	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		_ = rs.Serve()
	}()
	t.Cleanup(func() {
		_ = clientConn.Close()
		_ = rs.Close()
		<-serveDone
	})

	client, err := pkgsftp.NewClientPipe(clientConn, clientConn)
	if err != nil {
		t.Fatalf("failed to create SFTP client pipe: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	f, err := client.Create("/big.bin")
	if err != nil {
		t.Fatalf("failed to create file over SFTP: %v", err)
	}
	_, writeErr := f.Write(bytes.Repeat([]byte("a"), 8192))
	_ = f.Close()

	var statusErr *pkgsftp.StatusError
	if !errors.As(writeErr, &statusErr) {
		t.Fatalf("expected *sftp.StatusError from quota write, got %T: %v", writeErr, writeErr)
	}
	if statusErr.Code != uint32(ErrSSHQuotaExceeded) {
		t.Fatalf("expected SSH_FX_QUOTA_EXCEEDED (%d), got status code %d (%v)", uint32(ErrSSHQuotaExceeded), statusErr.Code, statusErr)
	}
}
