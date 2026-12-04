package cmd

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/giantswarm/mcp-oauth/oauthconfig"
	"github.com/giantswarm/mcp-oauth/providers/dex"
	"github.com/giantswarm/mcp-oauth/providers/google"
	oauthserver "github.com/giantswarm/mcp-oauth/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/agent-manager/internal/oci"
)

func TestToolchainSourceReadsTheRegistryConfig(t *testing.T) {
	dir := t.TempDir()
	config := filepath.Join(dir, ".dockerconfigjson")
	// A fixture: no registry knows these credentials.
	require.NoError(t, os.WriteFile(config, []byte(`{"auths":{"private.example.io":{"username":"fixture","password":"fixture"}}}`), 0o600))

	creds, err := toolchainRegistryCredentials(config)
	require.NoError(t, err)
	assert.Equal(t, map[string]oci.Basic{"private.example.io": {Username: "fixture", Password: "fixture"}}, creds)

	for name, path := range map[string]string{"no flag": "", "no Secret mounted": filepath.Join(dir, "absent")} {
		creds, err := toolchainRegistryCredentials(path)
		require.NoError(t, err, name)
		assert.Nil(t, creds, "%s: every registry is read anonymously", name)
	}

	src, err := toolchainSource("gsoci.azurecr.io/giantswarm/agent-toolchains", config)
	require.NoError(t, err)
	assert.Equal(t, oci.Reference{Host: "gsoci.azurecr.io", Repository: "giantswarm/agent-toolchains"}, src.Repository)

	_, err = toolchainSource("", config)
	require.ErrorContains(t, err, "--toolchain-registry-config needs --toolchain-repository")

	require.NoError(t, os.WriteFile(config, []byte(`auths`), 0o600))
	_, err = toolchainSource("gsoci.azurecr.io/giantswarm/agent-toolchains", config)
	require.ErrorContains(t, err, "--toolchain-registry-config")
}

// dexSettings are OAuth settings whose people sign in with Dex.
var dexSettings = oauthconfig.Settings{Dex: &dex.Config{IssuerURL: "https://identity.example.com"}}

func TestValidateGitHubTokenExchangeOptions(t *testing.T) {
	exchange := func() *serveOptions {
		return &serveOptions{ // #nosec G101 -- configuration fixture with a path, no secret value
			oauthEnabled:             true,
			downstreamOAuth:          true,
			githubExchangeEndpoint:   "https://broker.example.com/oauth/token",
			githubExchangeAudience:   "manager-app",
			githubExchangeSecretFile: "/etc/agent-manager/github-token-exchange/client-secret",
		}
	}

	options := exchange()
	options.githubExchangeClient = "manager-client"
	require.NoError(t, validateCredentialOptions(options, dexSettings), "the client ID flag")
	resourceOnly := oauthconfig.Settings{TrustedIssuers: []oauthserver.TrustedIssuer{{Issuer: "https://identity.example.com", OpenIDProvider: true}}}
	require.NoError(t, validateCredentialOptions(options, resourceOnly))
	issuer, err := githubSubjectIssuer(resourceOnly)
	require.NoError(t, err)
	require.Equal(t, "https://identity.example.com", issuer)
	resourceOnly.TrustedIssuers = append(resourceOnly.TrustedIssuers, oauthserver.TrustedIssuer{Issuer: "https://other.example.com", OpenIDProvider: true})
	require.ErrorContains(t, validateCredentialOptions(options, resourceOnly), "exactly one trusted openIDProvider")

	options = exchange()
	options.githubExchangeClientFile = "/etc/agent-manager/github-token-exchange/client-id"
	require.NoError(t, validateCredentialOptions(options, dexSettings), "the client ID file")

	require.Error(t, validateCredentialOptions(exchange(), dexSettings), "neither client ID nor its file")

	for name, mutate := range map[string]func(*serveOptions){
		"OAuth off":            func(options *serveOptions) { options.oauthEnabled = false },
		"downstream OAuth off": func(options *serveOptions) { options.downstreamOAuth = false },
	} {
		t.Run(name, func(t *testing.T) {
			options := exchange()
			options.githubExchangeClient = "manager-client"
			mutate(options)
			require.EqualError(t, validateCredentialOptions(options, dexSettings), "GitHub token exchange requires OAuth and downstream OAuth")
		})
	}
	options = exchange()
	options.githubExchangeClient = "manager-client"
	require.EqualError(t, validateCredentialOptions(options, oauthconfig.Settings{Google: &google.Config{}}), "GitHub token exchange requires a Dex upstream or exactly one trusted openIDProvider in resource-server-only mode")

	require.ErrorContains(t, validateCredentialOptions(&serveOptions{githubExchangeClientFile: "/etc/agent-manager/github-token-exchange/client-id"}, dexSettings), "--github-token-exchange-endpoint")
}

func TestCredentialAPIOptions(t *testing.T) {
	options := serveOptions{oauthEnabled: true, downstreamOAuth: true, credentialAPIURL: "http://credential-api.agent-platform-credential-api.svc:8080", credentialAPITokenFile: "/var/run/secrets/credential-api/token"} // #nosec G101 -- a URL and a file path, no credential
	require.NoError(t, validateCredentialOptions(&options, dexSettings))
	for _, missing := range []string{"OAuth", "downstream", "token"} {
		incomplete := options
		switch missing {
		case "OAuth":
			incomplete.oauthEnabled = false
		case "downstream":
			incomplete.downstreamOAuth = false
		case "token":
			incomplete.credentialAPITokenFile = ""
		}
		require.Error(t, validateCredentialOptions(&incomplete, dexSettings), missing)
	}
}

func TestOrganizationToolsNeedTenancyOrCredentialAPI(t *testing.T) {
	require.False(t, organizationToolsEnabled(&serveOptions{oauthEnabled: true, downstreamOAuth: true}))
	require.True(t, organizationToolsEnabled(&serveOptions{multiTenant: true, downstreamOAuth: true}))
	require.True(t, organizationToolsEnabled(&serveOptions{oauthEnabled: true, downstreamOAuth: true, credentialAPIURL: "http://credential-api:8080"})) // #nosec G101 -- a URL, no credential
}

func TestWarnDeprecatedOAuthOptions(t *testing.T) {
	tests := []struct {
		name     string
		options  serveOptions
		wantWarn string
	}{
		{name: "allow-private-oauth-urls set", options: serveOptions{dexAllowPrivateIP: true}, wantWarn: "--allow-private-oauth-urls (AGENT_MANAGER_OAUTH_ALLOW_PRIVATE_URLS) has no effect"},
		{name: "sso-allow-private-ips set", options: serveOptions{ssoAllowPrivateIPs: true}, wantWarn: "--sso-allow-private-ips (SSO_ALLOW_PRIVATE_IPS) has no effect"},
		{name: "none set"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var output bytes.Buffer
			warnDeprecatedOAuthOptions(&tc.options, slog.New(slog.NewTextHandler(&output, nil)))
			if tc.wantWarn == "" {
				assert.Empty(t, output.String())
				return
			}
			assert.Contains(t, output.String(), tc.wantWarn)
		})
	}
}
