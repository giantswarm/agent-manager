package api

import (
	"context"
	"log/slog"
	"testing"

	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/agent-manager/internal/kube"
	"github.com/giantswarm/agent-manager/internal/organizations"
	"github.com/giantswarm/agent-manager/internal/principal"
)

// asPrincipal hands an organization's principal the fixture's fake clients,
// as kube.PrincipalProvider hands it the ServiceAccount impersonating it.
type asPrincipal struct{ callerOnly }

func (p asPrincipal) Client(ctx context.Context) (kube.Client, error) {
	if _, ok := principal.FromContext(ctx); ok {
		return p.c, nil
	}
	return p.callerOnly.Client(ctx)
}

// principalServer is the fixture's MCP server serving an organization's
// principal list_organization_members.
func principalServer(t *testing.T, f *orgFixture) *mcpserver.MCPServer {
	t.Helper()
	svc, _ := newService(t)
	provider := asPrincipal{callerOnly{c: kube.FromInterfaces(f.dyn, f.typed, f.typed.Discovery())}}
	orgs := organizations.New(provider, f.cfg, slog.New(slog.NewJSONHandler(f.logs, nil)))
	srv := NewMCPServer(svc, "test", WithOrganizations(orgs), WithLifecycle(t.Context()),
		WithPrincipalTools([]string{ToolListOrganizationMembers}))
	require.NoError(t, CheckPrincipalTools(srv, []string{ToolListOrganizationMembers}))
	return srv
}

// The principal of payments reads payments's members; every other call it
// makes is refused before anything is read: another organization, a tool
// outside its list, a write. A person's call is served as before.
func TestPrincipalGate(t *testing.T) {
	f := newOrgFixture(t)
	srv := principalServer(t, f)
	ctx := principal.ContextWith(t.Context(), principal.Principal{Client: "payments-principal", Organization: "payments"})
	calls := func() int { return len(f.dyn.Actions()) + len(f.typed.Actions()) + len(f.sa.Actions()) }

	text, isErr := callToolCtx(t, ctx, srv, ToolListOrganizationMembers, map[string]any{"organization": "payments"})
	require.False(t, isErr, text)
	assert.Contains(t, text, `"organization":"payments"`)

	for name, tc := range map[string]struct {
		tool   string
		args   map[string]any
		reason string
	}{
		"another organization": {ToolListOrganizationMembers, map[string]any{"organization": "billing"},
			`client:payments-principal is the principal of organization payments and acts for it alone, not for organization "billing"`},
		"a tool outside the list": {ToolGetOrganization, map[string]any{"organization": "payments"},
			"tool get_organization is not served to an organization's principal"},
		"a write": {ToolAddOrganizationMember, map[string]any{"organization": "payments", "role": "user", "group": "payments-team"},
			"tool add_organization_member is not served to an organization's principal"},
		"an agent tool": {"list_agents", map[string]any{}, "tool list_agents is not served"},
	} {
		t.Run(name, func(t *testing.T) {
			before := calls()
			text, isErr := callToolCtx(t, ctx, srv, tc.tool, tc.args)
			require.True(t, isErr, text)
			assert.Contains(t, text, "forbidden: ")
			assert.Contains(t, text, tc.reason)
			assert.Equal(t, before, calls(), "refused before any read")
		})
	}

	text, isErr = callToolCtx(t, f.ctx, srv, ToolGetOrganization, map[string]any{"name": "payments"})
	assert.False(t, isErr, "a person's call is served as before: %s", text)
}

// Without WithPrincipalTools a principal is served nothing.
func TestPrincipalGateServesNothingByDefault(t *testing.T) {
	f := newOrgFixture(t)
	ctx := principal.ContextWith(t.Context(), principal.Principal{Client: "payments-principal", Organization: "payments"})
	text, isErr := callToolCtx(t, ctx, f.srv, ToolListOrganizationMembers, map[string]any{"organization": "payments"})
	require.True(t, isErr, text)
	assert.Contains(t, text, "is served only no tool")
}

// A principal's tool must be served, read-only and held to an organization
// by a required argument; list_organization_members is all three.
func TestCheckPrincipalTools(t *testing.T) {
	f := newOrgFixture(t)
	tool := f.srv.GetTool(ToolListOrganizationMembers)
	require.NotNil(t, tool)
	require.NotNil(t, tool.Tool.Annotations.ReadOnlyHint)
	assert.True(t, *tool.Tool.Annotations.ReadOnlyHint, "list_organization_members carries readOnlyHint: true")
	require.NoError(t, CheckPrincipalTools(f.srv, []string{ToolListOrganizationMembers}))

	for name, tc := range map[string]struct {
		tool   string
		reason string
	}{
		"unknown":               {"list_everything", "is not served"},
		"a write":               {ToolAddOrganizationMember, "is not read-only"},
		"a read of no one org":  {ToolListOrganizations, "takes no required organization"},
		"an agent tool, a read": {"list_agents", "takes no required organization"},
	} {
		err := CheckPrincipalTools(f.srv, []string{ToolListOrganizationMembers, tc.tool})
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), tc.reason, name)
	}
}
