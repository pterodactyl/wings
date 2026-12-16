package tokens

import (
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/apex/log"
	"github.com/golang-jwt/jwt/v5"
)

// The time at which Wings was booted. No JWT's created before this time are allowed to
// connect to the socket since they may have been marked as denied already and therefore
// could be invalid at this point.
//
// By doing this we make it so that a user who gets disconnected from Wings due to a Wings
// reboot just needs to request a new token as if their old token had expired naturally.
var wingsBootTime = time.Now()

// A map that contains any JTI's that have been denied by the Panel and the time at which
// they were marked as denied. Therefore any JWT with the same JTI and an IssuedTime that
// is the same as or before this time should be considered invalid.
//
// This is used to allow the Panel to revoke tokens en-masse for a given user & server
// combination since the JTI for tokens is just MD5(user.id + server.uuid). When a server
// is booted this listing is fetched from the panel and the Websocket is dynamically updated.
//
// deprecated: prefer use of userDenylist
var (
	denylist          sync.Map
	userDenylist      sync.Map
	denylistLastSweep atomic.Int64
)

const (
	denylistRetention     = 24 * time.Hour
	denylistSweepInterval = time.Hour
)

func sweepDenylists(now time.Time) {
	last := denylistLastSweep.Load()
	nowNs := now.UnixNano()
	if nowNs-last < int64(denylistSweepInterval) {
		return
	}
	if !denylistLastSweep.CompareAndSwap(last, nowNs) {
		return
	}
	cutoff := now.Add(-denylistRetention)
	denylist.Range(func(key, value any) bool {
		if t, ok := value.(time.Time); ok && t.Before(cutoff) {
			denylist.Delete(key)
		}
		return true
	})
	userDenylist.Range(func(key, value any) bool {
		if t, ok := value.(time.Time); ok && t.Before(cutoff) {
			userDenylist.Delete(key)
		}
		return true
	})
}

// Adds a JTI to the denylist by marking any JWTs generated before the current time as
// being invalid if they use the same JTI.
//
// deprecated: prefer the use of DenyForServer
func DenyJTI(jti string) {
	log.WithField("jti", jti).Debugf("adding \"%s\" to JTI denylist", jti)

	now := time.Now()
	denylist.Store(jti, now)
	sweepDenylists(now)
}

// DenyForServer adds a user UUID to the denylist marking any existing JWTs issued
// to the user as being invalid. This is associated with the user.
func DenyForServer(s string, u string) {
	log.WithField("user_uuid", u).WithField("server_uuid", s).Debugf("denying all JWTs created at or before current time for user \"%s\"", u)

	now := time.Now()
	userDenylist.Store(strings.Join([]string{s, u}, ":"), now)
	sweepDenylists(now)
}

// Checks if a user-bound JWT has been denied because it was issued before Wings
// booted, or before the Panel revoked the user's access to a server.
func isDenylisted(payload *jwt.RegisteredClaims, serverUUID, userUUID string) bool {
	// A token without all of the claims needed to check revocation cannot be
	// safely accepted.
	if payload.IssuedAt == nil || serverUUID == "" || userUUID == "" {
		return true
	}

	if payload.IssuedAt.Before(wingsBootTime) {
		return true
	}

	// This list is deprecated, but we maintain the check here so that custom
	// instances are able to continue working. We'll remove it in a future release.
	if t, ok := denylist.Load(payload.ID); ok {
		if !payload.IssuedAt.After(t.(time.Time)) {
			return true
		}
	}

	if t, ok := userDenylist.Load(strings.Join([]string{serverUUID, userUUID}, ":")); ok {
		if !payload.IssuedAt.After(t.(time.Time)) {
			return true
		}
	}

	return false
}

// WebsocketPayload defines the JWT payload for a websocket connection. This JWT is passed along to
// the websocket after it has been connected to by sending an "auth" event.
type WebsocketPayload struct {
	jwt.RegisteredClaims
	sync.RWMutex
	Scoped

	UserUUID    string   `json:"user_uuid"`
	ServerUUID  string   `json:"server_uuid"`
	Permissions []string `json:"permissions"`
}

// Returns the JWT registered claims.
func (p *WebsocketPayload) GetPayload() *jwt.RegisteredClaims {
	p.RLock()
	defer p.RUnlock()

	return &p.RegisteredClaims
}

// Returns the UUID of the server associated with this JWT.
func (p *WebsocketPayload) GetServerUuid() string {
	p.RLock()
	defer p.RUnlock()

	return p.ServerUUID
}

// Check if the JWT has been marked as denied by the instance due to either being issued
// before Wings was booted, or because we have denied all tokens with the same JTI
// occurring before a set time.
func (p *WebsocketPayload) Denylisted() bool {
	return isDenylisted(&p.RegisteredClaims, p.ServerUUID, p.UserUUID)
}

// Checks if the given token payload has a permission string.
func (p *WebsocketPayload) HasPermission(permission string) bool {
	p.RLock()
	defer p.RUnlock()

	for _, k := range p.Permissions {
		if k == permission || (!strings.HasPrefix(permission, "admin") && k == "*") {
			return !p.Denylisted()
		}
	}

	return false
}
