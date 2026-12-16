package kube

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"k8s.io/client-go/rest"

	"github.com/giantswarm/agent-manager/internal/idtoken"
)

func TestKubernetesRequestsCreateClientSpans(t *testing.T) {
	authorization := make(chan string, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		authorization <- request.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"major":"1","minor":"34","gitVersion":"v1.34.0"}`))
	}))
	t.Cleanup(server.Close)

	tokenFile := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(tokenFile, []byte("service-account-token"), 0o600))
	sharedClients, err := fromRESTConfig(&rest.Config{Host: server.URL, BearerTokenFile: tokenFile})
	require.NoError(t, err)
	callerClients, err := NewCallerProvider(sharedClients, nil).Client(idtoken.ContextWith(t.Context(), "caller-token"))
	require.NoError(t, err)

	for _, testCase := range []struct {
		name    string
		clients Client
		bearer  string
	}{
		{"shared", sharedClients, "Bearer service-account-token"},
		{"caller", callerClients, "Bearer caller-token"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			recorder := tracetest.NewSpanRecorder()
			tracerProvider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
			ctx, parent := tracerProvider.Tracer("test").Start(t.Context(), "tool.list_agents")
			defer parent.End()

			_, err := testCase.clients.Typed().Discovery().RESTClient().Get().AbsPath("/version").Do(ctx).Raw()
			require.NoError(t, err)
			require.Len(t, authorization, 1)
			require.Equal(t, testCase.bearer, <-authorization)
			spans := recorder.Ended()
			require.Len(t, spans, 1)
			require.Equal(t, trace.SpanKindClient, spans[0].SpanKind())
			require.Equal(t, parent.SpanContext().SpanID(), spans[0].Parent().SpanID())
		})
	}
}

func TestKubernetesTracingKeepsRESTConfigsUnwrapped(t *testing.T) {
	config := &rest.Config{Host: "https://example.invalid", QPS: 7, Burst: 9}
	clients, err := fromRESTConfig(config)
	require.NoError(t, err)
	require.Nil(t, config.WrapTransport)
	require.Nil(t, clients.restCfg.WrapTransport)
}
