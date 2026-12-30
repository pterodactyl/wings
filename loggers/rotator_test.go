package loggers

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRotatorReopensMovedFile(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "wings.log")
	rotatedPath := filepath.Join(dir, "wings.log.1")

	r, err := NewRotator(logPath)
	require.NoError(t, err)
	defer r.Close()

	_, err = r.Write([]byte("before rotation\n"))
	require.NoError(t, err)

	require.NoError(t, os.Rename(logPath, rotatedPath))
	require.NoError(t, r.Reopen())

	_, err = r.Write([]byte("after rotation\n"))
	require.NoError(t, err)

	require.NoError(t, r.Close())

	oldContent, err := os.ReadFile(rotatedPath)
	require.NoError(t, err)
	assert.Equal(t, "before rotation\n", string(oldContent))

	newContent, err := os.ReadFile(logPath)
	require.NoError(t, err)
	assert.Equal(t, "after rotation\n", string(newContent))
}
