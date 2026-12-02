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
// RemoteMCPServer. It answers the release.
func (a *approvalFixture) publicAgent(t *testing.T) *unstructured.Unstructured {
	t.Helper()
	withTenants(a.fixture, &fakeTenants{namespaces: []string{publicNS}, owners: map[string]string{publicNS: "acme"}, public: map[string]string{publicNS: "acme"}})
	hr := helmRelease(publicNS, "triage", map[string]any{
		"agent": map[string]any{"name": "triage"}, "modelConfig": map[string]any{"name": "default-model-config"},
		"tools": []any{"server:github", map[string]any{"tool:x_github_merge_pull_request": "Allow"}},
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
// settings and grants. The start answers that person only the toolset the
// agent's RemoteMCPServer carries, which the person reads.
func TestTheApprovalReaderGivesAPublicAgentsStarterNothingTheyCannotRead(t *testing.T) {
	a := newApprovalFixture(t, nil)
	hr := a.publicAgent(t)
	sa := kubetest.NewDynamicClient(hr.DeepCopy())
	base, err := a.svc.kube.Client(dana(t))
	require.NoError(t, err)
	a.svc.cfg.ApprovalReader = saReader{Client: base, dyn: sa}
	a.asEveryone()

	svc, ctrl, _ := newBoundSessionFixtureWithService(t, a.fixture)
	svc.cfg.Bindings = a.bindings
	ctrl.ActorJWTProviders = []*apiv1alpha1.SessionProvider{musterProvider()}
	started, err := svc.StartSession(dana(t), StartSession{Namespace: publicNS, Name: "triage", Message: "hello"})
	require.NoError(t, err)

	require.NotEmpty(t, a.bindings.Bound)
	bound := a.bindings.Bound[len(a.bindings.Bound)-1].Binding
	require.NotNil(t, bound.Approval, "muster gets the release's settings")
	assert.NotEmpty(t, bound.Approval.Grants, "and its grant")

	server, err := base.Dynamic().Resource(serverGVR).Namespace(publicNS).Get(context.Background(), "triage", metav1.GetOptions{})
	require.NoError(t, err, "the caller reads the agent's RemoteMCPServer")
	headers, _, _ := unstructured.NestedSlice(server.Object, "spec", "headersFrom")
	require.Len(t, headers, 1)
	assert.Equal(t, "server:github,tool:x_github_merge_pull_request", headers[0].(map[string]any)["value"])
	assert.Equal(t, []string{"server:github", "tool:x_github_merge_pull_request"}, started.Toolset)
	answer, err := json.Marshal(started)
	require.NoError(t, err)
	for _, read := range []string{"Allow", "uid-github", "uid-triage", "dana@example.com"} {
		assert.NotContains(t, string(answer), read, "the start answers nothing of the release or its grants")
	}
}

// Mode commit does not write an agent of a public namespace yet: every write
// tool refuses it before anything is read or written, and the content path
// of the organization namespace is never its target.
func TestModeCommitIsRefusedForAPublicNamespace(t *testing.T) {
	a := newApprovalFixture(t, nil)
	a.publicAgent(t)
	a.svc.cfg.GitHub = func(string) (GitHubRemote, error) { return nil, assert.AnError }
	a.svc.cfg.GitHubUser = func(context.Context) (*GitHubUserAccessToken, error) { return nil, assert.AnError }
	contentAsked := false
	a.svc.cfg.OrganizationContent = func(context.Context, string) (OrganizationNamespace, bool, error) {
		contentAsked = true
		return OrganizationNamespace{}, false, nil
	}
	require.True(t, a.svc.CommitAvailable(), "mode commit is offered on the installation")
	commit := WriteOptions{Mode: ModeCommit}
	in := Location{Namespace: publicNS}
	a.dyn.ClearActions()

	const want = "mode commit does not write the public namespace " + publicNS + " yet (a later release adds it): use mode apply; nothing was written"
	_, err := a.svc.Create(dana(t), Spec{Location: in, Name: "fresh", ModelConfig: "default-model-config", Toolset: []string{"preset:read-only"}, WriteOptions: commit})
	require.ErrorIs(t, err, ErrUnsupported)
	assert.Contains(t, err.Error(), want)
	_, err = a.svc.ValidateCreate(dana(t), Spec{Location: in, Name: "fresh", ModelConfig: "default-model-config", Toolset: []string{"preset:read-only"}, WriteOptions: commit})
	assert.ErrorIs(t, err, ErrUnsupported)
	_, err = a.svc.UpdateAs(dana(t), "update_agent", Update{Location: in, Name: "triage", Description: new("public"), WriteOptions: commit})
	assert.ErrorIs(t, err, ErrUnsupported)
	_, err = a.svc.ValidateUpdate(dana(t), Update{Location: in, Name: "triage", Description: new("public"), WriteOptions: commit})
	assert.ErrorIs(t, err, ErrUnsupported)
	_, err = a.svc.SetApproval(dana(t), SetApproval{Location: in, Name: "triage", Default: new("Ask"), WriteOptions: commit})
	assert.ErrorIs(t, err, ErrUnsupported)
	_, err = a.svc.Delete(dana(t), in, "triage", false, commit)
	assert.ErrorIs(t, err, ErrUnsupported)

	assert.False(t, contentAsked, "the organization's content path is never asked for")
	for _, act := range a.dyn.Actions() {
		assert.Contains(t, []string{"get", "list", "watch"}, act.GetVerb(), "nothing is written, not even a dry run: %s %s", act.GetVerb(), act.GetResource().Resource)
	}
}
