package migrate

import (
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/giantswarm/agent-manager/internal/agents"
)

// egressPolicyObj is an EgressPolicy of ns over origins, labelled with
// labels (agents.CuratedLabel, agents.OperatorObjectLabel or none).
func egressPolicyObj(ns, name string, labels map[string]any, origins ...string) *unstructured.Unstructured {
	dests := make([]any, 0, len(origins))
	for _, o := range origins {
		dests = append(dests, map[string]any{"origin": o})
	}
	meta := map[string]any{"name": name, "namespace": ns}
	if labels != nil {
		meta["labels"] = labels
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": agents.KagentAPIGroup + "/v1alpha3", "kind": "EgressPolicy",
		"metadata": meta,
		"spec":     map[string]any{"destinations": dests},
	}}
}

// On the 2.x -> 3.x hop a release whose agent reached a forge host by a raw
// origin is rewritten to reference the namespace's curated policy for it:
// the platform's own (curated label) or agent-platform-operator's copy. A
// policy the platform does not curate is never picked.
func TestV3ReferencesTheCuratedPolicyOfAForgeOrigin(t *testing.T) {
	ctx := t.Context()
	values := narrowRewritten()
	values["agent"].(map[string]any)["egress"] = []any{"https://github.com", "https://gitlab.example.com", "https://pypi.org"}
	c := newCluster(
		ociRepository(kagentNS, v2Range),
		helmRelease(kagentNS, "plain", values, "2.6.1"), agentObj(kagentNS, "narrow", "plain", kagentNS, true),
		egressPolicyObj(kagentNS, "github", map[string]any{agents.OperatorObjectLabel: "curated"}, "https://github.com", "https://api.github.com"),
		egressPolicyObj(kagentNS, "gitlab-own", nil, "https://gitlab.example.com"),
	)

	res, err := c.runnerV3(t, Options{Namespaces: []string{kagentNS}}, v3Latest).Run(ctx)
	require.NoError(t, err)
	plain := byRelease(res.Reports[0])["kagent/plain"]
	require.Equal(t, ActionRewritten, plain.Action, plain.Reason)
	require.Equal(t, []string{"agent.egressPolicyRefs+=github (curated)"}, plain.Changes.Set)
	agent := c.values(t, kagentNS, "plain")["agent"].(map[string]any)
	require.Equal(t, []any{"https://gitlab.example.com", "https://pypi.org"}, agent["egress"])
	require.Equal(t, []any{"github"}, agent["egressPolicyRefs"])
}
