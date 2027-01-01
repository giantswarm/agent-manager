package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/giantswarm/mcp-toolkit/urlelicitation"
	urlelicitationmcpgo "github.com/giantswarm/mcp-toolkit/urlelicitation/mcpgo"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/giantswarm/agent-manager/internal/agents"
)

// sourceConnectKey is the input request key of the URL elicitation asking the
// person to connect their Git host account to skill-manager.
const sourceConnectKey = "skill_manager_connect"

// sourceConnectMessage is what the person is asked; the link goes only in
// the elicitation's url.
const sourceConnectMessage = "skill-manager reads this private skill or plugin repository as you, with your account on its Git host. Connect that account to skill-manager, then continue."

// sourceConnectOutcome words each answer that ends the call without running it.
var sourceConnectOutcome = map[mcp.ElicitationResponseAction]string{
	mcp.ElicitationResponseActionDecline: "declined",
	mcp.ElicitationResponseActionCancel:  "cancelled",
}

// connecting runs a tool that reads skill and plugin sources through
// skill-manager as the caller. A 2026-07-28 retry that answers the
// connection with decline or cancel ends the call before anything is read or
// written. A retry that accepts runs the tool again from its arguments as the
// person the requestState was sealed for: skill-manager checks the sources
// again with that person's own grant, and asks again while it has none.
func (t *tools) connecting(next mcpserver.ToolHandlerFunc) mcpserver.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		user := agents.User(ctx)
		if t.elicitor == nil || user == nil {
			return next(ctx, req)
		}
		answer, err := t.elicitor.Result(ctx, req, user)
		if err != nil {
			return nil, err
		}
		if answer != nil && answer.Key == sourceConnectKey && answer.Action != mcp.ElicitationResponseActionAccept {
			return mcp.NewToolResultError(fmt.Sprintf("Connecting your Git host account to skill-manager was %s; nothing was checked or written. Do not retry unless the person asks to.", sourceConnectOutcome[answer.Action])), nil
		}
		return next(ctx, req)
	}
}

// sourceFailure answers a failed call of a connecting tool. When
// skill-manager asks the person to connect an account to it and the caller
// declared URL mode elicitation, the answer is that elicitation: the
// connect link is bound to the person and goes only in the elicitation's
// url, never in a tool result, which reaches the model. Any other caller, a
// grant muster keeps, or a server without a requestState key gets the
// established grant_required answer naming the App, without the link, as
// does a link the elicitation cannot carry.
func (t *tools) sourceFailure(ctx context.Context, req mcp.CallToolRequest, err error) (*mcp.CallToolResult, error) {
	grant, ok := errors.AsType[*agents.GrantRequiredError](err)
	user := agents.User(ctx)
	if !ok || grant.ConnectURL == "" || t.elicitor == nil || user == nil || !urlelicitationmcpgo.SupportsURL(ctx) {
		return errResult(err), nil
	}
	res, elicitErr := t.elicitor.Elicit(ctx, req, user, urlelicitation.URLParams{Key: sourceConnectKey, Message: sourceConnectMessage, URL: grant.ConnectURL}, nil)
	if elicitErr != nil {
		if _, required := errors.AsType[mcp.URLElicitationRequiredError](elicitErr); required {
			return nil, elicitErr
		}
		// The library's error can quote the link (one it refuses, such as a
		// non-https one): the log gets the error's kind alone, the caller
		// the established grant_required answer without the link.
		t.logger().ErrorContext(ctx, "skill-manager connect URL elicitation failed", agents.UserAttr(ctx), slog.String("error_type", fmt.Sprintf("%T", elicitErr)))
		return errResult(err), nil
	}
	return res, nil
}

func (t *tools) logger() *slog.Logger {
	if t.log != nil {
		return t.log
	}
	return slog.Default()
}
