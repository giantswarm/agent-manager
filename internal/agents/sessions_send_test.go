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

func TestSendMessageAfterAFinishedTurnStartsTheNextTurn(t *testing.T) {
	svc, ctrl := newSessionFixture(t)
	ctx := idtoken.ContextWith(t.Context(), callerToken)
	s := ctrl.AddSession("kagent", "sre", taskOf("task-0", a2apb.TaskState_TASK_STATE_COMPLETED, "all good", userSays("check pods")))

	sent, err := svc.SendMessage(ctx, SendMessage{SessionID: s.GetId(), Message: "and the nodes?"})
	require.NoError(t, err)
	assert.Equal(t, s.GetId(), sent.SessionID)
	assert.False(t, sent.Resumed)
	id, state := sentTurn(t, sent)
	assert.NotEqual(t, "task-0", id, "a new turn")
	assert.Equal(t, "TASK_STATE_SUBMITTED", state)

	sends := methodCalls(ctrl, "SendStreamingMessage")
	require.Len(t, sends, 1)
	msg := sends[0].(*a2apb.SendMessageRequest).GetMessage()
	assert.Equal(t, "kagent/sre", sends[0].(*a2apb.SendMessageRequest).GetTenant())
	assert.Equal(t, s.GetContextId(), msg.GetContextId())
	assert.Empty(t, msg.GetTaskId())
	assert.Equal(t, "and the nodes?", msg.GetParts()[0].GetText())
	assert.Empty(t, msg.GetExtensions())
	assert.Len(t, ctrl.Tasks(s.GetContextId()), 2)
}

func TestSendMessageWhileTheLastTurnRunsIsRefused(t *testing.T) {
	svc, ctrl := newSessionFixture(t)
	ctx := idtoken.ContextWith(t.Context(), callerToken)
	for _, state := range []a2apb.TaskState{a2apb.TaskState_TASK_STATE_SUBMITTED, a2apb.TaskState_TASK_STATE_WORKING} {
		s := ctrl.AddSession("kagent", "sre", taskOf("task-0", a2apb.TaskState_TASK_STATE_COMPLETED, "done"), taskOf("task-1", state, ""))

		_, err := svc.SendMessage(ctx, SendMessage{SessionID: s.GetId(), Message: "hurry up"})
		require.ErrorIs(t, err, ErrConflict, state.String())
		assert.Contains(t, err.Error(), "get_session")
		assert.Len(t, ctrl.Tasks(s.GetContextId()), 2, "no turn was started")
	}
	assert.Empty(t, methodCalls(ctrl, "SendStreamingMessage"))
}

func TestSendMessageAnswersAQuestionWithADecision(t *testing.T) {
	svc, ctrl := newSessionFixture(t)
	ctx := idtoken.ContextWith(t.Context(), callerToken)
	s := ctrl.AddSession("kagent", "sre", pausedOn("task-0", a2apb.TaskState_TASK_STATE_INPUT_REQUIRED, askWhere))

	sent, err := svc.SendMessage(ctx, SendMessage{SessionID: s.GetId(), Decision: &Decision{
		Answers: &AskUserAnswers{ID: "ask-1", Answers: [][]string{{"staging"}}},
	}})
	require.NoError(t, err)
	assert.True(t, sent.Resumed)
	id, state := sentTurn(t, sent)
	assert.Equal(t, "task-0", id, "the paused turn resumes")
	assert.Equal(t, "TASK_STATE_WORKING", state)

	sends := methodCalls(ctrl, "SendStreamingMessage")
	require.Len(t, sends, 1)
	msg := sends[0].(*a2apb.SendMessageRequest).GetMessage()
	assert.Equal(t, "task-0", msg.GetTaskId())
	assert.Equal(t, []string{hitlURI}, msg.GetExtensions())
	assert.Equal(t, map[string]any{"type": "ask_user_response", "id": "ask-1", "answers": []any{map[string]any{"answer": []any{"staging"}}}},
		msg.GetMetadata().AsMap()[hitlURI])
	require.Len(t, msg.GetParts(), 1, "a2a-go refuses a message without parts")
	assert.Equal(t, "Answered: staging", msg.GetParts()[0].GetText(), "the decision in words, for the transcript")
	assert.Len(t, ctrl.Tasks(s.GetContextId()), 1, "no new turn")
}

func TestSendMessageTextOnAPausedTurn(t *testing.T) {
	svc, ctrl := newSessionFixture(t)
	ctx := idtoken.ContextWith(t.Context(), callerToken)

	// A question or a tool approval needs a decision: text alone is refused,
	// naming what the turn waits on.
	for request, want := range map[string]string{"ask_user_request": "decision.answers", "tool_approval_request": "decision.approvals"} {
		s := ctrl.AddSession("kagent", "sre", pausedOn("task-0", a2apb.TaskState_TASK_STATE_INPUT_REQUIRED, map[string]any{"type": request, "id": "r-1"}))
		_, err := svc.SendMessage(ctx, SendMessage{SessionID: s.GetId(), Message: "staging"})
		require.ErrorIs(t, err, ErrInvalid, request)
		assert.Contains(t, err.Error(), request)
		assert.Contains(t, err.Error(), want)
	}
	assert.Empty(t, methodCalls(ctrl, "SendStreamingMessage"))

	// A sign-in the person did not complete: kagent declines it with the text
	// as the reason, so the text answers the paused turn.
	s := ctrl.AddSession("kagent", "sre", pausedOn("task-0", a2apb.TaskState_TASK_STATE_AUTH_REQUIRED,
		map[string]any{"type": "url_elicitation_request", "id": "e-1", "server": "github", "url": "https://example.com/login"}))
	sent, err := svc.SendMessage(ctx, SendMessage{SessionID: s.GetId(), Message: "skip GitHub, use the local clone"})
	require.NoError(t, err)
	assert.True(t, sent.Resumed)
	msg := methodCalls(ctrl, "SendStreamingMessage")[0].(*a2apb.SendMessageRequest).GetMessage()
	assert.Equal(t, "task-0", msg.GetTaskId())
	assert.Equal(t, "skip GitHub, use the local clone", msg.GetParts()[0].GetText())
	assert.Empty(t, msg.GetExtensions())
}

func TestSendMessageArgumentsAreChecked(t *testing.T) {
	svc, ctrl := newSessionFixture(t)
	ctx := idtoken.ContextWith(t.Context(), callerToken)
	done := ctrl.AddSession("kagent", "sre", taskOf("task-0", a2apb.TaskState_TASK_STATE_COMPLETED, "done"))
	answers := &AskUserAnswers{ID: "ask-1", Answers: [][]string{{"staging"}}}
	for name, in := range map[string]SendMessage{
		"no session":               {Message: "hi"},
		"no message":               {SessionID: done.GetId()},
		"blank message":            {SessionID: done.GetId(), Message: " "},
		"long message":             {SessionID: done.GetId(), Message: strings.Repeat("x", MaxSessionMessageLength+1)},
		"long request id":          {SessionID: done.GetId(), Message: "hi", RequestID: strings.Repeat("r", 129)},
		"message and decision":     {SessionID: done.GetId(), Message: "hi", Decision: &Decision{Answers: answers}},
		"empty decision":           {SessionID: done.GetId(), Decision: &Decision{}},
		"two decisions":            {SessionID: done.GetId(), Decision: &Decision{Answers: answers, Approvals: []ToolDecision{{ID: "c1", Approved: true}}}},
		"approval without id":      {SessionID: done.GetId(), Decision: &Decision{Approvals: []ToolDecision{{Approved: true}}}},
		"answers without id":       {SessionID: done.GetId(), Decision: &Decision{Answers: &AskUserAnswers{}}},
		"unknown action":           {SessionID: done.GetId(), Decision: &Decision{URLElicitation: &URLElicitationAnswer{ID: "e-1", Action: "open"}}},
		"decision without a pause": {SessionID: done.GetId(), Decision: &Decision{Answers: answers}},
	} {
		_, err := svc.SendMessage(ctx, in)
		require.ErrorIs(t, err, ErrInvalid, name)
	}
	assert.Empty(t, methodCalls(ctrl, "SendStreamingMessage"))
}

func TestSendMessageRetrySendsOnce(t *testing.T) {
	svc, ctrl := newSessionFixture(t)
	ctx := idtoken.ContextWith(t.Context(), callerToken)
	done := ctrl.AddSession("kagent", "sre", taskOf("task-0", a2apb.TaskState_TASK_STATE_COMPLETED, "done"))
	paused := ctrl.AddSession("kagent", "sre", pausedOn("task-p", a2apb.TaskState_TASK_STATE_INPUT_REQUIRED, askWhere))
	answer := &Decision{Answers: &AskUserAnswers{ID: "ask-1", Answers: [][]string{{"staging"}}}}

	for name, in := range map[string]SendMessage{
		"follow-up": {SessionID: done.GetId(), Message: "next", RequestID: "req-1"},
		"decision":  {SessionID: paused.GetId(), Decision: answer, RequestID: "req-1"},
	} {
		first, err := svc.SendMessage(ctx, in)
		require.NoError(t, err, name)
		// The retry comes while the turn the first attempt started still runs.
		again, err := svc.SendMessage(ctx, in)
		require.NoError(t, err, name)
		firstID, _ := sentTurn(t, first)
		againID, _ := sentTurn(t, again)
		assert.Equal(t, firstID, againID, "%s: the retry answers the turn the first attempt started", name)
		assert.Equal(t, first.Resumed, again.Resumed, name)
		assert.NotContains(t, string(again.Turn), `"history"`, "%s: without the conversation", name)
	}
	assert.Len(t, methodCalls(ctrl, "SendStreamingMessage"), 2, "each message was sent once")
	assert.Len(t, ctrl.Tasks(done.GetContextId()), 2)
}

func TestSendMessageDecisionRefusedByKagent(t *testing.T) {
	svc, ctrl := newSessionFixture(t)
	ctx := idtoken.ContextWith(t.Context(), callerToken)
	ctrl.Decide = func(*a2apb.Task, *a2apb.Message) error {
		return errors.New("ask-user response does not correlate with the request")
	}
	s := ctrl.AddSession("kagent", "sre", pausedOn("task-0", a2apb.TaskState_TASK_STATE_INPUT_REQUIRED, askWhere))

	_, err := svc.SendMessage(ctx, SendMessage{SessionID: s.GetId(), Decision: &Decision{Answers: &AskUserAnswers{ID: "ask-9", Answers: [][]string{{"staging"}}}}})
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

func TestADecisionCarriesItsSummaryAsText(t *testing.T) {
	approval := map[string]any{"type": "tool_approval_request", "tools": []any{
		map[string]any{"id": "c1", "name": "x_github_merge_pull_request"},
		map[string]any{"id": "c2", "name": "x_github_delete_branch"},
	}}
	for name, tc := range map[string]struct {
		request  map[string]any
		state    a2apb.TaskState
		decision *Decision
		want     string
	}{
		"answers": {askWhere, a2apb.TaskState_TASK_STATE_INPUT_REQUIRED,
			&Decision{Answers: &AskUserAnswers{ID: "ask-1", Answers: [][]string{{"staging", "dev"}, {"yes"}}}}, "Answered: staging, dev; yes"},
		"approvals": {approval, a2apb.TaskState_TASK_STATE_INPUT_REQUIRED,
			&Decision{Approvals: []ToolDecision{{ID: "c1", Approved: true}, {ID: "c2", RejectionReason: "keep it"}}},
			"Approved x_github_merge_pull_request. Rejected x_github_delete_branch: keep it."},
		"url elicitation": {map[string]any{"type": "url_elicitation_request", "id": "e-1"}, a2apb.TaskState_TASK_STATE_AUTH_REQUIRED,
			&Decision{URLElicitation: &URLElicitationAnswer{ID: "e-1", Action: URLElicitationAccept}}, "Sign-in completed."},
	} {
		svc, ctrl := newSessionFixture(t)
		ctx := idtoken.ContextWith(t.Context(), callerToken)
		s := ctrl.AddSession("kagent", "sre", pausedOn("task-0", tc.state, tc.request))
		_, err := svc.SendMessage(ctx, SendMessage{SessionID: s.GetId(), Decision: tc.decision})
		require.NoError(t, err, name)
		msg := methodCalls(ctrl, "SendStreamingMessage")[0].(*a2apb.SendMessageRequest).GetMessage()
		require.Len(t, msg.GetParts(), 1, name)
		assert.Equal(t, tc.want, msg.GetParts()[0].GetText(), name)
	}
}

func TestSendMessageRetryWhileTheTurnRunsSendsOnce(t *testing.T) {
	svc, ctrl := newSessionFixture(t)
	ctx := idtoken.ContextWith(t.Context(), callerToken)
	ctrl.LongTurns = true
	done := ctrl.AddSession("kagent", "sre", taskOf("task-0", a2apb.TaskState_TASK_STATE_COMPLETED, "done"))
	paused := ctrl.AddSession("kagent", "sre", pausedOn("task-p", a2apb.TaskState_TASK_STATE_INPUT_REQUIRED, askWhere))
	answer := &Decision{Answers: &AskUserAnswers{ID: "ask-1", Answers: [][]string{{"staging"}}}}

	for name, in := range map[string]SendMessage{
		"follow-up": {SessionID: done.GetId(), Message: "next", RequestID: "req-1"},
		"decision":  {SessionID: paused.GetId(), Decision: answer, RequestID: "req-1"},
	} {
		first, err := svc.SendMessage(ctx, in)
		require.NoError(t, err, name)
		again, err := svc.SendMessage(ctx, in)
		require.NoError(t, err, "%s: the retry answers the running turn, not conflict", name)
		firstID, firstState := sentTurn(t, first)
		againID, againState := sentTurn(t, again)
		assert.Equal(t, firstID, againID, name)
		assert.Equal(t, firstState, againState, "%s: the turn still runs", name)
		assert.Equal(t, first.Resumed, again.Resumed, name)
		assert.NotContains(t, string(again.Turn), `"message"`, "%s: without the conversation", name)
	}
	assert.Len(t, methodCalls(ctrl, "SendStreamingMessage"), 2, "each message was sent once")
}
