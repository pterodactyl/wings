package loggers

import (
	"os"
	"os/signal"
	"sync"
	"syscall"
)

// Rotator is a concurrency-safe file writer that reopens its underlying log
// file whenever the process receives SIGHUP, preserving compatibility with
// system logrotate configurations (e.g. /etc/logrotate.d/wings).
type Rotator struct {
	mu   sync.Mutex
	path string
	file *os.File

	sigCh  chan os.Signal
	stopCh chan struct{}
	closed bool
}

// NewRotator opens path for appending (creating it with mode 0640 if needed)
// and begins listening for SIGHUP to reopen the file upon external rotation.
func NewRotator(path string) (*Rotator, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o640) //nolint:gosec // operator-configured log file path
	if err != nil {
		return nil, err
	}

	r := &Rotator{
		path:   path,
		file:   f,
		sigCh:  make(chan os.Signal, 1),
		stopCh: make(chan struct{}),
	}

	signal.Notify(r.sigCh, syscall.SIGHUP)
	go r.watch()

	return r, nil
}

func (r *Rotator) watch() {
	for {
		select {
		case <-r.sigCh:
			_ = r.Reopen()
		case <-r.stopCh:
			return
		}
	}
}

// Write implements io.Writer.
func (r *Rotator) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.file == nil {
		return 0, os.ErrClosed
	}
	return r.file.Write(p)
}

// Reopen opens the target log path anew and swaps it in place of the previous
// file descriptor before closing the old one.
func (r *Rotator) Reopen() error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.closed {
		return os.ErrClosed
	}

	f, err := os.OpenFile(r.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o640) //nolint:gosec // operator-configured log file path
	if err != nil {
		return err
	}

	old := r.file
	r.file = f
	if old != nil {
		_ = old.Close()
	}
	return nil
}

// Close stops SIGHUP handling and closes the active log file.
func (r *Rotator) Close() error {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	signal.Stop(r.sigCh)
	close(r.stopCh)
	f := r.file
	r.file = nil
	r.mu.Unlock()

	if f != nil {
		return f.Close()
	}
	return nil
}
