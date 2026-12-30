package progress_test

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pterodactyl/wings/internal/progress"
)

func TestProgress(t *testing.T) {
	t.Run("renders a progress bar", func(t *testing.T) {
		v := bytes.Repeat([]byte{' '}, 100)
		p := progress.NewProgress(1000)
		_, err := p.Write(v)
		require.NoError(t, err)
		assert.Equal(t, uint64(len(v)), p.Written())
		assert.Equal(t, "[==                       ] 100 B / 1000 B", p.Progress(25))
	})

	t.Run("renders a progress bar when written exceeds total", func(t *testing.T) {
		v := bytes.Repeat([]byte{' '}, 1001)
		p := progress.NewProgress(1000)
		_, err := p.Write(v)
		require.NoError(t, err)
		assert.Equal(t, uint64(len(v)), p.Written())
		assert.Equal(t, "[=========================] 1001 B / 1000 B", p.Progress(25))
	})
}
