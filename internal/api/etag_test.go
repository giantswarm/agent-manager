package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	apitypes "k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

// update_agent, update_agent_access, set_agent_approval and validate_agent
// declare etag as an optional string, next to expectedGeneration, which
// says it is replaced.
func TestTheWriteToolsTakeAnOptionalETag(t *testing.T) {
	svc, _ := newService(t)
	srv := NewMCPServer(svc, "test")
	listReq, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"})
	out, _ := json.Marshal(srv.HandleMessage(context.Background(), listReq))
	var listed struct {
		Result struct {
			Tools []struct {
				Name        string `json:"name"`
				InputSchema struct {
					Properties map[string]map[string]any `json:"properties"`
					Required   []string                  `json:"required"`
				} `json:"inputSchema"`
			} `json:"tools"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal(out, &listed))
	want := map[string]bool{ToolUpdateAgent: true, ToolUpdateAgentAccess: true, ToolSetAgentApproval: true, ToolValidateAgent: true}
	seen := 0
	for _, tool := range listed.Result.Tools {
		if !want[tool.Name] {
			continue
		}
		seen++
		require.Contains(t, tool.InputSchema.Properties, "etag", tool.Name)
		assert.Equal(t, "string", tool.InputSchema.Properties["etag"]["type"], tool.Name)
		assert.NotContains(t, tool.InputSchema.Required, "etag", tool.Name)
		desc, _ := tool.InputSchema.Properties["expectedGeneration"]["description"].(string)
		assert.True(t, strings.HasPrefix(desc, "Replaced by etag; this argument will be removed."), "%s: %s", tool.Name, desc)
	}
	assert.Equal(t, len(want), seen)
}

// withUIDs gives a created HelmRelease a uid and generation 1, as the API
// server does; the fake client does neither.
func withUIDs(dyn *dynamicfake.FakeDynamicClient) {
	dyn.PrependReactor("create", "helmreleases", func(act k8stesting.Action) (bool, runtime.Object, error) {
		if obj, ok := act.(k8stesting.CreateAction).GetObject().(*unstructured.Unstructured); ok && obj.GetUID() == "" {
			obj.SetUID(apitypes.UID("uid-" + obj.GetName()))
			obj.SetGeneration(1)
		}
		return false, nil, nil
	})
}

// PATCH takes etag in its body: a stale one is 409 conflict and writes
// nothing, the current one writes.
func TestPatchAgentChecksTheETag(t *testing.T) {
	svc, dyn := newService(t)
	mux := http.NewServeMux()
	NewREST(svc, nil).Register(mux)
	withUIDs(dyn)
	code, body := do(t, mux, http.MethodPost, Prefix+"/agents", map[string]any{"name": "sre", "modelConfig": "default-model-config", "toolset": []string{"preset:read-only"}})
	require.Equal(t, http.StatusCreated, code, body)

	code, body = do(t, mux, http.MethodGet, Prefix+"/agents/kagent/sre", nil)
	require.Equal(t, http.StatusOK, code, body)
	etag, _ := body["etag"].(string)
	require.NotEmpty(t, etag)
	description := func() any {
		hr, err := dyn.Resource(hrGVR).Namespace("kagent").Get(t.Context(), "sre", metav1.GetOptions{})
		require.NoError(t, err)
		return hr.Object["spec"].(map[string]any)["values"].(map[string]any)["agent"].(map[string]any)["description"]
	}

	code, body = do(t, mux, http.MethodPatch, Prefix+"/agents/kagent/sre", map[string]any{"description": "stale", "etag": "W/stale"})
	assert.Equal(t, http.StatusConflict, code, body)
	assert.Equal(t, "conflict", body["error"].(map[string]any)["code"])
	assert.Contains(t, errorMessage(body), "read it again with get_agent")
	assert.Nil(t, description(), "nothing written")

	code, body = do(t, mux, http.MethodPatch, Prefix+"/agents/kagent/sre", map[string]any{"description": "current", "etag": etag})
	assert.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, "current", description())
}

// The MCP write tools bind etag and check it: a stale one is a conflict.
func TestTheWriteToolsRefuseAStaleETag(t *testing.T) {
	svc, dyn := newService(t)
	mux := http.NewServeMux()
	NewREST(svc, nil).Register(mux)
	withUIDs(dyn)
	code, body := do(t, mux, http.MethodPost, Prefix+"/agents", map[string]any{"name": "sre", "modelConfig": "default-model-config", "toolset": []string{"preset:read-only"}})
	require.Equal(t, http.StatusCreated, code, body)
	srv := NewMCPServer(svc, "test")

	for tool, args := range map[string]map[string]any{
		ToolUpdateAgent:       {"name": "sre", "description": "x", "etag": "W/stale"},
		ToolUpdateAgentAccess: {"name": "sre", "egress": []string{"https://example.com"}, "etag": "W/stale"},
		ToolSetAgentApproval:  {"name": "sre", "settings": map[string]string{"preset:read-only": "Ask"}, "etag": "W/stale"},
	} {
		text, isErr := callTool(t, srv, tool, args)
		require.True(t, isErr, "%s: %s", tool, text)
		assert.Contains(t, text, "conflict", tool)
		assert.Contains(t, text, "read it again with get_agent", tool)
	}
}
