package agents

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	a2apb "github.com/a2aproject/a2a-go/v2/a2apb/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"google.golang.org/protobuf/types/known/structpb"

	"github.com/giantswarm/agent-manager/internal/idtoken"
)

const hitlURI = "https://kagent.dev/extensions/hitl/v1"

// pausedOn is a task paused in state on a HITL request, carried in its
// status message as kagent carries it.
func pausedOn(id string, state a2apb.TaskState, request map[string]any) *a2apb.Task {
	task := taskOf(id, state, "I need to know something", userSays("deploy it"))
	payload, err := structpb.NewStruct(request)
	if err != nil {
		panic(err)
	}
	task.Status.Message.Metadata = &structpb.Struct{Fields: map[string]*structpb.Value{hitlURI: structpb.NewStructValue(payload)}}
	task.Status.Message.Extensions = []string{hitlURI}
	return task
}

var askWhere = map[string]any{"type": "ask_user_request", "id": "ask-1", "questions": []any{
	map[string]any{"question": "Which cluster?", "choices": []any{"staging", "production"}, "multiple": false},
}}

var askThree = map[string]any{"type": "ask_user_request", "id": "ask-3", "questions": []any{
	map[string]any{"question": "Which cluster?", "choices": []any{"staging", "production"}, "multiple": false},
	map[string]any{"question": "Which namespaces?", "choices": []any{"kube-system", "default"}, "multiple": true},
	map[string]any{"question": "Why?"},
}}

var approveTwo = map[string]any{"type": "tool_approval_request", "tools": []any{
	map[string]any{"id": "c1", "call_id": "call-1", "name": "x_github_merge_pull_request", "args": map[string]any{"number": 7}},
	map[string]any{"id": "c2", "call_id": "call-2", "name": "x_github_delete_branch", "args": map[string]any{"branch": "main"}},
}}

var signIn = map[string]any{"type": "url_elicitation_request", "id": "e-1", "server": "github", "url": "https://example.com/login"}

// sentTurn is the task of a MessageSent's turn.
func sentTurn(t *testing.T, sent *MessageSent) (id, state string) {
	t.Helper()
	var turn struct {
		Task struct {
			ID     string `json:"id"`
			Status struct {
				State string `json:"state"`
			} `json:"status"`
		} `json:"task"`
	}
	require.NoError(t, json.Unmarshal(sent.Turn, &turn))
	return turn.Task.ID, turn.Task.Status.State
}

// sent is the message the controller received in the i-th send.
func sent(t *testing.T, calls []any, i int) *a2apb.Message {
	t.Helper()
	require.Greater(t, len(calls), i)
	return calls[i].(*a2apb.SendMessageRequest).GetMessage()
}

func TestSendSessionMessageAfterAFinishedTurnStartsTheNextTurn(t *testing.T) {
	svc, ctrl := newSessionFixture(t)
	ctx := idtoken.ContextWith(t.Context(), callerToken)
	s := ctrl.AddSession("kagent", "sre", taskOf("task-0", a2apb.TaskState_TASK_STATE_COMPLETED, "all good", userSays("check pods")))

	out, err := svc.SendSessionMessage(ctx, SendSessionMessage{SessionID: s.GetId(), Message: "and the nodes?"})
	require.NoError(t, err)
	assert.Equal(t, s.GetId(), out.SessionID)
	assert.False(t, out.Resumed)
	id, state := sentTurn(t, out)
	assert.NotEqual(t, "task-0", id, "a new turn")
	assert.Equal(t, "TASK_STATE_SUBMITTED", state)

	sends := methodCalls(ctrl, "SendStreamingMessage")
	require.Len(t, sends, 1)
	msg := sent(t, sends, 0)
	assert.Equal(t, "kagent/sre", sends[0].(*a2apb.SendMessageRequest).GetTenant())
	assert.Equal(t, s.GetContextId(), msg.GetContextId())
	assert.Empty(t, msg.GetTaskId())
	assert.Equal(t, "and the nodes?", msg.GetParts()[0].GetText())
	assert.Empty(t, msg.GetExtensions())
	assert.Len(t, ctrl.Tasks(s.GetContextId()), 2)
}

func TestSendSessionMessageWhileTheLastTurnRunsIsRefused(t *testing.T) {
	svc, ctrl := newSessionFixture(t)
	ctx := idtoken.ContextWith(t.Context(), callerToken)
	for _, state := range []a2apb.TaskState{a2apb.TaskState_TASK_STATE_SUBMITTED, a2apb.TaskState_TASK_STATE_WORKING} {
		s := ctrl.AddSession("kagent", "sre", taskOf("task-0", a2apb.TaskState_TASK_STATE_COMPLETED, "done"), taskOf("task-1", state, ""))

		_, err := svc.SendSessionMessage(ctx, SendSessionMessage{SessionID: s.GetId(), Message: "hurry up"})
		require.ErrorIs(t, err, ErrConflict, state.String())
		assert.Contains(t, err.Error(), "get_session")
		assert.Len(t, ctrl.Tasks(s.GetContextId()), 2, "no turn was started")
	}
	assert.Empty(t, methodCalls(ctrl, "SendStreamingMessage"))
}

// Text never answers a paused turn: the person answers it.
func TestSendSessionMessageOnAPausedTurnIsRefused(t *testing.T) {
	svc, ctrl := newSessionFixture(t)
	ctx := idtoken.ContextWith(t.Context(), callerToken)
	for _, request := range []map[string]any{askWhere, approveTwo, signIn} {
		s := ctrl.AddSession("kagent", "sre", pausedOn("task-0", a2apb.TaskState_TASK_STATE_INPUT_REQUIRED, request))
		_, err := svc.SendSessionMessage(ctx, SendSessionMessage{SessionID: s.GetId(), Message: "staging"})
		require.ErrorIs(t, err, ErrInvalid, request["type"])
		assert.Contains(t, err.Error(), request["type"])
		assert.Contains(t, err.Error(), "without message")
	}
	assert.Empty(t, methodCalls(ctrl, "SendStreamingMessage"))
}

func TestSendSessionMessageArgumentsAreChecked(t *testing.T) {
	svc, ctrl := newSessionFixture(t)
	ctx := idtoken.ContextWith(t.Context(), callerToken)
	done := ctrl.AddSession("kagent", "sre", taskOf("task-0", a2apb.TaskState_TASK_STATE_COMPLETED, "done"))
	for name, in := range map[string]SendSessionMessage{
		"no session":      {Message: "hi"},
		"no message":      {SessionID: done.GetId()},
		"blank message":   {SessionID: done.GetId(), Message: " "},
		"long message":    {SessionID: done.GetId(), Message: strings.Repeat("x", MaxSessionMessageLength+1)},
		"long request id": {SessionID: done.GetId(), Message: "hi", RequestID: strings.Repeat("r", 129)},
	} {
		_, err := svc.SendSessionMessage(ctx, in)
		require.ErrorIs(t, err, ErrInvalid, name)
	}
	assert.Empty(t, methodCalls(ctrl, "SendStreamingMessage"))
}

func TestSendSessionMessageRetrySendsOnce(t *testing.T) {
	for name, long := range map[string]bool{"after the turn": false, "while the turn runs": true} {
		t.Run(name, func(t *testing.T) {
			svc, ctrl := newSessionFixture(t)
			ctx := idtoken.ContextWith(t.Context(), callerToken)
			ctrl.LongTurns = long
			done := ctrl.AddSession("kagent", "sre", taskOf("task-0", a2apb.TaskState_TASK_STATE_COMPLETED, "done"))
			in := SendSessionMessage{SessionID: done.GetId(), Message: "next", RequestID: "req-1"}

			first, err := svc.SendSessionMessage(ctx, in)
			require.NoError(t, err)
			again, err := svc.SendSessionMessage(ctx, in)
			require.NoError(t, err, "the retry answers the turn the first attempt started, not conflict")
			firstID, _ := sentTurn(t, first)
			againID, _ := sentTurn(t, again)
			assert.Equal(t, firstID, againID)
			assert.False(t, again.Resumed)
			assert.NotContains(t, string(again.Turn), `"history"`, "without the conversation")
			assert.Len(t, methodCalls(ctrl, "SendStreamingMessage"), 1, "sent once")
			assert.Len(t, ctrl.Tasks(done.GetContextId()), 2)
		})
	}
}

func TestTurnInputAsksTheQuestionsAsAForm(t *testing.T) {
	svc, ctrl := newSessionFixture(t)
	ctx := idtoken.ContextWith(t.Context(), callerToken)
	s := ctrl.AddSession("kagent", "sre", pausedOn("task-0", a2apb.TaskState_TASK_STATE_INPUT_REQUIRED, askThree))

	in, err := svc.TurnInput(ctx, s.GetId())
	require.NoError(t, err)
	assert.Equal(t, "task-0", in.TaskID)
	assert.Equal(t, "ask-3", in.InputID)
	assert.Equal(t, "ask_user_request", in.Type)
	form, err := in.Form()
	require.NoError(t, err)
	assert.Contains(t, form.Message, "sre")
	schema, err := json.Marshal(form.Schema)
	require.NoError(t, err)
	assert.JSONEq(t, `{"type": "object", "required": ["q1", "q2", "q3"], "properties": {
		"q1": {"type": "string", "title": "Which cluster?", "enum": ["staging", "production"]},
		"q2": {"type": "array", "title": "Which namespaces?", "items": {"type": "string", "enum": ["kube-system", "default"]}},
		"q3": {"type": "string", "title": "Why?"}
	}}`, string(schema))
}

func TestTurnInputAsksToApproveEachToolCall(t *testing.T) {
	svc, ctrl := newSessionFixture(t)
	ctx := idtoken.ContextWith(t.Context(), callerToken)
	s := ctrl.AddSession("kagent", "sre", pausedOn("task-0", a2apb.TaskState_TASK_STATE_INPUT_REQUIRED, approveTwo))

	in, err := svc.TurnInput(ctx, s.GetId())
	require.NoError(t, err)
	assert.Equal(t, "c1,c2", in.InputID)
	form, err := in.Form()
	require.NoError(t, err)
	assert.Contains(t, form.Message, "sre")
	schema, err := json.Marshal(form.Schema)
	require.NoError(t, err)
	assert.JSONEq(t, `{"type": "object", "required": ["tool1", "tool2"], "properties": {
		"tool1": {"type": "boolean", "title": "Run x_github_merge_pull_request?", "description": "{\"number\":7}", "default": false},
		"tool2": {"type": "boolean", "title": "Run x_github_delete_branch?", "description": "{\"branch\":\"main\"}", "default": false},
		"reason": {"type": "string", "title": "Reason for a rejection", "description": "Passed to the agent with each rejected call."}
	}}`, string(schema))
}

func TestTurnInputOfASignInCannotBeAnswered(t *testing.T) {
	svc, ctrl := newSessionFixture(t)
	ctx := idtoken.ContextWith(t.Context(), callerToken)
	s := ctrl.AddSession("kagent", "sre", pausedOn("task-0", a2apb.TaskState_TASK_STATE_AUTH_REQUIRED, signIn))

	in, err := svc.TurnInput(ctx, s.GetId())
	require.NoError(t, err)
	_, err = in.Form()
	require.ErrorIs(t, err, ErrUnsupported)
	assert.Contains(t, err.Error(), "url_elicitation_request")
}

func TestTurnInputWithoutAPausedTurn(t *testing.T) {
	svc, ctrl := newSessionFixture(t)
	ctx := idtoken.ContextWith(t.Context(), callerToken)
	done := ctrl.AddSession("kagent", "sre", taskOf("task-0", a2apb.TaskState_TASK_STATE_COMPLETED, "done"))
	running := ctrl.AddSession("kagent", "sre", taskOf("task-0", a2apb.TaskState_TASK_STATE_WORKING, ""))

	_, err := svc.TurnInput(ctx, done.GetId())
	require.ErrorIs(t, err, ErrInvalid)
	assert.Contains(t, err.Error(), "message")
	_, err = svc.TurnInput(ctx, running.GetId())
	require.ErrorIs(t, err, ErrConflict)
}

func TestAnswerTurnSendsTheAnswersAsADecision(t *testing.T) {
	svc, ctrl := newSessionFixture(t)
	ctx := idtoken.ContextWith(t.Context(), callerToken)
	s := ctrl.AddSession("kagent", "sre", pausedOn("task-0", a2apb.TaskState_TASK_STATE_INPUT_REQUIRED, askThree))

	out, err := svc.AnswerTurn(ctx, TurnAnswer{SessionID: s.GetId(), TaskID: "task-0", InputID: "ask-3", Content: map[string]any{
		"q1": "staging", "q2": []any{"kube-system", "default"}, "q3": "an outage",
	}})
	require.NoError(t, err)
	assert.True(t, out.Resumed)
	id, state := sentTurn(t, out)
	assert.Equal(t, "task-0", id, "the paused turn resumes")
	assert.Equal(t, "TASK_STATE_WORKING", state)

	msg := sent(t, methodCalls(ctrl, "SendStreamingMessage"), 0)
	assert.Equal(t, "task-0", msg.GetTaskId())
	assert.Equal(t, []string{hitlURI}, msg.GetExtensions())
	assert.Equal(t, map[string]any{"type": "ask_user_response", "id": "ask-3", "answers": []any{
		map[string]any{"answer": []any{"staging"}},
		map[string]any{"answer": []any{"kube-system", "default"}},
		map[string]any{"answer": []any{"an outage"}},
	}}, msg.GetMetadata().AsMap()[hitlURI])
	require.Len(t, msg.GetParts(), 1, "a2a-go refuses a message without parts")
	assert.Equal(t, "Answered: staging; kube-system, default; an outage", msg.GetParts()[0].GetText())
	assert.Len(t, ctrl.Tasks(s.GetContextId()), 1, "no new turn")
}

// A tool call runs only when the person approved it: an answer left out
// rejects it.
func TestAnswerTurnApprovesOnlyWhatThePersonApproved(t *testing.T) {
	svc, ctrl := newSessionFixture(t)
	ctx := idtoken.ContextWith(t.Context(), callerToken)
	s := ctrl.AddSession("kagent", "sre", pausedOn("task-0", a2apb.TaskState_TASK_STATE_INPUT_REQUIRED, approveTwo))

	_, err := svc.AnswerTurn(ctx, TurnAnswer{SessionID: s.GetId(), TaskID: "task-0", InputID: "c1,c2", Content: map[string]any{
		"tool1": true, "tool2": "true", "reason": "keep it",
	}})
	require.NoError(t, err)
	msg := sent(t, methodCalls(ctrl, "SendStreamingMessage"), 0)
	assert.Equal(t, map[string]any{"type": "tool_approval_response", "approvals": []any{
		map[string]any{"id": "c1", "approved": true},
		map[string]any{"id": "c2", "approved": false, "rejection_reason": "keep it"},
	}}, msg.GetMetadata().AsMap()[hitlURI])
	assert.Equal(t, "Approved x_github_merge_pull_request. Rejected x_github_delete_branch: keep it.", msg.GetParts()[0].GetText())
}

func TestAnswerTurnNeedsEveryAnswer(t *testing.T) {
	svc, ctrl := newSessionFixture(t)
	ctx := idtoken.ContextWith(t.Context(), callerToken)
	s := ctrl.AddSession("kagent", "sre", pausedOn("task-0", a2apb.TaskState_TASK_STATE_INPUT_REQUIRED, askThree))

	_, err := svc.AnswerTurn(ctx, TurnAnswer{SessionID: s.GetId(), TaskID: "task-0", InputID: "ask-3", Content: map[string]any{"q1": "staging", "q3": " "}})
	require.ErrorIs(t, err, ErrInvalid)
	assert.Empty(t, methodCalls(ctrl, "SendStreamingMessage"))
}

// An answer to an input the turn no longer waits on is never sent: the
// person answered another question than the one pending.
func TestAnswerTurnToAnotherInputIsConflict(t *testing.T) {
	svc, ctrl := newSessionFixture(t)
	ctx := idtoken.ContextWith(t.Context(), callerToken)
	paused := ctrl.AddSession("kagent", "sre", pausedOn("task-0", a2apb.TaskState_TASK_STATE_INPUT_REQUIRED, askWhere))
	done := ctrl.AddSession("kagent", "sre", taskOf("task-0", a2apb.TaskState_TASK_STATE_COMPLETED, "done"))
	answer := map[string]any{"q1": "staging"}

	for name, in := range map[string]TurnAnswer{
		"another input": {SessionID: paused.GetId(), TaskID: "task-0", InputID: "ask-0", Content: answer},
		"another turn":  {SessionID: paused.GetId(), TaskID: "task-9", InputID: "ask-1", Content: answer},
		"turn finished": {SessionID: done.GetId(), TaskID: "task-0", InputID: "ask-1", Content: answer},
	} {
		_, err := svc.AnswerTurn(ctx, in)
		require.ErrorIs(t, err, ErrConflict, name)
		assert.Contains(t, err.Error(), "send_session_message", name)
	}
	assert.Empty(t, methodCalls(ctrl, "SendStreamingMessage"))
}

func TestAnswerTurnRetrySendsOnce(t *testing.T) {
	for name, long := range map[string]bool{"after the turn": false, "while the turn runs": true} {
		t.Run(name, func(t *testing.T) {
			svc, ctrl := newSessionFixture(t)
			ctx := idtoken.ContextWith(t.Context(), callerToken)
			ctrl.LongTurns = long
			s := ctrl.AddSession("kagent", "sre", pausedOn("task-0", a2apb.TaskState_TASK_STATE_INPUT_REQUIRED, askWhere))
			in := TurnAnswer{SessionID: s.GetId(), TaskID: "task-0", InputID: "ask-1", Content: map[string]any{"q1": "staging"}}

			first, err := svc.AnswerTurn(ctx, in)
			require.NoError(t, err)
			again, err := svc.AnswerTurn(ctx, in)
			require.NoError(t, err, "the retry answers the resumed turn, not conflict")
			firstID, firstState := sentTurn(t, first)
			againID, againState := sentTurn(t, again)
			assert.Equal(t, firstID, againID)
			if long {
				assert.Equal(t, firstState, againState, "the turn still runs")
			}
			assert.True(t, again.Resumed)
			assert.NotContains(t, string(again.Turn), `"message"`, "without the conversation")
			assert.Len(t, methodCalls(ctrl, "SendStreamingMessage"), 1, "sent once")
		})
	}
}

func TestAnswerTurnRefusedByKagent(t *testing.T) {
	svc, ctrl := newSessionFixture(t)
	ctx := idtoken.ContextWith(t.Context(), callerToken)
	ctrl.Decide = func(*a2apb.Task, *a2apb.Message) error {
		return errors.New("ask-user response does not correlate with the request")
	}
	s := ctrl.AddSession("kagent", "sre", pausedOn("task-0", a2apb.TaskState_TASK_STATE_INPUT_REQUIRED, askWhere))

	_, err := svc.AnswerTurn(ctx, TurnAnswer{SessionID: s.GetId(), TaskID: "task-0", InputID: "ask-1", Content: map[string]any{"q1": "staging"}})
	require.ErrorIs(t, err, ErrInvalid)
	assert.Contains(t, err.Error(), "does not correlate", "kagent's reason is kept")
	assert.Equal(t, a2apb.TaskState_TASK_STATE_INPUT_REQUIRED, ctrl.Tasks(s.GetContextId())[0].GetStatus().GetState(), "the turn still waits")
}

func TestAPausedTurnShowsWhatItWaitsFor(t *testing.T) {
	svc, ctrl := newSessionFixture(t)
	ctx := idtoken.ContextWith(t.Context(), callerToken)
	s := ctrl.AddSession("kagent", "sre",
		taskOf("task-0", a2apb.TaskState_TASK_STATE_COMPLETED, "done", userSays("hi")),
		pausedOn("task-1", a2apb.TaskState_TASK_STATE_INPUT_REQUIRED, askWhere))
	want := `{"type":"ask_user_request","id":"ask-1","questions":[{"question":"Which cluster?","choices":["staging","production"],"multiple":false}]}`

	for _, detail := range []string{DetailSummary, DetailTranscript} {
		got, err := svc.GetSession(ctx, SessionQuery{SessionID: s.GetId(), Detail: detail})
		require.NoError(t, err)
		require.Len(t, got.Turns, 2)
		assert.Nil(t, got.Turns[0].Input, "%s: a finished turn waits for nothing", detail)
		assert.JSONEq(t, want, string(got.Turns[1].Input), detail)
	}
	turn, err := svc.GetSessionTurn(ctx, TurnQuery{SessionID: s.GetId(), Turn: "last"})
	require.NoError(t, err)
	assert.JSONEq(t, want, string(turn.Input))
}
