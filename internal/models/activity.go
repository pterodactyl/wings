package models

import (
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gorm.io/gorm"
)

const (
	// MaxStoredActivityPerServer is the maximum number of unsent activity rows
	// kept for a single server.
	MaxStoredActivityPerServer int64  = 10_000
	activityPruneCheckInterval uint64 = 256
)

var serverActivityInserts sync.Map

// ShouldPruneServerActivity returns true periodically for a server so callers
// can enforce the per-server storage limit without counting on every insert.
func ShouldPruneServerActivity(serverUUID string) bool {
	if serverUUID == "" {
		return false
	}
	v, ok := serverActivityInserts.Load(serverUUID)
	if !ok {
		v, _ = serverActivityInserts.LoadOrStore(serverUUID, &atomic.Uint64{})
	}
	return v.(*atomic.Uint64).Add(1)%activityPruneCheckInterval == 0
}

// ForgetServerActivity removes any in-memory activity counter tracked for a
// deleted server.
func ForgetServerActivity(serverUUID string) {
	if serverUUID != "" {
		serverActivityInserts.Delete(serverUUID)
	}
}

// PruneServerActivity removes the oldest stored activity rows for a single
// server when its row count exceeds limit.
func PruneServerActivity(db *gorm.DB, serverUUID string, limit int64) (int64, error) {
	if limit < 0 || serverUUID == "" {
		return 0, nil
	}
	var count int64
	if tx := db.Model(&Activity{}).Where("server = ?", serverUUID).Count(&count); tx.Error != nil {
		return 0, tx.Error
	}
	if count <= limit {
		return 0, nil
	}
	excess := count - limit
	oldest := db.Model(&Activity{}).Select("id").Where("server = ?", serverUUID).Order("id ASC").Limit(int(excess))
	if tx := db.Where("id IN (?)", oldest).Delete(&Activity{}); tx.Error != nil {
		return 0, tx.Error
	}
	return excess, nil
}

type Event string

type ActivityMeta map[string]interface{}

// Activity defines an activity log event for a server entity performed by a user. This is
// used for tracking commands, power actions, and SFTP events so that they can be reconciled
// and sent back to the Panel instance to be displayed to the user.
type Activity struct {
	ID int `gorm:"primaryKey;not null" json:"-"`
	// User is UUID of the user that triggered this event, or an empty string if the event
	// cannot be tied to a specific user, in which case we will assume it was the system
	// user.
	User JsonNullString `gorm:"type:uuid" json:"user"`
	// Server is the UUID of the server this event is associated with.
	Server string `gorm:"type:uuid;not null" json:"server"`
	// Event is a string that describes what occurred, and is used by the Panel instance to
	// properly associate this event in the activity logs.
	Event Event `gorm:"index;not null" json:"event"`
	// Metadata is either a null value, string, or a JSON blob with additional event specific
	// metadata that can be provided.
	Metadata ActivityMeta `gorm:"serializer:json" json:"metadata"`
	// IP is the IP address that triggered this event, or an empty string if it cannot be
	// determined properly. This should be the connecting user's IP address, and not the
	// internal system IP.
	IP        string    `gorm:"not null" json:"ip"`
	Timestamp time.Time `gorm:"not null" json:"timestamp"`
}

// SetUser sets the current user that performed the action. If an empty string is provided
// it is cast into a null value when stored.
func (a Activity) SetUser(u string) *Activity {
	var ns JsonNullString
	if u == "" {
		if err := ns.Scan(nil); err != nil {
			panic(err)
		}
	} else {
		if err := ns.Scan(u); err != nil {
			panic(err)
		}
	}
	a.User = ns
	return &a
}

// BeforeCreate executes before we create any activity entry to ensure the IP address
// is trimmed down to remove any extraneous data, and the timestamp is set to the current
// system time and then stored as UTC.
func (a *Activity) BeforeCreate(_ *gorm.DB) error {
	if ip, _, err := net.SplitHostPort(strings.TrimSpace(a.IP)); err == nil {
		a.IP = ip
	}
	if a.Timestamp.IsZero() {
		a.Timestamp = time.Now()
	}
	a.Timestamp = a.Timestamp.UTC()
	if a.Metadata == nil {
		a.Metadata = ActivityMeta{}
	}
	return nil
}
