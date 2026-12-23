package agents

import (
	"context"
	"testing"

	"github.com/giantswarm/gitops-commit/forge/forgetest"

	"github.com/giantswarm/gitops-commit/forge"
	"github.com/giantswarm/gitops-commit/layout"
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

			res, err := f.svc.Delete(ctx, In(""), "gitops", false, "", WriteOptions{Mode: ModeCommit})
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

// keptChartSource is gitOpsFixture with a chart source's file that holds a
// ConfigMap after the chart source, which a create keeps; held is its
// content.
func keptChartSource(t *testing.T) (f *fixture, fake *forgetest.Remote, ctx context.Context, held []byte) {
	t.Helper()
	f, fake, ctx = gitOpsFixture(t, true)
	held = chartSourceOfTwoDocuments(fake.Files(fleetRepo, "main"))["agents/agent-manager/agent.yaml"]
	require.NoError(t, fake.Commit(ctx, fleetRepo, "main", "hand-made", map[string][]byte{"agents/agent-manager/agent.yaml": held}))
	return f, fake, ctx, held
}

// Where agent-manager's directory has no kustomization.yaml, Flux generates
// its kustomization from every file there. The kustomization.yaml that
// create_agent then adds lists the chart source's file that the create
// keeps, so Flux goes on applying the file, and the file stays as it is. So
// it does where the directory's kustomization.yaml goes while the create
// plans.
func TestCommitCreateListsTheChartSourceFileThatItKeeps(t *testing.T) {
	const source = "agents/agent-manager/agent.yaml"
	generated := map[string][]byte{"agents/kustomization.yaml": nil, "agents/agent-manager/kustomization.yaml": nil}
	for _, tc := range []struct {
		name string
		// before changes main before the create; meanwhile after the
		// create's first read of agent-manager's kustomization.yaml.
		before, meanwhile map[string][]byte
	}{
		{"no kustomization.yaml", generated, nil},
		{"a kustomization.yaml that goes while the create plans", nil, generated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, fake, ctx, held := keptChartSource(t)
			if tc.before != nil {
				require.NoError(t, fake.Commit(ctx, fleetRepo, "main", "hand-made", tc.before))
			}
			if tc.meanwhile != nil {
				forge := &fileChangingForge{Remote: fake, path: "agents/agent-manager/kustomization.yaml", change: tc.meanwhile}
				f.svc.cfg.GitHub = func(string) (GitHubRemote, error) { return forge, nil }
			}

			res, err := f.svc.Create(ctx, Spec{Name: "sre", ModelConfig: "default-model-config", Toolset: []string{"preset:read-only"}, WriteOptions: WriteOptions{Mode: ModeCommit}})
			require.NoError(t, err)
			require.Len(t, fake.PullRequests(), 1)
			head := fake.Files(fleetRepo, fake.PullRequests()[0].Head)
			assert.Equal(t, string(held), string(head[source]), "the file stays as it is")
			resources, err := layout.Resources(head["agents/agent-manager/kustomization.yaml"])
			require.NoError(t, err)
			assert.Contains(t, resources, "agent.yaml", "Flux goes on applying the file")
			assert.Contains(t, resources, "sre.yaml")
			assert.Contains(t, res.OCIRepositoryKept, source)
		})
	}
}

// fileChangingForge commits change to main once, right after the first read
// of path there: another writer between two reads of one write.
type fileChangingForge struct {
	*forgetest.Remote
	path   string
	change map[string][]byte
	done   bool
}

func (r *fileChangingForge) ReadFile(ctx context.Context, repo forge.Repository, ref, p string) ([]byte, error) {
	content, err := r.Remote.ReadFile(ctx, repo, ref, p)
	if !r.done && ref == "main" && p == r.path {
		r.done = true
		if err := r.Commit(ctx, repo, ref, "another writer", r.change); err != nil {
			return nil, err
		}
	}
	return content, err
}

// A chart source file that a create keeps, and lists with its content on
// the base, can change on the base before layout.Build reads it: the commit
// would write the older content over the newer one, so the create is
// refused, and nothing is written.
func TestCommitCreateRefusesAKeptChartSourceFileThatChangesMeanwhile(t *testing.T) {
	const source = "agents/agent-manager/agent.yaml"
	f, fake, ctx, _ := keptChartSource(t)
	// The file holds a ConfigMap too, which the caller's dry run applies.
	f.typed.Resources = append(f.typed.Resources, &metav1.APIResourceList{GroupVersion: "v1", APIResources: []metav1.APIResource{{Name: "configmaps", Kind: "ConfigMap", Namespaced: true, Verbs: metav1.Verbs{"get", "patch"}}}})
	forge := &fileChangingForge{Remote: fake, path: source, change: map[string][]byte{source: []byte(ToYAML(BuildOCIRepository("kagent", f.svc.cfg.Compose)))}}
	f.svc.cfg.GitHub = func(string) (GitHubRemote, error) { return forge, nil }

	err := createSre(t, ctx, f)
	require.ErrorIs(t, err, ErrConflict)
	assert.ErrorContains(t, err, source+" in giantswarm/fleet on main changed while agent-manager planned this write")
	assert.Empty(t, fake.PullRequests())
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

	res, err := f.svc.Delete(ctx, In(""), "agent", false, "", WriteOptions{Mode: ModeCommit})
	require.NoError(t, err)
	require.Len(t, fake.PullRequests(), 1)
	assert.NotContains(t, fake.Files(fleetRepo, fake.PullRequests()[0].Head), file, "the release's file goes")
	assert.NotContains(t, res.OCIRepositoryKept, file, "the answer names no file it removes as kept")
}
