// Package server assembles the single HTTP listener: health endpoints, the
// REST API and the MCP streamable-HTTP endpoint, both behind the same OAuth
// guard when configured. Without OAuth there is no authentication here: only
// a server nothing but a trusted proxy can reach (the agentgateway JWT policy
// in front of the route, muster in front of the MCP endpoint) runs that way,
// and it then acts as its ServiceAccount.
package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/giantswarm/mcp-toolkit/httpx"
	"github.com/giantswarm/mcp-toolkit/telemetry/tracing"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/giantswarm/agent-manager/internal/agents"
	"github.com/giantswarm/agent-manager/internal/api"
	"github.com/giantswarm/agent-manager/internal/organizations"
	"github.com/giantswarm/agent-manager/internal/principal"
)

// Config configures the listener.
type Config struct {
	Addr       string
	MCPEnabled bool
	MCPPath    string
	// OAuth, when set, makes the server an OAuth 2.1 resource server: the MCP
	// endpoint and the REST API require a bearer token the platform IdP
	// issued (forwarded by muster / sent by the portal) or this server's own,
	// and every call carries the caller's identity. Off: anonymous, acting as
	// the ServiceAccount.
	OAuth *OAuthConfig
	// Organizations serves the REST API's credential route; nil: it
	// answers unsupported.
	Organizations *organizations.Service
	// Principals, with OAuth, serves the MCP endpoint to an organization's
	// principal: a bearer that is a principal's is verified by it alone and
	// never by the person's OAuth path, and the REST API refuses it. nil
	// serves no principal.
	Principals *principal.Verifier
	// Origins names the Host values a proxy in front of the listener keeps
	// and the browser origins trusted on the MCP endpoint
	// (httpx.OriginPolicyFromEnv). Empty: same-origin browsers and clients
	// without browser headers only.
	Origins httpx.OriginPolicy
}

// Server is the assembled HTTP server.
type Server struct {
	http       *http.Server
	oauth      *oauthRuntime
	principals *principal.Verifier
	log        *slog.Logger
}

// New builds the server.
func New(cfg Config, svc *agents.Service, mcpSrv *mcpserver.MCPServer, log *slog.Logger) (*Server, error) {
	if log == nil {
		log = slog.Default()
	}
	if cfg.MCPPath == "" {
		cfg.MCPPath = "/mcp"
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	// Readiness does not track the API server or the chart registry: the API
	// must stay reachable so clients read the failure from the response
	// (a 403 on a write, get_info's chart.error) instead of an unready
	// Service.
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})

	s := &Server{log: log, principals: cfg.Principals}
	if cfg.Principals != nil && cfg.OAuth == nil {
		return nil, errors.New("organization principals need OAuth: without it the server authenticates no caller")
	}
	if cfg.OAuth != nil {
		o, err := newOAuth(*cfg.OAuth, cfg.MCPPath, log)
		if err != nil {
			return nil, err
		}
		o.register(mux)
		s.oauth = o
	}

	// The REST API on its own mux so one guard covers every route; the
	// health endpoints above and the OAuth metadata stay open.
	rest := http.NewServeMux()
	api.NewREST(svc, log, api.WithOrganizations(cfg.Organizations)).Register(rest)
	mux.Handle(api.Prefix+"/", s.guard(rest, refusePrincipal))

	if cfg.MCPEnabled && mcpSrv != nil {
		// mcp-go reads a POST body whole before validating it
		// (CVE-2026-108859); the bound keeps that read to what the REST API
		// accepts.
		mcpHandler := mcpserver.NewStreamableHTTPServer(mcpSrv, mcpserver.WithEndpointPath(cfg.MCPPath), mcpserver.WithAllowedHosts(cfg.Origins.AllowedHosts...))
		protected, err := httpx.ProtectOriginWith(s.guard(mcpHandler, mcpHandler), cfg.Origins)
		if err != nil {
			return nil, fmt.Errorf("MCP origin policy: %w", err)
		}
		mux.Handle(cfg.MCPPath, http.MaxBytesHandler(protected, maxMCPBodyBytes))
	}
	s.http = &http.Server{
		Addr:              cfg.Addr,
		Handler:           traced(mux),
		ReadHeaderTimeout: 10 * time.Second,
		// No WriteTimeout: MCP streams outlive any fixed value.
		IdleTimeout: 120 * time.Second,
	}
	return s, nil
}

// traced opens a server span per request, joined to an inbound traceparent,
// named after the matched route so the name stays low-cardinality. Probes
// are not traced.
func traced(mux *http.ServeMux) http.Handler {
	return tracing.HTTPHandler(mux, "agent-manager",
		otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string {
			switch {
			case r.Pattern == "":
				return r.Method
			case strings.Contains(r.Pattern, " "):
				return r.Pattern
			default:
				return r.Method + " " + r.Pattern
			}
		}),
	)
}

// guard requires an authenticated caller when OAuth is on: a person through
// mcp-oauth, and with principals configured an organization's principal,
// whose verified request goes to forPrincipal instead.
func (s *Server) guard(next, forPrincipal http.Handler) http.Handler {
	if s.oauth == nil {
		return next
	}
	person := s.oauth.protect(next)
	if s.principals == nil {
		return person
	}
	return s.principals.Route(person, forPrincipal)
}

// refusePrincipal answers an organization principal on the REST API, which
// serves people: a principal is served MCP tools only.
var refusePrincipal = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
	principal.Refuse(w, &principal.Refusal{Status: http.StatusForbidden,
		Reason: "the REST API serves people: an organization's principal is served the read-only MCP tools of its own organization only"})
})

// maxMCPBodyBytes bounds an MCP request body, as the REST API bounds its own.
const maxMCPBodyBytes = 1 << 20

// Handler exposes the mux (tests).
func (s *Server) Handler() http.Handler { return s.http.Handler }

// Run serves until ctx is done, then shuts down gracefully.
func (s *Server) Run(ctx context.Context) error {
	errCh := make(chan error, 1)
	go func() {
		s.log.Info("listening", "addr", s.http.Addr)
		if err := s.http.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()
	select {
	case err := <-errCh:
		if err != nil {
			return fmt.Errorf("http server: %w", err)
		}
		return nil
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if s.oauth != nil {
		s.oauth.shutdown(shutdownCtx)
	}
	if err := s.http.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	s.log.Info("server stopped")
	return nil
}
