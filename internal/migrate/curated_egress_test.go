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

func modelConfigObj(ns, name string, spec map[string]any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": agents.KagentAPIGroup + "/v1alpha3", "kind": "ModelConfig",
		"metadata": map[string]any{"name": name, "namespace": ns}, "spec": spec,
	}}
}

func TestV4ReferencesTheCuratedPolicyOfAKeylessModel(t *testing.T) {
	const (
		target   = ">=4.0.0 <5.0.0"
		codexURL = "https://chatgpt.com/backend-api/codex"
	)
	keyless := map[string]any{"provider": "OpenAI", "openAI": map[string]any{"baseUrl": codexURL}}
	keyed := map[string]any{"provider": "OpenAI", "apiKeySecret": "own-key", "openAI": map[string]any{"baseUrl": codexURL}}
	curated := egressPolicyObj(kagentNS, "chatgpt", map[string]any{agents.CuratedLabel: "true"}, "https://chatgpt.com")

	for name, tc := range map[string]struct {
		model    map[string]any
		policy   *unstructured.Unstructured
		refs     []any
		deployed string
		want     any
		action   string
	}{
		"keyless model":                  {model: keyless, policy: curated, deployed: "2.6.1", want: []any{"chatgpt"}, action: ActionRewritten},
		"other references stay":          {model: keyless, policy: curated, refs: []any{"github"}, deployed: "2.6.1", want: []any{"github", "chatgpt"}, action: ActionRewritten},
		"already on 4.x":                 {model: keyless, policy: curated, deployed: "4.0.0", want: []any{"chatgpt"}, action: ActionRewritten},
		"already on 4.x and referencing": {model: keyless, policy: curated, refs: []any{"chatgpt"}, deployed: "4.0.0", want: []any{"chatgpt"}, action: ActionUnchanged},
		"model with a key":               {model: keyed, policy: curated, deployed: "2.6.1", action: ActionRewritten},
		"policy not curated":             {model: keyless, policy: egressPolicyObj(kagentNS, "chatgpt", nil, "https://chatgpt.com"), deployed: "2.6.1", action: ActionRewritten},
	} {
		t.Run(name, func(t *testing.T) {
			agent := map[string]any{"name": "triage"}
			if tc.refs != nil {
				agent["egressPolicyRefs"] = tc.refs
			}
			values := map[string]any{"agent": agent, "modelConfig": map[string]any{"name": "chatgpt-subscription"}}
			if tc.deployed == "4.0.0" {
				values["tools"] = []any{"server:github"}
			} else {
				values["toolset"] = []any{"server:github"}
			}
			c := newCluster(ociRepository(kagentNS, v2Range), helmRelease(kagentNS, "triage", values, tc.deployed),
				modelConfigObj(kagentNS, "chatgpt-subscription", tc.model), tc.policy)
			res, err := c.runnerV3(t, Options{Namespaces: []string{kagentNS}, TargetSemver: target}, "4.0.0").Run(t.Context())
			require.NoError(t, err)
			rel := byRelease(res.Reports[0])["kagent/triage"]
			require.Equal(t, tc.action, rel.Action, rel.Reason)
			require.Equal(t, tc.want, c.values(t, kagentNS, "triage")["agent"].(map[string]any)["egressPolicyRefs"])
			if tc.want != nil && tc.action == ActionRewritten {
				require.Contains(t, rel.Changes.Set, "agent.egressPolicyRefs+=chatgpt (ModelConfig chatgpt-subscription)")
			}
		})
	}
}

// The 3.x line keeps the ChatGPT login on the ModelConfig, so its hop reads
// no ModelConfig.
func TestV3LeavesAKeylessModelAlone(t *testing.T) {
	c := newCluster(ociRepository(kagentNS, v2Range), helmRelease(kagentNS, "triage", approvalValues(), "2.6.1"),
		modelConfigObj(kagentNS, "default-model-config", map[string]any{"provider": "OpenAI", "openAI": map[string]any{"baseUrl": "https://chatgpt.com/backend-api/codex"}}),
		egressPolicyObj(kagentNS, "chatgpt", map[string]any{agents.CuratedLabel: "true"}, "https://chatgpt.com"))
	_, err := c.runnerV3(t, Options{Namespaces: []string{kagentNS}}, v3Latest).Run(t.Context())
	require.NoError(t, err)
	require.NotContains(t, c.values(t, kagentNS, "triage")["agent"], "egressPolicyRefs")
}
