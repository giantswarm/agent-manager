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

// runWrite answers a write that may need a person to enter or allow a
// credential: fn opens, or finds again, the credential-api operation of the
// call, and the client repeats the call once the person saved it there. A
// client that declared URL elicitation gets the operation's page as one,
// before protocol 2026-07-28 followed by notifications/elicitation/complete
// once the person saved it; any other gets the result, with the page as a
// resource link for the person.
func (t *orgTools) runWrite(fn func(context.Context, mcp.CallToolRequest) (*organizations.ResourceResult, error)) mcpserver.ToolHandlerFunc {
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
		clientID := ""
		if user := agents.User(ctx); user != nil {
			clientID = user.ClientID
		}
		if session := mcpserver.ClientSessionFromContext(ctx); session != nil {
			clientID += "/" + session.SessionID()
		}
		ctx = organizations.ContextWithCredentialRequest(ctx, req.Params.Name, string(arguments), clientID)
		res, err := fn(ctx, req)
		if err != nil {
			return errResult(err), nil
		}
		if res.Pending {
			if response, ok := req.Params.InputResponses[credentialInputPrefix+res.CredentialOperation]; ok {
				if response.DecodeFor(mcp.MethodElicitationCreate) != nil {
					return errResult(errCredentialBody), nil
				}
				if outcome, ends := credentialInputOutcome[elicitationAction(response.Elicitation)]; ends {
					return mcp.NewToolResultError(fmt.Sprintf("Credential input was %s; no resource was written. Do not retry unless the person asks to.", outcome)), nil
				}
			}
		}
		if res.DryRun || !clientSupportsURLElicitation(ctx) {
			return credentialResult(ctx, res)
		}
		var elicitation *mcp.ElicitationParams
		for _, c := range res.Credentials {
			if c.NeedsInput() {
				elicitation = &mcp.ElicitationParams{
					Mode:          mcp.ElicitationModeURL,
					Message:       credentialInputMessage(res, c),
					URL:           c.FormURL,
					ElicitationID: res.CredentialOperation,
				}
				break
			}
		}
		if elicitation == nil {
			return credentialResult(ctx, res)
		}
		if mcp.IsModernProtocol(mcpserver.RequestProtocolVersion(ctx)) {
			return mcpserver.NewInputRequestBuilder("").Elicit(credentialInputPrefix+res.CredentialOperation, *elicitation).ToolResult(), nil
		}
		t.notifyCredentialComplete(ctx, res.CredentialOperation)
		return nil, mcp.URLElicitationRequiredError{Elicitations: []mcp.ElicitationParams{*elicitation}}
	}
}

func elicitationAction(response *mcp.ElicitationResult) mcp.ElicitationResponseAction {
	if response == nil {
		return ""
	}
	return response.Action
}

func credentialInputMessage(res *organizations.ResourceResult, c organizations.Credential) string {
	switch {
	case c.State == organizations.CredentialAllow:
		return fmt.Sprintf("Allow credential %s to be sent where %s %s sends it, on credential-api's page.", c.Secret, res.Kind, res.Name)
	case res.Kind == organizations.KindCredential:
		return fmt.Sprintf("Enter a new value of credential %s on credential-api's page, which lists every object that uses it.", c.Secret)
	}
	return fmt.Sprintf("Enter the credential that %s %s uses on credential-api's page.", res.Kind, res.Name)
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
		if c.FormURL != "" {
			link := mcp.NewResourceLink(c.FormURL, "credential-api", credentialInputMessage(res, c), "text/html")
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
