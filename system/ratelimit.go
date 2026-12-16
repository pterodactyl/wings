package system

import (
	"context"
	"io"

	"golang.org/x/time/rate"
)

type rateLimitReader struct {
	ctx     context.Context
	r       io.Reader
	limiter *rate.Limiter
}

// NewRateLimitReader wraps r so that reads do not exceed bytesPerSec bytes per
// second on average. If ctx is canceled while waiting for tokens, Read returns
// ctx.Err().
func NewRateLimitReader(ctx context.Context, r io.Reader, bytesPerSec int64) io.Reader {
	if bytesPerSec <= 0 {
		return r
	}
	burst := int(bytesPerSec)
	if burst <= 0 {
		burst = 1 << 20
	}
	return &rateLimitReader{
		ctx:     ctx,
		r:       r,
		limiter: rate.NewLimiter(rate.Limit(bytesPerSec), burst),
	}
}

func (rl *rateLimitReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return rl.r.Read(p)
	}
	// Limit each read chunk to the limiter burst so WaitN never rejects len(p) > burst.
	if b := rl.limiter.Burst(); len(p) > b {
		p = p[:b]
	}
	n, err := rl.r.Read(p)
	if n > 0 {
		if werr := rl.limiter.WaitN(rl.ctx, n); werr != nil {
			return n, werr
		}
	}
	return n, err
}

type rateLimitWriter struct {
	ctx     context.Context
	w       io.Writer
	limiter *rate.Limiter
}

// NewRateLimitWriter wraps w so that writes do not exceed bytesPerSec bytes per
// second on average. If ctx is canceled while waiting for tokens, Write returns
// ctx.Err().
func NewRateLimitWriter(ctx context.Context, w io.Writer, bytesPerSec int64) io.Writer {
	if bytesPerSec <= 0 {
		return w
	}
	burst := int(bytesPerSec)
	if burst <= 0 {
		burst = 1 << 20
	}
	return &rateLimitWriter{
		ctx:     ctx,
		w:       w,
		limiter: rate.NewLimiter(rate.Limit(bytesPerSec), burst),
	}
}

func (wl *rateLimitWriter) Write(p []byte) (int, error) {
	written := 0
	burst := wl.limiter.Burst()
	for len(p) > 0 {
		chunk := p
		if len(chunk) > burst {
			chunk = chunk[:burst]
		}
		if err := wl.limiter.WaitN(wl.ctx, len(chunk)); err != nil {
			return written, err
		}
		n, err := wl.w.Write(chunk)
		written += n
		if err != nil {
			return written, err
		}
		p = p[n:]
	}
	return written, nil
}
