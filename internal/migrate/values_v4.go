package migrate

import (
	"context"
	"fmt"
	"reflect"
	"slices"

	"github.com/giantswarm/agent-manager/internal/agents"
)

// The value-level half of the 2.x or 3.x -> 4.x expand phase. Chart 4.x
// renders the Agent of kagent 2 and refuses the keys it removed: `toolset`
// (now `tools`), `default` (now `toolApproval`), `context`, which rendered
// nothing, and `kagent`, which chart 2.8 took to pick the Agent's shape. A
// 2.x release gets the 3.x move (rewriteV3) first.

const (
	// kagentValuesKey is chart 2.8's block naming the kagent line.
	kagentValuesKey = "kagent"
	// contextValuesKey is the compaction block no chart from 2.x on renders.
	contextValuesKey = "context"
)

// rewriteValuesV4 turns 2.x or 3.x values into 4.x values and says what
// changed. The returned map is a copy; values is never modified.
func rewriteValuesV4(_ context.Context, values map[string]any, _ string, _ agents.SkillPinner) (map[string]any, *ValueChanges, error) {
	return rewriteV4(values, true)
}

// rewriteV4 is the 2.x or 3.x -> 4.x rewrite; spellDefaults false leaves an
// unset modelConfig.name and an unset tool list alone (a release whose
// valuesFrom may set them).
func rewriteV4(values map[string]any, spellDefaults bool) (map[string]any, *ValueChanges, error) {
	out, ch, err := rewriteV3(values, spellDefaults)
	if err != nil {
		return nil, nil, err
	}
	for _, key := range []string{kagentValuesKey, contextValuesKey} {
		if deletePath(out, key) {
			ch.Removed = append(ch.Removed, key)
		}
	}
	if err := renameToolset(out, spellDefaults, ch); err != nil {
		return nil, nil, err
	}
	renameDefault(out, ch)
	dropChatOnlyApproval(out, ch)
	return out, ch, nil
}

// renameToolset moves `toolset` to `tools`. `tools` refuses what `toolset`
// took: a repeated selector and preset:none beside others, which selected
// nothing there; both are dropped. Null is Helm's unset for either key. With
// spellDefault a bound agent without a list gets agents.PresetDefault written,
// so the report names every agent that loses implicit full access.
func renameToolset(values map[string]any, spellDefault bool, ch *ValueChanges) error {
	for _, key := range []string{agents.ToolsValuesKey, agents.LegacyToolsetValuesKey} {
		if v, ok := values[key]; ok && v == nil {
			delete(values, key)
			ch.Removed = append(ch.Removed, key)
		}
	}
	raw, hasToolset := values[agents.LegacyToolsetValuesKey]
	_, hasTools := values[agents.ToolsValuesKey]
	switch {
	case hasToolset && hasTools:
		return fmt.Errorf("%w: tools and toolset are both set, which no released chart renders; keep tools", agents.ErrInvalid)
	case hasToolset:
		items, ok := raw.([]any)
		if !ok {
			return fmt.Errorf("%w: toolset is %v, not a list; the chart never rendered it", agents.ErrInvalid, raw)
		}
		var kept []any
		for _, item := range items {
			if !slices.ContainsFunc(kept, func(k any) bool { return reflect.DeepEqual(k, item) }) {
				kept = append(kept, item)
			}
		}
		if len(kept) > 1 {
			kept = slices.DeleteFunc(kept, func(k any) bool { return k == agents.PresetNone })
		}
		delete(values, agents.LegacyToolsetValuesKey)
		values[agents.ToolsValuesKey] = kept
		ch.Renamed = append(ch.Renamed, agents.LegacyToolsetValuesKey+" -> "+agents.ToolsValuesKey)
	case !hasTools && spellDefault && musterBindingRenders(values):
		values[agents.ToolsValuesKey] = []any{agents.PresetDefault}
		ch.Set = append(ch.Set, agents.ToolsValuesKey+"=["+agents.PresetDefault+"] (was implicit full access: preset:full keeps it)")
	}
	return nil
}

// renameDefault moves `default` to `toolApproval`; the setting rewriteV3
// just wrote is reported once, under its 4.x name.
func renameDefault(values map[string]any, ch *ValueChanges) {
	v, ok := values[agents.LegacyDefaultValuesKey]
	if !ok {
		return
	}
	delete(values, agents.LegacyDefaultValuesKey)
	if v == nil {
		ch.Removed = append(ch.Removed, agents.LegacyDefaultValuesKey)
		return
	}
	values[agents.ToolApprovalValuesKey] = v
	written := fmt.Sprintf("%s=%v", agents.LegacyDefaultValuesKey, v)
	if i := slices.Index(ch.Set, written); i >= 0 {
		ch.Set[i] = fmt.Sprintf("%s=%v", agents.ToolApprovalValuesKey, v)
		return
	}
	ch.Renamed = append(ch.Renamed, agents.LegacyDefaultValuesKey+" -> "+agents.ToolApprovalValuesKey)
}

// dropChatOnlyApproval removes `toolApproval` beside exactly ["preset:none"]:
// 3.x rendered the setting to nothing there, 4.x refuses it.
func dropChatOnlyApproval(values map[string]any, ch *ValueChanges) {
	v := values[agents.ToolApprovalValuesKey]
	if v == nil || !reflect.DeepEqual(values[agents.ToolsValuesKey], []any{agents.PresetNone}) {
		return
	}
	delete(values, agents.ToolApprovalValuesKey)
	written := fmt.Sprintf("%s=%v", agents.ToolApprovalValuesKey, v)
	if ch.Set = slices.DeleteFunc(ch.Set, func(s string) bool { return s == written }); len(ch.Set) == 0 {
		ch.Set = nil
	}
	renamed := agents.LegacyDefaultValuesKey + " -> " + agents.ToolApprovalValuesKey
	if i := slices.Index(ch.Renamed, renamed); i >= 0 {
		ch.Renamed = slices.Delete(ch.Renamed, i, i+1)
		ch.Removed = append(ch.Removed, agents.LegacyDefaultValuesKey)
	}
}
