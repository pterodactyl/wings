package server

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pterodactyl/wings/config"
	"github.com/pterodactyl/wings/environment"
	"github.com/pterodactyl/wings/remote"
	"github.com/pterodactyl/wings/server/filesystem"
	"github.com/pterodactyl/wings/system"
)

type lifecyclePanel struct {
	remote.Client
	mu    sync.Mutex
	cfg   remote.ServerConfigurationResponse
	err   error
	calls int
}

func (p *lifecyclePanel) GetServerConfiguration(context.Context, string) (remote.ServerConfigurationResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	if p.err != nil {
		return remote.ServerConfigurationResponse{}, p.err
	}
	return p.cfg, nil
}

type lifecycleEnv struct {
	environment.ProcessEnvironment
	mu             sync.Mutex
	cfg            *environment.Configuration
	state          string
	exitCode       uint32
	oomKilled      bool
	exitErr        error
	startErr       error
	waitForStopErr error
	terminateErr   error
	startCalls     atomic.Int32
	stopCalls      atomic.Int32
	terminateCalls atomic.Int32
	lastSignal     string
	startedCh      chan struct{}
}

func newLifecycleEnv(initialState string) *lifecycleEnv {
	return &lifecycleEnv{
		cfg:       environment.NewConfiguration(environment.Settings{}, nil),
		state:     initialState,
		startedCh: make(chan struct{}, 4),
	}
}

func (e *lifecycleEnv) Config() *environment.Configuration { return e.cfg }

func (e *lifecycleEnv) InSituUpdate() error { return nil }

func (e *lifecycleEnv) State() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.state
}

func (e *lifecycleEnv) SetState(st string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.state = st
}

func (e *lifecycleEnv) SetStateIf(from, to string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.state != from {
		return false
	}
	e.state = to
	return true
}

func (e *lifecycleEnv) Start(context.Context) error {
	e.startCalls.Add(1)
	select {
	case e.startedCh <- struct{}{}:
	default:
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.startErr
}

func (e *lifecycleEnv) WaitForStop(context.Context, time.Duration, bool) error {
	e.stopCalls.Add(1)
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.waitForStopErr
}

func (e *lifecycleEnv) Terminate(_ context.Context, signal string) error {
	e.terminateCalls.Add(1)
	e.mu.Lock()
	e.lastSignal = signal
	err := e.terminateErr
	e.mu.Unlock()
	return err
}

func (e *lifecycleEnv) ExitState() (uint32, bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.exitCode, e.oomKilled, e.exitErr
}

func newLifecycleServer(t *testing.T, settings map[string]any, initialState string) (*Server, *lifecycleEnv, *lifecyclePanel, string) {
	t.Helper()

	root := t.TempDir()
	cfg, err := config.NewAtPath(filepath.Join(root, "config.yml"))
	require.NoError(t, err)
	cfg.AuthenticationToken = "lifecycle-test-token"
	cfg.System.Data = filepath.Join(root, "volumes")
	cfg.System.CheckPermissionsOnBoot = false
	cfg.System.CrashDetection.CrashDetectionEnabled = true
	cfg.System.CrashDetection.DetectCleanExitAsCrash = false
	cfg.System.CrashDetection.Timeout = 60
	cfg.System.User.Uid = os.Getuid()
	cfg.System.User.Gid = os.Getgid()
	config.Set(cfg)

	serverID := uuid.NewString()
	merged := map[string]any{
		"uuid":                    serverID,
		"suspended":               false,
		"crash_detection_enabled": true,
		"build": map[string]any{
			"disk_space": 0,
		},
	}
	for k, v := range settings {
		merged[k] = v
	}
	raw, err := json.Marshal(merged)
	require.NoError(t, err)

	panel := &lifecyclePanel{
		cfg: remote.ServerConfigurationResponse{
			Settings:             raw,
			ProcessConfiguration: &remote.ProcessConfiguration{},
		},
	}

	s, err := New(panel)
	require.NoError(t, err)
	t.Cleanup(s.CleanupForDestroy)
	require.NoError(t, s.SyncWithConfiguration(panel.cfg))

	srvRoot := filepath.Join(cfg.System.Data, serverID)
	require.NoError(t, os.MkdirAll(srvRoot, 0o755))
	s.fs, err = filesystem.New(srvRoot, s.DiskSpace(), nil)
	require.NoError(t, err)

	env := newLifecycleEnv(initialState)
	s.Environment = env
	return s, env, panel, srvRoot
}

func TestHandlePowerActionRejectsProtectedStates(t *testing.T) {
	tests := []struct {
		name    string
		set     func(*Server)
		wantErr error
	}{
		{name: "installing", set: func(s *Server) { s.SetInstalling(true) }, wantErr: ErrServerIsInstalling},
		{name: "transferring", set: func(s *Server) { s.SetTransferring(true) }, wantErr: ErrServerIsTransferring},
		{name: "restoring", set: func(s *Server) { s.SetRestoring(true) }, wantErr: ErrServerIsRestoring},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, env, _, _ := newLifecycleServer(t, nil, environment.ProcessOfflineState)
			tt.set(s)

			for _, action := range []PowerAction{PowerActionStart, PowerActionStop, PowerActionRestart, PowerActionTerminate} {
				err := s.HandlePowerAction(action)
				assert.ErrorIs(t, err, tt.wantErr, "action %s", action)
			}
			assert.Zero(t, env.startCalls.Load())
			assert.Zero(t, env.stopCalls.Load())
			assert.Zero(t, env.terminateCalls.Load())
		})
	}
}

func TestHandlePowerActionStartGuards(t *testing.T) {
	t.Run("rejects start when already running", func(t *testing.T) {
		s, env, _, _ := newLifecycleServer(t, nil, environment.ProcessRunningState)
		err := s.HandlePowerAction(PowerActionStart)
		assert.ErrorIs(t, err, ErrIsRunning)
		assert.Zero(t, env.startCalls.Load())
	})

	t.Run("rejects start when suspended and disconnects active sessions", func(t *testing.T) {
		s, env, _, _ := newLifecycleServer(t, map[string]any{"suspended": true}, environment.ProcessOfflineState)
		sftpCtx := s.Sftp().Context("user-1")
		require.NoError(t, sftpCtx.Err())

		err := s.HandlePowerAction(PowerActionStart)
		assert.ErrorIs(t, err, ErrSuspended)
		assert.Zero(t, env.startCalls.Load())
		assert.Error(t, sftpCtx.Err(), "expected suspended sync to cancel active SFTP sessions")
	})

	t.Run("rejects start when disk quota is exceeded", func(t *testing.T) {
		// DiskSpace in server config is in MiB (1 MiB = 1048576 bytes).
		s, env, _, srvRoot := newLifecycleServer(t, map[string]any{
			"build": map[string]any{"disk_space": 1},
		}, environment.ProcessOfflineState)
		// Write > 1 MiB so HasSpaceErr fails.
		require.NoError(t, os.WriteFile(filepath.Join(srvRoot, "big.bin"), make([]byte, 2*1024*1024), 0o644))

		err := s.HandlePowerAction(PowerActionStart)
		require.Error(t, err)
		assert.True(t, filesystem.IsErrorCode(err, filesystem.ErrCodeDiskSpace), "expected disk space error, got %v", err)
		assert.Zero(t, env.startCalls.Load())
	})

	t.Run("starts clean offline server", func(t *testing.T) {
		s, env, panel, _ := newLifecycleServer(t, nil, environment.ProcessOfflineState)
		require.NoError(t, s.HandlePowerAction(PowerActionStart))
		assert.Equal(t, int32(1), env.startCalls.Load())
		panel.mu.Lock()
		assert.Equal(t, 1, panel.calls)
		panel.mu.Unlock()
	})
}

func TestHandlePowerActionLockAndTerminateBypass(t *testing.T) {
	s, env, _, _ := newLifecycleServer(t, nil, environment.ProcessOfflineState)

	// Hold the power lock to simulate an in-progress power action.
	require.NoError(t, s.powerLock.Acquire())
	assert.True(t, s.ExecutingPowerAction())

	// Non-waiting start fails immediately while lock is held.
	err := s.HandlePowerAction(PowerActionStart)
	require.ErrorIs(t, err, system.ErrLockerLocked)
	assert.Zero(t, env.startCalls.Load())

	// Waiting stop times out after waitSeconds when lock stays held.
	start := time.Now()
	err = s.HandlePowerAction(PowerActionStop, 1)
	require.ErrorIs(t, err, system.ErrLockerLocked)
	assert.GreaterOrEqual(t, time.Since(start), 900*time.Millisecond)
	assert.Zero(t, env.stopCalls.Load())

	// Terminate bypasses the held lock and sends SIGKILL.
	require.NoError(t, s.HandlePowerAction(PowerActionTerminate))
	assert.Equal(t, int32(1), env.terminateCalls.Load())
	env.mu.Lock()
	assert.Equal(t, "SIGKILL", env.lastSignal)
	env.mu.Unlock()

	// Releasing the lock lets normal power actions proceed again.
	s.powerLock.Release()
	assert.False(t, s.ExecutingPowerAction())
	require.NoError(t, s.HandlePowerAction(PowerActionStop))
	assert.Equal(t, int32(1), env.stopCalls.Load())

	// Once destroyed (server deletion), even Terminate returns ErrLockerDestroyed.
	s.powerLock.Destroy()
	err = s.HandlePowerAction(PowerActionTerminate)
	assert.ErrorIs(t, err, system.ErrLockerDestroyed)
}

func TestHandlePowerActionRestartAbortsWhenWaitForStopFails(t *testing.T) {
	t.Run("wait failure aborts restart before start", func(t *testing.T) {
		s, env, panel, _ := newLifecycleServer(t, nil, environment.ProcessRunningState)
		env.waitForStopErr = errors.New("container refused to stop")

		err := s.HandlePowerAction(PowerActionRestart)
		require.ErrorIs(t, err, env.waitForStopErr)
		assert.Equal(t, int32(1), env.stopCalls.Load())
		assert.Zero(t, env.startCalls.Load())
		panel.mu.Lock()
		assert.Zero(t, panel.calls)
		panel.mu.Unlock()
	})

	t.Run("successful stop proceeds to pre-boot and start", func(t *testing.T) {
		s, env, _, _ := newLifecycleServer(t, nil, environment.ProcessRunningState)
		require.NoError(t, s.HandlePowerAction(PowerActionRestart))
		assert.Equal(t, int32(1), env.stopCalls.Load())
		assert.Equal(t, int32(1), env.startCalls.Load())
	})
}
