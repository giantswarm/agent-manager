package migrate

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/giantswarm/agent-manager/internal/agents"
	"github.com/giantswarm/agent-manager/internal/chart"
	"github.com/giantswarm/agent-manager/internal/kube"
	"github.com/giantswarm/agent-manager/internal/skills"
)

// The 3.x -> 4.x hop: the same Agent from the same values; chart 4.0
// composes preset:agent-platform into every tool list. Nothing is rewritten,
// the source moves, and each release's report says what it gains.

const (
	v4Target = ">=4.0.0 <5.0.0"
	v4Latest = "4.0.0"
)

// fakeChart4 is the agent chart 4.x: its values schema is the 3.0 one (4.0
// changes what the chart renders from the values, not their shape).
type fakeChart4 struct{ latest string }

func (fakeChart4) Schema(context.Context) chart.Schema {
	return chart.Schema{Document: chart3Schema(), Version: v4Latest, Source: chart.SourceRegistry}
}

func (c fakeChart4) Info(context.Context) chart.Info {
	info := chart.Info{OCIURL: agents.DefaultChartOCIURL, Semver: v4Target, LatestVersion: c.latest, SchemaVersion: v4Latest, SchemaSource: chart.SourceRegistry}
	if c.latest == "" {
		info.Error = "no chart version satisfies \"" + v4Target + "\""
	}
	return info
}
func (fakeChart4) Name() string        { return "agent" }
func (fakeChart4) OCIURL() string      { return agents.DefaultChartOCIURL }
func (fakeChart4) SemverRange() string { return v4Target }

func (c *cluster) runnerV4(t *testing.T, opts Options, latest string) *Runner {
	t.Helper()
	ch := fakeChart4{latest: latest}
	p := agents.InProcessPinner(pinner{git: skills.NewResolver(fakeGitHub(t).URL, skills.StaticToken(""), nil, nil)})
	svc := agents.New(kube.NewServiceAccountProvider(c.client), ch, nil, p, agents.Config{
		DefaultNamespace: opts.Namespaces[0], ManagedNamespaces: opts.Namespaces, Compose: agents.ComposeConfig{HarnessName: kagentNS}, KagentAPIVersion: "v1alpha3",
	}, nil)
	opts.Version, opts.TargetSemver = "test", v4Target
	r, err := New(c.client, ch, p, svc, opts, nil)
	require.NoError(t, err)
	return r
}

// v3Values are 3.x values of an agent with the given tools (nil: unset).
func v3Values(tools []any) map[string]any {
	v := map[string]any{
		"agent":       map[string]any{"name": "triage"},
		"modelConfig": map[string]any{"name": "default-model-config"},
	}
	if tools != nil {
		v["tools"] = tools
	}
	return v
}

func TestTargetMajorPicksTheV4Hop(t *testing.T) {
	major, err := TargetMajor(v4Target)
	require.NoError(t, err)
	require.Equal(t, uint64(4), major)
	h, err := hopFor(major, "v1alpha3")
	require.NoError(t, err)
	require.Equal(t, "3.x -> 4.x", h.String())
}

func TestRewriteValuesV4KeepsTheValues(t *testing.T) {
	in := v3Values([]any{"server:github", map[string]any{"preset:agent-platform": "Block"}})
	before := deepCopy(in)
	out, changes, err := rewriteValuesV4(t.Context(), in, kagentNS, nil)
	require.NoError(t, err)
	require.True(t, changes.Empty())
	require.Equal(t, before, out)
	out["agent"] = "changed"
	require.Equal(t, before, in, "the input is never modified")
}

func TestV4MovesTheSourceAndReportsThePlatformTools(t *testing.T) {
	ctx := t.Context()
	musterOff := v3Values([]any{"server:github"})
	musterOff["muster"] = map[string]any{"enabled": false}
	c := newCluster(
		ociRepository(kagentNS, v3Target),
		helmRelease(kagentNS, "unset", v3Values(nil), "3.0.0"),
		helmRelease(kagentNS, "custom", v3Values([]any{"server:github"}), "3.0.0"),
		helmRelease(kagentNS, "optout", v3Values([]any{"server:github", map[string]any{"preset:agent-platform": "Block"}}), "3.0.0"),
		helmRelease(kagentNS, "listed", v3Values([]any{map[string]any{"preset:agent-platform": "Ask"}}), "3.0.0"),
		helmRelease(kagentNS, "chat", v3Values([]any{"preset:none"}), "3.0.0"),
		helmRelease(kagentNS, "nomuster", musterOff, "3.0.0"),
	)

	res, err := c.runnerV4(t, Options{Namespaces: []string{kagentNS}}, v4Latest).Run(ctx)
	require.NoError(t, err)
	rep := res.Reports[0]
	require.Equal(t, "3.x -> 4.x", rep.Run.Path)
	want := map[string]string{
		"kagent/unset":    agents.PlatformToolsGained,
		"kagent/custom":   agents.PlatformToolsGained,
		"kagent/optout":   agents.PlatformToolsBlocked,
		"kagent/listed":   agents.PlatformToolsListed,
		"kagent/chat":     agents.PlatformToolsNone,
		"kagent/nomuster": agents.PlatformToolsNone,
	}
	for id, platform := range want {
		rel := byRelease(rep)[id]
		require.Equal(t, ActionUnchanged, rel.Action, "%s: %s", id, rel.Reason)
		require.Equal(t, "already on the 4.x values", rel.Reason)
		require.Equal(t, platform, rel.PlatformTools, id)
	}
	require.Equal(t, v3Values(nil), c.values(t, kagentNS, "unset"), "no value is written")
	require.Equal(t, SourceMoved, bySource(rep)["kagent/agent"].Action)
	require.Equal(t, v4Target, c.semver(t, kagentNS, "agent"))
	require.Empty(t, rep.Agents, "3.x and 4.x render the same Agent")
}

func TestV4ReleaseOn2xIsRefused(t *testing.T) {
	c := newCluster(ociRepository(kagentNS, v2Range), helmRelease(kagentNS, "old", narrowRewritten(), "2.6.1"))

	res, err := c.runnerV4(t, Options{Namespaces: []string{kagentNS}}, v4Latest).Run(t.Context())
	require.NoError(t, err)
	rel := byRelease(res.Reports[0])["kagent/old"]
	require.Equal(t, ActionFailed, rel.Action)
	require.Contains(t, rel.Reason, "older than the 3.x line this migration (3.x -> 4.x) starts from: migrate it to 3.x first")
}

func TestV4OrganizationNamespaceIsMarkedReadyFor4(t *testing.T) {
	c := newCluster(
		ociRepository(kagentNS, v3Target),
		ociRepository("org-acme", v3Target),
		helmRelease("org-acme", "hand", v3Values(nil), "3.0.0"),
	)
	res, err := c.runnerV4(t, Options{Namespaces: []string{kagentNS}, OrganizationNamespaces: []string{"org-acme"}}, v4Latest).Run(t.Context())
	require.NoError(t, err)
	org := res.Reports[1]
	require.Equal(t, agents.PlatformToolsGained, byRelease(org)["org-acme/hand"].PlatformTools)
	require.Equal(t, v3Target, c.semver(t, "org-acme", "agent"), "the operator's source is never moved here")
	ready, ok := c.reportReady(t, "org-acme")
	require.True(t, ok)
	require.Equal(t, "4", ready, "every release there takes 4.x as it is: the operator may move the source")
}

// A list at muster's limits fails the 4.x render once preset:agent-platform
// is composed in: the release is held, and so is its chart source.
func TestV4HoldsAReleaseOverMusterLimits(t *testing.T) {
	full := make([]any, 0, 128)
	for i := range 128 {
		full = append(full, fmt.Sprintf("tool:t%d", i))
	}
	values := v3Values(nil)
	values["toolset"] = full
	c := newCluster(ociRepository(kagentNS, v3Target), helmRelease(kagentNS, "full", values, "3.0.0"))

	res, err := c.runnerV4(t, Options{Namespaces: []string{kagentNS}}, v4Latest).Run(t.Context())
	require.NoError(t, err)
	rep := res.Reports[0]
	rel := byRelease(rep)["kagent/full"]
	require.Equal(t, ActionFailed, rel.Action)
	require.Contains(t, rel.Reason, "129 selectors with preset:agent-platform composed in")
	require.Equal(t, agents.PlatformToolsGained, rel.PlatformTools)
	require.Equal(t, SourceNotMoved, bySource(rep)["kagent/agent"].Action)
	require.Equal(t, v3Target, c.semver(t, kagentNS, "agent"))
}

func TestV4HoldsAReleaseOverMusterLimitsOnceItsConnectorsAreRenamed(t *testing.T) {
	// 8170 bytes declared, 8192 with the preset: it fits as it is, but
	// renaming server:github to server:public-agents/github adds 14 bytes.
	values := v3Values(nil)
	values["toolset"] = []any{"server:github", "tool:" + strings.Repeat("x", 8151)}
	c := newCluster(ociRepository(kagentNS, v3Target), helmRelease(kagentNS, "long", values, "3.0.0"))

	res, err := c.runnerV4(t, Options{Namespaces: []string{kagentNS}}, v4Latest).Run(t.Context())
	require.NoError(t, err)
	require.NotEqual(t, ActionFailed, byRelease(res.Reports[0])["kagent/long"].Action, "without the rename it fits")

	c = newCluster(ociRepository(kagentNS, v3Target), helmRelease(kagentNS, "long", values, "3.0.0"))
	res, err = c.runnerV4(t, Options{Namespaces: []string{kagentNS}, MovedConnectors: movedConnectors}, v4Latest).Run(t.Context())
	require.NoError(t, err)
	rep := res.Reports[0]
	rel := byRelease(rep)["kagent/long"]
	require.Equal(t, ActionFailed, rel.Action)
	require.Contains(t, rel.Reason, "8206 bytes with preset:agent-platform composed in")
	require.Equal(t, SourceNotMoved, bySource(rep)["kagent/agent"].Action)
	require.Equal(t, v3Target, c.semver(t, kagentNS, "agent"))
	require.Equal(t, values["toolset"], c.values(t, kagentNS, "long")["toolset"])
}
