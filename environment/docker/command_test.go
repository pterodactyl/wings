package docker

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/docker/docker/api/types"

	"github.com/pterodactyl/wings/environment"
	"github.com/pterodactyl/wings/events"
	"github.com/pterodactyl/wings/system"
)

// attachedEnvironment returns an environment attached to one end of a pipe,
// returning the other end, which receives the process input.
func attachedEnvironment(t *testing.T) (*Environment, net.Conn) {
	t.Helper()
	local, remote := net.Pipe()
	t.Cleanup(func() {
		_ = local.Close()
		_ = remote.Close()
	})
	e := &Environment{meta: &Metadata{}, st: system.NewAtomicString(environment.ProcessRunningState)}
	e.SetStream(&types.HijackedResponse{Conn: local})
	return e, remote
}

// Commands may not contain control characters, other than tabs.
func TestSendCommandRejectsControlCharacters(t *testing.T) {
	e, input := attachedEnvironment(t)
	received := make(chan string, 1)
	go func() {
		b := make([]byte, 64)
		n, _ := input.Read(b)
		received <- string(b[:n])
	}()

	for _, c := range []string{"\x10\x11", "say \x10", "\x03", "\x1b[A", "\x7f"} {
		if err := e.SendCommand(c); err == nil {
			t.Errorf("expected command %q to be rejected", c)
		}
	}
	if err := e.SendCommand("say\thello world"); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-received:
		if got != "say\thello world\n" {
			t.Fatalf("expected only the valid command to be sent, got %q", got)
		}
	case <-time.After(time.Second * 2):
		t.Fatal("expected the valid command to be sent")
	}
}

// Sending a command times out if the process does not read its input.
func TestSendCommandDoesNotBlockForever(t *testing.T) {
	previous := commandWriteTimeout
	commandWriteTimeout = time.Millisecond * 200
	t.Cleanup(func() { commandWriteTimeout = previous })

	e, _ := attachedEnvironment(t)
	done := make(chan error, 1)
	go func() { done <- e.SendCommand("say hello") }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected an error when the command could not be written")
		}
	case <-time.After(time.Second * 3):
		t.Fatal("expected sending the command to time out")
	}
}

// Concurrent SendCommand calls must not extend the write deadline of an already
// blocked write.
func TestConcurrentSendCommandDoesNotExtendWriteDeadline(t *testing.T) {
	previous := commandWriteTimeout
	commandWriteTimeout = time.Millisecond * 200
	t.Cleanup(func() { commandWriteTimeout = previous })

	e, _ := attachedEnvironment(t)
	firstDone := make(chan error, 1)
	go func() { firstDone <- e.SendCommand("first") }()

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(40 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				wg.Add(1)
				go func() {
					defer wg.Done()
					_ = e.SendCommand("follow-up")
				}()
			}
		}
	}()

	select {
	case err := <-firstDone:
		if err == nil {
			t.Fatal("expected blocked write to fail with timeout")
		}
	case <-time.After(time.Second):
		t.Fatal("expected first SendCommand to time out without being extended")
	}

	close(stop)
	e.SetStream(nil)
	wg.Wait()
}

func TestSendCommandContextRespectsCancellation(t *testing.T) {
	previous := commandWriteTimeout
	commandWriteTimeout = time.Second * 5
	t.Cleanup(func() { commandWriteTimeout = previous })

	e, _ := attachedEnvironment(t)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- e.sendCommandContext(ctx, "stop") }()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected canceled command write to return an error")
		}
	case <-time.After(time.Second):
		t.Fatal("expected sendCommandContext to abort promptly when context is canceled")
	}
}

func TestSetStateIfDoesNotOverwriteStoppingState(t *testing.T) {
	e := &Environment{
		meta:    &Metadata{},
		st:      system.NewAtomicString(environment.ProcessStartingState),
		emitter: events.NewBus(),
	}

	e.SetState(environment.ProcessStoppingState)
	if e.SetStateIf(environment.ProcessStartingState, environment.ProcessRunningState) {
		t.Fatal("expected transition from starting to running to fail once stopping")
	}
	if got := e.State(); got != environment.ProcessStoppingState {
		t.Fatalf("expected state to remain stopping, got %s", got)
	}

	e.SetState(environment.ProcessStartingState)
	if !e.SetStateIf(environment.ProcessStartingState, environment.ProcessRunningState) {
		t.Fatal("expected transition from starting to running to succeed")
	}
	if got := e.State(); got != environment.ProcessRunningState {
		t.Fatalf("expected state to become running, got %s", got)
	}
}

func TestClearStreamAndCloseStreamLifecycle(t *testing.T) {
	c1, r1 := net.Pipe()
	c2, r2 := net.Pipe()
	t.Cleanup(func() {
		_ = c1.Close()
		_ = r1.Close()
		_ = c2.Close()
		_ = r2.Close()
	})

	s1 := &types.HijackedResponse{Conn: c1}
	s2 := &types.HijackedResponse{Conn: c2}
	e := &Environment{meta: &Metadata{}, st: system.NewAtomicString(environment.ProcessRunningState)}
	e.SetStream(s2)

	// Clearing a stale stream pointer must leave the active stream untouched.
	e.clearStream(s1)
	if !e.IsAttached() {
		t.Fatal("expected active stream to remain attached when clearing a different stream")
	}

	// Closing detaches the active stream and closes its underlying connection.
	e.closeStream()
	if e.IsAttached() {
		t.Fatal("expected stream to be detached after closeStream")
	}
	if _, err := r2.Read(make([]byte, 1)); err == nil {
		t.Fatal("expected underlying pipe to be closed by closeStream")
	}
}
