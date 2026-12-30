package filesystem

import (
	"math"
	"sync/atomic"
)

// diskQuota tracks the disk usage of a Filesystem against its configured limit.
// Callers are responsible for accounting writes and deletions against it.
type diskQuota struct {
	// limit is the size limit of the filesystem in bytes.
	// -1 disables all writes; 0 disables limit checking.
	limit atomic.Int64

	// usage is the tracked usage of the filesystem in bytes.
	// -1 indicates the usage has not been calculated yet.
	usage atomic.Int64
}

func (q *diskQuota) Limit() int64 {
	return q.limit.Load()
}

func (q *diskQuota) SetLimit(newLimit int64) int64 {
	return q.limit.Swap(newLimit)
}

func (q *diskQuota) Usage() int64 {
	return q.usage.Load()
}

func (q *diskQuota) SetUsage(newUsage int64) int64 {
	return q.usage.Swap(newUsage)
}

// Add adds delta to the tracked usage total, saturating at math.MaxInt64 and
// clamping at zero instead of overflowing.
func (q *diskQuota) Add(delta int64) int64 {
	for {
		usage := q.Usage()
		var next int64

		switch {
		case delta > 0:
			if usage > math.MaxInt64-delta {
				next = math.MaxInt64
			} else {
				next = usage + delta
			}
		case delta < 0:
			if delta == math.MinInt64 || usage <= -delta {
				next = 0
			} else {
				next = usage + delta
			}
		default:
			return usage
		}

		if q.usage.CompareAndSwap(usage, next) {
			return next
		}
	}
}

// CanFit reports whether size bytes can fit without exceeding the limit.
func (q *diskQuota) CanFit(size int64) bool {
	limit := q.Limit()
	switch limit {
	case -1:
		return false
	case 0:
		return true
	}

	usage := q.Usage()
	if usage == -1 {
		return true
	}
	if size <= 0 {
		return true
	}
	if usage >= limit {
		return false
	}

	return size <= limit-usage
}
