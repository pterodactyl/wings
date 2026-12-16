package transfer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"sync"
	"time"

	"github.com/pterodactyl/wings/internal/progress"
)

const maxTransferResponseSize = 1 << 20

var transferHTTPClient = sync.OnceValue(func() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = 5 * time.Minute
	return &http.Client{
		Transport: transport,
		Timeout:   0,
	}
})

// PushArchiveToTarget POSTs the archive to the target node and returns the
// response body.
func (t *Transfer) PushArchiveToTarget(url, token string) ([]byte, error) {
	ctx, cancel := context.WithCancel(t.ctx)
	defer cancel()

	t.SendMessage("Preparing to stream server data to destination...")
	t.SetStatus(StatusProcessing)

	a, err := t.Archive()
	if err != nil {
		t.Error(err, "Failed to get archive for transfer.")
		return nil, errors.New("failed to get archive for transfer")
	}

	t.SendMessage("Streaming archive to destination...")

	// Send the upload progress to the websocket every 5 seconds.
	ctx2, cancel2 := context.WithCancel(ctx)
	defer cancel2()
	go func(ctx context.Context, p *progress.Progress, tc *time.Ticker) {
		defer tc.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-tc.C:
				t.SendMessage("Uploading " + p.Progress(25))
			}
		}
	}(ctx2, a.Progress(), time.NewTicker(5*time.Second))

	// Create a new request using the pipe as the body.
	body, writer := io.Pipe()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, body)
	if err != nil {
		_ = body.Close()
		_ = writer.Close()
		return nil, err
	}
	req.Header.Set("Authorization", token)

	// Create a new multipart writer that writes the archive to the pipe.
	mp := multipart.NewWriter(writer)
	req.Header.Set("Content-Type", mp.FormDataContentType())

	// Create a new goroutine to write the archive to the pipe used by the
	// multipart writer.
	errChan := make(chan error, 1)
	go func() {
		defer close(errChan)
		defer writer.Close()

		src, pw := io.Pipe()
		defer src.Close()
		defer pw.Close()

		h := sha256.New()
		tee := io.TeeReader(src, h)

		dest, err := mp.CreateFormFile("archive", "archive.tar.gz")
		if err != nil {
			_ = mp.Close()
			errChan <- errors.New("failed to create form file")
			return
		}

		ch := make(chan error, 1)
		go func() {
			defer close(ch)
			// Closing src on exit ensures a.Stream unblocks immediately if the
			// destination stops reading from the HTTP pipe.
			defer src.Close()

			if _, err := io.Copy(dest, tee); err != nil {
				ch <- fmt.Errorf("failed to stream archive to destination: %w", err)
				return
			}

			t.Log().Debug("finished copying dest to tee")
		}()

		streamErr := a.Stream(ctx, pw)
		// Close the pipe writer so the copy goroutine sees EOF and finishes.
		_ = pw.Close()
		copyErr := <-ch

		if streamErr != nil {
			_ = mp.Close()
			errChan <- fmt.Errorf("failed to stream archive to pipe: %w", streamErr)
			return
		}
		t.Log().Debug("finished streaming archive to pipe")

		if copyErr != nil {
			_ = mp.Close()
			errChan <- copyErr
			return
		}

		if err := mp.WriteField("checksum", hex.EncodeToString(h.Sum(nil))); err != nil {
			_ = mp.Close()
			errChan <- errors.New("failed to stream checksum")
			return
		}

		cancel2()
		t.SendMessage("Finished streaming archive to destination.")

		if err := mp.Close(); err != nil {
			t.Log().WithError(err).Error("error while closing multipart writer")
		}
		t.Log().Debug("closed multipart writer")
	}()

	// Ensure the streaming goroutines have exited before PushArchiveToTarget returns.
	cleanupStream := func() {
		cancel()
		_ = body.Close()
		<-errChan
	}

	t.Log().Debug("sending archive to destination")
	res, err := transferHTTPClient().Do(req)
	if err != nil {
		cleanupStream()
		t.Log().Debug("error while sending archive to destination")
		return nil, err
	}
	defer res.Body.Close()

	if res.StatusCode != http.StatusOK {
		cleanupStream()
		return nil, fmt.Errorf("unexpected status code from destination: %d", res.StatusCode)
	}
	t.Log().Debug("waiting for stream to complete")
	select {
	case <-ctx.Done():
		cleanupStream()
		return nil, ctx.Err()
	case err2 := <-errChan:
		_ = body.Close()
		t.Log().Debug("stream completed")
		if err2 != nil {
			t.Log().WithError(err2).Debug("failed to send archive to destination")
			return nil, fmt.Errorf("multipart error: %w", err2)
		}
		t.Log().Debug("received response from destination")

		v, err := io.ReadAll(io.LimitReader(res.Body, maxTransferResponseSize))
		if err != nil {
			return nil, fmt.Errorf("failed to read response body: %w", err)
		}

		return v, nil
	}
}
