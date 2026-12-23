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
	// chart4DefaultTools is what an agent without a tool list gets from
	// chart 4.x, where older charts gave it implicit full access.
	chart4DefaultTools = "preset:default"
	presetNone         = "preset:none"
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
// spellDefault a bound agent without a list gets chart4DefaultTools written,
// so the report names every agent that loses implicit full access.
func renameToolset(values map[string]any, spellDefault bool, ch *ValueChanges) error {
	for _, key := range []string{agents.ToolsValuesKey, agents.ToolsetValuesKey} {
		if v, ok := values[key]; ok && v == nil {
			delete(values, key)
			ch.Removed = append(ch.Removed, key)
		}
	}
	raw, hasToolset := values[agents.ToolsetValuesKey]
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
			kept = slices.DeleteFunc(kept, func(k any) bool { return k == presetNone })
		}
		delete(values, agents.ToolsetValuesKey)
		values[agents.ToolsValuesKey] = kept
		ch.Renamed = append(ch.Renamed, agents.ToolsetValuesKey+" -> "+agents.ToolsValuesKey)
	case !hasTools && spellDefault && musterBindingRenders(values):
		values[agents.ToolsValuesKey] = []any{chart4DefaultTools}
		ch.Set = append(ch.Set, agents.ToolsValuesKey+"=["+chart4DefaultTools+"] (was implicit full access: preset:full keeps it)")
	}
	return nil
}

// renameDefault moves `default` to `toolApproval`; the setting rewriteV3
// just wrote is reported once, under its 4.x name.
func renameDefault(values map[string]any, ch *ValueChanges) {
	v, ok := values[agents.DefaultValuesKey]
	if !ok {
		return
	}
	delete(values, agents.DefaultValuesKey)
	if v == nil {
		ch.Removed = append(ch.Removed, agents.DefaultValuesKey)
		return
	}
	values[agents.ToolApprovalValuesKey] = v
	written := fmt.Sprintf("%s=%v", agents.DefaultValuesKey, v)
	if i := slices.Index(ch.Set, written); i >= 0 {
		ch.Set[i] = fmt.Sprintf("%s=%v", agents.ToolApprovalValuesKey, v)
		return
	}
	ch.Renamed = append(ch.Renamed, agents.DefaultValuesKey+" -> "+agents.ToolApprovalValuesKey)
}

// dropChatOnlyApproval removes `toolApproval` beside exactly ["preset:none"]:
// 3.x rendered the setting to nothing there, 4.x refuses it.
func dropChatOnlyApproval(values map[string]any, ch *ValueChanges) {
	v := values[agents.ToolApprovalValuesKey]
	if v == nil || !reflect.DeepEqual(values[agents.ToolsValuesKey], []any{presetNone}) {
		return
	}
	delete(values, agents.ToolApprovalValuesKey)
	written := fmt.Sprintf("%s=%v", agents.ToolApprovalValuesKey, v)
	if ch.Set = slices.DeleteFunc(ch.Set, func(s string) bool { return s == written }); len(ch.Set) == 0 {
		ch.Set = nil
	}
	renamed := agents.DefaultValuesKey + " -> " + agents.ToolApprovalValuesKey
	if i := slices.Index(ch.Renamed, renamed); i >= 0 {
		ch.Renamed = slices.Delete(ch.Renamed, i, i+1)
		ch.Removed = append(ch.Removed, agents.DefaultValuesKey)
	}
}
