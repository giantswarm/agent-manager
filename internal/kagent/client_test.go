package kagent_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	a2apb "github.com/a2aproject/a2a-go/v2/a2apb/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/giantswarm/agent-manager/internal/kagent"
	apiv1alpha1 "github.com/giantswarm/agent-manager/internal/kagent/gen/kagent/api/v1alpha1"
	"github.com/giantswarm/agent-manager/internal/kagent/kagenttest"
)

const token = "caller-id-token"

var sre = kagent.Ref{Namespace: "kagent", Name: "sre"}

func TestParseTarget(t *testing.T) {
	for _, tc := range []struct {
		target   string
		hostPort string
		tls      bool
		err      string
	}{
		{target: "grpc://agentgateway.agent-platform.svc.cluster.local:8080", hostPort: "agentgateway.agent-platform.svc.cluster.local:8080"},
		{target: "grpcs://agentgateway.example.io", hostPort: "agentgateway.example.io:443", tls: true},
		{target: "grpcs://agentgateway.example.io:8443", hostPort: "agentgateway.example.io:8443", tls: true},
		{target: "grpc://agentgateway:8080/", hostPort: "agentgateway:8080"},
		{target: "grpc://agentgateway", err: "must name a port"},
		{target: "https://agentgateway.example.io", err: "scheme"},
		{target: "grpc://agentgateway:8080/kagent", err: "no path"},
		{target: "agentgateway:8080", err: "scheme"},
	} {
		t.Run(tc.target, func(t *testing.T) {
			hostPort, useTLS, err := kagent.ParseTarget(tc.target)
			if tc.err != "" {
				require.ErrorContains(t, err, tc.err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.hostPort, hostPort)
			assert.Equal(t, tc.tls, useTLS)
		})
	}
}

// assertCallerOnly: the bearer is the call's one identity; no identity or
// routing header the gateway owns is ever sent.
func assertCallerOnly(t *testing.T, calls []kagenttest.Call) {
	t.Helper()
	require.NotEmpty(t, calls)
	for _, call := range calls {
		assert.Equal(t, []string{"Bearer " + token}, call.Metadata.Get("authorization"), call.Method)
		for _, header := range []string{"x-user-id", "x-kagent-agent-instance-id", "x-share-token"} {
			assert.Empty(t, call.Metadata.Get(header), "%s sent %s", call.Method, header)
		}
	}
}

// methodRequest is the request of the last call of method.
func methodRequest[T proto.Message](t *testing.T, ctrl *kagenttest.Controller, method string) T {
	t.Helper()
	calls := ctrl.Calls()
	for i := len(calls) - 1; i >= 0; i-- {
		if calls[i].Method == method {
			return calls[i].Request.(T)
		}
	}
	t.Fatalf("no %s call", method)
	var zero T
	return zero
}

func TestListSessionsWalksPagesForOneAgent(t *testing.T) {
	ctrl, conn := kagenttest.New(t)
	for range 150 {
		ctrl.AddSession("kagent", "sre")
	}
	ctrl.AddSession("kagent", "other")
	c := kagent.NewClient(conn)

	page, err := c.ListSessions(t.Context(), token, sre, true, "")
	require.NoError(t, err)
	assert.Len(t, page.Sessions, 150)
	assert.Empty(t, page.NextPageToken, "the listing is complete")
	for _, s := range page.Sessions {
		assert.Equal(t, "sre", s.GetAgent().GetName())
	}

	calls := ctrl.Calls()
	require.Len(t, calls, 2, "two pages of 100")
	assertCallerOnly(t, calls)
	first := calls[0].Request.(*apiv1alpha1.ListSessionsRequest)
	assert.Equal(t, "kagent", first.GetAgent().GetNamespace())
	assert.Equal(t, "sre", first.GetAgent().GetName())
	assert.True(t, first.GetAllCreators())
	assert.EqualValues(t, 100, first.GetPage().GetLimit())
	assert.Equal(t, "100", calls[1].Request.(*apiv1alpha1.ListSessionsRequest).GetPage().GetPageToken())
}

func TestListSessionsAnswersAtMostItsBound(t *testing.T) {
	for _, tc := range []struct {
		name string
		seed int
		more bool
	}{
		{name: "exactly the bound", seed: kagent.MaxListedSessions},
		{name: "past the bound", seed: kagent.MaxListedSessions + 1, more: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl, conn := kagenttest.New(t)
			for range tc.seed {
				ctrl.AddSession("kagent", "sre")
			}
			c := kagent.NewClient(conn)

			page, err := c.ListSessions(t.Context(), token, sre, true, "")
			require.NoError(t, err)
			assert.Len(t, page.Sessions, kagent.MaxListedSessions)
			if !tc.more {
				assert.Empty(t, page.NextPageToken)
				return
			}
			require.NotEmpty(t, page.NextPageToken, "sessions are left")

			rest, err := c.ListSessions(t.Context(), token, sre, true, page.NextPageToken)
			require.NoError(t, err)
			require.Len(t, rest.Sessions, 1)
			assert.Empty(t, rest.NextPageToken)
			assert.NotContains(t, page.Sessions, rest.Sessions[0])
		})
	}
}

// stuckPages answers every ListSessions with one session and the same next
// page token.
type stuckPages struct{ grpc.ClientConnInterface }

func (stuckPages) Invoke(_ context.Context, _ string, _, reply any, _ ...grpc.CallOption) error {
	resp := reply.(*apiv1alpha1.ListSessionsResponse)
	resp.Sessions = []*apiv1alpha1.Session{{Id: "s"}}
	resp.Page = &apiv1alpha1.PageResponse{NextPageToken: "stuck"}
	return nil
}

func TestListSessionsRefusesAPageTokenThatDoesNotAdvance(t *testing.T) {
	_, err := kagent.NewClient(stuckPages{}).ListSessions(t.Context(), token, sre, true, "")
	require.ErrorContains(t, err, "answered the page token it was sent")
}

func TestListSessionTasksAddressesTheAgentAndContext(t *testing.T) {
	ctrl, conn := kagenttest.New(t)
	var tasks []*a2apb.Task
	for i := range 120 {
		tasks = append(tasks, &a2apb.Task{Id: fmt.Sprintf("task-%03d", i)})
	}
	s := ctrl.AddSession("kagent", "sre", tasks...)
	c := kagent.NewClient(conn)

	none := int32(0)
	got, err := c.ListSessionTasks(t.Context(), token, sre, s.GetContextId(), kagent.TaskListOptions{HistoryLength: &none, IncludeArtifacts: true})
	require.NoError(t, err)
	assert.True(t, got.Complete)
	require.Len(t, got.Tasks, 120)
	assert.Equal(t, "task-000", got.Tasks[0].GetId(), "oldest first")

	calls := ctrl.Calls()
	require.Len(t, calls, 2)
	assertCallerOnly(t, calls)
	req := calls[0].Request.(*a2apb.ListTasksRequest)
	assert.Equal(t, "kagent/sre", req.GetTenant())
	assert.Equal(t, s.GetContextId(), req.GetContextId())
	assert.True(t, req.GetIncludeArtifacts())
	require.NotNil(t, req.HistoryLength)
	assert.Zero(t, req.GetHistoryLength())

	// The wrong Agent cannot read the session.
	_, err = c.ListSessionTasks(t.Context(), token, kagent.Ref{Namespace: "kagent", Name: "other"}, s.GetContextId(), kagent.TaskListOptions{})
	assert.Equal(t, codes.NotFound, status.Code(err))
}

func TestListSessionTasksStopsAtItsBound(t *testing.T) {
	ctrl, conn := kagenttest.New(t)
	tasks := make([]*a2apb.Task, kagent.MaxListedTasks+1)
	for i := range tasks {
		tasks[i] = &a2apb.Task{Id: fmt.Sprintf("task-%05d", i)}
	}
	s := ctrl.AddSession("kagent", "sre", tasks...)

	got, err := kagent.NewClient(conn).ListSessionTasks(t.Context(), token, sre, s.GetContextId(), kagent.TaskListOptions{})
	require.NoError(t, err)
	assert.False(t, got.Complete, "tasks are left")
	assert.Len(t, got.Tasks, kagent.MaxListedTasks)
}

func TestGetSessionTaskAddressesTheAgent(t *testing.T) {
	ctrl, conn := kagenttest.New(t)
	ctrl.AddSession("kagent", "sre", &a2apb.Task{Id: "task-1", History: []*a2apb.Message{kagenttest.Message(a2apb.Role_ROLE_USER, kagenttest.Text("hi"))}})
	c := kagent.NewClient(conn)

	got, err := c.GetSessionTask(t.Context(), token, sre, "task-1")
	require.NoError(t, err)
	assert.Len(t, got.GetHistory(), 1, "the whole history")

	calls := ctrl.Calls()
	require.Len(t, calls, 1)
	assertCallerOnly(t, calls)
	req := calls[0].Request.(*a2apb.GetTaskRequest)
	assert.Equal(t, "kagent/sre", req.GetTenant())
	assert.Equal(t, "task-1", req.GetId())
	assert.Nil(t, req.HistoryLength)

	// The wrong Agent cannot read the task.
	_, err = c.GetSessionTask(t.Context(), token, kagent.Ref{Namespace: "kagent", Name: "other"}, "task-1")
	assert.Equal(t, codes.NotFound, status.Code(err))
}

func TestCreateSessionAndSendMessage(t *testing.T) {
	ctrl, conn := kagenttest.New(t)
	c := kagent.NewClient(conn)

	s, err := c.CreateSession(t.Context(), token, kagent.SessionCreate{Agent: sre, RequestID: "req-1", Name: "triage"})
	require.NoError(t, err)
	again, err := c.CreateSession(t.Context(), token, kagent.SessionCreate{Agent: sre, RequestID: "req-1", Name: "triage"})
	require.NoError(t, err)
	assert.Equal(t, s.GetId(), again.GetId(), "a retry with the same request id is the same session")
	assert.Nil(t, s.GetVolumeSource(), "no workspace was asked for")

	first, err := c.SendMessage(t.Context(), token, sre, kagent.Message{ContextID: s.GetContextId(), MessageID: "msg-1", Text: "hello"})
	require.NoError(t, err)
	task := first.GetTask()
	require.NotNil(t, task, "the first event is the accepted task")
	assert.Equal(t, a2apb.TaskState_TASK_STATE_SUBMITTED, task.GetStatus().GetState())

	// The stream is closed once the turn is accepted; the turn finishes anyway.
	select {
	case <-ctrl.TurnEnded():
	case <-time.After(5 * time.Second):
		t.Fatal("the client kept the stream open")
	}
	tasks := ctrl.Tasks(s.GetContextId())
	require.Len(t, tasks, 1)
	assert.Equal(t, a2apb.TaskState_TASK_STATE_COMPLETED, tasks[0].GetStatus().GetState())

	calls := ctrl.Calls()
	assertCallerOnly(t, calls)
	for _, call := range calls {
		if call.Method == "SendStreamingMessage" {
			assert.Equal(t, []string{"https://kagent.dev/extensions/hitl/v1"}, call.Metadata.Get(a2a.SvcParamExtensions))
		} else {
			assert.Empty(t, call.Metadata.Get(a2a.SvcParamExtensions), call.Method)
		}
	}
	send := calls[len(calls)-1].Request.(*a2apb.SendMessageRequest)
	assert.Equal(t, "kagent/sre", send.GetTenant())
	assert.Equal(t, s.GetId(), send.GetMessage().GetContextId(), "the session is the message's context")
	assert.Empty(t, send.GetMessage().GetTaskId(), "a first message starts a task")
	assert.Equal(t, a2apb.Role_ROLE_USER, send.GetMessage().GetRole())
	assert.Equal(t, "msg-1", send.GetMessage().GetMessageId())
	assert.Equal(t, "hello", send.GetMessage().GetParts()[0].GetText())
}

func TestSendMessageAnswersAPausedTaskWithADecision(t *testing.T) {
	ctrl, conn := kagenttest.New(t)
	c := kagent.NewClient(conn)
	paused := &a2apb.Task{Id: "task-1", Status: &a2apb.TaskStatus{State: a2apb.TaskState_TASK_STATE_INPUT_REQUIRED}}
	s := ctrl.AddSession("kagent", "sre", paused)

	decision := map[string]any{"type": "ask_user_response", "id": "ask-1", "answers": []any{map[string]any{"answer": []any{"staging"}}}}
	first, err := c.SendMessage(t.Context(), token, sre, kagent.Message{ContextID: s.GetContextId(), MessageID: "msg-2", TaskID: "task-1", Text: "Answered: staging", HITL: decision})
	require.NoError(t, err)
	assert.Equal(t, "task-1", first.GetTask().GetId(), "the paused task resumes")

	send := methodRequest[*a2apb.SendMessageRequest](t, ctrl, "SendStreamingMessage")
	msg := send.GetMessage()
	assert.Equal(t, "task-1", msg.GetTaskId())
	assert.Equal(t, "msg-2", msg.GetMessageId())
	assert.Equal(t, []string{"https://kagent.dev/extensions/hitl/v1"}, msg.GetExtensions(), "the message declares the HITL extension")
	assert.Equal(t, decision, msg.GetMetadata().AsMap()["https://kagent.dev/extensions/hitl/v1"])
	require.Len(t, msg.GetParts(), 1)
	assert.Equal(t, "Answered: staging", msg.GetParts()[0].GetText(), "the decision's text rides along")
}

func TestCreateSessionRefusedWithoutAReadyRevision(t *testing.T) {
	ctrl, conn := kagenttest.New(t)
	ctrl.NotReady["kagent/sre"] = true
	_, err := kagent.NewClient(conn).CreateSession(t.Context(), token, kagent.SessionCreate{Agent: sre, RequestID: "req-1"})
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
}

func TestCreateSessionInAWorkspace(t *testing.T) {
	ctrl, conn := kagenttest.New(t)
	c := kagent.NewClient(conn)
	source := &apiv1alpha1.SessionVolumeSource{
		Volume: &apiv1alpha1.SessionVolume{CsiDriver: "nfs.csi.k8s.io", VolumeHandle: "handle"},
		Mounts: []*apiv1alpha1.SessionVolumeMount{
			{SubPath: "sessions/${SESSION_ID}", MountPath: "/workspace"},
			{SubPath: "mirrors", MountPath: "/mirrors", ReadOnly: true},
		},
	}
	s, err := c.CreateSession(t.Context(), token, kagent.SessionCreate{Agent: sre, RequestID: "req-1", VolumeSource: source, AdmissionToken: "grant"})
	require.NoError(t, err)
	assert.True(t, proto.Equal(source, s.GetVolumeSource()), "the session shows its volume source")
	req := ctrl.Calls()[0].Request.(*apiv1alpha1.CreateSessionRequest)
	assert.Equal(t, "grant", req.GetAdmissionToken())
	assert.True(t, proto.Equal(source, req.GetVolumeSource()))

	// The controller's admission refuses with its reason.
	ctrl.Admission = func(*apiv1alpha1.CreateSessionRequest) error {
		return status.Error(codes.PermissionDenied, "admission grant names another person")
	}
	_, err = c.CreateSession(t.Context(), token, kagent.SessionCreate{Agent: sre, RequestID: "req-2", VolumeSource: source, AdmissionToken: "grant"})
	assert.Equal(t, codes.PermissionDenied, status.Code(err))
	assert.Contains(t, status.Convert(err).Message(), "another person")
}

func TestDeleteSessionAsTheCaller(t *testing.T) {
	ctrl, conn := kagenttest.New(t)
	c := kagent.NewClient(conn)
	session := ctrl.AddSession(sre.Namespace, sre.Name)
	deleted, err := c.DeleteSession(t.Context(), token, session.GetId())
	require.NoError(t, err)
	assert.Equal(t, apiv1alpha1.RuntimeState_RUNTIME_STATE_DELETED, deleted.GetState())
	assert.Equal(t, session.GetId(), ctrl.Calls()[0].Request.(*apiv1alpha1.DeleteSessionRequest).GetSessionId())
	assertCallerOnly(t, ctrl.Calls())
}

func TestNoTokenNoCall(t *testing.T) {
	ctrl, conn := kagenttest.New(t)
	c := kagent.NewClient(conn)
	_, err := c.ListSessions(t.Context(), "", sre, false, "")
	require.ErrorIs(t, err, kagent.ErrNoToken)
	_, err = c.GetSession(t.Context(), "", "id")
	require.ErrorIs(t, err, kagent.ErrNoToken)
	_, err = c.ListSessionTasks(t.Context(), "", sre, "id", kagent.TaskListOptions{})
	require.ErrorIs(t, err, kagent.ErrNoToken)
	_, err = c.GetSessionTask(t.Context(), "", sre, "task")
	require.ErrorIs(t, err, kagent.ErrNoToken)
	_, err = c.CreateSession(t.Context(), "", kagent.SessionCreate{Agent: sre, RequestID: "r"})
	require.ErrorIs(t, err, kagent.ErrNoToken)
	_, err = c.SendMessage(t.Context(), "", sre, kagent.Message{ContextID: "id", MessageID: "m", Text: "hi"})
	require.ErrorIs(t, err, kagent.ErrNoToken)
	_, err = c.DeleteSession(t.Context(), "", "id")
	require.ErrorIs(t, err, kagent.ErrNoToken)
	assert.Empty(t, ctrl.Calls())
}
