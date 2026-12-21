package kube

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/openapi"
	"k8s.io/client-go/openapi/openapitest"
)

var agentGVK = schema.GroupVersionKind{Group: "api.kagent.dev", Version: "v1alpha3", Kind: "Agent"}

func agentSchema(template string) openapi.ClientWithContext {
	doc := `{"components":{"schemas":{
"dev.kagent.api.v1alpha3.ModelConfig":{"x-kubernetes-group-version-kind":[{"group":"api.kagent.dev","version":"v1alpha3","kind":"ModelConfig"}],"properties":{"spec":{"properties":{"template":{"properties":{"inline":{}}}}}}},
"dev.kagent.api.v1alpha3.Agent":{"x-kubernetes-group-version-kind":[{"group":"api.kagent.dev","version":"v1alpha3","kind":"Agent"}],"properties":{"spec":{"properties":{"template":` + template + `}}}}}}}`
	return openapi.ToClientWithContext(&openapitest.FakeClient{PathsMap: map[string]openapi.GroupVersion{
		"apis/api.kagent.dev/v1alpha3": openapitest.FakeGroupVersion{GVSpec: []byte(doc)},
	}})
}

func TestServedSchemaHasReadsTheKindsOwnSchema(t *testing.T) {
	for name, tt := range map[string]struct {
		template string
		want     bool
	}{
		"kagent 2 serves spec.template.inline":     {`{"properties":{"inline":{"type":"object"}}}`, true},
		"kagent 1 serves spec.template without it": {`{"properties":{"systemMessage":{"type":"string"}}}`, false},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := ServedSchemaHas(t.Context(), agentSchema(tt.template), agentGVK, "spec", "template", "inline")
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestServedSchemaHasFailsWithoutTheSchema(t *testing.T) {
	_, err := ServedSchemaHas(t.Context(), openapi.ToClientWithContext(openapitest.NewFakeClient()), agentGVK, "spec")
	require.ErrorContains(t, err, "publishes no OpenAPI v3 schema for api.kagent.dev/v1alpha3")

	_, err = ServedSchemaHas(t.Context(), openapi.ToClientWithContext(&openapitest.FakeClient{ForcedErr: errors.New("openapi down")}), agentGVK, "spec")
	require.ErrorContains(t, err, "openapi down")

	_, err = ServedSchemaHas(t.Context(), agentSchema(`{}`), schema.GroupVersionKind{Group: "api.kagent.dev", Version: "v1alpha3", Kind: "Harness"}, "spec")
	require.ErrorContains(t, err, "has no Harness")
}
