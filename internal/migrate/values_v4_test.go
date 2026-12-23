package migrate

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/giantswarm/agent-manager/internal/agents"
)

func TestTargetMajorPicksTheV4Hop(t *testing.T) {
	major, err := TargetMajor(">=4.0.0 <5.0.0")
	require.NoError(t, err)
	require.Equal(t, uint64(agents.Kagent2ChartMajor), major)
	h, err := hopFor(major, "v1alpha3")
	require.NoError(t, err)
	require.Equal(t, "2.x -> 4.x", h.String())
	require.True(t, h.toolListValues, "4.x takes the 3.x move first")
	require.False(t, h.hasLeftover(), "kagent 2 converts the live Agents: nothing is left behind")
}

func TestRewriteValuesV4(t *testing.T) {
	model := map[string]any{"name": "m"}
	for name, tc := range map[string]struct {
		in      map[string]any
		want    map[string]any
		removed []string
		renamed []string
		set     []string
	}{
		"a 2.8 release drops kagent.version and gets the 3.x move": {
			in: map[string]any{
				"kagent": map[string]any{"version": "2"}, "context": map[string]any{"compaction": map[string]any{}},
				"modelConfig": model, "toolset": []any{"server:github"},
				"muster": map[string]any{"requireApproval": true},
			},
			want:    map[string]any{"modelConfig": model, "tools": []any{"server:github"}, "toolApproval": "Ask"},
			removed: []string{"muster.requireApproval", "kagent", "context"},
			renamed: []string{"toolset -> tools"},
			set:     []string{"toolApproval=Ask"},
		},
		"a 3.x release renames default and keeps its tools": {
			in:      map[string]any{"modelConfig": model, "default": "Ask", "tools": []any{"server:github", map[string]any{"tool:x": "Block"}}},
			want:    map[string]any{"modelConfig": model, "toolApproval": "Ask", "tools": []any{"server:github", map[string]any{"tool:x": "Block"}}},
			renamed: []string{"default -> toolApproval"},
		},
		"a 4.x release passes unchanged": {
			in:   map[string]any{"modelConfig": model, "toolApproval": "Ask", "tools": []any{"server:github"}},
			want: map[string]any{"modelConfig": model, "toolApproval": "Ask", "tools": []any{"server:github"}},
		},
		"toolset loses what tools refuses": {
			in:      map[string]any{"modelConfig": model, "toolset": []any{"preset:none", "server:github", "server:github"}},
			want:    map[string]any{"modelConfig": model, "tools": []any{"server:github"}},
			renamed: []string{"toolset -> tools"},
		},
		"preset:none alone stays": {
			in:      map[string]any{"modelConfig": model, "toolset": []any{"preset:none", "preset:none"}},
			want:    map[string]any{"modelConfig": model, "tools": []any{"preset:none"}},
			renamed: []string{"toolset -> tools"},
		},
		"a chat-only 3.x release loses the setting 4.x refuses": {
			in:      map[string]any{"modelConfig": model, "toolset": []any{"preset:none"}, "default": "Ask"},
			want:    map[string]any{"modelConfig": model, "tools": []any{"preset:none"}},
			removed: []string{"default"},
			renamed: []string{"toolset -> tools"},
		},
		"a chat-only 2.x release that asked gets no setting": {
			in: map[string]any{
				"modelConfig": model, "toolset": []any{"preset:none", "preset:none"},
				"muster": map[string]any{"requireApproval": true},
			},
			want:    map[string]any{"modelConfig": model, "tools": []any{"preset:none"}},
			removed: []string{"muster.requireApproval"},
			renamed: []string{"toolset -> tools"},
		},
		"implicit full access becomes the default preset, reported": {
			in:   map[string]any{"modelConfig": model},
			want: map[string]any{"modelConfig": model, "tools": []any{"preset:default"}},
			set:  []string{"tools=[preset:default] (was implicit full access: preset:full keeps it)"},
		},
		"an agent without the muster binding gets no list": {
			in:   map[string]any{"modelConfig": model, "muster": map[string]any{"enabled": false}},
			want: map[string]any{"modelConfig": model, "muster": map[string]any{"enabled": false}},
		},
		"null keys are unset": {
			in:      map[string]any{"modelConfig": model, "tools": nil, "toolset": []any{"server:github"}, "default": nil},
			want:    map[string]any{"modelConfig": model, "tools": []any{"server:github"}},
			removed: []string{"tools", "default"},
			renamed: []string{"toolset -> tools"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			got, ch, err := rewriteValuesV4(t.Context(), tc.in, "", nil)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
			require.Equal(t, tc.removed, ch.Removed)
			require.Equal(t, tc.renamed, ch.Renamed)
			require.Equal(t, tc.set, ch.Set)
			require.Contains(t, tc.in, "modelConfig", "the input is never modified")
		})
	}
}

func TestRewriteValuesV4RefusesToolsBesideToolset(t *testing.T) {
	_, _, err := rewriteValuesV4(t.Context(), map[string]any{"modelConfig": map[string]any{"name": "m"}, "tools": []any{"server:a"}, "toolset": []any{"server:b"}}, "", nil)
	require.ErrorIs(t, err, agents.ErrInvalid)
}

// A list or a model that spec.valuesFrom may set is never written.
func TestRewriteSpecValuesV4LeavesUnsetKeysAlone(t *testing.T) {
	h, err := hopFor(agents.Kagent2ChartMajor, "v1alpha3")
	require.NoError(t, err)
	got, ch, err := h.rewriteSpecValues(map[string]any{"default": "Ask"})
	require.NoError(t, err)
	require.Equal(t, map[string]any{"toolApproval": "Ask"}, got)
	require.Empty(t, ch.Set)
	require.Equal(t, "toolApproval: Ask", h.askValue())
}

func TestV4KeepsANullApprovalOfAChatOnlyRelease(t *testing.T) {
	values := map[string]any{"tools": []any{agents.PresetNone}, "toolApproval": nil}
	dropChatOnlyApproval(values, &ValueChanges{})
	require.Equal(t, map[string]any{"tools": []any{agents.PresetNone}, "toolApproval": nil}, values)
}
