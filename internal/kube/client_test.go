package kube

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/giantswarm/mcp-oauth/handler"
	"github.com/giantswarm/mcp-oauth/providers"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/rest"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/giantswarm/agent-manager/internal/idtoken"
)

func testClients(t *testing.T) *Clients {
	t.Helper()
	c, err := fromRESTConfig(&rest.Config{ // #nosec G101 -- test fixture, not a credential
		Host:            "https://kubernetes.example.test:6443",
		BearerToken:     "service-account-token",
		BearerTokenFile: "/var/run/secrets/kubernetes.io/serviceaccount/token",
		UserAgent:       "agent-manager",
		TLSClientConfig: rest.TLSClientConfig{Insecure: true},
	})
	require.NoError(t, err)
	return c
}

func TestServiceAccountProviderIsOneSharedClient(t *testing.T) {
	c := testClients(t)
	p := NewServiceAccountProvider(c)
	assert.Equal(t, IdentityServiceAccount, p.Identity())
	got, err := p.Client(t.Context())
	require.NoError(t, err)
	assert.Same(t, c, got)
}

func TestCallerProviderNeedsTheCallerToken(t *testing.T) {
	var logs bytes.Buffer
	p := NewCallerProvider(testClients(t), slog.New(slog.NewTextHandler(&logs, nil)))
	assert.Equal(t, IdentityCaller, p.Identity())

	_, err := p.Client(t.Context())
	assert.ErrorIs(t, err, ErrNoCallerToken, "no token, no client: there is no ServiceAccount to fall back to")

	valid := jwt(t, time.Now().Add(time.Hour))
	ctx := idtoken.ContextWith(handler.ContextWithUserInfo(t.Context(), &providers.UserInfo{Email: "admin@lab.local"}), valid)
	user, err := p.Client(ctx)
	require.NoError(t, err)
	again, err := p.Client(ctx)
	require.NoError(t, err)
	assert.Same(t, user.Typed(), again.Typed())

	other := idtoken.ContextWith(t.Context(), jwt(t, time.Now().Add(time.Hour), 7))
	second, err := p.Client(other)
	require.NoError(t, err)
	assert.NotSame(t, user.Typed(), second.Typed())

	expired := idtoken.ContextWith(t.Context(), jwt(t, time.Now().Add(-time.Minute)))
	stale, err := p.Client(expired)
	require.NoError(t, err, "an expired token is still presented: the apiserver rejects it, nothing else answers")
	again, err = p.Client(expired)
	require.NoError(t, err)
	assert.NotSame(t, stale.Typed(), again.Typed())
	assert.Equal(t, 1, strings.Count(logs.String(), "caller token expired"))

	opaque := idtoken.ContextWith(t.Context(), "opaque")
	_, err = p.Client(opaque)
	require.NoError(t, err, "a token without exp is presented as long as the request lasts")
}

func jwt(t *testing.T, exp time.Time, salt ...int) string {
	t.Helper()
	claims := map[string]any{"exp": exp.Unix()}
	if len(salt) > 0 {
		claims["jti"] = salt[0]
	}
	payload, err := json.Marshal(claims)
	require.NoError(t, err)
	return base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256"}`)) + "." + base64.RawURLEncoding.EncodeToString(payload) + ".sig"
}

// A Cluster API kubeconfig carries the cluster's admin credentials: the
// caller's clients keep only its server address and TLS settings.
const capiKubeconfig = `apiVersion: v1
kind: Config
clusters:
- name: wc1
  cluster:
    server: https://wc1.example.test:6443
    insecure-skip-tls-verify: true
users:
- name: wc1-admin
  user:
    token: wc1-admin-token
contexts:
- name: wc1-admin@wc1
  context: {cluster: wc1, user: wc1-admin}
current-context: wc1-admin@wc1
`

func TestFromKubeconfigForTokenPresentsOnlyTheCallerToken(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		assert.Equal(t, "Bearer user-id-token", request.Header.Get("Authorization"))
		assert.Equal(t, "agent-manager", request.UserAgent())
		writer.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)
	kubeconfig := strings.Replace(capiKubeconfig, "https://wc1.example.test:6443", server.URL, 1)
	c, err := FromKubeconfigForToken([]byte(kubeconfig), "user-id-token")
	require.NoError(t, err)
	_, err = c.Discovery().RESTClient().Get().AbsPath("/version").Do(t.Context()).Raw()
	require.NoError(t, err)

	_, err = FromKubeconfigForToken([]byte(capiKubeconfig), "")
	assert.ErrorIs(t, err, ErrNoCallerToken)

	p := NewCallerProvider(testClients(t), nil)
	_, err = p.Remote(t.Context(), []byte(capiKubeconfig))
	assert.ErrorIs(t, err, ErrNoCallerToken)
}

// A 401 of a workload cluster is not the caller's token to renew: the
// installation accepted the same token.
func TestAWorkloadClusterRefusingTheTokenIsNotUnauthorized(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","message":"Unauthorized","reason":"Unauthorized","code":401}`))
	}))
	t.Cleanup(server.Close)
	kubeconfig := strings.Replace(capiKubeconfig, "https://wc1.example.test:6443", server.URL, 1)
	c, err := FromKubeconfigForToken([]byte(kubeconfig), "user-id-token")
	require.NoError(t, err)

	_, err = c.Typed().CoreV1().Events("kagent").List(t.Context(), metav1.ListOptions{})
	require.ErrorIs(t, err, ErrRemoteTokenRefused)
	require.False(t, apierrors.IsUnauthorized(err))
	_, err = c.Dynamic().Resource(schema.GroupVersionResource{Version: "v1", Resource: "events"}).Namespace("kagent").List(t.Context(), metav1.ListOptions{})
	require.ErrorIs(t, err, ErrRemoteTokenRefused)
}

func TestServiceAccountProviderRemoteUsesTheKubeconfig(t *testing.T) {
	remote, err := NewServiceAccountProvider(testClients(t)).Remote(t.Context(), []byte(capiKubeconfig))
	require.NoError(t, err)
	rc := remote.(*Clients).restCfg
	assert.Equal(t, "https://wc1.example.test:6443", rc.Host)
	assert.Equal(t, "wc1-admin-token", rc.BearerToken)
}
