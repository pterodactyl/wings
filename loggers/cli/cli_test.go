package cli

import (
	"bytes"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHandlerFormatsAttributesAndGroups(t *testing.T) {
	var buf bytes.Buffer
	h := New(&buf, slog.LevelDebug, false)
	logger := slog.New(h).With("server", "abc").WithGroup("req")

	logger.Info("handled", "status", 200, slog.Group("net", "ip", "127.0.0.1"))

	out := buf.String()
	require.Contains(t, out, "INFO:")
	assert.Contains(t, out, "handled")
	assert.Contains(t, out, "server=abc")
	assert.Contains(t, out, "req.status=200")
	assert.Contains(t, out, "req.net.ip=127.0.0.1")
	assert.NotContains(t, out, "\x1b[")
}

func TestHandlerRespectsLevelThreshold(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(New(&buf, slog.LevelWarn, false))

	logger.Info("ignored")
	assert.Empty(t, buf.String())

	logger.Warn("kept", "k", "v")
	assert.Contains(t, buf.String(), "WARN:")
	assert.Contains(t, buf.String(), "kept")
	assert.Contains(t, buf.String(), "k=v")
}
