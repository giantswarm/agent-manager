package api

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/giantswarm/agent-manager/internal/agents"
	"github.com/giantswarm/agent-manager/internal/organizations"
)

const credentialInputPrefix = "credential_" // #nosec G101 -- an input request key prefix, not a credential

// credentialInputOutcome words each elicitation answer that ends a credential
// write without writing; both answer isError.
var credentialInputOutcome = map[mcp.ElicitationResponseAction]string{
	mcp.ElicitationResponseActionDecline: "declined",
	mcp.ElicitationResponseActionCancel:  "cancelled",
}

// runWrite answers a write that may need a person to enter a
// credential: fn opens, or finds again, the credential-api operation of the
// call, and the client repeats the call once the person saved it there. A
// client that declared URL elicitation gets the operation's page as one: from
// protocol 2026-07-28 an input request whose URL mode params carry no
// elicitationId, before -32042 URLElicitationRequiredError, whose
// elicitations carry one. No notifications/elicitation/complete is sent (a
// MAY in 2025-11-25, removed in 2026-07-28). Any other client gets the
// result, with the page as a resource link for the person.
func (t *orgTools) runWrite(fn func(context.Context, mcp.CallToolRequest) (*organizations.ResourceResult, error)) mcpserver.ToolHandlerFunc {
	if !t.svc.UsesCredentialAPI() {
		return t.runWriteForm(fn)
	}
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if t.svc == nil {
			return errResult(errOrganizationsUnsupported), nil
		}
		arguments, err := json.Marshal(req.Params.Arguments)
		if err != nil {
			return errResult(errCredentialBody), nil
		}
		if value, present := req.GetArguments()[argRequestID]; present {
			requestID, valid := value.(string)
			if !valid || requestID == "" || len(requestID) > 128 {
				return errResult(errCredentialBody), nil
			}
			bound := maps.Clone(req.GetArguments())
			delete(bound, argRequestID)
			req.Params.Arguments = bound
		}
		// The operation is bound to the person and the OAuth client, not to
		// the MCP session: a client that reconnects finds the same operation
		// (MCP 2025-11-25, client/elicitation: bind elicitation requests to
		// the client and user identity, not to session IDs).
		clientID := ""
		if user := agents.User(ctx); user != nil {
			clientID = user.ClientID
		}
		ctx = organizations.ContextWithCredentialRequest(ctx, req.Params.Name, string(arguments), clientID)
		res, err := fn(ctx, req)
		if err != nil {
			return errResult(err), nil
		}
		var pending *organizations.Elicitation
		for _, c := range res.Credentials {
			if c.NeedsInput() {
				pending = c.Elicitation
				break
			}
		}
		if pending != nil {
			if response, ok := req.Params.InputResponses[credentialInputPrefix+pending.ElicitationID]; ok {
				if response.DecodeFor(mcp.MethodElicitationCreate) != nil {
					return errResult(errCredentialBody), nil
				}
				if outcome, ends := credentialInputOutcome[elicitationAction(response.Elicitation)]; ends {
					return mcp.NewToolResultError(fmt.Sprintf("Credential input was %s; no resource was written. Do not retry unless the person asks to.", outcome)), nil
				}
			}
		}
		if pending == nil || res.DryRun || !clientSupportsURLElicitation(ctx) {
			return credentialResult(ctx, res)
		}
		elicitation := mcp.ElicitationParams{
			Mode:    mcp.ElicitationModeURL,
			Message: pending.Message,
			URL:     pending.URL,
		}
		if mcp.IsModernProtocol(mcpserver.RequestProtocolVersion(ctx)) {
			return mcpserver.NewInputRequestBuilder("").Elicit(credentialInputPrefix+pending.ElicitationID, elicitation).ToolResult(), nil
		}
		elicitation.ElicitationID = pending.ElicitationID
		return nil, mcp.URLElicitationRequiredError{Elicitations: []mcp.ElicitationParams{elicitation}}
	}
}

func elicitationAction(response *mcp.ElicitationResult) mcp.ElicitationResponseAction {
	if response == nil {
		return ""
	}
	return response.Action
}

// credentialResult answers a credential write as the tools' outputSchema
// declares: the result as structuredContent and its JSON as text. From
// protocol 2025-06-18, which defines resource_link, each credential waiting
// on a value adds a link to credential-api's page for a client without URL
// elicitation to offer the person.
func credentialResult(ctx context.Context, res *organizations.ResourceResult) (*mcp.CallToolResult, error) {
	result, err := mcp.NewToolResultJSON(res)
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("encode result: %v", err)), nil
	}
	if mcpserver.RequestProtocolVersion(ctx) < mcp.ProtocolVersion20250618 {
		return result, nil
	}
	for _, c := range res.Credentials {
		if c.Elicitation != nil {
			link := mcp.NewResourceLink(c.Elicitation.URL, "credential-api", c.Elicitation.Message, "text/html")
			link.Annotations = &mcp.Annotations{Audience: []mcp.Role{mcp.RoleUser}}
			result.Content = append(result.Content, link)
		}
	}
	return result, nil
}

// clientSupportsURLElicitation reports whether the client declared URL mode
// elicitation: in the request's capabilities from protocol 2026-07-28, at
// initialize before.
func clientSupportsURLElicitation(ctx context.Context) bool {
	var capabilities *mcp.ClientCapabilities
	if info := mcpserver.RequestProtocolInfoFromContext(ctx); info != nil && info.Modern {
		capabilities = info.ClientCapabilities
	} else if session, ok := mcpserver.ClientSessionFromContext(ctx).(mcpserver.SessionWithClientInfo); ok {
		declared := session.GetClientCapabilities()
		capabilities = &declared
	}
	return capabilities != nil && capabilities.Elicitation != nil && capabilities.Elicitation.URL != nil
}

var errCredentialBody = fmt.Errorf("%w: invalid credential request", agents.ErrInvalid)
