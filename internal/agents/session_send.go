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

	"github.com/giantswarm/agent-manager/internal/kagent"
)

// SendMessage is the input of send_message.
type SendMessage struct {
	SessionID string `json:"sessionId"`
	// Message is the user message; it may be empty when Decision answers a
	// paused turn.
	Message string `json:"message,omitempty"`
	// RequestID makes a retried send idempotent: the same id answers the turn
	// the first attempt started and sends nothing. Empty: a new id per call.
	RequestID string `json:"requestId,omitempty"`
	// Decision answers the turn that waits for input (INPUT_REQUIRED,
	// AUTH_REQUIRED) in place of Message.
	Decision *Decision `json:"decision,omitempty"`
}

// Decision answers the HITL request a paused turn waits on (its input in
// get_session): exactly one field is set, the one its request type takes.
type Decision struct {
	// Approvals decide the tool calls of a tool_approval_request, one each.
	Approvals []ToolDecision `json:"approvals,omitempty"`
	// Answers answer the questions of an ask_user_request.
	Answers *AskUserAnswers `json:"answers,omitempty"`
	// URLElicitation answers a url_elicitation_request.
	URLElicitation *URLElicitationAnswer `json:"urlElicitation,omitempty"`
}

// ToolDecision approves or rejects one tool call of a tool_approval_request.
type ToolDecision struct {
	ID              string `json:"id"`
	Approved        bool   `json:"approved"`
	RejectionReason string `json:"rejectionReason,omitempty"`
}

// AskUserAnswers answers the ask_user_request ID: per question, in request
// order, the selected choices or free text.
type AskUserAnswers struct {
	ID      string     `json:"id"`
	Answers [][]string `json:"answers"`
}

// URLElicitationAnswer answers the url_elicitation_request ID: accept says
// the person completed the interaction at its URL; decline or cancel.
type URLElicitationAnswer struct {
	ID     string `json:"id"`
	Action string `json:"action"`
}

// URL elicitation actions, as MCP elicitation names them.
const (
	URLElicitationAccept  = "accept"
	URLElicitationDecline = "decline"
	URLElicitationCancel  = "cancel"
)

// payload is the decision as the kagent HITL extension's response.
func (d *Decision) payload() (any, error) {
	set := 0
	for _, ok := range []bool{len(d.Approvals) > 0, d.Answers != nil, d.URLElicitation != nil} {
		if ok {
			set++
		}
	}
	if set != 1 {
		return nil, invalidf("decision takes exactly one of approvals, answers and urlElicitation")
	}
	switch {
	case len(d.Approvals) > 0:
		out := kagent.ToolApprovalResponse{Type: kagent.HITLToolApprovalResponse}
		for _, a := range d.Approvals {
			if a.ID == "" {
				return nil, invalidf("decision.approvals: every approval needs the tool call's id")
			}
			out.Approvals = append(out.Approvals, kagent.ToolApproval{ID: a.ID, Approved: a.Approved, RejectionReason: a.RejectionReason})
		}
		return out, nil
	case d.Answers != nil:
		if d.Answers.ID == "" {
			return nil, invalidf("decision.answers needs the ask_user_request's id")
		}
		out := kagent.AskUserResponse{Type: kagent.HITLAskUserResponse, ID: d.Answers.ID, Answers: []kagent.AskUserAnswer{}}
		for _, a := range d.Answers.Answers {
			out.Answers = append(out.Answers, kagent.AskUserAnswer{Answer: a})
		}
		return out, nil
	default:
		e := d.URLElicitation
		if e.ID == "" {
			return nil, invalidf("decision.urlElicitation needs the url_elicitation_request's id")
		}
		switch e.Action {
		case URLElicitationAccept, URLElicitationDecline, URLElicitationCancel:
		default:
			return nil, invalidf("decision.urlElicitation.action must be one of accept, decline, cancel")
		}
		return kagent.URLElicitationResponse{Type: kagent.HITLURLElicitationResponse, ID: e.ID, Action: e.Action}, nil
	}
}

// MessageSent is the answer of send_message: the first event of the turn the
// message started or resumed (proto3 JSON of lf.a2a.v1.StreamResponse). The
// turn keeps running; its answer is read with get_session.
type MessageSent struct {
	// Organization names the organization whose agent the session is with;
	// empty for an agent of the installation's platform namespaces.
	Organization string `json:"organization,omitempty"`
	// Public: the agent is in the organization's public namespace.
	Public    bool            `json:"public,omitempty"`
	SessionID string          `json:"sessionId"`
	Turn      json.RawMessage `json:"turn"`
	// Resumed: the message answered a turn that waited for input, which runs
	// on; otherwise it started a new turn.
	Resumed bool `json:"resumed,omitempty"`
}

// summary is the decision in words, its tool calls named as the paused
// turn's request names them.
func (d *Decision) summary(paused *a2apb.Task) string {
	switch {
	case len(d.Approvals) > 0:
		names := map[string]string{}
		for _, tool := range kagent.HITLRequest(paused).GetFields()["tools"].GetListValue().GetValues() {
			fields := tool.GetStructValue().GetFields()
			names[fields["id"].GetStringValue()] = fields["name"].GetStringValue()
		}
		var approved, rejected []string
		for _, a := range d.Approvals {
			name := cmp.Or(names[a.ID], a.ID)
			switch {
			case a.Approved:
				approved = append(approved, name)
			case a.RejectionReason != "":
				rejected = append(rejected, name+": "+a.RejectionReason)
			default:
				rejected = append(rejected, name)
			}
		}
		var out []string
		if len(approved) > 0 {
			out = append(out, "Approved "+strings.Join(approved, ", ")+".")
		}
		if len(rejected) > 0 {
			out = append(out, "Rejected "+strings.Join(rejected, "; ")+".")
		}
		return strings.Join(out, " ")
	case d.Answers != nil:
		answers := make([]string, 0, len(d.Answers.Answers))
		for _, a := range d.Answers.Answers {
			answers = append(answers, strings.Join(a, ", "))
		}
		return "Answered: " + strings.Join(answers, "; ")
	default:
		switch d.URLElicitation.Action {
		case URLElicitationAccept:
			return "Sign-in completed."
		case URLElicitationDecline:
			return "Sign-in declined."
		default:
			return "Sign-in canceled."
		}
	}
}

// decisionFields name the decision field that answers a HITL request type.
// A url_elicitation_request is absent: text answers it, as kagent declines it
// with the text as the reason.
var decisionFields = map[string]string{
	kagent.HITLAskUserRequest:      "decision.answers",
	kagent.HITLToolApprovalRequest: "decision.approvals",
}

// followUpMessageIDs is the namespace of send_message's message ids: a send's
// message has the id its session and request id name, so a retry finds it.
var followUpMessageIDs = uuid.MustParse("0b6f3e42-7c1d-4a8e-9f25-6d4c2b1a9e07")

// SendMessage sends the next user message of one of the caller's sessions.
func (s *Service) SendMessage(ctx context.Context, in SendMessage) (*MessageSent, error) {
	var decision any
	if in.Decision != nil {
		if in.Message != "" {
			return nil, invalidf("message and decision exclude each other: a decision reaches the agent alone (a rejected tool call takes rejectionReason)")
		}
		var err error
		if decision, err = in.Decision.payload(); err != nil {
			return nil, err
		}
	} else if strings.TrimSpace(in.Message) == "" {
		return nil, invalidf("message is required, or decision to answer a turn that waits for input")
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
	requestID := in.RequestID
	if requestID == "" {
		requestID = uuid.NewString()
	}
	messageID := uuid.NewSHA1(followUpMessageIDs, []byte(in.SessionID+"/"+requestID)).String()
	var paused *a2apb.Task
	if n := len(turns); n > 0 {
		last := turns[n-1]
		if in.RequestID != "" {
			sent, resumed, err := s.sentTurn(ctx, sc, last.GetId(), messageID)
			if err != nil {
				return nil, fmt.Errorf("the turns of session %s could not be read to send the message once: %w", in.SessionID, kagentError(err, fmt.Sprintf("session %s", in.SessionID)))
			}
			if sent != nil {
				return s.messageSent(ctx, sc, in.SessionID, &a2apb.StreamResponse{Payload: &a2apb.StreamResponse_Task{Task: sent}}, resumed)
			}
		}
		switch last.GetStatus().GetState() {
		case a2apb.TaskState_TASK_STATE_SUBMITTED, a2apb.TaskState_TASK_STATE_WORKING:
			return nil, conflictf("the last turn of session %s (%s) is still running: poll get_session with lastTurns 1 until it is final, then send", in.SessionID, last.GetId())
		case a2apb.TaskState_TASK_STATE_INPUT_REQUIRED, a2apb.TaskState_TASK_STATE_AUTH_REQUIRED:
			paused = last
		}
	}
	if paused != nil && decision == nil {
		if field, ok := decisionFields[kagent.HITLRequestType(paused)]; ok {
			return nil, invalidf("turn %s of session %s waits on a %s (its input in get_session): answer it with %s", paused.GetId(), in.SessionID, kagent.HITLRequestType(paused), field)
		}
	}
	if paused == nil && decision != nil {
		return nil, invalidf("no turn of session %s waits for input: send a message instead of a decision", in.SessionID)
	}
	msg := kagent.Message{
		ContextID: sc.contextID,
		MessageID: messageID,
		Text:      in.Message,
		HITL:      decision,
	}
	if paused != nil {
		msg.TaskID = paused.GetId()
	}
	if decision != nil {
		// A2A refuses a message without parts; kagent hands the runtime the
		// decision and keeps this text in the transcript.
		msg.Text = in.Decision.summary(paused)
	}
	turn, err := s.cfg.Sessions.SendMessage(ctx, sc.token, sc.agent, msg)
	if err != nil {
		return nil, kagentError(err, fmt.Sprintf("session %s", in.SessionID))
	}
	s.log.InfoContext(ctx, "message sent", UserAttr(ctx), "agent", sc.agent.Tenant(), "session", in.SessionID, "resumed", paused != nil)
	return s.messageSent(ctx, sc, in.SessionID, turn, paused != nil)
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
// artifacts, when it carries the message messageID (a retry of a send whose
// answer was lost), nil otherwise. A resumed task holds a decision as its
// status message until its status changes, then in its history. resumed
// says the message answered the task rather than starting it.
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
