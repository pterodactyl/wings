package parser

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func parseProperties(t *testing.T, content, replace string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "server.properties")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))

	var cf ConfigurationFile
	require.NoError(t, json.Unmarshal([]byte(`{"file":"server.properties","parser":"properties","replace":`+replace+`}`), &cf))
	cf.configuration = []byte(`{}`)

	f, err := os.OpenFile(path, os.O_RDWR, 0)
	require.NoError(t, err)
	defer f.Close()
	require.NoError(t, cf.parsePropertiesFile(f))

	b, err := os.ReadFile(path)
	require.NoError(t, err)
	return string(b)
}

func TestPropertiesReferenceInFileIsNotExpanded(t *testing.T) {
	t.Setenv("WINGS_PROPERTIES_CANARY", "leaked")

	got := parseProperties(t, "motd=${WINGS_PROPERTIES_CANARY}\nlevel-name=${level-seed}\nlevel-seed=1\n", `[]`)

	require.NotContains(t, got, "leaked")
	require.Contains(t, got, "motd=${WINGS_PROPERTIES_CANARY}\n")
	require.Contains(t, got, "level-name=${level-seed}\n")
}

func TestPropertiesReferenceInReplacementIsNotExpanded(t *testing.T) {
	t.Setenv("WINGS_PROPERTIES_CANARY", "leaked")

	got := parseProperties(t, "motd=hello\n", `[{"match":"motd","replace_with":"${WINGS_PROPERTIES_CANARY}"}]`)

	require.NotContains(t, got, "leaked")
	require.Contains(t, got, "motd=${WINGS_PROPERTIES_CANARY}\n")
}

func TestPropertiesMalformedReferenceIsKept(t *testing.T) {
	got := parseProperties(t, "a=${b}\nb=${a}\nc=${unclosed\n", `[{"match":"server-port","replace_with":"25565"}]`)

	require.Contains(t, got, "a=${b}\n")
	require.Contains(t, got, "b=${a}\n")
	require.Contains(t, got, "c=${unclosed\n")
	require.Contains(t, got, "server-port=25565\n")
}
