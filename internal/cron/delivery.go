package cron

import (
	"context"
	"net/http"
	"slices"

	"emperror.dev/errors"
	"github.com/apex/log"

	"github.com/pterodactyl/wings/internal/database"
	"github.com/pterodactyl/wings/internal/models"
	"github.com/pterodactyl/wings/remote"
)

const (
	// maxBatchesPerRun is the most batches of activity sent to the Panel in one
	// run, so that a large backlog is sent over several runs.
	maxBatchesPerRun = 50
	// maxStoredActivity is the most activity kept while it waits to be sent. Once
	// there is more, the oldest is deleted.
	maxStoredActivity = 100_000
)

// batchItem is an activity to send to the Panel along with the IDs of the
// stored rows it was made from.
type batchItem struct {
	activity models.Activity
	ids      []int
}

// deliver sends the items to the Panel and returns the IDs of the rows that no
// longer need to be kept. If the Panel refuses a batch as invalid, it is split
// to find the items it refuses, which are dropped so that they do not stop the
// rest from ever being sent.
func deliver(ctx context.Context, client remote.Client, items []batchItem) ([]int, error) {
	if len(items) == 0 {
		return nil, nil
	}
	activity := make([]models.Activity, len(items))
	for i, item := range items {
		activity[i] = item.activity
	}

	err := client.SendActivityLogs(ctx, activity)
	if err == nil {
		var ids []int
		for _, item := range items {
			ids = append(ids, item.ids...)
		}
		return ids, nil
	}
	if !isRefused(err) {
		return nil, err
	}
	if len(items) == 1 {
		log.WithField("subsystem", "cron").
			WithField("event", items[0].activity.Event).
			WithField("server", items[0].activity.Server).
			WithField("error", err).
			Warn("dropping activity event refused by the Panel")
		return items[0].ids, nil
	}

	mid := len(items) / 2
	done, err := deliver(ctx, client, items[:mid])
	if err != nil {
		return done, err
	}
	rest, err := deliver(ctx, client, items[mid:])
	return append(done, rest...), err
}

// isRefused reports whether the Panel refused a request because of its contents,
// in which case sending it again cannot succeed.
func isRefused(err error) bool {
	rerr := remote.AsRequestError(err)
	if rerr == nil {
		return false
	}
	switch rerr.StatusCode() {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
		return true
	default:
		return false
	}
}

// deleteActivity deletes the stored activity with the given IDs.
func deleteActivity(ctx context.Context, ids []int) error {
	// SQLite limits how many parameters a single query can have, so delete the
	// rows in chunks.
	for start := 0; start < len(ids); start += 32000 {
		end := min(start+32000, len(ids))
		tx := database.Instance().WithContext(ctx).Where("id IN ?", ids[start:end]).Delete(&models.Activity{})
		if tx.Error != nil {
			return errors.WithStack(tx.Error)
		}
	}
	return nil
}

// pruneActivity enforces per-server and global limits on stored activity so
// that a high volume of events from one server does not evict unsent events
// belonging to other servers.
func pruneActivity(ctx context.Context, maxTotal int64) error {
	return pruneActivityWithLimits(ctx, min(models.MaxStoredActivityPerServer, maxTotal), maxTotal)
}

func pruneActivityWithLimits(ctx context.Context, maxPerServer int64, maxTotal int64) error {
	db := database.Instance().WithContext(ctx)

	type serverCount struct {
		Server string
		Count  int64
	}
	var counts []serverCount
	if tx := db.Model(&models.Activity{}).
		Select("server, COUNT(*) as count").
		Group("server").
		Scan(&counts); tx.Error != nil {
		return errors.WithStack(tx.Error)
	}
	if len(counts) == 0 {
		return nil
	}

	// Start with each server capped at maxPerServer.
	targets := make([]int64, len(counts))
	var total int64
	for i, sc := range counts {
		t := sc.Count
		if maxPerServer > 0 && t > maxPerServer {
			t = maxPerServer
		}
		targets[i] = t
		total += t
	}

	// If the combined total still exceeds maxTotal, lower only the largest
	// servers down to a shared ceiling (water-filling) so quieter servers keep
	// their unsent rows.
	if maxTotal >= 0 && total > maxTotal {
		order := make([]int, len(targets))
		for i := range order {
			order[i] = i
		}
		slices.SortFunc(order, func(a, b int) int {
			if targets[a] < targets[b] {
				return -1
			}
			if targets[a] > targets[b] {
				return 1
			}
			return 0
		})

		remaining := maxTotal
		for pos, idx := range order {
			left := int64(len(order) - pos)
			share := remaining / left
			if targets[idx] <= share {
				remaining -= targets[idx]
				continue
			}
			rem := remaining % left
			for j := pos; j < len(order); j++ {
				capVal := share
				if int64(j-pos) < rem {
					capVal++
				}
				targets[order[j]] = capVal
			}
			break
		}
	}

	var deleted int64
	for i, sc := range counts {
		if sc.Count <= targets[i] {
			continue
		}
		n, err := models.PruneServerActivity(db, sc.Server, targets[i])
		if err != nil {
			return errors.WithStack(err)
		}
		deleted += n
	}

	if deleted > 0 {
		log.WithField("subsystem", "cron").WithField("deleted", deleted).
			Warn("deleted the oldest stored activity events because too many are waiting to be sent")
	}
	return nil
}
