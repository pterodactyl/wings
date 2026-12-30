package server

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pterodactyl/wings/config"
	"github.com/pterodactyl/wings/environment"
)

func TestHandleServerCrashDecisionMatrix(t *testing.T) {
	t.Run("skips when crash detection is disabled on server", func(t *testing.T) {
		s, env, _, _ := newLifecycleServer(t, map[string]any{"crash_detection_enabled": false}, environment.ProcessOfflineState)
		env.exitCode = 1

		require.NoError(t, s.handleServerCrash())
		assert.Zero(t, env.startCalls.Load())
	})

	t.Run("skips when server is not offline", func(t *testing.T) {
		s, env, _, _ := newLifecycleServer(t, nil, environment.ProcessRunningState)
		env.exitCode = 1

		require.NoError(t, s.handleServerCrash())
		assert.Zero(t, env.startCalls.Load())
	})

	t.Run("ignores clean exit unless DetectCleanExitAsCrash is enabled", func(t *testing.T) {
		s, env, _, _ := newLifecycleServer(t, nil, environment.ProcessOfflineState)
		env.exitCode = 0
		env.oomKilled = false

		require.NoError(t, s.handleServerCrash())
		assert.Zero(t, env.startCalls.Load())

		config.Update(func(c *config.Configuration) {
			c.System.CrashDetection.DetectCleanExitAsCrash = true
		})
		require.NoError(t, s.handleServerCrash())
		assert.Equal(t, int32(1), env.startCalls.Load())
		assert.False(t, s.crasher.LastCrashTime().IsZero())
	})

	t.Run("restarts on OOM kill even with zero exit code", func(t *testing.T) {
		s, env, _, _ := newLifecycleServer(t, nil, environment.ProcessOfflineState)
		env.exitCode = 0
		env.oomKilled = true

		require.NoError(t, s.handleServerCrash())
		assert.Equal(t, int32(1), env.startCalls.Load())
	})

	t.Run("suppresses rapid second crash within cooldown window", func(t *testing.T) {
		s, env, _, _ := newLifecycleServer(t, nil, environment.ProcessOfflineState)
		env.exitCode = 137

		require.NoError(t, s.handleServerCrash())
		assert.Equal(t, int32(1), env.startCalls.Load())

		err := s.handleServerCrash()
		require.Error(t, err)
		assert.True(t, IsTooFrequentCrashError(err), "expected crashTooFrequent error, got %v", err)
		assert.Equal(t, int32(1), env.startCalls.Load(), "second crash within timeout must not restart")
	})

	t.Run("zero cooldown always restarts", func(t *testing.T) {
		s, env, _, _ := newLifecycleServer(t, nil, environment.ProcessOfflineState)
		env.exitCode = 1
		config.Update(func(c *config.Configuration) {
			c.System.CrashDetection.Timeout = 0
		})

		require.NoError(t, s.handleServerCrash())
		require.NoError(t, s.handleServerCrash())
		assert.Equal(t, int32(2), env.startCalls.Load())
	})
}

func TestOnStateChangeResetsResourcesAndTriggersCrashHandler(t *testing.T) {
	t.Run("running to offline resets stats and restarts on non-zero exit", func(t *testing.T) {
		s, env, _, _ := newLifecycleServer(t, nil, environment.ProcessRunningState)
		s.OnStateChange()

		s.resources.UpdateStats(environment.Stats{
			Memory:      128 * 1024 * 1024,
			CpuAbsolute: 42.5,
			Network:     environment.NetworkStats{RxBytes: 1024, TxBytes: 2048},
		})
		require.NotZero(t, s.Proc().Memory)

		env.exitCode = 1
		env.SetState(environment.ProcessOfflineState)
		s.OnStateChange()

		proc := s.Proc()
		assert.Zero(t, proc.Memory)
		assert.Zero(t, proc.CpuAbsolute)
		assert.Zero(t, proc.Network.RxBytes)
		assert.Zero(t, proc.Network.TxBytes)

		select {
		case <-env.startedCh:
		case <-time.After(3 * time.Second):
			t.Fatal("expected crash handler to restart server after Running -> Offline transition")
		}
		assert.Equal(t, int32(1), env.startCalls.Load())
	})

	t.Run("stopping to offline does not trigger crash handler", func(t *testing.T) {
		s, env, _, _ := newLifecycleServer(t, nil, environment.ProcessStoppingState)
		s.OnStateChange()

		env.exitCode = 1
		env.SetState(environment.ProcessOfflineState)
		s.OnStateChange()

		select {
		case <-env.startedCh:
			t.Fatal("expected Stopping -> Offline transition not to trigger crash handler")
		case <-time.After(50 * time.Millisecond):
		}
		assert.Zero(t, env.startCalls.Load())
	})
}
