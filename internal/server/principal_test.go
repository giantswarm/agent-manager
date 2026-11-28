package server

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/giantswarm/mcp-oauth/handler"
	"github.com/giantswarm/mcp-oauth/providers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kubefake "k8s.io/client-go/kubernetes/fake"

	"github.com/giantswarm/agent-manager/internal/agents"
	"github.com/giantswarm/agent-manager/internal/api"
	"github.com/giantswarm/agent-manager/internal/kube"
	"github.com/giantswarm/agent-manager/internal/kube/kubetest"
	"github.com/giantswarm/agent-manager/internal/principal"
	"github.com/giantswarm/agent-manager/internal/principal/principaltest"
)

// An organization's principal is served the MCP endpoint next to people,
// through the assembled server: its token is verified by the principal
// verifier alone, the REST API refuses it, a token that is no principal's
// own is refused before MCP sees it, and a person's request takes mcp-oauth's
// path as before.
func TestServerServesAnOrganizationPrincipal(t *testing.T) {
	idp := newFakeIdP(t)
	dex := principaltest.NewDex(t)
	principals, err := principal.NewVerifier(principal.Config{
		Issuer: dex.URL, Audience: "agent-manager",
		Clients: map[string]string{"org-a-principal": "org-a"},
		Tools:   []string{api.ToolListOrganizationMembers},
	}, principal.WithKeys(dex.Keys()), principal.WithLogger(quiet()))
	require.NoError(t, err)

	dyn := kubetest.NewDynamicClient()
	typed := kubefake.NewClientset()
	svc := agents.New(kube.NewServiceAccountProvider(kube.FromInterfaces(dyn, typed, typed.Discovery())), embeddedChart{}, nil, nil, agents.Config{Version: "test"}, nil)
	cfg := idp.config(t, true)
	mcpSrv := api.NewMCPServer(svc, "test", api.WithPrincipalTools(principals.Tools()))
	srv, err := New(Config{Addr: "127.0.0.1:0", MCPEnabled: true, OAuth: &cfg, Principals: principals}, svc, mcpSrv, quiet())
	require.NoError(t, err)
	t.Cleanup(func() { srv.oauth.shutdown(context.Background()) })
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	do := func(method, path, bearer, session, body string) *http.Response {
		req, err := http.NewRequest(method, ts.URL+path, bytes.NewBufferString(body))
		require.NoError(t, err)
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		if session != "" {
			req.Header.Set("Mcp-Session-Id", session)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		t.Cleanup(func() { _ = resp.Body.Close() })
		return resp
	}
	read := func(resp *http.Response) string {
		body, _ := io.ReadAll(resp.Body)
		return string(body)
	}
	const initialize = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"muster","version":"test"}}}`

	token := dex.Sign(t, dex.Claims("org-a-principal", "agent-manager"))
	resp := do(http.MethodPost, "/mcp", token, "", initialize)
	require.Equal(t, http.StatusOK, resp.StatusCode, read(resp))
	session := resp.Header.Get("Mcp-Session-Id")
	require.NotEmpty(t, session)

	resp = do(http.MethodPost, "/mcp", token, session, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list_agents","arguments":{}}}`)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, read(resp), "tool list_agents is not served to an organization's principal", "a tool outside its list is refused")

	resp = do(http.MethodGet, "/api/v1/info", token, "", "")
	assert.Equal(t, http.StatusForbidden, resp.StatusCode, "the REST API serves people")
	assert.Contains(t, resp.Header.Get("WWW-Authenticate"), `error="insufficient_scope"`)

	wrongAudience := dex.Claims("org-a-principal", "forge-pro")
	resp = do(http.MethodPost, "/mcp", dex.Sign(t, wrongAudience), "", initialize)
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	assert.Contains(t, read(resp), "another audience, not agent-manager")

	resp = do(http.MethodPost, "/mcp", dex.Sign(t, dex.Claims("forge-devctl", "agent-manager")), "", initialize)
	assert.Equal(t, http.StatusForbidden, resp.StatusCode, "an azp no organization's principal")

	throughPrincipal := dex.Claims("org-a-principal", "agent-manager")
	throughPrincipal["sub"] = principaltest.PersonSubject("alice", "ldap")
	resp = do(http.MethodPost, "/mcp", dex.Sign(t, throughPrincipal), "", initialize)
	assert.Equal(t, http.StatusForbidden, resp.StatusCode, "a person through the principal's client")

	resp = do(http.MethodPost, "/mcp", "", "", initialize)
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode, "a request without a token: mcp-oauth answers, as before")
	assert.Contains(t, resp.Header.Get("WWW-Authenticate"), "resource_metadata", "mcp-oauth's challenge, not the principal verifier's")

	resp = do(http.MethodPost, "/mcp", "not-a-principal-token", "", initialize)
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode, "any other bearer: mcp-oauth decides, as before")
}

func TestPrincipalsNeedOAuth(t *testing.T) {
	dex := principaltest.NewDex(t)
	principals, err := principal.NewVerifier(principal.Config{
		Issuer: dex.URL, Audience: "agent-manager",
		Clients: map[string]string{"org-a-principal": "org-a"},
		Tools:   []string{api.ToolListOrganizationMembers},
	}, principal.WithKeys(dex.Keys()))
	require.NoError(t, err)
	dyn := kubetest.NewDynamicClient()
	typed := kubefake.NewClientset()
	svc := agents.New(kube.NewServiceAccountProvider(kube.FromInterfaces(dyn, typed, typed.Discovery())), embeddedChart{}, nil, nil, agents.Config{Version: "test"}, nil)
	_, err = New(Config{Addr: "127.0.0.1:0", MCPEnabled: true, Principals: principals}, svc, api.NewMCPServer(svc, "test"), quiet())
	assert.ErrorContains(t, err, "need OAuth")
}

// The person path refuses a caller whose subject is a Dex client's own,
// whatever token carried it: a principal's Dex token a trusted issuer
// accepted, or a token this server issued for it by token exchange. A
// person's subject, with its connector, is served as before.
func TestPersonPathRefusesADexClientsOwnIdentity(t *testing.T) {
	o := &oauthRuntime{log: quiet()}
	reached := false
	h := o.refuseClients(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached = true
		w.WriteHeader(http.StatusNoContent)
	}))
	serve := func(user *providers.UserInfo) *httptest.ResponseRecorder {
		reached = false
		req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
		req = req.WithContext(handler.ContextWithUserInfo(req.Context(), user))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	for name, user := range map[string]*providers.UserInfo{
		"a principal's Dex token, as a trusted issuer accepts it": {Issuer: "https://dex.example.com", ID: principal.DexClientSubject("org-a-principal"), ClientID: "org-a-principal"},
		"this server's token for it, from token exchange":         {Issuer: "https://agent-manager.example.com", ID: principal.DexClientSubject("org-a-principal")},
		"a client subject mapped as the username":                 {Issuer: "https://dex.example.com", ID: "x", Username: principal.DexClientSubject("forge-devctl")},
	} {
		rec := serve(user)
		assert.False(t, reached, name)
		assert.Equal(t, http.StatusForbidden, rec.Code, name)
		assert.Contains(t, rec.Header().Get("WWW-Authenticate"), `error="insufficient_scope"`, name)
	}

	rec := serve(&providers.UserInfo{Issuer: "https://dex.example.com", ID: principaltest.PersonSubject("alice", "ldap"), Email: "alice@example.com"})
	assert.True(t, reached, "a person is served as before")
	assert.Equal(t, http.StatusNoContent, rec.Code)
}
