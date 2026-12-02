package api

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/giantswarm/agent-manager/internal/agents"
	"github.com/giantswarm/agent-manager/internal/organizations"
	"github.com/giantswarm/agent-manager/internal/tags"
)

// fieldAgents is the list of agents in the answers of list_agents.
const fieldAgents = "agents"

// The tools that take organization and refuse public: true, by name, with
// why. Every other tool that takes organization takes public too, and goes
// to the organization's public namespace with it
// (TestPublicReachesThePublicNamespaceOnEveryTool).
var publicRefused = map[string]string{
	ToolListOrganizationMembers:  memberToolsArePrivate,
	ToolAddOrganizationMember:    memberToolsArePrivate,
	ToolRemoveOrganizationMember: memberToolsArePrivate,
}

// memberToolsArePrivate is why the member tools refuse public: true.
const memberToolsArePrivate = "an organization's members are those of its organization namespace; its public namespace has none of its own: agent-platform-operator binds the organization's admins and every person there"

// refusePublic refuses public: true on a tool of publicRefused.
func refusePublic(tool string, public bool) error {
	why, refused := publicRefused[tool]
	if !public || !refused {
		return nil
	}
	return fmt.Errorf("%w: %s does not take public: true: %s. Call it without public; nothing was read", agents.ErrInvalid, tool, why)
}

// requireOrganizationForPublic refuses public: true without organization.
func requireOrganizationForPublic(public bool, organization string) error {
	if public && organization == "" {
		return errPublicNeedsOrganization
	}
	return nil
}

// listPublicAgents is list_agents with public and no organization
// (publicListing).
func (t *tools) listPublicAgents(ctx context.Context, filter tags.Filter, details bool) (*mcp.CallToolResult, error) {
	out, err := publicListing(ctx, t.svc, t.orgs, filter, details)
	if err != nil {
		return errResult(err), nil
	}
	return jsonResult(out)
}

// publicListing is list_agents (and GET /agents) with public and no
// organization: the agents of every public namespace the caller may list,
// each with the organization whose public namespace it is in and public:
// true, and under publicNamespaces each public namespace that holds an
// agent or a muster MCPServer, with its organization. The portal and an MCP
// client name a public agent's organization from this answer, never from
// the namespace's name.
func publicListing(ctx context.Context, svc *agents.Service, orgs *organizations.Service, filter tags.Filter, details bool) (map[string]any, error) {
	if orgs == nil || !orgs.OrganizationToolsEnabled() {
		return nil, fmt.Errorf("%w: public: this installation serves no organizations (tenants.enabled), so it has no public namespaces", agents.ErrUnsupported)
	}
	res, err := svc.ListPublic(ctx, filter)
	if err != nil {
		return nil, err
	}
	organizationOf := make(map[string]string, len(res.Namespaces))
	for _, ns := range res.Namespaces {
		organizationOf[ns.Namespace] = ns.Organization
	}
	rows := make([]map[string]json.RawMessage, 0, len(res.Agents))
	for _, a := range res.Agents {
		var v any = a.Summary()
		if details {
			v = a
		}
		fields, ok := objectFields(v)
		if !ok {
			return nil, fmt.Errorf("encode result: agent %s/%s", a.Namespace, a.Name)
		}
		// The organization whose public namespace the agent is in. A public
		// namespace has no workload clusters, so the field names no
		// cluster's owner.
		fields[argOrganization], _ = json.Marshal(organizationOf[a.Namespace])
		fields[argPublic] = json.RawMessage("true")
		rows = append(rows, fields)
	}
	out := map[string]any{fieldAgents: rows, "publicNamespaces": res.Namespaces, argPublic: true}
	if res.UnreadableCount > 0 {
		out["unreadableCount"] = res.UnreadableCount
	}
	return out, nil
}
