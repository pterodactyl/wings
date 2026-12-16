package router

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBatchFileOperationsEnforceEntryLimit(t *testing.T) {
	manager, _ := newWebsocketTestManager(t)
	srv := httptest.NewServer(Configure(manager, nil))
	t.Cleanup(srv.Close)

	base := srv.URL + "/api/servers/" + websocketTestServerUuid + "/files"
	auth := "Bearer test-token"

	t.Run("delete", func(t *testing.T) {
		files := make([]string, maxBatchFileEntries+1)
		for i := range files {
			files[i] = fmt.Sprintf("f%d.txt", i)
		}
		body, _ := json.Marshal(map[string]any{"root": "/", "files": files})
		req, err := http.NewRequest(http.MethodPost, base+"/delete", bytes.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Authorization", auth)
		req.Header.Set("Content-Type", "application/json")

		res, err := srv.Client().Do(req)
		require.NoError(t, err)
		_ = res.Body.Close()
		require.Equal(t, http.StatusUnprocessableEntity, res.StatusCode)
	})

	t.Run("rename", func(t *testing.T) {
		files := make([]map[string]string, maxBatchFileEntries+1)
		for i := range files {
			files[i] = map[string]string{"from": fmt.Sprintf("a%d", i), "to": fmt.Sprintf("b%d", i)}
		}
		body, _ := json.Marshal(map[string]any{"root": "/", "files": files})
		req, err := http.NewRequest(http.MethodPut, base+"/rename", bytes.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Authorization", auth)
		req.Header.Set("Content-Type", "application/json")

		res, err := srv.Client().Do(req)
		require.NoError(t, err)
		_ = res.Body.Close()
		require.Equal(t, http.StatusUnprocessableEntity, res.StatusCode)
	})

	t.Run("chmod", func(t *testing.T) {
		files := make([]map[string]string, maxBatchFileEntries+1)
		for i := range files {
			files[i] = map[string]string{"file": fmt.Sprintf("f%d", i), "mode": "644"}
		}
		body, _ := json.Marshal(map[string]any{"root": "/", "files": files})
		req, err := http.NewRequest(http.MethodPost, base+"/chmod", bytes.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Authorization", auth)
		req.Header.Set("Content-Type", "application/json")

		res, err := srv.Client().Do(req)
		require.NoError(t, err)
		_ = res.Body.Close()
		require.Equal(t, http.StatusUnprocessableEntity, res.StatusCode)
	})
}
