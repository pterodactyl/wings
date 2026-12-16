package sftp

import (
	"sync"
	"time"

	"emperror.dev/errors"
	"github.com/apex/log"

	"github.com/pterodactyl/wings/internal/database"
	"github.com/pterodactyl/wings/internal/models"
	"github.com/pterodactyl/wings/server"
)

const maxDedupEntries = 4096

type eventHandler struct {
	ip     string
	user   string
	server string

	mu           sync.Mutex
	recentMinute string
	recentWrites map[string]struct{}
}

type FileAction struct {
	// Entity is the targeted file or directory (depending on the event) that the action
	// is being performed _against_, such as "/foo/test.txt". This will always be the full
	// path to the element.
	Entity string
	// Target is an optional (often blank) field that only has a value in it when the event
	// is specifically modifying the entity, such as a rename or move event. In that case
	// the Target field will be the final value, such as "/bar/new.txt"
	Target string
}

// isDuplicateWrite reports whether this session has already recorded the same
// file write or create action during the current minute window.
func (eh *eventHandler) isDuplicateWrite(e models.Event, fa FileAction) bool {
	if fa.Target != "" || (e != server.ActivitySftpWrite && e != server.ActivitySftpCreate) {
		return false
	}
	minute := time.Now().UTC().Format("2006-01-02T15:04")
	key := string(e) + "\x00" + fa.Entity

	eh.mu.Lock()
	defer eh.mu.Unlock()
	if eh.recentWrites == nil || eh.recentMinute != minute || len(eh.recentWrites) >= maxDedupEntries {
		eh.recentWrites = make(map[string]struct{})
		eh.recentMinute = minute
	}
	if _, ok := eh.recentWrites[key]; ok {
		return true
	}
	eh.recentWrites[key] = struct{}{}
	return false
}

// Log parses a SFTP specific file activity event and then passes it off to be stored
// in the normal activity database.
func (eh *eventHandler) Log(e models.Event, fa FileAction) error {
	if eh.isDuplicateWrite(e, fa) {
		return nil
	}

	metadata := map[string]interface{}{
		"files": []string{fa.Entity},
	}
	if fa.Target != "" {
		metadata["files"] = []map[string]string{
			{"from": fa.Entity, "to": fa.Target},
		}
	}

	a := models.Activity{
		Server:   eh.server,
		Event:    e,
		Metadata: metadata,
		IP:       eh.ip,
	}

	db := database.Instance()
	if tx := db.Create(a.SetUser(eh.user)); tx.Error != nil {
		return errors.WithStack(tx.Error)
	}
	if models.ShouldPruneServerActivity(eh.server) {
		_, _ = models.PruneServerActivity(db, eh.server, models.MaxStoredActivityPerServer)
	}
	return nil
}

// MustLog is a wrapper around log that will trigger a fatal error and exit the application
// if an error is encountered during the logging of the event.
func (eh *eventHandler) MustLog(e models.Event, fa FileAction) {
	if err := eh.Log(e, fa); err != nil {
		log.WithField("error", errors.WithStack(err)).WithField("event", e).Error("sftp: failed to log event")
	}
}
