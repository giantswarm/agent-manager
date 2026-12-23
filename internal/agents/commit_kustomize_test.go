package agents

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// kustomizeBuild builds dir of files with the kustomize CLI, as Flux's
// kustomize-controller builds the path of a Kustomization, and returns what
// it printed, with the temporary directory that holds the files named
// "<root>". It skips t where kustomize is not on PATH.
func kustomizeBuild(t *testing.T, files map[string][]byte, dir string) (string, error) {
	t.Helper()
	bin, err := exec.LookPath("kustomize")
	if err != nil {
		t.Skip("kustomize is not on PATH")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	for p, content := range files {
		full := filepath.Join(root, filepath.FromSlash(p))
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o750))
		require.NoError(t, os.WriteFile(full, content, 0o600))
	}
	out, err := exec.CommandContext(t.Context(), bin, "build", filepath.Join(root, dir)).CombinedOutput() //nolint:gosec // the kustomize CLI on the test's own files
	return strings.ReplaceAll(string(out), root, "<root>"), err
}

// A delete that removes the last file of agent-manager's directory is
// planned again at the commit that it goes on, so the target path's
// kustomization.yaml of that commit loses the directory's entry and an
// agent-manager kustomization.yaml that only that commit has goes with the
// directory (giantswarm/agent-manager#582, giantswarm/agent-manager#584 item
// 2): the base's target path has no kustomization.yaml, or one that does
// not list the directory, and the branch that the delete commits to, an open
// pull request's head or a branch cut after the base changed, lists it.
// Flux then builds the target path's other objects and nothing of the
// directory.
func TestAgentDeleteThatRemovesTheDirectoryPlansAtTheBranchItCommitsTo(t *testing.T) {
	apps := []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: apps\n  namespace: kagent\n")
	listsBoth := []byte("resources:\n  - apps.yaml\n  - agent-manager\n")
	// Neither the base's target path nor its agent-manager directory has a
	// kustomization.yaml; the branch adds both, and agent-manager's lists the
	// directory's files.
	withoutKustomizations := map[string][]byte{"agents/apps.yaml": apps, "agents/kustomization.yaml": nil, "agents/agent-manager/kustomization.yaml": nil}
	listsFiles := map[string][]byte{"agents/kustomization.yaml": listsBoth, "agents/agent-manager/kustomization.yaml": []byte("resources:\n  - agent.yaml\n  - gitops.yaml\n")}
	object := commitBranch("delete", "kagent", "gitops")
	for _, tc := range []struct {
		name string
		// base changes main before the delete; branch is the change, after
		// it, of the branch that the delete commits to: the open pull
		// request's head, or main before the delete cuts its head (cut).
		base, branch map[string][]byte
		cut          bool
	}{
		{"an open pull request's head, where the base's kustomization.yaml does not list the directory", map[string][]byte{"agents/apps.yaml": apps, "agents/kustomization.yaml": []byte("resources:\n  - apps.yaml\n")}, map[string][]byte{"agents/kustomization.yaml": listsBoth}, false},
		{"an open pull request's head, where the base has no kustomization.yaml", map[string][]byte{"agents/apps.yaml": apps, "agents/kustomization.yaml": nil}, map[string][]byte{"agents/kustomization.yaml": listsBoth}, false},
		{"a branch cut after the base gained a kustomization.yaml that lists the directory", map[string][]byte{"agents/apps.yaml": apps, "agents/kustomization.yaml": nil}, map[string][]byte{"agents/kustomization.yaml": listsBoth}, true},
		{"an open pull request's head whose agent-manager kustomization.yaml lists the files that the delete removes", withoutKustomizations, listsFiles, false},
		{"a branch cut after the base gained an agent-manager kustomization.yaml that lists the files that the delete removes", withoutKustomizations, listsFiles, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, fake, ctx := gitOpsFixture(t, true)
			require.NoError(t, fake.Commit(ctx, fleetRepo, "main", "base", tc.base))
			require.NoError(t, f.dyn.Resource(hrGVR).Namespace("kagent").Delete(ctx, "verifier", metav1.DeleteOptions{}))
			_, err := f.svc.Delete(ctx, In(""), "gitops", false, "", WriteOptions{Mode: ModeCommit, DryRun: true})
			require.NoError(t, err, "a dry run reads the base alone, which fits the delete")

			forge := &baseMovingForge{Remote: fake, object: object, change: func(map[string][]byte) map[string][]byte { return tc.branch }}
			if tc.cut {
				f.svc.cfg.GitHub = func(string) (GitHubRemote, error) { return forge, nil }
			} else {
				pullRequestWith(t, fake, Head(object), tc.branch)
			}

			res, err := f.svc.Delete(ctx, In(""), "gitops", false, "", WriteOptions{Mode: ModeCommit})
			require.NoError(t, err)
			prs := fake.PullRequests()
			require.Len(t, prs, 1)
			assert.Equal(t, prs[0].URL, res.Commit.PullRequest)
			head := fake.Files(fleetRepo, prs[0].Head)
			assert.NotContains(t, head, "agents/agent-manager/gitops.yaml", "the release's file goes")
			assert.NotContains(t, head, "agents/agent-manager/kustomization.yaml", "the directory goes with its last file")

			t.Run("Flux's build of the target path", func(t *testing.T) {
				out, err := kustomizeBuild(t, head, "agents")
				require.NoError(t, err, out)
				assert.Contains(t, out, "name: apps", "the target path's other objects are built")
				assert.NotContains(t, out, "name: gitops", "nothing of agent-manager's directory is built")
			})
		})
	}
}

// A write goes on wherever Kustomize reads the target path's kustomization
// files otherwise than their first resources key, and Flux builds the
// target path after the merge (giantswarm/agent-manager#582,
// giantswarm/agent-manager#584 items 1, 3 and 4): gitops-commit's
// layout.Build reads the last resources key and the bases, edits the last
// key, takes the directory's entry out of both lists with the directory's
// last file, and edits a kustomization.yml as it does a kustomization.yaml.
// keeps says whether agent-manager's directory keeps a file after the write.
func TestAgentWriteWhereKustomizeReadsTheTargetPathBuilds(t *testing.T) {
	apps := []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: apps\n  namespace: kagent\n")
	update := func(ctx context.Context, f *fixture) error {
		_, err := f.svc.Update(ctx, Update{Name: "gitops", Description: str("reviews"), WriteOptions: WriteOptions{Mode: ModeCommit}})
		return err
	}
	create := func(ctx context.Context, f *fixture) error {
		_, err := f.svc.Create(ctx, Spec{Name: "sre", ModelConfig: "default-model-config", Toolset: []string{"preset:read-only"}, WriteOptions: WriteOptions{Mode: ModeCommit}})
		return err
	}
	deleteLast := func(ctx context.Context, f *fixture) error {
		if err := f.dyn.Resource(hrGVR).Namespace("kagent").Delete(ctx, "verifier", metav1.DeleteOptions{}); err != nil {
			return err
		}
		_, err := f.svc.Delete(ctx, In(""), "gitops", false, "", WriteOptions{Mode: ModeCommit})
		return err
	}
	kustomization := func(content string) map[string][]byte {
		return map[string][]byte{"agents/apps.yaml": apps, "agents/kustomization.yaml": []byte(content)}
	}
	for _, tc := range []struct {
		name string
		// base changes main: a path and its content, nil to remove it.
		base  map[string][]byte
		write func(ctx context.Context, f *fixture) error
		keeps bool
	}{
		{"an update, where the last resources key does not list the directory", kustomization("resources:\n  - agent-manager\nresources:\n  - apps.yaml\n"), update, true},
		{"a delete of the last agent, where the last resources key lists the directory", kustomization("resources:\n  - apps.yaml\nresources:\n  - apps.yaml\n  - agent-manager\n"), deleteLast, false},
		{"a delete of the last agent, where the bases list the directory", kustomization("resources:\n  - apps.yaml\nbases:\n  - agent-manager\n"), deleteLast, false},
		{"a delete of the last agent, where both resources keys list the directory", kustomization("resources:\n  - agent-manager\nresources:\n  - apps.yaml\n  - agent-manager\n"), deleteLast, false},
		{"the first create of the path, where neither resources key lists the directory", map[string][]byte{
			"agents/apps.yaml":                        apps,
			"agents/kustomization.yaml":               []byte("resources:\n  - other.yaml\nresources:\n  - apps.yaml\n"),
			"agents/agent-manager/kustomization.yaml": nil, "agents/agent-manager/agent.yaml": nil, "agents/agent-manager/gitops.yaml": nil,
		}, create, true},
		{"a delete of the last agent, where a kustomization.yml lists the directory and agent-manager's directory has no kustomization.yaml", map[string][]byte{
			"agents/apps.yaml": apps, "agents/kustomization.yaml": nil, "agents/kustomization.yml": []byte("resources:\n  - apps.yaml\n  - agent-manager\n"), "agents/agent-manager/kustomization.yaml": nil,
		}, deleteLast, false},
		{"an update, where the bases list the directory", kustomization("resources:\n  - apps.yaml\nbases:\n  - agent-manager\n"), update, true},
		{"a create, where the bases list the directory", kustomization("resources:\n  - apps.yaml\nbases:\n  - agent-manager\n"), create, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, fake, ctx := gitOpsFixture(t, true)
			require.NoError(t, fake.Commit(ctx, fleetRepo, "main", "base", tc.base))

			require.NoError(t, tc.write(ctx, f))
			prs := fake.PullRequests()
			require.Len(t, prs, 1)
			head := fake.Files(fleetRepo, prs[0].Head)

			out, err := kustomizeBuild(t, head, "agents")
			require.NoError(t, err, out)
			assert.Contains(t, out, "name: apps", "the target path's other objects are built")
			if tc.keeps {
				assert.Contains(t, out, "kind: HelmRelease", "agent-manager's directory is built")
				return
			}
			assert.NotContains(t, out, "kind: HelmRelease", "nothing of agent-manager's directory is left")
		})
	}
}

// A write that keeps the directory's files goes on where the target path's
// kustomization.yaml lists the directory once, beside another resource and
// in a form that both agent-manager's plan and Kustomize read
// (giantswarm/agent-manager#584 item 4): the plan leaves the file as it is,
// and Flux builds the target path.
func TestAgentWriteGoesOnWhereTheTargetPathListsTheDirectoryOnce(t *testing.T) {
	f, fake, ctx := gitOpsFixture(t, true)
	apps := []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: apps\n  namespace: kagent\n")
	listsOnce := []byte("resources:\n  - apps.yaml\n  - ./agent-manager/\n")
	require.NoError(t, fake.Commit(ctx, fleetRepo, "main", "base", map[string][]byte{"agents/apps.yaml": apps, "agents/kustomization.yaml": listsOnce}))

	res, err := updateGitops(t, f, ctx, "reviews")
	require.NoError(t, err)
	require.Len(t, fake.PullRequests(), 1)
	assert.Equal(t, fake.PullRequests()[0].URL, res.Commit.PullRequest)
	head := fake.Files(fleetRepo, fake.PullRequests()[0].Head)
	assert.Contains(t, string(head["agents/agent-manager/gitops.yaml"]), "description: reviews")
	assert.Equal(t, string(listsOnce), string(head["agents/kustomization.yaml"]), "the target path's kustomization.yaml stays as it is")

	t.Run("Flux's build of the target path", func(t *testing.T) {
		out, err := kustomizeBuild(t, head, "agents")
		require.NoError(t, err, out)
		assert.Contains(t, out, "name: apps")
	})
}
