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
//
// Every other selector stays: presets, workflows, core and workflow tools,
// the servers of other connectors and namespaces. A tool selector is taken
// for a moved connector when its name starts with x_, the connector's prefix
// and _: a server left in muster's namespace whose prefix extends a moved
// one's with _ (github and github_enterprise) is not told apart from it.
//
// The new selectors render alike under every chart major, so a release whose
// values are on the target major already is renamed whatever its chart
// source, its siblings and the registry say (release.toolsOnly).

// MovedConnectorsNamespace is where the moved connectors live after the
// move: the platform public namespace.
const MovedConnectorsNamespace = "public-agents"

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
// changes what the agent runs unasked.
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
		if len(changes) > 0 {
			values[key] = renamed
			ch.ToolSelectors = append(ch.ToolSelectors, changes...)
		}
	}
	return nil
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
		to, renamed := movedSelector(sel, moved)
		if prev, dup := index[to]; dup && (renamed || prev.renamed) {
			if !reflect.DeepEqual(prev.setting, setting) {
				return nil, nil, fmt.Errorf("%w: %s would list %s twice once the selectors of the connectors moved to %s are renamed, with %s and %s; keep one of them", agents.ErrInvalid, key, to, describeSetting(prev.setting), describeSetting(setting), MovedConnectorsNamespace)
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

// movedSelector is sel as muster names it after the move, and whether it
// names a moved connector. Two moved connectors whose prefixes both match a
// tool (gh and gh_enterprise) give it the same new name, so the first match
// decides.
func movedSelector(sel string, moved []MovedConnector) (string, bool) {
	if name, ok := strings.CutPrefix(sel, "server:"); ok {
		for _, m := range moved {
			if m.Name == name {
				return "server:" + MovedConnectorsNamespace + "/" + name, true
			}
		}
		return sel, false
	}
	if rest, ok := strings.CutPrefix(sel, "tool:x_"); ok {
		for _, m := range moved {
			if tool, ok := strings.CutPrefix(rest, m.prefix()+"_"); ok && tool != "" {
				return "tool:x_" + MovedConnectorsNamespace + "_" + rest, true
			}
		}
	}
	return sel, false
}

func describeSetting(setting any) string {
	if setting == nil {
		return "no setting"
	}
	return fmt.Sprintf("%v", setting)
}

// movedToolsUnread is the warning of a release whose values come from
// spec.valuesFrom too, which this command does not read: its tool selectors
// are left as they are. "" without moved connectors.
func movedToolsUnread(moved []MovedConnector) string {
	if len(moved) == 0 {
		return ""
	}
	names := make([]string, 0, len(moved))
	for _, m := range moved {
		names = append(names, m.Name)
	}
	return fmt.Sprintf("takes values from spec.valuesFrom, which this command does not read: its tool selectors are not renamed; rename those of the moved connectors (%s) by hand, server:<name> to server:%s/<name> and tool:x_<prefix>_<tool> to tool:x_%s_<prefix>_<tool>", join(names), MovedConnectorsNamespace, MovedConnectorsNamespace)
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
