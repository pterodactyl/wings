package router

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pterodactyl/wings/config"
	"github.com/pterodactyl/wings/environment"
	"github.com/pterodactyl/wings/remote"
	wserver "github.com/pterodactyl/wings/server"
)

type routeTestEnv struct {
	environment.ProcessEnvironment
	mu       sync.Mutex
	running  bool
	commands []string
	stopGate chan struct{}
	stopHit  chan struct{}
}

func (e *routeTestEnv) State() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.running {
		return environment.ProcessRunningState
	}
	return environment.ProcessOfflineState
}

func (e *routeTestEnv) IsRunning(context.Context) (bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.running, nil
}

func (e *routeTestEnv) SendCommand(cmd string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.commands = append(e.commands, cmd)
	return nil
}

func (e *routeTestEnv) WaitForStop(context.Context, time.Duration, bool) error {
	if e.stopHit != nil {
		close(e.stopHit)
	}
	if e.stopGate != nil {
		<-e.stopGate
	}
	return nil
}

func newServerRouteHarness(t *testing.T, suspended bool, running bool) (http.Handler, *wserver.Server, *routeTestEnv) {
	t.Helper()

	root := t.TempDir()
	serverID := uuid.NewString()
	cfg, err := config.NewAtPath(filepath.Join(root, "config.yml"))
	require.NoError(t, err)
	cfg.AuthenticationToken = "route-test-token"
	cfg.System.Data = filepath.Join(root, "volumes")
	cfg.System.MachineID.Enable = false
	cfg.System.User.Uid = os.Getuid()
	cfg.System.User.Gid = os.Getgid()
	config.Set(cfg)

	settings, err := json.Marshal(map[string]any{
		"uuid":      serverID,
		"suspended": suspended,
	})
	require.NoError(t, err)
	panel := &transferTestPanel{
		config: remote.ServerConfigurationResponse{
			Settings:             settings,
			ProcessConfiguration: &remote.ProcessConfiguration{},
		},
	}

	mgr := wserver.NewEmptyManager(panel)
	s, err := mgr.InitServer(serverID, panel.config)
	require.NoError(t, err)
	env := &routeTestEnv{running: running}
	s.Environment = env
	require.True(t, mgr.AddIfMissing(s))
	t.Cleanup(s.CleanupForDestroy)

	return Configure(mgr, panel), s, env
}

func TestLimitJSONBodyCapsJSONRoutesAndExemptsFileWrite(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(limitJSONBody(64))

	r.POST("/api/servers/:server/power", func(c *gin.Context) {
		_, err := io.ReadAll(c.Request.Body)
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			c.Status(http.StatusRequestEntityTooLarge)
			return
		}
		c.Status(http.StatusOK)
	})

	var written []byte
	r.POST("/api/servers/:server/files/write", func(c *gin.Context) {
		b, err := io.ReadAll(c.Request.Body)
		if err != nil {
			c.Status(http.StatusRequestEntityTooLarge)
			return
		}
		written = b
		c.Status(http.StatusNoContent)
	})

	oversized := strings.Repeat("x", 256)

	req := httptest.NewRequest(http.MethodPost, "/api/servers/test-id/power", strings.NewReader(oversized))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	assert.Equal(t, http.StatusRequestEntityTooLarge, w.Code)

	req = httptest.NewRequest(http.MethodPost, "/api/servers/test-id/files/write", strings.NewReader(oversized))
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	assert.Equal(t, http.StatusNoContent, w.Code)
	assert.Equal(t, oversized, string(written))
}

func TestServerRoutesValidationAndConflicts(t *testing.T) {
	t.Run("power route validates action and suspension", func(t *testing.T) {
		router, s, _ := newServerRouteHarness(t, true, false)

		post := func(body string) *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodPost, "/api/servers/"+s.ID()+"/power", strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer route-test-token")
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			return w
		}

		assert.Equal(t, http.StatusUnprocessableEntity, post(`{"action":"invalid"}`).Code)
		assert.Equal(t, http.StatusBadRequest, post(`{"action":"start"}`).Code)
		assert.Equal(t, http.StatusBadRequest, post(`{"action":"restart"}`).Code)
	})

	t.Run("commands route checks running state and batch limit", func(t *testing.T) {
		router, s, env := newServerRouteHarness(t, false, false)

		postCmds := func(cmds []string) *httptest.ResponseRecorder {
			raw, err := json.Marshal(map[string]any{"commands": cmds})
			require.NoError(t, err)
			req := httptest.NewRequest(http.MethodPost, "/api/servers/"+s.ID()+"/commands", bytes.NewReader(raw))
			req.Header.Set("Authorization", "Bearer route-test-token")
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			return w
		}

		// Stopped server returns 502.
		assert.Equal(t, http.StatusBadGateway, postCmds([]string{"say hi"}).Code)

		// Running server rejects oversized batch.
		env.mu.Lock()
		env.running = true
		env.mu.Unlock()
		tooMany := make([]string, maxBatchFileEntries+1)
		for i := range tooMany {
			tooMany[i] = "say x"
		}
		assert.Equal(t, http.StatusBadRequest, postCmds(tooMany).Code)

		// Running server delivers valid batch.
		assert.Equal(t, http.StatusNoContent, postCmds([]string{"say one", "say two"}).Code)
		env.mu.Lock()
		assert.Equal(t, []string{"say one", "say two"}, env.commands)
		env.mu.Unlock()
	})

	t.Run("reinstall returns 409 while a power action holds the lock", func(t *testing.T) {
		router, s, env := newServerRouteHarness(t, false, true)
		env.stopHit = make(chan struct{})
		env.stopGate = make(chan struct{})

		done := make(chan error, 1)
		go func() {
			done <- s.HandlePowerAction(wserver.PowerActionStop)
		}()
		t.Cleanup(func() {
			close(env.stopGate)
			<-done
		})
		<-env.stopHit

		req := httptest.NewRequest(http.MethodPost, "/api/servers/"+s.ID()+"/reinstall", nil)
		req.Header.Set("Authorization", "Bearer route-test-token")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		assert.Equal(t, http.StatusConflict, w.Code)
	})

	t.Run("deny ws tokens enforces batch size limit", func(t *testing.T) {
		router, s, _ := newServerRouteHarness(t, false, false)

		tooMany := make([]string, maxBatchFileEntries+1)
		for i := range tooMany {
			tooMany[i] = "jti"
		}
		raw, err := json.Marshal(map[string]any{"jtis": tooMany})
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, "/api/servers/"+s.ID()+"/ws/deny", bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer route-test-token")
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		assert.Equal(t, http.StatusBadRequest, w.Code)

		raw, err = json.Marshal(map[string]any{"jtis": []string{"jti-a"}})
		require.NoError(t, err)
		req = httptest.NewRequest(http.MethodPost, "/api/servers/"+s.ID()+"/ws/deny", bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer route-test-token")
		req.Header.Set("Content-Type", "application/json")
		w = httptest.NewRecorder()
		router.ServeHTTP(w, req)
		assert.Equal(t, http.StatusNoContent, w.Code)
	})
}
