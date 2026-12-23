package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/giantswarm/mcp-oauth/handler"
	"github.com/giantswarm/mcp-oauth/providers"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"

	"github.com/giantswarm/agent-manager/internal/agents"
	"github.com/giantswarm/agent-manager/internal/idtoken"
	"github.com/giantswarm/agent-manager/internal/kagent"
	"github.com/giantswarm/agent-manager/internal/kagent/kagenttest"
	"github.com/giantswarm/agent-manager/internal/kube"
	"github.com/giantswarm/agent-manager/internal/muster"
	"github.com/giantswarm/agent-manager/internal/mustermcp"
)

const (
	gitlabSignInAt   = "https://muster.example/sign-in/gitlab"
	musterCredential = "muster.giantswarm.io" // #nosec G101 -- a credential provider's name
)

// startProviderAppMuster answers core_auth_status and core_auth_login app=<app>
// as muster does for a person without the grant: the App awaiting it, and a URL mode elicitation to a caller declaring
// it, else the sign-in link as the tool's result; connected once an accepted
// elicitation comes back.
func startProviderAppMuster(t *testing.T) string {
	t.Helper()
	s := mcpserver.NewMCPServer("muster", "test")
	s.AddTool(mcp.NewTool(mustermcp.MetaCallTool), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args, _ := req.GetArguments()["arguments"].(map[string]any)
		if req.GetArguments()["name"] == mustermcp.AuthStatusTool {
			return envelope(mcp.NewToolResultStructured(map[string]any{"providerApps": []any{map[string]any{"name": "gitlab", "status": "auth_required"}}}, "status"))
		}
		app, _ := args["app"].(string)
		if answer := mcpserver.ElicitationResponse(req.Params.InputResponses, musterKey); answer != nil && answer.Action == mcp.ElicitationResponseActionAccept {
			return envelope(mcp.NewToolResultStructured(map[string]any{"status": "connected", "app": app}, "granted"))
		}
		info := mcpserver.RequestProtocolInfoFromContext(ctx)
		if info != nil && info.ClientCapabilities != nil && info.ClientCapabilities.Elicitation != nil && info.ClientCapabilities.Elicitation.URL != nil {
			return mcpserver.NewInputRequestBuilder(musterState).Elicit(musterKey, mcp.ElicitationParams{
				Mode: mcp.ElicitationModeURL, Message: "Sign in to " + app, URL: gitlabSignInAt,
			}).ToolResult(), nil
		}
		return envelope(mcp.NewToolResultStructured(map[string]any{"authUrl": gitlabSignInAt, "app": app}, "Sign in: "+gitlabSignInAt))
	})
	srv := httptest.NewServer(mcpserver.NewStreamableHTTPServer(s))
	t.Cleanup(srv.Close)
	return srv.URL + "/mcp"
}

// newProviderAppServer is agent-manager's MCP server with agent sre, whose
// EgressPolicy gitlab takes its credential from muster's provider App gitlab.
func newProviderAppServer(t *testing.T) (string, *kagenttest.Controller) {
	t.Helper()
	ctrl, conn := kagenttest.New(t)
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{agentGVR: "AgentList", egressGVR: "EgressPolicyList"},
		&unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "api.kagent.dev/v1alpha3", "kind": "Agent",
			"metadata": map[string]any{"name": "sre", "namespace": "kagent"},
			"spec": map[string]any{
				"template":         map[string]any{"inline": map[string]any{"tools": []any{}}},
				"egressPolicyRefs": []any{map[string]any{"name": "gitlab"}},
			},
		}},
		&unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "api.kagent.dev/v1alpha3", "kind": "EgressPolicy",
			"metadata": map[string]any{"name": "gitlab", "namespace": "kagent"},
			"spec": map[string]any{"destinations": []any{map[string]any{
				"origin":         "https://gitlab.example.com",
				"authentication": map[string]any{"header": "Authorization", "credentialProvider": map[string]any{"name": musterCredential, "path": "gitlab/git"}},
			}}},
		}},
	)
	typed := kubefake.NewClientset()
	bindings := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	t.Cleanup(bindings.Close)
	binder, err := muster.New(bindings.URL+"/session-bindings", nil)
	require.NoError(t, err)
	apps, err := mustermcp.NewMeta(startProviderAppMuster(t), "test")
	require.NoError(t, err)
	svc := agents.New(kube.NewServiceAccountProvider(kube.FromInterfaces(dyn, typed, typed.Discovery())), embeddedChart{}, nil, agents.InProcessPinner(pinner{}), agents.Config{
		DefaultNamespace: "kagent", Version: "test", Sessions: kagent.NewClient(conn), Bindings: binder,
		ProviderApps: apps, MusterCredentialProvider: musterCredential,
	}, nil)
	mcpHandler := mcpserver.NewStreamableHTTPServer(NewMCPServer(svc, "test", WithLifecycle(t.Context()), WithURLElicitor(newElicitor(t), nil)))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user := &providers.UserInfo{Issuer: "https://dex.example", ID: r.Header.Get("X-User"), Email: "admin@lab.local", ClientID: "muster"}
		ctx := handler.ContextWithUserInfo(r.Context(), user)
		mcpHandler.ServeHTTP(w, r.WithContext(idtoken.ContextWith(ctx, callerToken)))
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/mcp", ctrl
}

// start_session on an agent that needs a provider App the person has not
// granted relays muster's URL mode elicitation and starts nothing; the
// accepted retry starts the session.
func TestStartSessionRelaysTheProviderAppElicitation(t *testing.T) {
	endpoint, ctrl := newProviderAppServer(t)
	alice := caller{user: "alice", url: true, protocol: mcp.LATEST_PROTOCOL_VERSION}.connect(t, endpoint)
	args := map[string]any{"name": "sre", "noWorkspace": true, "noToolchains": true}

	res, err := callAs(t, alice, ToolStartSession, args, mcp.MultiRoundTripParams{})
	require.NoError(t, err)
	require.True(t, res.NeedsInput(), textOfResult(res))
	asked := res.InputRequests[onlyKey(t, res)].Elicitation
	require.Equal(t, mcp.ElicitationModeURL, asked.Mode)
	require.Equal(t, gitlabSignInAt, asked.URL)
	require.Empty(t, ctrl.Calls())

	res, err = callAs(t, alice, ToolStartSession, args, answer(t, res, mcp.ElicitationResponseActionAccept))
	require.NoError(t, err)
	require.False(t, res.IsError, textOfResult(res))
	require.NotEmpty(t, ctrl.Calls())
}

// A caller without URL mode elicitation is answered grant_required naming the
// App, never the sign-in link.
func TestStartSessionWithoutURLElicitationIsGrantRequired(t *testing.T) {
	endpoint, ctrl := newProviderAppServer(t)
	alice := caller{user: "alice", protocol: mcp.LATEST_PROTOCOL_VERSION}.connect(t, endpoint)

	res, err := callAs(t, alice, ToolStartSession, map[string]any{"name": "sre", "noWorkspace": true, "noToolchains": true}, mcp.MultiRoundTripParams{})
	require.NoError(t, err)
	require.True(t, res.IsError)
	raw, err := json.Marshal(res)
	require.NoError(t, err)
	require.NotContains(t, string(raw), gitlabSignInAt)
	var wire struct {
		StructuredContent map[string]any `json:"structuredContent"`
	}
	require.NoError(t, json.Unmarshal(raw, &wire))
	require.Equal(t, "grant_required", wire.StructuredContent["status"])
	require.Equal(t, []any{"gitlab"}, wire.StructuredContent["apps"])
	require.Empty(t, ctrl.Calls())
}
