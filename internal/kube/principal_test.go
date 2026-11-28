package kube

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/agent-manager/internal/idtoken"
	"github.com/giantswarm/agent-manager/internal/principal"
)

// An organization's principal runs as the ServiceAccount impersonating
// client:<client ID>, once per principal; a person's request still presents
// the person's own token, and a principal reaches no workload cluster.
func TestPrincipalProviderImpersonatesThePrincipal(t *testing.T) {
	base := testClients(t)
	p := WithPrincipals(NewCallerProvider(base, nil), base)
	assert.Equal(t, IdentityCaller, p.Identity(), "the wrapped provider's identity")

	ctx := principal.ContextWith(t.Context(), principal.Principal{Client: "bumblebee-principal", Organization: "bumblebee"})
	got, err := p.Client(ctx)
	require.NoError(t, err)
	clients, ok := got.(*Clients)
	require.True(t, ok)
	assert.Equal(t, "client:bumblebee-principal", clients.restCfg.Impersonate.UserName)
	assert.Empty(t, clients.restCfg.Impersonate.Groups)
	assert.Equal(t, base.restCfg.BearerTokenFile, clients.restCfg.BearerTokenFile, "the ServiceAccount's credential impersonates")
	assert.Empty(t, base.restCfg.Impersonate.UserName, "the ServiceAccount's own clients stay unchanged")

	again, err := p.Client(ctx)
	require.NoError(t, err)
	assert.Same(t, clients, again)

	_, err = p.Remote(ctx, []byte("kubeconfig"))
	assert.ErrorIs(t, err, ErrPrincipalRemote)

	person, err := p.Client(idtoken.ContextWith(t.Context(), "person-id-token"))
	require.NoError(t, err)
	assert.Equal(t, "person-id-token", person.(*Clients).restCfg.BearerToken)
	assert.Empty(t, person.(*Clients).restCfg.Impersonate.UserName)

	_, err = p.Client(t.Context())
	assert.ErrorIs(t, err, ErrNoCallerToken, "no caller: no fallback to the ServiceAccount")
}
