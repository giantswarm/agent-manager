package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	apov1alpha1 "github.com/giantswarm/agent-platform-operator/api/v1alpha1"
	orgv1alpha1 "github.com/giantswarm/organization-operator/api/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stesting "k8s.io/client-go/testing"

	"github.com/giantswarm/agent-manager/internal/agents"
	"github.com/giantswarm/agent-manager/internal/chart"
	"github.com/giantswarm/agent-manager/internal/idtoken"
	"github.com/giantswarm/agent-manager/internal/kagent"
	apiv1alpha1 "github.com/giantswarm/agent-manager/internal/kagent/gen/kagent/api/v1alpha1"
	"github.com/giantswarm/agent-manager/internal/kagent/kagenttest"
	"github.com/giantswarm/agent-manager/internal/muster"
	"github.com/giantswarm/agent-manager/internal/organizations"
	"github.com/giantswarm/agent-manager/internal/tags/tagstest"
)

// pubNS is the public namespace of the organization payments.
const pubNS = "public-agents-payments"

var musterGVR = schema.GroupVersionResource{Group: "muster.giantswarm.io", Version: "v1alpha1", Resource: "mcpservers"}

// errForbiddenRead is RBAC's refusal of a read.
var errForbiddenRead = errors.New("RBAC: access denied")

// publicLabels are the labels agent-platform-operator puts on the public
// namespace of organization: its name and UID, and the space label.
func publicLabels(organization string) map[string]string {
	return map[string]string{apov1alpha1.OrganizationLabel: organization, apov1alpha1.OrganizationUIDLabel: "uid-" + organization, organizations.SpaceLabel: organizations.SpacePublic}
}

// reportPublic makes the Organization name report its public namespace ns,
// as agent-platform-operator does in status.capabilities.agentPlatform.
func reportPublic(t *testing.T, f *orgFixture, name, ns string) {
	t.Helper()
	org := f.get(t, orgGVR, "", name)
	require.NotNil(t, org)
	require.NoError(t, unstructured.SetNestedField(org.Object, ns, "status", "capabilities", "agentPlatform", "publicNamespace"))
	require.NoError(t, f.dyn.Tracker().Update(orgGVR, org, ""))
}

// addNamespace adds the namespace ns with labels to what agent-manager's
// ServiceAccount finds.
func addNamespace(t *testing.T, f *orgFixture, ns string, labels map[string]string) {
	t.Helper()
	_, err := f.sa.CoreV1().Namespaces().Create(t.Context(), namespace(ns, labels), metav1.CreateOptions{})
	require.NoError(t, err)
}

// in is obj in namespace ns.
func in(obj *unstructured.Unstructured, ns string) *unstructured.Unstructured {
	out := obj.DeepCopy()
	out.SetNamespace(ns)
	return out
}

// newPublicFixture is the organization fixture with the agent tools, where
// payments reports its public namespace pubNS, labelled as the operator
// labels it, and has the model own in both of its namespaces.
func newPublicFixture(t *testing.T, objs ...runtime.Object) *orgFixture {
	t.Helper()
	f := newOrgFixture(t, append([]runtime.Object{ownModel(), in(ownModel(), pubNS)}, objs...)...)
	reportPublic(t, f, "payments", pubNS)
	addNamespace(t, f, pubNS, publicLabels("payments"))
	withAgentTools(t, f)
	return f
}

// createSRE creates the agent sre in payments' organization namespace and in
// its public namespace.
func createSRE(t *testing.T, f *orgFixture) {
	t.Helper()
	for _, public := range []bool{false, true} {
		text, isErr := f.call(t, ToolCreateAgent, map[string]any{"organization": "payments", "public": public, "name": "sre", "modelConfig": "own", "toolset": []string{"preset:read-only"}})
		require.False(t, isErr, text)
	}
	require.NotNil(t, f.get(t, hrGVR, orgNS, "sre"))
	require.NotNil(t, f.get(t, hrGVR, pubNS, "sre"))
}

// touched are the namespaces the caller's requests went to since the
// actions were cleared: every read and write, and every access review.
func touched(f *orgFixture) map[string]bool {
	out := map[string]bool{}
	for _, a := range f.dyn.Actions() {
		if a.GetNamespace() != "" {
			out[a.GetNamespace()] = true
		}
	}
	for _, a := range f.typed.Actions() {
		if create, ok := a.(k8stesting.CreateAction); ok {
			if review, ok := create.GetObject().(*authorizationv1.SelfSubjectAccessReview); ok {
				if ns := review.Spec.ResourceAttributes.Namespace; ns != "" {
					out[ns] = true
				}
				continue
			}
		}
		if a.GetNamespace() != "" {
			out[a.GetNamespace()] = true
		}
	}
	return out
}

func clearActions(f *orgFixture) {
	f.dyn.ClearActions()
	f.typed.ClearActions()
}

// publicCallArgs are the arguments, besides organization and public, each
// tool needs for a call that succeeds.
var publicCallArgs = map[string]map[string]any{
	ToolGetAgent:                      {"name": "sre"},
	ToolCreateAgent:                   {"name": "fresh", "modelConfig": "own", "toolset": []string{"preset:read-only"}},
	ToolValidateAgent:                 {"name": "fresh", "modelConfig": "own", "toolset": []string{"preset:read-only"}},
	ToolUpdateAgent:                   {"name": "sre", "description": "shared"},
	ToolUpdateAgentAccess:             {"name": "sre", "egress": []any{}},
	ToolSetAgentApproval:              {"name": "sre", "default": "Ask"},
	ToolDeleteAgent:                   {"name": "sre"},
	ToolGetAgentStatus:                {"name": "sre"},
	ToolListSessions:                  {"name": "sre"},
	ToolStartSession:                  {"name": "sre"},
	ToolSetOrganizationModel:          {"name": "claude", "displayName": "Claude"},
	ToolSetOrganizationConnector:      {"name": "gh", "url": "https://mcp.example.com/mcp", "noCredential": true},
	ToolSetOrganizationEgress:         {"name": "apis", "destinations": []any{map[string]any{"origin": "https://api.example.com"}}},
	ToolReplaceOrganizationCredential: {"secret": "tenant-credential-claude", "key": "apiKey"}, // #nosec G101 -- a Secret's name and key, no value
	ToolDeleteOrganizationObject:      {"kind": "connector", "name": "gh"},
	ToolAddOrganizationMember:         {"role": "user", "group": "g"},
	ToolRemoveOrganizationMember:      {"group": "g"},
}

// approvalChart is the agent chart with tool approval settings: tools and
// default.
type approvalChart struct{ embeddedChart }

func (approvalChart) Schema(context.Context) chart.Schema {
	s := chart.EmbeddedSchema()
	doc := runtime.DeepCopyJSONValue(s.Document).(map[string]any)
	props := doc["properties"].(map[string]any)
	props[agents.ToolsValuesKey] = map[string]any{"type": "array", "maxItems": float64(agents.MaxToolEntries)}
	props[agents.DefaultValuesKey] = map[string]any{"type": "string", "enum": []any{"Allow", "Ask", "Block"}}
	s.Document = doc
	return s
}

// sendingBinder is muster's session bindings, with agent-manager's sender
// token: it takes an agent's approval settings with a binding.
type sendingBinder struct{}

func (sendingBinder) Bind(context.Context, string, muster.Binding) (muster.BindResult, error) {
	return muster.BindResult{}, nil
}
func (sendingBinder) Unbind(context.Context, string, string) error { return nil }
func (sendingBinder) SendsApproval() bool                          { return true }

// withSessionTools serves the agent tools with tool approval and the
// session tools over a kagent controller, as withAgentTools does, and
// answers the controller. A session tool calls it with the caller's IdP
// token (idtoken).
func withSessionTools(t *testing.T, f *orgFixture) *kagenttest.Controller {
	t.Helper()
	ctrl, conn := kagenttest.New(t)
	svc := agents.New(f.provider, approvalChart{}, nil, agents.InProcessPinner(pinner{}), agents.Config{
		DefaultNamespace: "kagent", Version: "test", Tags: tagstest.Rule(), Tenants: f.cfg.Namespaces, Sessions: kagent.NewClient(conn), Bindings: sendingBinder{},
	}, nil)
	f.srv = NewMCPServer(svc, "test", WithOrganizations(f.orgs), WithLifecycle(t.Context()))
	return ctrl
}

// Every tool that takes organization takes public too. With public: true it
// reads and writes the organization's public namespace, and the agent
// runtime's calls name an agent there; it never goes to the organization
// namespace, not even for an access review, though the same names exist
// there. A member tool refuses public before anything is read. The tools
// come from the registered schemas, so a new tool with organization is held
// to this too.
func TestPublicReachesThePublicNamespaceOnEveryTool(t *testing.T) {
	var names []string
	for name, tool := range newPublicFixture(t).srv.ListTools() {
		props := tool.Tool.InputSchema.Properties
		if _, ok := props[argOrganization]; !ok {
			continue
		}
		require.Contains(t, props, argPublic, "%s takes organization and not public", name)
		names = append(names, name)
	}
	slices.Sort(names)
	require.Len(t, names, 23, "the tools that take organization: %v", names)

	gh := connector("gh", "tenant-credential-gh", "token")
	for _, tool := range names {
		t.Run(tool, func(t *testing.T) {
			f := newPublicFixture(t, model("claude", false), in(model("claude", false), pubNS), gh, in(gh, pubNS))
			ctrl := withSessionTools(t, f)
			createSRE(t, f)
			clearActions(f)
			args := map[string]any{"organization": "payments", "public": true}
			for k, v := range publicCallArgs[tool] {
				args[k] = v
			}
			session := tool == ToolListSessions || tool == ToolStartSession
			if session {
				f.ctx = idtoken.ContextWith(f.ctx, "id-token-of-alice")
			}
			text, isErr := f.call(t, tool, args)
			seen := touched(f)
			assert.False(t, seen[orgNS], "%s with public: true went to the organization namespace: %s", tool, text)
			if why, refused := publicRefused[tool]; refused {
				require.True(t, isErr, text)
				assert.Equal(t, "invalid_request: "+tool+" does not take public: true: "+why+". Call it without public; nothing was read", text)
				assert.Empty(t, seen, "nothing is read")
				return
			}
			require.False(t, isErr, text)
			got := decode(t, text)
			assert.Equal(t, "payments", got["organization"], text)
			assert.Equal(t, true, got["public"], text)

			if session {
				var agentsCalled []string
				for _, call := range ctrl.Calls() {
					if r, ok := call.Request.(interface {
						GetAgent() *apiv1alpha1.ResourceReference
					}); ok {
						agentsCalled = append(agentsCalled, r.GetAgent().GetNamespace()+"/"+r.GetAgent().GetName())
					}
				}
				assert.Equal(t, []string{pubNS + "/sre"}, agentsCalled, "the agent runtime is asked about the public agent")
				return
			}
			read := false
			for _, a := range f.dyn.Actions() {
				read = read || a.GetNamespace() == pubNS
			}
			assert.True(t, read, "%s with public: true read or wrote nothing in the public namespace: %s", tool, text)
			switch tool {
			case ToolDeleteAgent:
				assert.Nil(t, f.get(t, hrGVR, pubNS, "sre"), "the public agent is deleted")
				assert.NotNil(t, f.get(t, hrGVR, orgNS, "sre"), "the organization namespace's agent of the same name stays")
			case ToolSetAgentApproval:
				def := func(ns string) any {
					v, _, _ := unstructured.NestedFieldCopy(f.get(t, hrGVR, ns, "sre").Object, "spec", "values", agents.DefaultValuesKey)
					return v
				}
				assert.Equal(t, "Ask", def(pubNS), "the public agent's approval default is written")
				assert.Nil(t, def(orgNS), "the organization namespace's agent of the same name is not changed")
			case ToolDeleteOrganizationObject:
				assert.Nil(t, f.get(t, connGVR, pubNS, "gh"), "the public connector is deleted")
				assert.NotNil(t, f.get(t, connGVR, orgNS, "gh"), "the organization namespace's connector of the same name stays")
			}
		})
	}
}

// A person whom the public namespace admits and who is no member of the
// organization reaches its public namespace and nothing else: without
// public, the organization answers not_found, as one that does not exist,
// and list_organizations does not list it. Nothing of the organization
// namespace is in the answers. The public namespace's organization is named
// to them when they name the namespace.
func TestAPersonWhoIsNoMemberReachesThePublicNamespaceOnly(t *testing.T) {
	f := newPublicFixture(t)
	createSRE(t, f)
	// agent-platform:platform-user in the public namespace: read and list
	// only. Nothing in the organization namespace, and no right on the
	// Organization.
	f.deny = func(ns, verb, resource, _ string) bool {
		return ns == orgNS || resource == "organizations" || ns == pubNS && verb != "list" && verb != "get"
	}

	text, isErr := f.call(t, ToolGetAgent, map[string]any{"organization": "payments", "public": true, "name": "sre"})
	require.False(t, isErr, text)
	got := decode(t, text)
	assert.Equal(t, "payments", got["organization"])
	assert.Equal(t, true, got["public"])
	assert.Equal(t, pubNS, got["namespace"])
	assert.NotContains(t, text, orgNS, "nothing of the organization namespace")

	text, isErr = f.call(t, ToolListAgents, map[string]any{"organization": "payments", "public": true})
	require.False(t, isErr, text)
	assert.Len(t, decode(t, text)["agents"], 1)
	assert.NotContains(t, text, orgNS)

	for tool, args := range map[string]map[string]any{
		ToolGetAgent:                  {"organization": "payments", "name": "sre"},
		ToolListOrganizationConnector: {"organization": "payments"},
	} {
		text, isErr = f.call(t, tool, args)
		require.True(t, isErr, text)
		assert.Equal(t, "not_found: organization payments not found; list_organizations lists yours", text, tool)
	}

	text, isErr = f.call(t, ToolListOrganizations, nil)
	require.False(t, isErr, text)
	assert.Empty(t, decode(t, text)["organizations"], "no person is a member of every organization")

	text, isErr = f.call(t, ToolGetAgent, map[string]any{"namespace": pubNS, "name": "sre"})
	require.True(t, isErr, text)
	assert.Equal(t, `invalid_request: namespace `+pubNS+` is the public namespace of organization payments: pass organization "payments" and public: true instead of namespace`, text)
}

// public is a boolean beside organization: without organization it is
// refused, list_agents aside, and so it is with namespace or cluster; a
// value that is not a boolean is refused, never read as false. Nothing is
// read or written.
func TestPublicIsRefusedWithoutOrganization(t *testing.T) {
	f := newPublicFixture(t, model("claude", true))
	clearActions(f)
	const needsOrganization = "invalid_request: public needs organization: public: true names the public namespace of the organization the organization argument names; nothing was read"
	for _, tc := range []struct {
		tool string
		args map[string]any
		want string
	}{
		{ToolGetAgent, map[string]any{"public": true, "name": "sre"}, needsOrganization},
		{ToolGetAgent, map[string]any{"organization": "payments", "public": true, "namespace": "kagent", "name": "sre"}, "invalid_request: public with namespace kagent: public: true names the organization's public namespace, which the organization decides; pass organization and public alone"},
		{ToolGetAgent, map[string]any{"organization": "payments", "public": true, "cluster": "wc1", "name": "sre"}, "invalid_request: public with cluster wc1: a public namespace has no workload clusters; pass organization and public alone"},
		{ToolGetAgent, map[string]any{"organization": "payments", "public": "yes", "name": "sre"}, "invalid_request: public must be true or false"},
		{ToolListApprovalGrants, map[string]any{"public": true}, needsOrganization},
		{ToolStartSession, map[string]any{"public": true, "name": "sre"}, needsOrganization},
		{ToolListOrganizationConnector, map[string]any{"public": true}, needsOrganization},
		{ToolSetOrganizationModel, map[string]any{"public": true, "name": "claude", "default": true}, needsOrganization},
		{ToolDeleteOrganizationObject, map[string]any{"public": true, "kind": "model", "name": "claude"}, needsOrganization},
		{ToolReplaceOrganizationCredential, map[string]any{"public": true, "secret": "tenant-credential-claude", "key": "apiKey"}, needsOrganization}, // #nosec G101 -- a Secret's name and key, no value
	} {
		text, isErr := f.call(t, tc.tool, tc.args)
		require.True(t, isErr, "%s %v: %s", tc.tool, tc.args, text)
		assert.Equal(t, tc.want, text, "%s %v", tc.tool, tc.args)
	}
	assert.Empty(t, f.dyn.Actions(), "nothing is read or written")
	assert.Empty(t, touched(f))
}

// Resolve takes the public namespace from the Organization's status and
// holds it to the labels agent-platform-operator puts on it: one not
// reported, missing, or labelled for another organization or space is not
// ready, and nothing is written. A call to the organization namespace holds
// it to the same rule: it never carries the space label.
func TestThePublicNamespaceIsNotReadyUntilItsLabelsMatch(t *testing.T) {
	const notReady = "conflict: organization payments is not ready yet: agent-platform-operator has not reported its public namespace (status.capabilities.agentPlatform.publicNamespace); nothing was written, try again shortly"
	for _, tc := range []struct {
		name   string
		report bool
		labels map[string]string
	}{
		{name: "not reported", labels: publicLabels("payments")},
		{name: "reported, and no such namespace", report: true},
		{name: "without the space label", report: true, labels: map[string]string{apov1alpha1.OrganizationLabel: "payments", apov1alpha1.OrganizationUIDLabel: "uid-payments"}},
		{name: "of another organization", report: true, labels: publicLabels("billing")},
		{name: "of an earlier organization of the same name", report: true, labels: func() map[string]string {
			l := publicLabels("payments")
			l[apov1alpha1.OrganizationUIDLabel] = "uid-earlier"
			return l
		}()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newOrgFixture(t, ownModel())
			if tc.report {
				reportPublic(t, f, "payments", pubNS)
			}
			if tc.labels != nil {
				addNamespace(t, f, pubNS, tc.labels)
			}
			withAgentTools(t, f)
			f.dyn.ClearActions()
			for tool, args := range map[string]map[string]any{
				ToolCreateAgent:              {"name": "sre", "modelConfig": "own", "toolset": []string{"preset:read-only"}},
				ToolSetOrganizationConnector: {"name": "gh", "url": "https://mcp.example.com/mcp", "noCredential": true},
			} {
				args["organization"], args["public"] = "payments", true
				text, isErr := f.call(t, tool, args)
				require.True(t, isErr, text)
				assert.Equal(t, notReady, text, tool)
			}
			for _, a := range f.dyn.Actions() {
				assert.Contains(t, []string{"get", "list", "watch"}, a.GetVerb(), "nothing is written, not even a dry run: %s %s", a.GetVerb(), a.GetResource().Resource)
			}
		})
	}

	t.Run("an organization namespace that carries the space label", func(t *testing.T) {
		f := newPublicFixture(t)
		ns, err := f.sa.CoreV1().Namespaces().Get(t.Context(), orgNS, metav1.GetOptions{})
		require.NoError(t, err)
		ns.Labels[organizations.SpaceLabel] = organizations.SpacePublic
		_, err = f.sa.CoreV1().Namespaces().Update(t.Context(), ns, metav1.UpdateOptions{})
		require.NoError(t, err)
		text, isErr := f.call(t, ToolListAgents, map[string]any{"organization": "payments"})
		require.True(t, isErr, text)
		assert.Equal(t, "conflict: organization payments is not ready yet: agent-platform-operator has not reported its namespace (the agentPlatform entry of status.namespaces); nothing was written, try again shortly", text)
	})
}

// musterServer is a muster MCPServer in ns.
func musterServer(ns, name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "muster.giantswarm.io/v1alpha1", "kind": "MCPServer",
		"metadata": map[string]any{"name": name, "namespace": ns},
	}}
}

// list_agents with public and no organization lists the agents of every
// public namespace the caller may list, each with the organization whose
// public namespace it is in, and none of an organization namespace. It
// names each public namespace that holds an agent or a muster MCPServer;
// an empty one, and one whose Agents the caller may not list, is named
// nowhere.
func TestListAgentsWithPublicListsEveryPublicNamespace(t *testing.T) {
	const (
		billingPublic  = "public-agents-billing"
		treasuryPublic = "public-agents-treasury"
		auditPublic    = "public-agents-audit"
	)
	f := newPublicFixture(t, musterServer(billingPublic, "ledger"), in(orgAgent("auditor"), auditPublic))
	createSRE(t, f)
	for org, ns := range map[string]string{"billing": billingPublic, "treasury": treasuryPublic, "audit": auditPublic} {
		addNamespace(t, f, ns, publicLabels(org))
	}
	f.dyn.PrependReactor("list", "agents", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if a.GetNamespace() == auditPublic {
			return true, nil, apierrors.NewForbidden(a.GetResource().GroupResource(), "", errForbiddenRead)
		}
		return false, nil, nil
	})

	text, isErr := f.call(t, ToolListAgents, map[string]any{"public": true})
	require.False(t, isErr, text)
	got := decode(t, text)
	assert.Equal(t, true, got["public"])
	listed := got["agents"].([]any)
	require.Len(t, listed, 1, text)
	agent := listed[0].(map[string]any)
	assert.Equal(t, "sre", agent["name"])
	assert.Equal(t, pubNS, agent["namespace"])
	assert.Equal(t, "payments", agent["organization"])
	assert.Equal(t, true, agent["public"])
	assert.Equal(t, []any{
		map[string]any{"namespace": billingPublic, "organization": "billing"},
		map[string]any{"namespace": pubNS, "organization": "payments"},
	}, got["publicNamespaces"])
	for _, hidden := range []string{orgNS, "treasury", "audit"} {
		assert.NotContains(t, text, hidden)
	}
}

// list_organizations and get_organization answer the public namespace
// beside the organization namespace, to the callers they answered before;
// what a delete erases names it, its agents and their sessions.
func TestOrganizationsAnswerThePublicNamespace(t *testing.T) {
	f := newPublicFixture(t)
	createSRE(t, f)

	text, isErr := f.call(t, ToolListOrganizations, nil)
	require.False(t, isErr, text)
	listed := decode(t, text)["organizations"].([]any)
	require.Len(t, listed, 1, text)
	assert.Equal(t, orgNS, listed[0].(map[string]any)["namespace"])
	assert.Equal(t, pubNS, listed[0].(map[string]any)["publicNamespace"])

	text, isErr = f.call(t, ToolGetOrganization, map[string]any{"name": "payments"})
	require.False(t, isErr, text)
	got := decode(t, text)
	assert.Equal(t, orgNS, got["namespace"])
	assert.Equal(t, pubNS, got["publicNamespace"])
	public := got["erases"].(map[string]any)["public"].(map[string]any)
	assert.Equal(t, pubNS, public["namespace"])
	assert.Contains(t, public["note"], "people who are not members of the organization")
}

// Mode commit does not write an organization's public namespace yet: the
// organization tools refuse it before anything is written, in git or live,
// and the content path the agent tools commit an organization's first agent
// to is never a public namespace's.
func TestModeCommitIsRefusedForThePublicNamespace(t *testing.T) {
	f, fake := commitFixture(t, nil, ownModel(), in(ownModel(), pubNS))
	reportPublic(t, f, "payments", pubNS)
	addNamespace(t, f, pubNS, publicLabels("payments"))
	clearActions(f)
	const want = "unsupported: mode commit does not write the public namespace " + pubNS + " yet (a later release adds it): use mode apply; nothing was written"
	for tool, args := range map[string]map[string]any{
		ToolSetOrganizationConnector: {"name": "gh", "url": "https://mcp.example.com/mcp", "noCredential": true},
		ToolSetOrganizationEgress:    {"name": "apis", "destinations": []any{map[string]any{"origin": "https://api.example.com"}}},
		ToolSetOrganizationModel:     {"name": "own", "displayName": "Own"},
		ToolDeleteOrganizationObject: {"kind": "model", "name": "own"},
	} {
		args["organization"], args["public"], args["mode"] = "payments", true, "commit"
		text, isErr := f.call(t, tool, args)
		require.True(t, isErr, text)
		assert.Equal(t, want, text, tool)
	}
	assert.Empty(t, fake.PullRequests())
	for _, a := range f.dyn.Actions() {
		assert.Contains(t, []string{"get", "list", "watch"}, a.GetVerb(), "nothing is written, not even a dry run: %s %s", a.GetVerb(), a.GetResource().Resource)
	}
	_, ok, err := f.orgs.ContentLocation(t.Context(), pubNS)
	require.ErrorContains(t, err, "mode commit does not write the public namespace")
	assert.False(t, ok)

	// The same write without public opens its pull request.
	text, isErr := f.call(t, ToolSetOrganizationConnector, map[string]any{"organization": "payments", "name": "gh", "url": "https://mcp.example.com/mcp", "noCredential": true, "mode": "commit"})
	require.False(t, isErr, text)
	assert.Len(t, fake.PullRequests(), 1)
}

// set_organization_model with public writes the public namespace's own
// ModelConfig, and the credential form saves its key there: the operation
// keeps the namespace it was prepared for.
func TestThePublicNamespacesModelKeyIsSavedThere(t *testing.T) {
	f := newPublicFixture(t)
	result := prepareModelOperation(t, f, map[string]any{"public": true})
	assert.Equal(t, pubNS, result.Namespace)
	assert.True(t, result.Public)
	confirmation := confirmOperation(t, f, result.CredentialOperation)
	assert.Equal(t, pubNS, confirmation.Organization.Name)
	assert.True(t, confirmation.Organization.Public)

	status, answer, _ := operationHTTP(t, f, "POST", result.CredentialOperation, confirmation.Version, valuesBody(t, result, "synthetic-credential"), nil)
	require.Equal(t, 200, status, answer)
	assert.NotNil(t, f.get(t, mcGVR, pubNS, "claude"))
	assert.NotNil(t, f.get(t, secretGVR, pubNS, "tenant-credential-claude"))
	assert.Nil(t, f.get(t, mcGVR, orgNS, "claude"), "nothing is written in the organization namespace")
	assert.Nil(t, f.get(t, secretGVR, orgNS, "tenant-credential-claude"))
}

// An organization in Pending erase takes no writes. agent-manager's
// ServiceAccount reads that state; a caller admitted to the organization
// namespace learns it with its way out, and a person whom only the public
// namespace admits learns that the organization takes no writes, and
// nothing of its state.
func TestAnOrganizationsErasureIsToldOnlyToWhoReachesItsNamespace(t *testing.T) {
	f := newPublicFixture(t)
	org := f.get(t, orgGVR, "", "payments")
	conditions, _, _ := unstructured.NestedSlice(org.Object, "status", "conditions")
	conditions = append(conditions, map[string]any{"type": orgv1alpha1.AgentPlatformOrphaned, "status": "True", "reason": orgv1alpha1.AgentPlatformOrphanedDeleteMerged, "message": "delete merged", "lastTransitionTime": "2026-11-04T00:00:00Z"})
	require.NoError(t, unstructured.SetNestedSlice(org.Object, conditions, "status", "conditions"))
	require.NoError(t, f.dyn.Tracker().Update(orgGVR, org, ""))
	args := map[string]any{"organization": "payments", "public": true, "name": "gh", "url": "https://mcp.example.com/mcp", "noCredential": true}

	text, isErr := f.call(t, ToolSetOrganizationConnector, args)
	require.True(t, isErr, text)
	assert.Contains(t, text, "is in Pending erase", "a member learns the state and its way out")

	f.deny = func(ns, verb, resource, _ string) bool {
		return ns == orgNS || resource == "organizations" || ns == pubNS && verb != "list" && verb != "get"
	}
	text, isErr = f.call(t, ToolSetOrganizationConnector, args)
	require.True(t, isErr, text)
	assert.Equal(t, "conflict: organization payments takes no writes now: nothing was written into namespace "+pubNS, text)
	assert.Nil(t, f.get(t, connGVR, pubNS, "gh"))
}

// The tools that act on the Organization itself take public and ignore it:
// the same call with and without public: true answers alike.
func TestTheOrganizationToolsTakePublicWithoutEffect(t *testing.T) {
	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{ToolGetOrganization, map[string]any{"name": "payments"}},
		{ToolUpdateOrganization, map[string]any{"name": "payments", "displayName": "Payments", "dryRun": true}},
		{ToolDeleteOrganization, map[string]any{"name": "payments"}},
		{ToolCreateOrganization, map[string]any{"name": "treasury", "adminGroups": []any{"treasury-leads"}, "dryRun": true}},
	} {
		f := newPublicFixture(t)
		without, isErr := f.call(t, tc.tool, tc.args)
		require.False(t, isErr, "%s: %s", tc.tool, without)
		args := map[string]any{"public": true}
		for k, v := range tc.args {
			args[k] = v
		}
		with, isErr := f.call(t, tc.tool, args)
		require.False(t, isErr, "%s: %s", tc.tool, with)
		assert.JSONEq(t, without, with, tc.tool)
	}
}

// restOf serves the REST routes of the fixture, as its caller.
func restOf(t *testing.T, f *orgFixture) func(method, target string, body ...string) (int, map[string]any) {
	t.Helper()
	svc := agents.New(f.provider, embeddedChart{}, nil, agents.InProcessPinner(pinner{}), agents.Config{
		DefaultNamespace: "kagent", Version: "test", Tags: tagstest.Rule(), Tenants: f.cfg.Namespaces,
	}, nil)
	mux := http.NewServeMux()
	NewREST(svc, nil, WithOrganizations(f.orgs)).Register(mux)
	return func(method, target string, body ...string) (int, map[string]any) {
		var reader io.Reader
		if len(body) > 0 {
			reader = strings.NewReader(body[0])
		}
		recorder := httptest.NewRecorder()
		mux.ServeHTTP(recorder, httptest.NewRequestWithContext(f.ctx, method, target, reader))
		return recorder.Code, decode(t, recorder.Body.String())
	}
}

// The REST routes name their namespace, a public one too: public on them is
// refused, never read as another namespace, and a delete marked public
// deletes nothing. GET /agents with public alone lists every public
// namespace's agents, as list_agents does; the credential route reads the
// public namespace with public.
func TestTheRESTRoutesTakePublicWhereItNamesTheNamespace(t *testing.T) {
	f := newPublicFixture(t, model("claude", false), in(model("claude", false), pubNS))
	createSRE(t, f)
	do := restOf(t, f)

	for _, target := range []string{
		Prefix + "/agents/" + orgNS + "/sre?public=true",
		Prefix + "/agents/" + pubNS + "/sre?public=true",
		Prefix + "/agents/" + orgNS + "/sre?public=yes",
	} {
		code, body := do(http.MethodDelete, target)
		assert.Equal(t, http.StatusBadRequest, code, target)
		assert.Equal(t, "invalid_request", body["error"].(map[string]any)["code"], target)
	}
	assert.NotNil(t, f.get(t, hrGVR, orgNS, "sre"), "nothing is deleted")
	assert.NotNil(t, f.get(t, hrGVR, pubNS, "sre"))
	fresh := `{"namespace": "` + orgNS + `", "name": "fresh", "modelConfig": "own", "toolset": ["preset:read-only"]}`
	for _, target := range []string{Prefix + "/agents?public=true", Prefix + "/agents/validate?public=true"} {
		code, body := do(http.MethodPost, target, fresh)
		assert.Equal(t, http.StatusBadRequest, code, target)
		assert.Equal(t, "invalid_request", body["error"].(map[string]any)["code"], target)
	}
	assert.Nil(t, f.get(t, hrGVR, orgNS, "fresh"), "nothing is created")
	code, _ := do(http.MethodGet, Prefix+"/modelconfigs?namespace="+pubNS+"&public=true")
	assert.Equal(t, http.StatusBadRequest, code)

	code, body := do(http.MethodGet, Prefix+"/agents?public=true")
	require.Equal(t, http.StatusOK, code, body)
	listed := body["agents"].([]any)
	require.Len(t, listed, 1)
	assert.Equal(t, pubNS, listed[0].(map[string]any)["namespace"])
	assert.Equal(t, "payments", listed[0].(map[string]any)["organization"])
	assert.Equal(t, []any{map[string]any{"namespace": pubNS, "organization": "payments"}}, body["publicNamespaces"])

	code, body = do(http.MethodGet, Prefix+"/organizations/payments/credentials/tenant-credential-claude?public=true")
	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, pubNS, body["namespace"])
	assert.Equal(t, true, body["public"])
	code, body = do(http.MethodGet, Prefix+"/organizations/payments/credentials/tenant-credential-claude")
	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, orgNS, body["namespace"])
	assert.NotContains(t, body, "public")
}
