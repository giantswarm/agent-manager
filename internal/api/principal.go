package api

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/giantswarm/agent-manager/internal/agents"
	"github.com/giantswarm/agent-manager/internal/principal"
)

// WithPrincipalTools serves an organization's principal the tools named, and
// only for its own organization; CheckPrincipalTools verifies them once the
// server is built. Without it a principal is served no tool.
func WithPrincipalTools(names []string) Option {
	return func(o *serverOptions) { o.principalTools = slices.Clone(names) }
}

// principalGate refuses an organization principal's call, before any work,
// unless the tool is one of allowed and its organization argument is the
// principal's own. A person's call passes unchanged. tools/list is not
// narrowed: a principal sees every tool and its exact annotations, and a
// call outside allowed answers why it is refused.
func principalGate(allowed []string, log *slog.Logger) mcpserver.ToolHandlerMiddleware {
	served := strings.Join(allowed, ", ")
	if served == "" {
		served = "no tool"
	}
	return func(next mcpserver.ToolHandlerFunc) mcpserver.ToolHandlerFunc {
		return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			p, ok := principal.FromContext(ctx)
			if !ok {
				return next(ctx, req)
			}
			tool := req.Params.Name
			refuse := func(reason string) (*mcp.CallToolResult, error) {
				log.InfoContext(ctx, "organization principal call", "outcome", "refused", "principal", p.Subject(),
					"organization", p.Organization, "tool", tool, "reason", reason)
				return errResult(fmt.Errorf("%w: %s", agents.ErrForbidden, reason)), nil
			}
			if !slices.Contains(allowed, tool) {
				return refuse(fmt.Sprintf("tool %s is not served to an organization's principal: %s, the principal of organization %s, is served only %s, read-only and for its own organization",
					tool, p.Subject(), p.Organization, served))
			}
			organization, _ := req.GetArguments()[argOrganization].(string)
			if organization != p.Organization {
				return refuse(fmt.Sprintf("%s is the principal of organization %s and acts for it alone, not for organization %q",
					p.Subject(), p.Organization, organization))
			}
			log.InfoContext(ctx, "organization principal call", "outcome", "served", "principal", p.Subject(),
				"organization", p.Organization, "tool", tool)
			return next(ctx, req)
		}
	}
}

// CheckPrincipalTools verifies that every tool named is one s serves, is
// read-only (readOnlyHint true) and takes an organization, so that the gate
// can hold it to the principal's own organization. agent-manager refuses to
// start otherwise.
func CheckPrincipalTools(s *mcpserver.MCPServer, names []string) error {
	for _, name := range names {
		tool := s.GetTool(name)
		switch {
		case tool == nil:
			return fmt.Errorf("principal tool %s is not served", name)
		case tool.Tool.Annotations.ReadOnlyHint == nil || !*tool.Tool.Annotations.ReadOnlyHint:
			return fmt.Errorf("principal tool %s is not read-only: an organization's principal is served reads only", name)
		}
		if _, ok := tool.Tool.InputSchema.Properties[argOrganization]; !ok || !slices.Contains(tool.Tool.InputSchema.Required, argOrganization) {
			return fmt.Errorf("principal tool %s takes no required organization: a principal is held to its own organization by that argument", name)
		}
	}
	return nil
}
