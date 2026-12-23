package agents

import (
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestA4xReleaseWithoutAListReportsWhatItsAgentRuns(t *testing.T) {
	for name, tc := range map[string]struct {
		rendered *Agent
		muster   map[string]any
		nullList bool
		want     []string
	}{
		"not rendered yet":                     {want: []string{presetDefault}},
		"not rendered yet, muster off":         {muster: map[string]any{"enabled": false}},
		"a null list, which the chart refuses": {nullList: true},
		"rendered with a list of valuesFrom":   {rendered: &Agent{Exists: true, Toolset: []string{"server:github"}}, want: []string{"server:github"}},
		"rendered without the muster binding":  {rendered: &Agent{Exists: true}},
	} {
		t.Run(name, func(t *testing.T) {
			values := map[string]any{"agent": map[string]any{"name": "a"}}
			if tc.muster != nil {
				values["muster"] = tc.muster
			}
			if tc.nullList {
				values[ToolsValuesKey] = nil
			}
			hr := &unstructured.Unstructured{Object: map[string]any{
				"spec":   map[string]any{"values": values},
				"status": map[string]any{"history": []any{map[string]any{"chartVersion": "4.0.0", "status": "deployed"}}},
			}}
			a := tc.rendered
			if a == nil {
				a = &Agent{}
			}
			applyHelmRelease(a, hr, releaseOwnership{}, nil)
			require.Equal(t, tc.want, a.Toolset)
			require.False(t, a.ImplicitFullAccess)
		})
	}
}
