package agents

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/giantswarm/agent-manager/internal/muster"
)

// Agent chart 4.0 composes preset:agent-platform into every agent's tools.
// agent-manager reports and binds what the release's chart renders: a
// Session started with inline settings binds the release's list, which from
// 4.0 carries the platform's tools too, never with a setting of their own.

func TestComposePlatformTools(t *testing.T) {
	for name, tc := range map[string]struct {
		declared []string
		chart    string
		want     []string
	}{
		"before 4.0: unchanged":                   {[]string{"server:github"}, "3.0.0", []string{"server:github"}},
		"before 4.0: implicit full access stays":  {nil, "3.2.1", nil},
		"unknown chart: unchanged":                {nil, "", nil},
		"unparsable chart: unchanged":             {[]string{"server:github"}, "main", []string{"server:github"}},
		"4.0: appended to an explicit list":       {[]string{"server:github"}, "4.0.0", []string{"server:github", "preset:agent-platform"}},
		"4.0 pre-release, with a v":               {[]string{"server:github"}, "v4.0.0-rc.1", []string{"server:github", "preset:agent-platform"}},
		"4.0: unset is the platform's tools only": {nil, "4.1.0", []string{"preset:agent-platform"}},
		"4.0: chat-only stays chat-only":          {[]string{"preset:none"}, "4.0.0", []string{"preset:none"}},
		"4.0: named already, not twice":           {[]string{"preset:agent-platform", "server:github"}, "4.0.0", []string{"preset:agent-platform", "server:github"}},
		"4.0: next to full":                       {[]string{"preset:full"}, "4.0.0", []string{"preset:full", "preset:agent-platform"}},
	} {
		t.Run(name, func(t *testing.T) {
			before := append([]string(nil), tc.declared...)
			assert.Equal(t, tc.want, composePlatformTools(tc.declared, tc.chart))
			assert.Equal(t, before, append([]string(nil), tc.declared...), "the declared list is not changed")
		})
	}
}

func TestReleaseChartVersion(t *testing.T) {
	hr := &unstructured.Unstructured{Object: map[string]any{}}
	assert.Empty(t, releaseChartVersion(nil))
	assert.Empty(t, releaseChartVersion(hr))
	_ = unstructured.SetNestedField(hr.Object, "4.0.0-rc.2", "status", "lastAttemptedRevision")
	assert.Equal(t, "4.0.0-rc.2", releaseChartVersion(hr))
	_ = unstructured.SetNestedSlice(hr.Object, []any{map[string]any{"chartVersion": "4.0.0"}}, "status", "history")
	assert.Equal(t, "4.0.0", releaseChartVersion(hr), "the deployed version wins")
}

// A 4.x release with inline settings: the Session binds the release's list
// with the platform's tools composed in, and the settings of the declared
// entries only (no Allow for the composed preset).
func TestASessionOnAChart4ReleaseBindsThePlatformTools(t *testing.T) {
	for name, tc := range map[string]struct {
		chart       string
		tools       []any
		wantToolset []string
		wantEntries []muster.ApprovalEntry
	}{
		"4.x composes": {"4.0.0", askingValues()["tools"].([]any),
			[]string{"server:github", "tool:x_github_merge_pull_request", "preset:agent-platform"},
			[]muster.ApprovalEntry{{Entry: "server:github", Setting: "Ask"}, {Entry: "tool:x_github_merge_pull_request", Setting: "Block"}}},
		"4.x opt-out keeps its Block": {"4.0.0", []any{"server:github", map[string]any{"preset:agent-platform": "Block"}},
			[]string{"server:github", "preset:agent-platform"},
			[]muster.ApprovalEntry{{Entry: "preset:agent-platform", Setting: "Block"}}},
		"3.x binds the list as declared": {"3.0.0", askingValues()["tools"].([]any),
			[]string{"server:github", "tool:x_github_merge_pull_request"},
			[]muster.ApprovalEntry{{Entry: "server:github", Setting: "Ask"}, {Entry: "tool:x_github_merge_pull_request", Setting: "Block"}}},
	} {
		t.Run(name, func(t *testing.T) {
			a := newApprovalFixture(t, nil)
			values := map[string]any{"modelConfig": map[string]any{"name": "default-model-config"}, "tools": tc.tools}
			a.renderedBy(t, "agent-platform", "alert-review", values, func(hr *unstructured.Unstructured) {
				_ = unstructured.SetNestedField(hr.Object, "kagent", "spec", "targetNamespace")
				_ = unstructured.SetNestedField(hr.Object, "alert-review", "spec", "releaseName")
				_ = unstructured.SetNestedSlice(hr.Object, []any{map[string]any{"chartVersion": tc.chart}}, "status", "history")
			})
			a.listed("agent-platform", "alert-review")
			b := a.start(t)
			require.NotNil(t, b.Approval)
			assert.Equal(t, tc.wantToolset, b.Toolset)
			assert.Equal(t, tc.wantEntries, b.Approval.Entries)
			assert.Empty(t, b.Approval.Default)
		})
	}
}

// get_agent reports the toolset the release's chart renders: from 4.0 the
// platform's tools composed in and no implicit full access; the declared
// list (ToolSettings) stays as declared, so an edit never writes the
// composed entry back.
func TestTheReportedToolsetFollowsTheReleaseChart(t *testing.T) {
	for name, tc := range map[string]struct {
		chart       string
		values      map[string]any
		wantToolset []string
		wantFull    bool
		wantListLen int
	}{
		"3.x without a list: implicit full access": {"3.0.0", map[string]any{}, nil, true, 0},
		"4.x without a list: the platform's tools": {"4.0.0", map[string]any{}, []string{"preset:agent-platform"}, false, 0},
		"4.x with a list: composed":                {"4.0.0", map[string]any{"tools": []any{"server:github"}}, []string{"server:github", "preset:agent-platform"}, false, 1},
	} {
		t.Run(name, func(t *testing.T) {
			hr := helmRelease("kagent", "alert-review", tc.values, true, nil)
			_ = unstructured.SetNestedSlice(hr.Object, []any{map[string]any{"chartVersion": tc.chart}}, "status", "history")
			a := &Agent{}
			applyHelmRelease(a, hr, releaseOwnership{}, nil)
			assert.Equal(t, tc.wantToolset, a.Toolset)
			assert.Equal(t, tc.wantFull, a.ImplicitFullAccess)
			assert.Len(t, a.ToolSettings, tc.wantListLen)
		})
	}
}

func TestPlatformToolsOnUpgrade(t *testing.T) {
	for name, tc := range map[string]struct {
		values map[string]any
		want   string
	}{
		"unset":           {map[string]any{}, PlatformToolsGained},
		"custom tools":    {map[string]any{"tools": []any{"server:github"}}, PlatformToolsGained},
		"deprecated":      {map[string]any{"toolset": []any{"preset:full"}}, PlatformToolsGained},
		"opt-out":         {map[string]any{"tools": []any{"server:github", map[string]any{"preset:agent-platform": "Block"}}}, PlatformToolsBlocked},
		"listed with Ask": {map[string]any{"tools": []any{map[string]any{"preset:agent-platform": "Ask"}}}, PlatformToolsListed},
		"listed plain":    {map[string]any{"toolset": []any{"preset:agent-platform"}}, PlatformToolsListed},
		"chat-only":       {map[string]any{"tools": []any{"preset:none"}}, PlatformToolsNone},
		"muster off":      {map[string]any{"muster": map[string]any{"enabled": false}, "tools": []any{"server:github"}}, PlatformToolsNone},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, tc.want, PlatformToolsOnUpgrade(tc.values))
		})
	}
}

// selectorList is n distinct tool selectors.
func selectorList(n int) []any {
	out := make([]any, 0, n)
	for i := range n {
		out = append(out, fmt.Sprintf("tool:t%d", i))
	}
	return out
}

// muster refuses more than 128 selectors or 8192 bytes: the limits apply to
// the list chart 4.0 renders, preset:agent-platform included.
func TestPlatformToolsOverLimit(t *testing.T) {
	long := "tool:" + strings.Repeat("x", MaxInlineSelectorBytes-len("tool:"))
	fits := "tool:" + strings.Repeat("x", MaxInlineSelectorBytes-len("tool:")-len(",preset:agent-platform"))
	for name, tc := range map[string]struct {
		values map[string]any
		want   string
	}{
		"127 selectors fit":         {map[string]any{"toolset": selectorList(127)}, ""},
		"128 selectors overflow":    {map[string]any{"toolset": selectorList(128)}, "129 selectors with preset:agent-platform composed in"},
		"128 naming the preset fit": {map[string]any{"toolset": append(selectorList(127), "preset:agent-platform")}, ""},
		"8192 bytes overflow":       {map[string]any{"toolset": []any{long}}, "8214 bytes with preset:agent-platform composed in"},
		"8170 bytes fit":            {map[string]any{"toolset": []any{fits}}, ""},
		"unset":                     {map[string]any{}, ""},
		"chat-only":                 {map[string]any{"tools": []any{"preset:none"}}, ""},
		"muster off":                {map[string]any{"muster": map[string]any{"enabled": false}, "toolset": selectorList(128)}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			got := PlatformToolsOverLimit(tc.values)
			if tc.want == "" {
				require.Empty(t, got)
				return
			}
			require.Contains(t, got, tc.want)
		})
	}
}

// A release whose 4.x upgrade failed still carries a list the chart refuses:
// a Session never binds what muster would reject.
func TestASessionRefusesAComposedListOverMusterLimits(t *testing.T) {
	a := newApprovalFixture(t, nil)
	tools := []any{map[string]any{"tool:" + strings.Repeat("x", MaxInlineSelectorBytes-len("tool:")): "Ask"}}
	values := map[string]any{"modelConfig": map[string]any{"name": "default-model-config"}, "tools": tools}
	a.renderedBy(t, "agent-platform", "alert-review", values, func(hr *unstructured.Unstructured) {
		_ = unstructured.SetNestedField(hr.Object, "kagent", "spec", "targetNamespace")
		_ = unstructured.SetNestedField(hr.Object, "alert-review", "spec", "releaseName")
		_ = unstructured.SetNestedSlice(hr.Object, []any{map[string]any{"chartVersion": "4.0.0"}}, "status", "history")
	})
	a.listed("agent-platform", "alert-review")
	err := a.startErr(t)
	require.ErrorIs(t, err, ErrInvalid)
	require.ErrorContains(t, err, "8214 bytes with preset:agent-platform composed in")
}
