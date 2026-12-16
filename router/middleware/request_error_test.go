package middleware

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"syscall"
	"testing"

	"emperror.dev/errors"
	"github.com/gin-gonic/gin"
)

func TestRequestErrorAbortDoesNotLogQuery(t *testing.T) {
	gin.SetMode(gin.TestMode)

	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/download/file?token=SECRET", nil)

	NewError(errors.New("boom")).Abort(c, http.StatusInternalServerError)

	out := buf.String()
	if out == "" {
		t.Fatal("expected a log entry")
	}
	if strings.Contains(out, "SECRET") || strings.Contains(out, "token=") {
		t.Fatalf("log output leaked the query string: %s", out)
	}
	if !strings.Contains(out, "/download/file") {
		t.Fatalf("log output missing request path: %s", out)
	}
}

func TestRequestErrorMatchesWrappedSyscallError(t *testing.T) {
	err := errors.WithStack(os.NewSyscallError("readdirent", syscall.ENOTDIR))
	re := NewError(err)

	status, msg := re.asFilesystemError()
	if status != http.StatusNotFound {
		t.Fatalf("expected 404 for wrapped readdirent error, got %d (%q)", status, msg)
	}
}

func TestRequestErrorAbortSetsContextStatuses(t *testing.T) {
	gin.SetMode(gin.TestMode)

	cases := []struct {
		name       string
		err        error
		wantStatus int
	}{
		{
			name:       "wrapped context canceled",
			err:        errors.Wrap(context.Canceled, "client closed connection"),
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "wrapped deadline exceeded",
			err:        errors.Wrap(context.DeadlineExceeded, "timed out"),
			wantStatus: http.StatusGatewayTimeout,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodGet, "/test", nil)

			re := NewError(tc.err)
			re.Abort(c, http.StatusInternalServerError)

			if rec.Code != tc.wantStatus {
				t.Fatalf("expected HTTP %d, got %d", tc.wantStatus, rec.Code)
			}
		})
	}
}
