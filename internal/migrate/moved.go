package migrate

import (
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/giantswarm/agent-manager/internal/agents"
)

// Moving a connector (a muster MCPServer) from muster's namespace to the
// platform public namespace renames it: muster keys a server outside its
// namespace <namespace>/<name>. Unless muster lists that namespace in its
// platformNamespaces, it renames the server's tools too: it exposes them as
// x_<namespace>_<toolPrefix or name>_<tool>, with no alias for the old names.
// Given the moved connectors, a run renames the server: selectors that name
// one in the `tools` and `toolset` of every release it reads, so the agents
// keep their tools:
//
//	server:<name>  ->  server:public-agents/<name>
//
// What happens to a tool: selector depends on whether muster lists
// MovedConnectorsNamespace in its platformNamespaces (giantswarm/muster#2142),
// which the run takes as its PlatformNamespaces:
//
//   - Listed: muster exposes the tools of a server there as x_<prefix>_<tool>,
//     without the namespace segment, so a move renames no tool. Every tool:
//     selector stays as it is, with its setting; only the server: selectors
//     are renamed.
//   - Not listed: the run renames no tool: selector either. muster does not
//     repeat a server's prefix in front of a tool whose own name starts with
//     it, so before the move x_<prefix>_<tool> names the connector's tool
//     <tool> or its tool <prefix>_<tool>; after it the prefix is
//     public-agents_<prefix>, and the two get two names. The old name does not
//     tell which one it meant, and a guess can drop a Block or add an Allow. A
//     release with a tool: selector of a moved connector, one whose name
//     starts with x_<prefix>_, is not written at all (fail closed: after the
//     move its old names match nothing), and the report names each such
//     selector for the move change to fix by hand. A server that stays in
//     muster's namespace and whose prefix starts with a moved one's and _
//     (github and github_enterprise) cannot be told apart from it and is
//     reported too.
//
// The new server: selectors render alike under every chart major, so a
// release whose values are on the target major already is renamed whatever
// its chart source and its siblings say (release.toolsOnly).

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
			// servers: every tool there would be taken for its own.
			return nil, fmt.Errorf("entry %q: tool prefix %q starts with %s, the namespace the connectors move to", entry, m.prefix(), MovedConnectorsNamespace)
		case seen[m.Name]:
			return nil, fmt.Errorf("entry %q: connector %s is listed twice", entry, m.Name)
		}
		seen[m.Name] = true
		out = append(out, m)
	}
	return out, nil
}

// ParsePlatformNamespaces reads, from comma-separated namespace names, the
// namespaces whose servers muster exposes without the namespace segment (its
// platformNamespaces). A blank value lists none; an empty entry or a name
// that is not a DNS-1123 label is an error.
func ParsePlatformNamespaces(s string) ([]string, error) {
	if strings.TrimSpace(s) == "" {
		return nil, nil
	}
	var out []string
	for i, entry := range strings.Split(s, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			return nil, fmt.Errorf("entry %d is empty: list each namespace by its name, separated by commas", i+1)
		}
		if msgs := validation.IsDNS1123Label(entry); len(msgs) > 0 {
			return nil, fmt.Errorf("entry %q is not a namespace name (%s)", entry, strings.Join(msgs, "; "))
		}
		out = append(out, entry)
	}
	return out, nil
}

// keepsToolNames reports whether muster exposes the tools of the moved
// connectors under the names they had before the move: platformNamespaces
// lists MovedConnectorsNamespace.
func keepsToolNames(platformNamespaces []string) bool {
	return slices.Contains(platformNamespaces, MovedConnectorsNamespace)
}

// renameMovedTools renames, in values, the server: selectors of `tools` and
// `toolset` that name a moved connector, and records each rename in ch. When
// the move renames the tools (!keepToolNames), a tool: selector of a moved
// connector refuses the release, naming each one: its name after the move
// cannot be known. When it does not, every tool: selector is kept as it is,
// with its setting. In both, a renamed selector the list
// carries already is dropped when both have the same setting; with two
// settings the release is refused, since either choice changes what the
// agent runs unasked. A list the rename takes over the chart's inline limit
// is refused too: the chart would not render it.
func renameMovedTools(values map[string]any, moved []MovedConnector, keepToolNames bool, ch *ValueChanges) error {
	if len(moved) == 0 {
		return nil
	}
	keys := []string{agents.ToolsValuesKey, agents.LegacyToolsetValuesKey}
	var tools []string
	for _, key := range keys {
		items, _ := values[key].([]any)
		for _, item := range items {
			if sel, _, ok := toolEntry(item); ok && !keepToolNames && movedTool(sel, moved) {
				tools = append(tools, key+": "+sel)
			}
		}
	}
	if len(tools) > 0 {
		ns := MovedConnectorsNamespace
		return fmt.Errorf("names tools of connectors moved to %s by their names before the move (%s), and muster's names after it cannot be known from those: x_<prefix>_<tool> is the connector's tool <tool>, x_%s_<prefix>_<tool> after the move, or its tool <prefix>_<tool>, x_%s_<prefix>_<prefix>_<tool> after it. The release is not written, its server: selectors neither: rename these selectors by hand in the move change, or replace them with server: or preset: selectors, then run again. A tool selector of a server that stays in muster's namespace and whose prefix starts with a moved connector's prefix and _ is named here too: replace it the same way. Where muster lists %s in its platformNamespaces, the move renames no tool: give the run --platform-namespaces=%s and these selectors stay as they are", ns, strings.Join(tools, ", "), ns, ns, ns, ns)
	}
	for _, key := range keys {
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
			return fmt.Errorf("%w: %s encodes to %d bytes once the server selectors of the connectors moved to %s are renamed, above the agent chart's inline limit of %d: define a preset (muster toolsetPresets) for its tools and select it with preset:<name>", agents.ErrInvalid, key, after, MovedConnectorsNamespace, inlineSelectorBytes)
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

// renameSelectors renames the server: selectors of moved connectors in one
// list. An item is a selector string or a one-key {selector: setting}
// object; anything else is kept for the chart schema to judge.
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
		to, renamed := movedServer(sel, moved)
		if prev, dup := index[to]; dup && (renamed || prev.renamed) {
			if !reflect.DeepEqual(prev.setting, setting) {
				return nil, nil, fmt.Errorf("%w: %s would list %s twice once the server selectors of the connectors moved to %s are renamed, with %s and %s; keep one of them", agents.ErrInvalid, key, to, describeSetting(prev.setting), describeSetting(setting), MovedConnectorsNamespace)
			}
			if renamed {
				changes = append(changes, fmt.Sprintf("%s: %s -> %s, listed already: dropped", key, sel, to))
			} else {
				changes = append(changes, fmt.Sprintf("%s: %s, listed already once renamed: dropped", key, sel))
			}
			continue
		}
		if !renamed {
			index[sel] = listed{setting: setting}
			out = append(out, item)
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
	return out, changes, nil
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

// movedServer is sel as muster names it after the move when it is the
// server: selector of a moved connector, and whether it is one.
func movedServer(sel string, moved []MovedConnector) (string, bool) {
	if name, ok := strings.CutPrefix(sel, "server:"); ok {
		for _, m := range moved {
			if m.Name == name {
				return "server:" + MovedConnectorsNamespace + "/" + name, true
			}
		}
	}
	return sel, false
}

// movedTool reports whether sel is a tool: selector that may name a tool of
// a moved connector: its name starts with x_, the connector's prefix and _
// (muster exposes a tool named <prefix>_ as x_<prefix>_).
func movedTool(sel string, moved []MovedConnector) bool {
	rest, ok := strings.CutPrefix(sel, "tool:x_")
	if !ok {
		return false
	}
	for _, m := range moved {
		if strings.HasPrefix(rest, m.prefix()+"_") {
			return true
		}
	}
	return false
}

func describeSetting(setting any) string {
	if setting == nil {
		return "no setting"
	}
	return fmt.Sprintf("%v", setting)
}

// movedToolsUnread is the warning of a release whose values come from
// spec.valuesFrom too, which this command does not read: the selectors
// there are left as they are, and those of spec.values too unless
// valuesRenamed. With keepToolNames it names the server selectors alone: the
// move renames no tool. "" without moved connectors.
func movedToolsUnread(moved []MovedConnector, valuesRenamed, keepToolNames bool) string {
	if len(moved) == 0 {
		return ""
	}
	names := make([]string, 0, len(moved))
	for _, m := range moved {
		names = append(names, m.Name)
	}
	which := "its tool selectors are not renamed"
	if valuesRenamed {
		which = "the tool selectors there are not renamed, only the server selectors of spec.values"
	}
	ns := MovedConnectorsNamespace
	if keepToolNames {
		return fmt.Sprintf("takes values from spec.valuesFrom, which this command does not read: %s; for the moved connectors (%s), rename server:<name> to server:%s/<name> by hand; their tool:x_<prefix>_<tool> selectors keep their names, since muster lists %s in its platformNamespaces", which, join(names), ns, ns)
	}
	return fmt.Sprintf("takes values from spec.valuesFrom, which this command does not read: %s; for the moved connectors (%s), rename server:<name> to server:%s/<name> by hand, and each tool:x_<prefix>_<tool> to the tool's name after the move: x_%s_<prefix>_<tool> for its tool <tool>, x_%s_<prefix>_<prefix>_<tool> for its tool <prefix>_<tool>. Where muster lists %s in its platformNamespaces, the move renames no tool: keep the tool selectors as they are, and give the run --platform-namespaces=%s", which, join(names), ns, ns, ns, ns, ns)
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
