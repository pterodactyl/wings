package middleware

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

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
