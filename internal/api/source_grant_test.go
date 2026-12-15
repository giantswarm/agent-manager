package api

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/giantswarm/mcp-oauth/handler"
	"github.com/giantswarm/mcp-oauth/providers"
	mcpclient "github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/giantswarm/agent-manager/internal/agents"
	"github.com/giantswarm/agent-manager/internal/idtoken"
	"github.com/giantswarm/agent-manager/internal/skillmanager"
	"github.com/giantswarm/agent-manager/internal/tags/tagstest"
)

const (
	privateSourceRepo = "https://github.com/giantswarm/private-skills"
	skillManagerApp   = "skill-manager-app"
	connectHost       = "skill-manager.example"
)

// connectLink is the link skill-manager answers user with: bound to them.
func connectLink(user string) string {
	return "https://" + connectHost + "/connect/github?for=" + user
}

// connectingSkillManager is skill-manager's REST API keeping each person's
// GitHub grant itself (giantswarm/skill-manager docs/api.md): a person is
// the bearer token-<user>; privateSourceRepo, and the catalogue, need their
// grant, else 403 grant_required with their connectUrl (without it when
// legacy, a grant muster keeps). Any other source pins to mainHead, a given
// commit is kept.
type connectingSkillManager struct {
	legacy  bool
	mu      sync.Mutex
	granted map[string]bool
	callers []string
}

// connect records user's grant, as their finished connect flow does.
func (f *connectingSkillManager) connect(user string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.granted[user] = true
}

// calledBy is who called, in order.
func (f *connectingSkillManager) calledBy() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.callers...)
}

func (f *connectingSkillManager) start(t *testing.T) string {
	t.Helper()
	f.granted = map[string]bool{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer token-")
		f.mu.Lock()
		f.callers = append(f.callers, user)
		granted := f.granted[user]
		f.mu.Unlock()
		refuse := func(list string) {
			body := map[string]any{"error": "connect GitHub", "code": "grant_required", "apps": []string{skillManagerApp}, "message": "connect GitHub", "item": 0, "list": list}
			if !f.legacy {
				body["connectUrl"] = connectLink(user)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(body)
		}
		switch r.URL.Path {
		case "/v1/skills":
			if !granted {
				refuse("")
				return
			}
			_, _ = w.Write([]byte(`{"repositories":[]}`))
		case "/v1/resolve":
			var body struct {
				Skills  []skillmanager.Item `json:"skills"`
				Plugins []skillmanager.Item `json:"plugins"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			for list, items := range map[string][]skillmanager.Item{skillmanager.ListSkills: body.Skills, skillmanager.ListPlugins: body.Plugins} {
				for i, it := range items {
					if it.Git != nil && it.Git.URL == privateSourceRepo && !granted {
						refuse(list)
						return
					}
					if it.Git != nil {
						commit := it.Git.Commit
						if commit == "" {
							commit = mainHead
						}
						it.Git = &skillmanager.Git{URL: it.Git.URL, Commit: commit}
						if list == skillmanager.ListPlugins {
							claude := false
							it.ClaudeFormat = &claude
						}
					}
					items[i] = it
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"skills": nonNil(body.Skills), "plugins": nonNil(body.Plugins)})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func nonNil(items []skillmanager.Item) []skillmanager.Item {
	if items == nil {
		return []skillmanager.Item{}
	}
	return items
}

// connectFixture is agent-manager with skill-manager pinning and listing,
// serving MCP and REST to the person its X-User header names, with their ID
// token as the bearer it forwards.
type connectFixture struct {
	sm   *connectingSkillManager
	dyn  *dynamicfake.FakeDynamicClient
	mcp  string
	rest http.Handler
	logs *bytes.Buffer
}

func newConnectFixture(t *testing.T, sm *connectingSkillManager, elicitor *URLElicitor) *connectFixture {
	t.Helper()
	client, err := skillmanager.New(skillmanager.Config{URL: sm.start(t)})
	require.NoError(t, err)
	svc, dyn := newServiceWithPinner(t, true, embeddedChart{}, client, agents.Config{DefaultNamespace: "kagent", Version: "test", Tags: tagstest.Rule(), SkillManager: client})
	f := &connectFixture{sm: sm, dyn: dyn, logs: &bytes.Buffer{}}
	log := slog.New(slog.NewJSONHandler(f.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	opts := []Option{WithLifecycle(t.Context())}
	if elicitor != nil {
		opts = append(opts, WithURLElicitor(elicitor, log))
	}
	asPerson := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			user := r.Header.Get("X-User")
			ctx := handler.ContextWithUserInfo(r.Context(), &providers.UserInfo{Issuer: "https://dex.example", ID: user, ClientID: "muster"})
			next.ServeHTTP(w, r.WithContext(idtoken.ContextWith(ctx, "token-"+user)))
		})
	}
	srv := httptest.NewServer(asPerson(mcpserver.NewStreamableHTTPServer(NewMCPServer(svc, "test", opts...))))
	t.Cleanup(srv.Close)
	f.mcp = srv.URL + "/mcp"
	mux := http.NewServeMux()
	NewREST(svc, log).Register(mux)
	f.rest = asPerson(mux)
	return f
}

// writes counts the API server writes, dry runs included.
func (f *connectFixture) writes() int {
	n := 0
	for _, action := range f.dyn.Actions() {
		switch action.GetVerb() {
		case "create", "update", "patch", "delete":
			n++
		}
	}
	return n
}

func (f *connectFixture) hasRelease(t *testing.T, name string) bool {
	t.Helper()
	_, err := f.dyn.Resource(hrGVR).Namespace("kagent").Get(t.Context(), name, metav1.GetOptions{})
	return err == nil
}

func privateSkillAgent(name string, git map[string]any) map[string]any {
	return map[string]any{"name": name, "modelConfig": "default-model-config", "toolset": []any{"preset:read-only"},
		"skills": []any{map[string]any{"git": git, "path": "runbooks"}}}
}

func callAs(t *testing.T, client *mcpclient.Client, tool string, args map[string]any, roundTrip mcp.MultiRoundTripParams) (*mcp.CallToolResult, error) {
	t.Helper()
	req := mcp.CallToolRequest{}
	req.Params.Name = tool
	req.Params.Arguments = args
	req.Params.MultiRoundTripParams = roundTrip
	return client.CallTool(t.Context(), req)
}

// requireConnectElicitation requires res to ask, by URL mode elicitation
// only, for user's connect link.
func requireConnectElicitation(t *testing.T, res *mcp.CallToolResult, user string) {
	t.Helper()
	require.True(t, res.NeedsInput(), textOfResult(res))
	asked := res.InputRequests[sourceConnectKey].Elicitation
	require.NotNil(t, asked, res.InputRequests)
	require.Equal(t, mcp.ElicitationModeURL, asked.Mode)
	require.Equal(t, connectLink(user), asked.URL)
	require.NotContains(t, asked.Message, connectHost)
	require.NotContains(t, textOfResult(res), connectHost)
	require.NotEmpty(t, res.RequestState)
}

// A connection skill-manager asks for reaches a caller declaring URL mode
// elicitation as one, on discovery, create and update alike. Until the
// person connected, an accepted retry checks again and asks again; once they
// did, it checks the sources again as that person and the write lands.
// Nothing is written before, and the link is in no log.
func TestSkillManagerConnectIsAURLElicitationAndAcceptRetriesAsThePerson(t *testing.T) {
	for tool, args := range map[string]map[string]any{
		ToolCreateAgent:       privateSkillAgent("sre", map[string]any{"url": privateSourceRepo, "ref": "main"}),
		ToolUpdateAgentAccess: {"name": "base", "plugins": []any{map[string]any{"git": map[string]any{"url": privateSourceRepo}, "path": "plugins/ops"}}},
		ToolListSkills:        {},
	} {
		t.Run(tool, func(t *testing.T) {
			f := newConnectFixture(t, &connectingSkillManager{}, newElicitor(t))
			alice := caller{user: "alice", url: true, protocol: mcp.LATEST_PROTOCOL_VERSION}.connect(t, f.mcp)
			if tool == ToolUpdateAgentAccess {
				res, err := callAs(t, alice, ToolCreateAgent, map[string]any{"name": "base", "modelConfig": "default-model-config", "toolset": []any{"preset:read-only"}}, mcp.MultiRoundTripParams{})
				require.NoError(t, err)
				require.False(t, res.IsError, textOfResult(res))
			}
			before := f.writes()

			res, err := callAs(t, alice, tool, args, mcp.MultiRoundTripParams{})
			require.NoError(t, err)
			requireConnectElicitation(t, res, "alice")

			res, err = callAs(t, alice, tool, args, answer(t, res, mcp.ElicitationResponseActionAccept))
			require.NoError(t, err)
			requireConnectElicitation(t, res, "alice")
			require.Equal(t, before, f.writes(), "nothing is written before the person connected")

			f.sm.connect("alice")
			res, err = callAs(t, alice, tool, args, answer(t, res, mcp.ElicitationResponseActionAccept))
			require.NoError(t, err)
			require.False(t, res.NeedsInput())
			require.False(t, res.IsError, textOfResult(res))
			if tool == ToolCreateAgent {
				require.True(t, f.hasRelease(t, "sre"))
			}
			if tool == ToolUpdateAgentAccess {
				require.Contains(t, textOfResult(res), privateSourceRepo)
			}
			calls := f.sm.calledBy()
			require.NotEmpty(t, calls)
			for _, user := range calls {
				require.Equal(t, "alice", user, "every check runs as the person who called")
			}
			require.NotContains(t, f.logs.String(), connectHost)
		})
	}
}

// Declining or cancelling the connection ends the call before any check or
// write, also when the person connected meanwhile.
func TestDeclinedConnectionChecksAndWritesNothing(t *testing.T) {
	for action, outcome := range map[mcp.ElicitationResponseAction]string{mcp.ElicitationResponseActionDecline: "declined", mcp.ElicitationResponseActionCancel: "cancelled"} {
		t.Run(string(action), func(t *testing.T) {
			f := newConnectFixture(t, &connectingSkillManager{}, newElicitor(t))
			alice := caller{user: "alice", url: true, protocol: mcp.LATEST_PROTOCOL_VERSION}.connect(t, f.mcp)
			args := privateSkillAgent("sre", map[string]any{"url": privateSourceRepo, "ref": "main"})
			res, err := callAs(t, alice, ToolCreateAgent, args, mcp.MultiRoundTripParams{})
			require.NoError(t, err)
			requireConnectElicitation(t, res, "alice")
			checks := len(f.sm.calledBy())

			f.sm.connect("alice")
			res, err = callAs(t, alice, ToolCreateAgent, args, answer(t, res, action))
			require.NoError(t, err)
			require.True(t, res.IsError)
			require.Contains(t, textOfResult(res), "Connecting GitHub to skill-manager was "+outcome+"; nothing was checked or written")
			require.Len(t, f.sm.calledBy(), checks, "skill-manager is not asked again")
			require.Zero(t, f.writes())
			require.False(t, f.hasRelease(t, "sre"))
		})
	}
}

// One person's connection authorizes no one else: another person is asked
// with their own link, also with a commit pin, and cannot present the
// first person's requestState.
func TestOnePersonsConnectionDoesNotAuthorizeAnother(t *testing.T) {
	f := newConnectFixture(t, &connectingSkillManager{}, newElicitor(t))
	alice := caller{user: "alice", url: true, protocol: mcp.LATEST_PROTOCOL_VERSION}.connect(t, f.mcp)
	bob := caller{user: "bob", url: true, protocol: mcp.LATEST_PROTOCOL_VERSION}.connect(t, f.mcp)
	pinned := map[string]any{"url": privateSourceRepo, "commit": mainHead}
	aliceArgs := privateSkillAgent("alice-agent", pinned)

	pending, err := callAs(t, alice, ToolCreateAgent, aliceArgs, mcp.MultiRoundTripParams{})
	require.NoError(t, err)
	requireConnectElicitation(t, pending, "alice")
	f.sm.connect("alice")

	_, err = callAs(t, bob, ToolCreateAgent, aliceArgs, answer(t, pending, mcp.ElicitationResponseActionAccept))
	require.ErrorContains(t, err, "invalid requestState")
	require.False(t, f.hasRelease(t, "alice-agent"))

	res, err := callAs(t, bob, ToolCreateAgent, privateSkillAgent("bob-agent", pinned), mcp.MultiRoundTripParams{})
	require.NoError(t, err)
	requireConnectElicitation(t, res, "bob")
	require.False(t, f.hasRelease(t, "bob-agent"))
	require.Equal(t, "bob", f.sm.calledBy()[len(f.sm.calledBy())-1])

	res, err = callAs(t, alice, ToolCreateAgent, aliceArgs, answer(t, pending, mcp.ElicitationResponseActionAccept))
	require.NoError(t, err)
	require.False(t, res.IsError, textOfResult(res))
	require.True(t, f.hasRelease(t, "alice-agent"))
	require.False(t, f.hasRelease(t, "bob-agent"))
}

// A 2025-11-25 caller declaring URL mode elicitation is asked with -32042;
// its repeated call, once the person connected, writes.
func TestEarlierProtocolCallerIsAskedToConnectWithURLElicitationRequired(t *testing.T) {
	f := newConnectFixture(t, &connectingSkillManager{}, newElicitor(t))
	alice := caller{user: "alice", url: true, protocol: mcp.LATEST_LEGACY_PROTOCOL_VERSION}.connect(t, f.mcp)
	args := privateSkillAgent("sre", map[string]any{"url": privateSourceRepo, "ref": "main"})

	_, err := callAs(t, alice, ToolCreateAgent, args, mcp.MultiRoundTripParams{})
	var required mcp.URLElicitationRequiredError
	require.ErrorAs(t, err, &required)
	require.Len(t, required.Elicitations, 1)
	require.Equal(t, connectLink("alice"), required.Elicitations[0].URL)
	require.Zero(t, f.writes())

	f.sm.connect("alice")
	res, err := callAs(t, alice, ToolCreateAgent, args, mcp.MultiRoundTripParams{})
	require.NoError(t, err)
	require.False(t, res.IsError, textOfResult(res))
	require.True(t, f.hasRelease(t, "sre"))
}

// Without a URL elicitation to carry the link — a caller that declares none,
// a server without a requestState key, a grant muster keeps — the answer is
// the established grant_required naming skill-manager's App, without the
// link; nothing is written.
func TestConnectWithoutURLElicitationIsTheGrantRequiredAnswer(t *testing.T) {
	for name, tc := range map[string]struct {
		legacy   bool
		noKey    bool
		url      bool
		protocol string
	}{
		"2026-07-28 caller without URL elicitation": {protocol: mcp.LATEST_PROTOCOL_VERSION},
		"2025-11-25 caller without URL elicitation": {protocol: mcp.LATEST_LEGACY_PROTOCOL_VERSION},
		"server without a requestState key":         {noKey: true, url: true, protocol: mcp.LATEST_PROTOCOL_VERSION},
		"grant muster keeps":                        {legacy: true, url: true, protocol: mcp.LATEST_PROTOCOL_VERSION},
	} {
		t.Run(name, func(t *testing.T) {
			elicitor := newElicitor(t)
			if tc.noKey {
				elicitor = nil
			}
			f := newConnectFixture(t, &connectingSkillManager{legacy: tc.legacy}, elicitor)
			alice := caller{user: "alice", url: tc.url, protocol: tc.protocol}.connect(t, f.mcp)
			res, err := callAs(t, alice, ToolCreateAgent, privateSkillAgent("sre", map[string]any{"url": privateSourceRepo, "ref": "main"}), mcp.MultiRoundTripParams{})
			require.NoError(t, err)
			require.False(t, res.NeedsInput())
			require.True(t, res.IsError)
			raw, err := json.Marshal(res)
			require.NoError(t, err)
			require.NotContains(t, string(raw), connectHost)
			var wire struct {
				StructuredContent map[string]any `json:"structuredContent"`
			}
			require.NoError(t, json.Unmarshal(raw, &wire))
			require.Equal(t, "grant_required", wire.StructuredContent["status"])
			require.Equal(t, []any{skillManagerApp}, wire.StructuredContent["apps"])
			require.Zero(t, f.writes())
			require.NotContains(t, f.logs.String(), connectHost)
		})
	}
}

// REST answers the connection requirement in its error: auth_required with
// grant {app, connectUrl} for the person's browser; a grant muster keeps
// names the App alone. The person's repeated request writes once they
// connected.
func TestRESTAnswersTheConnectionRequirement(t *testing.T) {
	post := func(t *testing.T, f *connectFixture, user string, body map[string]any) (int, map[string]any) {
		t.Helper()
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, Prefix+"/agents", bytes.NewReader(raw))
		req.Header.Set("X-User", user)
		rec := httptest.NewRecorder()
		f.rest.ServeHTTP(rec, req)
		var out map[string]any
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out), rec.Body.String())
		return rec.Code, out
	}
	for name, legacy := range map[string]bool{"skill-manager keeps the grant": false, "muster keeps the grant": true} {
		t.Run(name, func(t *testing.T) {
			f := newConnectFixture(t, &connectingSkillManager{legacy: legacy}, newElicitor(t))
			spec := privateSkillAgent("sre", map[string]any{"url": privateSourceRepo, "ref": "main"})
			code, body := post(t, f, "alice", spec)
			require.Equal(t, http.StatusUnauthorized, code, body)
			detail := body["error"].(map[string]any)
			require.Equal(t, "auth_required", detail["code"])
			want := map[string]any{"app": skillManagerApp}
			if !legacy {
				want["connectUrl"] = connectLink("alice")
			}
			require.Equal(t, want, detail["grant"])
			require.NotContains(t, detail["message"], connectHost)
			require.Zero(t, f.writes())

			code, body = post(t, f, "bob", spec)
			require.Equal(t, http.StatusUnauthorized, code, body)
			if !legacy {
				require.Equal(t, connectLink("bob"), body["error"].(map[string]any)["grant"].(map[string]any)["connectUrl"])
			}

			f.sm.connect("alice")
			code, body = post(t, f, "alice", spec)
			require.Equal(t, http.StatusCreated, code, body)
			require.True(t, f.hasRelease(t, "sre"))
		})
	}
}
