package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestResolveRemoteToken(t *testing.T) {
	t.Setenv("WINGS_TOKEN_ID", "")
	t.Setenv("WINGS_TOKEN", "")

	cfg := Configuration{
		AuthenticationTokenId: "panel-id",
		AuthenticationToken:   "panel-token",
	}
	if err := cfg.ResolveToken(true); err != nil {
		t.Fatalf("expected remote credentials to resolve: %v", err)
	}
	if cfg.Token.ID != "panel-id" || cfg.Token.Token != "panel-token" {
		t.Fatalf("unexpected resolved credentials: %#v", cfg.Token)
	}
}

func TestResolveRemoteTokenRejectsIndirection(t *testing.T) {
	t.Setenv("WINGS_TOKEN_ID", "")
	t.Setenv("WINGS_TOKEN", "")

	tests := []Configuration{
		{AuthenticationTokenId: "file:///tmp/id", AuthenticationToken: "panel-token"},
		{AuthenticationTokenId: "panel-id", AuthenticationToken: "$PANEL_TOKEN"},
	}
	for _, cfg := range tests {
		if err := cfg.ResolveToken(true); err == nil {
			t.Fatal("expected remote token indirection to be rejected")
		}
	}
}

func TestResolveRemoteTokenRequiresEnvironmentMatch(t *testing.T) {
	secret := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(secret, []byte("panel-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WINGS_TOKEN_ID", "panel-id")
	t.Setenv("WINGS_TOKEN", "file://"+secret)

	cfg := Configuration{
		AuthenticationTokenId: "panel-id",
		AuthenticationToken:   "panel-token",
	}
	if err := cfg.ResolveToken(true); err != nil {
		t.Fatalf("expected matching environment credentials to resolve: %v", err)
	}

	cfg.AuthenticationToken = "rotated-token"
	if err := cfg.ResolveToken(true); err == nil {
		t.Fatal("expected mismatched environment credentials to be rejected")
	}
}

func TestResolveLocalTokenAndExpand(t *testing.T) {
	credDir := t.TempDir()
	tokenFile := filepath.Join(credDir, "token")
	if err := os.WriteFile(tokenFile, []byte("from-file-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_CRED_DIR", credDir)
	t.Setenv("WINGS_TOKEN_ID", "")
	t.Setenv("WINGS_TOKEN", "")

	cfg := Configuration{
		AuthenticationTokenId: "local-id",
		AuthenticationToken:   "file://${TEST_CRED_DIR}/token",
	}
	if err := cfg.ResolveToken(false); err != nil {
		t.Fatalf("expected local file indirection to resolve: %v", err)
	}
	if cfg.Token.ID != "local-id" || cfg.Token.Token != "from-file-token" {
		t.Fatalf("unexpected resolved local token: %#v", cfg.Token)
	}

	// Environment overrides take precedence over config file values.
	t.Setenv("WINGS_TOKEN_ID", "env-id")
	t.Setenv("WINGS_TOKEN", "env-token")
	if err := cfg.ResolveToken(false); err != nil {
		t.Fatalf("expected env override to resolve: %v", err)
	}
	if cfg.Token.ID != "env-id" || cfg.Token.Token != "env-token" {
		t.Fatalf("expected env override to win, got %#v", cfg.Token)
	}
}

func TestApplyPanelConfigurationPreservesLocalSettings(t *testing.T) {
	cfg, err := NewAtPath(filepath.Join(t.TempDir(), "config.yml"))
	if err != nil {
		t.Fatal(err)
	}

	// Populate local-only fields that the Panel must never overwrite.
	cfg.System.RootDirectory = "/srv/custom-root"
	cfg.System.Data = "/srv/custom-volumes"
	cfg.System.BackupDirectory = "/srv/custom-backups"
	cfg.System.Sftp.Address = "127.0.0.1"
	cfg.System.Sftp.ReadOnly = true
	cfg.Docker.Network.Interface = "172.18.0.99"
	cfg.Docker.Registries = map[string]RegistryConfiguration{
		"registry.example.com": {Username: "user", Password: "secret"},
	}
	cfg.AllowedMounts = []string{"/mnt/shared"}
	cfg.PanelLocation = "https://panel.example.com"
	cfg.AllowedOrigins = []string{"https://extra.example.com"}
	cfg.IgnorePanelConfigUpdates = true

	// Unmarshal a payload that attempts to include local-only fields alongside
	// Panel-managed fields.
	payload := `{
		"debug": true,
		"uuid": "11111111-1111-4111-8111-111111111111",
		"token_id": "new-id",
		"token": "new-token",
		"api": {
			"host": "0.0.0.0",
			"port": 8443,
			"ssl": {"enabled": true, "cert": "/etc/ssl/cert.pem", "key": "/etc/ssl/key.pem"},
			"upload_limit": 250
		},
		"system": {
			"data": "/tmp/hijacked",
			"root_directory": "/tmp/hijacked-root",
			"sftp": {"bind_port": 2023, "read_only": false}
		},
		"docker": {"network": {"interface": "10.0.0.1"}},
		"allowed_mounts": ["/"],
		"remote": "https://other.example.com"
	}`

	update := cfg.PanelConfiguration()
	if err := json.Unmarshal([]byte(payload), &update); err != nil {
		t.Fatalf("failed to unmarshal PanelConfiguration: %v", err)
	}
	cfg.ApplyPanelConfiguration(update)

	// Panel-managed fields must be updated.
	if !cfg.Debug || cfg.Uuid != "11111111-1111-4111-8111-111111111111" ||
		cfg.AuthenticationTokenId != "new-id" || cfg.AuthenticationToken != "new-token" ||
		cfg.Api.Host != "0.0.0.0" || cfg.Api.Port != 8443 || !cfg.Api.Ssl.Enabled ||
		cfg.Api.Ssl.CertificateFile != "/etc/ssl/cert.pem" || cfg.Api.Ssl.KeyFile != "/etc/ssl/key.pem" ||
		cfg.Api.UploadLimit != 250 || cfg.System.Sftp.Port != 2023 {
		t.Fatalf("expected panel-managed fields to be applied, got %+v", cfg)
	}

	// Local-only fields must remain unchanged.
	if cfg.System.RootDirectory != "/srv/custom-root" ||
		cfg.System.Data != "/srv/custom-volumes" ||
		cfg.System.BackupDirectory != "/srv/custom-backups" ||
		cfg.System.Sftp.Address != "127.0.0.1" ||
		!cfg.System.Sftp.ReadOnly ||
		cfg.Docker.Network.Interface != "172.18.0.99" ||
		cfg.PanelLocation != "https://panel.example.com" ||
		!cfg.IgnorePanelConfigUpdates ||
		!reflect.DeepEqual(cfg.AllowedMounts, []string{"/mnt/shared"}) ||
		!reflect.DeepEqual(cfg.AllowedOrigins, []string{"https://extra.example.com"}) ||
		cfg.Docker.Registries["registry.example.com"].Password != "secret" {
		t.Fatalf("expected local-only settings to be preserved, got %+v", cfg)
	}
}
