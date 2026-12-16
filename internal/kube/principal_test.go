package kube

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/rest"

	"github.com/giantswarm/agent-manager/internal/idtoken"
	"github.com/giantswarm/agent-manager/internal/principal"
)

// An organization's principal runs as the ServiceAccount impersonating
// client:<client ID>, once per principal; a person's request still presents
// the person's own token, and a principal reaches no workload cluster.
func TestPrincipalProviderImpersonatesThePrincipal(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		assert.Equal(t, "Bearer person-id-token", request.Header.Get("Authorization"))
		assert.Empty(t, request.Header.Get("Impersonate-User"))
		writer.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)
	base, err := fromRESTConfig(&rest.Config{Host: server.URL, BearerToken: "service-account-token"})
	require.NoError(t, err)
	p := WithPrincipals(NewCallerProvider(base, nil), base)
	assert.Equal(t, IdentityCaller, p.Identity(), "the wrapped provider's identity")

	ctx := principal.ContextWith(t.Context(), principal.Principal{Client: "org-a-principal", Organization: "org-a"})
	got, err := p.Client(ctx)
	require.NoError(t, err)
	clients, ok := got.(*Clients)
	require.True(t, ok)
	assert.Equal(t, "client:org-a-principal", clients.restCfg.Impersonate.UserName)
	assert.Empty(t, clients.restCfg.Impersonate.Groups)
	assert.Equal(t, base.restCfg.BearerToken, clients.restCfg.BearerToken, "the ServiceAccount's credential impersonates")
	assert.Empty(t, base.restCfg.Impersonate.UserName, "the ServiceAccount's own clients stay unchanged")

	again, err := p.Client(ctx)
	require.NoError(t, err)
	assert.Same(t, clients, again)

	_, err = p.Remote(ctx, []byte("kubeconfig"))
	assert.ErrorIs(t, err, ErrPrincipalRemote)

	person, err := p.Client(idtoken.ContextWith(t.Context(), "person-id-token"))
	require.NoError(t, err)
	_, err = person.Discovery().RESTClient().Get().AbsPath("/version").Do(t.Context()).Raw()
	require.NoError(t, err)

	_, err = p.Client(t.Context())
	assert.ErrorIs(t, err, ErrNoCallerToken, "no caller: no fallback to the ServiceAccount")
}
