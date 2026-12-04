package agents

import (
	"context"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/giantswarm/gitops-commit/layout"
	"github.com/giantswarm/gitops-commit/provenance"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"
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

// withChange is files with change applied: a path and its content, nil to
// remove it.
func withChange(files, change map[string][]byte) map[string][]byte {
	out := maps.Clone(files)
	for p, content := range change {
		if content == nil {
			delete(out, p)
			continue
		}
		out[p] = content
	}
	return out
}

// plannedChange is the change of res, the files of a dry run: a path and
// the content the commit writes, nil where it removes the file.
func plannedChange(res *CommitResult) map[string][]byte {
	change := map[string][]byte{}
	for _, f := range res.Files {
		switch layout.Action(f.Action) {
		case layout.Remove:
			change[f.Path] = nil
		case layout.Add, layout.Update:
			change[f.Path] = []byte(f.Content)
		}
	}
	return change
}

// A delete that removes the last file of agent-manager's directory, where
// the target path's kustomization.yaml on the branch that the delete commits
// to lists the directory and the delete leaves that file as it is, is
// refused, and nothing is committed (giantswarm/agent-manager#582). The
// base's target path has no kustomization.yaml, or one that does not list
// the directory, so the plan takes no entry out. After the merge Kustomize
// would fail on the directory that is gone, and Flux would apply nothing of
// the target path, not only the agent: the branch builds its other objects,
// and the branch with the delete's planned files does not build. On an open
// pull request's head the conflict names the head; on a branch cut after the
// base changed it asks to call again, and the next plan takes the entry out.
// The same holds where the branch keeps an agent-manager kustomization.yaml
// that the base lacks and that lists the files that the delete removes
// (giantswarm/agent-manager#584 item 2): the directory stays, and Kustomize
// fails on the files that are gone.
func TestAgentDeleteThatRemovesTheDirectoryChecksTheBranchsKustomization(t *testing.T) {
	apps := []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: apps\n  namespace: kagent\n")
	listsBoth := []byte("resources:\n  - apps.yaml\n  - agent-manager\n")
	onHead := func(head string) string {
		return "conflict: the target path agents in giantswarm/fleet has a kustomization.yaml that lists agent-manager's directory agents/agent-manager on " + head + ", the head of the open pull request that this write adds to, and the write, planned against the base branch main, leaves that kustomization.yaml as it is and removes agent-manager's directory, which it lists, so Flux would fail on a path that does not exist. Take agent-manager out of it, or make the two branches agree, then call again; nothing was written"
	}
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
		refused      func(head string) string
	}{
		{"an open pull request's head, where the base's kustomization.yaml does not list the directory", map[string][]byte{"agents/apps.yaml": apps, "agents/kustomization.yaml": []byte("resources:\n  - apps.yaml\n")}, map[string][]byte{"agents/kustomization.yaml": listsBoth}, false, onHead},
		{"an open pull request's head, where the base has no kustomization.yaml", map[string][]byte{"agents/apps.yaml": apps, "agents/kustomization.yaml": nil}, map[string][]byte{"agents/kustomization.yaml": listsBoth}, false, onHead},
		{"a branch cut after the base gained a kustomization.yaml that lists the directory", map[string][]byte{"agents/apps.yaml": apps, "agents/kustomization.yaml": nil}, map[string][]byte{"agents/kustomization.yaml": listsBoth}, true, func(string) string {
			return "conflict: the target path agents in giantswarm/fleet has a kustomization.yaml that lists agent-manager's directory agents/agent-manager on main now, and this write, planned before that, would leave that kustomization.yaml as it is and remove agent-manager's directory, which it lists, so Flux would fail on a path that does not exist. Call again; nothing was written"
		}},
		{"an open pull request's head whose agent-manager kustomization.yaml lists the files that the delete removes", withoutKustomizations, listsFiles, false, func(head string) string {
			return "conflict: agent-manager's directory agents/agent-manager in giantswarm/fleet has a kustomization.yaml that lists agent.yaml, gitops.yaml on " + head + ", the head of the open pull request that this write adds to, and the write, planned against the base branch main, removes them and leaves that kustomization.yaml as it is, so Flux would fail on files that do not exist when it builds the directory. Take them out of it, or make the two branches agree, then call again; nothing was written"
		}},
		{"a branch cut after the base gained an agent-manager kustomization.yaml that lists the files that the delete removes", withoutKustomizations, listsFiles, true, func(string) string {
			return "conflict: agent-manager's directory agents/agent-manager in giantswarm/fleet has a kustomization.yaml that lists agent.yaml, gitops.yaml on main now, and this write, planned before that, would remove them and leave that kustomization.yaml as it is, so Flux would fail on files that do not exist when it builds the directory. Call again; nothing was written"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, fake, ctx := gitOpsFixture(t, true)
			require.NoError(t, fake.Commit(ctx, fleetRepo, "main", "base", tc.base))
			require.NoError(t, f.dyn.Resource(hrGVR).Namespace("kagent").Delete(ctx, "verifier", metav1.DeleteOptions{}))
			dry, err := f.svc.Delete(ctx, In(""), "gitops", false, WriteOptions{Mode: ModeCommit, DryRun: true})
			require.NoError(t, err, "a dry run reads the base alone, which fits the delete")
			branch := withChange(fake.Files(fleetRepo, "main"), tc.branch)

			t.Run("Flux's build of the target path", func(t *testing.T) {
				out, err := kustomizeBuild(t, branch, "agents")
				require.NoError(t, err, out)
				assert.Contains(t, out, "name: apps", "the branch builds the target path's other objects")
				out, err = kustomizeBuild(t, withChange(branch, plannedChange(dry.Commit)), "agents")
				require.Error(t, err, "the branch with the delete's planned files does not build:\n%s", out)
				assert.Contains(t, out, "agent-manager")
				assert.NotContains(t, out, "name: apps", "nothing of the target path is built")
				t.Logf("kustomize build of the branch with the delete's planned files:\n%s", out)
			})

			forge := &baseMovingForge{Fake: fake, object: object, change: func(map[string][]byte) map[string][]byte { return tc.branch }}
			head, before, prs := "", "", 0
			if tc.cut {
				f.svc.cfg.GitHub = func(string) (GitHubRemote, error) { return forge, nil }
			} else {
				head, prs = pullRequestWith(t, fake, Head(object), tc.branch).Head, 1
				before, err = fake.Head(ctx, fleetRepo, head)
				require.NoError(t, err)
			}

			_, err = f.svc.Delete(ctx, In(""), "gitops", false, WriteOptions{Mode: ModeCommit})
			require.ErrorIs(t, err, ErrConflict)
			assert.Equal(t, tc.refused(head), err.Error())
			if tc.cut {
				require.NotEmpty(t, forge.cut)
				head = forge.cut
				before, err = fake.Head(ctx, fleetRepo, "main")
				require.NoError(t, err)
			}
			after, err := fake.Head(ctx, fleetRepo, head)
			require.NoError(t, err)
			assert.Equal(t, before, after, "nothing is committed on the branch")
			assert.Len(t, fake.PullRequests(), prs, "no pull request opens")
		})
	}
}

// A write whose plan leaves the target path's kustomization.yaml on the base
// as it is, where Kustomize reads that file otherwise than agent-manager's
// plan, is refused on the base, also on a dry run, and nothing is written
// (giantswarm/agent-manager#582). agent-manager's plan reads the first of
// two resources keys, and Kustomize the last: an update, which keeps the
// directory, of a base whose first key lists agent-manager's directory and
// whose last does not would not be applied. A delete of the directory's last
// agent, where Kustomize reads an entry that the plan does not take out (in
// a later resources key, or in the bases), would remove a directory that the
// file lists. The answer names the file and what to change in it, not "call
// again": the base did not change, and a call again would plan the same
// write. So is a write whose plan writes that kustomization.yaml, which it
// edits in the first resources key alone (giantswarm/agent-manager#584 item
// 1): a delete of the last agent, where both keys list the directory, would
// leave it listed in the last; the first create of the path, where neither
// key lists it, would list it only in the first. So is a delete of the last
// agent where a kustomization.yml lists the directory and agent-manager's
// directory has no kustomization.yaml that the delete could keep (item 3).
// So is a write that keeps the directory's files where the kustomization.yaml
// that it leaves lists the directory more than once as Kustomize reads it
// (item 4): a create or an update where the bases list the directory, to
// whose resources the plan adds it, and an update where the resources list it
// twice already. Kustomize refuses to add the directory's objects twice.
func TestAgentWriteChecksTheBasesKustomizationAsKustomizeReadsIt(t *testing.T) {
	keeps := "conflict: agents/kustomization.yaml in giantswarm/fleet on main does not list agent-manager's directory agents/agent-manager as Kustomize reads it, and this write would leave that file as it is, so Flux would not apply the directory: agent-manager reads only the first resources key, and Kustomize reads the last. Keep one resources key that lists agent-manager, then call again; nothing was written"
	removes := "conflict: agents/kustomization.yaml in giantswarm/fleet on main lists agent-manager's directory agents/agent-manager as Kustomize reads it, and this write would leave that file as it is and remove agent-manager's directory, which it lists, so Flux would fail on a path that does not exist: agent-manager takes the directory out only of the first resources key, as agent-manager or ./agent-manager/, and Kustomize also reads a later resources key, the bases and other forms of the entry. Take agent-manager out of agents/kustomization.yaml, then call again; nothing was written"
	keepsWritten := "conflict: agents/kustomization.yaml in giantswarm/fleet on main does not list agent-manager's directory agents/agent-manager as Kustomize reads it, and this write would change only that file's first resources key, so Flux would not apply the directory: agent-manager reads only the first resources key, and Kustomize reads the last. Keep one resources key, then call again: agent-manager then lists its directory there; nothing was written"
	removesWritten := "conflict: agents/kustomization.yaml in giantswarm/fleet on main lists agent-manager's directory agents/agent-manager as Kustomize reads it, and this write would change only that file's first resources key and remove agent-manager's directory, which it lists, so Flux would fail on a path that does not exist: agent-manager takes the directory out only of the first resources key, as agent-manager or ./agent-manager/, and Kustomize also reads a later resources key, the bases and other forms of the entry. Take agent-manager out of agents/kustomization.yaml, then call again; nothing was written"
	noOwnKustomization := "conflict: agents/kustomization.yml in giantswarm/fleet on main lists agent-manager's directory agents/agent-manager, which has no kustomization.yaml, and this write removes files of that directory: agent-manager keeps the directory after its last file only with an empty kustomization.yaml, and Kustomize builds a directory that a kustomization file lists only from the directory's own kustomization file. Add a kustomization.yaml to agents/agent-manager that lists its files, then call again; nothing was written"
	listedOnce := ". Kustomize refuses to add the directory's objects twice and builds nothing of the target path, so Flux would apply nothing of it. List agent-manager once in agents/kustomization.yaml, under resources as agent-manager or ./agent-manager/, and take out every other entry of it, in the bases too, then call again; nothing was written"
	twice := "conflict: agents/kustomization.yaml in giantswarm/fleet on main lists agent-manager's directory agents/agent-manager more than once as Kustomize reads it, and this write would leave that file as it is" + listedOnce
	twiceWritten := "conflict: agents/kustomization.yaml in giantswarm/fleet on main lists agent-manager's directory agents/agent-manager in a key or a form that agent-manager does not read, and this write would add agent-manager to that file's first resources key: agent-manager reads only that key and an entry agent-manager or ./agent-manager/, and Kustomize also reads a later resources key, the bases and other forms of the entry" + listedOnce
	update := func(ctx context.Context, f *fixture, w WriteOptions) error {
		_, err := f.svc.Update(ctx, Update{Name: "gitops", Description: str("reviews"), WriteOptions: w})
		return err
	}
	create := func(ctx context.Context, f *fixture, w WriteOptions) error {
		_, err := f.svc.Create(ctx, Spec{Name: "sre", ModelConfig: "default-model-config", Toolset: []string{"preset:read-only"}, WriteOptions: w})
		return err
	}
	deleteLast := func(ctx context.Context, f *fixture, w WriteOptions) error {
		if err := f.dyn.Resource(hrGVR).Namespace("kagent").Delete(ctx, "verifier", metav1.DeleteOptions{}); err != nil {
			return err
		}
		_, err := f.svc.Delete(ctx, In(""), "gitops", false, w)
		return err
	}
	kustomization := func(content string) map[string][]byte {
		return map[string][]byte{"agents/kustomization.yaml": []byte(content)}
	}
	for _, tc := range []struct {
		name string
		// base changes main: a path and its content, nil to remove it.
		base    map[string][]byte
		write   func(ctx context.Context, f *fixture, w WriteOptions) error
		refused string
	}{
		{"an update, where the last resources key does not list the directory", kustomization("resources:\n  - agent-manager\nresources:\n  - apps.yaml\n"), update, keeps},
		{"a delete of the last agent, where the last resources key lists the directory", kustomization("resources:\n  - apps.yaml\nresources:\n  - agent-manager\n"), deleteLast, removes},
		{"a delete of the last agent, where the bases list the directory", kustomization("bases:\n  - agent-manager\n"), deleteLast, removes},
		{"a delete of the last agent, where both resources keys list the directory", kustomization("resources:\n  - agent-manager\nresources:\n  - apps.yaml\n  - agent-manager\n"), deleteLast, removesWritten},
		{"the first create of the path, where neither resources key lists the directory", map[string][]byte{
			"agents/kustomization.yaml":               []byte("resources:\n  - apps.yaml\nresources:\n  - other.yaml\n"),
			"agents/agent-manager/kustomization.yaml": nil, "agents/agent-manager/agent.yaml": nil, "agents/agent-manager/gitops.yaml": nil,
		}, create, keepsWritten},
		{"a delete of the last agent, where a kustomization.yml lists the directory and agent-manager's directory has no kustomization.yaml", map[string][]byte{
			"agents/kustomization.yaml": nil, "agents/kustomization.yml": listsAgentManager, "agents/agent-manager/kustomization.yaml": nil,
		}, deleteLast, noOwnKustomization},
		{"an update, where the bases list the directory", kustomization("bases:\n  - agent-manager\n"), update, twiceWritten},
		{"a create, where the bases list the directory", kustomization("bases:\n  - agent-manager\n"), create, twiceWritten},
		{"an update, where the resources list the directory twice, as agent-manager and ./agent-manager/", kustomization("resources:\n  - agent-manager\n  - ./agent-manager/\n"), update, twice},
	} {
		for _, dryRun := range []bool{true, false} {
			run := "a write"
			if dryRun {
				run = "a dry run"
			}
			t.Run(tc.name+"/"+run, func(t *testing.T) {
				f, fake, ctx := gitOpsFixture(t, true)
				require.NoError(t, fake.Commit(ctx, fleetRepo, "main", "base", tc.base))

				err := tc.write(ctx, f, WriteOptions{Mode: ModeCommit, DryRun: dryRun})
				require.ErrorIs(t, err, ErrConflict)
				assert.Equal(t, tc.refused, err.Error())
				assert.Empty(t, fake.PullRequests(), "no pull request opens")
			})
		}
	}
}

// The plan that TestAgentWriteChecksTheBasesKustomizationAsKustomizeReadsIt
// refuses for a delete of the directory's last agent where both resources
// keys of the target path's kustomization.yaml list the directory
// (giantswarm/agent-manager#584 item 1, state (a)) does not build:
// gitops-commit's layout.Build, as agent-manager pins it, takes the entry out
// of the first key alone, Kustomize reads the last, and the merged tree lists
// a directory that is gone. Flux would then apply and prune nothing of the
// target path, the agent's release included. The base builds.
func TestAgentDeletePlanOfTwoResourcesKeysDoesNotBuild(t *testing.T) {
	_, fake, ctx := gitOpsFixture(t, true)
	apps := []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: apps\n  namespace: kagent\n")
	require.NoError(t, fake.Commit(ctx, fleetRepo, "main", "base", map[string][]byte{
		"agents/apps.yaml":          apps,
		"agents/kustomization.yaml": []byte("resources:\n  - agent-manager\nresources:\n  - apps.yaml\n  - agent-manager\n"),
	}))
	base := fake.Files(fleetRepo, "main")
	dir := layout.Directory{Location: provenance.Location{Repository: fleetRepo, Branch: "main", Directory: "agents"}, Name: CommitDirectory}
	plan, err := layout.Build(ctx, fake, dir, nil, []string{"agents/agent-manager/agent.yaml", "agents/agent-manager/gitops.yaml"})
	require.NoError(t, err)
	change := plan.Change().Files
	require.Contains(t, change, "agents/kustomization.yaml", "the plan writes the target path's kustomization.yaml")

	out, err := kustomizeBuild(t, base, "agents")
	require.NoError(t, err, out)
	assert.Contains(t, out, "name: apps", "the base builds the target path")
	out, err = kustomizeBuild(t, withChange(base, change), "agents")
	require.Error(t, err, "the base with the delete's planned files does not build:\n%s", out)
	assert.Contains(t, out, "agent-manager")
	assert.NotContains(t, out, "name: apps", "nothing of the target path is built")
	t.Logf("kustomize build of the base with the delete's planned files:\n%s", out)
}

// The plan that TestAgentWriteChecksTheBasesKustomizationAsKustomizeReadsIt
// refuses for a write that keeps the directory's files, where the target
// path's kustomization.yaml lists the directory in its bases
// (giantswarm/agent-manager#584 item 4), does not build: gitops-commit's
// layout.Build, as agent-manager pins it, reads only the resources key, does
// not find the entry there, and adds agent-manager to it, so the file lists
// the directory twice. Kustomize then refuses to add the directory's objects
// twice, and Flux would apply nothing of the target path. The base builds.
// Once gitops-commit counts a bases entry, the plan leaves the file, this
// test fails, and the refusal can go.
func TestAgentWritePlanOfABasesEntryDoesNotBuild(t *testing.T) {
	_, fake, ctx := gitOpsFixture(t, true)
	apps := []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: apps\n  namespace: kagent\n")
	require.NoError(t, fake.Commit(ctx, fleetRepo, "main", "base", map[string][]byte{
		"agents/apps.yaml":          apps,
		"agents/kustomization.yaml": []byte("resources:\n  - apps.yaml\nbases:\n  - agent-manager\n"),
	}))
	base := fake.Files(fleetRepo, "main")
	dir := layout.Directory{Location: provenance.Location{Repository: fleetRepo, Branch: "main", Directory: "agents"}, Name: CommitDirectory}
	release := "agents/agent-manager/gitops.yaml"
	plan, err := layout.Build(ctx, fake, dir, map[string][]byte{release: base[release]}, nil)
	require.NoError(t, err)
	change := plan.Change().Files
	require.Contains(t, change, "agents/kustomization.yaml", "the plan writes the target path's kustomization.yaml")
	var planned struct {
		Resources []string `json:"resources"`
		Bases     []string `json:"bases"`
	}
	require.NoError(t, yaml.Unmarshal(change["agents/kustomization.yaml"], &planned))
	assert.Equal(t, []string{"apps.yaml", "agent-manager"}, planned.Resources, "the plan adds the directory to the resources")
	assert.Equal(t, []string{"agent-manager"}, planned.Bases, "and leaves it in the bases")

	t.Run("Flux's build of the target path", func(t *testing.T) {
		out, err := kustomizeBuild(t, base, "agents")
		require.NoError(t, err, out)
		assert.Contains(t, out, "name: apps", "the base builds the target path")
		out, err = kustomizeBuild(t, withChange(base, change), "agents")
		require.Error(t, err, "the base with the write's planned files does not build:\n%s", out)
		assert.Contains(t, out, "already registered id")
		assert.NotContains(t, out, "name: apps", "nothing of the target path is built")
		t.Logf("kustomize build of the base with the write's planned files:\n%s", out)
	})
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
