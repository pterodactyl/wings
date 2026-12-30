package backup

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pterodactyl/wings/config"
	"github.com/pterodactyl/wings/remote"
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

type fakeS3Panel struct {
	remote.Client
	resp remote.BackupRemoteUploadResponse
}

func (f *fakeS3Panel) GetBackupRemoteUploadURLs(context.Context, string, int64) (remote.BackupRemoteUploadResponse, error) {
	return f.resp, nil
}

func TestS3BackupMultipartSlicing(t *testing.T) {
	backupDir := t.TempDir()
	cfg, err := config.NewAtPath(filepath.Join(t.TempDir(), "config.yml"))
	require.NoError(t, err)
	cfg.AuthenticationToken = "test-token"
	cfg.System.BackupDirectory = backupDir
	config.Set(cfg)

	const backupUUID = "6a3c2f6e-1b7d-4c8e-9f0a-2d4b6c8e0f12"
	payload := make([]byte, 2500)
	for i := range payload {
		payload[i] = byte(i % 251)
	}

	var (
		mu          sync.Mutex
		partBodies  = make(map[string][]byte)
		partLengths = make(map[string]int64)
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, readErr := io.ReadAll(r.Body)
		require.NoError(t, readErr)
		mu.Lock()
		partBodies[r.URL.Path] = b
		partLengths[r.URL.Path] = r.ContentLength
		mu.Unlock()
		w.Header().Set("ETag", `"etag-`+r.URL.Path+`"`)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	panel := &fakeS3Panel{
		resp: remote.BackupRemoteUploadResponse{
			PartSize: 1024,
			Parts:    []string{srv.URL + "/part1", srv.URL + "/part2", srv.URL + "/part3"},
		},
	}

	s3b := NewS3(panel, backupUUID, "")
	require.NoError(t, os.WriteFile(s3b.Path(), payload, 0o600))
	f, err := os.Open(s3b.Path())
	require.NoError(t, err)

	parts, err := s3b.generateRemoteRequest(context.Background(), f)
	require.NoError(t, err)
	require.Len(t, parts, 3)

	assert.Equal(t, []remote.BackupPart{
		{PartNumber: 1, ETag: `"etag-/part1"`},
		{PartNumber: 2, ETag: `"etag-/part2"`},
		{PartNumber: 3, ETag: `"etag-/part3"`},
	}, parts)

	assert.Equal(t, payload[0:1024], partBodies["/part1"])
	assert.Equal(t, payload[1024:2048], partBodies["/part2"])
	assert.Equal(t, payload[2048:2500], partBodies["/part3"])
	assert.Equal(t, int64(1024), partLengths["/part1"])
	assert.Equal(t, int64(1024), partLengths["/part2"])
	assert.Equal(t, int64(452), partLengths["/part3"])
}

func TestS3UploadPartPermanent4xxAndCanceledContext(t *testing.T) {
	t.Run("does not retry 4xx status codes", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			w.WriteHeader(http.StatusForbidden)
		}))
		t.Cleanup(srv.Close)

		uploader := newS3FileUploader(io.NopCloser(bytes.NewReader([]byte("part-data"))))
		_, err := uploader.uploadPart(context.Background(), srv.URL, int64(len("part-data")))
		require.Error(t, err)
		assert.Contains(t, err.Error(), strconv.Itoa(http.StatusForbidden))
		assert.Equal(t, int32(1), attempts.Load(), "4xx responses must not be retried")
	})

	t.Run("aborts immediately on canceled context", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(srv.Close)

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		uploader := newS3FileUploader(io.NopCloser(bytes.NewReader([]byte("part-data"))))
		_, err := uploader.uploadPart(ctx, srv.URL, int64(len("part-data")))
		require.ErrorIs(t, err, context.Canceled)
		assert.Zero(t, attempts.Load())
	})
}
