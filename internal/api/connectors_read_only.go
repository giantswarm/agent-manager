package api

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/giantswarm/agent-manager/internal/agents"
	"github.com/giantswarm/agent-manager/internal/organizations"
)

// WithConnectorsReadOnly refuses set_organization_connector and
// delete_organization_object with kind connector, answering message: where
// connectors are written instead. Every other organization tool stays.
func WithConnectorsReadOnly(message string) Option {
	return func(o *serverOptions) { o.connectorsReadOnlyMessage = message }
}

// describeConnectorsReadOnly lists the connector writes as turned off:
// set_organization_connector's description starts with the refusal, and
// delete_organization_object no longer offers kind connector. The tool
// stays listed so a direct call reaches refuseConnectorWrites and gets the
// message.
func describeConnectorsReadOnly(message string) mcpserver.ToolFilterFunc {
	return func(_ context.Context, tools []mcp.Tool) []mcp.Tool {
		if message == "" {
			return tools
		}
		for i := range tools {
			switch tools[i].Name {
			case ToolSetOrganizationConnector:
				tools[i].Description = fmt.Sprintf("Turned off on this installation: %s %s", message, tools[i].Description)
			case ToolDeleteOrganizationObject:
				tools[i].InputSchema.Properties = withoutConnectorKind(tools[i].InputSchema.Properties)
			}
		}
		return tools
	}
}

// withoutConnectorKind copies properties with kind connector left out of
// the kind enum; the registered tool's schema is shared and stays unchanged.
func withoutConnectorKind(properties map[string]any) map[string]any {
	kind, ok := properties[argKind].(map[string]any)
	if !ok {
		return properties
	}
	kinds, ok := kind["enum"].([]string)
	if !ok {
		return properties
	}
	kind = maps.Clone(kind)
	kind["enum"] = slices.DeleteFunc(slices.Clone(kinds), func(k string) bool { return k == organizations.KindConnector })
	properties = maps.Clone(properties)
	properties[argKind] = kind
	return properties
}

func refuseConnectorWrites(message string) mcpserver.ToolHandlerMiddleware {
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
