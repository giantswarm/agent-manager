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

// create_agent in mode commit rewrites the chart source's file that
// agent-manager's directory carries only while it holds that OCIRepository
// alone. Where the namespace has the chart source, a file of two YAML
// documents stays as it is, the release's file is added all the same, and
// ociRepositoryKept names the file and why: the rewrite would take the other
// object out of git, and Flux would prune it (giantswarm/agent-manager#561).
// Where the namespace has no chart source, the new release would need the
// file's, and the create is refused with a conflict that names the file.
func TestCommitCreateKeepsAChartSourceFileThatHoldsMore(t *testing.T) {
	const source = "agents/agent-manager/agent.yaml"
	const release = "agents/agent-manager/sre.yaml"
	const chartSource = "apiVersion: source.toolkit.fluxcd.io/v1\nkind: OCIRepository\nmetadata:\n  name: agent\n  namespace: kagent\n"
	const twoDocuments = chartSource + "---\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: settings\n  namespace: kagent\n"
	const configMap = "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: agent\n  namespace: kagent\n"
	for _, tc := range []struct {
		name    string
		content string
		// live: the namespace has its chart source.
		live bool
		// kept is part of ociRepositoryKept, "" when the create rewrites the
		// file.
		kept string
		// refused is part of the conflict, "" when the create opens its pull
		// request.
		refused string
	}{
		{"the chart source alone", chartSource, true, "", ""},
		{"the chart source and a second object", twoDocuments, true, "it holds 2 YAML documents", ""},
		{"no chart source in the namespace, another object in the file", configMap, false, "", "it holds v1/ConfigMap agent"},
		{"no chart source in the namespace, the chart source and a second object in the file", twoDocuments, false, "", "it holds 2 YAML documents"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, fake, ctx := gitOpsFixture(t, true)
			if !tc.live {
				require.NoError(t, f.dyn.Resource(ociGVR).Namespace("kagent").Delete(ctx, "agent", metav1.DeleteOptions{}))
			}
			require.NoError(t, fake.Commit(ctx, fleetRepo, "main", "hand-made", map[string][]byte{source: []byte(tc.content)}))

			res, err := f.svc.Create(ctx, Spec{Name: "sre", ModelConfig: "default-model-config", Toolset: []string{"preset:read-only"}, WriteOptions: WriteOptions{Mode: ModeCommit}})
			if tc.refused != "" {
				require.ErrorIs(t, err, ErrConflict)
				assert.Contains(t, err.Error(), source)
				assert.Contains(t, err.Error(), tc.refused)
				assert.Empty(t, fake.PullRequests(), "nothing is written")
				return
			}
			require.NoError(t, err)
			require.Len(t, fake.PullRequests(), 1)
			head := fake.Files(fleetRepo, fake.PullRequests()[0].Head)
			assert.Equal(t, res.Manifests.HelmRelease, string(head[release]), "the release's file is added")
			if tc.kept == "" {
				assert.Equal(t, res.Manifests.OCIRepository, string(head[source]), "the file is rewritten as the chart source")
				assert.Empty(t, res.OCIRepositoryKept)
				return
			}
			assert.Equal(t, tc.content, string(head[source]), "the file stays as it is")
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
