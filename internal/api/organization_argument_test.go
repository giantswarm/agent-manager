package api

import (
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	"github.com/giantswarm/agent-manager/internal/agents"
	"github.com/giantswarm/agent-manager/internal/tags/tagstest"
)

// withAgentTools gives the fixture the agent tools, acting as the same
// caller with the organization namespaces managed.
func withAgentTools(t *testing.T, f *orgFixture) {
	t.Helper()
	svc := agents.New(f.provider, embeddedChart{}, nil, agents.InProcessPinner(pinner{}), agents.Config{
		DefaultNamespace: "kagent", Version: "test", Tags: tagstest.Rule(), Tenants: f.cfg.Namespaces,
	}, nil)
	f.srv = NewMCPServer(svc, "test", WithOrganizations(f.orgs), WithLifecycle(t.Context()), WithURLElicitor(newElicitor(t), nil))
}

// ownModel is a ModelConfig of the organization payments.
func ownModel() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "api.kagent.dev/v1alpha3", "kind": "ModelConfig",
		"metadata": map[string]any{"name": "own", "namespace": orgNS},
		"spec":     map[string]any{"provider": "Anthropic", "model": "claude-sonnet-4-6"},
	}}
}

// Every tool finds an organization by its name, from its Organization: one
// that does not exist and one the caller has no right in answer alike, one
// with the Agent Platform switched off and one whose namespace is not
// reported (or is not the one the operator labelled for it) each with their
// own refusal, and nothing is written in any case. An organization tool and
// an agent tool answer the same.
func TestAnOrganizationIsResolvedFromItsOrganization(t *testing.T) {
	const (
		notFound   = "not_found: organization payments not found; list_organizations lists yours"
		disabled   = "conflict: the Agent Platform is not enabled for organization payments (its Organization's spec.capabilities.agentPlatform.enabled is not true); nothing was read or written"
		notReady   = "conflict: organization payments is not ready yet: agent-platform-operator has not reported its namespace (the agentPlatform entry of status.namespaces); nothing was read or written, try again shortly"
		otherLabel = "conflict: organization payments is not ready yet: its namespace " + billingNS + " does not exist yet or does not carry the organization's labels; nothing was read or written, try again shortly"
	)
	reporting := func(ns string) *unstructured.Unstructured {
		u := organizationObject("payments", nil)
		if ns == "" {
			unstructured.RemoveNestedField(u.Object, "status", "namespaces")
		} else {
			u.Object["status"] = readyStatus(ns)
		}
		return u
	}
	switchedOff := organizationObject("payments", nil)
	require.NoError(t, unstructured.SetNestedField(switchedOff.Object, false, "spec", "capabilities", "agentPlatform", "enabled"))

	for _, tc := range []struct {
		name string
		org  *unstructured.Unstructured
		// stranger: the caller has no right in the organization.
		stranger bool
		want     string
	}{
		{name: "not found", want: notFound},
		{name: "no right in it", org: organizationObject("payments", nil), stranger: true, want: notFound},
		{name: "switched off", org: switchedOff, want: disabled},
		{name: "no namespace yet", org: reporting(""), want: notReady},
		{name: "another organization's namespace", org: reporting(billingNS), want: otherLabel},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newOrgFixture(t, ownModel())
			f.dropOrganization(t, "payments")
			if tc.org != nil {
				// Past the fixture's operator, which would report it Ready.
				require.NoError(t, f.dyn.Tracker().Add(tc.org))
			}
			if tc.stranger {
				f.deny = func(ns, verb, resource, name string) bool {
					return ns == orgNS || resource == "organizations" && name == "payments"
				}
			}
			withAgentTools(t, f)
			f.dyn.ClearActions()

			text, isErr := f.call(t, ToolSetOrganizationEgress, map[string]any{"organization": "payments", "name": "gh", "destinations": []any{map[string]any{"origin": "https://api.github.com"}}})
			require.True(t, isErr, text)
			assert.Equal(t, tc.want, text)

			text, isErr = f.call(t, ToolCreateAgent, map[string]any{"organization": "payments", "name": "sre", "modelConfig": "own", "toolset": []string{"preset:read-only"}})
			require.True(t, isErr, text)
			assert.Equal(t, tc.want, text)

			for _, a := range f.dyn.Actions() {
				assert.Contains(t, []string{"get", "list", "watch"}, a.GetVerb(), "nothing is written, not even a dry run: %s %s", a.GetVerb(), a.GetResource().Resource)
			}
		})
	}
}

// The agent tools take the organization's name, never its namespace: an
// agent is created and read by the organization, whose name every answer
// carries; the namespace with the organization, the organization's
// namespace without it, and a cluster without an organization are refused,
// the second naming the organization to pass.
func TestTheAgentToolsTakeTheOrganizationNotItsNamespace(t *testing.T) {
	f := newOrgFixture(t, ownModel())
	withAgentTools(t, f)

	text, isErr := f.call(t, ToolCreateAgent, map[string]any{"organization": "payments", "name": "sre", "modelConfig": "own", "toolset": []string{"preset:read-only"}})
	require.False(t, isErr, text)
	assert.Equal(t, "payments", decode(t, text)["organization"])
	assert.NotNil(t, f.get(t, hrGVR, orgNS, "sre"), "the HelmRelease is in the organization's namespace")

	text, isErr = f.call(t, ToolGetAgent, map[string]any{"organization": "payments", "name": "sre"})
	require.False(t, isErr, text)
	got := decode(t, text)
	assert.Equal(t, "payments", got["organization"])
	assert.Equal(t, orgNS, got["namespace"], "the namespace is a detail of the answer")

	text, isErr = f.call(t, ToolListAgents, map[string]any{"organization": "payments"})
	require.False(t, isErr, text)
	assert.Equal(t, "payments", decode(t, text)["organization"])

	text, isErr = f.call(t, ToolListOrganizationMembers, map[string]any{"organization": "payments"})
	require.False(t, isErr, text)
	assert.Equal(t, "payments", decode(t, text)["organization"])

	for _, tc := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"namespace": orgNS, "name": "sre"}, `invalid_request: namespace ` + orgNS + ` is the namespace of organization payments: pass organization "payments" instead of namespace`},
		{map[string]any{"organization": "payments", "namespace": orgNS, "name": "sre"}, "invalid_request: namespace " + orgNS + " with organization payments: the organization decides the namespace; pass organization alone (namespace is only for the namespace on a workload cluster, with cluster)"},
		{map[string]any{"cluster": "wc1", "name": "sre"}, "invalid_request: cluster needs organization, the name of the organization whose workload cluster it is"},
	} {
		text, isErr := f.call(t, ToolGetAgent, tc.args)
		require.True(t, isErr, text)
		assert.Equal(t, tc.want, text)
	}

	// A caller with no right in the organization is refused without its name.
	f.deny = func(ns, _, resource, name string) bool {
		return ns == orgNS || resource == "organizations" && name == "payments"
	}
	text, isErr = f.call(t, ToolGetAgent, map[string]any{"namespace": orgNS, "name": "sre"})
	require.True(t, isErr, text)
	assert.Equal(t, "invalid_request: namespace "+orgNS+" is an organization's namespace: pass the organization's name as organization instead of namespace (list_organizations lists yours)", text)

	// Nor when its Organization cannot be read, before its right is known.
	f.dyn.PrependReactor("get", "organizations", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewInternalError(errors.New("etcd timeout"))
	})
	text, isErr = f.call(t, ToolGetAgent, map[string]any{"namespace": orgNS, "name": "sre"})
	require.True(t, isErr, text)
	assert.Equal(t, "backend_error: the organization of namespace "+orgNS+" could not be read; try again shortly", text, "the organization's name is not in the answer")
}

// A failed read of an organization or its namespace is a failure of the API
// server, not a tool this installation does not have.
func TestAFailedOrganizationReadIsABackendError(t *testing.T) {
	setModel := map[string]any{"organization": "payments", "name": "claude", "default": true}
	for _, tc := range []struct {
		verb, resource string
		tool           string
		args           map[string]any
	}{
		{"list", "organizations", ToolListOrganizations, nil},
		{"get", "organizations", ToolListOrganizationMembers, map[string]any{"organization": "payments"}},
		{"get", "organizations", ToolSetOrganizationModel, setModel},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			f := newOrgFixture(t, organizationObject("payments", nil), model("claude", true))
			f.dyn.PrependReactor(tc.verb, tc.resource, func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, apierrors.NewInternalError(errors.New("etcd timeout"))
			})
			text, isErr := f.call(t, tc.tool, tc.args)
			require.True(t, isErr, text)
			assert.True(t, strings.HasPrefix(text, "backend_error: "), text)
			assert.Contains(t, text, "etcd timeout")
		})
	}
}

// A call written for the namespace argument the organization tools no
// longer take is refused, not read as a call without an organization: a
// delete of an organization's model never deletes the installation's model
// of that name.
func TestTheOrganizationToolsRefuseTheNamespaceArgument(t *testing.T) {
	f := newOrgFixture(t, model("claude", true))
	for tool, args := range map[string]map[string]any{
		ToolDeleteOrganizationObject:  {"namespace": orgNS, "kind": "model", "name": "claude"},
		ToolListOrganizationMembers:   {"namespace": orgNS},
		ToolAddOrganizationMember:     {"namespace": orgNS, "role": "user", "group": "g"},
		ToolRemoveOrganizationMember:  {"namespace": orgNS, "group": "g"},
		ToolListOrganizationConnector: {"namespace": orgNS},
	} {
		text, isErr := f.call(t, tool, args)
		require.True(t, isErr, tool)
		assert.Equal(t, "invalid_request: arguments do not match the tool schema", text, tool)
	}
	assert.NotNil(t, f.get(t, mcGVR, orgNS, "claude"), "nothing is deleted")
}
