package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"

	"github.com/giantswarm/mcp-oauth/providers"
	urlelicitationmcpgo "github.com/giantswarm/mcp-toolkit/urlelicitation/mcpgo"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/giantswarm/agent-manager/internal/agents"
	"github.com/giantswarm/agent-manager/internal/organizations"
)

// credentialInput names credential-api's page in inputRequests. The
// requestState is sealed for the person, the tool and its arguments, which
// carry requestId, so one key serves every operation.
const credentialInput = "credential" // #nosec G101 -- an input request key, not a credential

// runWrite answers a write that may need a person to enter a credential: fn
// opens, or finds again, the credential-api operation of the call, bound to
// the person, the OAuth client, the tool and its arguments, never to the MCP
// session. The elicitor answers a pending operation for the caller's
// protocol revision: an input request with a sealed requestState from
// 2026-07-28, -32042 URLElicitationRequiredError before, and for a client
// without URL mode elicitation a tool error without the page's URL, which
// would reach the model (mcp-toolkit's URLElicitationRequiredMiddleware).
// The client repeats the call once the value is saved, the operation is
// found again from the server's own records, and the write lands; no
// notifications/elicitation/complete is sent. A 2026-07-28 retry that
// answers decline or cancel ends the call before fn runs: nothing is
// written, also when the value is saved.
func (t *orgTools) runWrite(fn func(context.Context, mcp.CallToolRequest) (*organizations.ResourceResult, error)) mcpserver.ToolHandlerFunc {
	write := func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if t.svc == nil {
			return errResult(errOrganizationsUnsupported), nil
		}
		resourceRequest := req
		if value, present := req.GetArguments()[argRequestID]; present {
			requestID, valid := value.(string)
			if !valid || requestID == "" || len(requestID) > 128 {
				return errResult(errInvalidCredentialRequest), nil
			}
			resourceArguments := maps.Clone(req.GetArguments())
			delete(resourceArguments, argRequestID)
			resourceRequest.Params.Arguments = resourceArguments
		}
		user := agents.User(ctx)
		arguments, err := json.Marshal(req.Params.Arguments)
		if err != nil {
			return errResult(errInvalidCredentialRequest), nil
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
		pending := pendingCredentialInputPage(res)
		if pending == nil || res.DryRun {
			return structuredResult(res)
		}
		if t.elicitor == nil {
			return errResult(errNoURLElicitor), nil
		}
		if user == nil {
			return errResult(errCredentialElicitation), nil
		}
		return nil, &errCredentialInputRequired{page: pending}
	}
	return urlelicitationmcpgo.URLElicitationRequiredMiddleware(t.elicitor, credentialInput, credentialCaller,
		func(err error) (string, string, bool) {
			required, ok := errors.AsType[*errCredentialInputRequired](err)
			if !ok {
				return "", "", false
			}
			return required.page.Message, required.page.URL, true
		})(write)
}

// errCredentialInputRequired is a write whose credential waits on
// credential-api's page. Its text leaves the page's URL out.
type errCredentialInputRequired struct {
	page *organizations.CredentialInputPage
}

func (e *errCredentialInputRequired) Error() string {
	return "the credential waits on credential-api's page"
}

// credentialCaller is the person a credential page's requestState is sealed
// for.
func credentialCaller(ctx context.Context) (*providers.UserInfo, bool) {
	user := agents.User(ctx)
	return user, user != nil
}

func pendingCredentialInputPage(res *organizations.ResourceResult) *organizations.CredentialInputPage {
	for _, c := range res.Credentials {
		if c.NeedsInput() {
			return c.InputPage
		}
	}
	return nil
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
	errInvalidCredentialRequest = fmt.Errorf("%w: invalid credential request", agents.ErrInvalid)
	errNoURLElicitor            = fmt.Errorf("%w: no requestState key is configured to ask for the credential's page; set oauth.encryptionKey", agents.ErrUnsupported)
	errCredentialElicitation    = errors.New("the credential's page cannot be offered")
)
