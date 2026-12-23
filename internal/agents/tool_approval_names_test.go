package agents

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestToolApprovalTakesItsDeprecatedName(t *testing.T) {
	for body, want := range map[string]string{`{"toolApproval":"Ask"}`: "Ask", `{"default":"Ask"}`: "Ask", `{"toolApproval":"Ask","default":"Ask"}`: ""} {
		t.Run(body, func(t *testing.T) {
			var (
				spec   Spec
				upd    Update
				change ApprovalChange
			)
			for _, v := range []any{&spec, &upd, &change} {
				require.NoError(t, json.Unmarshal([]byte(body), v))
			}
			if want == "" {
				require.ErrorIs(t, spec.normalizeTools(), ErrInvalid)
				require.ErrorIs(t, upd.normalizeTools(), ErrInvalid)
				require.ErrorIs(t, change.normalize(), ErrInvalid)
				return
			}
			require.NoError(t, spec.normalizeTools())
			require.NoError(t, upd.normalizeTools())
			require.NoError(t, change.normalize())
			require.Equal(t, want, spec.ToolApproval)
			require.Equal(t, want, *upd.ToolApproval)
			require.Equal(t, want, *change.ToolApproval)
		})
	}
}

func TestSetApprovalTakesAndReturnsBothNames(t *testing.T) {
	a := newApprovalFixture(t, nil)
	res, err := a.svc.SetApproval(dana(t), SetApproval{Name: "alert-review", DeprecatedDefault: new("Block")})
	require.NoError(t, err)
	require.Equal(t, "Block", a.values(t)[ToolApprovalValuesKey])
	raw, err := json.Marshal(res)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"toolApproval":"Block","defaultApproval":"Block"`)
	agent, err := a.svc.Get(dana(t), Location{}, "alert-review")
	require.NoError(t, err)
	require.Equal(t, "Block", agent.ToolApproval)
	require.Equal(t, "Block", agent.Summary().DeprecatedDefaultApproval)
}

// Flux appends the chart's digest to the version, and another 4.x version
// than the resolved one takes toolApproval as well.
func TestToolApprovalOfTheDefaultListIsEnforced(t *testing.T) {
	for version, want := range map[string]string{"4.0.0": EnforcementEnforced, "4.0.0+476dc274f4b1": EnforcementEnforced, "4.1.0": EnforcementEnforced, "3.1.0+476dc274f4b1": EnforcementNotEnforced} {
		t.Run(version, func(t *testing.T) {
			hr := helmRelease("kagent", "triage", map[string]any{ToolApprovalValuesKey: "Ask"}, true, nil)
			require.NoError(t, unstructured.SetNestedSlice(hr.Object, []any{map[string]any{"chartVersion": version, "status": "deployed"}}, "status", "history"))
			a := Agent{Exists: true, Toolset: []string{PresetDefault}}
			applyHelmRelease(&a, hr, releaseOwnership{}, nil)
			require.Equal(t, want, enforcement(&a, true))
		})
	}
}

func TestAReleaseFluxHasNotTriedIsNotFullAccess(t *testing.T) {
	hr := helmRelease("kagent", "triage", map[string]any{"agent": map[string]any{"name": "triage"}}, false, nil)
	unstructured.RemoveNestedField(hr.Object, "status")
	var a Agent
	applyHelmRelease(&a, hr, releaseOwnership{}, nil)
	require.False(t, a.ImplicitFullAccess)
	require.Empty(t, a.Toolset)
	require.True(t, a.toolsetUnknown)
}
