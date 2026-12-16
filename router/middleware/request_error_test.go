package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"

	"emperror.dev/errors"
	"github.com/apex/log"
	"github.com/gin-gonic/gin"
)

type captureHandler struct {
	mu      sync.Mutex
	entries []string
}

func (h *captureHandler) HandleLog(e *log.Entry) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	var sb strings.Builder
	sb.WriteString(e.Message)
	for k, v := range e.Fields {
		sb.WriteString(" " + k + "=")
		sb.WriteString(strings.TrimSpace(fmtValue(v)))
	}
	h.entries = append(h.entries, sb.String())
	return nil
}

func fmtValue(v interface{}) string {
	switch t := v.(type) {
	case string:
		return t
	case error:
		return t.Error()
	default:
		return ""
	}
}

func TestRequestErrorAbortDoesNotLogQuery(t *testing.T) {
	gin.SetMode(gin.TestMode)

	h := &captureHandler{}
	oldHandler, oldLevel := log.Log.(*log.Logger).Handler, log.Log.(*log.Logger).Level
	log.SetHandler(h)
	log.SetLevel(log.DebugLevel)
	t.Cleanup(func() {
		log.SetHandler(oldHandler)
		log.SetLevel(oldLevel)
	})

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/download/file?token=SECRET", nil)

	NewError(errors.New("boom")).Abort(c, http.StatusInternalServerError)

	out := strings.Join(h.entries, "\n")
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
