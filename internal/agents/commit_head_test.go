package agents

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/giantswarm/gitops-commit/commit"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const gitopsUpdate = "agent-manager/update-kagent-gitops"

// changedFiles are the paths whose content on branch differs from main.
func changedFiles(fake *commit.Fake, branch string) []string {
	base, head := fake.Files(fleetRepo, "main"), fake.Files(fleetRepo, branch)
	var out []string
	for p, content := range head {
		if string(base[p]) != string(content) {
			out = append(out, p)
		}
	}
	for p := range base {
		if _, ok := head[p]; !ok {
			out = append(out, p)
		}
	}
	return out
}

// earlierPullRequest opens a pull request of the gitops agent's update on
// branch, with a file the next write does not touch.
func earlierPullRequest(t *testing.T, fake *commit.Fake, branch string) commit.PullRequest {
	t.Helper()
	return pullRequestWith(t, fake, branch, map[string][]byte{"agents/stray.yaml": []byte("stray")})
}

// pullRequestWith opens a pull request on branch, cut from main, whose one
// commit changes files: a path and its content, nil to remove it.
func pullRequestWith(t *testing.T, fake *commit.Fake, branch string, files map[string][]byte) commit.PullRequest {
	t.Helper()
	require.NoError(t, fake.CreateBranch(t.Context(), fleetRepo, branch, "main"))
	require.NoError(t, fake.Commit(t.Context(), fleetRepo, branch, "earlier", files))
	pr, err := fake.OpenPullRequest(t.Context(), fleetRepo, branch, "main", "earlier", "")
	require.NoError(t, err)
	return pr
}

// agentWrite is a write of gitOpsFixture's agents in mode commit.
type agentWrite func(t *testing.T, ctx context.Context, f *fixture) error

// updateGitopsWrite updates the description of the agent gitops.
func updateGitopsWrite(t *testing.T, ctx context.Context, f *fixture) error {
	_, err := updateGitops(t, f, ctx, "reviews")
	return err
}

// createSre creates the agent sre.
func createSre(_ *testing.T, ctx context.Context, f *fixture) error {
	_, err := f.svc.Create(ctx, Spec{Name: "sre", ModelConfig: "default-model-config", Toolset: []string{"preset:read-only"}, WriteOptions: WriteOptions{Mode: ModeCommit}})
	return err
}

// deleteGitops deletes the agent gitops; the release verifier still uses
// the chart source, whose file stays.
func deleteGitops(_ *testing.T, ctx context.Context, f *fixture) error {
	_, err := f.svc.Delete(ctx, In(""), "gitops", false, WriteOptions{Mode: ModeCommit})
	return err
}

// deleteLastGitops deletes the agent gitops as the last release of the chart
// source, whose file the delete removes with the release's.
func deleteLastGitops(t *testing.T, ctx context.Context, f *fixture) error {
	t.Helper()
	require.NoError(t, f.dyn.Resource(hrGVR).Namespace("kagent").Delete(ctx, "verifier", metav1.DeleteOptions{}))
	return deleteGitops(t, ctx, f)
}

// releaseOfTwoDocuments is the file of the release gitops in main, with a
// second release of another namespace after it.
func releaseOfTwoDocuments(main map[string][]byte) map[string][]byte {
	second := "apiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata:\n  name: gitops\n  namespace: default\n"
	return map[string][]byte{"agents/agent-manager/gitops.yaml": []byte(string(main["agents/agent-manager/gitops.yaml"]) + "\n---\n" + second)}
}

// chartSourceOfTwoDocuments is the file of the chart source in main, with a
// ConfigMap after it.
func chartSourceOfTwoDocuments(main map[string][]byte) map[string][]byte {
	configMap := "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: settings\n  namespace: kagent\n"
	return map[string][]byte{"agents/agent-manager/agent.yaml": []byte(string(main["agents/agent-manager/agent.yaml"]) + "\n---\n" + configMap)}
}

// listsAgentManager is a kustomization of the target path that lists
// agent-manager's directory.
var listsAgentManager = []byte("resources:\n  - agent-manager\n")

// staleChartSource is a file of the chart source alone whose content is not
// the chart source that a create composes: a create rewrites it.
var staleChartSource = map[string][]byte{"agents/agent-manager/agent.yaml": []byte("apiVersion: source.toolkit.fluxcd.io/v1\nkind: OCIRepository\nmetadata:\n  name: agent\n  namespace: kagent\n")}

// While a pull request of the agent is open, a write adds its commit to that
// pull request's head, which can differ from the base. The write's file
// checks run again on one commit of that head before the commit
// (giantswarm/agent-manager#541): a head that fails one is refused with the
// conflict that the base would get, and nothing is committed. A chart source
// file that holds the chart source alone on the base is removed by a delete
// planned there; where it holds more on the head, the delete is refused. So
// is a head whose target path lists agent-manager's directory in a
// kustomization file of another name where the base has a
// kustomization.yaml that the write changes: the write's change of that
// kustomization.yaml, planned against the base, would add a second
// kustomization file there. The other way round, a head whose
// kustomization.yaml does not list the directory, where the write does not
// change that file, is refused too, whatever the base has there: a
// kustomization.yml that lists the directory (giantswarm/agent-manager#563),
// a kustomization.yaml that lists it, or no kustomization file
// (giantswarm/agent-manager#573). Flux would not apply the directory.
func TestAgentWriteChecksTheHeadOfItsOpenPullRequest(t *testing.T) {
	twoDocuments := func(head string) string {
		return "conflict: agents/agent-manager/gitops.yaml in giantswarm/fleet on " + head + " holds 2 YAML documents, and agent-manager keeps HelmRelease kagent/gitops alone in its file: a write in mode commit rewrites that file as the release alone, and a delete or a move removes it, so the other objects would leave git and Flux would prune them. Move them into a file of their own, then call again; nothing was written"
	}
	notListed := func(head string) string {
		return "conflict: the target path agents in giantswarm/fleet has a kustomization.yaml that does not list agent-manager's directory agents/agent-manager on " + head + ", the head of the open pull request that this write adds to, and the write, planned against the base branch main, leaves that kustomization.yaml as it is, so Flux would not apply the directory. Add agent-manager to its resources, or make the two branches agree, then call again; nothing was written"
	}
	listsNothing := func(map[string][]byte) map[string][]byte {
		return map[string][]byte{"agents/kustomization.yaml": []byte("resources: []\n")}
	}
	for _, tc := range []struct {
		name   string
		object string
		write  agentWrite
		// base changes main first; head then the head of the open pull
		// request, given main's files: a path and its content, nil to
		// remove it.
		base    map[string][]byte
		head    func(main map[string][]byte) map[string][]byte
		refused func(head string) string
	}{
		{"a kustomization.yml that does not list agent-manager", gitopsUpdate, updateGitopsWrite, nil, func(map[string][]byte) map[string][]byte {
			return map[string][]byte{"agents/kustomization.yaml": nil, "agents/kustomization.yml": []byte("resources:\n  - apps.yaml\n")}
		}, func(string) string {
			return "conflict: the target path agents in giantswarm/fleet has agents/kustomization.yml and no kustomization.yaml, and kustomization.yml does not list agent-manager's directory agents/agent-manager: Flux builds only what it lists, so it would not apply that directory, and agent-manager lists the directory only in a kustomization.yaml. Rename agents/kustomization.yml to kustomization.yaml, or add agent-manager to its resources, then call again; nothing was written"
		}},
		{"agent-manager's directory with a kustomization.yml", gitopsUpdate, updateGitopsWrite, nil, func(map[string][]byte) map[string][]byte {
			return map[string][]byte{"agents/agent-manager/kustomization.yaml": nil, "agents/agent-manager/kustomization.yml": []byte("resources:\n  - agent.yaml\n  - gitops.yaml\n")}
		}, func(string) string {
			return "conflict: agent-manager's directory agents/agent-manager in giantswarm/fleet has agents/agent-manager/kustomization.yml and no kustomization.yaml: agent-manager lists its files only in a kustomization.yaml, and would add one beside kustomization.yml, which Kustomize refuses. Rename agents/agent-manager/kustomization.yml to kustomization.yaml, then call again; nothing was written"
		}},
		{"a release file of two documents for an update", gitopsUpdate, updateGitopsWrite, nil, releaseOfTwoDocuments, twoDocuments},
		{"a release file of two documents for a delete", commitBranch("delete", "kagent", "gitops"), deleteGitops, nil, releaseOfTwoDocuments, twoDocuments},
		{"a chart source file of two documents", commitBranch("delete", "kagent", "gitops"), deleteLastGitops, nil, chartSourceOfTwoDocuments, func(head string) string {
			return "conflict: agents/agent-manager/agent.yaml in giantswarm/fleet on " + head + ", the head of the open pull request that this write adds to, does not hold the chart source OCIRepository kagent/agent alone (it holds 2 YAML documents), and the write, planned against the base branch main, removes it: the other objects would leave git, and Flux would prune them. Move them into a file of their own, then call again; nothing was written"
		}},
		{"a chart source file of two documents that a create rewrites", commitBranch("create", "kagent", "sre"), createSre, staleChartSource, chartSourceOfTwoDocuments, func(head string) string {
			return "conflict: agents/agent-manager/agent.yaml in giantswarm/fleet on " + head + ", the head of the open pull request that this write adds to, does not hold the chart source OCIRepository kagent/agent alone (it holds 2 YAML documents), and the write, planned against the base branch main, rewrites it: the other objects would leave git, and Flux would prune them. Move them into a file of their own, then call again; nothing was written"
		}},
		{"a kustomization.yml that lists agent-manager in place of the kustomization.yaml that the write changes", commitBranch("create", "kagent", "sre"), createSre, map[string][]byte{"agents/kustomization.yaml": []byte("resources: []\n")}, func(map[string][]byte) map[string][]byte {
			return map[string][]byte{"agents/kustomization.yaml": nil, "agents/kustomization.yml": listsAgentManager}
		}, func(head string) string {
			return "conflict: the target path agents in giantswarm/fleet has a kustomization file of another name that lists agent-manager's directory on " + head + ", the head of the open pull request that this write adds to, and none on the base branch main, which agent-manager plans the write against: on that head the write would add a kustomization.yaml beside it, which Kustomize refuses. Make the two branches agree, then call again; nothing was written"
		}},
		{"a kustomization.yaml that does not list agent-manager in place of the kustomization.yml that lists it", commitBranch("create", "kagent", "sre"), createSre, map[string][]byte{"agents/kustomization.yaml": nil, "agents/kustomization.yml": listsAgentManager}, func(map[string][]byte) map[string][]byte {
			return map[string][]byte{"agents/kustomization.yml": nil, "agents/kustomization.yaml": []byte("resources: []\n")}
		}, func(head string) string {
			return "conflict: the target path agents in giantswarm/fleet has a kustomization.yaml that does not list agent-manager's directory agents/agent-manager on " + head + ", the head of the open pull request that this write adds to, and lists the directory in a kustomization file of another name on the base branch main, which agent-manager plans the write against: the write leaves that kustomization.yaml as it is, so Flux would not apply the directory. Add agent-manager to its resources, or make the two branches agree, then call again; nothing was written"
		}},
		{"a kustomization.yaml that does not list agent-manager in place of the base's that lists it", gitopsUpdate, updateGitopsWrite, nil, listsNothing, notListed},
		{"a kustomization.yaml that does not list agent-manager where the base has no kustomization file", gitopsUpdate, updateGitopsWrite, map[string][]byte{"agents/kustomization.yaml": nil}, listsNothing, notListed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, fake, ctx := gitOpsFixture(t, true)
			if tc.base != nil {
				require.NoError(t, fake.Commit(ctx, fleetRepo, "main", "base", tc.base))
			}
			pr := pullRequestWith(t, fake, Head(tc.object), tc.head(fake.Files(fleetRepo, "main")))
			before, err := fake.Head(ctx, fleetRepo, pr.Head)
			require.NoError(t, err)

			err = tc.write(t, ctx, f)
			require.ErrorIs(t, err, ErrConflict)
			assert.Equal(t, tc.refused(pr.Head), err.Error())
			after, err := fake.Head(ctx, fleetRepo, pr.Head)
			require.NoError(t, err)
			assert.Equal(t, before, after, "nothing is committed on the head")
			assert.Len(t, fake.PullRequests(), 1)
		})
	}
}

// A head whose target path renames, changes or removes the base's
// kustomization file, and still lists agent-manager's directory or has no
// kustomization file there, takes a write whose plan changes no
// kustomization of the target path: an update of the agent's description
// changes its release's file alone, and the head's kustomization files stay
// as they are.
func TestAgentWriteGoesOnWhereTheHeadRenamesTheTargetPathsKustomization(t *testing.T) {
	for _, tc := range []struct {
		name string
		// base changes main first; head is the open pull request's change of
		// main: a path and its content, nil to remove it.
		base, head map[string][]byte
	}{
		{"a kustomization.yml in place of the base's kustomization.yaml", nil, map[string][]byte{"agents/kustomization.yaml": nil, "agents/kustomization.yml": listsAgentManager}},
		{"a kustomization.yaml in place of the base's kustomization.yml", map[string][]byte{"agents/kustomization.yaml": nil, "agents/kustomization.yml": listsAgentManager}, map[string][]byte{"agents/kustomization.yml": nil, "agents/kustomization.yaml": listsAgentManager}},
		// Kustomize adds a kustomization's bases to its resources.
		{"a kustomization.yaml that lists agent-manager in its bases in place of the base's kustomization.yml", map[string][]byte{"agents/kustomization.yaml": nil, "agents/kustomization.yml": listsAgentManager}, map[string][]byte{"agents/kustomization.yml": nil, "agents/kustomization.yaml": []byte("bases:\n  - agent-manager\n")}},
		// Flux generates the path's kustomization from every file and
		// directory in it.
		{"no kustomization file in place of the base's kustomization.yml", map[string][]byte{"agents/kustomization.yaml": nil, "agents/kustomization.yml": listsAgentManager}, map[string][]byte{"agents/kustomization.yml": nil}},
		{"no kustomization file in place of the base's kustomization.yaml", nil, map[string][]byte{"agents/kustomization.yaml": nil}},
		{"a kustomization.yaml that lists agent-manager beside another resource in place of the base's", nil, map[string][]byte{"agents/kustomization.yaml": []byte("resources:\n  - apps.yaml\n  - agent-manager\n")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, fake, ctx := gitOpsFixture(t, true)
			if tc.base != nil {
				require.NoError(t, fake.Commit(ctx, fleetRepo, "main", "base", tc.base))
			}
			pr := pullRequestWith(t, fake, Head(gitopsUpdate), tc.head)
			before := fake.Files(fleetRepo, pr.Head)

			res, err := updateGitops(t, f, ctx, "reviews")
			require.NoError(t, err)
			assert.Equal(t, pr.URL, res.Commit.PullRequest)
			head := fake.Files(fleetRepo, pr.Head)
			assert.Contains(t, string(head["agents/agent-manager/gitops.yaml"]), "description: reviews")
			for _, name := range KustomizationFiles {
				p := "agents/" + name
				assert.Equal(t, before[p], head[p], "%s stays as it is on the head: no second kustomization file", p)
			}
		})
	}
}

// A delete of the directory's last agent goes on where the head of its open
// pull request has a kustomization.yaml in the target path that does not
// list agent-manager's directory, and the delete leaves that file as it is:
// the delete empties the directory, so nothing is left there for Flux to
// apply (giantswarm/agent-manager#573). So it does where the base lists the
// directory in a kustomization.yml, and the delete keeps agent-manager's
// kustomization.yaml with an empty list (keepDirectory), and where
// agent-manager's directory has no kustomization.yaml for the delete to
// remove. A head whose kustomization.yaml lists the directory takes the
// delete too where agent-manager's directory stays after it, with an empty
// kustomization.yaml (giantswarm/agent-manager#582): one that keepDirectory
// keeps, or one that the head has and the delete, planned against a base
// without it, leaves as it is, while that one lists no file that the delete
// removes (giantswarm/agent-manager#584 item 2). Flux builds the target path
// after each.
func TestAgentDeleteThatEmptiesTheDirectoryGoesOnWhereTheHeadDoesNotListIt(t *testing.T) {
	for _, tc := range []struct {
		name string
		// base changes main first; head is the open pull request's change of
		// main: a path and its content, nil to remove it.
		base, head map[string][]byte
	}{
		{"a kustomization.yml that lists agent-manager on the base", map[string][]byte{"agents/kustomization.yaml": nil, "agents/kustomization.yml": listsAgentManager}, map[string][]byte{"agents/kustomization.yml": nil, "agents/kustomization.yaml": []byte("resources: []\n")}},
		{"no kustomization file on the base, and none in agent-manager's directory", map[string][]byte{"agents/kustomization.yaml": nil, "agents/agent-manager/kustomization.yaml": nil}, map[string][]byte{"agents/kustomization.yaml": []byte("resources: []\n")}},
		{"a kustomization.yaml that lists agent-manager in place of the base's kustomization.yml, which keeps the directory", map[string][]byte{"agents/kustomization.yaml": nil, "agents/kustomization.yml": listsAgentManager}, map[string][]byte{"agents/kustomization.yml": nil, "agents/kustomization.yaml": listsAgentManager}},
		{"a kustomization.yaml that lists agent-manager, and an empty one in agent-manager's directory, both only on the head", map[string][]byte{"agents/kustomization.yaml": nil, "agents/agent-manager/kustomization.yaml": nil}, map[string][]byte{"agents/kustomization.yaml": listsAgentManager, "agents/agent-manager/kustomization.yaml": []byte("resources: []\n")}},
		{"a kustomization.yaml that lists agent-manager, and one in agent-manager's directory that lists only a file of the head, which the delete keeps", map[string][]byte{"agents/kustomization.yaml": nil, "agents/agent-manager/kustomization.yaml": nil}, map[string][]byte{
			"agents/kustomization.yaml":               listsAgentManager,
			"agents/agent-manager/kustomization.yaml": []byte("resources:\n  - settings.yaml\n"),
			"agents/agent-manager/settings.yaml":      []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: settings\n  namespace: kagent\n"),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, fake, ctx := gitOpsFixture(t, true)
			require.NoError(t, fake.Commit(ctx, fleetRepo, "main", "base", tc.base))
			pr := pullRequestWith(t, fake, Head(commitBranch("delete", "kagent", "gitops")), tc.head)

			require.NoError(t, deleteLastGitops(t, ctx, f))
			head := fake.Files(fleetRepo, pr.Head)
			assert.NotContains(t, head, "agents/agent-manager/gitops.yaml", "the release's file goes")
			assert.Equal(t, string(tc.head["agents/kustomization.yaml"]), string(head["agents/kustomization.yaml"]), "the target path's kustomization.yaml stays as it is")
			assert.Len(t, fake.PullRequests(), 1, "the delete adds its commit to the open pull request")
			t.Run("Flux's build of the target path", func(t *testing.T) {
				out, err := kustomizeBuild(t, head, "agents")
				require.NoError(t, err, out)
			})
		})
	}
}

// A create goes on where the head of its open pull request has a chart
// source file that holds more, while its commit does not change that file:
// the base's file is the chart source that the create composes, and the
// file stays as it is on the head.
func TestAgentCreateGoesOnWhereItsCommitLeavesTheChartSourceFile(t *testing.T) {
	f, fake, ctx := gitOpsFixture(t, true)
	held := chartSourceOfTwoDocuments(fake.Files(fleetRepo, "main"))
	pr := pullRequestWith(t, fake, Head(commitBranch("create", "kagent", "sre")), held)

	require.NoError(t, createSre(t, ctx, f))
	head := fake.Files(fleetRepo, pr.Head)
	assert.Contains(t, head, "agents/agent-manager/sre.yaml", "the release's file is added")
	assert.Equal(t, string(held["agents/agent-manager/agent.yaml"]), string(head["agents/agent-manager/agent.yaml"]), "the file stays as it is")
}

// baseMovingForge commits change, given the base's files, to the base once,
// when a write cuts a head of object: after the write's checks read the
// base, before the cut.
type baseMovingForge struct {
	*commit.Fake
	object string
	change func(base map[string][]byte) map[string][]byte
	// cut is the head the write cut.
	cut string
}

func (r *baseMovingForge) CreateBranch(ctx context.Context, repo commit.Repository, branch, base string) error {
	if r.cut == "" && strings.HasPrefix(branch, r.object+HeadSeparator) {
		r.cut = branch
		if err := r.Commit(ctx, repo, base, "another writer", r.change(r.Files(repo, base))); err != nil {
			return err
		}
	}
	return r.Fake.CreateBranch(ctx, repo, branch, base)
}

// A file that reaches the base after a write checked the base and before
// the write cuts its head is checked on that head
// (giantswarm/agent-manager#541, giantswarm/agent-manager#563,
// giantswarm/agent-manager#573): the write is refused with the conflict that
// the base now gets, or, where the base now fails the plan, a conflict that
// asks to call again, and the head stays without a commit. The merge of the
// delete of the directory's last agent takes agent-manager out of the
// target path's kustomization.yaml, which a create planned before leaves as
// it is.
func TestAgentWriteChecksTheBaseAsItIsAtTheCut(t *testing.T) {
	for _, tc := range []struct {
		name   string
		object string
		write  agentWrite
		// base changes main before the write; change is the other writer's
		// change of main before the cut, given main's files.
		base    map[string][]byte
		change  func(main map[string][]byte) map[string][]byte
		refused string
	}{
		{"a Kustomization that does not list agent-manager", commitBranch("create", "kagent", "sre"), createSre, nil, func(map[string][]byte) map[string][]byte {
			return map[string][]byte{"agents/kustomization.yaml": nil, "agents/Kustomization": []byte("resources:\n  - apps.yaml\n")}
		}, "conflict: the target path agents in giantswarm/fleet has agents/Kustomization and no kustomization.yaml, and Kustomization does not list agent-manager's directory agents/agent-manager: Flux builds only what it lists, so it would not apply that directory, and agent-manager lists the directory only in a kustomization.yaml. Rename agents/Kustomization to kustomization.yaml, or add agent-manager to its resources, then call again; nothing was written"},
		{"a kustomization.yml that lists agent-manager in place of the kustomization.yaml that the write changes", commitBranch("create", "kagent", "sre"), createSre, map[string][]byte{"agents/kustomization.yaml": []byte("resources: []\n")}, func(map[string][]byte) map[string][]byte {
			return map[string][]byte{"agents/kustomization.yaml": nil, "agents/kustomization.yml": listsAgentManager}
		}, "conflict: the target path agents in giantswarm/fleet has a kustomization file of another name that lists agent-manager's directory on main now, and had none when agent-manager planned this write: the write would add a kustomization.yaml beside it, which Kustomize refuses. Call again; nothing was written"},
		{"a kustomization.yaml that does not list agent-manager in place of the kustomization.yml that lists it", commitBranch("create", "kagent", "sre"), createSre, map[string][]byte{"agents/kustomization.yaml": nil, "agents/kustomization.yml": listsAgentManager}, func(map[string][]byte) map[string][]byte {
			return map[string][]byte{"agents/kustomization.yml": nil, "agents/kustomization.yaml": []byte("resources: []\n")}
		}, "conflict: the target path agents in giantswarm/fleet has a kustomization.yaml that does not list agent-manager's directory agents/agent-manager on main now, and listed the directory in a kustomization file of another name when agent-manager planned this write: the write would leave that kustomization.yaml as it is, so Flux would not apply the directory. Call again; nothing was written"},
		{"a kustomization.yaml that no longer lists agent-manager, as the delete of the directory's last agent leaves it", commitBranch("create", "kagent", "sre"), createSre, nil, func(map[string][]byte) map[string][]byte {
			return map[string][]byte{"agents/kustomization.yaml": []byte("resources: []\n"), "agents/agent-manager/kustomization.yaml": nil, "agents/agent-manager/agent.yaml": nil, "agents/agent-manager/gitops.yaml": nil}
		}, "conflict: the target path agents in giantswarm/fleet has a kustomization.yaml that does not list agent-manager's directory agents/agent-manager on main now, and this write, planned before that, would leave that kustomization.yaml as it is, so Flux would not apply the directory. Call again; nothing was written"},
		{"a chart source file of two documents", commitBranch("delete", "kagent", "gitops"), deleteLastGitops, nil, chartSourceOfTwoDocuments,
			"conflict: agents/agent-manager/agent.yaml in giantswarm/fleet on main does not hold the chart source OCIRepository kagent/agent alone now (it holds 2 YAML documents), and this write, planned before that, removes it: the other objects would leave git, and Flux would prune them. Call again: agent-manager then plans the write against the file as it is now; nothing was written"},
		{"a chart source file of two documents that a create rewrites", commitBranch("create", "kagent", "sre"), createSre, staleChartSource, chartSourceOfTwoDocuments,
			"conflict: agents/agent-manager/agent.yaml in giantswarm/fleet on main does not hold the chart source OCIRepository kagent/agent alone now (it holds 2 YAML documents), and this write, planned before that, rewrites it: the other objects would leave git, and Flux would prune them. Call again: agent-manager then plans the write against the file as it is now; nothing was written"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, fake, ctx := gitOpsFixture(t, true)
			if tc.base != nil {
				require.NoError(t, fake.Commit(ctx, fleetRepo, "main", "base", tc.base))
			}
			forge := &baseMovingForge{Fake: fake, object: tc.object, change: tc.change}
			f.svc.cfg.GitHub = func(string) (GitHubRemote, error) { return forge, nil }

			err := tc.write(t, ctx, f)
			require.ErrorIs(t, err, ErrConflict)
			assert.Equal(t, tc.refused, err.Error())
			require.NotEmpty(t, forge.cut)
			main, err := fake.Head(ctx, fleetRepo, "main")
			require.NoError(t, err)
			cut, err := fake.Head(ctx, fleetRepo, forge.cut)
			require.NoError(t, err)
			assert.Equal(t, main, cut, "the cut head carries no commit")
			assert.Empty(t, fake.PullRequests())
		})
	}
}

func updateGitops(t *testing.T, f *fixture, ctx context.Context, description string) (*UpdateResult, error) {
	t.Helper()
	return f.svc.Update(ctx, Update{Name: "gitops", Description: str(description), WriteOptions: WriteOptions{Mode: ModeCommit}})
}

// After a pull request of the agent was closed or merged, a write cuts a
// head of its own from the base: the agent's branch name, an underscore and
// a suffix, and its pull request holds only the new write's files.
func TestAgentWriteAfterAClosedOrMergedPullRequestHasAHeadOfItsOwn(t *testing.T) {
	for _, end := range []string{"closed", "merged"} {
		for _, earlier := range []string{gitopsUpdate, Head(gitopsUpdate)} {
			t.Run(end+"/"+earlier, func(t *testing.T) {
				f, fake, ctx := gitOpsFixture(t, true)
				pr := earlierPullRequest(t, fake, earlier)
				if end == "closed" {
					require.NoError(t, fake.Close(ctx, pr, false))
				} else {
					require.NoError(t, fake.Merge(ctx, pr))
					// A later change of the base takes the earlier file out again.
					require.NoError(t, fake.Commit(ctx, fleetRepo, "main", "later", map[string][]byte{"agents/stray.yaml": nil}))
				}
				res, err := updateGitops(t, f, ctx, "reviews")
				require.NoError(t, err)
				require.True(t, strings.HasPrefix(res.Commit.Branch, gitopsUpdate+HeadSeparator), res.Commit.Branch)
				require.NotEqual(t, earlier, res.Commit.Branch)
				require.Equal(t, []string{"agents/agent-manager/gitops.yaml"}, changedFiles(fake, res.Commit.Branch))
				prs := fake.PullRequests()
				require.Len(t, prs, 2)
				require.Equal(t, res.Commit.Branch, prs[1].Head)
				require.Equal(t, prs[1].URL, res.Commit.PullRequest)
			})
		}
	}
}

// While a pull request of the agent is open, on a head of a write or on the
// name an older agent-manager used, a second write of it adds its commit to
// that pull request, as before every write had a head of its own.
func TestAgentWriteWhileAPullRequestIsOpenAddsToIt(t *testing.T) {
	for _, earlier := range []string{gitopsUpdate, Head(gitopsUpdate)} {
		t.Run(earlier, func(t *testing.T) {
			f, fake, ctx := gitOpsFixture(t, true)
			pr := earlierPullRequest(t, fake, earlier)
			res, err := updateGitops(t, f, ctx, "reviews")
			require.NoError(t, err)
			require.Equal(t, earlier, res.Commit.Branch)
			require.Equal(t, pr.URL, res.Commit.PullRequest)
			require.Len(t, fake.PullRequests(), 1)
			head := fake.Files(fleetRepo, earlier)
			require.Contains(t, string(head["agents/agent-manager/gitops.yaml"]), "description: reviews")
			require.Contains(t, head, "agents/stray.yaml", "the open pull request keeps its own commits")
		})
	}
}

// The prefix of one agent never matches the branch of another whose name
// starts with the same characters, nor the other way round.
func TestAgentPullRequestOfASimilarNameIsNotItsOwn(t *testing.T) {
	for _, other := range []string{
		"agent-manager/update-kagent-gitops-eu", Head("agent-manager/update-kagent-gitops-eu"),
		"agent-manager/update-kagent-gitop", Head("agent-manager/update-kagent-gitop"),
	} {
		t.Run(other, func(t *testing.T) {
			f, fake, ctx := gitOpsFixture(t, true)
			earlierPullRequest(t, fake, other)
			res, err := updateGitops(t, f, ctx, "reviews")
			require.NoError(t, err)
			require.True(t, strings.HasPrefix(res.Commit.Branch, gitopsUpdate+HeadSeparator), res.Commit.Branch)
			require.Len(t, fake.PullRequests(), 2)
			require.Equal(t, []string{"agents/agent-manager/gitops.yaml"}, changedFiles(fake, res.Commit.Branch))
		})
	}
}

// racingForge opens another pull request of the agent once, when this
// write cuts its own head: after its lookup found none open.
type racingForge struct {
	*commit.Fake
	object string
	other  commit.PullRequest
}

func (r *racingForge) CreateBranch(ctx context.Context, repo commit.Repository, branch, base string) error {
	if r.other.Number == 0 && strings.HasPrefix(branch, r.object+HeadSeparator) {
		h := Head(r.object)
		if err := r.Fake.CreateBranch(ctx, repo, h, base); err != nil {
			return err
		}
		if err := r.Commit(ctx, repo, h, "other", map[string][]byte{"agents/other.yaml": []byte("other")}); err != nil {
			return err
		}
		pr, err := r.OpenPullRequest(ctx, repo, h, base, "other", "")
		if err != nil {
			return err
		}
		r.other = pr
	}
	return r.Fake.CreateBranch(ctx, repo, branch, base)
}

// Two writes of the agent at almost the same time leave one open pull
// request: the write that opened the higher number closes its own.
func TestTwoAgentWritesAtTheSameTimeLeaveOnePullRequest(t *testing.T) {
	f, fake, ctx := gitOpsFixture(t, true)
	forge := &racingForge{Fake: fake, object: gitopsUpdate}
	f.svc.cfg.GitHub = func(string) (GitHubRemote, error) { return forge, nil }
	_, err := updateGitops(t, f, ctx, "reviews")
	require.ErrorIs(t, err, ErrConflict)
	require.ErrorContains(t, err, forge.other.URL)
	require.ErrorContains(t, err, "call again to add this change to it")
	prs := fake.PullRequests()
	require.Len(t, prs, 2)
	require.False(t, prs[0].Closed, "the other write's pull request stays open")
	require.True(t, prs[1].Closed, "this write closed its own")
}

// closingForge closes the open pull request of a branch when this write
// brings that branch up to date: a reviewer closed it after the lookup.
type closingForge struct {
	*commit.Fake
	closing commit.PullRequest
}

func (r *closingForge) CreateBranch(ctx context.Context, repo commit.Repository, branch, base string) error {
	if branch == r.closing.Head {
		if err := r.Close(ctx, r.closing, false); err != nil {
			return err
		}
	}
	return r.Fake.CreateBranch(ctx, repo, branch, base)
}

// A pull request found open and closed before the write adds to it: the
// change lands in a new pull request on its branch, which can carry the
// closed one's files. Nothing proves this call opened it, so the write
// closes nothing and answers conflict naming both; once that pull request is
// closed, a call again cuts a head of its own.
func TestAgentWriteToAPullRequestClosedMeanwhileIsNamed(t *testing.T) {
	f, fake, ctx := gitOpsFixture(t, true)
	pr := earlierPullRequest(t, fake, Head(gitopsUpdate))
	forge := &closingForge{Fake: fake, closing: pr}
	f.svc.cfg.GitHub = func(string) (GitHubRemote, error) { return forge, nil }
	_, err := updateGitops(t, f, ctx, "reviews")
	require.ErrorIs(t, err, ErrConflict)
	prs := fake.PullRequests()
	require.Len(t, prs, 2)
	require.ErrorContains(t, err, prs[0].URL)
	require.ErrorContains(t, err, prs[1].URL)
	require.False(t, prs[1].Closed, "the write closes no pull request it cannot prove it opened")

	require.NoError(t, fake.Close(ctx, prs[1].PullRequest, false))
	res, err := updateGitops(t, f, ctx, "reviews")
	require.NoError(t, err)
	require.NotEqual(t, pr.Head, res.Commit.Branch)
	require.Equal(t, []string{"agents/agent-manager/gitops.yaml"}, changedFiles(fake, res.Commit.Branch))
}

// failingLookupForge fails every prefix lookup after the write opened its
// pull request.
type failingLookupForge struct{ *commit.Fake }

func (r *failingLookupForge) OpenPullRequest(ctx context.Context, repo commit.Repository, head, base, title, body string) (commit.PullRequest, error) {
	pr, err := r.Fake.OpenPullRequest(ctx, repo, head, base, title, body)
	r.Fail[commit.OpFindByPrefix] = errors.New("GitHub is down")
	return pr, err
}

// A failed check for a second pull request keeps the write's own: the
// write is done.
func TestAgentWriteKeepsItsPullRequestWhenTheSecondLookupFails(t *testing.T) {
	f, fake, ctx := gitOpsFixture(t, true)
	f.svc.cfg.GitHub = func(string) (GitHubRemote, error) { return &failingLookupForge{fake}, nil }
	res, err := updateGitops(t, f, ctx, "reviews")
	require.NoError(t, err)
	require.Len(t, fake.PullRequests(), 1)
	require.Equal(t, fake.PullRequests()[0].URL, res.Commit.PullRequest)
	require.False(t, fake.PullRequests()[0].Closed)
}
