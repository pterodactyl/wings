package parser

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/ini.v1"

	"github.com/pterodactyl/wings/config"
	"github.com/pterodactyl/wings/internal/ufs"
)

func setParserTestConfig(t *testing.T, iface string) {
	t.Helper()
	cfg, err := config.NewAtPath(filepath.Join(t.TempDir(), "config.yml"))
	require.NoError(t, err)
	cfg.AuthenticationToken = "super-secret-wings-token"
	cfg.Docker.Network.Interface = iface
	cfg.Docker.Registries = map[string]config.RegistryConfiguration{
		"registry.example.com": {Username: "admin", Password: "registry-password"},
	}
	config.Set(cfg)
}

func openTempConfigFile(t *testing.T, name, content string) (*os.File, string) {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(p, []byte(content), 0o600))
	f, err := os.OpenFile(p, os.O_RDWR, 0o600)
	require.NoError(t, err)
	t.Cleanup(func() { _ = f.Close() })
	return f, p
}

func TestParseAllFormats(t *testing.T) {
	setParserTestConfig(t, "172.18.0.1")

	t.Run("yaml updates nested keys, wildcards, and templated docker interface", func(t *testing.T) {
		f, p := openTempConfigFile(t, "config.yml", "listeners:\n  - host: 0.0.0.0:25565\n    query_port: 25565\n  - host: 127.0.0.1:25566\n    query_port: 25566\nnetwork_compression_threshold: 256\n")
		cf := ConfigurationFile{
			FileName: "config.yml",
			Parser:   Yaml,
			Replace: []ConfigurationFileReplacement{
				replacement(t, `{"match":"listeners.*.host","replace_with":"{{config.docker.interface}}:25577"}`),
				replacement(t, `{"match":"network_compression_threshold","replace_with":512}`),
			},
		}
		require.NoError(t, cf.Parse(f))

		got, err := os.ReadFile(p)
		require.NoError(t, err)
		assert.Contains(t, string(got), "host: 172.18.0.1:25577")
		assert.NotContains(t, string(got), "0.0.0.0:25565")
		assert.NotContains(t, string(got), "127.0.0.1:25566")
		assert.Contains(t, string(got), "network_compression_threshold: 512")
	})

	t.Run("json supports wildcards, array elements, and if_value conditions", func(t *testing.T) {
		f, p := openTempConfigFile(t, "config.json", `{
			"bind": "0.0.0.0",
			"motd": "hello world",
			"worlds": {
				"overworld": {"port": 25565},
				"nether": {"port": 25566}
			}
		}`)
		cf := ConfigurationFile{
			FileName: "config.json",
			Parser:   Json,
			Replace: []ConfigurationFileReplacement{
				replacement(t, `{"match":"worlds.*.port","replace_with":30000}`),
				replacement(t, `{"match":"servers[0].host","replace_with":"{{config.docker.network.interface}}"}`),
				replacement(t, `{"match":"bind","if_value":"127.0.0.1","replace_with":"10.0.0.1"}`),
				replacement(t, `{"match":"motd","if_value":"regex:world$","replace_with":"pterodactyl"}`),
			},
		}
		require.NoError(t, cf.Parse(f))

		raw, err := os.ReadFile(p)
		require.NoError(t, err)
		var out map[string]any
		require.NoError(t, json.Unmarshal(raw, &out))

		assert.Equal(t, "0.0.0.0", out["bind"], "non-matching if_value should leave key unchanged")
		assert.Equal(t, "hello pterodactyl", out["motd"])
		worlds := out["worlds"].(map[string]any)
		assert.Equal(t, float64(30000), worlds["overworld"].(map[string]any)["port"])
		assert.Equal(t, float64(30000), worlds["nether"].(map[string]any)["port"])
		servers := out["servers"].([]any)
		require.Len(t, servers, 1)
		assert.Equal(t, "172.18.0.1", servers[0].(map[string]any)["host"])
	})

	t.Run("ini updates default, named, and bracket-quoted dotted sections", func(t *testing.T) {
		f, p := openTempConfigFile(t, "game.ini", "top = old\n\n[Server]\nPort = 7777\n\n[/Script/Engine.GameSession]\nMaxPlayers = 10\n")
		cf := ConfigurationFile{
			FileName: "game.ini",
			Parser:   Ini,
			Replace: []ConfigurationFileReplacement{
				replacement(t, `{"match":"top","replace_with":"new"}`),
				replacement(t, `{"match":"Server.Port","replace_with":8888}`),
				replacement(t, `{"match":"Server.BindIP","replace_with":"{{config.docker.interface}}"}`),
				replacement(t, `{"match":"[/Script/Engine.GameSession].MaxPlayers","replace_with":32}`),
			},
		}
		require.NoError(t, cf.Parse(f))

		parsed, err := ini.Load(p)
		require.NoError(t, err)
		assert.Equal(t, "new", parsed.Section("").Key("top").String())
		assert.Equal(t, "8888", parsed.Section("Server").Key("Port").String())
		assert.Equal(t, "172.18.0.1", parsed.Section("Server").Key("BindIP").String())
		assert.Equal(t, "32", parsed.Section("/Script/Engine.GameSession").Key("MaxPlayers").String())
	})

	t.Run("xml updates element text, creates missing paths, and sets attributes", func(t *testing.T) {
		f, p := openTempConfigFile(t, "config.xml", `<Server><Port>7777</Port></Server>`)
		cf := ConfigurationFile{
			FileName: "config.xml",
			Parser:   Xml,
			Replace: []ConfigurationFileReplacement{
				replacement(t, `{"match":"Server.Port","replace_with":"9999"}`),
				replacement(t, `{"match":"Server.Network.Interface","replace_with":"{{config.docker.interface}}"}`),
				replacement(t, `{"match":"Server.Property","replace_with":"[value='enabled']"}`),
			},
		}
		require.NoError(t, cf.Parse(f))

		got, err := os.ReadFile(p)
		require.NoError(t, err)
		text := string(got)
		assert.Contains(t, text, "<Port>9999</Port>")
		assert.Contains(t, text, "<Interface>172.18.0.1</Interface>")
		assert.Contains(t, text, `<Property value="enabled"/>`)
	})

	t.Run("file replaces prefix-matched lines and preserves others", func(t *testing.T) {
		f, p := openTempConfigFile(t, "server.cfg", "sv_hostname \"Old\"\nsv_maxclients 16\nexec extra.cfg\n")
		cf := ConfigurationFile{
			FileName: "server.cfg",
			Parser:   File,
			Replace: []ConfigurationFileReplacement{
				replacement(t, `{"match":"sv_hostname","replace_with":"sv_hostname \"New\""}`),
			},
		}
		require.NoError(t, cf.Parse(f))

		got, err := os.ReadFile(p)
		require.NoError(t, err)
		assert.Equal(t, "sv_hostname \"New\"\nsv_maxclients 16\nexec extra.cfg\n", string(got))
	})

	t.Run("yaml preserves comments, blank lines, key order, and quoting", func(t *testing.T) {
		src := "# Top comment\nzeta: 'keep-me' # inline comment\n\n# Listener config\nalpha:\n  host: \"0.0.0.0:25565\" # bind address\n  port: 25565\n"
		f, p := openTempConfigFile(t, "preserved.yml", src)
		cf := ConfigurationFile{
			FileName: "preserved.yml",
			Parser:   Yaml,
			Replace: []ConfigurationFileReplacement{
				replacement(t, `{"match":"alpha.host","replace_with":"{{config.docker.interface}}:25577"}`),
				replacement(t, `{"match":"alpha.port","replace_with":25577}`),
			},
		}
		require.NoError(t, cf.Parse(f))

		got, err := os.ReadFile(p)
		require.NoError(t, err)
		want := "# Top comment\nzeta: 'keep-me' # inline comment\n\n# Listener config\nalpha:\n  host: \"172.18.0.1:25577\" # bind address\n  port: 25577\n"
		assert.Equal(t, want, string(got))
	})

	t.Run("toml updates nested tables and templated interface", func(t *testing.T) {
		src := "bind = \"0.0.0.0:25577\"\nshow-max-players = 100\n\n[advanced]\ncompression-threshold = 256\n"
		f, p := openTempConfigFile(t, "velocity.toml", src)
		cf := ConfigurationFile{
			FileName: "velocity.toml",
			Parser:   Toml,
			Replace: []ConfigurationFileReplacement{
				replacement(t, `{"match":"bind","replace_with":"{{config.docker.interface}}:25565"}`),
				replacement(t, `{"match":"show-max-players","replace_with":500}`),
				replacement(t, `{"match":"advanced.compression-threshold","replace_with":512}`),
			},
		}
		require.NoError(t, cf.Parse(f))

		got, err := os.ReadFile(p)
		require.NoError(t, err)
		text := string(got)
		assert.Contains(t, text, "172.18.0.1:25565")
		assert.Contains(t, text, "show-max-players = 500")
		assert.Contains(t, text, "compression-threshold = 512")
	})
}

type fakeFileInfo struct {
	name string
	size int64
}

func (f fakeFileInfo) Name() string       { return f.name }
func (f fakeFileInfo) Size() int64        { return f.size }
func (f fakeFileInfo) Mode() fs.FileMode  { return 0o600 }
func (f fakeFileInfo) ModTime() time.Time { return time.Time{} }
func (f fakeFileInfo) IsDir() bool        { return false }
func (f fakeFileInfo) Sys() any           { return nil }

type oversizedStubFile struct {
	ufs.File
	size int64
}

func (o oversizedStubFile) Name() string { return "huge.json" }
func (o oversizedStubFile) Stat() (fs.FileInfo, error) {
	return fakeFileInfo{name: "huge.json", size: o.size}, nil
}

func TestParseRejectsOversizedFileAndLimitedBufferCapsWrites(t *testing.T) {
	setParserTestConfig(t, "172.18.0.1")

	cf := ConfigurationFile{FileName: "huge.json", Parser: Json}
	err := cf.Parse(oversizedStubFile{size: maxConfigFileSize + 1})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "exceeds limit")

	lb := &limitedBuffer{limit: 8}
	_, err = lb.Write([]byte("12345678"))
	require.NoError(t, err)
	_, err = lb.Write([]byte("9"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "exceeds maximum allowed size")
}

func TestTemplatableConfigOnlyExposesDockerInterface(t *testing.T) {
	setParserTestConfig(t, "172.18.0.42")

	raw, err := json.Marshal(newTemplatableConfig(config.Get()))
	require.NoError(t, err)
	text := string(raw)

	assert.Contains(t, text, "172.18.0.42")
	assert.NotContains(t, text, "super-secret-wings-token")
	assert.NotContains(t, text, "registry-password")

	cf := ConfigurationFile{FileName: "config.yml", configuration: raw}
	for _, expr := range []string{
		"{{config.token}}",
		"{{config.authentication_token}}",
		"{{config.docker.registries}}",
		"{{config.docker}}",
	} {
		cfr := replacement(t, `{"match":"k","replace_with":"`+expr+`"}`)
		got, err := cf.LookupConfigurationValue(cfr)
		require.NoError(t, err)
		assert.Equal(t, expr, got, "non-exposed config key %s must not be substituted", expr)
	}
}
