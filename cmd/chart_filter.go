package cmd

import (
	"os"

	"github.com/spf13/cobra"

	"github.com/giantswarm/agent-manager/internal/agents"
)

// resolveChartSemverFilter gives the default chart range its tag filter when
// neither the range nor the filter is set by flag or environment, and reports
// whether filter is to be applied.
func resolveChartSemverFilter(cmd *cobra.Command, filter *string) bool {
	given := func(flag, env string) bool {
		_, set := os.LookupEnv(env)
		return set || cmd.Flags().Changed(flag)
	}
	if given("agent-chart-semver-filter", "AGENT_CHART_SEMVER_FILTER") {
		return true
	}
	if given("agent-chart-semver", "AGENT_CHART_SEMVER") {
		return false
	}
	*filter = agents.DefaultChartSemverFilter
	return true
}
