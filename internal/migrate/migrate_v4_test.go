package migrate

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestV4ReleaseOnTheTargetKeepsTheChartsToolDefault(t *testing.T) {
	values := map[string]any{
		"agent":       map[string]any{"name": "triage"},
		"modelConfig": map[string]any{"name": "default-model-config"},
	}
	for deployed, want := range map[string]string{"4.0.0": ActionUnchanged, "4.0.0-rc.3": ActionUnchanged, "": ActionUnchanged, "3.1.0": ActionPending} {
		t.Run(deployed, func(t *testing.T) {
			c := newCluster(ociRepository(kagentNS, "4.x"), helmRelease(kagentNS, "triage", values, deployed))
			res, err := c.runnerV3(t, Options{Namespaces: []string{kagentNS}, TargetSemver: ">=4.0.0 <5.0.0"}, "").Run(t.Context())
			require.NoError(t, err)
			rel := byRelease(res.Reports[0])["kagent/triage"]
			require.Equal(t, want, rel.Action, rel.Reason)
			if want == ActionPending {
				require.Contains(t, rel.Changes.Set, "tools=[preset:default] (was implicit full access: preset:full keeps it)")
			}
		})
	}
}

func TestV4MovesTheValuesAndTheSource(t *testing.T) {
	c := newCluster(ociRepository(kagentNS, v2Range), helmRelease(kagentNS, "triage", approvalValues(), "2.6.1"))
	const target = ">=4.0.0 <5.0.0"
	res, err := c.runnerV3(t, Options{Namespaces: []string{kagentNS}, TargetSemver: target}, "4.0.0").Run(t.Context())
	require.NoError(t, err)
	rel := byRelease(res.Reports[0])["kagent/triage"]
	require.Equal(t, ActionRewritten, rel.Action, rel.Reason)
	require.Equal(t, map[string]any{
		"agent":        map[string]any{"name": "triage"},
		"modelConfig":  map[string]any{"name": "default-model-config"},
		"tools":        []any{"server:github"},
		"toolApproval": "Ask",
	}, c.values(t, kagentNS, "triage"))
	require.Equal(t, target, c.semver(t, kagentNS, "agent"))
}
