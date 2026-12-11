package api

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/giantswarm/agent-manager/internal/agents"
	"github.com/giantswarm/agent-manager/internal/organizations"
)

// addressed is the organization a call addressed, for its answer to carry:
// its name, and public when the call went to its public namespace.
type addressed struct {
	organization string
	public       bool
}

// publicArg reads the public argument: true, false or absent (false). Any
// other value is refused, never read as false: a call meant for the public
// namespace never reaches the organization namespace.
func publicArg(req mcp.CallToolRequest) (bool, error) {
	v, ok := req.GetArguments()[argPublic]
	if !ok || v == nil {
		return false, nil
	}
	public, ok := v.(bool)
	if !ok {
		return false, fmt.Errorf("%w: public must be true or false", agents.ErrInvalid)
	}
	return public, nil
}

// errPublicNeedsOrganization refuses public: true without organization.
var errPublicNeedsOrganization = fmt.Errorf("%w: public needs organization: public: true names the public namespace of the organization the organization argument names; nothing was read", agents.ErrInvalid)

// place reads where an agent tool acts from its organization, public,
// cluster and namespace arguments. No tool takes an organization's
// namespace:
//
//   - organization alone: the organization's Agent Platform namespace,
//     which its Organization reports; namespace is refused with it.
//   - organization with public: true: the organization's public namespace,
//     which its Organization reports too. public is refused without
//     organization, with namespace and with cluster: a public namespace has
//     no workload clusters.
//   - organization with cluster: the agent runs on that workload cluster of
//     the organization, and namespace is the namespace on the cluster.
//   - no organization: namespace is a managed platform namespace of the
//     installation (default its kagent namespace); an organization's
//     namespace is refused with the organization's name, and a public
//     namespace with its organization's name and public: true.
//
// withCluster is false for a tool without the cluster argument. The answer
// names the organization, and whether the public namespace, for the result
// to carry.
func (t *tools) place(ctx context.Context, req mcp.CallToolRequest, withCluster bool) (agents.Location, addressed, error) {
	ns := req.GetString(argNamespace, "")
	organization := req.GetString(argOrganization, "")
	public, err := publicArg(req)
	if err != nil {
		return agents.Location{}, addressed{}, err
	}
	cluster := ""
	if withCluster {
		cluster = req.GetString(argCluster, "")
	}
	switch {
	case public && ns != "":
		return agents.Location{}, addressed{}, fmt.Errorf("%w: public with namespace %s: public: true names the organization's public namespace, which the organization decides; pass organization and public alone", agents.ErrInvalid, ns)
	case public && cluster != "":
		return agents.Location{}, addressed{}, fmt.Errorf("%w: public with cluster %s: a public namespace has no workload clusters; pass organization and public alone", agents.ErrInvalid, cluster)
	case public && organization == "":
		return agents.Location{}, addressed{}, errPublicNeedsOrganization
	case cluster != "" && organization == "":
		return agents.Location{}, addressed{}, fmt.Errorf("%w: cluster needs organization, the name of the organization whose workload cluster it is", agents.ErrInvalid)
	case cluster != "":
		return agents.Location{Namespace: ns, Target: agents.Target{Organization: organization, Cluster: cluster}}, addressed{organization: organization}, nil
	case organization != "":
		if ns != "" {
			return agents.Location{}, addressed{}, fmt.Errorf("%w: namespace %s with organization %s: the organization decides the namespace; pass organization alone (namespace is only for the namespace on a workload cluster, with cluster)", agents.ErrInvalid, ns, organization)
		}
		if t.orgs == nil || !t.orgs.OrganizationToolsEnabled() {
			return agents.Location{}, addressed{}, fmt.Errorf("%w: organization %s: this installation serves no organizations (tenants.enabled)", agents.ErrUnsupported, organization)
		}
		found, err := t.orgs.Resolve(ctx, organization, organizations.SpaceOf(public))
		if err != nil {
			return agents.Location{}, addressed{}, err
		}
		return agents.Location{Namespace: found.Name}, addressed{organization: organization, public: public}, nil
	}
	owner, ownerPublic, ok, err := t.orgs.OrganizationOfNamespace(ctx, ns)
	if err != nil {
		return agents.Location{}, addressed{}, err
	}
	switch {
	case ok && ownerPublic:
		// Every person reaches a public namespace: its organization is named.
		return agents.Location{}, addressed{}, fmt.Errorf("%w: namespace %s is the public namespace of organization %s: pass organization %q and public: true instead of namespace", agents.ErrInvalid, ns, owner, owner)
	case ok && owner != "":
		return agents.Location{}, addressed{}, fmt.Errorf("%w: namespace %s is the namespace of organization %s: pass organization %q instead of namespace", agents.ErrInvalid, ns, owner, owner)
	case ok:
		// An organization the caller has no right in is not named.
		return agents.Location{}, addressed{}, fmt.Errorf("%w: namespace %s is an organization's namespace: pass the organization's name as organization instead of namespace (list_organizations lists yours)", agents.ErrInvalid, ns)
	}
	return agents.Location{Namespace: ns}, addressed{}, nil
}

// jsonResultIn is jsonResult with the organization the call addressed named
// in the answer's organization field, and public: true when the call went to
// its public namespace, so that a caller never maps a namespace back to its
// organization. A field the answer has already is left as it is, and so is
// an answer that is not a JSON object.
func jsonResultIn(v any, in addressed) (*mcp.CallToolResult, error) {
	return jsonResult(in.result(v))
}

func (in addressed) result(v any) any {
	if in.organization == "" {
		return v
	}
	fields, ok := objectFields(v)
	if !ok {
		return v
	}
	in.addTo(fields)
	return fields
}

// addTo sets the organization field, and public when true, on fields where
// they are not set.
func (in addressed) addTo(fields map[string]json.RawMessage) {
	if _, ok := fields[argOrganization]; !ok {
		fields[argOrganization], _ = json.Marshal(in.organization)
	}
	if _, ok := fields[argPublic]; !ok && in.public {
		fields[argPublic] = json.RawMessage("true")
	}
}

// objectFields is v's JSON object by field; ok is false for anything else.
func objectFields(v any) (map[string]json.RawMessage, bool) {
	data, err := json.Marshal(v)
	if err != nil {
		return nil, false
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(data, &fields) != nil || fields == nil {
		return nil, false
	}
	return fields, true
}
