// Package kagenttest is a fake kagent controller for tests: SessionService and
// lf.a2a.v1.A2AService on an in-memory gRPC connection, addressed the way the
// A2A gateway routes (the Agent as tenant, the session as the message's
// context), recording every call's metadata. Its A2A service refuses a call
// whose A2A-Version is not the a2a-go protocol version, as kagent's a2a-go
// does from 2.7.0.
package kagenttest

import (
	"context"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2a"
	a2apb "github.com/a2aproject/a2a-go/v2/a2apb/v1"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"

	apiv1alpha1 "github.com/giantswarm/agent-manager/internal/kagent/gen/kagent/api/v1alpha1"
)

// Creator is the creator the fake records on every session it creates.
const Creator = "admin@lab.local"

// Call is one RPC the fake served.
type Call struct {
	Method   string
	Metadata metadata.MD
	Request  proto.Message
}

// Controller is the fake's state. Seed it before the calls; read it after.
type Controller struct {
	apiv1alpha1.UnimplementedSessionServiceServer
	a2apb.UnimplementedA2AServiceServer

	// NotReady holds the tenants (<namespace>/<name>) whose CreateSession
	// answers FailedPrecondition, as an Agent without a ready revision does.
	NotReady map[string]bool
	// Fail makes a method (its bare name, e.g. "ListSessions") answer the error.
	Fail map[string]error
	// Admission decides a CreateSession that names a volume source or carries
	// an admission token, as the controller's configured admission does: its
	// error is the refusal. Nil admits every such request.
	Admission func(req *apiv1alpha1.CreateSessionRequest) error
	// Providers are what the admission admits a session with a volume source
	// to, kept on the session as the controller keeps them.
	Providers []*apiv1alpha1.SessionProvider
	// ActorJWTProviders are what the controller gives a session with a volume
	// source, and one without whose creator binds its actor (bind_actor): the
	// provider instances that verify the actor's own JWT (muster), after an
	// admitted session's Providers.
	ActorJWTProviders []*apiv1alpha1.SessionProvider
	// WithoutToolImages makes CreateSession ignore a request's tool images,
	// as a controller without session tool images does: the session lists
	// none.
	WithoutToolImages bool
	// Prepare runs before CreateSession creates a session, as the controller
	// prepares a toolset no session has used yet: its error is the answer,
	// nil lets the create go on. Nil prepares nothing.
	Prepare func(ctx context.Context, req *apiv1alpha1.CreateSessionRequest) error
	// LongTurns keeps a turn WORKING after its client hangs up, as a turn
	// that runs for minutes does; the turn never finishes.
	LongTurns bool
	// Decide checks a message that answers a paused task, as kagent's HITL
	// interceptor checks a decision against the request it pauses on: its
	// error is the refusal (InvalidArgument). Nil accepts every answer.
	Decide func(paused *a2apb.Task, msg *a2apb.Message) error

	mu        sync.Mutex
	sessions  []*apiv1alpha1.Session
	requests  map[string]string
	tasks     map[string][]*a2apb.Task
	calls     []Call
	turnEnded chan struct{}
}

const hitlExtensionURI = "https://kagent.dev/extensions/hitl/v1"

// Atespace is the atespace the fake's session actors run in.
const Atespace = "kagent-sre"

// ActorAuthority is a created session's A2A authority as the controller
// records it: <actor>.<atespace>.actors.resources.substrate.ate.dev, the
// actor named session-<lowercased id>.
func ActorAuthority(sessionID string) string {
	return "session-" + strings.ToLower(sessionID) + "." + Atespace + ".actors.resources.substrate.ate.dev"
}

// New starts the fake and answers a client connection to it. Both stop with
// the test.
func New(t *testing.T) (*Controller, *grpc.ClientConn) {
	t.Helper()
	c := &Controller{
		NotReady:  map[string]bool{},
		Fail:      map[string]error{},
		requests:  map[string]string{},
		tasks:     map[string][]*a2apb.Task{},
		turnEnded: make(chan struct{}, 16),
	}
	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	apiv1alpha1.RegisterSessionServiceServer(srv, c)
	a2apb.RegisterA2AServiceServer(srv, c)
	go func() { _ = srv.Serve(lis) }()
	conn, err := grpc.NewClient("passthrough:///kagent",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = conn.Close()
		srv.Stop()
	})
	return c, conn
}

// AddSession seeds a READY session of agent and its tasks; it answers the
// session.
func (c *Controller) AddSession(namespace, name string, tasks ...*a2apb.Task) *apiv1alpha1.Session {
	return c.AddSessionOf(Creator, namespace, name, tasks...)
}

// AddSessionOf seeds a READY session of agent created by creator. The fake's
// caller is always Creator: a session of another creator is answered, as the
// controller answers it, only to ListSessions with all_creators and is not
// found otherwise.
func (c *Controller) AddSessionOf(creator, namespace, name string, tasks ...*a2apb.Task) *apiv1alpha1.Session {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.newSession(namespace, name, "", nil, false)
	s.Creator = creator
	for _, task := range tasks {
		task.ContextId = s.GetContextId()
	}
	c.tasks[s.GetContextId()] = append(c.tasks[s.GetContextId()], tasks...)
	return s
}

// Calls answers the calls served so far, in order.
func (c *Controller) Calls() []Call {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.calls)
}

// Tasks answers the tasks of a session's context.
func (c *Controller) Tasks(contextID string) []*a2apb.Task {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.tasks[contextID])
}

// TurnEnded is signalled when a SendStreamingMessage stream ends: the client
// hung up, and the fake finishes the turn regardless, as the gateway does.
func (c *Controller) TurnEnded() <-chan struct{} { return c.turnEnded }

func (c *Controller) newSession(namespace, name, sessionName string, volume *apiv1alpha1.SessionVolumeSource, bindActor bool) *apiv1alpha1.Session {
	id := uuid.NewString()
	s := &apiv1alpha1.Session{
		Id: id, ContextId: id, Creator: Creator, Name: sessionName,
		Agent:        &apiv1alpha1.ResourceReference{Namespace: namespace, Name: name},
		State:        apiv1alpha1.RuntimeState_RUNTIME_STATE_READY,
		VolumeSource: volume,
		A2AAuthority: ActorAuthority(id),
	}
	if volume != nil {
		for _, p := range c.Providers {
			s.Providers = append(s.Providers, proto.Clone(p).(*apiv1alpha1.SessionProvider))
		}
	}
	if volume != nil || bindActor {
		for _, p := range c.ActorJWTProviders {
			s.Providers = append(s.Providers, proto.Clone(p).(*apiv1alpha1.SessionProvider))
		}
	}
	c.sessions = append(c.sessions, s)
	return s
}

func (c *Controller) record(ctx context.Context, method string, req proto.Message) error {
	md, _ := metadata.FromIncomingContext(ctx)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, Call{Method: method, Metadata: md, Request: req})
	return c.Fail[method]
}

// checkA2AVersion refuses an A2A call as a2a-go's server does (a2asrv,
// checkProtocolVersion): more than one A2A-Version is an invalid request, and
// a call without one asks for A2A 0.3, which a server of another major.minor
// does not serve.
func checkA2AVersion(ctx context.Context) error {
	md, _ := metadata.FromIncomingContext(ctx)
	versions := md.Get(a2a.SvcParamVersion)
	if len(versions) > 1 {
		return status.Errorf(codes.InvalidArgument, "%s: %d protocol versions specified", a2a.ErrInvalidRequest, len(versions))
	}
	requested := a2a.ProtocolVersion("0.3")
	if len(versions) == 1 && versions[0] != "" {
		requested = a2a.ProtocolVersion(versions[0])
	}
	if requested != a2a.Version {
		return status.Errorf(codes.FailedPrecondition, "%s: requested %q, served %q", a2a.ErrVersionNotSupported, requested, a2a.Version)
	}
	return nil
}

// session is the caller's live session id: a deleted session or another
// creator's is not found, as on the controller.
func (c *Controller) session(id string) *apiv1alpha1.Session {
	for _, s := range c.sessions {
		if s.GetId() == id && visible(s, false) {
			return s
		}
	}
	return nil
}

// visible says whether the caller sees s: not deleted, and the caller's own
// unless allCreators.
func visible(s *apiv1alpha1.Session, allCreators bool) bool {
	return s.GetState() != apiv1alpha1.RuntimeState_RUNTIME_STATE_DELETED && (allCreators || s.GetCreator() == Creator)
}

func tenantOf(ref *apiv1alpha1.ResourceReference) string {
	return ref.GetNamespace() + "/" + ref.GetName()
}

// page answers items[token:token+limit] and the next token.
func page[T any](items []T, token string, limit int) ([]T, string, error) {
	start := 0
	if token != "" {
		n, err := strconv.Atoi(token)
		if err != nil || n < 0 || n > len(items) {
			return nil, "", status.Error(codes.InvalidArgument, "bad page token")
		}
		start = n
	}
	if limit <= 0 || limit > 100 {
		limit = 100
	}
	end := min(start+limit, len(items))
	next := ""
	if end < len(items) {
		next = strconv.Itoa(end)
	}
	return items[start:end], next, nil
}

// ListSessions implements SessionService.
func (c *Controller) ListSessions(ctx context.Context, req *apiv1alpha1.ListSessionsRequest) (*apiv1alpha1.ListSessionsResponse, error) {
	if err := c.record(ctx, "ListSessions", req); err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	var matched []*apiv1alpha1.Session
	for _, s := range c.sessions {
		if visible(s, req.GetAllCreators()) && (req.GetAgent() == nil || tenantOf(s.GetAgent()) == tenantOf(req.GetAgent())) {
			matched = append(matched, s)
		}
	}
	items, next, err := page(matched, req.GetPage().GetPageToken(), int(req.GetPage().GetLimit()))
	if err != nil {
		return nil, err
	}
	return &apiv1alpha1.ListSessionsResponse{Sessions: items, Page: &apiv1alpha1.PageResponse{NextPageToken: next}}, nil
}

// GetSession implements SessionService.
func (c *Controller) GetSession(ctx context.Context, req *apiv1alpha1.GetSessionRequest) (*apiv1alpha1.GetSessionResponse, error) {
	if err := c.record(ctx, "GetSession", req); err != nil {
		return nil, err
	}
	if _, err := uuid.Parse(req.GetSessionId()); err != nil {
		return nil, status.Error(codes.InvalidArgument, "session_id: value must be a valid UUID")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.session(req.GetSessionId())
	if s == nil {
		return nil, status.Error(codes.NotFound, "session not found")
	}
	return &apiv1alpha1.GetSessionResponse{Session: s}, nil
}

// CreateSession implements SessionService: idempotent on request_id, refused
// for a NotReady Agent, a volume source admitted by Admission and kept on the
// session (the admission token never is, as on the controller), the tool
// images kept on it unless WithoutToolImages.
func (c *Controller) CreateSession(ctx context.Context, req *apiv1alpha1.CreateSessionRequest) (*apiv1alpha1.CreateSessionResponse, error) {
	if err := c.record(ctx, "CreateSession", req); err != nil {
		return nil, err
	}
	if req.GetRequestId() == "" {
		return nil, status.Error(codes.InvalidArgument, "request_id: value length must be at least 1 characters")
	}
	if c.Prepare != nil {
		if err := c.Prepare(ctx, req); err != nil {
			return nil, err
		}
	}
	tenant := tenantOf(req.GetAgent())
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.NotReady[tenant] {
		return nil, status.Errorf(codes.FailedPrecondition, "agent %s has no ready revision", tenant)
	}
	if id, ok := c.requests[req.GetRequestId()]; ok {
		s := c.session(id)
		if s == nil || s.GetState() == apiv1alpha1.RuntimeState_RUNTIME_STATE_DELETED {
			// kagent's own answer: a request id names its Session for good.
			return nil, status.Error(codes.FailedPrecondition, "request_id belongs to a deleted Session")
		}
		return &apiv1alpha1.CreateSessionResponse{Session: s}, nil
	}
	if (req.GetVolumeSource() != nil || req.GetAdmissionToken() != "") && c.Admission != nil {
		if err := c.Admission(req); err != nil {
			return nil, err
		}
	}
	s := c.newSession(req.GetAgent().GetNamespace(), req.GetAgent().GetName(), req.GetName(), req.GetVolumeSource(), req.GetBindActor())
	if !c.WithoutToolImages {
		s.ToolImages = req.GetToolImages()
	}
	c.requests[req.GetRequestId()] = s.GetId()
	return &apiv1alpha1.CreateSessionResponse{Session: s}, nil
}

// DeleteSession implements SessionService: the caller's session ends in
// RUNTIME_STATE_DELETED and is gone from every read, its tasks with it.
func (c *Controller) DeleteSession(ctx context.Context, req *apiv1alpha1.DeleteSessionRequest) (*apiv1alpha1.DeleteSessionResponse, error) {
	if err := c.record(ctx, "DeleteSession", req); err != nil {
		return nil, err
	}
	if _, err := uuid.Parse(req.GetSessionId()); err != nil {
		return nil, status.Error(codes.InvalidArgument, "Session identifier is invalid")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.session(req.GetSessionId())
	if s == nil {
		return nil, status.Error(codes.NotFound, "Session not found")
	}
	s.State, s.A2AAuthority = apiv1alpha1.RuntimeState_RUNTIME_STATE_DELETED, ""
	delete(c.tasks, s.GetContextId())
	return &apiv1alpha1.DeleteSessionResponse{Session: proto.Clone(s).(*apiv1alpha1.Session)}, nil
}

// UpdateSessionName implements SessionService: the caller's own session only,
// as on the controller.
func (c *Controller) UpdateSessionName(ctx context.Context, req *apiv1alpha1.UpdateSessionNameRequest) (*apiv1alpha1.UpdateSessionNameResponse, error) {
	if err := c.record(ctx, "UpdateSessionName", req); err != nil {
		return nil, err
	}
	if _, err := uuid.Parse(req.GetSessionId()); err != nil {
		return nil, status.Error(codes.InvalidArgument, "session_id: value must be a valid UUID")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.session(req.GetSessionId())
	if s == nil {
		return nil, status.Error(codes.NotFound, "session not found")
	}
	s.Name = req.GetName()
	return &apiv1alpha1.UpdateSessionNameResponse{Session: proto.Clone(s).(*apiv1alpha1.Session)}, nil
}

// routed is the session a call addresses: the tenant must be the session's
// Agent, as the gateway resolves it.
func (c *Controller) routed(tenant, contextID string) (*apiv1alpha1.Session, error) {
	if tenant == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant is required")
	}
	s := c.session(contextID)
	if s == nil || tenantOf(s.GetAgent()) != tenant {
		return nil, status.Error(codes.NotFound, "session not found")
	}
	return s, nil
}

// ListTasks implements A2AService: the tasks of the context, through the
// session's Agent.
func (c *Controller) ListTasks(ctx context.Context, req *a2apb.ListTasksRequest) (*a2apb.ListTasksResponse, error) {
	if err := c.record(ctx, "ListTasks", req); err != nil {
		return nil, err
	}
	if err := checkA2AVersion(ctx); err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, err := c.routed(req.GetTenant(), req.GetContextId()); err != nil {
		return nil, err
	}
	all := c.tasks[req.GetContextId()]
	items, next, err := page(all, req.GetPageToken(), int(req.GetPageSize()))
	if err != nil {
		return nil, err
	}
	shaped := make([]*a2apb.Task, 0, len(items))
	for _, task := range items {
		shaped = append(shaped, shapeTask(task, req.HistoryLength, req.GetIncludeArtifacts()))
	}
	return &a2apb.ListTasksResponse{Tasks: shaped, NextPageToken: next, TotalSize: int32(len(all))}, nil // #nosec G115 -- a test fixture's task count
}

// GetTask implements A2AService: one task by id, through its session's Agent.
func (c *Controller) GetTask(ctx context.Context, req *a2apb.GetTaskRequest) (*a2apb.Task, error) {
	if err := c.record(ctx, "GetTask", req); err != nil {
		return nil, err
	}
	if err := checkA2AVersion(ctx); err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for contextID, tasks := range c.tasks {
		for _, task := range tasks {
			if task.GetId() != req.GetId() {
				continue
			}
			if _, err := c.routed(req.GetTenant(), contextID); err != nil {
				return nil, status.Error(codes.NotFound, "task not found")
			}
			return shapeTask(task, req.HistoryLength, true), nil
		}
	}
	return nil, status.Error(codes.NotFound, "task not found")
}

// shapeTask is a copy of task with its last historyLength messages (nil: all)
// and its artifacts only when asked for, as the gateway shapes a task.
func shapeTask(task *a2apb.Task, historyLength *int32, artifacts bool) *a2apb.Task {
	out := proto.Clone(task).(*a2apb.Task)
	if historyLength != nil {
		n := min(int(*historyLength), len(out.History))
		out.History = out.History[len(out.History)-n:]
	}
	if !artifacts {
		out.Artifacts = nil
	}
	return out
}

// SendStreamingMessage implements A2AService: the turn is accepted (a task
// in SUBMITTED), held open until the client hangs up, then finished with the
// agent's reply, as a turn outlives its observer.
func (c *Controller) SendStreamingMessage(req *a2apb.SendMessageRequest, stream grpc.ServerStreamingServer[a2apb.StreamResponse]) error {
	ctx := stream.Context()
	defer func() { c.turnEnded <- struct{}{} }()
	if err := c.record(ctx, "SendStreamingMessage", req); err != nil {
		return err
	}
	if err := checkA2AVersion(ctx); err != nil {
		return err
	}
	msg := req.GetMessage()
	if len(msg.GetParts()) == 0 {
		// a2a-go's handler refuses a message without parts.
		return status.Error(codes.InvalidArgument, "message parts is required")
	}
	c.mu.Lock()
	if _, err := c.routed(req.GetTenant(), msg.GetContextId()); err != nil {
		c.mu.Unlock()
		return err
	}
	task, err := c.acceptTurn(msg)
	if err != nil {
		c.mu.Unlock()
		return err
	}
	accepted := proto.Clone(task).(*a2apb.Task)
	c.mu.Unlock()

	if err := stream.Send(&a2apb.StreamResponse{Payload: &a2apb.StreamResponse_Task{Task: accepted}}); err != nil {
		return err
	}
	<-ctx.Done()
	if c.LongTurns {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if m := task.GetStatus().GetMessage(); m != nil {
		// a2a-go moves the status message into the history when the status
		// changes.
		task.History = append(task.History, m)
	}
	task.Status = &a2apb.TaskStatus{State: a2apb.TaskState_TASK_STATE_COMPLETED, Message: &a2apb.Message{
		MessageId: uuid.NewString(), ContextId: msg.GetContextId(), TaskId: task.GetId(), Role: a2apb.Role_ROLE_AGENT,
		Parts: []*a2apb.Part{{Content: &a2apb.Part_Text{Text: reply(msg)}}},
	}}
	return nil
}

// acceptTurn is the task a message runs in, its history holding the message:
// a new task in SUBMITTED, or with a task id the paused task it answers,
// resumed in WORKING. Call it with mu held.
func (c *Controller) acceptTurn(msg *a2apb.Message) (*a2apb.Task, error) {
	if msg.GetTaskId() == "" {
		task := &a2apb.Task{
			Id: uuid.NewString(), ContextId: msg.GetContextId(),
			Status:  &a2apb.TaskStatus{State: a2apb.TaskState_TASK_STATE_SUBMITTED},
			History: []*a2apb.Message{msg},
		}
		c.tasks[msg.GetContextId()] = append(c.tasks[msg.GetContextId()], task)
		return task, nil
	}
	i := slices.IndexFunc(c.tasks[msg.GetContextId()], func(t *a2apb.Task) bool { return t.GetId() == msg.GetTaskId() })
	if i < 0 {
		return nil, status.Error(codes.NotFound, "task not found")
	}
	task := c.tasks[msg.GetContextId()][i]
	if state := task.GetStatus().GetState(); state != a2apb.TaskState_TASK_STATE_INPUT_REQUIRED && state != a2apb.TaskState_TASK_STATE_AUTH_REQUIRED {
		return nil, status.Errorf(codes.FailedPrecondition, "task %s is %s and waits for no input", task.GetId(), state)
	}
	if c.Decide != nil {
		if err := c.Decide(task, msg); err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
	}
	if slices.Contains(msg.GetExtensions(), hitlExtensionURI) {
		// kagent drops a decision from the history and re-emits it as the
		// WORKING status message.
		task.Status = &a2apb.TaskStatus{State: a2apb.TaskState_TASK_STATE_WORKING, Message: msg}
		return task, nil
	}
	task.History = append(task.History, msg)
	task.Status = &a2apb.TaskStatus{State: a2apb.TaskState_TASK_STATE_WORKING}
	return task, nil
}

// reply is the agent's answer to msg: an echo of its text, or of the HITL
// decision it carries.
func reply(msg *a2apb.Message) string {
	if parts := msg.GetParts(); len(parts) > 0 {
		return fmt.Sprintf("echo: %s", parts[0].GetText())
	}
	return "resumed"
}
