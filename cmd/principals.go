package cmd

import (
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"

	"github.com/giantswarm/mcp-oauth/oauthconfig"
	oauthserver "github.com/giantswarm/mcp-oauth/server"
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
	f.StringVar(&p.clients, "principal-clients", envOr("AGENT_MANAGER_PRINCIPAL_CLIENTS", ""), "Organization principals served the read-only --principal-tools for their own organization: comma-separated <Dex client ID>=<organization> pairs, the principal's Dex client and the name of its Organization (org-a-principal=org-a). Empty: no principal is served. Needs --enable-oauth (AGENT_MANAGER_PRINCIPAL_CLIENTS)")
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
	keys, err := principalKeys(issuer, settings)
	if err != nil {
		return nil, fmt.Errorf("organization principals: %w", err)
	}
	opts := []principal.Option{principal.WithLogger(log), principal.WithKeys(keys)}
	v, err := principal.NewVerifier(principal.Config{
		Issuer:   issuer,
		Audience: p.audience,
		Clients:  clients,
		Tools:    principal.ParseList(p.tools),
	}, opts...)
	if err != nil {
		return nil, err
	}
	log.Info("organization principals served", "issuer", issuer, "audience", p.audience, "clients", v.Clients(), "tools", v.Tools(),
		"jwks", keys.JwksURL, "privateJWKSHosts", keys.AllowPrivateIPJWKSHosts)
	return v, nil
}

// principalKeys is where and how the principals' Dex keys are fetched: the
// way people's tokens of the same Dex are validated, so both reach Dex with
// one address policy and one CA. That is the trusted issuer entry for issuer
// when OAUTH_TRUSTED_ISSUERS has one (the chart renders one for the Dex people
// sign in with); otherwise the options of mcp-oauth's forwarded-ID-token JWKS
// client, at Dex's <issuer>/keys: the issuer's host and
// OAUTH_ALLOW_PRIVATE_IP_JWKS_HOSTS may resolve privately, against
// OAUTH_DEX_CA_FILE's pool, or the root CA file's when one is set.
func principalKeys(issuer string, settings oauthconfig.Settings) (oauthserver.TrustedIssuer, error) {
	for _, entry := range settings.TrustedIssuers {
		if strings.TrimRight(entry.Issuer, "/") == strings.TrimRight(issuer, "/") {
			return entry, nil
		}
	}
	keys := oauthserver.TrustedIssuer{Issuer: issuer, JwksURL: strings.TrimRight(issuer, "/") + "/keys"}
	if u, err := url.Parse(issuer); err == nil && u.Hostname() != "" {
		keys.AllowPrivateIPJWKSHosts = []string{u.Hostname()}
	}
	if s := settings.Server; s != nil {
		keys.AllowPrivateIPJWKS = s.AllowPrivateIPJWKS //nolint:staticcheck // mirrors mcp-oauth's forwarded-ID-token JWKS client, deprecated setting included
		keys.AllowPrivateIPJWKSHosts = append(keys.AllowPrivateIPJWKSHosts, s.AllowPrivateIPJWKSHosts...)
		keys.RootCAs = s.JWKSRootCAs
	}
	if settings.RootCAFile != "" {
		roots, err := oauthconfig.LoadRootCAs(settings.RootCAFile)
		if err != nil {
			return oauthserver.TrustedIssuer{}, err
		}
		keys.RootCAs = roots
	}
	return keys, nil
}
