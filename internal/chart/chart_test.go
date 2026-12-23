package chart

import (
	"context"
	"os"
	"regexp"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/agent-manager/internal/oci"
	"github.com/giantswarm/agent-manager/internal/oci/ocitest"
)

func newFake(t *testing.T) *ocitest.Registry {
	f := ocitest.New(t, "charts/giantswarm/agent")
	f.Tags = []string{"0.1.0", "0.6.1", "1.0.0-dev.kagent-v2.2026-09-11.01-00-00.habcdef0", "1.0.0", "1.2.3", "artifacthub.io", "2.0.0"}
	f.Files["1.2.3"] = map[string]string{"Chart.yaml": "name: agent\nversion: 1.2.3\n", "values.schema.json": `{"type":"object","properties":{"agent":{"type":"object"}}}`}
	f.Files["2.0.0"] = map[string]string{"Chart.yaml": "name: agent\nversion: 2.0.0\n", "values.schema.json": `{"type":"object"}`}
	return f
}

func TestLatestFollowsFluxSemverSemantics(t *testing.T) {
	tags := []string{"0.1.0", "0.6.1", "1.0.0-dev.kagent-v2.2026-09-11.01-00-00.habcdef0", "1.0.0", "1.2.3", "artifacthub.io", "2.0.0"}
	v, err := Latest(tags, "x.x.x")
	require.NoError(t, err)
	assert.Equal(t, "2.0.0", v, "x.x.x tracks every stable release")
	v, err = Latest(tags, "1.x")
	require.NoError(t, err)
	assert.Equal(t, "1.2.3", v, "1.x stays inside the major and skips pre-releases")
	v, err = Latest(append(tags, "2.1.0-rc.1"), "2.x")
	require.NoError(t, err)
	assert.Equal(t, "2.0.0", v, "2.x, the range every agent tracks, never a pre-release")
	v, err = Latest(tags, "0.x")
	require.NoError(t, err)
	assert.Equal(t, "0.6.1", v)
	_, err = Latest([]string{"1.0.0-dev.kagent-v2.2026-09-11.01-00-00.habcdef0"}, "1.x")
	assert.Error(t, err, "a branch build never satisfies 1.x: the lab pins the exact version instead")
	v, err = Latest([]string{"1.0.0-dev.kagent-v2.2026-09-11.01-00-00.habcdef0"}, ">=1.0.0-0 <2.0.0")
	require.NoError(t, err)
	assert.Equal(t, "1.0.0-dev.kagent-v2.2026-09-11.01-00-00.habcdef0", v, "a pre-release-aware range does")
	_, err = Latest([]string{"artifacthub.io"}, "x.x.x")
	assert.Error(t, err)
}

// A tag filter is applied before the range, as Flux applies an
// OCIRepository's ref.semverFilter: a range that admits pre-releases then
// selects release candidates and never a branch build.
func TestLatestFilteredKeepsBranchBuildsOut(t *testing.T) {
	tags := []string{"1.5.0", "1.5.1-rc.2", "1.5.2-r3d2c6cdct20260925080552h5b17654", "1.4.9-dev.main.2026-09-01.10-00-00.habcdef0"}
	filter := regexp.MustCompile(`^v?[0-9]+\.[0-9]+\.[0-9]+(-rc\.[0-9]+)?$`)

	v, err := Latest(tags, ">=1.5.0-0 <2.0.0-0")
	require.NoError(t, err)
	assert.Equal(t, "1.5.2-r3d2c6cdct20260925080552h5b17654", v, "without a filter the range selects the branch build")

	v, err = LatestFiltered(tags, ">=1.5.0-0 <2.0.0-0", filter)
	require.NoError(t, err)
	assert.Equal(t, "1.5.1-rc.2", v, "the filter keeps the branch build out and the release candidate in")

	v, err = LatestFiltered(tags, "1.x", filter)
	require.NoError(t, err)
	assert.Equal(t, "1.5.0", v, "a stable range still skips the candidate")

	_, err = LatestFiltered([]string{"1.5.2-r3d2c6cdct20260925080552h5b17654"}, ">=1.5.0-0 <2.0.0-0", filter)
	assert.Error(t, err, "a branch build alone is no version")
}

func TestWithSemverFilter(t *testing.T) {
	r, err := NewResolver("oci://gsoci.azurecr.io/charts/giantswarm/agent", ">=1.5.0-0 <2.0.0-0", time.Hour, nil, nil, WithSemverFilter(`^[0-9.]+(-rc\.[0-9]+)?$`))
	require.NoError(t, err)
	assert.Equal(t, `^[0-9.]+(-rc\.[0-9]+)?$`, r.info.SemverFilter)

	r, err = NewResolver("oci://gsoci.azurecr.io/charts/giantswarm/agent", "1.x", time.Hour, nil, nil, WithSemverFilter(""))
	require.NoError(t, err)
	assert.Nil(t, r.filter, "an empty filter filters nothing")

	_, err = NewResolver("oci://gsoci.azurecr.io/charts/giantswarm/agent", "1.x", time.Hour, nil, nil, WithSemverFilter("("))
	assert.ErrorContains(t, err, "chart semver filter")
}

func TestResolverPrefersTheRegistryAndFallsBackToTheEmbeddedSchema(t *testing.T) {
	f := newFake(t)
	chartURL := "oci://" + f.Host() + "/" + f.Repo
	r, err := NewResolver(chartURL, "1.x", time.Hour, oci.NewRegistry(nil), nil, WithSemverFilter(`^[0-9.]+$`))
	require.NoError(t, err)
	r.ref.Insecure = true

	s := r.Schema(context.Background())
	assert.Equal(t, SourceRegistry, s.Source)
	assert.Equal(t, "1.2.3", s.Version)
	info := r.Info(context.Background())
	assert.Equal(t, "1.2.3", info.LatestVersion)
	assert.Equal(t, "1.x", info.Semver)
	assert.Equal(t, `^[0-9.]+$`, info.SemverFilter, "the filter survives a registry read")
	assert.Empty(t, info.Error)

	// A broken registry on a fresh resolver: the embedded copy validates.
	f.FailTags = true
	r2, err := NewResolver(chartURL, "1.x", time.Hour, oci.NewRegistry(nil), nil, WithSemverFilter(`^[0-9.]+$`))
	require.NoError(t, err)
	r2.ref.Insecure = true
	s2 := r2.Schema(context.Background())
	assert.Equal(t, SourceEmbedded, s2.Source)
	assert.Equal(t, EmbeddedSchemaVersion, s2.Version)
	info2 := r2.Info(context.Background())
	assert.NotEmpty(t, info2.Error)
	assert.Empty(t, info2.LatestVersion)
	assert.Equal(t, `^[0-9.]+$`, info2.SemverFilter, "the filter survives a failed registry read")
	props, ok := s2.Document.(map[string]any)["properties"].(map[string]any)
	require.True(t, ok)
	assert.Contains(t, props, "modelConfig", "the embedded copy is the real agent chart schema")

	_, err = NewResolver(chartURL, "not a range", time.Hour, nil, nil)
	assert.Error(t, err)
}

// TestEmbeddedSchemaIsTheChartContract pins the shape of the fallback schema
// to the Generic chart 2.x values contract: the 0.x runtime keys are gone,
// skills and plugins are lists of pinned sources,
// muster has url and tools.
func TestEmbeddedSchemaIsTheChartContract(t *testing.T) {
	doc := EmbeddedSchema().Document.(map[string]any)
	assert.Equal(t, false, doc["additionalProperties"], "a stale composer sending a removed key fails, never silently loses a field")
	props := doc["properties"].(map[string]any)
	for _, removed := range []string{"replicas", "resources", "nodeSelector", "tolerations"} {
		assert.NotContains(t, props, removed)
	}
	agent := props["agent"].(map[string]any)["properties"].(map[string]any)
	assert.NotContains(t, agent, "runtime")
	for _, kept := range []string{"name", "displayName", "description", "iconUrl", "systemMessage"} {
		assert.Contains(t, agent, kept)
	}
	muster := props["muster"].(map[string]any)["properties"].(map[string]any)
	for _, removed := range []string{"serverRef", "allowedHeaders", "stsWellKnownUri", "toolNames"} {
		assert.NotContains(t, muster, removed)
	}
	for _, kept := range []string{"enabled", "tools", "url"} {
		assert.Contains(t, muster, kept)
	}
	skills := props["skills"].(map[string]any)
	assert.Equal(t, "array", skills["type"], "skills is a list of pinned sources, not the 0.x refs/gitRefs object")
	assert.Equal(t, "#/$defs/skill.schema.json", skills["items"].(map[string]any)["$ref"], "the chart bundles its skill schema")
	skill := doc["$defs"].(map[string]any)["skill.schema.json"].(map[string]any)["properties"].(map[string]any)
	assert.NotContains(t, skill, "gitAuthSecretRef")
	for _, kept := range []string{"name", "git", "oci", "path"} {
		assert.Contains(t, skill, kept)
	}
	assert.Contains(t, agent, "harness", "the Agent's spec.harnessRef.name")
	assert.NotContains(t, agent, "limits", "per-turn bounds live on the Harness (spec.claude.limits), not on the agent")
	plugins := props["plugins"].(map[string]any)
	assert.Equal(t, "#/$defs/plugin.schema.json", plugins["items"].(map[string]any)["$ref"], "the chart bundles its plugin schema")
	plugin := doc["$defs"].(map[string]any)["plugin.schema.json"].(map[string]any)
	assert.NotContains(t, plugin, "required", "the skill selection is optional: a Claude Code format plugin loads whole")
	for _, kept := range []string{"tools", "toolApproval", "extraTools", "extraAgentSpec", "labels", "annotations", "modelConfig"} {
		assert.Contains(t, props, kept)
	}
}

// TestSchemaCarriesTheChartTagRule reads the tag rule from the chart: its
// tag.schema.json and agent.tags maxItems; a chart without either takes no
// tags.
func TestSchemaCarriesTheChartTagRule(t *testing.T) {
	tagSchema, err := os.ReadFile("../tags/tagstest/tag.schema.json")
	require.NoError(t, err)
	f := ocitest.New(t, "charts/giantswarm/agent")
	f.Tags = []string{"2.4.0", "2.5.0"}
	f.Files["2.4.0"] = map[string]string{"Chart.yaml": "name: agent\nversion: 2.4.0\n", "values.schema.json": `{"type":"object","properties":{"agent":{"type":"object"}}}`}
	f.Files["2.5.0"] = map[string]string{
		"Chart.yaml":         "name: agent\nversion: 2.5.0\n",
		"values.schema.json": `{"type":"object","properties":{"agent":{"type":"object","properties":{"tags":{"type":"array","maxItems":2}}}}}`,
		"tag.schema.json":    string(tagSchema),
	}
	chartURL := "oci://" + f.Host() + "/" + f.Repo
	for semver, want := range map[string][]string{"2.4.x": nil, "2.5.x": {"ok", "fine"}} {
		r, err := NewResolver(chartURL, semver, time.Hour, oci.NewRegistry(nil), nil)
		require.NoError(t, err)
		r.ref.Insecure = true
		s := r.Schema(context.Background())
		require.Equal(t, SourceRegistry, s.Source)
		assert.Equal(t, want, s.Tags.ParseList([]string{"OK", "bad_tag", "fine", "third"}), semver)
	}
}
