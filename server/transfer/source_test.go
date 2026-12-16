package transfer

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pterodactyl/wings/config"
	"github.com/pterodactyl/wings/remote"
	"github.com/pterodactyl/wings/server"
)

func TestPushArchiveCleansUpGoroutinesOnError(t *testing.T) {
	cfg, err := config.NewAtPath(filepath.Join(t.TempDir(), "config.yml"))
	require.NoError(t, err)
	cfg.AuthenticationToken = "test-token"
	cfg.System.Data = t.TempDir()
	config.Set(cfg)

	const id = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	settings, err := json.Marshal(map[string]any{"uuid": id})
	require.NoError(t, err)
	mgr := server.NewEmptyManager(nil)
	s, err := mgr.InitServer(id, remote.ServerConfigurationResponse{
		Settings:             settings,
		ProcessConfiguration: &remote.ProcessConfiguration{},
	})
	require.NoError(t, err)
	t.Cleanup(s.CtxCancel)

	// Create a file large enough to block on the archive pipe if not closed.
	require.NoError(t, os.WriteFile(filepath.Join(s.Filesystem().Path(), "data.bin"), make([]byte, 512<<10), 0o644))

	// Destination rejects the request immediately without reading the body.
	dst := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(dst.Close)

	// Warm up baseline goroutines.
	tr0 := New(context.Background(), s)
	_, _ = tr0.PushArchiveToTarget(dst.URL, "Bearer test")
	time.Sleep(50 * time.Millisecond)
	runtime.GC()
	before := runtime.NumGoroutine()

	for i := 0; i < 5; i++ {
		tr := New(context.Background(), s)
		_, err := tr.PushArchiveToTarget(dst.URL, "Bearer test")
		require.Error(t, err)
	}

	time.Sleep(100 * time.Millisecond)
	runtime.GC()
	after := runtime.NumGoroutine()
	require.LessOrEqual(t, after-before, 2, "expected failed pushes not to leak goroutines (before=%d after=%d)", before, after)
}
