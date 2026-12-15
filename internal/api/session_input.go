package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/giantswarm/agent-manager/internal/agents"
)

// turnInputKey is the inputRequests key of the form that asks the person for
// a paused turn's input.
const turnInputKey = "turn_input"

// turnInputState is the requestState of that form: the input it asks for.
// It needs no seal: AnswerTurn sends an answer only to the input the
// caller's own session waits on now, read as the caller.
type turnInputState struct {
	TaskID  string `json:"task"`
	InputID string `json:"input"`
}

func (t *tools) sendSessionMessage(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var in agents.SendSessionMessage
	if err := req.BindArguments(&in); err != nil {
		return errResult(fmt.Errorf("%w: %v", agents.ErrInvalid, err)), nil
	}
	if in.Message != "" {
		res, err := t.svc.SendSessionMessage(ctx, in)
		if err != nil {
			return errResult(err), nil
		}
		return jsonResult(res)
	}
	if state, ok := decodeTurnInputState(req.Params.RequestState); ok {
		if answer := mcpserver.ElicitationResponse(req.Params.InputResponses, turnInputKey); answer != nil {
			return t.answerTurn(ctx, in.SessionID, state, answer)
		}
	}
	input, err := t.svc.TurnInput(ctx, in.SessionID)
	if err != nil {
		return errResult(err), nil
	}
	form, err := input.Form()
	if err != nil {
		return errResult(err), nil
	}
	if !supportsFormElicitation(ctx) {
		return errResult(fmt.Errorf("%w: turn %s of session %s waits for the person's input (%s), which send_session_message asks for with a form elicitation, and this client declares none", agents.ErrUnsupported, input.TaskID, input.SessionID, input.Type)), nil
	}
	state, err := json.Marshal(turnInputState{TaskID: input.TaskID, InputID: input.InputID})
	if err != nil {
		return nil, err
	}
	return mcpserver.NewInputRequestBuilder(base64.RawURLEncoding.EncodeToString(state)).
		Elicit(turnInputKey, mcp.ElicitationParams{Mode: mcp.ElicitationModeForm, Message: form.Message, RequestedSchema: form.Schema}).
		ToolResult(), nil
}

// answerTurn sends the person's accepted answer; a declined or cancelled
// form sends nothing.
func (t *tools) answerTurn(ctx context.Context, sessionID string, state turnInputState, answer *mcp.ElicitationResult) (*mcp.CallToolResult, error) {
	if answer.Action != mcp.ElicitationResponseActionAccept {
		return mcp.NewToolResultError(fmt.Sprintf("The person answered %s: nothing was sent, and turn %s of session %s still waits for their input. Do not retry unless the person asks to.", answer.Action, state.TaskID, sessionID)), nil
	}
	content, _ := answer.Content.(map[string]any)
	res, err := t.svc.AnswerTurn(ctx, agents.TurnAnswer{SessionID: sessionID, TaskID: state.TaskID, InputID: state.InputID, Content: content})
	if err != nil {
		return errResult(err), nil
	}
	return jsonResult(res)
}

func decodeTurnInputState(raw string) (turnInputState, bool) {
	var state turnInputState
	data, err := base64.RawURLEncoding.DecodeString(raw)
	if raw == "" || err != nil || json.Unmarshal(data, &state) != nil || state.TaskID == "" {
		return turnInputState{}, false
	}
	return state, true
}

// supportsFormElicitation reports whether the caller declared form mode
// elicitation (an elicitation capability without url only means form): in
// the request from 2026-07-28, at initialize before.
func supportsFormElicitation(ctx context.Context) bool {
	var capabilities *mcp.ClientCapabilities
	if info := mcpserver.RequestProtocolInfoFromContext(ctx); info != nil && info.Modern {
		capabilities = info.ClientCapabilities
	} else if session, ok := mcpserver.ClientSessionFromContext(ctx).(mcpserver.SessionWithClientInfo); ok {
		declared := session.GetClientCapabilities()
		capabilities = &declared
	}
	if capabilities == nil || capabilities.Elicitation == nil {
		return false
	}
	return capabilities.Elicitation.Form != nil || capabilities.Elicitation.URL == nil
}
