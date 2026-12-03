package agents

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// delete_agent in mode commit removes the chart source's file with the
// release's, when no other release uses the chart source, only while the
// file holds that OCIRepository alone, in its namespace or with none. A file
// of two YAML documents, or of another object, stays as it is, and so does
// the chart source of which git has no file: the release's file goes all the
// same, and ociRepositoryKept names the file and why. Removing such a file
// would take its other object out of git, and Flux would prune it
// (giantswarm/agent-manager#553).
func TestCommitDeleteKeepsAChartSourceFileThatHoldsMore(t *testing.T) {
	const source = "agents/agent-manager/agent.yaml"
	const release = "agents/agent-manager/gitops.yaml"
	const chartSource = "apiVersion: source.toolkit.fluxcd.io/v1\nkind: OCIRepository\nmetadata:\n  name: agent\n"
	for _, tc := range []struct {
		name string
		// content is the chart source's file in git, nil for none.
		content []byte
		// kept is part of ociRepositoryKept, "" when the file goes.
		kept string
	}{
		{"the chart source alone", []byte(chartSource + "  namespace: kagent\n"), ""},
		{"the chart source with no namespace", []byte(chartSource), ""},
		{"the chart source and a second object", []byte(chartSource + "  namespace: kagent\n---\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: settings\n  namespace: kagent\n"), "it holds 2 YAML documents"},
		{"another kind", []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: agent\n  namespace: kagent\n"), "it holds v1/ConfigMap agent"},
		{"another name", []byte("apiVersion: source.toolkit.fluxcd.io/v1\nkind: OCIRepository\nmetadata:\n  name: other\n  namespace: kagent\n"), "it holds source.toolkit.fluxcd.io/v1/OCIRepository other"},
		{"another namespace", []byte(chartSource + "  namespace: default\n"), "it holds OCIRepository default/agent, of another namespace"},
		{"no file", nil, "agent-manager's directory has no file of it"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, fake, ctx := gitOpsFixture(t, true)
			// gitops is then the last release of the chart source.
			require.NoError(t, f.dyn.Resource(hrGVR).Namespace("kagent").Delete(ctx, "verifier", metav1.DeleteOptions{}))
			files := map[string][]byte{source: tc.content}
			if tc.content == nil {
				files["agents/agent-manager/kustomization.yaml"] = []byte("resources:\n  - gitops.yaml\n")
			}
			require.NoError(t, fake.Commit(ctx, fleetRepo, "main", "hand-made", files))

			res, err := f.svc.Delete(ctx, In(""), "gitops", false, WriteOptions{Mode: ModeCommit})
			require.NoError(t, err)
			require.Len(t, fake.PullRequests(), 1)
			head := fake.Files(fleetRepo, fake.PullRequests()[0].Head)
			assert.NotContains(t, head, release, "the release's file goes")
			if tc.kept == "" {
				assert.NotContains(t, head, source, "the chart source's file goes with it")
				assert.Empty(t, res.OCIRepositoryKept)
				return
			}
			assert.Equal(t, string(tc.content), string(head[source]), "the file stays as it is")
			assert.Contains(t, res.OCIRepositoryKept, source)
			assert.Contains(t, res.OCIRepositoryKept, tc.kept)
		})
	}
}

// An agent named like the chart source has the chart source's path as its
// release's file: delete_agent removes that file as the release's, and the
// answer names no file it removes as kept.
func TestCommitDeleteOfAnAgentNamedLikeTheChartSource(t *testing.T) {
	const file = "agents/agent-manager/agent.yaml"
	f, fake, ctx := gitOpsFixture(t, true)
	// The release agent is then the last one of the chart source agent.
	for _, name := range []string{"verifier", "gitops"} {
		require.NoError(t, f.dyn.Resource(hrGVR).Namespace("kagent").Delete(ctx, name, metav1.DeleteOptions{}))
	}
	values := map[string]any{"agent": map[string]any{"name": "agent"}, "modelConfig": map[string]any{"name": "default-model-config"}, ToolsetValuesKey: []any{"preset:read-only"}}
	mustCreate(t, f, hrGVR, helmRelease("kagent", "agent", values, true, map[string]any{KustomizationNameLabel: "agents", KustomizationNamespaceLabel: "flux-system"}))
	listIn(t, f, "flux-system", "agents", releaseID("kagent", "agent"))
	require.NoError(t, fake.Commit(ctx, fleetRepo, "main", "hand-made", map[string][]byte{
		"agents/agent-manager/kustomization.yaml": []byte("resources:\n  - agent.yaml\n"),
		"agents/agent-manager/gitops.yaml":        nil,
		file:                                      []byte(ToYAML(BuildHelmRelease("agent", "kagent", values, f.svc.cfg.Compose))),
	}))

	res, err := f.svc.Delete(ctx, In(""), "agent", false, WriteOptions{Mode: ModeCommit})
	require.NoError(t, err)
	require.Len(t, fake.PullRequests(), 1)
	assert.NotContains(t, fake.Files(fleetRepo, fake.PullRequests()[0].Head), file, "the release's file goes")
	assert.NotContains(t, res.OCIRepositoryKept, file, "the answer names no file it removes as kept")
}
