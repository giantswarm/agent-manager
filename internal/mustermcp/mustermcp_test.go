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

// startMuster serves muster's call_tool with core_auth_login app=<app>
// answered by answer, serialised into call_tool's text as muster does.
func startMuster(t *testing.T, answer func(app string) *mcp.CallToolResult) (*Client, *[]string) {
	t.Helper()
	var bearers []string
	s := mcpserver.NewMCPServer("muster", "test")
	s.AddTool(mcp.NewTool(MetaCallTool), func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := req.GetArguments()
		inner, _ := args["arguments"].(map[string]any)
		app, _ := inner["app"].(string)
		if args["name"] != AuthLoginTool || app == "" || inner["server"] != nil {
			return mcp.NewToolResultError("unexpected call"), nil
		}
		raw, err := json.Marshal(answer(app))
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

func TestProviderAppGranted(t *testing.T) {
	c, bearers := startMuster(t, func(app string) *mcp.CallToolResult {
		switch app {
		case "github":
			return mcp.NewToolResultStructured(map[string]any{"status": "connected", "app": app}, "muster holds your grant")
		case "gitlab":
			return mcp.NewToolResultStructured(map[string]any{"authUrl": "https://muster.example/oauth/start", "app": app}, "Authentication Required")
		case "chatgpt":
			return mcp.NewToolResultStructured(map[string]any{"status": "auth_required", "app": app}, "Open https://auth.openai.com/codex/device and enter ABCD-1234")
		default:
			return mcp.NewToolResultError("Provider App '" + app + "' not found (configured: github).")
		}
	})
	ctx := t.Context()

	for app, want := range map[string]bool{"github": true, "gitlab": false, "chatgpt": false} {
		granted, err := c.ProviderAppGranted(ctx, "id-token", app)
		require.NoError(t, err, app)
		assert.Equal(t, want, granted, app)
	}

	_, err := c.ProviderAppGranted(ctx, "id-token", "vault")
	var toolErr *ToolError
	require.ErrorAs(t, err, &toolErr)
	assert.Contains(t, toolErr.Message, "not found")

	require.NotEmpty(t, *bearers)
	for _, b := range *bearers {
		assert.Equal(t, "Bearer id-token", b, "as the caller")
	}
}
