package migrate

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSetMusterActorJWT(t *testing.T) {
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

			setMusterActorJWT(s.values, audience, ch)

			require.Equal(t, s.want, s.values)
			require.Equal(t, s.set, ch.Set)
		})
	}

	t.Run("Given no audience, when a release is migrated, assert that its values stay as they are", func(t *testing.T) {
		values := map[string]any{"muster": map[string]any{"url": "http://muster/mcp"}}
		ch := &ValueChanges{}

		setMusterActorJWT(values, "", ch)

		require.Equal(t, map[string]any{"muster": map[string]any{"url": "http://muster/mcp"}}, values)
		require.Empty(t, ch.Set)
	})
}

// The agent chart refuses a key it does not know: on a chart line without
// muster.actorJwt the release is reported failed and left as it is, never
// written with values its chart would refuse.
func TestMusterActorJWTOnAChartWithoutTheKeyLeavesTheRelease(t *testing.T) {
	ctx := t.Context()
	values := map[string]any{"agent": map[string]any{"name": "a"}, "modelConfig": map[string]any{"name": "default-model-config"}}
	c := newCluster(ociRepository(kagentNS, v2Target), helmRelease(kagentNS, "a", values, "2.0.0"), agentObj(kagentNS, "a", "a", kagentNS, true))

	res, err := c.runnerV2(t, Options{Namespaces: []string{kagentNS}, MusterActorJWTAudience: "https://muster.example"}, v2Latest).Run(ctx)

	require.NoError(t, err)
	rels := byRelease(res.Reports[0])
	require.Equal(t, ActionFailed, rels["kagent/a"].Action)
	require.Contains(t, rels["kagent/a"].Reason, "muster")
	require.NotContains(t, c.values(t, kagentNS, "a"), "muster")
}
