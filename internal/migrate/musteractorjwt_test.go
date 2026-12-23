package migrate

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/giantswarm/agent-manager/internal/chart"
)

func TestSetMusterActorJWTAudience(t *testing.T) {
	const audience = "https://muster.example"
	scenarios := []struct {
		name   string
		values map[string]any
		want   map[string]any
		set    []string
	}{
		{
			name:   "Given a release without a muster block, when the audience is set, assert that muster.actorJwt.audiences is added",
			values: map[string]any{},
			want:   map[string]any{"muster": map[string]any{"actorJwt": map[string]any{"audiences": []any{audience}}}},
			set:    []string{"muster.actorJwt.audiences=" + audience},
		},
		{
			name:   "Given a release with muster.url, when the audience is set, assert that the URL stays beside the audience",
			values: map[string]any{"muster": map[string]any{"url": "http://muster/mcp"}},
			want:   map[string]any{"muster": map[string]any{"url": "http://muster/mcp", "actorJwt": map[string]any{"audiences": []any{audience}}}},
			set:    []string{"muster.actorJwt.audiences=" + audience},
		},
		{
			name:   "Given a release with another audience and a lifetime, when the audience is set, assert that only the audience is replaced",
			values: map[string]any{"muster": map[string]any{"actorJwt": map[string]any{"audiences": []any{"https://old.example"}, "expirationSeconds": int64(1800)}}},
			want:   map[string]any{"muster": map[string]any{"actorJwt": map[string]any{"audiences": []any{audience}, "expirationSeconds": int64(1800)}}},
			set:    []string{"muster.actorJwt.audiences=" + audience},
		},
		{
			name:   "Given a release with the audience already, when the audience is set, assert that nothing changes",
			values: map[string]any{"muster": map[string]any{"actorJwt": map[string]any{"audiences": []any{audience}}}},
			want:   map[string]any{"muster": map[string]any{"actorJwt": map[string]any{"audiences": []any{audience}}}},
		},
	}
	for _, s := range scenarios {
		t.Run(s.name, func(t *testing.T) {
			ch := &ValueChanges{}

			setMusterActorJWTAudience(s.values, audience, ch)

			require.Equal(t, s.want, s.values)
			require.Equal(t, s.set, ch.Set)
		})
	}

	t.Run("Given no audience, when a release is migrated, assert that its values stay as they are", func(t *testing.T) {
		values := map[string]any{"muster": map[string]any{"url": "http://muster/mcp"}}
		ch := &ValueChanges{}

		setMusterActorJWTAudience(values, "", ch)

		require.Equal(t, map[string]any{"muster": map[string]any{"url": "http://muster/mcp"}}, values)
		require.Empty(t, ch.Set)
	})
}

// chart26Schema is the values schema of agent chart 2.6.1, the last 2.x
// release without muster.actorJwt.
var chart26Schema = sync.OnceValue(func() map[string]any {
	raw, err := os.ReadFile(filepath.Join("testdata", "agent-2.6-values.schema.json"))
	if err != nil {
		panic(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		panic(err)
	}
	return doc
})

// An agent composed on 2.x before the audience existed gets
// muster.actorJwt.audiences from the run, on the chart line that takes it.
func TestMusterActorJWTIsWrittenIntoAnExisting2xRelease(t *testing.T) {
	ctx := t.Context()
	const audience = "https://muster.example"
	values := map[string]any{"agent": map[string]any{"name": "a"}, "modelConfig": map[string]any{"name": "default-model-config"}, "muster": map[string]any{"url": "http://muster/mcp"}}
	c := newCluster(ociRepository(kagentNS, v2Target), helmRelease(kagentNS, "a", values, "2.6.1"), agentObj(kagentNS, "a", "a", kagentNS, true))

	takes := chart.EmbeddedSchema()
	res, err := c.runnerV2On(t, Options{Namespaces: []string{kagentNS}, MusterResourceIdentifier: audience}, fakeChart{latest: chart.EmbeddedSchemaVersion, schema: &takes}).Run(ctx)

	require.NoError(t, err)
	rels := byRelease(res.Reports[0])
	require.Equal(t, ActionRewritten, rels["kagent/a"].Action, rels["kagent/a"].Reason)
	require.Equal(t, map[string]any{"url": "http://muster/mcp", "actorJwt": map[string]any{"audiences": []any{audience}}}, c.values(t, kagentNS, "a")["muster"])
}

// The agent chart refuses a key it does not know: on a chart line without
// muster.actorJwt the release is reported failed and left as it is, never
// written with values its chart would refuse.
func TestMusterActorJWTOnAChartWithoutTheKeyLeavesTheRelease(t *testing.T) {
	ctx := t.Context()
	values := map[string]any{"agent": map[string]any{"name": "a"}, "modelConfig": map[string]any{"name": "default-model-config"}}
	c := newCluster(ociRepository(kagentNS, v2Target), helmRelease(kagentNS, "a", values, "2.6.1"), agentObj(kagentNS, "a", "a", kagentNS, true))
	old := fakeChart{latest: "2.6.1", schema: &chart.Schema{Document: chart26Schema(), Version: "2.6.1", Source: chart.SourceRegistry}}

	res, err := c.runnerV2On(t, Options{Namespaces: []string{kagentNS}, MusterResourceIdentifier: "https://muster.example"}, old).Run(ctx)

	require.NoError(t, err)
	rels := byRelease(res.Reports[0])
	require.Equal(t, ActionFailed, rels["kagent/a"].Action)
	require.Contains(t, rels["kagent/a"].Reason, "muster")
	require.NotContains(t, c.values(t, kagentNS, "a"), "muster")
}
