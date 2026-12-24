package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/giantswarm/mcp-toolkit/httpx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kubefake "k8s.io/client-go/kubernetes/fake"

	"github.com/giantswarm/agent-manager/internal/agents"
	"github.com/giantswarm/agent-manager/internal/api"
	"github.com/giantswarm/agent-manager/internal/chart"
	"github.com/giantswarm/agent-manager/internal/kube"
	"github.com/giantswarm/agent-manager/internal/kube/kubetest"
)

type embeddedChart struct{}

func (embeddedChart) Schema(context.Context) chart.Schema { return chart.EmbeddedSchema() }
func (embeddedChart) Info(context.Context) chart.Info     { return chart.Info{} }
func (embeddedChart) Name() string                        { return "agent" }
func (embeddedChart) OCIURL() string                      { return agents.DefaultChartOCIURL }
func (embeddedChart) SemverRange() string                 { return "x.x.x" }

// Without OAuth nothing guards the API: the deployment in front of it is the
// trust boundary and the service acts as its ServiceAccount.
func TestServerMountsHealthRESTAndMCP(t *testing.T) {
	dyn := kubetest.NewDynamicClient()
	typed := kubefake.NewClientset()
	svc := agents.New(kube.NewServiceAccountProvider(kube.FromInterfaces(dyn, typed, typed.Discovery())), embeddedChart{}, nil, nil, agents.Config{Version: "test"}, nil)
	srv, err := New(Config{Addr: "127.0.0.1:0", MCPEnabled: true}, svc, api.NewMCPServer(svc, "test"), nil)
	require.NoError(t, err)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	get := func(path string) int {
		resp, err := http.Get(ts.URL + path)
		require.NoError(t, err)
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	assert.Equal(t, http.StatusOK, get("/healthz"))
	assert.Equal(t, http.StatusOK, get("/readyz"))
	assert.Equal(t, http.StatusOK, get("/api/v1/info"))

	// The MCP endpoint answers an initialize.
	body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"t","version":"0"}}}`
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusOK, resp.StatusCode)

	// A body beyond the bound is refused, and the endpoint keeps answering.
	big := `{"jsonrpc":"2.0","id":2,"method":"ping","params":{"pad":"` + strings.Repeat("x", maxMCPBodyBytes) + `"}}`
	req, _ = http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(big))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	tooBig, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = tooBig.Body.Close()
	assert.GreaterOrEqual(t, tooBig.StatusCode, 400)
	assert.Equal(t, http.StatusOK, get("/healthz"))
}

// A browser request from a foreign origin is refused; one without an Origin,
// from the server's own origin or from a trusted one passes. A proxy's Host
// is admitted once listed.
func TestMCPOriginPolicy(t *testing.T) {
	dyn := kubetest.NewDynamicClient()
	typed := kubefake.NewClientset()
	svc := agents.New(kube.NewServiceAccountProvider(kube.FromInterfaces(dyn, typed, typed.Discovery())), embeddedChart{}, nil, nil, agents.Config{Version: "test"}, nil)
	srv, err := New(Config{Addr: "127.0.0.1:0", MCPEnabled: true, Origins: httpx.OriginPolicy{
		AllowedHosts:   []string{"mcp.example.com"},
		TrustedOrigins: []string{"https://portal.example.com"},
	}}, svc, api.NewMCPServer(svc, "test"), nil)
	require.NoError(t, err)
	for name, tc := range map[string]struct {
		host, origin string
		want         int
	}{
		"no origin":      {"mcp.example.com", "", http.StatusOK},
		"own origin":     {"mcp.example.com", "https://mcp.example.com", http.StatusOK},
		"trusted origin": {"mcp.example.com", "https://portal.example.com", http.StatusOK},
		"foreign origin": {"mcp.example.com", "https://evil.example", http.StatusForbidden},
		"unlisted host":  {"evil.example", "", http.StatusForbidden},
	} {
		t.Run(name, func(t *testing.T) {
			body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"t","version":"0"}}}`
			r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/mcp", strings.NewReader(body))
			r.Host = tc.host
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Accept", "application/json, text/event-stream")
			if tc.origin != "" {
				r.Header.Set("Origin", tc.origin)
			}
			w := httptest.NewRecorder()
			srv.Handler().ServeHTTP(w, r)
			assert.Equal(t, tc.want, w.Code, w.Body.String())
		})
	}
}
