package api

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/giantswarm/mcp-oauth/handler"
	"github.com/giantswarm/mcp-oauth/providers"
	"github.com/giantswarm/mcp-oauth/requeststate"
	"github.com/giantswarm/mcp-oauth/security"
	urlelicitationmcpgo "github.com/giantswarm/mcp-toolkit/urlelicitation/mcpgo"
	mcpclient "github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"sigs.k8s.io/yaml"

	contract "github.com/giantswarm/agent-manager/api"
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
	legacy bool
	// insecure answers an http connectUrl, which no URL elicitation carries.
	insecure bool
	mu       sync.Mutex
	granted  map[string]bool
	callers  []string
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
			switch {
			case f.insecure:
				body["connectUrl"] = "http://" + strings.TrimPrefix(connectLink(user), "https://")
			case !f.legacy:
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
			require.Contains(t, textOfResult(res), "Connecting your Git host account to skill-manager was "+outcome+"; nothing was checked or written")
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

// expiringSealer is requestState sealing whose sealed values lapse on demand.
type expiringSealer struct {
	*requeststate.Sealer
	lapsed atomic.Bool
}

func (s *expiringSealer) Open(user *providers.UserInfo, request, sealed string) ([]byte, error) {
	if s.lapsed.Load() {
		return nil, requeststate.ErrExpired
	}
	return s.Sealer.Open(user, request, sealed)
}

// An accept whose requestState lapsed is a fresh call: the sources are checked
// again as the person, who is asked again while not connected. A decline or
// cancel ends the call all the same. Nothing is written.
func TestLapsedConnectionState(t *testing.T) {
	for _, action := range []mcp.ElicitationResponseAction{mcp.ElicitationResponseActionAccept, mcp.ElicitationResponseActionDecline, mcp.ElicitationResponseActionCancel} {
		t.Run(string(action), func(t *testing.T) {
			secret := make([]byte, 32)
			_, err := rand.Read(secret)
			require.NoError(t, err)
			ring, err := security.NewKeyRing(security.Key{ID: security.KeyID(secret), Secret: secret})
			require.NoError(t, err)
			inner, err := requeststate.New(ring)
			require.NoError(t, err)
			sealer := &expiringSealer{Sealer: inner}
			elicitor, err := urlelicitationmcpgo.New(sealer)
			require.NoError(t, err)

			f := newConnectFixture(t, &connectingSkillManager{}, elicitor)
			alice := caller{user: "alice", url: true, protocol: mcp.LATEST_PROTOCOL_VERSION}.connect(t, f.mcp)
			args := privateSkillAgent("sre", map[string]any{"url": privateSourceRepo, "ref": "main"})
			res, err := callAs(t, alice, ToolCreateAgent, args, mcp.MultiRoundTripParams{})
			require.NoError(t, err)
			requireConnectElicitation(t, res, "alice")
			checks := len(f.sm.calledBy())

			sealer.lapsed.Store(true)
			res, err = callAs(t, alice, ToolCreateAgent, args, answer(t, res, action))
			require.NoError(t, err)
			calls := f.sm.calledBy()
			if action == mcp.ElicitationResponseActionAccept {
				requireConnectElicitation(t, res, "alice")
				require.Greater(t, len(calls), checks, "the sources are checked again")
				require.Equal(t, "alice", calls[len(calls)-1])
			} else {
				require.False(t, res.NeedsInput(), textOfResult(res))
				require.Contains(t, textOfResult(res), "nothing was checked or written")
				require.Len(t, calls, checks, "the sources are not checked again")
			}
			require.Zero(t, f.writes())
			require.False(t, f.hasRelease(t, "sre"))
		})
	}
}

// No span of a call asking for the connection carries the link or the
// person's forwarded token.
func TestConnectionRequestLeavesNoLinkInTraces(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter), sdktrace.WithSampler(sdktrace.AlwaysSample())))
	t.Cleanup(func() { otel.SetTracerProvider(previous) })

	f := newConnectFixture(t, &connectingSkillManager{}, newElicitor(t))
	args := privateSkillAgent("sre", map[string]any{"url": privateSourceRepo, "ref": "main"})
	for _, c := range []caller{
		{user: "alice", url: true, protocol: mcp.LATEST_PROTOCOL_VERSION},
		{user: "alice", protocol: mcp.LATEST_PROTOCOL_VERSION},
	} {
		res, err := callAs(t, c.connect(t, f.mcp), ToolCreateAgent, args, mcp.MultiRoundTripParams{})
		require.NoError(t, err)
		require.True(t, res.NeedsInput() || res.IsError)
	}

	spans := exporter.GetSpans()
	called := false
	for _, span := range spans {
		called = called || span.Name == "mcp.tools/call"
		raw, err := json.Marshal(map[string]any{"name": span.Name, "attributes": span.Attributes, "events": span.Events, "status": span.Status})
		require.NoError(t, err)
		require.NotContains(t, string(raw), connectHost, span.Name)
		require.NotContains(t, string(raw), "token-alice", span.Name)
	}
	require.True(t, called, "the tool calls are traced")
}

// The contract declares the connection requirement where the server answers
// it: 403 on discovery, create and update, with apps and connectUrl.
func TestTheContractDeclaresTheConnectionRequirement(t *testing.T) {
	var document map[string]any
	require.NoError(t, yaml.Unmarshal(contract.OpenAPI, &document))
	paths := document["paths"].(map[string]any)
	for path, method := range map[string]string{"/api/v1/skills": "get", "/api/v1/agents": "post", "/api/v1/agents/{namespace}/{name}": "patch"} {
		operation := paths[path].(map[string]any)[method].(map[string]any)
		forbidden, ok := operation["responses"].(map[string]any)["403"].(map[string]any)
		require.True(t, ok, "%s %s lists 403", method, path)
		require.Equal(t, "#/components/responses/Error", forbidden["$ref"])
	}
	members := document["components"].(map[string]any)["schemas"].(map[string]any)["Error"].(map[string]any)["properties"].(map[string]any)
	require.Contains(t, members, "apps")
	require.Contains(t, members, "connectUrl")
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
		insecure bool
		noKey    bool
		url      bool
		protocol string
	}{
		"2026-07-28 caller without URL elicitation": {protocol: mcp.LATEST_PROTOCOL_VERSION},
		"2025-11-25 caller without URL elicitation": {protocol: mcp.LATEST_LEGACY_PROTOCOL_VERSION},
		"server without a requestState key":         {noKey: true, url: true, protocol: mcp.LATEST_PROTOCOL_VERSION},
		"grant muster keeps":                        {legacy: true, url: true, protocol: mcp.LATEST_PROTOCOL_VERSION},
		"link no elicitation carries":               {insecure: true, url: true, protocol: mcp.LATEST_PROTOCOL_VERSION},
	} {
		t.Run(name, func(t *testing.T) {
			elicitor := newElicitor(t)
			if tc.noKey {
				elicitor = nil
			}
			f := newConnectFixture(t, &connectingSkillManager{legacy: tc.legacy, insecure: tc.insecure}, elicitor)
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
			if !tc.legacy {
				require.Contains(t, wire.StructuredContent["message"], "connect it to skill-manager when your client asks you to")
			}
			require.Zero(t, f.writes())
			require.NotContains(t, f.logs.String(), connectHost)
		})
	}
}

// REST answers the connection requirement in its error: grant_required with
// apps and connectUrl for the person's browser; a grant muster keeps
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
			require.Equal(t, http.StatusForbidden, code, body)
			require.Equal(t, "grant_required", body["code"])
			require.Equal(t, []any{skillManagerApp}, body["apps"])
			var link any
			if !legacy {
				link = connectLink("alice")
			}
			require.Equal(t, link, body["connectUrl"])
			require.NotContains(t, body["detail"], connectHost)
			require.NotContains(t, body["error"].(map[string]any)["message"], connectHost)
			require.Zero(t, f.writes())

			discovery := httptest.NewRequest(http.MethodGet, Prefix+"/skills", nil)
			discovery.Header.Set("X-User", "alice")
			rec := httptest.NewRecorder()
			f.rest.ServeHTTP(rec, discovery)
			require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
			var listed map[string]any
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &listed))
			require.Equal(t, link, listed["connectUrl"], "discovery answers the same requirement")

			code, body = post(t, f, "bob", spec)
			require.Equal(t, http.StatusForbidden, code, body)
			if !legacy {
				require.Equal(t, connectLink("bob"), body["connectUrl"])
			}

			f.sm.connect("alice")
			code, body = post(t, f, "alice", spec)
			require.Equal(t, http.StatusCreated, code, body)
			require.True(t, f.hasRelease(t, "sre"))
		})
	}
}
