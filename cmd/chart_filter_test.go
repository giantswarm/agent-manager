package cmd

import (
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/agent-manager/internal/agents"
)

func TestResolveChartSemverFilter(t *testing.T) {
	for name, tc := range map[string]struct {
		args   []string
		filter string
		apply  bool
	}{
		"default range":           {filter: agents.DefaultChartSemverFilter, apply: true},
		"own range":               {args: []string{"--agent-chart-semver=2.x"}},
		"own filter":              {args: []string{"--agent-chart-semver-filter=^4"}, filter: "^4", apply: true},
		"own range, empty filter": {args: []string{"--agent-chart-semver=2.x", "--agent-chart-semver-filter="}, apply: true},
	} {
		t.Run(name, func(t *testing.T) {
			var semver, filter string
			cmd := &cobra.Command{}
			cmd.Flags().StringVar(&semver, "agent-chart-semver", agents.DefaultChartSemver, "")
			cmd.Flags().StringVar(&filter, "agent-chart-semver-filter", "", "")
			require.NoError(t, cmd.ParseFlags(tc.args))
			require.Equal(t, tc.apply, resolveChartSemverFilter(cmd, &filter))
			require.Equal(t, tc.filter, filter)
		})
	}
}
