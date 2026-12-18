// Package kagent calls the kagent controller's SessionService and the A2A
// service it serves, through agentgateway, as the caller: every call carries
// the caller's IdP token as `authorization: Bearer` and nothing else that
// identifies anyone. agentgateway verifies the token on the controller route
// and derives the identity header the controller reads from it, replacing any
// value a client sent; a client that set one would be dead weight through the
// gateway and impersonation without it.
//
// A2A calls are addressed the way the gateway routes them: the Agent as the
// request's tenant (<namespace>/<name>) and the session as the message's
// context id (the controller keeps a session's A2A context equal to its id).
// The x-kagent-agent-instance-id header is the gateway's to the runtime and is
// never sent from here.
//
// Every A2A call also carries the A2A-Version service parameter with the
// protocol version of the a2a-go this module builds with: from a2a-go 2.7.0
// a server treats a call without it as A2A 0.3 and refuses it.
package kagent

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"

	"github.com/a2aproject/a2a-go/v2/a2a"
	a2apb "github.com/a2aproject/a2a-go/v2/a2apb/v1"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/types/known/structpb"

	apiv1alpha1 "github.com/giantswarm/agent-manager/internal/kagent/gen/kagent/api/v1alpha1"
)

// Target schemes: plaintext h2c (the in-cluster agentgateway Service) and TLS
// (a public hostname).
const (
	SchemePlaintext = "grpc"
	SchemeTLS       = "grpcs"
)

const hitlExtensionURI = "https://kagent.dev/extensions/hitl/v1"

const (
	// pageSize is the controller's cap for ListSessions and ListTasks.
	pageSize = 100
	// maxSessionPages and maxTaskPages bound how far one call follows a
	// listing.
	maxSessionPages = MaxListedSessions / pageSize
	maxTaskPages    = MaxListedTasks / pageSize
	// maxMessageBytes bounds one response: a session's tasks carry its whole
	// history and artifacts.
	maxMessageBytes = 32 << 20
)

// MaxListedSessions is how many sessions of one Agent ListSessions reads in
// one call: what one request may cost, since a caller lists the sessions of
// every Agent of an organization or installation at once.
const MaxListedSessions = 2_000

// MaxListedTasks is how many tasks ListSessionTasks reads before it stops:
// a conversation's tasks are listed without their history, to address its
// turns, and only the turns answered are read whole.
const MaxListedTasks = 10_000

// ErrNoToken is returned for a call without a caller token: there is no
// other identity to make it with.
var ErrNoToken = errors.New("no caller token")

// Ref names an Agent.
type Ref struct {
	Namespace string
	Name      string
}

// Tenant is the A2A tenant the gateway resolves the Agent from.
func (r Ref) Tenant() string { return r.Namespace + "/" + r.Name }

// Client speaks to one kagent controller. It is safe for concurrent use.
type Client struct {
	sessions  apiv1alpha1.SessionServiceClient
	a2a       a2apb.A2AServiceClient
	closeConn func() error
}

// ParseTarget splits a grpc:// or grpcs:// target into the host:port the gRPC
// client dials and whether the connection uses TLS. A grpcs target without a
// port is 443; a grpc target must name its port.
func ParseTarget(target string) (hostPort string, useTLS bool, err error) {
	u, err := url.Parse(target)
	if err != nil {
		return "", false, fmt.Errorf("kagent target %q: %w", target, err)
	}
	switch u.Scheme {
	case SchemePlaintext:
	case SchemeTLS:
		useTLS = true
	default:
		return "", false, fmt.Errorf("kagent target %q must use the %s:// or %s:// scheme", target, SchemePlaintext, SchemeTLS)
	}
	if u.Host == "" || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.User != nil {
		return "", false, fmt.Errorf("kagent target %q must be %s://host[:port] with no path", target, u.Scheme)
	}
	if u.Port() != "" {
		return u.Host, useTLS, nil
	}
	if !useTLS {
		return "", false, fmt.Errorf("kagent target %q must name a port", target)
	}
	return net.JoinHostPort(u.Hostname(), "443"), true, nil
}

// Dial builds a Client for target. The connection is established lazily on
// the first call.
func Dial(target string) (*Client, error) {
	hostPort, useTLS, err := ParseTarget(target)
	if err != nil {
		return nil, err
	}
	creds := insecure.NewCredentials()
	if useTLS {
		creds = credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS12})
	}
	conn, err := grpc.NewClient(hostPort,
		grpc.WithTransportCredentials(creds),
		grpc.WithStatsHandler(otelgrpc.NewClientHandler()),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(maxMessageBytes)),
	)
	if err != nil {
		return nil, fmt.Errorf("kagent: dial %s: %w", target, err)
	}
	c := NewClient(conn)
	c.closeConn = conn.Close
	return c, nil
}

// NewClient builds a Client on an existing connection (tests use bufconn).
func NewClient(conn grpc.ClientConnInterface) *Client {
	return &Client{
		sessions:  apiv1alpha1.NewSessionServiceClient(conn),
		a2a:       a2apb.NewA2AServiceClient(a2aConn{conn}),
		closeConn: func() error { return nil },
	}
}

// a2aConn is the connection the A2A client calls through: it sets the
// A2A-Version service parameter on every unary and streaming call, so no A2A
// call can go without it and the session service's calls never carry it.
type a2aConn struct{ grpc.ClientConnInterface }

func (c a2aConn) Invoke(ctx context.Context, method string, args, reply any, opts ...grpc.CallOption) error {
	return c.ClientConnInterface.Invoke(withA2AVersion(ctx), method, args, reply, opts...)
}

func (c a2aConn) NewStream(ctx context.Context, desc *grpc.StreamDesc, method string, opts ...grpc.CallOption) (grpc.ClientStream, error) {
	return c.ClientConnInterface.NewStream(withA2AVersion(ctx), desc, method, opts...)
}

// withA2AVersion is ctx with A2A-Version set to the a2a-go protocol version,
// replacing any value: a server refuses a call that names more than one.
func withA2AVersion(ctx context.Context) context.Context {
	md, _ := metadata.FromOutgoingContext(ctx)
	md = md.Copy()
	md.Set(a2a.SvcParamVersion, string(a2a.Version))
	return metadata.NewOutgoingContext(ctx, md)
}

// Close releases the connection Dial opened.
func (c *Client) Close() error { return c.closeConn() }

// asCaller is ctx carrying the caller's bearer as the call's only identity.
func asCaller(ctx context.Context, token string) (context.Context, error) {
	if token == "" {
		return nil, ErrNoToken
	}
	return metadata.NewOutgoingContext(ctx, metadata.Pairs("authorization", "Bearer "+token)), nil
}

// SessionPage is one call's share of an Agent's sessions, in kagent's order
// (ascending session id). NextPageToken is empty when the listing is complete;
// otherwise it is kagent's opaque token to continue from.
type SessionPage struct {
	Sessions      []*apiv1alpha1.Session
	NextPageToken string
}

// ListSessions is SessionService/ListSessions for one Agent, from pageToken
// (empty: the start) through at most MaxListedSessions sessions. allCreators
// asks for every person's sessions, which the controller grants only to a
// caller authorized for it.
func (c *Client) ListSessions(ctx context.Context, token string, agent Ref, allCreators bool, pageToken string) (*SessionPage, error) {
	ctx, err := asCaller(ctx, token)
	if err != nil {
		return nil, err
	}
	out := &SessionPage{}
	for range maxSessionPages {
		resp, err := c.sessions.ListSessions(ctx, &apiv1alpha1.ListSessionsRequest{
			Agent:       &apiv1alpha1.ResourceReference{Namespace: agent.Namespace, Name: agent.Name},
			AllCreators: allCreators,
			Page:        &apiv1alpha1.PageRequest{Limit: pageSize, PageToken: pageToken},
		})
		if err != nil {
			return nil, err
		}
		out.Sessions = append(out.Sessions, resp.GetSessions()...)
		next := resp.GetPage().GetNextPageToken()
		if next != "" && next == pageToken {
			return nil, errors.New("kagent: ListSessions answered the page token it was sent")
		}
		pageToken = next
		if pageToken == "" {
			break
		}
	}
	out.NextPageToken = pageToken
	return out, nil
}

// GetSession is SessionService/GetSession.
func (c *Client) GetSession(ctx context.Context, token, sessionID string) (*apiv1alpha1.Session, error) {
	ctx, err := asCaller(ctx, token)
	if err != nil {
		return nil, err
	}
	resp, err := c.sessions.GetSession(ctx, &apiv1alpha1.GetSessionRequest{SessionId: sessionID})
	if err != nil {
		return nil, err
	}
	return resp.GetSession(), nil
}

// DeleteSession is SessionService/DeleteSession: the controller ends the
// session's runtime and answers the session in its final state.
func (c *Client) DeleteSession(ctx context.Context, token, sessionID string) (*apiv1alpha1.Session, error) {
	ctx, err := asCaller(ctx, token)
	if err != nil {
		return nil, err
	}
	resp, err := c.sessions.DeleteSession(ctx, &apiv1alpha1.DeleteSessionRequest{SessionId: sessionID})
	if err != nil {
		return nil, err
	}
	return resp.GetSession(), nil
}

// UpdateSessionName is SessionService/UpdateSessionName.
func (c *Client) UpdateSessionName(ctx context.Context, token, sessionID, name string) (*apiv1alpha1.Session, error) {
	ctx, err := asCaller(ctx, token)
	if err != nil {
		return nil, err
	}
	resp, err := c.sessions.UpdateSessionName(ctx, &apiv1alpha1.UpdateSessionNameRequest{SessionId: sessionID, Name: name})
	if err != nil {
		return nil, err
	}
	return resp.GetSession(), nil
}

// TaskListOptions shape the tasks ListSessionTasks reads. HistoryLength nil
// reads every task's whole history, 0 none; IncludeArtifacts adds the tasks'
// artifacts.
type TaskListOptions struct {
	HistoryLength    *int32
	IncludeArtifacts bool
}

// TaskList is a session's tasks, oldest first. Complete is false when the
// listing stopped at MaxListedTasks with tasks left.
type TaskList struct {
	Tasks    []*a2apb.Task
	Complete bool
}

// ListSessionTasks is A2AService/ListTasks addressed to the session's Agent
// and filtered by its context, walked to the end or MaxListedTasks: the
// conversation, oldest task first.
func (c *Client) ListSessionTasks(ctx context.Context, token string, agent Ref, contextID string, opts TaskListOptions) (*TaskList, error) {
	ctx, err := asCaller(ctx, token)
	if err != nil {
		return nil, err
	}
	out := &TaskList{}
	pageToken := ""
	size := int32(pageSize)
	for range maxTaskPages {
		resp, err := c.a2a.ListTasks(ctx, &a2apb.ListTasksRequest{
			Tenant:           agent.Tenant(),
			ContextId:        contextID,
			PageSize:         &size,
			PageToken:        pageToken,
			HistoryLength:    opts.HistoryLength,
			IncludeArtifacts: &opts.IncludeArtifacts,
		})
		if err != nil {
			return nil, err
		}
		out.Tasks = append(out.Tasks, resp.GetTasks()...)
		pageToken = resp.GetNextPageToken()
		if pageToken == "" {
			out.Complete = true
			break
		}
	}
	return out, nil
}

// GetSessionTask is A2AService/GetTask addressed to the session's Agent: one
// task with its whole history. The caller checks it belongs to the session.
func (c *Client) GetSessionTask(ctx context.Context, token string, agent Ref, taskID string) (*a2apb.Task, error) {
	ctx, err := asCaller(ctx, token)
	if err != nil {
		return nil, err
	}
	return c.a2a.GetTask(ctx, &a2apb.GetTaskRequest{Tenant: agent.Tenant(), Id: taskID})
}

// SessionCreate is what CreateSession asks for: the Agent, the idempotency
// key and the display name, and for a session in a workspace the volume
// source and the admission token that admits it.
type SessionCreate struct {
	Agent Ref
	// RequestID makes a retry idempotent: the controller keys it on
	// (creator, request_id).
	RequestID string
	// Name is the display name; empty leaves the session unnamed.
	Name string
	// VolumeSource is the workspace volume the session works in and how its
	// actor mounts it; nil for a session without one, which leaves the
	// request as it always was.
	VolumeSource *apiv1alpha1.SessionVolumeSource
	// AdmissionToken is the proof the controller's admission verifies for
	// VolumeSource. The controller stores and shows it nowhere.
	AdmissionToken string
	// BindActor tells the controller the caller binds the session's actor in
	// muster once it exists: only then does a session without VolumeSource
	// list muster as a provider, where the egress gateway hands the actor its
	// own JWT in place of the caller's credential.
	BindActor bool
	// ToolImages are the digest-pinned tool images the session's actor
	// mounts read-only at /opt/kagent/tools/<name>, each with the egress
	// origins its tools need; nil for none. A controller without session
	// tool images ignores them: the created session then lists none.
	ToolImages []*apiv1alpha1.SessionToolImage
}

// CreateSession is SessionService/CreateSession.
func (c *Client) CreateSession(ctx context.Context, token string, in SessionCreate) (*apiv1alpha1.Session, error) {
	ctx, err := asCaller(ctx, token)
	if err != nil {
		return nil, err
	}
	resp, err := c.sessions.CreateSession(ctx, &apiv1alpha1.CreateSessionRequest{
		Agent:          &apiv1alpha1.ResourceReference{Namespace: in.Agent.Namespace, Name: in.Agent.Name},
		RequestId:      in.RequestID,
		Name:           in.Name,
		VolumeSource:   in.VolumeSource,
		AdmissionToken: in.AdmissionToken,
		BindActor:      in.BindActor,
		ToolImages:     in.ToolImages,
	})
	if err != nil {
		return nil, err
	}
	return resp.GetSession(), nil
}

// Message is one user message of a session's conversation.
type Message struct {
	// ContextID is the session's A2A context.
	ContextID string
	MessageID string
	// TaskID is the paused task (INPUT_REQUIRED, AUTH_REQUIRED) the message
	// answers; empty starts a task.
	TaskID string
	// Text is the message's text part; empty sends none.
	Text string
	// HITL is a decision of the kagent HITL extension, a JSON object such as
	// AskUserResponse, carried in the message's metadata under the
	// extension's URI.
	HITL any
}

// SendMessage opens A2AService/SendStreamingMessage with one user message to
// the session (the Agent as tenant, the session as the message's context) and
// answers the first event, the gateway's acknowledgement that the runtime
// took the turn, then closes the stream: disconnecting an observer does not
// cancel the turn, and the session's tasks show it finish.
func (c *Client) SendMessage(ctx context.Context, token string, agent Ref, m Message) (*a2apb.StreamResponse, error) {
	ctx, err := asCaller(ctx, token)
	if err != nil {
		return nil, err
	}
	msg := &a2apb.Message{
		MessageId: m.MessageID,
		ContextId: m.ContextID,
		TaskId:    m.TaskID,
		Role:      a2apb.Role_ROLE_USER,
	}
	if m.Text != "" {
		msg.Parts = []*a2apb.Part{{Content: &a2apb.Part_Text{Text: m.Text}}}
	}
	if m.HITL != nil {
		payload, err := hitlPayload(m.HITL)
		if err != nil {
			return nil, err
		}
		msg.Metadata = &structpb.Struct{Fields: map[string]*structpb.Value{hitlExtensionURI: structpb.NewStructValue(payload)}}
		msg.Extensions = []string{hitlExtensionURI}
	}
	ctx = metadata.AppendToOutgoingContext(ctx, a2a.SvcParamExtensions, hitlExtensionURI)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := c.a2a.SendStreamingMessage(ctx, &a2apb.SendMessageRequest{Tenant: agent.Tenant(), Message: msg})
	if err != nil {
		return nil, err
	}
	first, err := stream.Recv()
	if errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("kagent: the message stream ended before the turn was accepted")
	}
	return first, err
}
