package cmd

import (
	"errors"
	"fmt"
	"log/slog"

	"github.com/giantswarm/mcp-oauth/oauthconfig"
	"github.com/spf13/cobra"

	"github.com/giantswarm/agent-manager/internal/api"
	"github.com/giantswarm/agent-manager/internal/principal"
)

// principalOptions configure the organization principals agent-manager
// serves (docs/organization-principals.md).
type principalOptions struct {
	clients  string
	issuer   string
	audience string
	tools    string
}

// defaultPrincipalAudience is agent-manager's own Dex client, the audience
// of a principal's token: what muster's MCPServer for agent-manager names in
// spec.auth.principalAudience.
const defaultPrincipalAudience = "agent-manager"

func (p *principalOptions) addFlags(cmd *cobra.Command) {
	f := cmd.Flags()
	f.StringVar(&p.clients, "principal-clients", envOr("AGENT_MANAGER_PRINCIPAL_CLIENTS", ""), "Organization principals served the read-only --principal-tools for their own organization: comma-separated <Dex client ID>=<organization> pairs, the principal's Dex client and the name of its Organization (bumblebee-principal=bumblebee). Empty: no principal is served. Needs --enable-oauth (AGENT_MANAGER_PRINCIPAL_CLIENTS)")
	f.StringVar(&p.issuer, "principal-issuer", envOr("AGENT_MANAGER_PRINCIPAL_ISSUER", ""), "The Dex issuer that signs the principals' tokens; empty: OAUTH_DEX_ISSUER_URL, the Dex people sign in with (AGENT_MANAGER_PRINCIPAL_ISSUER)")
	f.StringVar(&p.audience, "principal-audience", envOr("AGENT_MANAGER_PRINCIPAL_AUDIENCE", defaultPrincipalAudience), "agent-manager's own Dex client, which lists the principal clients in its trustedPeers: a principal's token must hold it in aud (AGENT_MANAGER_PRINCIPAL_AUDIENCE)")
	f.StringVar(&p.tools, "principal-tools", envOr("AGENT_MANAGER_PRINCIPAL_TOOLS", api.ToolListOrganizationMembers), "Comma-separated tools a principal is served, for its own organization only; each must be read-only and take an organization, or the server does not start (AGENT_MANAGER_PRINCIPAL_TOOLS)")
}

// enabled reports whether any principal is configured.
func (p *principalOptions) enabled() bool { return p.clients != "" }

// verifier builds the principals' verifier from the options and the OAuth
// settings: nil when no principal is configured. The issuer defaults to the
// Dex people sign in with, and its CA and private-address hosts are those of
// mcp-oauth's forwarded-token JWKS client.
func (p *principalOptions) verifier(oauthEnabled bool, settings oauthconfig.Settings, log *slog.Logger) (*principal.Verifier, error) {
	if !p.enabled() {
		return nil, nil
	}
	if !oauthEnabled {
		return nil, errors.New("--principal-clients needs --enable-oauth: a principal is told from a person only where callers are authenticated")
	}
	clients, err := principal.ParseClients(p.clients)
	if err != nil {
		return nil, fmt.Errorf("--principal-clients: %w", err)
	}
	issuer := p.issuer
	if issuer == "" && settings.Dex != nil {
		issuer = settings.Dex.IssuerURL
	}
	if issuer == "" {
		return nil, errors.New("--principal-clients needs --principal-issuer or OAUTH_DEX_ISSUER_URL: the Dex that signs the principals' tokens")
	}
	opts := []principal.Option{principal.WithLogger(log)}
	if settings.Server != nil {
		roots := settings.Server.JWKSRootCAs
		if roots == nil && settings.RootCAFile != "" {
			if roots, err = oauthconfig.LoadRootCAs(settings.RootCAFile); err != nil {
				return nil, fmt.Errorf("organization principals: %w", err)
			}
		}
		opts = append(opts, principal.WithRootCAs(roots), principal.WithPrivateHosts(settings.Server.AllowPrivateIPJWKSHosts))
	}
	v, err := principal.NewVerifier(principal.Config{
		Issuer:   issuer,
		Audience: p.audience,
		Clients:  clients,
		Tools:    principal.ParseList(p.tools),
	}, opts...)
	if err != nil {
		return nil, err
	}
	log.Info("organization principals served", "issuer", issuer, "audience", p.audience, "clients", v.Clients(), "tools", v.Tools())
	return v, nil
}
