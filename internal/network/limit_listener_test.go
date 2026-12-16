package network

import (
	"context"
	"log/slog"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

type recordHandler struct {
	mu      sync.Mutex
	entries []string
}

func (h *recordHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *recordHandler) WithAttrs([]slog.Attr) slog.Handler       { return h }
func (h *recordHandler) WithGroup(string) slog.Handler            { return h }
func (h *recordHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	h.entries = append(h.entries, r.Message)
	h.mu.Unlock()
	return nil
}

func (h *recordHandler) snapshot() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]string, len(h.entries))
	copy(out, h.entries)
	return out
}

// Connections waiting on the limit are otherwise not logged at all, which left
// operators with nothing to go on when a node stopped accepting connections.
func TestLimitListenerWarnsWhenTheLimitIsReached(t *testing.T) {
	handler := &recordHandler{}
	previous := slog.Default()
	slog.SetDefault(slog.New(handler))
	t.Cleanup(func() { slog.SetDefault(previous) })

	inner, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	l := LimitListener(inner, 2, "test").(*limitListener)
	defer l.Close()

	var accepted []net.Conn
	for i := 0; i < 2; i++ {
		client, err := net.Dial("tcp", l.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()
		c, err := l.Accept()
		if err != nil {
			t.Fatal(err)
		}
		accepted = append(accepted, c)
		if entries := handler.snapshot(); i == 0 && len(entries) != 0 {
			t.Fatalf("expected no warning below the limit, got %q", entries[0])
		}
	}
	if entries := handler.snapshot(); len(entries) != 1 || !strings.Contains(entries[0], "test: reached the maximum number of open connections") {
		t.Fatalf("expected one warning once the limit was reached, got %v", entries)
	}

	// Closing a connection more than once only frees its slot once.
	_ = accepted[0].Close()
	_ = accepted[0].Close()
	if n := l.open.Load(); n != 1 {
		t.Fatalf("expected one open connection, got %d", n)
	}

	// The connection that was closed makes room for another one.
	client, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	done := make(chan net.Conn, 1)
	go func() {
		c, _ := l.Accept()
		done <- c
	}()
	select {
	case c := <-done:
		_ = c.Close()
	case <-time.After(5 * time.Second):
		t.Fatal("expected a connection to be accepted after another was closed")
	}
	// The warning is only logged once a minute.
	if entries := handler.snapshot(); len(entries) != 1 {
		t.Fatalf("expected the warning to not be repeated within a minute, got %d entries", len(entries))
	}
}
