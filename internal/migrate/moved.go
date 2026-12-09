package migrate

import (
	"fmt"
	"reflect"
	"regexp"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/giantswarm/agent-manager/internal/agents"
)

// Moving a connector (a muster MCPServer) from muster's namespace to the
// platform public namespace renames its tools: muster keys a server outside
// its namespace <namespace>/<name> and exposes its tools as
// x_<namespace>_<toolPrefix or name>_<tool>, with no alias for the old names.
// Given the moved connectors, a run renames the selectors that name one in
// the `tools` and `toolset` of every release it reads, so the agents keep
// their tools:
//
//	server:<name>            -> server:public-agents/<name>
//	tool:x_<prefix>_<tool>   -> tool:x_public-agents_<prefix>_<tool>
//	                            tool:x_public-agents_<prefix>_<prefix>_<tool>
//
// muster does not repeat a server's prefix in front of a tool whose own name
// starts with it, so before the move x_<prefix>_<tool> names the connector's
// tool <tool> or its tool <prefix>_<tool>; after it the prefix is
// public-agents_<prefix>, and the two tools get the two names above. Both are
// listed, with the entry's setting: a selector that names no tool matches
// nothing, and a Block or an Ask keeps holding whichever tool it meant.
//
// Every other selector stays: presets, workflows, core and workflow tools,
// the servers of other connectors and namespaces. A tool selector is taken
// for the moved connector with the longest prefix it carries after x_ and
// before _, as muster routes it: a server left in muster's namespace whose
// prefix extends a moved one's with _ (github and github_enterprise) is not
// told apart from it.
//
// The new selectors render alike under every chart major, so a release whose
// values are on the target major already is renamed whatever its chart
// source and its siblings say (release.toolsOnly).

// MovedConnectorsNamespace is where the moved connectors live after the
// move: the platform public namespace.
const MovedConnectorsNamespace = "public-agents"

// inlineSelectorBytes is the agent chart's limit of a `tools` or `toolset`
// list: its selectors joined by commas (agent.tools.resolve).
const inlineSelectorBytes = 8192

// MovedConnector is a connector moved from muster's namespace to
// MovedConnectorsNamespace under the same name.
type MovedConnector struct {
	// Name is the MCPServer's name.
	Name string
	// ToolPrefix is its spec.toolPrefix; "" when it has none, and muster
	// prefixes its tools with Name.
	ToolPrefix string
}

// prefix is the prefix muster gives the connector's tools after x_.
func (m MovedConnector) prefix() string { return orDefault(m.ToolPrefix, m.Name) }

// toolPrefixPattern is muster's pattern of spec.toolPrefix.
var toolPrefixPattern = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_-]*$`)

// ParseMovedConnectors reads the moved connectors from comma-separated
// entries, each <name>, or <name>=<toolPrefix> for a connector whose
// spec.toolPrefix is not its name. A blank value moves none; an empty or
// malformed entry is an error.
func ParseMovedConnectors(s string) ([]MovedConnector, error) {
	if strings.TrimSpace(s) == "" {
		return nil, nil
	}
	var out []MovedConnector
	seen := map[string]bool{}
	for i, entry := range strings.Split(s, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			return nil, fmt.Errorf("entry %d is empty: list each moved connector as <name> or <name>=<toolPrefix>, separated by commas", i+1)
		}
		name, prefix, hasPrefix := strings.Cut(entry, "=")
		m := MovedConnector{Name: strings.TrimSpace(name), ToolPrefix: strings.TrimSpace(prefix)}
		switch {
		case len(validation.IsDNS1123Subdomain(m.Name)) > 0:
			return nil, fmt.Errorf("entry %q: %q is not an MCPServer name (%s)", entry, m.Name, strings.Join(validation.IsDNS1123Subdomain(m.Name), "; "))
		case hasPrefix && m.ToolPrefix == "":
			return nil, fmt.Errorf("entry %q names no tool prefix after =; write the name alone when the connector has no spec.toolPrefix", entry)
		case hasPrefix && !toolPrefixPattern.MatchString(m.ToolPrefix):
			return nil, fmt.Errorf("entry %q: tool prefix %q does not match muster's spec.toolPrefix pattern %s", entry, m.ToolPrefix, toolPrefixPattern)
		case m.prefix() == MovedConnectorsNamespace || strings.HasPrefix(m.prefix(), MovedConnectorsNamespace+"_"):
			// muster gives such a server every name of that namespace's
			// servers, and a second run would rename the renamed tools.
			return nil, fmt.Errorf("entry %q: tool prefix %q starts with %s, the namespace the connectors move to", entry, m.prefix(), MovedConnectorsNamespace)
		case seen[m.Name]:
			return nil, fmt.Errorf("entry %q: connector %s is listed twice", entry, m.Name)
		}
		seen[m.Name] = true
		out = append(out, m)
	}
	return out, nil
}

// renameMovedTools renames, in values, the selectors of `tools` and `toolset`
// that name a moved connector, and records each rename in ch. A renamed
// selector the list carries already is dropped when both have the same
// setting; with two settings the release is refused, since either choice
// changes what the agent runs unasked. A list the rename takes over the
// chart's inline limit is refused too: the chart would not render it.
func renameMovedTools(values map[string]any, moved []MovedConnector, ch *ValueChanges) error {
	if len(moved) == 0 {
		return nil
	}
	for _, key := range []string{agents.ToolsValuesKey, agents.ToolsetValuesKey} {
		items, ok := values[key].([]any)
		if !ok {
			continue
		}
		renamed, changes, err := renameSelectors(key, items, moved)
		if err != nil {
			return err
		}
		if len(changes) == 0 {
			continue
		}
		if before, after := selectorBytes(items), selectorBytes(renamed); before <= inlineSelectorBytes && after > inlineSelectorBytes {
			return fmt.Errorf("%w: %s encodes to %d bytes once the selectors of the connectors moved to %s are renamed, above the agent chart's inline limit of %d: define a preset (muster toolsetPresets) for its tools and select it with preset:<name>", agents.ErrInvalid, key, after, MovedConnectorsNamespace, inlineSelectorBytes)
		}
		values[key] = renamed
		ch.ToolSelectors = append(ch.ToolSelectors, changes...)
	}
	return nil
}

// selectorBytes is the length of the list's selectors joined by commas, as
// the agent chart measures it.
func selectorBytes(items []any) int {
	n := 0
	for i, item := range items {
		sel, _, _ := toolEntry(item)
		if i > 0 {
			n++
		}
		n += len(sel)
	}
	return n
}

// renameSelectors renames one list. An item is a selector string or a
// one-key {selector: setting} object; anything else is kept for the chart
// schema to judge.
func renameSelectors(key string, items []any, moved []MovedConnector) ([]any, []string, error) {
	type listed struct {
		setting any
		renamed bool
	}
	out := make([]any, 0, len(items))
	index := map[string]listed{}
	var changes []string
	for _, item := range items {
		sel, setting, ok := toolEntry(item)
		if !ok {
			out = append(out, item)
			continue
		}
		tos, renamed := movedSelectors(sel, moved)
		if !renamed {
			if prev, dup := index[sel]; dup && prev.renamed {
				if !reflect.DeepEqual(prev.setting, setting) {
					return nil, nil, listedTwice(key, sel, prev.setting, setting)
				}
				changes = append(changes, fmt.Sprintf("%s: %s, listed already once renamed: dropped", key, sel))
				continue
			}
			index[sel] = listed{setting: setting}
			out = append(out, item)
			continue
		}
		for _, to := range tos {
			if prev, dup := index[to]; dup {
				if !reflect.DeepEqual(prev.setting, setting) {
					return nil, nil, listedTwice(key, to, prev.setting, setting)
				}
				changes = append(changes, fmt.Sprintf("%s: %s -> %s, listed already: dropped", key, sel, to))
				continue
			}
			index[to] = listed{setting: setting, renamed: true}
			changes = append(changes, fmt.Sprintf("%s: %s -> %s", key, sel, to))
			if setting == nil {
				out = append(out, to)
			} else {
				out = append(out, map[string]any{to: setting})
			}
		}
	}
	return out, changes, nil
}

func listedTwice(key, sel string, first, second any) error {
	return fmt.Errorf("%w: %s would list %s twice once the selectors of the connectors moved to %s are renamed, with %s and %s; keep one of them", agents.ErrInvalid, key, sel, describeSetting(first), describeSetting(second), MovedConnectorsNamespace)
}

// toolEntry reads a list item: its selector and its setting, nil for none.
func toolEntry(item any) (string, any, bool) {
	switch v := item.(type) {
	case string:
		return v, nil, true
	case map[string]any:
		if len(v) == 1 {
			for sel, setting := range v {
				return sel, setting, true
			}
		}
	}
	return "", nil, false
}

// movedSelectors are the selectors that name after the move what sel names
// before it, and whether sel names a moved connector. A tool selector belongs
// to the moved connector with the longest matching prefix, the server muster
// routes the call to (gh_enterprise before gh). Its first new name is the
// connector's tool <tool>; that tool cannot be meant when <tool> starts with
// the prefix too, since muster would have exposed it without a second one.
// Its second new name is the connector's tool <prefix>_<tool>.
func movedSelectors(sel string, moved []MovedConnector) ([]string, bool) {
	if name, ok := strings.CutPrefix(sel, "server:"); ok {
		for _, m := range moved {
			if m.Name == name {
				return []string{"server:" + MovedConnectorsNamespace + "/" + name}, true
			}
		}
		return nil, false
	}
	rest, ok := strings.CutPrefix(sel, "tool:x_")
	if !ok {
		return nil, false
	}
	prefix := ""
	for _, m := range moved {
		if p := m.prefix() + "_"; len(p) > len(prefix) && len(rest) > len(p) && strings.HasPrefix(rest, p) {
			prefix = p
		}
	}
	if prefix == "" {
		return nil, false
	}
	to := "tool:x_" + MovedConnectorsNamespace + "_" + prefix
	tool := strings.TrimPrefix(rest, prefix)
	if strings.HasPrefix(tool, prefix) {
		return []string{to + rest}, true
	}
	return []string{to + tool, to + rest}, true
}

func describeSetting(setting any) string {
	if setting == nil {
		return "no setting"
	}
	return fmt.Sprintf("%v", setting)
}

// movedToolsUnread is the warning of a release whose values come from
// spec.valuesFrom too, which this command does not read: the tool selectors
// there are left as they are, and those of spec.values too unless
// valuesRenamed. "" without moved connectors.
func movedToolsUnread(moved []MovedConnector, valuesRenamed bool) string {
	if len(moved) == 0 {
		return ""
	}
	names := make([]string, 0, len(moved))
	for _, m := range moved {
		names = append(names, m.Name)
	}
	which := "its tool selectors are not renamed"
	if valuesRenamed {
		which = "the tool selectors there are not renamed, only those of spec.values"
	}
	ns := MovedConnectorsNamespace
	return fmt.Sprintf("takes values from spec.valuesFrom, which this command does not read: %s; rename those of the moved connectors (%s) by hand, server:<name> to server:%s/<name> and tool:x_<prefix>_<tool> to both tool:x_%s_<prefix>_<tool> and tool:x_%s_<prefix>_<prefix>_<tool>", which, join(names), ns, ns, ns)
}

// movedToolsDiffWarning is the warning of a release whose only change is the
// rename and which this command never writes: the diff waits for its owner,
// and it holds neither the phase nor an organization's ready mark.
func movedToolsDiffWarning(rel *release) string {
	if rel.platform {
		return fmt.Sprintf("release %s ships with the Agent Platform: its tool selectors name connectors moved to %s, and the platform release brings the rename (the diff in this report)", rel.id(), MovedConnectorsNamespace)
	}
	return fmt.Sprintf("release %s: its tool selectors name connectors moved to %s; the diff in this report is not applied in the owning repository yet", rel.id(), MovedConnectorsNamespace)
}
