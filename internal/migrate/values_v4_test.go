package migrate

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTargetMajorPicksTheV4Hop(t *testing.T) {
	major, err := TargetMajor(">=4.0.0 <5.0.0")
	require.NoError(t, err)
	require.Equal(t, uint64(Kagent2ChartMajor), major)
	h, err := hopFor(major, "v1alpha3")
	require.NoError(t, err)
	require.Equal(t, "2.x -> 4.x", h.String())
	require.True(t, h.v3Values, "4.x takes the 3.x approval values")
	require.False(t, h.hasLeftover(), "kagent 2 converts the live Agents: nothing is left behind")
}

func TestRewriteValuesV4(t *testing.T) {
	for name, tc := range map[string]struct {
		in      map[string]any
		want    map[string]any
		removed []string
		set     []string
	}{
		"a 2.8 release drops kagent.version and gets the 3.x move": {
			in: map[string]any{
				"kagent":      map[string]any{"version": "2"},
				"modelConfig": map[string]any{"name": "m"},
				"muster":      map[string]any{"requireApproval": true},
			},
			want:    map[string]any{"modelConfig": map[string]any{"name": "m"}, "default": "Ask"},
			removed: []string{"muster.requireApproval", "kagent"},
			set:     []string{"default=Ask"},
		},
		"a 3.x release passes unchanged": {
			in:   map[string]any{"modelConfig": map[string]any{"name": "m"}, "default": "Ask", "tools": []any{"server:github"}},
			want: map[string]any{"modelConfig": map[string]any{"name": "m"}, "default": "Ask", "tools": []any{"server:github"}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			got, ch, err := rewriteValuesV4(t.Context(), tc.in, "", nil)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
			require.Equal(t, tc.removed, ch.Removed)
			require.Equal(t, tc.set, ch.Set)
			require.Contains(t, tc.in, "modelConfig", "the input is never modified")
		})
	}
}
