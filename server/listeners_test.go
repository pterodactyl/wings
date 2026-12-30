package server

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/pterodactyl/wings/environment"
	"github.com/pterodactyl/wings/remote"
)

// stateEnvironment is an environment that records the states it is set to.
type stateEnvironment struct {
	environment.ProcessEnvironment
	mu     sync.Mutex
	state  string
	states []string
}

func (e *stateEnvironment) State() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.state
}

func (e *stateEnvironment) SetState(st string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.state = st
	e.states = append(e.states, st)
}

func (e *stateEnvironment) SetStateIf(from, to string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.state != from {
		return false
	}
	e.state = to
	e.states = append(e.states, to)
	return true
}

func (e *stateEnvironment) WaitForStop(context.Context, time.Duration, bool) error {
	return nil
}

func TestConsoleOutputDoesNotChangeState(t *testing.T) {
	for _, st := range []string{environment.ProcessStartingState, environment.ProcessRunningState} {
		t.Run(st, func(t *testing.T) {
			s, err := New(nil)
			if err != nil {
				t.Fatal(err)
			}
			env := &stateEnvironment{state: st}
			s.Environment = env
			s.procConfig = &remote.ProcessConfiguration{}
			s.procConfig.Stop.Type = remote.ProcessStopCommand
			s.procConfig.Stop.Value = "stop"

			// Output that matches the stop command.
			for i := 0; i < 3; i++ {
				s.onConsoleOutput([]byte("stop"))
			}

			if env.State() != st {
				t.Fatalf("expected server to remain %s, got %s (transitions: %v)", st, env.State(), env.states)
			}
		})
	}
}

func TestDiskSpaceLimiterConcurrentResetAndTrigger(t *testing.T) {
	s, err := New(nil)
	if err != nil {
		t.Fatal(err)
	}
	s.Environment = &stateEnvironment{state: environment.ProcessRunningState}
	limiter := newDiskLimiter(s)

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				limiter.Reset()
			}
		}()
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				limiter.Trigger()
			}
		}()
	}
	wg.Wait()
}

func mustLineMatcher(t *testing.T, pattern string) *remote.OutputLineMatcher {
	t.Helper()
	raw, err := json.Marshal(pattern)
	if err != nil {
		t.Fatal(err)
	}
	var m remote.OutputLineMatcher
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	return &m
}

func TestOnConsoleOutputStartupDoneTransition(t *testing.T) {
	t.Run("strips ANSI and transitions Starting to Running on literal match", func(t *testing.T) {
		s, err := New(nil)
		if err != nil {
			t.Fatal(err)
		}
		env := &stateEnvironment{state: environment.ProcessStartingState}
		s.Environment = env
		s.procConfig = &remote.ProcessConfiguration{}
		s.procConfig.Startup.StripAnsi = true
		s.procConfig.Startup.Done = []*remote.OutputLineMatcher{
			mustLineMatcher(t, "Done ("),
		}

		// ANSI color code injected in the middle of the literal string.
		s.onConsoleOutput([]byte("\x1b[32mDo\x1b[0mne (1.2s)!"))

		if env.State() != environment.ProcessRunningState {
			t.Fatalf("expected Starting -> Running transition, got %s", env.State())
		}
	})

	t.Run("preserves ANSI when StripAnsi is disabled", func(t *testing.T) {
		s, err := New(nil)
		if err != nil {
			t.Fatal(err)
		}
		env := &stateEnvironment{state: environment.ProcessStartingState}
		s.Environment = env
		s.procConfig = &remote.ProcessConfiguration{}
		s.procConfig.Startup.StripAnsi = false
		s.procConfig.Startup.Done = []*remote.OutputLineMatcher{
			mustLineMatcher(t, "Done ("),
		}

		s.onConsoleOutput([]byte("\x1b[32mDo\x1b[0mne (1.2s)!"))

		if env.State() != environment.ProcessStartingState {
			t.Fatalf("expected server to stay Starting without StripAnsi, got %s", env.State())
		}
	})

	t.Run("matches regex pattern and does not overwrite Stopping state", func(t *testing.T) {
		s, err := New(nil)
		if err != nil {
			t.Fatal(err)
		}
		env := &stateEnvironment{state: environment.ProcessStartingState}
		s.Environment = env
		s.procConfig = &remote.ProcessConfiguration{}
		s.procConfig.Startup.Done = []*remote.OutputLineMatcher{
			mustLineMatcher(t, `regex:^Listening on :\d+$`),
		}

		s.onConsoleOutput([]byte("Listening on :25565"))
		if env.State() != environment.ProcessRunningState {
			t.Fatalf("expected regex matcher to transition Starting -> Running, got %s", env.State())
		}

		// Stopping state must never be overwritten back to Running.
		env.SetState(environment.ProcessStoppingState)
		s.onConsoleOutput([]byte("Listening on :25565"))
		if env.State() != environment.ProcessStoppingState {
			t.Fatalf("expected Stopping state not to be overwritten, got %s", env.State())
		}
	})
}
