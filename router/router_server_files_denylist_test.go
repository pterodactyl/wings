package router

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/pterodactyl/wings/config"
	"github.com/pterodactyl/wings/remote"
	"github.com/pterodactyl/wings/router/tokens"
	"github.com/pterodactyl/wings/server"
)

const denylistTestServerUuid = "dddddddd-dddd-4ddd-8ddd-dddddddddddd"

type denylistTest struct {
	engine http.Handler
	root   string
}

func newDenylistTest(t *testing.T) *denylistTest {
	t.Helper()
	previous := config.Get()
	t.Cleanup(func() { config.Set(previous) })

	cfg, err := config.NewAtPath(filepath.Join(t.TempDir(), "config.yml"))
	require.NoError(t, err)
	cfg.AuthenticationToken = "test-token"
	cfg.PanelLocation = "http://panel.test"
	cfg.System.Data = t.TempDir()
	cfg.System.User.Uid = os.Getuid()
	cfg.System.User.Gid = os.Getgid()
	config.Set(cfg)
	initTestDatabase(t)

	settings, err := json.Marshal(map[string]any{
		"uuid": denylistTestServerUuid,
		"egg":  map[string]any{"file_denylist": []string{"blocked.txt", "protected/"}},
	})
	require.NoError(t, err)
	manager := server.NewEmptyManager(nil)
	s, err := manager.InitServer(denylistTestServerUuid, remote.ServerConfigurationResponse{Settings: settings, ProcessConfiguration: &remote.ProcessConfiguration{}})
	require.NoError(t, err)
	t.Cleanup(s.CtxCancel)
	manager.Add(s)

	d := &denylistTest{engine: Configure(manager, nil), root: s.Filesystem().Path()}
	require.NoError(t, os.MkdirAll(filepath.Join(d.root, "protected"), 0o755))
	for name, content := range map[string]string{
		"blocked.txt":     "secret",
		"protected/a.txt": "secret",
		"open.txt":        "public",
		"sub/ok.txt":      "public",
	} {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(d.root, name)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(d.root, name), []byte(content), 0o644))
	}
	return d
}

func (d *denylistTest) do(t *testing.T, method, path string, body any) (int, []byte) {
	t.Helper()
	var r bytes.Buffer
	if body != nil {
		require.NoError(t, json.NewEncoder(&r).Encode(body))
	}
	req := httptest.NewRequest(method, "/api/servers/"+denylistTestServerUuid+"/files"+path, &r)
	req.Header.Set("Authorization", "Bearer test-token")
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	d.engine.ServeHTTP(w, req)
	return w.Code, w.Body.Bytes()
}

func (d *denylistTest) download(t *testing.T, file string) int {
	t.Helper()
	w := httptest.NewRecorder()
	d.engine.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/download/file?token="+d.downloadToken(t, file), nil))
	return w.Code
}

func (d *denylistTest) downloadToken(t *testing.T, file string) string {
	t.Helper()
	now := time.Now().Add(time.Second * 2)
	payload := tokens.FilePayload{
		RegisteredClaims: jwt.RegisteredClaims{
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(time.Minute * 15)),
		},
		Scoped:     tokens.Scoped{Scope: string(tokens.FileDownload)},
		FilePath:   file,
		ServerUuid: denylistTestServerUuid,
		UserUuid:   "cccccccc-cccc-4ccc-8ccc-cccccccccccc",
		UniqueId:   uuid.NewString(),
	}
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, &payload).SignedString(config.GetJwtSecret())
	require.NoError(t, err)
	return token
}

func TestFileRoutesRefuseDenylistedPaths(t *testing.T) {
	d := newDenylistTest(t)
	exists := func(name string) bool {
		_, err := os.Stat(filepath.Join(d.root, name))
		return err == nil
	}

	// Denied paths are refused.
	status, body := d.do(t, http.MethodGet, "/contents?file=/blocked.txt", nil)
	require.Equal(t, http.StatusForbidden, status)
	require.NotContains(t, string(body), "secret")
	status, _ = d.do(t, http.MethodGet, "/contents?file=/protected/a.txt", nil)
	require.Equal(t, http.StatusForbidden, status)

	status, _ = d.do(t, http.MethodPost, "/delete", map[string]any{"root": "/", "files": []string{"blocked.txt"}})
	require.Equal(t, http.StatusForbidden, status)
	require.True(t, exists("blocked.txt"))

	status, _ = d.do(t, http.MethodPost, "/chmod", map[string]any{"root": "/", "files": []map[string]string{{"file": "blocked.txt", "mode": "777"}}})
	require.Equal(t, http.StatusForbidden, status)
	st, err := os.Stat(filepath.Join(d.root, "blocked.txt"))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o644), st.Mode().Perm())

	status, _ = d.do(t, http.MethodPost, "/create-directory", map[string]any{"name": "blocked.txt", "path": "/new"})
	require.Equal(t, http.StatusForbidden, status)
	require.False(t, exists("new"))

	// Compressing a denied file is not refused, but it is left out of the archive.
	status, body = d.do(t, http.MethodPost, "/compress", map[string]any{"root": "/", "files": []string{"blocked.txt", "open.txt"}})
	require.Equal(t, http.StatusOK, status)
	var compressed struct {
		Name string `json:"name"`
	}
	require.NoError(t, json.Unmarshal(body, &compressed))
	require.NotEmpty(t, compressed.Name)
	archiveFile, err := os.Open(filepath.Join(d.root, compressed.Name))
	require.NoError(t, err)
	defer archiveFile.Close()
	gz, err := gzip.NewReader(archiveFile)
	require.NoError(t, err)
	defer gz.Close()
	tr := tar.NewReader(gz)
	var archivedNames []string
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		archivedNames = append(archivedNames, hdr.Name)
	}
	require.Contains(t, archivedNames, "open.txt")
	require.NotContains(t, archivedNames, "blocked.txt")

	// Downloads by token.
	require.Equal(t, http.StatusForbidden, d.download(t, "/blocked.txt"))

	// Symlinks pointing to denylisted files or directories are also refused.
	require.NoError(t, os.Symlink("blocked.txt", filepath.Join(d.root, "alias.txt")))
	require.NoError(t, os.Symlink("protected", filepath.Join(d.root, "protlink")))
	status, body = d.do(t, http.MethodGet, "/contents?file=/alias.txt", nil)
	require.Equal(t, http.StatusForbidden, status)
	require.NotContains(t, string(body), "secret")
	status, _ = d.do(t, http.MethodGet, "/contents?file=/protlink/a.txt", nil)
	require.Equal(t, http.StatusForbidden, status)
	require.Equal(t, http.StatusForbidden, d.download(t, "/alias.txt"))

	// The listing leaves out denied entries and keeps the rest.
	status, body = d.do(t, http.MethodGet, "/list-directory?directory=/", nil)
	require.Equal(t, http.StatusOK, status)
	var list []struct {
		Name string `json:"name"`
	}
	require.NoError(t, json.Unmarshal(body, &list))
	var names []string
	for _, e := range list {
		names = append(names, e.Name)
	}
	require.Contains(t, names, "open.txt")
	require.Contains(t, names, "sub")
	require.NotContains(t, names, "blocked.txt")
	require.NotContains(t, names, "protected")
}

func TestFileRoutesAllowOtherPaths(t *testing.T) {
	d := newDenylistTest(t)

	status, body := d.do(t, http.MethodGet, "/contents?file=/open.txt", nil)
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, "public", string(body))

	status, _ = d.do(t, http.MethodGet, "/contents?file=/sub/ok.txt", nil)
	require.Equal(t, http.StatusOK, status)

	status, _ = d.do(t, http.MethodPost, "/chmod", map[string]any{"root": "/", "files": []map[string]string{{"file": "open.txt", "mode": "600"}}})
	require.Equal(t, http.StatusNoContent, status)

	status, _ = d.do(t, http.MethodPost, "/create-directory", map[string]any{"name": "made", "path": "/"})
	require.Equal(t, http.StatusNoContent, status)

	require.Equal(t, http.StatusOK, d.download(t, "/open.txt"))

	status, _ = d.do(t, http.MethodPost, "/delete", map[string]any{"root": "/", "files": []string{"open.txt"}})
	require.Equal(t, http.StatusNoContent, status)
	_, err := os.Stat(filepath.Join(d.root, "open.txt"))
	require.ErrorIs(t, err, os.ErrNotExist)
}
