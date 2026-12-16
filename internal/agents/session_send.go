package agents

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	a2apb "github.com/a2aproject/a2a-go/v2/a2apb/v1"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/giantswarm/agent-manager/internal/kagent"
)

// SendSessionMessage is the input of send_session_message with a message.
type SendSessionMessage struct {
	SessionID string `json:"sessionId"`
	Message   string `json:"message,omitempty"`
	// RequestID makes a retried send idempotent: the same id answers the turn
	// the first attempt started and sends nothing. Empty: a new id per call.
	RequestID string `json:"requestId,omitempty"`
}

// MessageSent is the answer of send_session_message: the first event of the
// turn the message started or resumed (proto3 JSON of
// lf.a2a.v1.StreamResponse). The turn keeps running; its answer is read with
// get_session.
type MessageSent struct {
	// Organization names the organization whose agent the session is with;
	// empty for an agent of the installation's platform namespaces.
	Organization string `json:"organization,omitempty"`
	// Public: the agent is in the organization's public namespace.
	Public    bool            `json:"public,omitempty"`
	SessionID string          `json:"sessionId"`
	Turn      json.RawMessage `json:"turn"`
	// Resumed: the person's answer resumed a turn that waited for input;
	// otherwise the message started a new turn.
	Resumed bool `json:"resumed,omitempty"`
}

// TurnInput is the HITL request the last turn of a session waits on, for the
// person to answer.
type TurnInput struct {
	SessionID string
	// Agent is the name of the session's agent.
	Agent  string
	TaskID string
	// InputID names the request within the turn: an answer to another
	// request of the same turn is refused.
	InputID string
	// Type is the request's type, such as ask_user_request.
	Type    string
	request *structpb.Struct
}

// InputForm is a form elicitation of a TurnInput: a message and the flat
// JSON Schema MCP form elicitation takes.
type InputForm struct {
	Message string
	Schema  map[string]any
}

// TurnAnswer is the person's answer to a TurnInput: the content of the
// accepted InputForm.
type TurnAnswer struct {
	SessionID string
	TaskID    string
	InputID   string
	Content   map[string]any
}

// followUpMessageIDs is the namespace of send_session_message's message ids:
// a message has the id its session and request id name, an answer the id its
// session, turn and input name, so a retry finds it.
var followUpMessageIDs = uuid.MustParse("0b6f3e42-7c1d-4a8e-9f25-6d4c2b1a9e07")

// rejectionReasonField is the field of a tool approval form that carries the
// reason given with each rejected call.
const rejectionReasonField = "reason"

// SendSessionMessage sends the next user message of one of the caller's
// sessions as a new turn.
func (s *Service) SendSessionMessage(ctx context.Context, in SendSessionMessage) (*MessageSent, error) {
	if strings.TrimSpace(in.Message) == "" {
		return nil, invalidf("message is required")
	}
	if utf8.RuneCountInString(in.Message) > MaxSessionMessageLength {
		return nil, invalidf("message is longer than %d characters", MaxSessionMessageLength)
	}
	if len(in.RequestID) > maxRequestIDLength {
		return nil, invalidf("requestId is longer than %d characters", maxRequestIDLength)
	}
	sc, err := s.readSession(ctx, in.SessionID)
	if err != nil {
		return nil, err
	}
	turns, err := s.listTurns(ctx, sc, in.SessionID)
	if err != nil {
		return nil, err
	}
	requestID := cmp.Or(in.RequestID, uuid.NewString())
	messageID := uuid.NewSHA1(followUpMessageIDs, []byte(in.SessionID+"/"+requestID)).String()
	if n := len(turns); n > 0 {
		last := turns[n-1]
		if in.RequestID != "" {
			if out, err := s.resent(ctx, sc, in.SessionID, last.GetId(), messageID); out != nil || err != nil {
				return out, err
			}
		}
		switch last.GetStatus().GetState() {
		case a2apb.TaskState_TASK_STATE_SUBMITTED, a2apb.TaskState_TASK_STATE_WORKING:
			return nil, stillRunning(in.SessionID, last)
		case a2apb.TaskState_TASK_STATE_INPUT_REQUIRED, a2apb.TaskState_TASK_STATE_AUTH_REQUIRED:
			return nil, invalidf("turn %s of session %s waits for the person's input (%s): call send_session_message without message to ask them", last.GetId(), in.SessionID, kagent.HITLRequestType(last))
		}
	}
	return s.send(ctx, sc, in.SessionID, kagent.Message{ContextID: sc.contextID, MessageID: messageID, Text: in.Message})
}

// TurnInput is what the last turn of one of the caller's sessions waits on.
func (s *Service) TurnInput(ctx context.Context, sessionID string) (*TurnInput, error) {
	sc, err := s.readSession(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	turns, err := s.listTurns(ctx, sc, sessionID)
	if err != nil {
		return nil, err
	}
	if len(turns) > 0 {
		last := turns[len(turns)-1]
		switch last.GetStatus().GetState() {
		case a2apb.TaskState_TASK_STATE_SUBMITTED, a2apb.TaskState_TASK_STATE_WORKING:
			return nil, stillRunning(sessionID, last)
		case a2apb.TaskState_TASK_STATE_INPUT_REQUIRED, a2apb.TaskState_TASK_STATE_AUTH_REQUIRED:
			return turnInput(sessionID, sc.agent.Name, last), nil
		}
	}
	return nil, invalidf("no turn of session %s waits for input: message is required", sessionID)
}

// AnswerTurn sends the person's answer to the input the last turn of one of
// their sessions waits on, which resumes that turn.
func (s *Service) AnswerTurn(ctx context.Context, in TurnAnswer) (*MessageSent, error) {
	sc, err := s.readSession(ctx, in.SessionID)
	if err != nil {
		return nil, err
	}
	turns, err := s.listTurns(ctx, sc, in.SessionID)
	if err != nil {
		return nil, err
	}
	messageID := uuid.NewSHA1(followUpMessageIDs, []byte(in.SessionID+"/"+in.TaskID+"/"+in.InputID)).String()
	var input *TurnInput
	if n := len(turns); n > 0 {
		last := turns[n-1]
		if last.GetId() == in.TaskID {
			if out, err := s.resent(ctx, sc, in.SessionID, last.GetId(), messageID); out != nil || err != nil {
				return out, err
			}
		}
		switch last.GetStatus().GetState() {
		case a2apb.TaskState_TASK_STATE_INPUT_REQUIRED, a2apb.TaskState_TASK_STATE_AUTH_REQUIRED:
			input = turnInput(in.SessionID, sc.agent.Name, last)
		}
	}
	if input == nil || input.TaskID != in.TaskID || input.InputID != in.InputID {
		return nil, conflictf("session %s no longer waits on the input that was answered (turn %s): call send_session_message again to see what it waits on", in.SessionID, in.TaskID)
	}
	decision, text, err := input.decision(in.Content)
	if err != nil {
		return nil, err
	}
	return s.send(ctx, sc, in.SessionID, kagent.Message{
		ContextID: sc.contextID,
		MessageID: messageID,
		TaskID:    in.TaskID,
		// A2A refuses a message without parts; kagent hands the runtime the
		// decision and keeps this text in the transcript.
		Text: text,
		HITL: decision,
	})
}

func stillRunning(sessionID string, last *a2apb.Task) error {
	return conflictf("the last turn of session %s (%s) is still running: poll get_session with lastTurns 1 until it is final, then send", sessionID, last.GetId())
}

// send sends m and answers with the first event of its turn.
func (s *Service) send(ctx context.Context, sc *sessionRef, sessionID string, m kagent.Message) (*MessageSent, error) {
	turn, err := s.cfg.Sessions.SendMessage(ctx, sc.token, sc.agent, m)
	if err != nil {
		return nil, kagentError(err, fmt.Sprintf("session %s", sessionID))
	}
	resumed := m.TaskID != ""
	s.log.InfoContext(ctx, "message sent", UserAttr(ctx), "agent", sc.agent.Tenant(), "session", sessionID, "resumed", resumed)
	return s.messageSent(ctx, sc, sessionID, turn, resumed)
}

// resent is the answer of a send whose message messageID the turn taskID
// already carries (a retry of a send whose answer was lost), nil otherwise.
func (s *Service) resent(ctx context.Context, sc *sessionRef, sessionID, taskID, messageID string) (*MessageSent, error) {
	task, resumed, err := s.sentTurn(ctx, sc, taskID, messageID)
	if err != nil {
		return nil, fmt.Errorf("the turns of session %s could not be read to send the message once: %w", sessionID, kagentError(err, fmt.Sprintf("session %s", sessionID)))
	}
	if task == nil {
		return nil, nil
	}
	return s.messageSent(ctx, sc, sessionID, &a2apb.StreamResponse{Payload: &a2apb.StreamResponse_Task{Task: task}}, resumed)
}

// messageSent is the answer of a send: turn is the first event of its turn.
func (s *Service) messageSent(ctx context.Context, sc *sessionRef, sessionID string, turn *a2apb.StreamResponse, resumed bool) (*MessageSent, error) {
	organization, public := s.namespaceOrganization(ctx, sc.agent.Namespace)
	out := &MessageSent{Organization: organization, Public: public, SessionID: sessionID, Resumed: resumed}
	var err error
	if out.Turn, err = marshalProto(turn); err != nil {
		return nil, err
	}
	return out, nil
}

// sentTurn is the task taskID, in its latest state without its messages and
// artifacts, when it carries the message messageID, nil otherwise. A resumed
// task holds the answer as its status message until its status changes, then
// in its history. resumed says the message answered the task rather than
// starting it.
func (s *Service) sentTurn(ctx context.Context, sc *sessionRef, taskID, messageID string) (*a2apb.Task, bool, error) {
	task, err := s.cfg.Sessions.GetSessionTask(ctx, sc.token, sc.agent, taskID)
	if err != nil {
		return nil, false, err
	}
	index := slices.IndexFunc(task.GetHistory(), func(m *a2apb.Message) bool { return m.GetMessageId() == messageID })
	inStatus := task.GetStatus().GetMessage().GetMessageId() == messageID
	if index < 0 && !inStatus {
		return nil, false, nil
	}
	task.History, task.Artifacts = nil, nil
	if task.Status != nil {
		task.Status.Message = nil
	}
	return task, index != 0, nil
}

func turnInput(sessionID, agent string, task *a2apb.Task) *TurnInput {
	request := kagent.HITLRequest(task)
	fields := request.GetFields()
	in := &TurnInput{SessionID: sessionID, Agent: agent, TaskID: task.GetId(), Type: fields["type"].GetStringValue(), request: request}
	if in.Type == kagent.HITLToolApprovalRequest {
		var ids []string
		for _, tool := range in.tools() {
			ids = append(ids, tool.id)
		}
		in.InputID = strings.Join(ids, ",")
	} else {
		in.InputID = fields["id"].GetStringValue()
	}
	return in
}

type question struct {
	text     string
	choices  []string
	multiple bool
}

type approvalCall struct {
	id, name, args string
}

func (in *TurnInput) questions() []question {
	var out []question
	for _, v := range in.request.GetFields()["questions"].GetListValue().GetValues() {
		fields := v.GetStructValue().GetFields()
		q := question{text: fields["question"].GetStringValue(), multiple: fields["multiple"].GetBoolValue()}
		for _, c := range fields["choices"].GetListValue().GetValues() {
			q.choices = append(q.choices, c.GetStringValue())
		}
		out = append(out, q)
	}
	return out
}

func (in *TurnInput) tools() []approvalCall {
	var out []approvalCall
	for _, v := range in.request.GetFields()["tools"].GetListValue().GetValues() {
		fields := v.GetStructValue().GetFields()
		args := ""
		if a := fields["args"]; a != nil {
			data, _ := a.MarshalJSON()
			args = string(data)
		}
		out = append(out, approvalCall{id: fields["id"].GetStringValue(), name: fields["name"].GetStringValue(), args: args})
	}
	return out
}

// maxArgsDescription bounds the arguments a tool approval form shows per
// call, in characters.
const maxArgsDescription = 1000

// Form is the form that asks the person for the input. A sign-in
// (url_elicitation_request) is not answered here.
func (in *TurnInput) Form() (*InputForm, error) {
	properties := map[string]any{}
	var required []string
	switch in.Type {
	case kagent.HITLAskUserRequest:
		for i, q := range in.questions() {
			key := fmt.Sprintf("q%d", i+1)
			property := map[string]any{"type": "string", "title": q.text}
			switch {
			case len(q.choices) > 0 && q.multiple:
				property = map[string]any{"type": "array", "title": q.text, "items": map[string]any{"type": "string", "enum": q.choices}}
			case len(q.choices) > 0:
				property["enum"] = q.choices
			}
			properties[key] = property
			required = append(required, key)
		}
		return &InputForm{Message: fmt.Sprintf("Agent %s asks you (session %s).", in.Agent, in.SessionID), Schema: formSchema(properties, required)}, nil
	case kagent.HITLToolApprovalRequest:
		tools := in.tools()
		for i, tool := range tools {
			key := fmt.Sprintf("tool%d", i+1)
			args := tool.args
			if utf8.RuneCountInString(args) > maxArgsDescription {
				args = string([]rune(args)[:maxArgsDescription]) + "…"
			}
			properties[key] = map[string]any{"type": "boolean", "title": "Run " + tool.name + "?", "description": args, "default": false}
			required = append(required, key)
		}
		properties[rejectionReasonField] = map[string]any{"type": "string", "title": "Reason for a rejection", "description": "Passed to the agent with each rejected call."}
		return &InputForm{Message: fmt.Sprintf("Agent %s asks you to approve %d tool call(s) (session %s).", in.Agent, len(tools), in.SessionID), Schema: formSchema(properties, required)}, nil
	default:
		return nil, fmt.Errorf("%w: turn %s of session %s waits on a %s, which send_session_message cannot answer", ErrUnsupported, in.TaskID, in.SessionID, cmp.Or(in.Type, "request of unknown type"))
	}
}

func formSchema(properties map[string]any, required []string) map[string]any {
	return map[string]any{"type": "object", "properties": properties, "required": required}
}

// decision is the answer content as the kagent HITL extension's response,
// and in words. A tool call is approved only by true.
func (in *TurnInput) decision(content map[string]any) (any, string, error) {
	switch in.Type {
	case kagent.HITLAskUserRequest:
		out := kagent.AskUserResponse{Type: kagent.HITLAskUserResponse, ID: in.InputID, Answers: []kagent.AskUserAnswer{}}
		var words []string
		for i := range in.questions() {
			var answer []string
			switch v := content[fmt.Sprintf("q%d", i+1)].(type) {
			case string:
				if strings.TrimSpace(v) != "" {
					answer = []string{v}
				}
			case []any:
				for _, item := range v {
					if s, ok := item.(string); ok {
						answer = append(answer, s)
					}
				}
			}
			if len(answer) == 0 {
				return nil, "", invalidf("the answer to question %d is missing", i+1)
			}
			out.Answers = append(out.Answers, kagent.AskUserAnswer{Answer: answer})
			words = append(words, strings.Join(answer, ", "))
		}
		return out, "Answered: " + strings.Join(words, "; "), nil
	case kagent.HITLToolApprovalRequest:
		reason, _ := content[rejectionReasonField].(string)
		out := kagent.ToolApprovalResponse{Type: kagent.HITLToolApprovalResponse}
		var approved, rejected []string
		for i, tool := range in.tools() {
			ok, _ := content[fmt.Sprintf("tool%d", i+1)].(bool)
			a := kagent.ToolApproval{ID: tool.id, Approved: ok}
			switch {
			case ok:
				approved = append(approved, tool.name)
			case reason != "":
				a.RejectionReason = reason
				rejected = append(rejected, tool.name+": "+reason)
			default:
				rejected = append(rejected, tool.name)
			}
			out.Approvals = append(out.Approvals, a)
		}
		var words []string
		if len(approved) > 0 {
			words = append(words, "Approved "+strings.Join(approved, ", ")+".")
		}
		if len(rejected) > 0 {
			words = append(words, "Rejected "+strings.Join(rejected, "; ")+".")
		}
		return out, strings.Join(words, " "), nil
	default:
		_, err := in.Form()
		return nil, "", err
	}
}
