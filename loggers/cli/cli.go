package cli

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/fatih/color"
)

var (
	boldColor  = color.New(color.Bold)
	debugColor = color.New(color.FgHiBlack)
	infoColor  = color.New(color.FgBlue)
	warnColor  = color.New(color.FgYellow)
	errorColor = color.New(color.FgRed)
)

// Default writes colorized CLI logs to os.Stderr at Info level.
var Default = New(os.Stderr, slog.LevelInfo, true)

// Handler is an slog.Handler that formats log records in Wings' human-readable
// CLI format, with optional ANSI color output.
type Handler struct {
	mu        *sync.Mutex
	writer    io.Writer
	level     slog.Leveler
	useColors bool
	padding   int
	attrs     []slog.Attr
	groups    []string
}

// New returns a new CLI slog.Handler writing to w.
func New(w io.Writer, level slog.Leveler, useColors bool) *Handler {
	if level == nil {
		level = slog.LevelInfo
	}
	return &Handler{
		mu:        &sync.Mutex{},
		writer:    w,
		level:     level,
		useColors: useColors,
		padding:   2,
	}
}

func (h *Handler) Enabled(_ context.Context, level slog.Level) bool {
	return level >= h.level.Level()
}

func (h *Handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	if len(attrs) == 0 {
		return h
	}
	clone := *h
	clone.attrs = make([]slog.Attr, len(h.attrs), len(h.attrs)+len(attrs))
	copy(clone.attrs, h.attrs)
	if len(h.groups) > 0 {
		prefix := strings.Join(h.groups, ".") + "."
		for _, a := range attrs {
			a.Key = prefix + a.Key
			clone.attrs = append(clone.attrs, a)
		}
	} else {
		clone.attrs = append(clone.attrs, attrs...)
	}
	return &clone
}

func (h *Handler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	clone := *h
	clone.groups = append(slices.Clone(h.groups), name)
	return &clone
}

func levelLabel(level slog.Level) (string, *color.Color) {
	switch {
	case level < slog.LevelInfo:
		return "DEBUG", debugColor
	case level < slog.LevelWarn:
		return " INFO", infoColor
	case level < slog.LevelError:
		return " WARN", warnColor
	default:
		return "ERROR", errorColor
	}
}

func (h *Handler) Handle(_ context.Context, r slog.Record) error {
	label, lvlColor := levelLabel(r.Level)

	ts := r.Time
	if ts.IsZero() {
		ts = time.Now()
	}

	var b strings.Builder
	prefix := fmt.Sprintf("%*s", h.padding+1, label)
	if h.useColors {
		b.WriteString(lvlColor.Sprintf("%s: [%s] %-25s", boldColor.Sprint(prefix), ts.Format(time.StampMilli), r.Message))
	} else {
		fmt.Fprintf(&b, "%s: [%s] %-25s", prefix, ts.Format(time.StampMilli), r.Message)
	}

	groupPrefix := ""
	if len(h.groups) > 0 {
		groupPrefix = strings.Join(h.groups, ".") + "."
	}

	var appendAttr func(a slog.Attr, prefix string)
	appendAttr = func(a slog.Attr, prefix string) {
		a.Value = a.Value.Resolve()
		if a.Equal(slog.Attr{}) {
			return
		}
		if a.Value.Kind() == slog.KindGroup {
			attrs := a.Value.Group()
			if len(attrs) == 0 {
				return
			}
			nextPrefix := prefix
			if a.Key != "" {
				nextPrefix = prefix + a.Key + "."
			}
			for _, ga := range attrs {
				appendAttr(ga, nextPrefix)
			}
			return
		}
		key := prefix + a.Key
		if key == "source" {
			return
		}
		if h.useColors {
			fmt.Fprintf(&b, " %s=%v", lvlColor.Sprint(key), a.Value.Any())
		} else {
			fmt.Fprintf(&b, " %s=%v", key, a.Value.Any())
		}
	}

	for _, a := range h.attrs {
		appendAttr(a, "")
	}
	r.Attrs(func(a slog.Attr) bool {
		appendAttr(a, groupPrefix)
		return true
	})
	b.WriteByte('\n')

	h.mu.Lock()
	_, err := io.WriteString(h.writer, b.String())
	h.mu.Unlock()
	return err
}
