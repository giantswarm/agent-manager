package chart

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// The embedded chart renders the Agent, the agent's RemoteMCPServer and, for
// agent.egress, the EgressPolicy <release>-egress in the release namespace,
// as helm-controller installs them.
func TestRenderEmbeddedChart(t *testing.T) {
	values := map[string]any{
		"agent":       map[string]any{"egress": []any{"tls://db.example.com:5432"}},
		"modelConfig": map[string]any{"name": "default-model-config"},
		"toolset":     []any{"preset:read-only"},
	}
	objs, err := EmbeddedSchema().Render(t.Context(), "dba", "kagent", values)
	require.NoError(t, err)
	require.Len(t, objs, 3)
	kinds := map[string]string{}
	for _, o := range objs {
		assert.Equal(t, "api.kagent.dev/v1alpha3", o.GetAPIVersion())
		assert.Equal(t, "kagent", o.GetNamespace())
		kinds[o.GetKind()] = o.GetName()
	}
	assert.Equal(t, map[string]string{"Agent": "dba", "RemoteMCPServer": "dba", "EgressPolicy": "dba-egress"}, kinds)
	inline, found, err := unstructured.NestedMap(objs[slices.IndexFunc(objs, func(o *unstructured.Unstructured) bool { return o.GetKind() == "Agent" })].Object, "spec", "template", "inline")
	require.NoError(t, err)
	assert.True(t, found && len(inline) > 0, "the Agent of kagent 2 carries its template in spec.template.inline")
}

// The chart's own refusal while rendering (a template's fail) is the error.
func TestRenderReturnsTheChartsRefusal(t *testing.T) {
	_, err := EmbeddedSchema().Render(t.Context(), "dba", "kagent", map[string]any{"toolset": []any{}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "toolset is empty")
}

func TestRenderWithoutAnArchive(t *testing.T) {
	_, err := Schema{Version: "1.0.0", Source: SourceRegistry}.Render(t.Context(), "dba", "kagent", nil)
	assert.ErrorContains(t, err, "has no archive to render")
}

func TestEmbeddedChartToolsetLimits(t *testing.T) {
	for _, count := range []int{36, 128} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			selectors := make([]any, count)
			for index := range selectors {
				selectors[index] = fmt.Sprintf("tool:x_example_%d", index)
			}
			objects, err := EmbeddedSchema().Render(t.Context(), "example", "kagent", map[string]any{"modelConfig": map[string]any{"name": "model"}, "toolset": selectors})
			require.NoError(t, err)
			require.Len(t, objects, 2)
		})
	}
	for _, bytes := range []int{8192, 8193} {
		t.Run(fmt.Sprintf("bytes-%d", bytes), func(t *testing.T) {
			_, err := EmbeddedSchema().Render(t.Context(), "example", "kagent", map[string]any{"toolset": []any{"tool:" + strings.Repeat("x", bytes-5)}})
			if bytes > 8192 {
				require.ErrorContains(t, err, "8193 bytes")
			} else {
				require.NoError(t, err)
			}
		})
	}
}
