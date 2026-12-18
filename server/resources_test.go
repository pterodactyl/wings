package server

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/pterodactyl/wings/config"
	"github.com/pterodactyl/wings/environment"
)

func TestResourceUsageReportsContainerTimezone(t *testing.T) {
	s, _, _, _ := newLifecycleServer(t, nil, environment.ProcessOfflineState)
	config.Update(func(c *config.Configuration) {
		c.System.Timezone = "Europe/Amsterdam"
	})

	require.Contains(t, s.GetEnvironmentVariables(), "TZ=Europe/Amsterdam")
	data, err := json.Marshal(s.Proc())
	require.NoError(t, err)
	var usage struct {
		Timezone string `json:"timezone"`
	}
	require.NoError(t, json.Unmarshal(data, &usage))
	require.Equal(t, "Europe/Amsterdam", usage.Timezone)
}
