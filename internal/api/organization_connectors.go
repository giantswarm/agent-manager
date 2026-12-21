package api

import (
	"context"
	"fmt"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/giantswarm/agent-manager/internal/agents"
	"github.com/giantswarm/agent-manager/internal/organizations"
)

// WithConnectorsReadOnly returns migration guidance for legacy connector writes.
func WithConnectorsReadOnly(message string) Option {
	return func(o *serverOptions) { o.connectorsReadOnly = message }
}

func refuseOrganizationConnectorWrites(message string) mcpserver.ToolHandlerMiddleware {
	return func(next mcpserver.ToolHandlerFunc) mcpserver.ToolHandlerFunc {
		if message == "" {
			return next
		}
		return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			switch req.Params.Name {
			case ToolSetOrganizationConnector:
				return errResult(fmt.Errorf("%w: %s is turned off on this installation. %s", agents.ErrUnsupported, ToolSetOrganizationConnector, message)), nil
			case ToolDeleteOrganizationObject:
				if kind, _ := req.GetArguments()[argKind].(string); kind == organizations.KindConnector {
					return errResult(fmt.Errorf("%w: %s does not delete connectors on this installation. %s", agents.ErrUnsupported, ToolDeleteOrganizationObject, message)), nil
				}
			}
			return next(ctx, req)
		}
	}
}
