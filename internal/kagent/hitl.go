package kagent

import (
	"encoding/json"
	"fmt"

	a2apb "github.com/a2aproject/a2a-go/v2/a2apb/v1"
	"google.golang.org/protobuf/types/known/structpb"
)

// The payload types of the kagent HITL A2A extension
// (https://kagent.dev/extensions/hitl/v1, kagent go/api/a2a/hitl.go): a
// paused task's status message carries a request, the message that resumes
// it the matching response. These are wire shapes only: the controller
// checks that a response answers the request it pauses on.
const (
	HITLToolApprovalRequest    = "tool_approval_request"
	HITLToolApprovalResponse   = "tool_approval_response"
	HITLAskUserRequest         = "ask_user_request"
	HITLAskUserResponse        = "ask_user_response"
	HITLURLElicitationRequest  = "url_elicitation_request"
	HITLURLElicitationResponse = "url_elicitation_response"
)

// ToolApproval decides one tool call of a tool_approval_request.
type ToolApproval struct {
	ID              string `json:"id"`
	Approved        bool   `json:"approved"`
	RejectionReason string `json:"rejection_reason,omitempty"`
}

// ToolApprovalResponse decides every tool call of a tool_approval_request.
type ToolApprovalResponse struct {
	Type      string         `json:"type"`
	Approvals []ToolApproval `json:"approvals"`
}

// AskUserAnswer is the selections for one question, in request order.
type AskUserAnswer struct {
	Answer []string `json:"answer"`
}

// AskUserResponse answers the questions of the ask_user_request ID.
type AskUserResponse struct {
	Type    string          `json:"type"`
	ID      string          `json:"id"`
	Answers []AskUserAnswer `json:"answers"`
}

// URLElicitationResponse answers the url_elicitation_request ID: accept
// means the person completed the interaction at its URL.
type URLElicitationResponse struct {
	Type   string `json:"type"`
	ID     string `json:"id"`
	Action string `json:"action"`
}

// HITLRequest is the HITL request a paused task's status message carries
// (metadata under the extension's URI), raw, nil when it carries none.
func HITLRequest(task *a2apb.Task) *structpb.Struct {
	return task.GetStatus().GetMessage().GetMetadata().GetFields()[hitlExtensionURI].GetStructValue()
}

// HITLRequestType is the type of the HITL request a paused task carries, ""
// when it carries none.
func HITLRequestType(task *a2apb.Task) string {
	return HITLRequest(task).GetFields()["type"].GetStringValue()
}

// hitlPayload is v, a JSON object, as a protobuf Struct.
func hitlPayload(v any) (*structpb.Struct, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("encode HITL decision: %w", err)
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("HITL decision is not a JSON object: %w", err)
	}
	return structpb.NewStruct(m)
}
