package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/giantswarm/mcp-oauth/handler"
	"github.com/giantswarm/mcp-oauth/providers"
	"github.com/mark3labs/mcp-go/mcp"

	a2apb "github.com/a2aproject/a2a-go/v2/a2apb/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	kubefake "k8s.io/client-go/kubernetes/fake"

	"github.com/giantswarm/agent-manager/internal/agents"
	"github.com/giantswarm/agent-manager/internal/idtoken"
	"github.com/giantswarm/agent-manager/internal/kagent"
	apiv1 "github.com/giantswarm/agent-manager/internal/kagent/gen/kagent/api/v1"
	"github.com/giantswarm/agent-manager/internal/kagent/kagenttest"
	"github.com/giantswarm/agent-manager/internal/kube"
	"github.com/giantswarm/agent-manager/internal/kube/kubetest"
	"github.com/giantswarm/agent-manager/internal/muster"
)

const callerToken = "caller-id-token"

func newSessionService(t *testing.T) (*agents.Service, *kagenttest.Controller) {
	t.Helper()
	ctrl, conn := kagenttest.New(t)
	dyn := kubetest.NewDynamicClient()
	renderAgent(t, dyn, "kagent", "sre")
	typed := kubefake.NewClientset()
	// muster's session bindings, accepting every bind and unbind.
	bindings := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	t.Cleanup(bindings.Close)
	binder, err := muster.New(bindings.URL+"/session-bindings", nil)
	require.NoError(t, err)
	svc := agents.New(kube.NewServiceAccountProvider(kube.FromInterfaces(dyn, typed, typed.Discovery())), embeddedChart{}, nil, agents.InProcessPinner(pinner{}), agents.Config{
		DefaultNamespace: "kagent", Version: "test", Sessions: kagent.NewClient(conn), Bindings: binder,
	}, nil)
	return svc, ctrl
}

// renderAgent is the Agent the agent chart's release renders, without
// tools: what a Session's binding reads the toolset from.
func renderAgent(t *testing.T, dyn dynamic.Interface, namespace, name string) {
	t.Helper()
	_, err := dyn.Resource(agentGVR).Namespace(namespace).Create(t.Context(), &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "api.kagent.dev/v1alpha3", "kind": "Agent",
		"metadata": map[string]any{"name": name, "namespace": namespace},
		"spec":     map[string]any{"template": map[string]any{"tools": []any{}}},
	}}, metav1.CreateOptions{})
	require.NoError(t, err)
}

// asCaller is the identity the OAuth layer attaches: the caller and the IdP
// token the session operations present.
func asCaller(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := handler.ContextWithUserInfo(r.Context(), &providers.UserInfo{Email: "admin@lab.local"})
		next.ServeHTTP(w, r.WithContext(idtoken.ContextWith(ctx, callerToken)))
	})
}

func waitTurn(t *testing.T, ctrl *kagenttest.Controller) {
	t.Helper()
	select {
	case <-ctrl.TurnEnded():
	case <-time.After(5 * time.Second):
		t.Fatal("the turn's stream stayed open")
	}
}

func TestSessionsOverREST(t *testing.T) {
	svc, ctrl := newSessionService(t)
	mux := http.NewServeMux()
	NewREST(svc, nil).Register(mux)
	h := asCaller(mux)

	code, info := do(t, h, http.MethodGet, Prefix+"/info", nil)
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, true, info["capabilities"].(map[string]any)["sessions"])

	code, body := do(t, h, http.MethodPost, Prefix+"/agents/kagent/sre/sessions", map[string]any{"message": "hello", "requestId": "req-1"})
	require.Equal(t, http.StatusCreated, code, body)
	session := body["session"].(map[string]any)
	assert.Equal(t, "RUNTIME_STATE_READY", session["state"])
	assert.Equal(t, "TASK_STATE_SUBMITTED", body["turn"].(map[string]any)["task"].(map[string]any)["status"].(map[string]any)["state"])
	waitTurn(t, ctrl)

	code, body = do(t, h, http.MethodGet, Prefix+"/sessions/"+session["id"].(string), nil)
	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, "summary", body["detail"])
	turns := body["turns"].([]any)
	require.Len(t, turns, 1)
	assert.Equal(t, "echo: hello", turns[0].(map[string]any)["reply"])
	assert.NotContains(t, body, "tasks")

	code, body = do(t, h, http.MethodGet, Prefix+"/sessions/"+session["id"].(string)+"?detail=full&lastTurns=1&maxBytes=50000", nil)
	require.Equal(t, http.StatusOK, code, body)
	tasks := body["tasks"].([]any)
	require.Len(t, tasks, 1)
	assert.Equal(t, "TASK_STATE_COMPLETED", tasks[0].(map[string]any)["status"].(map[string]any)["state"])

	code, body = do(t, h, http.MethodGet, Prefix+"/sessions/"+session["id"].(string)+"/turns/last", nil)
	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, tasks[0].(map[string]any)["id"], body["taskId"])
	assert.Equal(t, "transcript", body["detail"])
	assert.Len(t, body["messages"], 2, "the user's message and the reply")

	code, body = do(t, h, http.MethodGet, Prefix+"/sessions/"+session["id"].(string)+"/turns/0?fromMessage=1&detail=full", nil)
	require.Equal(t, http.StatusOK, code, body)
	assert.Len(t, body["history"], 1)

	// maxBytes bounds the body as sent: compact, not indented.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, Prefix+"/sessions/"+session["id"].(string)+"?detail=transcript", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	assert.NotContains(t, rec.Body.String(), "\n  ")

	for _, query := range []string{"?maxBytes=lots", "?lastTurns=-1", "?detail=everything"} {
		code, body = do(t, h, http.MethodGet, Prefix+"/sessions/"+session["id"].(string)+query, nil)
		assert.Equal(t, http.StatusBadRequest, code, query)
		assert.Equal(t, "invalid_request", body["error"].(map[string]any)["code"], query)
	}
	code, _ = do(t, h, http.MethodGet, Prefix+"/sessions/"+session["id"].(string)+"/turns/0?fromMessage=x", nil)
	assert.Equal(t, http.StatusBadRequest, code)
	code, _ = do(t, h, http.MethodGet, Prefix+"/sessions/"+session["id"].(string)+"/turns/5", nil)
	assert.Equal(t, http.StatusNotFound, code)

	code, body = do(t, h, http.MethodGet, Prefix+"/agents/kagent/sre/sessions?allCreators=true", nil)
	require.Equal(t, http.StatusOK, code, body)
	assert.Len(t, body["sessions"], 1)
	assert.Equal(t, map[string]any{"namespace": "kagent", "name": "sre"}, body["agent"])

	// Without a message the session is only created: no turn, nothing sent.
	calls := len(ctrl.Calls())
	code, body = do(t, h, http.MethodPost, Prefix+"/agents/kagent/sre/sessions", map[string]any{"sessionName": "attachments"})
	require.Equal(t, http.StatusCreated, code, body)
	assert.Equal(t, "attachments", body["session"].(map[string]any)["name"])
	assert.NotContains(t, body, "turn")
	require.Len(t, ctrl.Calls(), calls+1)
	assert.Equal(t, "CreateSession", ctrl.Calls()[calls].Method)

	// Unknown fields are refused, as on every write.
	code, _ = do(t, h, http.MethodPost, Prefix+"/agents/kagent/sre/sessions", map[string]any{"message": "hi", "agentInstance": "x"})
	assert.Equal(t, http.StatusBadRequest, code)

	// A workspace grant starts the session in the workspace; one kagent would
	// refuse is refused here with the reason, and the grant is echoed nowhere.
	signer := kagenttest.NewSigner(t)
	grant := signer.Sign(t, "admin@lab.local", 5*time.Minute, kagenttest.WorkspaceGrant())
	code, body = do(t, h, http.MethodPost, Prefix+"/agents/kagent/sre/sessions", map[string]any{"message": "hello", "requestId": "req-2", "workspaceGrant": grant})
	require.Equal(t, http.StatusCreated, code, body)
	assert.Equal(t, "kagent/platform", body["workspace"])
	assert.Equal(t, "nfs.csi.k8s.io", body["session"].(map[string]any)["volumeSource"].(map[string]any)["volume"].(map[string]any)["csiDriver"])
	waitTurn(t, ctrl)
	var last *apiv1.CreateSessionRequest
	for _, call := range ctrl.Calls() {
		if call.Method == "CreateSession" {
			last = call.Request.(*apiv1.CreateSessionRequest)
		}
	}
	assert.Equal(t, grant, last.GetAdmissionToken())
	code, body = do(t, h, http.MethodPost, Prefix+"/agents/kagent/sre/sessions", map[string]any{"message": "hello", "workspaceGrant": signer.Sign(t, "dev@lab.local", 5*time.Minute, kagenttest.WorkspaceGrant())})
	assert.Equal(t, http.StatusForbidden, code)
	assert.Equal(t, "forbidden", body["error"].(map[string]any)["code"])
	assert.Contains(t, body["error"].(map[string]any)["message"], "names another person")
	assert.NotContains(t, fmt.Sprint(body), grant[:16])

	// DELETE ends the caller's session; it is gone from every read after.
	code, body = do(t, h, http.MethodDelete, Prefix+"/sessions/"+session["id"].(string), nil)
	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, "RUNTIME_STATE_DELETED", body["session"].(map[string]any)["state"])
	code, _ = do(t, h, http.MethodGet, Prefix+"/sessions/"+session["id"].(string), nil)
	assert.Equal(t, http.StatusNotFound, code)
	theirs := ctrl.AddSessionOf("dev@lab.local", "kagent", "sre")
	code, body = do(t, h, http.MethodDelete, Prefix+"/sessions/"+theirs.GetId(), nil)
	assert.Equal(t, http.StatusNotFound, code)
	assert.Equal(t, "not_found", body["error"].(map[string]any)["code"])

	ctrl.NotReady["kagent/fresh"] = true
	code, body = do(t, h, http.MethodPost, Prefix+"/agents/kagent/fresh/sessions", map[string]any{"message": "hi"})
	assert.Equal(t, http.StatusConflict, code)
	assert.Equal(t, "conflict", body["error"].(map[string]any)["code"])

	// Without the caller's token nothing is sent.
	calls = len(ctrl.Calls())
	code, body = do(t, mux, http.MethodGet, Prefix+"/agents/kagent/sre/sessions", nil)
	assert.Equal(t, http.StatusUnauthorized, code)
	assert.Equal(t, "unauthenticated", body["error"].(map[string]any)["code"])
	assert.Len(t, ctrl.Calls(), calls)
}

func TestSessionsOverMCP(t *testing.T) {
	svc, ctrl := newSessionService(t)
	srv := NewMCPServer(svc, "test")
	ctx := idtoken.ContextWith(t.Context(), callerToken)

	text, isErr := callToolCtx(t, ctx, srv, ToolStartSession, map[string]any{"name": "sre", "message": "hello", "sessionName": "triage"})
	require.False(t, isErr, text)
	var started struct {
		Session struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"session"`
	}
	require.NoError(t, json.Unmarshal([]byte(text), &started))
	assert.Equal(t, "triage", started.Session.Name)
	waitTurn(t, ctrl)

	text, isErr = callToolCtx(t, ctx, srv, ToolGetSession, map[string]any{"sessionId": started.Session.ID})
	require.False(t, isErr, text)
	assert.Contains(t, text, `"reply":"echo: hello"`)

	text, isErr = callToolCtx(t, ctx, srv, ToolGetSession, map[string]any{"sessionId": started.Session.ID, "detail": "full", "lastTurns": 1, "maxBytes": 50000})
	require.False(t, isErr, text)
	assert.Contains(t, text, `"tasks":[`)

	text, isErr = callToolCtx(t, ctx, srv, ToolGetSession, map[string]any{"sessionId": started.Session.ID, "maxBytes": 10})
	assert.True(t, isErr)
	assert.Contains(t, text, "invalid_request")

	// turn takes an index as a number as well as a string.
	for _, turn := range []any{0, "0", "last"} {
		text, isErr = callToolCtx(t, ctx, srv, ToolGetSessionTurn, map[string]any{"sessionId": started.Session.ID, "turn": turn})
		require.False(t, isErr, text)
		assert.Contains(t, text, `"text":"echo: hello"`)
	}
	text, isErr = callToolCtx(t, ctx, srv, ToolGetSessionTurn, map[string]any{"sessionId": started.Session.ID, "turn": 0, "toolCall": 0})
	assert.True(t, isErr)
	assert.Contains(t, text, "no tool call")

	text, isErr = callToolCtx(t, ctx, srv, ToolListSessions, map[string]any{"name": "sre"})
	require.False(t, isErr, text)
	assert.Contains(t, text, started.Session.ID)

	// Without a message the session is only created, with no turn.
	calls := len(ctrl.Calls())
	text, isErr = callToolCtx(t, ctx, srv, ToolStartSession, map[string]any{"name": "sre"})
	require.False(t, isErr, text)
	assert.Contains(t, text, `"session":`)
	assert.NotContains(t, text, `"turn"`)
	require.Len(t, ctrl.Calls(), calls+1)
	assert.Equal(t, "CreateSession", ctrl.Calls()[calls].Method)

	text, isErr = callToolCtx(t, ctx, srv, ToolStartSession, map[string]any{"name": "sre", "message": " "})
	assert.True(t, isErr)
	assert.Contains(t, text, "invalid_request")

	// With a workspace grant, as the person it names.
	person := handler.ContextWithUserInfo(ctx, &providers.UserInfo{ID: "dex-admin", Email: "admin@lab.local"})
	signer := kagenttest.NewSigner(t)
	grant := signer.Sign(t, "admin@lab.local", 5*time.Minute, kagenttest.WorkspaceGrant())
	text, isErr = callToolCtx(t, person, srv, ToolStartSession, map[string]any{"name": "sre", "message": "hello", "workspaceGrant": grant})
	require.False(t, isErr, text)
	assert.Contains(t, text, `"workspace":"kagent/platform"`)
	assert.Contains(t, text, `"csiDriver":"nfs.csi.k8s.io"`)
	assert.NotContains(t, text, grant[:16])
	waitTurn(t, ctrl)
	text, isErr = callToolCtx(t, person, srv, ToolStartSession, map[string]any{"name": "sre", "message": "hello", "workspaceGrant": signer.Sign(t, "admin@lab.local", -time.Minute, kagenttest.WorkspaceGrant())})
	assert.True(t, isErr)
	assert.Contains(t, text, "forbidden")
	assert.Contains(t, text, "expired at")

	// delete_session removes the caller's own session and refuses another's.
	text, isErr = callToolCtx(t, ctx, srv, ToolDeleteSession, map[string]any{"sessionId": started.Session.ID})
	require.False(t, isErr, text)
	assert.Contains(t, text, `"state":"RUNTIME_STATE_DELETED"`)
	text, isErr = callToolCtx(t, ctx, srv, ToolListSessions, map[string]any{"name": "sre"})
	require.False(t, isErr, text)
	assert.NotContains(t, text, started.Session.ID)
	theirs := ctrl.AddSessionOf("dev@lab.local", "kagent", "sre")
	text, isErr = callToolCtx(t, ctx, srv, ToolDeleteSession, map[string]any{"sessionId": theirs.GetId()})
	assert.True(t, isErr)
	assert.Contains(t, text, "not_found")
	text, isErr = callToolCtx(t, ctx, srv, ToolDeleteSession, map[string]any{})
	assert.True(t, isErr)
	assert.Contains(t, text, "invalid_request")

	text, isErr = callTool(t, srv, ToolListSessions, map[string]any{"name": "sre"})
	assert.True(t, isErr)
	assert.Contains(t, text, "unauthenticated")
}

func TestGetSessionAnswersAWholeSessionOverMCP(t *testing.T) {
	svc, ctrl := newSessionService(t)
	srv := NewMCPServer(svc, "test")
	ctx := idtoken.ContextWith(t.Context(), callerToken)
	// 250 turns of 5 kB each: more turns than a summary reads and more bytes
	// than the former ceiling.
	tasks := make([]*a2apb.Task, 250)
	for i := range tasks {
		tasks[i] = &a2apb.Task{
			Id:      fmt.Sprintf("task-%d", i),
			Status:  &a2apb.TaskStatus{State: a2apb.TaskState_TASK_STATE_COMPLETED},
			History: []*a2apb.Message{kagenttest.Message(a2apb.Role_ROLE_USER, kagenttest.Text(strings.Repeat("x", 5000)))},
		}
	}
	s := ctrl.AddSession("kagent", "sre", tasks...)
	type answer struct {
		Tasks        []json.RawMessage `json:"tasks"`
		Turns        []json.RawMessage `json:"turns"`
		TotalTurns   int               `json:"totalTurns"`
		OmittedTurns int               `json:"omittedTurns"`
		Truncated    bool              `json:"truncated"`
		Hint         string            `json:"hint"`
	}
	get := func(args map[string]any) (answer, string) {
		t.Helper()
		args["sessionId"] = s.GetId()
		text, isErr := callToolCtx(t, ctx, srv, ToolGetSession, args)
		require.False(t, isErr, text)
		var got answer
		require.NoError(t, json.Unmarshal([]byte(text), &got))
		return got, text
	}

	got, text := get(map[string]any{"detail": "full", "maxBytes": agents.MaxSessionMaxBytes})
	assert.Greater(t, len(text), 1<<20)
	assert.False(t, got.Truncated)
	assert.Zero(t, got.OmittedTurns)
	assert.Equal(t, 250, got.TotalTurns)
	stored := ctrl.Tasks(s.GetContextId())
	require.Len(t, got.Tasks, len(stored))
	for i, raw := range got.Tasks {
		var task a2apb.Task
		require.NoError(t, protojson.Unmarshal(raw, &task))
		assert.True(t, proto.Equal(stored[i], &task), "turn %d is the task verbatim", i)
	}

	// The default budget stays small.
	got, text = get(map[string]any{"detail": "full"})
	assert.True(t, got.Truncated)
	assert.LessOrEqual(t, len(text), agents.DefaultSessionMaxBytes)

	// summary and transcript still read at most 200 turns.
	for _, detail := range []string{"summary", "transcript"} {
		got, _ = get(map[string]any{"detail": detail, "maxBytes": agents.MaxSessionMaxBytes})
		assert.Len(t, got.Turns, 200, detail)
		assert.Equal(t, 50, got.OmittedTurns, detail)
		assert.True(t, got.Truncated, detail)
		assert.Contains(t, got.Hint, "detail full", detail)
		assert.NotContains(t, got.Hint, "raise maxBytes", detail)
	}

	for _, tool := range []string{ToolGetSession, ToolGetSessionTurn} {
		text, isErr := callToolCtx(t, ctx, srv, tool, map[string]any{"sessionId": s.GetId(), "turn": "last", "maxBytes": agents.MaxSessionMaxBytes + 1})
		assert.True(t, isErr, tool)
		assert.Contains(t, text, "invalid_request", tool)
		assert.Contains(t, text, fmt.Sprint(32<<20), tool)
	}

	tools := srv.ListTools()
	desc := tools[ToolGetSession].Tool.Description
	assert.Contains(t, desc, "write it to a file")
	assert.Contains(t, desc, "--output json")
	assert.Contains(t, desc, "customer data")
	assert.Contains(t, desc, "at most 200 turns")
	desc = tools[ToolGetSessionTurn].Tool.Description
	assert.Contains(t, desc, "write it to a file")
	assert.Contains(t, desc, "customer data")
}

func TestSessionsUnsupportedWithoutATarget(t *testing.T) {
	svc, _ := newService(t)
	mux := http.NewServeMux()
	NewREST(svc, nil).Register(mux)
	req := httptest.NewRequest(http.MethodPost, Prefix+"/agents/kagent/sre/sessions", bytes.NewBufferString(`{"message":"hi"}`))
	rec := httptest.NewRecorder()
	asCaller(mux).ServeHTTP(rec, req)
	assert.Equal(t, http.StatusNotImplemented, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "--kagent-target")
}

// list_sessions answers at most kagent.MaxListedSessions and a token that
// continues the listing, over MCP and REST.
func TestListSessionsContinuesPastItsBound(t *testing.T) {
	svc, ctrl := newSessionService(t)
	for range kagent.MaxListedSessions + 1 {
		ctrl.AddSession("kagent", "sre")
	}
	type list struct {
		Sessions      []json.RawMessage `json:"sessions"`
		NextPageToken string            `json:"nextPageToken"`
		Hint          string            `json:"hint"`
	}

	t.Run("mcp", func(t *testing.T) {
		srv := NewMCPServer(svc, "test")
		ctx := idtoken.ContextWith(t.Context(), callerToken)

		text, isErr := callToolCtx(t, ctx, srv, ToolListSessions, map[string]any{"name": "sre"})
		require.False(t, isErr, text)
		var first list
		require.NoError(t, json.Unmarshal([]byte(text), &first))
		assert.Len(t, first.Sessions, kagent.MaxListedSessions)
		require.NotEmpty(t, first.NextPageToken)
		assert.Contains(t, first.Hint, "pageToken")

		text, isErr = callToolCtx(t, ctx, srv, ToolListSessions, map[string]any{"name": "sre", "pageToken": first.NextPageToken})
		require.False(t, isErr, text)
		var rest list
		require.NoError(t, json.Unmarshal([]byte(text), &rest))
		assert.Len(t, rest.Sessions, 1)
		assert.NotContains(t, text, "nextPageToken")
		assert.NotContains(t, text, "hint")
	})

	t.Run("rest", func(t *testing.T) {
		mux := http.NewServeMux()
		NewREST(svc, nil).Register(mux)
		h := asCaller(mux)
		path := Prefix + "/agents/kagent/sre/sessions"

		code, body := do(t, h, http.MethodGet, path, nil)
		require.Equal(t, http.StatusOK, code, body)
		assert.Len(t, body["sessions"], kagent.MaxListedSessions)
		next, _ := body["nextPageToken"].(string)
		require.NotEmpty(t, next)

		code, body = do(t, h, http.MethodGet, path+"?pageToken="+url.QueryEscape(next), nil)
		require.Equal(t, http.StatusOK, code, body)
		assert.Len(t, body["sessions"], 1)
		assert.NotContains(t, body, "nextPageToken")

		code, body = do(t, h, http.MethodGet, path+"?pageToken="+strings.Repeat("a", agents.MaxPageTokenLength+1), nil)
		assert.Equal(t, http.StatusBadRequest, code, body)
	})
}

func TestSendSessionMessageOverMCP(t *testing.T) {
	svc, ctrl := newSessionService(t)
	srv := NewMCPServer(svc, "test")
	ctx := idtoken.ContextWith(t.Context(), callerToken)

	text, isErr := callToolCtx(t, ctx, srv, ToolStartSession, map[string]any{"name": "sre", "message": "hello"})
	require.False(t, isErr, text)
	var started struct {
		Session struct {
			ID string `json:"id"`
		} `json:"session"`
	}
	require.NoError(t, json.Unmarshal([]byte(text), &started))
	waitTurn(t, ctrl)

	text, isErr = callToolCtx(t, ctx, srv, ToolSendSessionMessage, map[string]any{"sessionId": started.Session.ID, "message": "and now?", "requestId": "req-1"})
	require.False(t, isErr, text)
	assert.Contains(t, text, `"turn":{"task":`)
	assert.NotContains(t, text, `"resumed"`)
	waitTurn(t, ctrl)
	text, isErr = callToolCtx(t, ctx, srv, ToolGetSession, map[string]any{"sessionId": started.Session.ID})
	require.False(t, isErr, text)
	assert.Contains(t, text, `"reply":"echo: and now?"`)

	// Without a message and nothing to answer, a message is required.
	text, isErr = callToolCtx(t, ctx, srv, ToolSendSessionMessage, map[string]any{"sessionId": started.Session.ID})
	assert.True(t, isErr)
	assert.Contains(t, text, "invalid_request")
}

// pausedSession is a session whose last turn waits on a question.
func pausedSession(t *testing.T, ctrl *kagenttest.Controller) string {
	t.Helper()
	request, err := structpb.NewStruct(map[string]any{"type": "ask_user_request", "id": "ask-1", "questions": []any{
		map[string]any{"question": "Which cluster?", "choices": []any{"staging", "production"}},
	}})
	require.NoError(t, err)
	paused := &a2apb.Task{Id: "task-q", Status: &a2apb.TaskStatus{State: a2apb.TaskState_TASK_STATE_INPUT_REQUIRED, Message: &a2apb.Message{
		Role: a2apb.Role_ROLE_AGENT, Extensions: []string{hitlURI},
		Metadata: &structpb.Struct{Fields: map[string]*structpb.Value{hitlURI: structpb.NewStructValue(request)}},
	}}}
	return ctrl.AddSession("kagent", "sre", paused).GetId()
}

const hitlURI = "https://kagent.dev/extensions/hitl/v1"

// formElicitation declares form elicitation in a 2026-07-28 request.
func formElicitation() map[string]any {
	extra := modernMeta(false)
	extra["_meta"].(map[string]any)[mcp.MetaKeyClientCapabilities] = map[string]any{"elicitation": map[string]any{"form": map[string]any{}}}
	return extra
}

// A paused turn is answered by the person through a form elicitation, never
// by the caller's arguments.
func TestSendSessionMessageAsksThePersonToAnswerAPausedTurn(t *testing.T) {
	svc, ctrl := newSessionService(t)
	srv := NewMCPServer(svc, "test")
	ctx := idtoken.ContextWith(t.Context(), callerToken)
	session := pausedSession(t, ctrl)
	arguments := map[string]any{"sessionId": session}

	response := rawCall(t, ctx, srv, toolCall(ToolSendSessionMessage, arguments, formElicitation()))
	require.Nil(t, response["error"], response)
	result := response["result"].(map[string]any)
	require.Equal(t, "input_required", result["resultType"])
	request := result["inputRequests"].(map[string]any)[turnInputKey].(map[string]any)
	assert.Equal(t, "elicitation/create", request["method"])
	params := request["params"].(map[string]any)
	assert.Equal(t, "form", params["mode"])
	assert.Equal(t, []any{"staging", "production"}, params["requestedSchema"].(map[string]any)["properties"].(map[string]any)["q1"].(map[string]any)["enum"])
	assert.Empty(t, methodCalls(ctrl, "SendStreamingMessage"), "nothing is sent before the person answers")

	retry := formElicitation()
	retry["requestState"] = result["requestState"]
	retry["inputResponses"] = map[string]any{turnInputKey: map[string]any{"action": "accept", "content": map[string]any{"q1": "staging"}}}
	response = rawCall(t, ctx, srv, toolCall(ToolSendSessionMessage, arguments, retry))
	require.Nil(t, response["error"], response)
	text := resultText(t, response)
	assert.Contains(t, text, `"resumed":true`)
	assert.Contains(t, text, `"id":"task-q"`)
	sends := methodCalls(ctrl, "SendStreamingMessage")
	require.Len(t, sends, 1)
	msg := sends[0].(*a2apb.SendMessageRequest).GetMessage()
	assert.Equal(t, "task-q", msg.GetTaskId())
	assert.Equal(t, map[string]any{"type": "ask_user_response", "id": "ask-1", "answers": []any{map[string]any{"answer": []any{"staging"}}}}, msg.GetMetadata().AsMap()[hitlURI])
}

func TestSendSessionMessageSendsNothingWhenThePersonDeclines(t *testing.T) {
	for _, action := range []string{"decline", "cancel"} {
		t.Run(action, func(t *testing.T) {
			svc, ctrl := newSessionService(t)
			srv := NewMCPServer(svc, "test")
			ctx := idtoken.ContextWith(t.Context(), callerToken)
			arguments := map[string]any{"sessionId": pausedSession(t, ctrl)}

			result := rawCall(t, ctx, srv, toolCall(ToolSendSessionMessage, arguments, formElicitation()))["result"].(map[string]any)
			retry := formElicitation()
			retry["requestState"] = result["requestState"]
			retry["inputResponses"] = map[string]any{turnInputKey: map[string]any{"action": action}}
			response := rawCall(t, ctx, srv, toolCall(ToolSendSessionMessage, arguments, retry))
			assert.Equal(t, true, response["result"].(map[string]any)["isError"], response)
			assert.Contains(t, resultText(t, response), "nothing was sent")
			assert.Empty(t, methodCalls(ctrl, "SendStreamingMessage"))
		})
	}
}

func TestSendSessionMessageWithoutFormElicitationIsRefused(t *testing.T) {
	svc, ctrl := newSessionService(t)
	srv := NewMCPServer(svc, "test")
	ctx := idtoken.ContextWith(t.Context(), callerToken)
	arguments := map[string]any{"sessionId": pausedSession(t, ctrl)}

	for name, extra := range map[string]map[string]any{"no elicitation": modernMeta(false), "url only": modernMeta(true)} {
		response := rawCall(t, ctx, srv, toolCall(ToolSendSessionMessage, arguments, extra))
		assert.Equal(t, true, response["result"].(map[string]any)["isError"], name)
		assert.Contains(t, resultText(t, response), "form elicitation", name)
	}
	assert.Empty(t, methodCalls(ctrl, "SendStreamingMessage"))
}

// methodCalls are the requests of the calls of method the fake served.
func methodCalls(ctrl *kagenttest.Controller, method string) []any {
	var out []any
	for _, call := range ctrl.Calls() {
		if call.Method == method {
			out = append(out, call.Request)
		}
	}
	return out
}
