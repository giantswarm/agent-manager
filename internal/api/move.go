package api

import (
	"context"
	"fmt"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/giantswarm/agent-manager/internal/agents"
	"github.com/giantswarm/agent-manager/internal/organizations"
)

// ToolMoveAgent moves an organization's agent between its organization
// namespace and its public namespace.
const ToolMoveAgent = "move_agent"

// argTo is move_agent's direction: the namespace of the organization the
// agent moves to. It takes the place of public, since a move acts in both.
const argTo = "to"

// The values of argTo.
const (
	moveToPublic  = "public"
	moveToPrivate = "private"
)

// moveAgent is move_agent: both namespaces of the organization are resolved
// as the caller, the organization namespace first, so a person who is no
// member gets not_found as for every tool without public. The move then
// runs as the caller (agents.Service.Move).
func (t *tools) moveAgent(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	name, err := req.RequireString(argName)
	if err != nil {
		return errResult(fmt.Errorf("%w: %v", agents.ErrInvalid, err)), nil
	}
	organization, err := req.RequireString(argOrganization)
	if err != nil {
		return errResult(fmt.Errorf("%w: %v", agents.ErrInvalid, err)), nil
	}
	to, _ := req.GetArguments()[argTo].(string)
	if to != moveToPublic && to != moveToPrivate {
		return errResult(fmt.Errorf("%w: to is required: %s moves the agent from the organization namespace to its public namespace, %s moves it back; nothing was read", agents.ErrInvalid, moveToPublic, moveToPrivate)), nil
	}
	var w agents.WriteOptions
	if err := req.BindArguments(&w); err != nil {
		return errResult(fmt.Errorf("%w: %v", agents.ErrInvalid, err)), nil
	}
	if t.orgs == nil || !t.orgs.OrganizationToolsEnabled() {
		return errResult(fmt.Errorf("%w: organization %s: this installation serves no organizations (tenants.enabled)", agents.ErrUnsupported, organization)), nil
	}
	private, err := t.orgs.Resolve(ctx, organization, organizations.Private)
	if err != nil {
		return errResult(err), nil
	}
	public, err := t.orgs.Resolve(ctx, organization, organizations.Public)
	if err != nil {
		return errResult(err), nil
	}
	m := agents.Move{Organization: organization, Name: name, From: private.Name, To: public.Name, ToPublic: true, Mode: w.Mode, DryRun: w.DryRun}
	if to == moveToPrivate {
		m.From, m.To, m.ToPublic = public.Name, private.Name, false
	}
	res, err := t.svc.Move(ctx, m)
	if err != nil {
		return errResult(err), nil
	}
	return jsonResultIn(res, addressed{organization: organization})
}
