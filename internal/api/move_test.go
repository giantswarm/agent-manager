package api

import (
	"context"
	"errors"
	"maps"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/yaml"

	"github.com/giantswarm/agent-manager/internal/agents"
	"github.com/giantswarm/agent-manager/internal/approvalgrants"
	"github.com/giantswarm/agent-manager/internal/idtoken"
	"github.com/giantswarm/agent-manager/internal/kagent"
	apiv1alpha1 "github.com/giantswarm/agent-manager/internal/kagent/gen/kagent/api/v1alpha1"
	"github.com/giantswarm/agent-manager/internal/kagent/kagenttest"
	"github.com/giantswarm/agent-manager/internal/tags/tagstest"
)

// moveFixture is newPublicFixture with the agent chart source live in both
// namespaces of payments, kept by agent-platform-operator, and the agent
// tools over a kagent controller and an approval grants store. The caller
// carries an IdP token, as the session calls need.
func moveFixture(t *testing.T, objs ...runtime.Object) (*orgFixture, *kagenttest.Controller, *approvalgrants.MemoryStore) {
	t.Helper()
	return moveFixtureWith(t, nil, objs...)
}

// moveFixtureWith is moveFixture whose kagent client is wrap of the fake
// controller's, when wrap is given.
func moveFixtureWith(t *testing.T, wrap func(agents.SessionClient) agents.SessionClient, objs ...runtime.Object) (*orgFixture, *kagenttest.Controller, *approvalgrants.MemoryStore) {
	t.Helper()
	kept := orgChartSource()
	kept.SetLabels(map[string]string{agents.OperatorObjectLabel: "payments"})
	f := newPublicFixture(t, append([]runtime.Object{kept, in(kept, pubNS)}, objs...)...)
	ctrl, conn := kagenttest.New(t)
	grants := approvalgrants.NewMemoryStore()
	var sessions agents.SessionClient = kagent.NewClient(conn)
	if wrap != nil {
		sessions = wrap(sessions)
	}
	svc := agents.New(f.provider, approvalChart{}, nil, agents.InProcessPinner(pinner{}), agents.Config{
		DefaultNamespace: "kagent", Version: "test", Tags: tagstest.Rule(), Tenants: f.cfg.Namespaces,
		Sessions: sessions, Bindings: sendingBinder{}, Grants: grants,
	}, nil)
	f.srv = NewMCPServer(svc, "test", WithOrganizations(f.orgs), WithLifecycle(t.Context()), WithURLElicitationRelay(newElicitor(t), nil))
	f.ctx = idtoken.ContextWith(f.ctx, "id-token-of-alice")
	return f, ctrl, grants
}

// createAgent creates the agent sre in payments' organization namespace, or
// in its public namespace, with args on top of a model and a tool list.
func createAgent(t *testing.T, f *orgFixture, public bool, args map[string]any) {
	t.Helper()
	call := map[string]any{"organization": "payments", "public": public, "name": "sre", "modelConfig": "own", "toolset": []string{"preset:read-only"}}
	if _, ok := args["tools"]; ok {
		delete(call, "toolset")
	}
	maps.Copy(call, args)
	text, isErr := f.call(t, ToolCreateAgent, call)
	require.False(t, isErr, text)
}

func releaseValues(t *testing.T, f *orgFixture, ns string) map[string]any {
	t.Helper()
	hr := f.get(t, hrGVR, ns, "sre")
	require.NotNil(t, hr, "no HelmRelease sre in %s", ns)
	values, _, _ := unstructured.NestedMap(hr.Object, "spec", "values")
	return values
}

// An admin moves an agent from the organization namespace to the public
// namespace and back: each move writes its HelmRelease in the target with
// the source's values and deletes the source's, and answers both sides.
func TestAnAgentMovesToThePublicNamespaceAndBack(t *testing.T) {
	f, _, _ := moveFixture(t)
	createAgent(t, f, false, map[string]any{"description": "triage", "tools": []any{map[string]any{"preset:read-only": "Ask"}}})
	values := releaseValues(t, f, orgNS)

	for _, step := range []struct {
		to       string
		from, at string
	}{{"public", orgNS, pubNS}, {"private", pubNS, orgNS}} {
		text, isErr := f.call(t, ToolMoveAgent, map[string]any{"organization": "payments", "name": "sre", "to": step.to})
		require.False(t, isErr, text)
		got := decode(t, text)
		assert.Equal(t, "payments", got["organization"])
		assert.Equal(t, true, got["moved"])
		assert.Equal(t, map[string]any{"namespace": step.from, "public": step.from == pubNS}, got["from"])
		assert.Equal(t, map[string]any{"namespace": step.at, "public": step.at == pubNS}, got["to"])
		assert.Nil(t, f.get(t, hrGVR, step.from, "sre"), "the source is deleted")
		assert.Equal(t, values, releaseValues(t, f, step.at), "the target has the source's values")
	}
}

// The dry run states what the move ends and what works only in part, and
// writes nothing: the agent's Sessions (kagent deletes the Sessions of a
// deleted Agent), the caller's by name and every other person's counted,
// where kagent lets the caller list them; the selectors of its tool list that
// name an MCP server outside the public namespaces and muster's own
// namespace; and its approval grants, which do not move.
func TestTheMoveDryRunNamesWhatGoesAndWhatStaysBehind(t *testing.T) {
	f, ctrl, grants := moveFixture(t)
	createAgent(t, f, false, map[string]any{"toolset": []string{
		"preset:read-only", "server:github", "server:" + pubNS + "/wiki",
		"server:" + orgNS + "/jira", "tool:x_" + orgNS + "_jira_list_issues",
	}})
	hr := f.get(t, hrGVR, orgNS, "sre")
	hr.SetUID("uid-sre")
	require.NoError(t, f.dyn.Tracker().Update(hrGVR, hr, orgNS))
	grants.Put(approvalgrants.Agent{UID: "uid-sre", Namespace: orgNS, Name: "sre"}, approvalgrants.Grant{Entry: "server:" + orgNS + "/jira", Server: orgNS + "/jira", Generation: hr.GetGeneration()})
	mine := ctrl.AddSession(orgNS, "sre")
	ctrl.AddSessionOf("bob@example.com", orgNS, "sre")
	ctrl.AddSessionOf("carol@example.com", orgNS, "sre").State = apiv1alpha1.RuntimeState_RUNTIME_STATE_SUSPENDED
	ctrl.AddSessionOf("bob@example.com", pubNS, "sre")
	clearActions(f)

	text, isErr := f.call(t, ToolMoveAgent, map[string]any{"organization": "payments", "name": "sre", "to": "public", "dryRun": true})
	require.False(t, isErr, text)
	got := decode(t, text)
	assert.Equal(t, false, got["moved"])
	sessions := got["sessions"].(map[string]any)
	assert.Equal(t, []any{map[string]any{"id": mine.GetId(), "state": "READY"}}, sessions["yours"], "the caller's own Session of the source agent")
	assert.Equal(t, map[string]any{"running": float64(1), "stopped": float64(1)}, sessions["others"], "every other person's Sessions of the source agent, counted")
	assert.NotContains(t, text, "bob@example.com", "no other person is named")
	assert.Equal(t, []any{"server:" + orgNS + "/jira", "tool:x_" + orgNS + "_jira_list_issues"}, got["privateServers"])
	assert.Contains(t, got["warnings"].([]any)[0], "move_agent moves no MCP server")
	assert.Contains(t, got["notes"].([]any)[0], "1 approval grant(s), keyed to its release in "+orgNS+", which do not move")

	assert.Empty(t, liveWrites(f), "a dry run writes nothing")
	assert.NotNil(t, f.get(t, hrGVR, orgNS, "sre"))
	assert.Nil(t, f.get(t, hrGVR, pubNS, "sre"))
}

// ownSessionsOnly is the kagent client of a caller whom kagent does not let
// list every person's Sessions: it reviews that list as a cluster-wide list
// of Sessions, which no role of an organization grants.
type ownSessionsOnly struct{ agents.SessionClient }

func (c ownSessionsOnly) ListSessions(ctx context.Context, token string, agent kagent.Ref, allCreators bool, pageToken string) (*kagent.SessionPage, error) {
	if allCreators {
		return nil, status.Error(codes.PermissionDenied, "listing the Sessions of every creator is not allowed")
	}
	return c.SessionClient.ListSessions(ctx, token, agent, allCreators, pageToken)
}

// When kagent does not let the caller, an organization's admin, list every
// person's Sessions, the dry run names the caller's own, states that every
// other person's go too and gives kagent's refusal as the reason they are
// not counted. It does so in both directions.
func TestTheMoveDryRunStatesOtherPeoplesSessionsItMayNotCount(t *testing.T) {
	for _, tc := range []struct {
		to     string
		public bool
		from   string
	}{{"public", false, orgNS}, {"private", true, pubNS}} {
		t.Run(tc.to, func(t *testing.T) {
			f, ctrl, _ := moveFixtureWith(t, func(c agents.SessionClient) agents.SessionClient { return ownSessionsOnly{c} })
			createAgent(t, f, tc.public, nil)
			mine := ctrl.AddSession(tc.from, "sre")
			ctrl.AddSessionOf("bob@example.com", tc.from, "sre")

			text, isErr := f.call(t, ToolMoveAgent, map[string]any{"organization": "payments", "name": "sre", "to": tc.to, "dryRun": true})
			require.False(t, isErr, text)
			sessions := decode(t, text)["sessions"].(map[string]any)
			assert.Equal(t, []any{map[string]any{"id": mine.GetId(), "state": "READY"}}, sessions["yours"])
			assert.Nil(t, sessions["others"])
			assert.Equal(t, "the Sessions of every other person who ran the agent go too, and are not counted: kagent answered PermissionDenied: listing the Sessions of every creator is not allowed", sessions["othersUnavailable"])
			assert.Equal(t, "kagent deletes every Session of the agent's Agent in "+tc.from+" with it, running and stopped ones: yours, and those of every other person who ran the agent", sessions["note"])
		})
	}
}

// A move that cannot complete changes nothing: a write the API server
// refuses the caller (who may not write both namespaces), a name the target
// holds, a model the target lacks while it has no default model to switch
// to, values that name what else the target does not hold, no direction, and
// a person who is no member of the organization. The source stays and the
// target gets nothing.
func TestARefusedMoveWritesAndDeletesNothing(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, f *orgFixture)
		args  map[string]any
		want  string
		// targetHolds: the target holds an agent of the name before the move.
		targetHolds bool
	}{{
		name:  "the caller may not write the target",
		setup: func(_ *testing.T, f *orgFixture) { denyIn(f, pubNS, "create") },
		want:  "forbidden: create HelmRelease " + pubNS + "/sre: helmreleases.helm.toolkit.fluxcd.io \"sre\" is forbidden: RBAC: access denied; nothing was written",
	}, {
		name:  "the caller may not delete the source",
		setup: func(_ *testing.T, f *orgFixture) { denyIn(f, orgNS, "delete") },
		want:  "forbidden: delete HelmRelease " + orgNS + "/sre: helmreleases.helm.toolkit.fluxcd.io \"sre\" is forbidden: RBAC: access denied; nothing was written",
	}, {
		name:        "the target holds the name",
		setup:       func(t *testing.T, f *orgFixture) { createAgent(t, f, true, nil) },
		targetHolds: true,
		want:        "conflict: HelmRelease " + pubNS + "/sre already exists; use update_agent to change it; the agent moves only into a namespace where its name is free; nothing was written",
	}, {
		name: "the target lacks the agent's model and has no default model",
		setup: func(t *testing.T, f *orgFixture) {
			require.NoError(t, f.dyn.Tracker().Add(model("claude", false)))
			text, isErr := f.call(t, ToolUpdateAgent, map[string]any{"organization": "payments", "name": "sre", "modelConfig": "claude"})
			require.False(t, isErr, text)
		},
		want: "invalid_request: modelConfig \"claude\" does not exist in namespace " + pubNS + ", and " + pubNS + " has no default model for the move to switch the agent to (ModelConfigs there: own): have an admin mark one as the default (annotation agent-platform.giantswarm.io/is-default-model-config=true), or change the agent's model, first; nothing was written",
	}, {
		name: "the target lacks the agent's model and has no ModelConfigs",
		setup: func(t *testing.T, f *orgFixture) {
			require.NoError(t, f.dyn.Tracker().Delete(mcGVR, pubNS, "own"))
		},
		want: "invalid_request: modelConfig \"own\" does not exist in namespace " + pubNS + ", which has no ModelConfigs, so no default model for the move to switch the agent to: an admin of the organization adds one in the portal or with set_organization_model, then call again; nothing was written",
	}, {
		name: "the target lacks the agent's model and marks several as the default",
		setup: func(t *testing.T, f *orgFixture) {
			for _, mc := range []*unstructured.Unstructured{model("claude", false), in(model("haiku", true), pubNS), in(model("opus", true), pubNS)} {
				require.NoError(t, f.dyn.Tracker().Add(mc))
			}
			text, isErr := f.call(t, ToolUpdateAgent, map[string]any{"organization": "payments", "name": "sre", "modelConfig": "claude"})
			require.False(t, isErr, text)
		},
		want: "invalid_request: modelConfig \"claude\" does not exist in namespace " + pubNS + ", and " + pubNS + " has no default model (haiku, opus are all marked as the default) for the move to switch the agent to (ModelConfigs there: haiku, opus, own): have an admin mark one as the default (annotation agent-platform.giantswarm.io/is-default-model-config=true), or change the agent's model, first; nothing was written",
	}, {
		name: "the agent's default workspace is of the source",
		setup: func(t *testing.T, f *orgFixture) {
			text, isErr := f.call(t, ToolUpdateAgentAccess, map[string]any{"organization": "payments", "name": "sre", "defaultWorkspace": orgNS + "/notes"})
			require.False(t, isErr, text)
		},
		want: "invalid_request: defaultWorkspace \"" + orgNS + "/notes\": a workspace of namespace " + orgNS + " cannot be the default of an agent in " + pubNS + ", its tenant; move_agent takes the agent's values unchanged, so the target namespace " + pubNS + " must hold what they name: change the agent, or add it there, first; nothing was written",
	}, {
		name: "no direction",
		args: map[string]any{"to": nil},
		want: "invalid_request: to is required: public moves the agent from the organization namespace to its public namespace, private moves it back; nothing was read",
	}, {
		name: "a person who is no member",
		setup: func(_ *testing.T, f *orgFixture) {
			f.deny = func(ns, _, resource, _ string) bool { return ns == orgNS || resource == "organizations" }
		},
		want: "not_found: organization payments not found; list_organizations lists yours",
	}} {
		t.Run(tc.name, func(t *testing.T) {
			f, _, _ := moveFixture(t)
			createAgent(t, f, false, nil)
			if tc.setup != nil {
				tc.setup(t, f)
			}
			values := releaseValues(t, f, orgNS)
			args := map[string]any{"organization": "payments", "name": "sre", "to": "public"}
			maps.Copy(args, tc.args)
			if args["to"] == nil {
				delete(args, "to")
			}
			text, isErr := f.call(t, ToolMoveAgent, args)
			require.True(t, isErr, text)
			assert.Equal(t, tc.want, text)
			assert.Equal(t, values, releaseValues(t, f, orgNS), "the source stays as it was")
			if !tc.targetHolds {
				assert.Nil(t, f.get(t, hrGVR, pubNS, "sre"), "the target gets nothing")
			}
		})
	}
}

// denyIn makes RBAC refuse the caller verb on HelmReleases in ns.
func denyIn(f *orgFixture, ns, verb string) {
	f.deny = func(n, v, resource, _ string) bool { return n == ns && v == verb && resource == "helmreleases" }
}

// When the delete of the source fails after the target's release was
// written, the answer says that the agent is in both namespaces and how to
// finish the move; a second move is refused while the target holds it.
func TestAMoveWhoseSourceDeleteFailsSaysTheAgentIsInBoth(t *testing.T) {
	f, _, _ := moveFixture(t)
	createAgent(t, f, false, nil)
	f.dyn.PrependReactor("delete", "helmreleases", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if del := a.(k8stesting.DeleteActionImpl); del.GetNamespace() == orgNS && len(del.DeleteOptions.DryRun) == 0 {
			return true, nil, apierrors.NewInternalError(errors.New("etcd unavailable"))
		}
		return false, nil, nil
	})

	text, isErr := f.call(t, ToolMoveAgent, map[string]any{"organization": "payments", "name": "sre", "to": "public"})
	require.True(t, isErr, text)
	assert.Equal(t, "backend_error: delete HelmRelease "+orgNS+"/sre: Internal error occurred: etcd unavailable. The agent sre is now in both namespaces of organization payments: its HelmRelease was created in "+pubNS+", and the delete of its HelmRelease in "+orgNS+" failed. Finish the move with delete_agent, organization payments, name sre; move_agent refuses the agent while it is in "+pubNS, text)
	assert.NotNil(t, f.get(t, hrGVR, orgNS, "sre"))
	assert.NotNil(t, f.get(t, hrGVR, pubNS, "sre"))

	text, isErr = f.call(t, ToolMoveAgent, map[string]any{"organization": "payments", "name": "sre", "to": "public"})
	require.True(t, isErr, text)
	assert.True(t, strings.HasPrefix(text, "conflict: HelmRelease "+pubNS+"/sre already exists"), text)
}

// A source that changes after the move read it is never deleted for a copy
// of its old values: the delete is made only while the release is the one
// read, the API server refuses it otherwise, and the answer says that the
// target holds the values as read and the source was kept.
func TestAMoveKeepsASourceThatChangedAfterItWasRead(t *testing.T) {
	f, _, _ := moveFixture(t)
	createAgent(t, f, false, nil)
	hr := f.get(t, hrGVR, orgNS, "sre")
	hr.SetResourceVersion("1")
	require.NoError(t, f.dyn.Tracker().Update(hrGVR, hr, orgNS))
	// Another admin changes the source while the target is written.
	f.dyn.PrependReactor("create", "helmreleases", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if c := a.(k8stesting.CreateActionImpl); c.GetNamespace() == pubNS && len(c.CreateOptions.DryRun) == 0 {
			changed := f.get(t, hrGVR, orgNS, "sre")
			require.NoError(t, unstructured.SetNestedField(changed.Object, "changed", "spec", "values", "agent", "description"))
			changed.SetResourceVersion("2")
			require.NoError(t, f.dyn.Tracker().Update(hrGVR, changed, orgNS))
		}
		return false, nil, nil
	})
	// The API server's precondition on a delete.
	f.dyn.PrependReactor("delete", "helmreleases", func(a k8stesting.Action) (bool, runtime.Object, error) {
		del := a.(k8stesting.DeleteActionImpl)
		live, err := f.dyn.Tracker().Get(hrGVR, del.GetNamespace(), del.GetName())
		if pre := del.DeleteOptions.Preconditions; err == nil && pre != nil && pre.ResourceVersion != nil && *pre.ResourceVersion != live.(*unstructured.Unstructured).GetResourceVersion() {
			return true, nil, apierrors.NewConflict(hrGVR.GroupResource(), del.GetName(), errors.New("the ResourceVersion in the precondition does not match"))
		}
		return false, nil, nil
	})

	text, isErr := f.call(t, ToolMoveAgent, map[string]any{"organization": "payments", "name": "sre", "to": "public"})
	require.True(t, isErr, text)
	assert.Contains(t, text, "The source changed after the move read it, so it was kept")
	assert.Equal(t, "changed", releaseValues(t, f, orgNS)["agent"].(map[string]any)["description"], "the newer source survives")
	assert.NotNil(t, f.get(t, hrGVR, pubNS, "sre"))
}

// applyAgent makes the agent sre one that Flux applied from git: in the
// organization namespace from its content path, in the public namespace from
// its public path. Its release carries the labels of the Kustomization named
// after its namespace, which the caller may not read, as an organization's
// members may not.
func applyAgent(t *testing.T, f *orgFixture, public bool) {
	t.Helper()
	if public {
		applyPublicAgent(t, f)
		return
	}
	createAgent(t, f, false, nil)
	hr := f.get(t, hrGVR, orgNS, "sre")
	hr.SetLabels(fromGitLabels(orgNS))
	require.NoError(t, f.dyn.Tracker().Update(hrGVR, hr, orgNS))
	f.dyn.PrependReactor("get", "kustomizations", func(a k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: "kustomize.toolkit.fluxcd.io", Resource: "kustomizations"}, orgNS, errors.New("RBAC: access denied"))
	})
}

// privateAgentInGit is the agent sre in the content path, as a merged
// create_agent left it.
func privateAgentInGit() map[string][]byte {
	return map[string][]byte{
		contentKustomization: []byte("resources:\n  - agent-manager\n"),
		paymentsPath + "/agent-manager/kustomization.yaml": []byte("resources:\n  - sre.yaml\n"),
		paymentsPath + "/agent-manager/sre.yaml":           []byte("apiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata:\n  name: sre\n"),
	}
}

// In mode commit a move is one pull request, in both directions: it adds the
// release's file under agent-manager's directory of the target's path (the
// public path, or the content path) and removes the source's. The content
// path's kustomization.yaml never lists public, and nothing is written live.
func TestAMoveInModeCommitIsOnePullRequest(t *testing.T) {
	for _, tc := range []struct {
		to           string
		public       bool
		base         map[string][]byte
		from, target string
		targetNS     string
	}{
		{to: "public", base: privateAgentInGit(), from: paymentsPath, target: publicPath, targetNS: pubNS},
		{to: "private", public: true, base: publicAgentInGit(), from: publicPath, target: paymentsPath, targetNS: orgNS},
	} {
		t.Run(tc.to, func(t *testing.T) {
			f, fake := publicCommitFixture(t, tc.base, orgChartSource())
			applyAgent(t, f, tc.public)
			clearActions(f)

			text, isErr := f.call(t, ToolMoveAgent, map[string]any{"organization": "payments", "name": "sre", "to": tc.to, "mode": "commit"})
			require.False(t, isErr, text)
			require.Len(t, fake.PullRequests(), 1)
			head := fake.Files(mcRepo, fake.PullRequests()[0].Head)
			main := fake.Files(mcRepo, "main")
			added, removed := tc.target+"/agent-manager/sre.yaml", tc.from+"/agent-manager/sre.yaml"
			require.Contains(t, head, added)
			assert.Equal(t, tc.targetNS, parseFile(t, head[added]).GetNamespace())
			assert.Contains(t, main, removed)
			assert.NotContains(t, head, removed)
			assert.Subset(t, commitFiles(t, text), []string{added, removed})
			assert.NotContains(t, string(head[contentKustomization]), "public", "the content path's kustomization.yaml never lists public")
			assert.Empty(t, liveWrites(f), "nothing is written live")
			assert.NotNil(t, f.get(t, hrGVR, map[bool]string{false: orgNS, true: pubNS}[tc.public], "sre"), "the source stays until the merge")

			// A second move while its pull request is open adds to it: the
			// head holds the target's file that the move writes and lacks the
			// source's, as the pull request's first commit left them, and the
			// checks of both files on the head let it go on.
			text, isErr = f.call(t, ToolMoveAgent, map[string]any{"organization": "payments", "name": "sre", "to": tc.to, "mode": "commit"})
			require.False(t, isErr, text)
			require.Len(t, fake.PullRequests(), 1)
		})
	}
}

// A second move in mode commit while its pull request is open adds to that
// pull request's head, and its file checks run again on one commit of that
// head before the commit (giantswarm/agent-manager#541): the source's
// release file, which the move's other commit reads, the target's file,
// which the move writes, and the content path's kustomization file, which a
// write into the public path needs. A head that fails one is refused, and
// nothing is committed.
func TestASecondMoveInModeCommitChecksTheHeadOfItsPullRequest(t *testing.T) {
	sourceFile := paymentsPath + "/agent-manager/sre.yaml"
	targetFile := publicPath + "/agent-manager/sre.yaml"
	for _, tc := range []struct {
		name string
		// edit is a person's change of the head, given main's files and
		// the head's: a path and its content, nil to remove it.
		edit    func(main, head map[string][]byte) map[string][]byte
		refused func(head string) string
	}{
		{"the source's release file of two documents", func(main, _ map[string][]byte) map[string][]byte {
			return map[string][]byte{sourceFile: []byte(string(main[sourceFile]) + "\n---\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: settings\n")}
		}, func(head string) string {
			return "conflict: " + sourceFile + " in " + mcRepo.String() + " on " + head + " holds 2 YAML documents"
		}},
		{"another target file", func(_, head map[string][]byte) map[string][]byte {
			return map[string][]byte{targetFile: []byte(string(head[targetFile]) + "# edited\n")}
		}, func(head string) string {
			return "conflict: " + targetFile + " in " + mcRepo.String() + " on " + head + ", the head of the open pull request that this move adds to, holds another file than the one the move writes"
		}},
		{"a content path without a kustomization file", func(_, _ map[string][]byte) map[string][]byte {
			return map[string][]byte{contentKustomization: nil}
		}, func(string) string {
			return "conflict: the content path " + paymentsPath + " in " + mcRepo.String() + " has no kustomization file"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, fake := publicCommitFixture(t, privateAgentInGit(), orgChartSource())
			applyAgent(t, f, false)
			args := map[string]any{"organization": "payments", "name": "sre", "to": "public", "mode": "commit"}
			text, isErr := f.call(t, ToolMoveAgent, args)
			require.False(t, isErr, text)
			require.Len(t, fake.PullRequests(), 1)
			pr := fake.PullRequests()[0]
			require.NoError(t, fake.Commit(t.Context(), mcRepo, pr.Head, "a person edits the pull request", tc.edit(fake.Files(mcRepo, "main"), fake.Files(mcRepo, pr.Head))))
			before, err := fake.Head(t.Context(), mcRepo, pr.Head)
			require.NoError(t, err)

			text, isErr = f.call(t, ToolMoveAgent, args)
			require.True(t, isErr, text)
			assert.True(t, strings.HasPrefix(text, tc.refused(pr.Head)), text)
			after, err := fake.Head(t.Context(), mcRepo, pr.Head)
			require.NoError(t, err)
			assert.Equal(t, before, after, "nothing is committed on the head")
			assert.Len(t, fake.PullRequests(), 1)
		})
	}
}

// In mode commit git is the source of an agent's values: a move writes the
// values of the source's file in git to the target, so a change merged there
// that Flux has not applied to the live release yet moves too.
func TestAMoveInModeCommitKeepsTheValuesInGit(t *testing.T) {
	f, fake := publicCommitFixture(t, privateAgentInGit(), orgChartSource())
	applyAgent(t, f, false)
	merged := releaseValues(t, f, orgNS)
	require.NoError(t, unstructured.SetNestedField(merged, "merged in git", "agent", "description"))
	file, err := yaml.Marshal(map[string]any{"apiVersion": "helm.toolkit.fluxcd.io/v2", "kind": "HelmRelease", "metadata": map[string]any{"name": "sre", "namespace": orgNS}, "spec": map[string]any{"values": merged}})
	require.NoError(t, err)
	require.NoError(t, fake.Commit(t.Context(), mcRepo, "main", "a merged change", map[string][]byte{paymentsPath + "/agent-manager/sre.yaml": file}))

	text, isErr := f.call(t, ToolMoveAgent, map[string]any{"organization": "payments", "name": "sre", "to": "public", "mode": "commit"})
	require.False(t, isErr, text)
	require.Len(t, fake.PullRequests(), 1)
	moved := parseFile(t, fake.Files(mcRepo, fake.PullRequests()[0].Head)[publicPath+"/agent-manager/sre.yaml"])
	description, _, _ := unstructured.NestedString(moved.Object, "spec", "values", "agent", "description")
	assert.Equal(t, "merged in git", description, "the target has the values of the source's file in git")
	assert.NotEqual(t, "merged in git", releaseValues(t, f, orgNS)["agent"].(map[string]any)["description"], "the live release lacks the change")
}

// A release of another name than its agent's moves to a release named after
// the agent, as a create names it: the target's file in mode commit is
// named so, and the source's file of the release's name is removed.
func TestAMoveInModeCommitNamesTheTargetAfterTheAgent(t *testing.T) {
	values := map[string]any{"agent": map[string]any{"name": "sre"}, "modelConfig": map[string]any{"name": "own"}, "toolset": []any{"preset:read-only"}}
	hr := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "helm.toolkit.fluxcd.io/v2", "kind": "HelmRelease",
		"metadata": map[string]any{"name": "sre-release", "namespace": orgNS},
		"spec":     map[string]any{"chartRef": map[string]any{"kind": "OCIRepository", "name": "agent"}, "values": values},
	}}
	file, err := yaml.Marshal(hr.Object)
	require.NoError(t, err)
	live := hr.DeepCopy()
	live.SetLabels(fromGitLabels(orgNS))
	agent := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "api.kagent.dev/v1alpha3", "kind": "Agent",
		"metadata": map[string]any{"name": "sre", "namespace": orgNS, "labels": map[string]any{agents.HelmReleaseNameLabel: "sre-release", agents.HelmReleaseNamespaceLabel: orgNS}},
	}}
	f, fake := publicCommitFixture(t, map[string][]byte{
		contentKustomization: []byte("resources:\n  - agent-manager\n"),
		paymentsPath + "/agent-manager/kustomization.yaml": []byte("resources:\n  - sre-release.yaml\n"),
		paymentsPath + "/agent-manager/sre-release.yaml":   file,
	}, orgChartSource(), live, agent)
	f.dyn.PrependReactor("get", "kustomizations", func(a k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: "kustomize.toolkit.fluxcd.io", Resource: "kustomizations"}, orgNS, errors.New("RBAC: access denied"))
	})

	text, isErr := f.call(t, ToolMoveAgent, map[string]any{"organization": "payments", "name": "sre", "to": "public", "mode": "commit"})
	require.False(t, isErr, text)
	require.Len(t, fake.PullRequests(), 1)
	head := fake.Files(mcRepo, fake.PullRequests()[0].Head)
	require.Contains(t, head, publicPath+"/agent-manager/sre.yaml")
	assert.Equal(t, "sre", parseFile(t, head[publicPath+"/agent-manager/sre.yaml"]).GetName())
	assert.NotContains(t, head, publicPath+"/agent-manager/sre-release.yaml")
	assert.NotContains(t, head, paymentsPath+"/agent-manager/sre-release.yaml")
}

// In mode commit a target whose path in git holds the agent's file already,
// though no release of it runs, is refused as a name the target holds: the
// move never overwrites it. No pull request is opened.
func TestAMoveInModeCommitRefusesATargetFileInGit(t *testing.T) {
	base := privateAgentInGit()
	maps.Copy(base, map[string][]byte{publicPath + "/agent-manager/sre.yaml": []byte("apiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata:\n  name: sre\n")})
	f, fake := publicCommitFixture(t, base, orgChartSource())
	applyAgent(t, f, false)

	text, isErr := f.call(t, ToolMoveAgent, map[string]any{"organization": "payments", "name": "sre", "to": "public", "mode": "commit"})
	require.True(t, isErr, text)
	assert.True(t, strings.HasPrefix(text, "conflict: "+publicPath+"/agent-manager/sre.yaml in "+mcRepo.String()+" on main already holds the agent's file"), text)
	assert.Empty(t, fake.PullRequests())
}

// A move in mode commit writes the public path, so it is refused, as every
// public write is, while the content path has no kustomization file; nothing
// is written.
func TestAMoveInModeCommitNeedsAKustomizationInTheContentPath(t *testing.T) {
	base := privateAgentInGit()
	base[contentKustomization] = nil
	f, fake := publicCommitFixture(t, base, orgChartSource())
	applyAgent(t, f, false)

	text, isErr := f.call(t, ToolMoveAgent, map[string]any{"organization": "payments", "name": "sre", "to": "public", "mode": "commit"})
	require.True(t, isErr, text)
	assert.True(t, strings.HasPrefix(text, "conflict: the content path "+paymentsPath+" in "+mcRepo.String()+" has no kustomization file"), text)
	assert.Empty(t, fake.PullRequests())
}

// Flux applies a move's merge with its own identity, so a move in mode
// commit asks the target's cluster first whether the caller may write the
// release there (giantswarm/giantswarm#39756): a caller whose RBAC refuses
// HelmReleases in the target namespace gets forbidden, naming the release,
// and no pull request, in a dry run or not.
func TestAMoveInModeCommitChecksTheCallerInTheTarget(t *testing.T) {
	for _, dryRun := range []bool{true, false} {
		f, fake := publicCommitFixture(t, privateAgentInGit(), orgChartSource())
		applyAgent(t, f, false)
		clearActions(f)
		f.deny = func(ns, verb, resource, _ string) bool {
			return ns == pubNS && verb == "patch" && resource == "helmreleases"
		}

		text, isErr := f.call(t, ToolMoveAgent, map[string]any{"organization": "payments", "name": "sre", "to": "public", "mode": "commit", "dryRun": dryRun})
		require.True(t, isErr, text)
		assert.Contains(t, text, "apply HelmRelease "+pubNS+"/sre")
		assert.Contains(t, text, "commit mode opens the pull request only for a change the cluster accepts from you")
		assert.Empty(t, fake.PullRequests())
	}
}

// A move in mode commit also asks the source's cluster whether the caller
// may delete the release there: the merge prunes it with Flux's identity
// where the source's Kustomization prunes, and agent-platform-operator makes
// an organization's Kustomization with prune, also where the caller may not
// read it. A caller whose RBAC refuses that gets forbidden, naming the
// release, and no pull request, in a dry run or not.
func TestAMoveInModeCommitChecksTheCallerInTheSource(t *testing.T) {
	for _, dryRun := range []bool{true, false} {
		f, fake := publicCommitFixture(t, privateAgentInGit(), orgChartSource())
		applyAgent(t, f, false)
		clearActions(f)
		f.deny = func(ns, verb, resource, _ string) bool {
			return ns == orgNS && verb == "delete" && resource == "helmreleases"
		}

		text, isErr := f.call(t, ToolMoveAgent, map[string]any{"organization": "payments", "name": "sre", "to": "public", "mode": "commit", "dryRun": dryRun})
		require.True(t, isErr, text)
		assert.Contains(t, text, "prune HelmRelease "+orgNS+"/sre")
		assert.Contains(t, text, "commit mode opens the pull request only for a change the cluster accepts from you")
		assert.Empty(t, fake.PullRequests())
	}
}
