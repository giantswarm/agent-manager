package api

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"

	urlelicitationmcpgo "github.com/giantswarm/mcp-toolkit/urlelicitation/mcpgo"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/giantswarm/agent-manager/internal/agents"
	"github.com/giantswarm/agent-manager/internal/organizations"
)

// runWriteForm is runWrite without credential-api: the credential form takes
// the value. URL navigation does not confirm a save. Only the authenticated
// HTTPS save completes an operation and makes its receipt available to an
// MCP retry.
func (t *orgTools) runWriteForm(fn func(context.Context, mcp.CallToolRequest) (*organizations.ResourceResult, error)) mcpserver.ToolHandlerFunc {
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
		client := ""
		if user := agents.User(ctx); user != nil {
			client = user.ClientID
		}
		if session := mcpserver.ClientSessionFromContext(ctx); session != nil {
			client += "/" + session.SessionID()
		}
		ctx = organizations.ContextWithCredentialRequest(ctx, req.Params.Name, string(arguments), client)
		res, err := t.svc.CredentialReceipt(ctx)
		if err == nil && res == nil {
			res, err = fn(ctx, req)
		}
		if err != nil {
			return errResult(err), nil
		}
		if res.Pending {
			if response, ok := req.Params.InputResponses[credentialInputPrefix+res.ElicitationID]; ok {
				if response.DecodeFor(mcp.MethodElicitationCreate) != nil {
					return errResult(errCredentialBody), nil
				}
				if outcome, ends := credentialInputOutcome[elicitationAction(response.Elicitation)]; ends {
					operation, err := t.svc.ReadCredentialOperation(ctx, res.CredentialOperation)
					if err == nil {
						err = t.svc.CancelCredentialOperation(ctx, res.CredentialOperation, operation.Version)
					}
					if err != nil {
						return errResult(err), nil
					}
					return mcp.NewToolResultError(fmt.Sprintf("Credential input was %s; no resource was written. Do not retry unless the person asks to.", outcome)), nil
				}
			}
		}
		if res.DryRun || !urlelicitationmcpgo.SupportsURL(ctx) {
			return credentialFormResult(ctx, res)
		}
		var elicitations []mcp.ElicitationParams
		for _, c := range res.Credentials {
			if c.NeedsInput() {
				elicitations = append(elicitations, mcp.ElicitationParams{
					Mode:          mcp.ElicitationModeURL,
					Message:       credentialInputMessage(res, c),
					URL:           c.FormURL,
					ElicitationID: res.ElicitationID,
				})
				break
			}
		}
		if len(elicitations) == 0 {
			return credentialFormResult(ctx, res)
		}
		if mcp.IsModernProtocol(mcpserver.RequestProtocolVersion(ctx)) {
			// From 2026-07-28 the input request key identifies the
			// elicitation; its URL mode params carry no elicitationId.
			b := mcpserver.NewInputRequestBuilder("")
			for _, e := range elicitations {
				e.ElicitationID = ""
				b.Elicit(credentialInputPrefix+res.ElicitationID, e)
			}
			return b.ToolResult(), nil
		}
		t.watchCredentialCompletion(ctx, res)
		return nil, mcp.URLElicitationRequiredError{Elicitations: elicitations}
	}
}

func credentialInputMessage(res *organizations.ResourceResult, c organizations.Credential) string {
	if res.Kind == organizations.KindCredential {
		what := "a new value"
		if c.State == organizations.CredentialMissing {
			what = "the value"
		}
		return fmt.Sprintf("Enter %s of key %s of Secret %s in the credential UI, which lists every object that uses it.", what, c.Key, c.Secret)
	}
	return fmt.Sprintf("Enter the value of key %s of Secret %s, which %s %s uses, in the credential UI.", c.Key, c.Secret, res.Kind, res.Name)
}

// credentialFormResult is credentialResult for the credential form: it a credential write as the tools' outputSchema
// declares: the result as structuredContent and its JSON as text. From
// protocol 2025-06-18, which defines resource_link, each credential waiting
// on a value adds a link to the credential UI for a client without URL
// elicitation to offer the person.
func credentialFormResult(ctx context.Context, res *organizations.ResourceResult) (*mcp.CallToolResult, error) {
	result, err := mcp.NewToolResultJSON(res)
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("encode result: %v", err)), nil
	}
	if mcpserver.RequestProtocolVersion(ctx) < mcp.ProtocolVersion20250618 {
		return result, nil
	}
	for _, c := range res.Credentials {
		if c.FormURL != "" {
			link := mcp.NewResourceLink(c.FormURL, "credential-ui", credentialInputMessage(res, c), "text/html")
			link.Annotations = &mcp.Annotations{Audience: []mcp.Role{mcp.RoleUser}}
			result.Content = append(result.Content, link)
		}
	}
	return result, nil
}

func (h *REST) getCredential(w http.ResponseWriter, r *http.Request) {
	if h.orgs == nil {
		h.writeError(w, errOrganizationsUnsupported)
		return
	}
	q := r.URL.Query()
	public, err := publicQuery(q)
	if err != nil {
		h.writeError(w, err)
		return
	}
	res, err := h.orgs.CredentialReferences(r.Context(), r.PathValue("organization"), organizations.SpaceOf(public), r.PathValue("secret"), q.Get("kind"), q.Get("name"))
	if err != nil {
		h.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}
