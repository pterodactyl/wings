package sftp

import (
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/apex/log"
	pkgsftp "github.com/pkg/sftp"

	"github.com/pterodactyl/wings/server"
	"github.com/pterodactyl/wings/server/filesystem"
)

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
