package api

import (
	"net/http"
	"net/url"
	"testing"

	toolkitk8s "github.com/giantswarm/mcp-toolkit/k8s"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/giantswarm/agent-manager/internal/agents"
)

// delete_agent and DELETE /agents take the etag get_agent answered: a stale
// one is a conflict and deletes nothing, the current one deletes.
func TestDeleteAgentChecksTheETag(t *testing.T) {
	svc, dyn := newService(t)
	mux := http.NewServeMux()
	NewREST(svc, nil).Register(mux)
	withUIDs(dyn)
	for _, name := range []string{"sre", "ops"} {
		code, body := do(t, mux, http.MethodPost, Prefix+"/agents", map[string]any{"name": name, "modelConfig": "default-model-config", "toolset": []string{"preset:read-only"}})
		require.Equal(t, http.StatusCreated, code, body)
	}
	exists := func(name string) bool {
		_, err := dyn.Resource(hrGVR).Namespace("kagent").Get(t.Context(), name, metav1.GetOptions{})
		return err == nil
	}

	code, body := do(t, mux, http.MethodDelete, Prefix+"/agents/kagent/sre?etag="+url.QueryEscape("W/stale"), nil)
	assert.Equal(t, http.StatusConflict, code, body)
	assert.Contains(t, errorMessage(body), "read it again with get_agent")
	assert.True(t, exists("sre"), "a stale etag deletes nothing")

	code, body = do(t, mux, http.MethodGet, Prefix+"/agents/kagent/sre", nil)
	require.Equal(t, http.StatusOK, code, body)
	etag, _ := body["etag"].(string)
	require.NotEmpty(t, etag)
	code, body = do(t, mux, http.MethodDelete, Prefix+"/agents/kagent/sre?etag="+url.QueryEscape(etag), nil)
	assert.Equal(t, http.StatusOK, code, body)
	assert.False(t, exists("sre"))

	srv := NewMCPServer(svc, "test")
	text, isErr := callTool(t, srv, ToolDeleteAgent, map[string]any{"name": "ops", "etag": "W/stale"})
	require.True(t, isErr, text)
	assert.Contains(t, text, "conflict")
	assert.True(t, exists("ops"))
	text, isErr = callTool(t, srv, ToolDeleteAgent, map[string]any{"name": "ops"})
	require.False(t, isErr, text)
	assert.False(t, exists("ops"), "without etag the delete is not checked")
}

// get_organization answers an etag that changes with a rename, which raises
// no generation; update_organization and delete_organization refuse a stale
// one and write nothing.
func TestTheOrganizationWritesCheckTheETag(t *testing.T) {
	f := newOrgFixture(t, organizationObject("payments", nil))
	read := func() map[string]any {
		t.Helper()
		text, isErr := f.call(t, ToolGetOrganization, map[string]any{"name": "payments"})
		require.False(t, isErr, text)
		return decode(t, text)
	}
	before := read()["etag"]
	require.NotEmpty(t, before)

	text, isErr := f.call(t, ToolUpdateOrganization, map[string]any{"name": "payments", "displayName": "Payments", "etag": before})
	require.False(t, isErr, text)
	assert.Empty(t, decode(t, text)["after"].(map[string]any)["etag"], "the after-state was not read back")
	renamed := read()
	require.NotEqual(t, before, renamed["etag"], "a rename changes the etag")

	text, isErr = f.call(t, ToolUpdateOrganization, map[string]any{"name": "payments", "displayName": "Stale", "etag": before})
	require.True(t, isErr, text)
	assert.Contains(t, text, "read it again with get_organization")
	assert.Equal(t, "Payments", read()["displayName"], "a stale etag writes nothing")

	text, isErr = f.call(t, ToolDeleteOrganization, map[string]any{"name": "payments", "confirm": "payments", "etag": before})
	require.True(t, isErr, text)
	assert.Contains(t, text, "conflict")
	assert.NotNil(t, f.get(t, orgGVR, "", "payments"), "a stale etag deletes nothing")
}

// list_organization_members answers each member's binding etag;
// remove_organization_member refuses a stale one, and one without a role.
func TestRemoveOrganizationMemberChecksTheETag(t *testing.T) {
	f := newOrgFixture(t)
	text, isErr := f.call(t, ToolAddOrganizationMember, map[string]any{"organization": "payments", "role": "editor", "group": "payments-team"})
	require.False(t, isErr, text)
	memberETag := func() string {
		t.Helper()
		text, isErr := f.call(t, ToolListOrganizationMembers, map[string]any{"organization": "payments"})
		require.False(t, isErr, text)
		for _, m := range decode(t, text)["members"].([]any) {
			if member := m.(map[string]any); member["name"] == "payments-team" {
				return member["etag"].(string)
			}
		}
		t.Fatal("payments-team is not listed")
		return ""
	}
	read := memberETag()
	require.NotEmpty(t, read)

	text, isErr = f.call(t, ToolAddOrganizationMember, map[string]any{"organization": "payments", "role": "editor", "group": "auditors"})
	require.False(t, isErr, text)
	require.NotEqual(t, read, memberETag(), "a change of the binding's subjects changes the etag")

	text, isErr = f.call(t, ToolRemoveOrganizationMember, map[string]any{"organization": "payments", "role": "editor", "group": "payments-team", "etag": read})
	require.True(t, isErr, text)
	assert.Contains(t, text, "read it again with list_organization_members")
	assert.Len(t, f.get(t, rbGVR, orgNS, "organization-editors").Object["subjects"], 2, "a stale etag removes nobody")

	text, isErr = f.call(t, ToolRemoveOrganizationMember, map[string]any{"organization": "payments", "group": "payments-team", "etag": memberETag()})
	require.True(t, isErr, text)
	assert.Contains(t, text, "give role with it")

	text, isErr = f.call(t, ToolAddOrganizationMember, map[string]any{"organization": "payments", "role": "user", "group": "readers", "etag": read})
	require.True(t, isErr, text)
	assert.Contains(t, text, "takes no etag")

	text, isErr = f.call(t, ToolRemoveOrganizationMember, map[string]any{"organization": "payments", "role": "editor", "group": "payments-team", "etag": memberETag()})
	require.False(t, isErr, text)
	assert.Len(t, f.get(t, rbGVR, orgNS, "organization-editors").Object["subjects"], 1)
}

// delete_organization_object refuses an etag that is not the object's, as
// its list answers it, and deletes nothing.
func TestDeleteOrganizationObjectChecksTheETag(t *testing.T) {
	f := newOrgFixture(t, model("claude", false))
	text, isErr := f.call(t, ToolDeleteOrganizationObject, map[string]any{"organization": "payments", "kind": "model", "name": "claude", "etag": "W/stale"})
	require.True(t, isErr, text)
	assert.Contains(t, text, "read it again with list_model_configs")
	stored := f.get(t, mcGVR, orgNS, "claude")
	require.NotNil(t, stored, "a stale etag deletes nothing")

	text, isErr = f.call(t, ToolDeleteOrganizationObject, map[string]any{"organization": "payments", "kind": "model", "name": "claude", "etag": agents.ModelConfigETag(stored)})
	require.False(t, isErr, text)
	assert.Nil(t, f.get(t, mcGVR, orgNS, "claude"))
}

// A bare Agent, without a release, has the Agent object's etag: get_agent
// and list_agents answer it, a rename changes it, and delete_agent with
// force refuses a stale one and deletes with the current one.
func TestABareAgentHasItsOwnETag(t *testing.T) {
	svc, dyn := newService(t)
	agentsIn := dyn.Resource(agentGVR).Namespace("kagent")
	_, err := agentsIn.Create(t.Context(), &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "api.kagent.dev/v1alpha3", "kind": "Agent",
		"metadata": map[string]any{"name": "verifier", "namespace": "kagent", "uid": "uid-verifier", "generation": int64(1),
			"annotations": map[string]any{toolkitk8s.DisplayNameAnnotation: "Verifier"}},
	}}, metav1.CreateOptions{})
	require.NoError(t, err)
	srv := NewMCPServer(svc, "test")
	etagOf := func() string {
		t.Helper()
		text, isErr := callTool(t, srv, ToolGetAgent, map[string]any{"name": "verifier"})
		require.False(t, isErr, text)
		etag, _ := decode(t, text)["etag"].(string)
		require.NotEmpty(t, etag, "a bare Agent has an etag")
		text, isErr = callTool(t, srv, ToolListAgents, nil)
		require.False(t, isErr, text)
		assert.Contains(t, text, etag, "list_agents answers the same etag")
		return etag
	}
	read := etagOf()

	stored, err := agentsIn.Get(t.Context(), "verifier", metav1.GetOptions{})
	require.NoError(t, err)
	stored.SetAnnotations(map[string]string{toolkitk8s.DisplayNameAnnotation: "Renamed"})
	_, err = agentsIn.Update(t.Context(), stored, metav1.UpdateOptions{})
	require.NoError(t, err)
	current := etagOf()
	require.NotEqual(t, read, current, "a rename changes the etag, though not the generation")

	text, isErr := callTool(t, srv, ToolDeleteAgent, map[string]any{"name": "verifier", "force": true, "etag": read})
	require.True(t, isErr, text)
	assert.Contains(t, text, "read it again with get_agent")
	_, err = agentsIn.Get(t.Context(), "verifier", metav1.GetOptions{})
	require.NoError(t, err, "a stale etag deletes nothing")

	text, isErr = callTool(t, srv, ToolDeleteAgent, map[string]any{"name": "verifier", "force": true, "etag": current})
	require.False(t, isErr, text)
	_, err = agentsIn.Get(t.Context(), "verifier", metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err), "the current etag deletes: %v", err)
}
