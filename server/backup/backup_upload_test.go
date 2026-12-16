package backup

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/pterodactyl/wings/config"
	"github.com/pterodactyl/wings/server/filesystem"
)

func TestS3UploadPartRetriesWithFullBody(t *testing.T) {
	payload := bytes.Repeat([]byte("backup-part-data-"), 256)

	for _, mode := range []string{"seekable", "streaming"} {
		t.Run(mode, func(t *testing.T) {
			var attempts atomic.Int32
			var received [][]byte
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, err := io.ReadAll(r.Body)
				require.NoError(t, err)
				received = append(received, b)
				if attempts.Add(1) == 1 {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				w.Header().Set("ETag", `"etag-1"`)
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(srv.Close)

			var rc io.ReadCloser
			if mode == "seekable" {
				p := filepath.Join(t.TempDir(), "part.bin")
				require.NoError(t, os.WriteFile(p, payload, 0o600))
				f, err := os.Open(p)
				require.NoError(t, err)
				t.Cleanup(func() { _ = f.Close() })
				rc = f
			} else {
				rc = io.NopCloser(bytes.NewReader(payload))
			}

			uploader := newS3FileUploader(rc)
			etag, err := uploader.uploadPart(context.Background(), srv.URL, int64(len(payload)))
			require.NoError(t, err)
			require.Equal(t, `"etag-1"`, etag)
			require.Len(t, received, 2)
			require.Equal(t, payload, received[0])
			require.Equal(t, payload, received[1])
		})
	}
}

func TestLocalBackupRemovesPartialFileOnError(t *testing.T) {
	backupDir := t.TempDir()
	dataDir := t.TempDir()
	cfg, err := config.NewAtPath(filepath.Join(t.TempDir(), "config.yml"))
	require.NoError(t, err)
	cfg.AuthenticationToken = "test-token"
	cfg.System.BackupDirectory = backupDir
	cfg.System.Data = dataDir
	config.Set(cfg)

	fsys, err := filesystem.New(dataDir, 0, nil)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dataDir, "a.txt"), []byte("data"), 0o644))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	b := NewLocal(nil, "6a3c2f6e-1b7d-4c8e-9f0a-2d4b6c8e0f12", "")
	_, err = b.Generate(ctx, fsys, "")
	require.Error(t, err)

	_, statErr := os.Stat(b.Path())
	require.ErrorIs(t, statErr, os.ErrNotExist)
}
