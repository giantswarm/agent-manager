package kube

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"k8s.io/client-go/rest"
)

func recordSpans(t *testing.T) *tracetest.SpanRecorder {
	t.Helper()
	recorder := tracetest.NewSpanRecorder()
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder)))
	t.Cleanup(func() { otel.SetTracerProvider(previous) })
	return recorder
}

func TestACallerClientRequestIsAChildSpanOfTheCall(t *testing.T) {
	recorder := recordSpans(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"major":"1","minor":"34","gitVersion":"v1.34.0"}`))
	}))
	defer srv.Close()
	base, err := fromRESTConfig(&rest.Config{Host: srv.URL})
	require.NoError(t, err)
	c, err := base.ForToken("token")
	require.NoError(t, err)

	ctx, call := otel.Tracer("test").Start(t.Context(), "tool.list_agents")
	_, err = c.Typed().Discovery().RESTClient().Get().AbsPath("/version").Do(ctx).Raw()
	call.End()
	require.NoError(t, err)

	var clientSpans []sdktrace.ReadOnlySpan
	for _, s := range recorder.Ended() {
		if s.SpanKind() == trace.SpanKindClient {
			clientSpans = append(clientSpans, s)
		}
	}
	require.Len(t, clientSpans, 1)
	assert.Equal(t, call.SpanContext().SpanID(), clientSpans[0].Parent().SpanID())
}

func TestTracingDoesNotChangeTheCallersConfig(t *testing.T) {
	cfg := &rest.Config{Host: "https://example.invalid", QPS: 7, Burst: 9}
	_, err := fromRESTConfig(cfg)
	require.NoError(t, err)
	assert.Nil(t, cfg.WrapTransport)
}
