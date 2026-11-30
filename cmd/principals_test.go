package cmd

import (
	"crypto/x509"
	"io"
	"log/slog"
	"testing"

	"github.com/giantswarm/mcp-oauth/oauthconfig"
	"github.com/giantswarm/mcp-oauth/providers/dex"
	oauthserver "github.com/giantswarm/mcp-oauth/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPrincipalOptions(t *testing.T) {
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	withDex := oauthconfig.Settings{Dex: &dex.Config{IssuerURL: "https://dex.example.com"}}

	none := principalOptions{audience: defaultPrincipalAudience, tools: "list_organization_members"}
	v, err := none.verifier(false, oauthconfig.Settings{}, quiet)
	require.NoError(t, err)
	assert.Nil(t, v, "no principal client: none is served")

	o := none
	o.clients = "org-a-principal=org-a"
	_, err = o.verifier(false, withDex, quiet)
	assert.ErrorContains(t, err, "needs --enable-oauth")

	v, err = o.verifier(true, withDex, quiet)
	require.NoError(t, err, "the issuer defaults to the Dex people sign in with")
	assert.Equal(t, []string{"org-a-principal"}, v.Clients())
	assert.Equal(t, []string{"list_organization_members"}, v.Tools())

	_, err = o.verifier(true, oauthconfig.Settings{}, quiet)
	assert.ErrorContains(t, err, "--principal-issuer", "no Dex to default to")

	bad := o
	bad.clients = "org-a-principal"
	_, err = bad.verifier(true, withDex, quiet)
	assert.ErrorContains(t, err, "<client ID>=<organization>")

	own := o
	own.clients = "agent-manager=org-a"
	_, err = own.verifier(true, withDex, quiet)
	assert.ErrorContains(t, err, "agent-manager's own Dex client")
}

// The principals' keys are fetched the way people's tokens of the same Dex
// are validated: its trusted issuer entry when there is one, else the
// options of mcp-oauth's forwarded-ID-token JWKS client.
func TestPrincipalKeysFollowThePersonPath(t *testing.T) {
	roots := x509.NewCertPool()
	entry := oauthserver.TrustedIssuer{Issuer: "https://dex.example.com/", JwksURL: "https://dex.example.com/keys",
		AllowPrivateIPJWKSHosts: []string{"dex.example.com", "dex-keys.internal"}, RootCAs: roots, OpenIDProvider: true}
	keys, err := principalKeys("https://dex.example.com", oauthconfig.Settings{TrustedIssuers: []oauthserver.TrustedIssuer{
		{Issuer: "https://other.example.com", JwksURL: "https://other.example.com/keys"}, entry,
	}})
	require.NoError(t, err)
	assert.Equal(t, entry, keys, "the person path's own entry for the Dex")

	keys, err = principalKeys("https://dex.example.com/dex", oauthconfig.Settings{Server: &oauthserver.Config{
		AllowPrivateIPJWKSHosts: []string{"dex-keys.internal"}, JWKSRootCAs: roots,
	}})
	require.NoError(t, err)
	assert.Equal(t, "https://dex.example.com/dex/keys", keys.JwksURL)
	assert.Equal(t, []string{"dex.example.com", "dex-keys.internal"}, keys.AllowPrivateIPJWKSHosts, "the issuer's host and the listed ones, as for forwarded ID tokens")
	assert.Same(t, roots, keys.RootCAs)
	assert.False(t, keys.AllowPrivateIPJWKS) //nolint:staticcheck // the fallback lifts no guard of its own
}
