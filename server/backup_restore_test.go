package server

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pterodactyl/wings/config"
	"github.com/pterodactyl/wings/environment"
	"github.com/pterodactyl/wings/remote"
	"github.com/pterodactyl/wings/server/backup"
	"github.com/pterodactyl/wings/server/filesystem"
)

const restoreTestUUID = "6a3c2f6e-1b7d-4c8e-9f0a-2d4b6c8e0f12"

// restoreTestClient only implements the Panel calls that backup/restore tests make.
type restoreTestClient struct {
	remote.Client
	backupStatusErr error
}

func (restoreTestClient) SendRestorationStatus(context.Context, string, bool) error {
	return nil
}

func (c restoreTestClient) SetBackupStatus(context.Context, string, remote.BackupRequest) error {
	return c.backupStatusErr
}

// restoreTestEnvironment reports the container as offline so RestoreBackup does
// not wait for a stop.
type restoreTestEnvironment struct {
	environment.ProcessEnvironment
}

func (restoreTestEnvironment) State() string { return environment.ProcessOfflineState }

// restoreTestBackup runs a hook before the real local restore, so a test can change
// server state while a restore is in progress.
type restoreTestBackup struct {
	*backup.LocalBackup
	beforeRestore func()
}

func (b restoreTestBackup) Restore(ctx context.Context, r io.Reader, cb backup.RestoreCallback) error {
	if b.beforeRestore != nil {
		b.beforeRestore()
	}
	return b.LocalBackup.Restore(ctx, r, cb)
}

// newRestoreTestServer returns a server with a real filesystem rooted in a temp
// directory, and a backup directory.
func newRestoreTestServer(t *testing.T) (*Server, string, string) {
	t.Helper()

	backupDir := t.TempDir()
	cfg := &config.Configuration{
		AuthenticationToken: "abc",
		System: config.SystemConfiguration{
			BackupDirectory:   backupDir,
			DiskCheckInterval: 150,
		},
	}
	cfg.System.User.Uid = os.Getuid()
	cfg.System.User.Gid = os.Getgid()
	config.Set(cfg)

	s, err := New(restoreTestClient{})
	require.NoError(t, err)
	s.Config().Uuid = "restore-test"
	s.Environment = restoreTestEnvironment{}

	root := filepath.Join(t.TempDir(), "server")
	require.NoError(t, os.Mkdir(root, 0o755))
	s.fs, err = filesystem.New(root, 0, nil)
	require.NoError(t, err)

	return s, backupDir, root
}

func writeRestoreTestArchive(t *testing.T, dir string, write func(tw *tar.Writer)) {
	t.Helper()

	f, err := os.Create(filepath.Join(dir, restoreTestUUID+".tar.gz"))
	require.NoError(t, err)
	defer f.Close()

	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	write(tw)
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())
}

func addRestoreTestFile(t *testing.T, tw *tar.Writer, name string, mode int64, body string) {
	t.Helper()

	require.NoError(t, tw.WriteHeader(&tar.Header{
		Name:     name,
		Typeflag: tar.TypeReg,
		Mode:     mode,
		Size:     int64(len(body)),
		ModTime:  time.Unix(1700000000, 0),
	}))
	_, err := tw.Write([]byte(body))
	require.NoError(t, err)
}

func addRestoreTestHeader(t *testing.T, tw *tar.Writer, hdr *tar.Header) {
	t.Helper()

	hdr.ModTime = time.Unix(1700000000, 0)
	require.NoError(t, tw.WriteHeader(hdr))
}

func restoreTestLocal() backup.BackupInterface {
	return backup.NewLocal(restoreTestClient{}, restoreTestUUID, "")
}

// Entries are restored as the type they have in the archive.
func TestRestoreRecreatesEntryTypes(t *testing.T) {
	s, backupDir, root := newRestoreTestServer(t)
	writeRestoreTestArchive(t, backupDir, func(tw *tar.Writer) {
		addRestoreTestHeader(t, tw, &tar.Header{Name: "data", Typeflag: tar.TypeDir, Mode: 0o755})
		addRestoreTestFile(t, tw, "data/a.txt", 0o644, "hello")
		addRestoreTestHeader(t, tw, &tar.Header{Name: "data/link", Typeflag: tar.TypeSymlink, Linkname: "a.txt", Mode: 0o777})
		addRestoreTestHeader(t, tw, &tar.Header{Name: "device", Typeflag: tar.TypeChar, Mode: 0o644, Devmajor: 1, Devminor: 3})
	})

	require.NoError(t, s.RestoreBackup(restoreTestLocal(), nil, false))

	st, err := os.Lstat(filepath.Join(root, "data"))
	require.NoError(t, err)
	assert.True(t, st.IsDir())

	b, err := os.ReadFile(filepath.Join(root, "data", "a.txt"))
	require.NoError(t, err)
	assert.Equal(t, "hello", string(b))

	target, err := os.Readlink(filepath.Join(root, "data", "link"))
	require.NoError(t, err)
	assert.Equal(t, "a.txt", target)

	_, err = os.Lstat(filepath.Join(root, "device"))
	assert.ErrorIs(t, err, os.ErrNotExist, "special files are not restored")
}

// A restore does not change whether the server is suspended.
func TestRestoreDoesNotChangeSuspension(t *testing.T) {
	s, backupDir, _ := newRestoreTestServer(t)
	writeRestoreTestArchive(t, backupDir, func(tw *tar.Writer) {
		addRestoreTestFile(t, tw, "a.txt", 0o644, "hello")
	})

	// The server is suspended while the restore is running.
	b := restoreTestBackup{
		LocalBackup:   backup.NewLocal(restoreTestClient{}, restoreTestUUID, ""),
		beforeRestore: func() { s.Config().SetSuspended(true) },
	}
	require.NoError(t, s.RestoreBackup(b, nil, false))
	assert.True(t, s.IsSuspended())

	s.Config().SetSuspended(false)
	require.NoError(t, s.RestoreBackup(restoreTestLocal(), nil, false))
	assert.False(t, s.IsSuspended())
}

// With truncate set, the existing files are deleted before the backup is
// restored, and the server's directory itself is kept.
func TestRestoreTruncatesBeforeRestoring(t *testing.T) {
	s, backupDir, root := newRestoreTestServer(t)
	writeRestoreTestArchive(t, backupDir, func(tw *tar.Writer) {
		addRestoreTestFile(t, tw, "restored.txt", 0o644, "hello")
	})
	require.NoError(t, os.MkdirAll(filepath.Join(root, "old", "dir"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "old", "dir", "file.txt"), []byte("old"), 0o644))
	before, err := os.Stat(root)
	require.NoError(t, err)

	require.NoError(t, s.RestoreBackup(restoreTestLocal(), nil, true))

	_, err = os.Stat(filepath.Join(root, "old"))
	assert.ErrorIs(t, err, os.ErrNotExist)
	_, err = os.Stat(filepath.Join(root, "restored.txt"))
	assert.NoError(t, err)

	after, err := os.Stat(root)
	require.NoError(t, err)
	assert.True(t, os.SameFile(before, after), "the server directory should be kept")
}

// If reporting a completed backup to the Panel fails, Backup deletes the local
// archive and returns the notification error.
func TestBackupReturnsNotifyErrorAndRemovesArchive(t *testing.T) {
	s, backupDir, root := newRestoreTestServer(t)
	require.NoError(t, os.WriteFile(filepath.Join(root, "file.txt"), []byte("hello"), 0o644))

	notifyErr := errors.New("panel unavailable")
	s.client = restoreTestClient{backupStatusErr: notifyErr}

	b := backup.NewLocal(s.client, restoreTestUUID, "")
	err := s.Backup(b)
	require.ErrorIs(t, err, notifyErr)

	_, statErr := os.Stat(filepath.Join(backupDir, restoreTestUUID+".tar.gz"))
	assert.ErrorIs(t, statErr, os.ErrNotExist, "backup archive should be removed when Panel notification fails")
}

func readArchiveEntries(t *testing.T, archivePath string) map[string]string {
	t.Helper()

	f, err := os.Open(archivePath)
	require.NoError(t, err)
	defer f.Close()

	gz, err := gzip.NewReader(f)
	require.NoError(t, err)
	defer gz.Close()

	tr := tar.NewReader(gz)
	entries := make(map[string]string)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		if hdr.Typeflag == tar.TypeReg {
			b, err := io.ReadAll(tr)
			require.NoError(t, err)
			entries[hdr.Name] = string(b)
		}
	}
	return entries
}

func TestBackupRespectsPteroignoreAndIgnoresSymlinkOrOversized(t *testing.T) {
	t.Run("excludes files matching .pteroignore", func(t *testing.T) {
		s, _, root := newRestoreTestServer(t)
		require.NoError(t, os.MkdirAll(filepath.Join(root, "logs"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(root, ".pteroignore"), []byte("logs/\n*.tmp\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(root, "keep.txt"), []byte("keep"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(root, "scratch.tmp"), []byte("tmp"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(root, "logs", "latest.log"), []byte("log"), 0o644))

		b := backup.NewLocal(s.client, restoreTestUUID, "")
		require.NoError(t, s.Backup(b))

		entries := readArchiveEntries(t, b.Path())
		assert.Equal(t, "keep", entries["keep.txt"])
		assert.NotContains(t, entries, "scratch.tmp")
		assert.NotContains(t, entries, "logs/latest.log")
	})

	t.Run("ignores symlinked .pteroignore", func(t *testing.T) {
		s, _, root := newRestoreTestServer(t)
		require.NoError(t, os.WriteFile(filepath.Join(root, "target.txt"), []byte("keep.txt\n"), 0o644))
		require.NoError(t, os.Symlink("target.txt", filepath.Join(root, ".pteroignore")))
		require.NoError(t, os.WriteFile(filepath.Join(root, "keep.txt"), []byte("important"), 0o644))

		ignored, _ := s.getServerwideIgnoredFiles()
		assert.Empty(t, ignored, "symlinked .pteroignore must not be read")

		b := backup.NewLocal(s.client, restoreTestUUID, "")
		require.NoError(t, s.Backup(b))

		entries := readArchiveEntries(t, b.Path())
		assert.Equal(t, "important", entries["keep.txt"])
	})

	t.Run("ignores oversized .pteroignore", func(t *testing.T) {
		s, _, root := newRestoreTestServer(t)
		oversized := make([]byte, filesystem.MaxIgnoreLength+16)
		for i := range oversized {
			oversized[i] = 'a'
		}
		require.NoError(t, os.WriteFile(filepath.Join(root, ".pteroignore"), oversized, 0o644))

		ignored, err := s.getServerwideIgnoredFiles()
		require.NoError(t, err)
		assert.Empty(t, ignored)
	})
}
