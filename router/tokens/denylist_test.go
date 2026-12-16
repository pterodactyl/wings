package tokens

import (
	"testing"
	"time"

	"github.com/gbrlsnchs/jwt/v3"
)

type denylistable interface {
	Denylisted() bool
}

func resetDenylistState(t *testing.T, bootTime time.Time) {
	t.Helper()

	originalBootTime := wingsBootTime
	wingsBootTime = bootTime
	denylist.Clear()
	userDenylist.Clear()

	t.Cleanup(func() {
		wingsBootTime = originalBootTime
		denylist.Clear()
		userDenylist.Clear()
	})
}

func payloadsIssuedAt(issuedAt time.Time, serverUUID, userUUID string) map[string]denylistable {
	payload := func() jwt.Payload {
		return jwt.Payload{
			IssuedAt: jwt.NumericDate(issuedAt),
			JWTID:    "token-id",
		}
	}

	return map[string]denylistable{
		"websocket": &WebsocketPayload{
			Payload:    payload(),
			ServerUUID: serverUUID,
			UserUUID:   userUUID,
		},
		"file download": &FilePayload{
			Payload:    payload(),
			ServerUuid: serverUUID,
			UserUuid:   userUUID,
		},
		"backup download": &BackupPayload{
			Payload:    payload(),
			ServerUuid: serverUUID,
			UserUuid:   userUUID,
		},
		"file upload": &UploadPayload{
			Payload:    payload(),
			ServerUuid: serverUUID,
			UserUuid:   userUUID,
		},
	}
}

func TestUserBoundPayloadsHonorServerRevocation(t *testing.T) {
	issuedAt := time.Now().Add(-time.Minute)
	resetDenylistState(t, issuedAt.Add(-time.Minute))

	payloads := payloadsIssuedAt(issuedAt, "server", "user")
	for name, payload := range payloads {
		if payload.Denylisted() {
			t.Fatalf("expected fresh %s token to be accepted", name)
		}
	}

	DenyForServer("server", "user")

	for name, payload := range payloads {
		if !payload.Denylisted() {
			t.Fatalf("expected revoked %s token to be denied", name)
		}
	}
}

func TestUserBoundPayloadsAllowTokensIssuedAfterRevocation(t *testing.T) {
	revokedAt := time.Now()
	resetDenylistState(t, revokedAt.Add(-time.Hour))
	userDenylist.Store("server:user", revokedAt)

	for name, payload := range payloadsIssuedAt(revokedAt, "server", "user") {
		if !payload.Denylisted() {
			t.Fatalf("expected %s token issued at revocation time to be denied", name)
		}
	}

	for name, payload := range payloadsIssuedAt(revokedAt.Add(time.Second), "server", "user") {
		if payload.Denylisted() {
			t.Fatalf("expected reissued %s token to be accepted", name)
		}
	}
}

func TestUserBoundPayloadsFailClosedWithoutRevocationClaims(t *testing.T) {
	issuedAt := time.Now()
	resetDenylistState(t, issuedAt.Add(-time.Hour))

	tests := map[string]denylistable{
		"missing issued at": &FilePayload{
			ServerUuid: "server",
			UserUuid:   "user",
		},
		"missing server UUID": &BackupPayload{
			Payload:  jwt.Payload{IssuedAt: jwt.NumericDate(issuedAt)},
			UserUuid: "user",
		},
		"missing user UUID": &UploadPayload{
			Payload:    jwt.Payload{IssuedAt: jwt.NumericDate(issuedAt)},
			ServerUuid: "server",
		},
	}

	for name, payload := range tests {
		if !payload.Denylisted() {
			t.Fatalf("expected token with %s to be denied", name)
		}
	}
}

func TestUserBoundPayloadsRejectTokensIssuedBeforeBoot(t *testing.T) {
	bootTime := time.Now()
	resetDenylistState(t, bootTime)

	for name, payload := range payloadsIssuedAt(bootTime.Add(-time.Second), "server", "user") {
		if !payload.Denylisted() {
			t.Fatalf("expected pre-boot %s token to be denied", name)
		}
	}
}

func TestUserRevocationIsScopedToServerAndUser(t *testing.T) {
	issuedAt := time.Now().Add(-time.Minute)
	resetDenylistState(t, issuedAt.Add(-time.Minute))
	DenyForServer("server", "user")

	for name, payload := range payloadsIssuedAt(issuedAt, "other-server", "user") {
		if payload.Denylisted() {
			t.Fatalf("expected %s token for another server to be accepted", name)
		}
	}

	for name, payload := range payloadsIssuedAt(issuedAt, "server", "other-user") {
		if payload.Denylisted() {
			t.Fatalf("expected %s token for another user to be accepted", name)
		}
	}
}

func TestWebsocketPayloadHasPermission(t *testing.T) {
	issuedAt := time.Now().Add(-time.Minute)
	resetDenylistState(t, issuedAt.Add(-time.Minute))

	wildcard := &WebsocketPayload{
		Payload:     jwt.Payload{IssuedAt: jwt.NumericDate(issuedAt), JWTID: "jti-wildcard"},
		ServerUUID:  "server",
		UserUUID:    "user",
		Permissions: []string{"*"},
	}

	if !wildcard.HasPermission("control.console") {
		t.Fatal("expected wildcard token to grant regular permission")
	}
	if !wildcard.HasPermission("control.start") {
		t.Fatal("expected wildcard token to grant regular control permission")
	}
	for _, adminPerm := range []string{"admin.websocket.errors", "admin.websocket.install", "admin.websocket.transfer"} {
		if wildcard.HasPermission(adminPerm) {
			t.Fatalf("expected wildcard token not to grant %s", adminPerm)
		}
	}

	admin := &WebsocketPayload{
		Payload:     jwt.Payload{IssuedAt: jwt.NumericDate(issuedAt), JWTID: "jti-admin"},
		ServerUUID:  "server",
		UserUUID:    "user",
		Permissions: []string{"admin.websocket.errors"},
	}
	if !admin.HasPermission("admin.websocket.errors") {
		t.Fatal("expected explicit admin permission to be granted")
	}
	if admin.HasPermission("admin.websocket.install") {
		t.Fatal("expected ungranted admin permission to be denied")
	}

	DenyForServer("server", "user")
	if wildcard.HasPermission("control.console") {
		t.Fatal("expected revoked wildcard token to be denied")
	}
	if admin.HasPermission("admin.websocket.errors") {
		t.Fatal("expected revoked explicit admin token to be denied")
	}
}

func TestDenyJTIAndSweepDenylists(t *testing.T) {
	now := time.Now()
	resetDenylistState(t, now.Add(-48*time.Hour))
	origLastSweep := denylistLastSweep.Swap(0)
	t.Cleanup(func() { denylistLastSweep.Store(origLastSweep) })

	DenyJTI("revoked-jti")
	revokedAtVal, ok := denylist.Load("revoked-jti")
	if !ok {
		t.Fatal("expected DenyJTI to record entry")
	}
	revokedAt := revokedAtVal.(time.Time)

	oldPayload := &WebsocketPayload{
		Payload:    jwt.Payload{IssuedAt: jwt.NumericDate(revokedAt), JWTID: "revoked-jti"},
		ServerUUID: "server",
		UserUUID:   "user",
	}
	if !oldPayload.Denylisted() {
		t.Fatal("expected token issued at JTI revocation time to be denied")
	}

	reissuedPayload := &WebsocketPayload{
		Payload:    jwt.Payload{IssuedAt: jwt.NumericDate(revokedAt.Add(time.Second)), JWTID: "revoked-jti"},
		ServerUUID: "server",
		UserUUID:   "user",
	}
	if reissuedPayload.Denylisted() {
		t.Fatal("expected token issued after JTI revocation time to be allowed")
	}

	otherPayload := &WebsocketPayload{
		Payload:    jwt.Payload{IssuedAt: jwt.NumericDate(revokedAt), JWTID: "other-jti"},
		ServerUUID: "server",
		UserUUID:   "user",
	}
	if otherPayload.Denylisted() {
		t.Fatal("expected unrelated JTI to be allowed")
	}

	// Seed expired and fresh entries in both maps and trigger a sweep.
	sweepTime := now.Add(2 * time.Hour)
	denylist.Store("expired-jti", sweepTime.Add(-denylistRetention-time.Minute))
	denylist.Store("fresh-jti", sweepTime.Add(-time.Hour))
	userDenylist.Store("s:expired-user", sweepTime.Add(-denylistRetention-time.Minute))
	userDenylist.Store("s:fresh-user", sweepTime.Add(-time.Hour))

	denylistLastSweep.Store(0)
	sweepDenylists(sweepTime)

	if _, exists := denylist.Load("expired-jti"); exists {
		t.Fatal("expected expired JTI entry to be swept")
	}
	if _, exists := denylist.Load("fresh-jti"); !exists {
		t.Fatal("expected fresh JTI entry to be retained")
	}
	if _, exists := userDenylist.Load("s:expired-user"); exists {
		t.Fatal("expected expired user denylist entry to be swept")
	}
	if _, exists := userDenylist.Load("s:fresh-user"); !exists {
		t.Fatal("expected fresh user denylist entry to be retained")
	}

	// A second sweep within denylistSweepInterval should be skipped.
	denylist.Store("skipped-sweep-jti", sweepTime.Add(-denylistRetention-time.Hour))
	sweepDenylists(sweepTime.Add(denylistSweepInterval / 2))
	if _, exists := denylist.Load("skipped-sweep-jti"); !exists {
		t.Fatal("expected sweep within interval to be throttled")
	}
}
