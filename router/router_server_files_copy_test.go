package router

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCopyFileResponse(t *testing.T) {
	d := newDenylistTest(t)
	status, body := d.do(t, http.MethodPost, "/copy", map[string]any{"location": "/open.txt"})
	require.Equal(t, http.StatusNoContent, status)
	require.Empty(t, body)

	status, body = d.do(t, http.MethodPost, "/copy", map[string]any{"location": "/open.txt", "return_name": true})
	require.Equal(t, http.StatusOK, status)
	require.JSONEq(t, `{"name":"open copy 1.txt"}`, string(body))

	status, _ = d.do(t, http.MethodPost, "/copy", map[string]any{"location": "/blocked.txt", "return_name": true})
	require.Equal(t, http.StatusForbidden, status)
}

func TestConcurrentCopiesReturnTheirOwnNames(t *testing.T) {
	d := newDenylistTest(t)
	dir := filepath.Join(d.root, "backups")
	require.NoError(t, os.Mkdir(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "world.tar.gz"), []byte("world"), 0o644))

	type result struct {
		status int
		body   []byte
	}
	const count = 5
	results := make(chan result, count)
	start := make(chan struct{})
	for range count {
		go func() {
			<-start
			status, body := d.do(t, http.MethodPost, "/copy", map[string]any{"location": "/backups/world.tar.gz", "return_name": true})
			results <- result{status, body}
		}()
	}
	close(start)
	var names []string
	for range count {
		r := <-results
		require.Equal(t, http.StatusOK, r.status, string(r.body))
		var response struct {
			Name string `json:"name"`
		}
		require.NoError(t, json.Unmarshal(r.body, &response))
		names = append(names, response.Name)
		contents, err := os.ReadFile(filepath.Join(dir, response.Name))
		require.NoError(t, err)
		require.Equal(t, "world", string(contents))
	}
	require.ElementsMatch(t, []string{"world copy.tar.gz", "world copy 1.tar.gz", "world copy 2.tar.gz", "world copy 3.tar.gz", "world copy 4.tar.gz"}, names)
}
