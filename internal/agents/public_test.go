package agents

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	"github.com/giantswarm/agent-manager/internal/approvalgrants"
	apiv1alpha1 "github.com/giantswarm/agent-manager/internal/kagent/gen/kagent/api/v1alpha1"
	"github.com/giantswarm/agent-manager/internal/kube/kubetest"
)

// publicNS is the public namespace of the organization acme.
const publicNS = "public-agents-acme"

// publicAgent seeds the agent triage in acme's public namespace: its
// release, which carries an Allow and a recorded grant, its Agent and its
// RemoteMCPServer, which carries server:github and the merge tool. The
// release's tool list has more, the selectors not yet rendered. It answers
// the release.
func (a *approvalFixture) publicAgent(t *testing.T, more ...string) *unstructured.Unstructured {
	t.Helper()
	withTenants(a.fixture, &fakeTenants{namespaces: []string{publicNS}, owners: map[string]string{publicNS: "acme"}, public: map[string]string{publicNS: "acme"}})
	tools := []any{"server:github", map[string]any{"tool:x_github_merge_pull_request": "Allow"}}
	for _, selector := range more {
		tools = append(tools, selector)
	}
	hr := helmRelease(publicNS, "triage", map[string]any{
		"agent": map[string]any{"name": "triage"}, "modelConfig": map[string]any{"name": "default-model-config"},
		"tools": tools,
	}, true, nil)
	hr.SetUID("uid-triage")
	hr.SetGeneration(3)
	mustCreate(t, a.fixture, hrGVR, hr)
	mustCreate(t, a.fixture, agentGVR, agentObject(publicNS, "triage", "triage", publicNS, true, true))
	mustCreate(t, a.fixture, serverGVR, remoteMCPServer(publicNS, "triage", "server:github", "tool:x_github_merge_pull_request"))
	a.grants.Put(approvalgrants.Agent{UID: "uid-triage", Namespace: publicNS, Name: "triage"},
		approvalgrants.Grant{Entry: "tool:x_github_merge_pull_request", Server: "github", ConnectorNamespace: "muster", ConnectorUID: "uid-github", GrantedBy: "dana@example.com", Generation: 3})
	return hr
}

// asEveryone makes the caller a person whom the public namespace admits and
// nothing more: agent-platform:platform-user there reads the Agents and
// RemoteMCPServers, and neither reads nor lists the HelmReleases.
func (a *approvalFixture) asEveryone() {
	a.denyListReleases = map[string]bool{publicNS: true}
	for _, verb := range []string{"get", "list"} {
		a.dyn.PrependReactor(verb, "helmreleases", func(act k8stesting.Action) (bool, runtime.Object, error) {
			if act.GetNamespace() == publicNS {
				return true, nil, forbiddenErr("helmreleases")
			}
			return false, nil, nil
		})
	}
}

// The grants store, which agent-manager reads with its own ServiceAccount,
// gives a person the public namespace admits no grant of an agent there:
// the listing attaches a grant only to the release the caller read, and
// list_approval_grants asks for the caller's list of the releases first.
func TestThePublicNamespaceShowsNoGrantToACallerWhoCannotReadItsReleases(t *testing.T) {
	a := newApprovalFixture(t, nil)
	a.publicAgent(t)
	a.asEveryone()

	listed, err := a.svc.ListPublic(dana(t), nil)
	require.NoError(t, err)
	require.Len(t, listed.Agents, 1)
	assert.Equal(t, "triage", listed.Agents[0].Name)
	assert.NotEmpty(t, listed.Agents[0].ReleaseWithheld)
	assert.Empty(t, listed.Agents[0].Grants)

	grants, err := a.svc.ListApprovalGrants(dana(t), "", "")
	require.NoError(t, err)
	for _, g := range grants.Grants {
		assert.NotEqual(t, publicNS, g.Agent.Namespace, "a listing across namespaces keeps out the public ones")
	}
	_, err = a.svc.ListApprovalGrants(dana(t), publicNS, "")
	require.ErrorIs(t, err, ErrForbidden)
}

// The tool approval reader, agent-manager's ServiceAccount, reads the release
// of a public agent for a person who may not, so that muster enforces its
// settings and grants. The start answers that person the toolset only where
// the agent's RemoteMCPServer, which the person reads, carries the same; a
// release whose tool list differs (a change not rendered yet) is withheld,
// and nothing of the release or its grants is in the answer. A caller who
// reads the release gets its toolset.
func TestTheApprovalReaderGivesAPublicAgentsStarterNothingTheyCannotRead(t *testing.T) {
	start := func(t *testing.T, everyone bool, more ...string) (*SessionStart, *approvalFixture) {
		t.Helper()
		a := newApprovalFixture(t, nil)
		hr := a.publicAgent(t, more...)
		base, err := a.svc.kube.Client(dana(t))
		require.NoError(t, err)
		a.svc.cfg.ApprovalReader = saReader{Client: base, dyn: kubetest.NewDynamicClient(hr.DeepCopy())}
		if everyone {
			a.asEveryone()
		}
		svc, ctrl, _ := newBoundSessionFixtureWithService(t, a.fixture)
		svc.cfg.Bindings = a.bindings
		ctrl.ActorJWTProviders = []*apiv1alpha1.SessionProvider{musterProvider()}
		started, err := svc.StartSession(dana(t), StartSession{Namespace: publicNS, Name: "triage", Message: "hello"})
		require.NoError(t, err)
		require.NotEmpty(t, a.bindings.Bound)
		bound := a.bindings.Bound[len(a.bindings.Bound)-1].Binding
		require.NotNil(t, bound.Approval, "muster gets the release's settings")
		assert.NotEmpty(t, bound.Approval.Grants, "and its grant")
		assert.Equal(t, append([]string{"server:github", "tool:x_github_merge_pull_request"}, more...), bound.Toolset, "muster binds the release's tool list")
		return started, a
	}
	private := func(t *testing.T, started *SessionStart) {
		t.Helper()
		answer, err := json.Marshal(started)
		require.NoError(t, err)
		for _, read := range []string{"Allow", "uid-github", "uid-triage", "dana@example.com", "server:jira"} {
			assert.NotContains(t, string(answer), read, "the start answers nothing of the release or its grants")
		}
	}

	t.Run("the release's tool list is the live one", func(t *testing.T) {
		started, a := start(t, true)
		server, err := a.dyn.Resource(serverGVR).Namespace(publicNS).Get(context.Background(), "triage", metav1.GetOptions{})
		require.NoError(t, err, "the caller reads the agent's RemoteMCPServer")
		headers, _, _ := unstructured.NestedSlice(server.Object, "spec", "headersFrom")
		require.Len(t, headers, 1)
		assert.Equal(t, "server:github,tool:x_github_merge_pull_request", headers[0].(map[string]any)["value"])
		assert.Equal(t, []string{"server:github", "tool:x_github_merge_pull_request"}, started.Toolset)
		assert.Empty(t, started.ToolsetWithheld)
		private(t, started)
	})
	t.Run("a release the caller may not read, whose tool list differs", func(t *testing.T) {
		started, _ := start(t, true, "server:jira")
		assert.Nil(t, started.Toolset)
		assert.Contains(t, started.ToolsetWithheld, "HelmRelease "+publicNS+"/triage, which you may not read")
		private(t, started)
	})
	t.Run("a caller who reads the release", func(t *testing.T) {
		started, _ := start(t, false, "server:jira")
		assert.Equal(t, []string{"server:github", "tool:x_github_merge_pull_request", "server:jira"}, started.Toolset)
		assert.Empty(t, started.ToolsetWithheld)
	})
}

// Mode commit does not write an agent of a public namespace yet: every write
// tool refuses it before anything is written, also where the configuration
// names the namespace, and the content path of the organization namespace
// is never asked for.
func TestModeCommitIsRefusedForAPublicNamespace(t *testing.T) {
	for _, configured := range []bool{false, true} {
		a := newApprovalFixture(t, nil)
		a.publicAgent(t)
		if configured {
			a.svc.cfg.ManagedNamespaces = append(a.svc.cfg.ManagedNamespaces, publicNS)
		}
		a.svc.cfg.GitHub = func(string) (GitHubRemote, error) { return nil, assert.AnError }
		a.svc.cfg.GitHubUser = func(context.Context) (*GitHubUserAccessToken, error) { return nil, assert.AnError }
		contentAsked := false
		a.svc.cfg.OrganizationContent = func(context.Context, string) (OrganizationNamespace, bool, error) {
			contentAsked = true
			return OrganizationNamespace{}, false, nil
		}
		require.True(t, a.svc.CommitAvailable(), "mode commit is offered on the installation")
		commit := WriteOptions{Mode: ModeCommit}
		explicit := WriteOptions{Mode: ModeCommit, Repository: "giantswarm/fleet", Branch: "main", Path: "acme"}
		in := Location{Namespace: publicNS}
		a.dyn.ClearActions()

		const want = "mode commit does not write the public namespace " + publicNS + " yet (a later release adds it): use mode apply; nothing was written"
		_, err := a.svc.Create(dana(t), Spec{Location: in, Name: "fresh", ModelConfig: "default-model-config", Toolset: []string{"preset:read-only"}, WriteOptions: explicit})
		require.ErrorIs(t, err, ErrUnsupported, "configured: %v", configured)
		assert.Contains(t, err.Error(), want)
		_, err = a.svc.ValidateCreate(dana(t), Spec{Location: in, Name: "fresh", ModelConfig: "default-model-config", Toolset: []string{"preset:read-only"}, WriteOptions: commit})
		assert.ErrorIs(t, err, ErrUnsupported)
		_, err = a.svc.UpdateAs(dana(t), "update_agent", Update{Location: in, Name: "triage", Description: new("public"), WriteOptions: commit})
		assert.ErrorIs(t, err, ErrUnsupported)
		_, err = a.svc.ValidateUpdate(dana(t), Update{Location: in, Name: "triage", Description: new("public"), WriteOptions: commit})
		assert.ErrorIs(t, err, ErrUnsupported)
		_, err = a.svc.SetApproval(dana(t), SetApproval{Location: in, Name: "triage", Default: new("Ask"), WriteOptions: commit})
		assert.ErrorIs(t, err, ErrUnsupported)
		_, err = a.svc.Delete(dana(t), in, "triage", false, explicit)
		assert.ErrorIs(t, err, ErrUnsupported)

		assert.False(t, contentAsked, "the organization's content path is never asked for")
		for _, act := range a.dyn.Actions() {
			assert.Contains(t, []string{"get", "list", "watch"}, act.GetVerb(), "nothing is written, not even a dry run: %s %s", act.GetVerb(), act.GetResource().Resource)
		}
	}
}
