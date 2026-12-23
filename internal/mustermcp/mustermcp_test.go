package mustermcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// startMuster serves muster's call_tool with the tool it names and its app
// argument answered by answer, serialised into call_tool's text as muster does.
func startMuster(t *testing.T, answer func(tool, app string) *mcp.CallToolResult) (*Client, *[]string) {
	t.Helper()
	var bearers []string
	s := mcpserver.NewMCPServer("muster", "test")
	s.AddTool(mcp.NewTool(MetaCallTool), func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := req.GetArguments()
		inner, _ := args["arguments"].(map[string]any)
		app, _ := inner["app"].(string)
		tool, _ := args["name"].(string)
		raw, err := json.Marshal(answer(tool, app))
		if err != nil {
			return nil, err
		}
		return mcp.NewToolResultText(string(raw)), nil
	})
	handler := mcpserver.NewStreamableHTTPServer(s)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bearers = append(bearers, r.Header.Get("Authorization"))
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	c, err := NewMeta(srv.URL+"/mcp", "test")
	require.NoError(t, err)
	return c, &bearers
}

// ProviderAppsGranted reads muster's core_auth_status, which starts no sign-in.
func TestProviderAppsGranted(t *testing.T) {
	status := mcp.NewToolResultStructured(map[string]any{"servers": []any{}, "providerApps": []any{
		map[string]any{"name": "github", "status": "connected"},
		map[string]any{"name": "gitlab", "status": "auth_required", "auth_tool": AuthLoginTool},
		map[string]any{"name": "chatgpt", "status": "pending"},
	}}, "status")
	c, bearers := startMuster(t, func(tool, app string) *mcp.CallToolResult {
		require.Equal(t, AuthStatusTool, tool)
		require.Empty(t, app)
		return status
	})
	granted, err := c.ProviderAppsGranted(t.Context(), "id-token")
	require.NoError(t, err)
	require.Equal(t, map[string]bool{"github": true, "gitlab": false, "chatgpt": false}, granted)
	require.NotEmpty(t, *bearers)
	for _, b := range *bearers {
		assert.Equal(t, "Bearer id-token", b, "as the caller")
	}

	status = mcp.NewToolResultError("Rate limit exceeded.")
	_, err = c.ProviderAppsGranted(t.Context(), "id-token")
	var toolErr *ToolError
	require.ErrorAs(t, err, &toolErr)

	status = mcp.NewToolResultText("no JSON")
	_, err = c.ProviderAppsGranted(t.Context(), "id-token")
	require.ErrorIs(t, err, ErrMalformed)
}

// A caller that declared no URL mode elicitation cannot be shown a sign-in, so
// muster is not asked to start one.
func TestRequestProviderAppGrantAsksOnlyForACallerThatTakesURLs(t *testing.T) {
	c, bearers := startMuster(t, func(string, string) *mcp.CallToolResult { return mcp.NewToolResultError("unexpected call") })
	granted, err := c.RequestProviderAppGrant(t.Context(), "id-token", "gitlab")
	require.NoError(t, err)
	require.False(t, granted)
	require.Empty(t, *bearers)
}
