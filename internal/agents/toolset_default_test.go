package agents

import (
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestA4xReleaseWithoutAListReportsWhatItsAgentRuns(t *testing.T) {
	for name, tc := range map[string]struct {
		rendered   *Agent
		muster     map[string]any
		nullList   bool
		valuesFrom bool
		full       bool
		want       []string
	}{
		"not rendered yet":                     {want: []string{PresetDefault}},
		"not rendered yet, muster off":         {muster: map[string]any{"enabled": false}},
		"not rendered yet, muster null":        {muster: map[string]any{"enabled": nil}},
		"not rendered yet, values elsewhere":   {valuesFrom: true},
		"a null list, which the chart refuses": {nullList: true},
		"rendered with a list of valuesFrom":   {rendered: &Agent{Exists: true, Toolset: []string{"server:github"}}, want: []string{"server:github"}},
		"rendered without the header":          {rendered: &Agent{Exists: true, ImplicitFullAccess: true}, full: true},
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
			if tc.valuesFrom {
				require.NoError(t, unstructured.SetNestedSlice(hr.Object, []any{map[string]any{"kind": "ConfigMap", "name": "values"}}, "spec", "valuesFrom"))
			}
			a := tc.rendered
			if a == nil {
				a = &Agent{}
			}
			applyHelmRelease(a, hr, releaseOwnership{}, nil)
			require.Equal(t, tc.want, a.Toolset)
			require.Equal(t, tc.full, a.ImplicitFullAccess)
			require.Equal(t, tc.valuesFrom || tc.nullList, a.toolsetUnknown)
			require.Equal(t, tc.full, a.rendersFullAccess)
		})
	}
}

// An agent whose RemoteMCPServer is not there has an unknown toolset.
func TestAMissingServerIsNotFullAccess(t *testing.T) {
	obj := agentObject("kagent", "triage", "triage", "kagent", true, true)
	require.True(t, agentFromObject(obj, remoteMCPServer("kagent", "triage"), nil, nil).ImplicitFullAccess)
	a := agentFromObject(obj, nil, nil, nil)
	require.False(t, a.ImplicitFullAccess)
	require.Empty(t, a.Toolset)
	require.True(t, a.toolsetUnknown)
}

// A declared toolset is reported at once and as bound once it is rendered.
func TestADeclaredToolsetIsBoundOnceRendered(t *testing.T) {
	hr := helmRelease("kagent", "triage", map[string]any{"tools": []any{"preset:default"}}, true, nil)
	a := Agent{Exists: true, ImplicitFullAccess: true}
	applyHelmRelease(&a, hr, releaseOwnership{}, nil)
	require.Equal(t, []string{PresetDefault}, a.Toolset)
	require.True(t, a.rendersFullAccess)
	a = Agent{Exists: true, Toolset: []string{PresetDefault}}
	applyHelmRelease(&a, hr, releaseOwnership{}, nil)
	require.False(t, a.rendersFullAccess)
}
