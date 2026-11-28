package cmd

import (
	"io"
	"log/slog"
	"testing"

	"github.com/giantswarm/mcp-oauth/oauthconfig"
	"github.com/giantswarm/mcp-oauth/providers/dex"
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
	o.clients = "bumblebee-principal=bumblebee"
	_, err = o.verifier(false, withDex, quiet)
	assert.ErrorContains(t, err, "needs --enable-oauth")

	v, err = o.verifier(true, withDex, quiet)
	require.NoError(t, err, "the issuer defaults to the Dex people sign in with")
	assert.Equal(t, []string{"bumblebee-principal"}, v.Clients())
	assert.Equal(t, []string{"list_organization_members"}, v.Tools())

	_, err = o.verifier(true, oauthconfig.Settings{}, quiet)
	assert.ErrorContains(t, err, "--principal-issuer", "no Dex to default to")

	bad := o
	bad.clients = "bumblebee-principal"
	_, err = bad.verifier(true, withDex, quiet)
	assert.ErrorContains(t, err, "<client ID>=<organization>")

	own := o
	own.clients = "agent-manager=bumblebee"
	_, err = own.verifier(true, withDex, quiet)
	assert.ErrorContains(t, err, "agent-manager's own Dex client")
}
