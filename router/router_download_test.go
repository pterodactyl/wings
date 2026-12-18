package router

import (
	"encoding/json"
	"mime"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pterodactyl/wings/config"
	"github.com/pterodactyl/wings/remote"
	"github.com/pterodactyl/wings/router/tokens"
	wserver "github.com/pterodactyl/wings/server"
)

type downloadHarness struct {
	t          *testing.T
	router     http.Handler
	server     *wserver.Server
	serverUUID string
	backupDir  string
	volumeDir  string
}

func newDownloadHarness(t *testing.T) *downloadHarness {
	t.Helper()

	root := t.TempDir()
	serverUUID := uuid.NewString()
	backupDir := filepath.Join(root, "backups")
	dataDir := filepath.Join(root, "volumes")
	require.NoError(t, os.MkdirAll(backupDir, 0o755))
	require.NoError(t, os.MkdirAll(dataDir, 0o755))

	cfg, err := config.NewAtPath(filepath.Join(root, "config.yml"))
	require.NoError(t, err)
	cfg.AuthenticationToken = "download-test-token"
	cfg.System.Data = dataDir
	cfg.System.BackupDirectory = backupDir
	cfg.System.MachineID.Enable = false
	cfg.System.User.Uid = os.Getuid()
	cfg.System.User.Gid = os.Getgid()
	config.Set(cfg)

	settings, err := json.Marshal(map[string]string{"uuid": serverUUID})
	require.NoError(t, err)
	panel := &transferTestPanel{
		config: remote.ServerConfigurationResponse{
			Settings:             settings,
			ProcessConfiguration: &remote.ProcessConfiguration{},
		},
	}

	mgr := wserver.NewEmptyManager(panel)
	s, err := mgr.InitServer(serverUUID, panel.config)
	require.NoError(t, err)
	s.Environment = transferTestEnvironment{}
	require.True(t, mgr.AddIfMissing(s))

	return &downloadHarness{
		t:          t,
		router:     Configure(mgr, panel),
		server:     s,
		serverUUID: serverUUID,
		backupDir:  backupDir,
		volumeDir:  filepath.Join(dataDir, serverUUID),
	}
}

func signDownloadJWT(t *testing.T, claims jwt.Claims) string {
	t.Helper()
	b, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(config.GetJwtSecret())
	require.NoError(t, err)
	return b
}

func (h *downloadHarness) get(path string, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path+"?token="+url.QueryEscape(token), nil)
	w := httptest.NewRecorder()
	h.router.ServeHTTP(w, req)
	return w
}

func TestGetDownloadBackup(t *testing.T) {
	h := newDownloadHarness(t)
	userUUID := uuid.NewString()
	backupUUID := uuid.NewString()
	backupContent := []byte("backup-archive-contents")
	require.NoError(t, os.WriteFile(filepath.Join(h.backupDir, backupUUID+".tar.gz"), backupContent, 0o600))

	now := time.Now().Add(2 * time.Second)
	makeNamedToken := func(serverID, userID, backupID string, scope tokens.JwtScope, name string) string {
		return signDownloadJWT(t, &tokens.BackupPayload{
			RegisteredClaims: jwt.RegisteredClaims{
				IssuedAt:  jwt.NewNumericDate(now),
				ExpiresAt: jwt.NewNumericDate(now.Add(5 * time.Minute)),
			},
			Scoped:       tokens.Scoped{Scope: string(scope)},
			ServerUuid:   serverID,
			UserUuid:     userID,
			BackupUuid:   backupID,
			DownloadName: name,
			UniqueId:     uuid.NewString(),
		})
	}

	makeToken := func(serverID, userID, backupID string, scope tokens.JwtScope) string {
		return makeNamedToken(serverID, userID, backupID, scope, "")
	}

	t.Run("signed display name leaves the stored archive unchanged", func(t *testing.T) {
		name := "Survival_夜間_2026-12-17_14-30-00Z.tar.gz"
		w := h.get("/download/backup", makeNamedToken(h.serverUUID, userUUID, backupUUID, tokens.BackupDownload, name))
		require.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, backupContent, w.Body.Bytes())
		disposition, params, err := mime.ParseMediaType(w.Header().Get("Content-Disposition"))
		require.NoError(t, err)
		assert.Equal(t, "attachment", disposition)
		assert.Equal(t, name, params["filename"])
	})

	t.Run("invalid display names fall back to the stored name", func(t *testing.T) {
		for _, name := range []string{"../other.tar.gz", "other.exe", "bad\r\nname.tar.gz", strings.Repeat("x", 250) + ".tar.gz"} {
			w := h.get("/download/backup", makeNamedToken(h.serverUUID, userUUID, backupUUID, tokens.BackupDownload, name))
			require.Equal(t, http.StatusOK, w.Code)
			assert.Contains(t, w.Header().Get("Content-Disposition"), backupUUID+".tar.gz")
		}
	})

	t.Run("valid token downloads backup once and rejects replay", func(t *testing.T) {
		tok := makeToken(h.serverUUID, userUUID, backupUUID, tokens.BackupDownload)
		w := h.get("/download/backup", tok)
		require.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, backupContent, w.Body.Bytes())
		assert.Contains(t, w.Header().Get("Content-Disposition"), backupUUID+".tar.gz")

		// Replaying the same single-use token must fail.
		replay := h.get("/download/backup", tok)
		assert.Equal(t, http.StatusNotFound, replay.Code)
	})

	t.Run("wrong scope is rejected", func(t *testing.T) {
		tok := makeToken(h.serverUUID, userUUID, backupUUID, tokens.FileDownload)
		w := h.get("/download/backup", tok)
		assert.Equal(t, http.StatusNotFound, w.Code)
	})

	t.Run("non-UUID backup identifier is rejected", func(t *testing.T) {
		// Create a file outside the backup directory to ensure it is never served.
		require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(h.backupDir), "secret.tar.gz"), []byte("secret"), 0o600))
		tok := makeToken(h.serverUUID, userUUID, "../secret", tokens.BackupDownload)
		w := h.get("/download/backup", tok)
		assert.NotEqual(t, http.StatusOK, w.Code)
		assert.NotContains(t, w.Body.String(), "secret")
	})

	t.Run("missing backup file returns 404", func(t *testing.T) {
		tok := makeToken(h.serverUUID, userUUID, uuid.NewString(), tokens.BackupDownload)
		w := h.get("/download/backup", tok)
		assert.Equal(t, http.StatusNotFound, w.Code)
	})

	t.Run("revoked user token is rejected", func(t *testing.T) {
		revokedUser := uuid.NewString()
		issuedAt := time.Now().Truncate(time.Second).Add(time.Second)
		time.Sleep(time.Until(issuedAt) + 10*time.Millisecond)

		// Before revocation, a token with this IssuedAt succeeds (proving it is post-boot).
		beforeTok := signDownloadJWT(t, &tokens.BackupPayload{
			RegisteredClaims: jwt.RegisteredClaims{
				IssuedAt:  jwt.NewNumericDate(issuedAt),
				ExpiresAt: jwt.NewNumericDate(issuedAt.Add(5 * time.Minute)),
			},
			Scoped:     tokens.Scoped{Scope: string(tokens.BackupDownload)},
			ServerUuid: h.serverUUID,
			UserUuid:   revokedUser,
			BackupUuid: backupUUID,
			UniqueId:   uuid.NewString(),
		})
		require.Equal(t, http.StatusOK, h.get("/download/backup", beforeTok).Code)

		tokens.DenyForServer(h.serverUUID, revokedUser)
		afterTok := signDownloadJWT(t, &tokens.BackupPayload{
			RegisteredClaims: jwt.RegisteredClaims{
				IssuedAt:  jwt.NewNumericDate(issuedAt),
				ExpiresAt: jwt.NewNumericDate(issuedAt.Add(5 * time.Minute)),
			},
			Scoped:     tokens.Scoped{Scope: string(tokens.BackupDownload)},
			ServerUuid: h.serverUUID,
			UserUuid:   revokedUser,
			BackupUuid: backupUUID,
			UniqueId:   uuid.NewString(),
		})
		w := h.get("/download/backup", afterTok)
		assert.Equal(t, http.StatusNotFound, w.Code)
	})
}

func TestGetDownloadFile(t *testing.T) {
	h := newDownloadHarness(t)
	userUUID := uuid.NewString()
	require.NoError(t, os.MkdirAll(filepath.Join(h.volumeDir, "subdir"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(h.volumeDir, "hello.txt"), []byte("hello world"), 0o644))

	now := time.Now().Add(2 * time.Second)
	makeToken := func(serverID, userID, filePath string, scope tokens.JwtScope, issuedAt time.Time) string {
		return signDownloadJWT(t, &tokens.FilePayload{
			RegisteredClaims: jwt.RegisteredClaims{
				IssuedAt:  jwt.NewNumericDate(issuedAt),
				ExpiresAt: jwt.NewNumericDate(issuedAt.Add(5 * time.Minute)),
			},
			Scoped:     tokens.Scoped{Scope: string(scope)},
			ServerUuid: serverID,
			UserUuid:   userID,
			FilePath:   filePath,
			UniqueId:   uuid.NewString(),
		})
	}

	t.Run("valid token downloads file once and rejects replay", func(t *testing.T) {
		tok := makeToken(h.serverUUID, userUUID, "/hello.txt", tokens.FileDownload, now)
		w := h.get("/download/file", tok)
		require.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, "hello world", w.Body.String())
		assert.Contains(t, w.Header().Get("Content-Disposition"), "hello.txt")

		replay := h.get("/download/file", tok)
		assert.Equal(t, http.StatusNotFound, replay.Code)
	})

	t.Run("wrong scope is rejected", func(t *testing.T) {
		tok := makeToken(h.serverUUID, userUUID, "/hello.txt", tokens.BackupDownload, now)
		w := h.get("/download/file", tok)
		assert.Equal(t, http.StatusNotFound, w.Code)
	})

	t.Run("directory target returns 404", func(t *testing.T) {
		tok := makeToken(h.serverUUID, userUUID, "/subdir", tokens.FileDownload, now)
		w := h.get("/download/file", tok)
		assert.Equal(t, http.StatusNotFound, w.Code)
	})

	t.Run("revoked user token is rejected", func(t *testing.T) {
		revokedUser := uuid.NewString()
		issuedAt := time.Now().Truncate(time.Second).Add(time.Second)
		time.Sleep(time.Until(issuedAt) + 10*time.Millisecond)

		require.Equal(t, http.StatusOK, h.get("/download/file", makeToken(h.serverUUID, revokedUser, "/hello.txt", tokens.FileDownload, issuedAt)).Code)

		tokens.DenyForServer(h.serverUUID, revokedUser)
		w := h.get("/download/file", makeToken(h.serverUUID, revokedUser, "/hello.txt", tokens.FileDownload, issuedAt))
		assert.Equal(t, http.StatusNotFound, w.Code)
	})
}
