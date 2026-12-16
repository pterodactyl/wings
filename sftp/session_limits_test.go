package sftp

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/apex/log"
	pkgsftp "github.com/pkg/sftp"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	"github.com/pterodactyl/wings/config"
	"github.com/pterodactyl/wings/remote"
	"github.com/pterodactyl/wings/server"
	"github.com/pterodactyl/wings/server/filesystem"
)

// setSessionTestConfig installs the minimum configuration the SFTP handlers read.
func setSessionTestConfig(t *testing.T) {
	t.Helper()

	config.Set(&config.Configuration{
		AuthenticationToken: "abc",
		System: config.SystemConfiguration{
			RootDirectory:     t.TempDir(),
			DiskCheckInterval: 150,
		},
	})
}

// startSessionHarness serves SSH connections through the SFTP server's own
// connection handler, so every channel goes through the real handle loop and
// the real Handle function. The server accepts any password.
func startSessionHarness(t *testing.T, c *SFTPServer, uuid string) string {
	t.Helper()

	_, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer, err := ssh.NewSignerFromKey(key)
	require.NoError(t, err)

	conf := &ssh.ServerConfig{
		PasswordCallback: func(ssh.ConnMetadata, []byte) (*ssh.Permissions, error) {
			return &ssh.Permissions{Extensions: map[string]string{
				"user":        "3f1c2a4e-5b6d-4e7f-8a9b-0c1d2e3f4a5b",
				"uuid":        uuid,
				"permissions": "*",
			}}, nil
		},
	}
	conf.AddHostKey(signer)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })

	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				sconn, chans, reqs, err := ssh.NewServerConn(conn, conf)
				if err != nil {
					_ = conn.Close()
					return
				}
				_ = c.handle(sconn, chans, reqs)
			}()
		}
	}()

	return listener.Addr().String()
}

// dialSessionHarness opens an authenticated SSH connection to the harness.
func dialSessionHarness(t *testing.T, addr string) *ssh.Client {
	t.Helper()

	client, err := ssh.Dial("tcp", addr, &ssh.ClientConfig{
		User:            "user.12345678",
		Auth:            []ssh.AuthMethod{ssh.Password("password")},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         5 * time.Second,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })

	return client
}

// settledGoroutines waits until the goroutine count stops changing and returns it.
func settledGoroutines() int {
	prev := -1
	for i := 0; i < 50; i++ {
		time.Sleep(20 * time.Millisecond)
		runtime.GC()
		n := runtime.NumGoroutine()
		if n == prev {
			return n
		}
		prev = n
	}
	return prev
}

// A session that has ended releases what it held, rather than waiting for the
// user's access to be revoked.
func TestSFTPSessionsReleaseTheirWatcherWhenClientCloses(t *testing.T) {
	setSessionTestConfig(t)

	srv, err := server.New(nil)
	require.NoError(t, err)
	t.Cleanup(func() { srv.Sftp().CancelAll() })

	manager := server.NewEmptyManager(nil)
	manager.Add(srv)
	c := &SFTPServer{manager: manager}
	client := dialSessionHarness(t, startSessionHarness(t, c, srv.ID()))

	openSession := func() {
		t.Helper()

		sess, err := client.NewSession()
		require.NoError(t, err)
		require.NoError(t, sess.RequestSubsystem("sftp"))
		require.NoError(t, sess.Close())
	}

	openSession()
	before := settledGoroutines()

	const sessions = 30
	for i := 0; i < sessions; i++ {
		openSession()
	}
	after := settledGoroutines()

	t.Logf("%d sessions ended: goroutines %d -> %d", sessions, before, after)
	require.LessOrEqual(t, after-before, 5, "a session that has ended should not leave a goroutine running")
}

// A channel for a server that is not registered on this node is refused.
func TestSFTPChannelsForMissingServerAreRefused(t *testing.T) {
	setSessionTestConfig(t)

	c := &SFTPServer{manager: server.NewEmptyManager(nil)}
	client := dialSessionHarness(t, startSessionHarness(t, c, "00000000-0000-0000-0000-000000000000"))

	accepted := 0
	for i := 0; i < 30; i++ {
		sess, err := client.NewSession()
		if err != nil {
			continue
		}
		accepted++
		t.Cleanup(func() { _ = sess.Close() })
	}

	require.Zero(t, accepted, "expected channels for a server that is not on this node to be refused")
}

// A session can only have a limited number of files open at once, and closing a
// file frees its slot.
func TestOpenedFileHandlesAreLimitedPerSession(t *testing.T) {
	setSessionTestConfig(t)

	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "file.txt"), []byte("data"), 0o644))
	fsys, err := filesystem.New(root, 0, nil)
	require.NoError(t, err)

	srv, err := server.New(nil)
	require.NoError(t, err)
	h := &Handler{
		server:      srv,
		fs:          fsys,
		permissions: []string{"*"},
		events:      &eventHandler{},
		logger:      log.WithField("subsystem", "sftp"),
	}

	var handles []io.Closer
	t.Cleanup(func() {
		for _, f := range handles {
			_ = f.Close()
		}
	})

	for i := 0; i < maxOpenFiles*2; i++ {
		f, err := h.Fileread(&pkgsftp.Request{Filepath: "file.txt"})
		if err != nil {
			break
		}
		handles = append(handles, f.(io.Closer))
	}
	require.Len(t, handles, maxOpenFiles)

	require.NoError(t, handles[0].Close())
	f, err := h.Fileread(&pkgsftp.Request{Filepath: "file.txt"})
	require.NoError(t, err, "closing a file should free a slot")
	handles[0] = f.(io.Closer)
}

// Connections for the same authenticated user+server share one limit even when
// connecting with different login usernames.
func TestPerUserLimitUsesAuthenticatedAccount(t *testing.T) {
	limits := defaultLimits
	limits.maxPerUser = 2
	addr := startTestServerWithAuth(t, limits, func(ssh.ConnMetadata, []byte) (*ssh.Permissions, error) {
		return &ssh.Permissions{
			Extensions: map[string]string{
				"user": "3f1c2a4e-5b6d-4e7f-8a9b-0c1d2e3f4a5b",
				"uuid": "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
			},
		}, nil
	})

	connect := func(user string) (*ssh.Client, error) {
		return ssh.Dial("tcp", addr, &ssh.ClientConfig{
			User:            user,
			Auth:            []ssh.AuthMethod{ssh.Password("password")},
			HostKeyCallback: ssh.InsecureIgnoreHostKey(),
			Timeout:         5 * time.Second,
		})
	}
	closedWithin := func(client *ssh.Client, d time.Duration) bool {
		done := make(chan struct{})
		go func() {
			_ = client.Wait()
			close(done)
		}()
		select {
		case <-done:
			return true
		case <-time.After(d):
			return false
		}
	}

	for _, login := range []string{"alice.12345678", "bob.12345678"} {
		client, err := connect(login)
		require.NoError(t, err)
		t.Cleanup(func() { _ = client.Close() })
	}

	third, err := connect("charlie.12345678")
	if err == nil {
		t.Cleanup(func() { _ = third.Close() })
		require.True(t, closedWithin(third, 3*time.Second), "a third connection for the same account should be closed")
	}
}

func TestSFTPConnectionClosesAfterAccessRevoked(t *testing.T) {
	setSessionTestConfig(t)

	srv, err := server.New(nil)
	require.NoError(t, err)
	t.Cleanup(func() { srv.Sftp().CancelAll() })

	manager := server.NewEmptyManager(nil)
	manager.Add(srv)
	c := &SFTPServer{manager: manager}
	client := dialSessionHarness(t, startSessionHarness(t, c, srv.ID()))

	sess, err := client.NewSession()
	require.NoError(t, err)
	require.NoError(t, sess.RequestSubsystem("sftp"))

	// Revoke access for the authenticated user.
	srv.Sftp().Cancel("3f1c2a4e-5b6d-4e7f-8a9b-0c1d2e3f4a5b")

	done := make(chan struct{})
	go func() {
		_ = client.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("expected SSH connection to close after access was revoked")
	}

	_, err = client.NewSession()
	require.Error(t, err, "expected new session on revoked connection to fail")
}

func TestSFTPChannelClosesAfterSessionError(t *testing.T) {
	setSessionTestConfig(t)

	srv, err := server.New(nil)
	require.NoError(t, err)
	t.Cleanup(func() { srv.Sftp().CancelAll() })

	manager := server.NewEmptyManager(nil)
	manager.Add(srv)
	c := &SFTPServer{manager: manager}
	client := dialSessionHarness(t, startSessionHarness(t, c, srv.ID()))

	ch, reqs, err := client.OpenChannel("session", nil)
	require.NoError(t, err)
	go ssh.DiscardRequests(reqs)

	// Request sftp subsystem.
	var payload []byte
	payload = binary.BigEndian.AppendUint32(payload, uint32(len("sftp")))
	payload = append(payload, "sftp"...)
	ok, err := ch.SendRequest("subsystem", true, payload)
	require.NoError(t, err)
	require.True(t, ok)

	// Send a zero-length packet so the SFTP server exits with a non-EOF error.
	_, err = ch.Write([]byte{0, 0, 0, 0})
	require.NoError(t, err)

	readDone := make(chan error, 1)
	go func() {
		_, rerr := io.Copy(io.Discard, ch)
		readDone <- rerr
	}()
	select {
	case <-readDone:
	case <-time.After(3 * time.Second):
		t.Fatal("expected server to close the channel when session ends with an error")
	}
	_ = ch.Close()
}

func TestDirectoryHandlesAreLimitedPerSession(t *testing.T) {
	setSessionTestConfig(t)

	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "file.txt"), []byte("data"), 0o644))
	fsys, err := filesystem.New(root, 0, nil)
	require.NoError(t, err)

	srv, err := server.New(nil)
	require.NoError(t, err)
	h := &Handler{
		server:      srv,
		fs:          fsys,
		permissions: []string{"*"},
		events:      &eventHandler{},
		logger:      log.WithField("subsystem", "sftp"),
	}

	var handles []io.Closer
	t.Cleanup(func() {
		for _, l := range handles {
			_ = l.Close()
		}
	})

	for i := 0; i < maxOpenDirHandles*2; i++ {
		l, err := h.Filelist(&pkgsftp.Request{Method: "List", Filepath: "/"})
		if err != nil {
			break
		}
		c, ok := l.(io.Closer)
		require.True(t, ok, "directory lister should implement io.Closer")
		handles = append(handles, c)
	}
	require.Len(t, handles, maxOpenDirHandles)

	require.NoError(t, handles[0].Close())
	l, err := h.Filelist(&pkgsftp.Request{Method: "List", Filepath: "/"})
	require.NoError(t, err, "closing a directory handle should free a slot")
	handles[0] = l.(io.Closer)
}

type fakeConnMetadata struct {
	user string
}

func (f fakeConnMetadata) User() string          { return f.user }
func (f fakeConnMetadata) SessionID() []byte     { return []byte("session-id") }
func (f fakeConnMetadata) ClientVersion() []byte { return []byte("SSH-2.0-test") }
func (f fakeConnMetadata) ServerVersion() []byte { return []byte("SSH-2.0-wings") }
func (f fakeConnMetadata) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 12345}
}
func (f fakeConnMetadata) LocalAddr() net.Addr {
	return &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 2022}
}

func TestMakeCredentialsRequestRejectsInvalidUsernames(t *testing.T) {
	// Manager has nil Panel client; if validation ever falls through to
	// ValidateSftpCredentials, the test will panic instead of passing.
	c := &SFTPServer{manager: server.NewEmptyManager(nil)}

	invalidUsers := []string{
		"",
		"alice",
		"alice.1234",
		"alice.123456789",
		".12345678",
		"alice.1234567!",
		strings.Repeat("a", maxUsernameLen) + ".12345678",
	}

	for _, user := range invalidUsers {
		_, err := c.makeCredentialsRequest(fakeConnMetadata{user: user}, remote.SftpAuthPassword, "secret")
		var invalidErr *remote.SftpInvalidCredentialsError
		require.ErrorAs(t, err, &invalidErr, "expected username %q to be rejected before calling Panel", user)
	}
}

func TestNonSessionChannelAndNonSftpSubsystemRejected(t *testing.T) {
	setSessionTestConfig(t)

	srv, err := server.New(nil)
	require.NoError(t, err)
	t.Cleanup(func() { srv.Sftp().CancelAll() })

	manager := server.NewEmptyManager(nil)
	manager.Add(srv)
	c := &SFTPServer{manager: manager}
	client := dialSessionHarness(t, startSessionHarness(t, c, srv.ID()))

	// Non-session channel types must be rejected with UnknownChannelType.
	_, _, err = client.OpenChannel("direct-tcpip", nil)
	var openErr *ssh.OpenChannelError
	require.ErrorAs(t, err, &openErr)
	require.Equal(t, ssh.UnknownChannelType, openErr.Reason)

	// Non-sftp session requests must be replied to with ok=false.
	ch, reqs, err := client.OpenChannel("session", nil)
	require.NoError(t, err)
	go ssh.DiscardRequests(reqs)
	t.Cleanup(func() { _ = ch.Close() })

	ok, err := ch.SendRequest("shell", true, nil)
	require.NoError(t, err)
	require.False(t, ok, "expected shell request to be rejected")

	ok, err = ch.SendRequest("exec", true, []byte{0, 0, 0, 2, 'l', 's'})
	require.NoError(t, err)
	require.False(t, ok, "expected exec request to be rejected")

	var badSubsys []byte
	badSubsys = binary.BigEndian.AppendUint32(badSubsys, uint32(len("scp")))
	badSubsys = append(badSubsys, "scp"...)
	ok, err = ch.SendRequest("subsystem", true, badSubsys)
	require.NoError(t, err)
	require.False(t, ok, "expected non-sftp subsystem request to be rejected")
}
