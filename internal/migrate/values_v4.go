package migrate

import (
	"context"

	"github.com/giantswarm/agent-manager/internal/agents"
)

// The value-level half of the 2.x or 3.x -> 4.x expand phase. Chart 4.x
// takes the 3.x values and renders the Agent of kagent 2; it has no
// `kagent` block, which chart 2.8 took to pick that shape (kagent.version),
// and its schema refuses unknown keys. A 2.x release gets the 3.x move
// (rewriteV3); a 3.x release passes it unchanged.

// kagentValuesKey is chart 2.8's block naming the kagent line.
const kagentValuesKey = "kagent"

// rewriteValuesV4 turns 2.x or 3.x values into 4.x values and says what
// changed. The returned map is a copy; values is never modified.
func rewriteValuesV4(_ context.Context, values map[string]any, _ string, _ agents.SkillPinner) (map[string]any, *ValueChanges, error) {
	out, ch, err := rewriteV3(values, true)
	if err != nil {
		return nil, nil, err
	}
	if deletePath(out, kagentValuesKey) {
		ch.Removed = append(ch.Removed, kagentValuesKey)
	}
	return out, ch, nil
}
