package system

import (
	"bytes"
	"context"
	"io"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRateLimitReaderAndWriter(t *testing.T) {
	src := bytes.Repeat([]byte("abcdefgh"), 1024) // 8 KiB

	var dst bytes.Buffer
	w := NewRateLimitWriter(context.Background(), &dst, 1<<20)
	r := NewRateLimitReader(context.Background(), bytes.NewReader(src), 1<<20)

	n, err := io.Copy(w, r)
	require.NoError(t, err)
	require.Equal(t, int64(len(src)), n)
	require.Equal(t, src, dst.Bytes())

	// Pre-canceled context cancels throttled writes immediately.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	cw := NewRateLimitWriter(ctx, io.Discard, 16)
	_, err = cw.Write(make([]byte, 64))
	require.ErrorIs(t, err, context.Canceled)
}
