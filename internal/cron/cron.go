package cron

import (
	"context"
	"sync"
	"time"

	"emperror.dev/errors"
	"github.com/apex/log"

	"github.com/pterodactyl/wings/config"
	"github.com/pterodactyl/wings/server"
	"github.com/pterodactyl/wings/system"
)

const ErrCronRunning = errors.Sentinel("cron: job already running")

var o system.AtomicBool

// Runner executes Wings' periodic background tasks on a fixed interval until
// Stop is called or its context is canceled.
type Runner struct {
	ctx      context.Context
	cancel   context.CancelFunc
	interval time.Duration
	jobs     []scheduledJob
	startMu  sync.Mutex
	started  bool
	wg       sync.WaitGroup
}

type scheduledJob struct {
	name string
	fn   func(context.Context) error
}

// StartAsync launches the scheduled tasks in background goroutines.
func (r *Runner) StartAsync() {
	r.startMu.Lock()
	defer r.startMu.Unlock()
	if r.started {
		return
	}
	r.started = true

	l := log.WithField("subsystem", "cron")
	for _, job := range r.jobs {
		job := job
		r.wg.Add(1)
		go func() {
			defer r.wg.Done()
			ticker := time.NewTicker(r.interval)
			defer ticker.Stop()

			run := func() {
				l.WithField("cron", job.name).Debug("running periodic cron task")
				if err := job.fn(r.ctx); err != nil {
					if errors.Is(err, ErrCronRunning) {
						l.WithField("cron", job.name).Warn("cron process is already running, skipping...")
					} else {
						l.WithField("cron", job.name).WithField("error", err).Error("cron process failed to execute")
					}
				}
			}

			// Run once immediately on startup (matching prior gocron behavior), then on every tick.
			run()
			for {
				select {
				case <-r.ctx.Done():
					return
				case <-ticker.C:
					run()
				}
			}
		}()
	}
}

// Stop cancels all scheduled tasks and waits for in-flight runs to finish.
func (r *Runner) Stop() {
	r.cancel()
	r.wg.Wait()
}

// Scheduler configures the internal cronjob system for Wings and returns the
// runner instance to the caller. This should only be called once per
// application lifecycle; additional calls return an error.
func Scheduler(ctx context.Context, m *server.Manager) (*Runner, error) {
	if !o.SwapIf(true) {
		return nil, errors.New("cron: cannot call scheduler more than once in application lifecycle")
	}
	if _, err := time.LoadLocation(config.Get().System.Timezone); err != nil {
		return nil, errors.Wrap(err, "cron: failed to parse configured system timezone")
	}

	activity := activityCron{
		mu:      system.NewAtomicBool(false),
		manager: m,
		max:     config.Get().System.ActivitySendCount,
	}
	sftp := sftpCron{
		mu:      system.NewAtomicBool(false),
		manager: m,
		max:     config.Get().System.ActivitySendCount,
	}

	interval := time.Duration(config.Get().System.ActivitySendInterval) * time.Second
	if interval <= 0 {
		interval = time.Second
	}
	log.WithField("subsystem", "cron").WithField("interval", interval).Info("configuring system crons")

	runCtx, cancel := context.WithCancel(ctx)
	return &Runner{
		ctx:      runCtx,
		cancel:   cancel,
		interval: interval,
		jobs: []scheduledJob{
			{name: "activity", fn: activity.Run},
			{name: "sftp", fn: sftp.Run},
		},
	}, nil
}
