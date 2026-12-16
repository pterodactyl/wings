package websocket

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/gorilla/websocket"

	"github.com/pterodactyl/wings/config"
	"github.com/pterodactyl/wings/environment"
	"github.com/pterodactyl/wings/remote"
	"github.com/pterodactyl/wings/router/tokens"
	"github.com/pterodactyl/wings/server"
)

const (
	serverUuid      = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	otherServerUuid = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
)

var errCommandSent = errors.New("command sent")

// commandEnvironment is a running environment that records the commands sent
// to it.
type commandEnvironment struct {
	environment.ProcessEnvironment
	commands atomic.Int64
}

func (e *commandEnvironment) State() string {
	return environment.ProcessRunningState
}

func (e *commandEnvironment) SendCommand(string) error {
	e.commands.Add(1)
	// Returning an error skips saving the activity, which needs a database.
	return errCommandSent
}

func setupHandlerWithClient(t *testing.T) (*Handler, *commandEnvironment, *websocket.Conn) {
	t.Helper()

	cfg, err := config.NewAtPath(filepath.Join(t.TempDir(), "config.yml"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.AuthenticationToken = "test-token"
	config.Set(cfg)

	s, err := server.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	settings, _ := json.Marshal(map[string]string{"uuid": serverUuid})
	if err := s.SyncWithConfiguration(remote.ServerConfigurationResponse{Settings: settings, ProcessConfiguration: &remote.ProcessConfiguration{}}); err != nil {
		t.Fatal(err)
	}
	env := &commandEnvironment{}
	s.Environment = env

	conns := make(chan *websocket.Conn, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		conns <- c
	}))
	t.Cleanup(srv.Close)

	client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })

	return &Handler{Connection: <-conns, server: s, limiter: NewLimiter()}, env, client
}

func setupHandler(t *testing.T) (*Handler, *commandEnvironment) {
	t.Helper()
	h, env, client := setupHandlerWithClient(t)
	go func() {
		for {
			if _, _, err := client.ReadMessage(); err != nil {
				return
			}
		}
	}()
	return h, env
}

func readClientMessage(t *testing.T, client *websocket.Conn) Message {
	t.Helper()
	if err := client.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	var msg Message
	if err := client.ReadJSON(&msg); err != nil {
		t.Fatalf("failed to read websocket message: %v", err)
	}
	return msg
}

func signToken(t *testing.T, forServer string, permissions ...string) (string, *tokens.WebsocketPayload) {
	t.Helper()
	return signTokenFor(t, forServer, "cccccccc-cccc-4ccc-8ccc-cccccccccccc", permissions...)
}

func signTokenFor(t *testing.T, forServer string, userUuid string, permissions ...string) (string, *tokens.WebsocketPayload) {
	t.Helper()
	// Tokens issued before Wings booted are rejected, and the issued time only has
	// second precision.
	now := time.Now().Add(time.Second * 2)
	payload := tokens.WebsocketPayload{
		RegisteredClaims: jwt.RegisteredClaims{
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(time.Minute * 10)),
		},
		Scoped:      tokens.Scoped{Scope: string(tokens.Websocket)},
		UserUUID:    userUuid,
		ServerUUID:  forServer,
		Permissions: permissions,
	}
	b, err := jwt.NewWithClaims(jwt.SigningMethodHS256, &payload).SignedString(config.GetJwtSecret())
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := NewTokenPayload([]byte(b))
	if err != nil {
		t.Fatal(err)
	}
	return b, parsed
}

func TestAuthenticationRejectsTokenForDifferentServer(t *testing.T) {
	h, _ := setupHandler(t)
	_, current := signToken(t, serverUuid, PermissionConnect)
	other, _ := signToken(t, otherServerUuid, PermissionConnect, PermissionSendCommand)
	h.setJwt(current)

	err := h.HandleInbound(context.Background(), Message{Event: AuthenticationEvent, Args: []string{other}})
	if !errors.Is(err, ErrJwtUuidMismatch) {
		t.Fatalf("expected a token for a different server to be rejected, got %v", err)
	}
	if h.GetJwt() != current {
		t.Fatal("expected the token on the socket to be unchanged")
	}
}

// Messages on a socket are handled concurrently, and commands are only ever
// authorized by a token for the server the socket belongs to.
func TestCommandIsNotAuthorizedByTokenForDifferentServer(t *testing.T) {
	if runtime.GOMAXPROCS(0) < 2 {
		t.Skip("the messages cannot be handled concurrently with a single CPU")
	}
	h, env := setupHandler(t)
	_, current := signToken(t, serverUuid, PermissionConnect)
	other, _ := signToken(t, otherServerUuid, PermissionConnect, PermissionSendCommand)

	deadline := time.Now().Add(time.Second * 5)
	for i := 0; i < 20000 && time.Now().Before(deadline); i++ {
		h.setJwt(current)
		h.limiter = NewLimiter()

		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = h.HandleInbound(context.Background(), Message{Event: AuthenticationEvent, Args: []string{other}})
		}()
		// Vary the order the two messages are handled in.
		for n := 0; n < i%64; n++ {
			_ = n * n
		}
		_ = h.HandleInbound(context.Background(), Message{Event: SendCommandEvent, Args: []string{"say hello"}})
		wg.Wait()

		if n := env.commands.Load(); n > 0 {
			t.Fatalf("expected the command to be refused (iteration %d, %d commands)", i, n)
		}
	}
}

func TestLimiterUsesNormalizedEventKeys(t *testing.T) {
	h, _ := setupHandler(t)

	for i := 0; i < 50; i++ {
		ev := Event("unknown-" + strings.Repeat("x", i+1))
		if err := h.HandleInbound(context.Background(), Message{Event: ev}); err != nil {
			t.Fatalf("unexpected error for unknown event: %v", err)
		}
	}

	h.limiter.mu.RLock()
	if len(h.limiter.throttles) != 0 {
		h.limiter.mu.RUnlock()
		t.Fatalf("expected unknown events not to populate throttle state, got %d entries", len(h.limiter.throttles))
	}
	h.limiter.mu.RUnlock()

	for i := 0; i < 20; i++ {
		_ = h.IsThrottled(Event("custom-" + strings.Repeat("y", i+1)))
	}

	h.limiter.mu.RLock()
	defer h.limiter.mu.RUnlock()
	if len(h.limiter.throttles) != 1 {
		t.Fatalf("expected normalized default bucket in throttles, got %d entries", len(h.limiter.throttles))
	}
	if _, ok := h.limiter.throttles["_default"]; !ok {
		t.Fatalf("expected _default key in throttles, got %v", h.limiter.throttles)
	}
}

func TestSendJsonRespectsEventPermissions(t *testing.T) {
	tests := []struct {
		name         string
		event        Event
		withoutPerms []string
		permission   string
	}{
		{
			name:         "install output",
			event:        server.InstallOutputEvent,
			withoutPerms: []string{PermissionConnect, "*"},
			permission:   PermissionReceiveInstall,
		},
		{
			name:         "backup completed",
			event:        server.BackupCompletedEvent,
			withoutPerms: []string{PermissionConnect},
			permission:   PermissionReceiveBackups,
		},
		{
			name:         "backup completed scoped event",
			event:        server.BackupCompletedEvent + ":11111111-1111-4111-8111-111111111111",
			withoutPerms: []string{PermissionConnect},
			permission:   PermissionReceiveBackups,
		},
		{
			name:         "transfer logs",
			event:        server.TransferLogsEvent,
			withoutPerms: []string{PermissionConnect, "*"},
			permission:   PermissionReceiveTransfer,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, _, client := setupHandlerWithClient(t)

			// Without the required permission, the gated event must be dropped and
			// the following sentinel event arrives first.
			_, withoutPerm := signToken(t, serverUuid, tt.withoutPerms...)
			h.setJwt(withoutPerm)
			if err := h.SendJson(Message{Event: tt.event, Args: []string{"sensitive"}}); err != nil {
				t.Fatalf("SendJson returned error: %v", err)
			}
			if err := h.SendJson(Message{Event: server.ConsoleOutputEvent, Args: []string{"sentinel"}}); err != nil {
				t.Fatalf("SendJson sentinel returned error: %v", err)
			}
			got := readClientMessage(t, client)
			if got.Event != server.ConsoleOutputEvent {
				t.Fatalf("expected gated event %q to be dropped and sentinel received, got %q", tt.event, got.Event)
			}

			// With the required permission, the event is delivered.
			_, withPerm := signToken(t, serverUuid, PermissionConnect, tt.permission)
			h.setJwt(withPerm)
			if err := h.SendJson(Message{Event: tt.event, Args: []string{"allowed"}}); err != nil {
				t.Fatalf("SendJson with permission returned error: %v", err)
			}
			got = readClientMessage(t, client)
			if got.Event != tt.event || len(got.Args) != 1 || got.Args[0] != "allowed" {
				t.Fatalf("expected event %q with payload [allowed], got %#v", tt.event, got)
			}
		})
	}
}

func TestSendErrorJsonRedactsWithoutPermission(t *testing.T) {
	h, _, client := setupHandlerWithClient(t)

	// Regular user (even with "*") receives a generic error message.
	_, regular := signToken(t, serverUuid, PermissionConnect, "*")
	h.setJwt(regular)
	if err := h.SendErrorJson(Message{Event: SendCommandEvent}, errors.New("internal database detail"), false); err != nil {
		t.Fatalf("SendErrorJson failed: %v", err)
	}
	msg := readClientMessage(t, client)
	if msg.Event != ErrorEvent {
		t.Fatalf("expected %q event, got %q", ErrorEvent, msg.Event)
	}
	if len(msg.Args) != 1 || strings.Contains(msg.Args[0], "internal database detail") {
		t.Fatalf("expected internal error details to be redacted, got %#v", msg.Args)
	}
	if !strings.Contains(msg.Args[0], "an unexpected error was encountered") {
		t.Fatalf("expected generic error message, got %q", msg.Args[0])
	}

	// JWT errors are always reported as JwtErrorEvent with the JWT error reason.
	if err := h.SendErrorJson(Message{Event: AuthenticationEvent}, ErrJwtOnDenylist, false); err != nil {
		t.Fatalf("SendErrorJson JWT error failed: %v", err)
	}
	msg = readClientMessage(t, client)
	if msg.Event != JwtErrorEvent {
		t.Fatalf("expected %q event, got %q", JwtErrorEvent, msg.Event)
	}
	if len(msg.Args) != 1 || !strings.Contains(msg.Args[0], ErrJwtOnDenylist.Error()) {
		t.Fatalf("expected JWT error reason in message, got %#v", msg.Args)
	}

	// Admin with PermissionReceiveErrors receives the full error string.
	_, admin := signToken(t, serverUuid, PermissionConnect, PermissionReceiveErrors)
	h.setJwt(admin)
	if err := h.SendErrorJson(Message{Event: SendCommandEvent}, errors.New("detailed failure reason"), false); err != nil {
		t.Fatalf("SendErrorJson for admin failed: %v", err)
	}
	msg = readClientMessage(t, client)
	if msg.Event != ErrorEvent {
		t.Fatalf("expected %q event, got %q", ErrorEvent, msg.Event)
	}
	if len(msg.Args) != 1 || !strings.Contains(msg.Args[0], "detailed failure reason") {
		t.Fatalf("expected full error text for admin, got %#v", msg.Args)
	}
}
