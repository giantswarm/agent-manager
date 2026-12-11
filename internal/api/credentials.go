package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"

	"github.com/giantswarm/mcp-toolkit/urlelicitation"
	urlelicitationmcpgo "github.com/giantswarm/mcp-toolkit/urlelicitation/mcpgo"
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

// runWrite answers a write that may need a person to enter a credential.
// Without credentials.apiURL it is the credential form's runWriteForm.
// Otherwise fn opens, or finds again, the credential-api operation of the
// call, bound to the person, the OAuth client, the tool and its arguments,
// never to the MCP session. The elicitor answers a pending operation for the
// caller's protocol revision: an input request with a sealed requestState
// from 2026-07-28, -32042 URLElicitationRequiredError before, and for a
// client without URL mode elicitation a tool error without the page's URL,
// which would reach the model. The client repeats the call once the value is
// saved, the operation is found again from the server's own records, and the
// write lands; no notifications/elicitation/complete is sent. A 2026-07-28
// retry that answers decline or cancel ends the call before fn runs: nothing
// is written, also when the value is saved.
func (t *orgTools) runWrite(fn func(context.Context, mcp.CallToolRequest) (*organizations.ResourceResult, error)) mcpserver.ToolHandlerFunc {
	if !t.svc.UsesCredentialAPI() {
		return t.runWriteForm(fn)
	}
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if t.svc == nil {
			return errResult(errOrganizationsUnsupported), nil
		}
		resourceRequest := req
		if value, present := req.GetArguments()[argRequestID]; present {
			requestID, valid := value.(string)
			if !valid || requestID == "" || len(requestID) > 128 {
				return errResult(errCredentialBody), nil
			}
			resourceArguments := maps.Clone(req.GetArguments())
			delete(resourceArguments, argRequestID)
			resourceRequest.Params.Arguments = resourceArguments
		}
		user := agents.User(ctx)
		var answer *urlelicitationmcpgo.Result
		if t.elicitor != nil {
			var err error
			// A retry's requestState must be sealed for this person and this
			// call before anything runs.
			if answer, err = t.elicitor.Result(ctx, req, user); err != nil {
				return nil, err
			}
		}
		// The requestState is sealed for this person, tool, arguments and
		// input request key, so the answer is to this call's own elicitation.
		if answer != nil && answer.Action != mcp.ElicitationResponseActionAccept {
			return mcp.NewToolResultError(fmt.Sprintf("Credential input was %s; no resource was written (a value already saved on credential-api's page stays saved). Do not retry unless the person asks to.", credentialInputOutcome[answer.Action])), nil
		}
		arguments, err := json.Marshal(req.Params.Arguments)
		if err != nil {
			return errResult(errCredentialBody), nil
		}
		clientID := ""
		if user != nil {
			clientID = user.ClientID
		}
		ctx = organizations.ContextWithCredentialRequest(ctx, req.Params.Name, string(arguments), clientID)
		res, err := fn(ctx, resourceRequest)
		if err != nil {
			return errResult(err), nil
		}
		pending := waitingElicitation(res)
		if pending == nil || res.DryRun {
			return structuredResult(res)
		}
		if t.elicitor == nil {
			return errResult(errNoURLElicitor), nil
		}
		// An accepted elicitation whose value is still pending is asked again:
		// accept means the person agreed to open the page, not that they saved.
		answered, err := t.elicitor.Elicit(ctx, req, user, urlelicitation.URLParams{Key: credentialInputPrefix + pending.ElicitationID, Message: pending.Message, URL: pending.URL}, nil)
		if err != nil {
			if _, required := errors.AsType[mcp.URLElicitationRequiredError](err); required {
				return nil, err
			}
			// Any other error is the server's (a page URL the library
			// refuses, a state it cannot seal), and its text can carry the
			// page's URL: the caller gets a generic failure, the log the
			// error.
			t.log.ErrorContext(ctx, "credential URL elicitation failed", agents.UserAttr(ctx), slog.Any("error", err))
			return errResult(errCredentialElicitation), nil
		}
		return answered, nil
	}
}

// waitingElicitation is the first elicitation res waits on, nil when it
// waits on none.
func waitingElicitation(res *organizations.ResourceResult) *organizations.Elicitation {
	for _, c := range res.Credentials {
		if c.NeedsInput() {
			return c.Elicitation
		}
	}
	return nil
}

func elicitationAction(response *mcp.ElicitationResult) mcp.ElicitationResponseAction {
	if response == nil {
		return ""
	}
	return response.Action
}

// structuredResult answers a credential write as the tools' outputSchema
// declares: the result as structuredContent and its JSON as text.
func structuredResult(res *organizations.ResourceResult) (*mcp.CallToolResult, error) {
	result, err := mcp.NewToolResultJSON(res)
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("encode result: %v", err)), nil
	}
	return result, nil
}

var (
	errCredentialBody        = fmt.Errorf("%w: invalid credential request", agents.ErrInvalid)
	errNoURLElicitor         = fmt.Errorf("%w: no requestState key is configured to ask for the credential's page; set oauth.encryptionKey", agents.ErrUnsupported)
	errCredentialElicitation = errors.New("the credential's page cannot be offered")
)
