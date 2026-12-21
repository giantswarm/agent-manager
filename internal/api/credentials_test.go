package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"sync"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/giantswarm/agent-manager/internal/organizations"
)

// liveValue is the value of the credential Secrets the tests seed; no tool
// answer may carry it.
const liveValue = "sk-live-0123456789abcdef" // #nosec G101 -- a test value

var secretGVR = schema.GroupVersionResource{Version: "v1", Resource: "secrets"}

// seedSecret puts a credential Secret holding liveValue in the fake API
// server, where the tools find it by a dry-run create and never read it.
func seedSecret(t *testing.T, f *orgFixture, name, key string) {
	t.Helper()
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Secret", "type": "Opaque",
		"metadata": map[string]any{"name": name, "namespace": orgNS},
		"data":     map[string]any{key: base64.StdEncoding.EncodeToString([]byte(liveValue))},
	}}
	_, err := f.dyn.Resource(secretGVR).Namespace(orgNS).Create(t.Context(), u, metav1.CreateOptions{})
	require.NoError(t, err)
}

// Every organization tool, called with arguments that reach its answer:
// none of them carries a credential Secret's value, whether the Secret is
// present or replaced.
func TestNoOrganizationToolAnswerCarriesASecretValue(t *testing.T) {
	f := newOrgFixture(t, organizationObject("payments", nil), model("claude", true))
	seedSecret(t, f, "tenant-credential-claude", "apiKey")
	seedSecret(t, f, "tenant-credential-gh", "token")
	args := map[string]map[string]any{
		ToolListOrganizations:         {},
		ToolGetOrganization:           {"name": "payments"},
		ToolCreateOrganization:        {"name": "billing", "adminGroups": []any{"billing-leads"}, "dryRun": true},
		ToolUpdateOrganization:        {"name": "payments", "displayName": "Payments"},
		ToolDeleteOrganization:        {"name": "payments"},
		ToolListOrganizationMembers:   {"organization": "payments"},
		ToolAddOrganizationMember:     {"organization": "payments", "group": "payments-devs", "role": "editor"},
		ToolRemoveOrganizationMember:  {"organization": "payments", "group": "payments-devs"},
		ToolSetOrganizationModel:      {"organization": "payments", "name": "claude"},
		ToolListOrganizationConnector: {"organization": "payments"},
		ToolSetOrganizationConnector:  {"organization": "payments", "name": "gh", "url": "https://mcp.github.example/mcp", "credentialHeader": "Authorization", "credentialSecret": "tenant-credential-gh"}, // #nosec G101 -- a Secret's name
		ToolSetOrganizationEgress: {"organization": "payments", "name": "github", "destinations": []any{map[string]any{
			"origin": "https://api.github.com", "credentialHeader": "Authorization", "credentialSecret": "tenant-credential-gh"}}}, // #nosec G101 -- a Secret's name
		ToolDeleteOrganizationObject:      {"organization": "payments", "kind": organizations.KindConnector, "name": "gh"},
		ToolReplaceOrganizationCredential: {"organization": "payments", "secret": "tenant-credential-claude", "key": "apiKey"}, // #nosec G101 -- a Secret's name
	}
	for _, tool := range OrganizationToolNames() {
		in, ok := args[tool]
		require.True(t, ok, "no call of %s: every organization tool is checked", tool)
		text, isErr := f.call(t, tool, in)
		require.False(t, isErr, "%s: %s", tool, text)
		assert.NotContains(t, text, liveValue, tool)
		assert.NotContains(t, text, "c2stbGl2ZS0wMTIzNDU2Nzg5YWJjZGVm", tool)
	}
}

// rawCall sends one JSON-RPC message and answers the whole response.
func rawCall(t *testing.T, ctx context.Context, srv *mcpserver.MCPServer, msg map[string]any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(msg)
	require.NoError(t, err)
	out, err := json.Marshal(srv.HandleMessage(ctx, raw))
	require.NoError(t, err)
	var parsed map[string]any
	require.NoError(t, json.Unmarshal(out, &parsed), string(out))
	return parsed
}

func toolCall(name string, args map[string]any, extra map[string]any) map[string]any {
	params := map[string]any{"name": name, "arguments": args}
	for k, v := range extra {
		params[k] = v
	}
	return map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": params}
}

// modernMeta is the _meta of a 2026-07-28 request; withURL declares URL
// elicitation.
func modernMeta(withURL bool) map[string]any {
	capabilities := map[string]any{}
	if withURL {
		capabilities["elicitation"] = map[string]any{"url": map[string]any{}}
	}
	return map[string]any{"_meta": map[string]any{
		mcp.MetaKeyProtocolVersion:    "2026-07-28",
		mcp.MetaKeyClientInfo:         map[string]any{"name": "t", "version": "0"},
		mcp.MetaKeyClientCapabilities: capabilities,
	}}
}

// legacySession is a client session of a protocol before 2026-07-28 that keeps the
// capabilities it declared at initialize.
type legacySession struct {
	mu           sync.Mutex
	capabilities mcp.ClientCapabilities
	version      string
	ch           chan mcp.JSONRPCNotification
}

func (s *legacySession) Initialize()                                         {}
func (s *legacySession) Initialized() bool                                   { return true }
func (s *legacySession) NotificationChannel() chan<- mcp.JSONRPCNotification { return s.ch }
func (s *legacySession) SessionID() string                                   { return "legacy" }
func (s *legacySession) GetClientInfo() mcp.Implementation                   { return mcp.Implementation{} }
func (s *legacySession) SetClientInfo(mcp.Implementation)                    {}
func (s *legacySession) GetClientCapabilities() mcp.ClientCapabilities {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.capabilities
}
func (s *legacySession) SetClientCapabilities(c mcp.ClientCapabilities) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.capabilities = c
}
func (s *legacySession) ProtocolVersion() string { return s.version }
func (s *legacySession) SetProtocolVersion(v string) {
	s.version = v
}

// legacyContext initializes a session of a protocol before 2026-07-28 that
// declares, or not, URL elicitation.
func legacyContext(t *testing.T, f *orgFixture, version string, withURL bool) context.Context {
	t.Helper()
	session := &legacySession{ch: make(chan mcp.JSONRPCNotification, 16)}
	require.NoError(t, f.srv.RegisterSession(f.ctx, session))
	t.Cleanup(func() { f.srv.UnregisterSession(context.Background(), session.SessionID()) })
	ctx := f.srv.WithContext(f.ctx, session)
	capabilities := map[string]any{}
	if withURL {
		capabilities["elicitation"] = map[string]any{"url": map[string]any{}}
	}
	res := rawCall(t, ctx, f.srv, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{
		"protocolVersion": version, "capabilities": capabilities, "clientInfo": map[string]any{"name": "t", "version": "0"},
	}})
	require.Nil(t, res["error"], res)
	return ctx
}

// resultText is the text of a tools/call result.
func resultText(t *testing.T, res map[string]any) string {
	t.Helper()
	result, ok := res["result"].(map[string]any)
	require.True(t, ok, res)
	content, _ := result["content"].([]any)
	require.NotEmpty(t, content, res)
	return content[0].(map[string]any)["text"].(string)
}

// A missing credential is answered with a URL elicitation of its page on
// credential-api: a -32042 error before protocol 2026-07-28, an
// input_required result from it. No shape carries a value.
func TestAMissingCredentialIsAURLElicitation(t *testing.T) {
	arguments := modelArguments(map[string]any{argRequestID: "rotation"})
	for _, modern := range []bool{false, true} {
		t.Run(fmt.Sprintf("modern=%v", modern), func(t *testing.T) {
			fixture := newOrgFixture(t)
			ctx := fixture.ctx
			var extra map[string]any
			if modern {
				extra = modernMeta(true)
			} else {
				ctx = legacyContext(t, fixture, mcp.ProtocolVersion20251125, true)
			}
			response := rawCall(t, ctx, fixture.srv, toolCall(ToolSetOrganizationModel, arguments, extra))
			var elicitation map[string]any
			if modern {
				require.Nil(t, response["error"], response)
				result := response["result"].(map[string]any)
				require.Equal(t, "input_required", result["resultType"])
				requests := result["inputRequests"].(map[string]any)
				require.Len(t, requests, 1)
				for _, request := range requests {
					elicitation = request.(map[string]any)["params"].(map[string]any)
				}
			} else {
				refusal := response["error"].(map[string]any)
				require.EqualValues(t, mcp.URL_ELICITATION_REQUIRED, refusal["code"])
				requests := refusal["data"].(map[string]any)["elicitations"].([]any)
				require.Len(t, requests, 1)
				elicitation = requests[0].(map[string]any)
			}
			require.Equal(t, "url", elicitation["mode"])
			operation := fixture.credentials.pending(t)
			require.Equal(t, operation.status.URL, elicitation["url"])
			if modern {
				require.Contains(t, response["result"].(map[string]any)["inputRequests"], credentialInputPrefix+operation.status.ID)
				require.NotContains(t, elicitation, "elicitationId", "2026-07-28 removed elicitationId from URL mode params")
			} else {
				require.NotEmpty(t, elicitation["elicitationId"])
			}
			require.Nil(t, fixture.get(t, mcGVR, orgNS, "claude"))
			retryParams := extra
			if modern {
				accepted := modernMeta(true)
				accepted["inputResponses"] = map[string]any{credentialInputPrefix + operation.status.ID: map[string]any{"action": "accept"}}
				accepted["requestState"] = response["result"].(map[string]any)["requestState"]
				changed := modelArguments(map[string]any{argRequestID: "another-rotation"})
				refused := rawCall(t, ctx, fixture.srv, toolCall(ToolSetOrganizationModel, changed, accepted))
				require.EqualValues(t, mcp.INVALID_PARAMS, refused["error"].(map[string]any)["code"])
				retry := rawCall(t, ctx, fixture.srv, toolCall(ToolSetOrganizationModel, arguments, accepted))
				require.Nil(t, retry["error"], retry)
				require.Equal(t, "input_required", retry["result"].(map[string]any)["resultType"], "accepting navigation does not save a credential")
				accepted["requestState"] = retry["result"].(map[string]any)["requestState"]
				retryParams = accepted
			}
			fixture.credentials.save(t, fixture.dyn, "synthetic-value")
			retry := rawCall(t, ctx, fixture.srv, toolCall(ToolSetOrganizationModel, arguments, retryParams))
			require.Nil(t, retry["error"], retry)
			require.Contains(t, resultText(t, retry), `"state":"present"`)
			require.Equal(t, "tenant-credential-modelconfig-claude-x7k2q", fixture.get(t, mcGVR, orgNS, "claude").Object["spec"].(map[string]any)["apiKeySecret"])
		})
	}
}

func TestCredentialInputCanBeCancelledWithoutWriting(t *testing.T) {
	for action, outcome := range map[string]string{"decline": "declined", "cancel": "cancelled"} {
		t.Run(action, func(t *testing.T) {
			fixture := newOrgFixture(t)
			arguments := map[string]any{"organization": "payments", "name": "claude", "provider": "Anthropic", "model": "claude-sonnet-4-6"}
			response := rawCall(t, fixture.ctx, fixture.srv, toolCall(ToolSetOrganizationModel, arguments, modernMeta(true)))
			result := response["result"].(map[string]any)
			requests := result["inputRequests"].(map[string]any)
			key := ""
			for name := range requests {
				key = name
			}
			extra := modernMeta(true)
			extra["inputResponses"] = map[string]any{key: map[string]any{"action": action}}
			extra["requestState"] = result["requestState"]
			response = rawCall(t, fixture.ctx, fixture.srv, toolCall(ToolSetOrganizationModel, arguments, extra))
			require.Equal(t, true, response["result"].(map[string]any)["isError"], response)
			require.Contains(t, resultText(t, response), "Credential input was "+outcome)
			require.Nil(t, fixture.get(t, mcGVR, orgNS, "claude"))
			require.Nil(t, fixture.get(t, secretGVR, orgNS, "tenant-credential-claude"))
		})
	}
}

// A declined or cancelled page ends the repeated call before the write, also
// when the person saved the value meanwhile.
func TestDeclinedCredentialInputWritesNothingAfterASave(t *testing.T) {
	fixture := newOrgFixture(t)
	arguments := modelArguments(map[string]any{argRequestID: "rotation"})
	response := rawCall(t, fixture.ctx, fixture.srv, toolCall(ToolSetOrganizationModel, arguments, modernMeta(true)))
	result := response["result"].(map[string]any)
	pending := pendingOf(t, mustJSON(t, result))
	fixture.credentials.save(t, fixture.dyn, "synthetic-value")

	extra := modernMeta(true)
	extra["inputResponses"] = map[string]any{pending.Key: map[string]any{"action": "decline"}}
	extra["requestState"] = result["requestState"]
	response = rawCall(t, fixture.ctx, fixture.srv, toolCall(ToolSetOrganizationModel, arguments, extra))
	require.Equal(t, true, response["result"].(map[string]any)["isError"], response)
	require.Contains(t, resultText(t, response), "Credential input was declined")
	require.Nil(t, fixture.get(t, mcGVR, orgNS, "claude"))
}

// A requestState this server did not seal for the call is refused as invalid
// params before anything runs.
func TestCredentialRetryWithAnotherRequestStateIsRefused(t *testing.T) {
	fixture := newOrgFixture(t)
	arguments := modelArguments(nil)
	response := rawCall(t, fixture.ctx, fixture.srv, toolCall(ToolSetOrganizationModel, arguments, modernMeta(true)))
	result := response["result"].(map[string]any)
	pending := pendingOf(t, mustJSON(t, result))

	extra := modernMeta(true)
	extra["inputResponses"] = map[string]any{pending.Key: map[string]any{"action": "accept"}}
	extra["requestState"] = result["requestState"].(string) + "x"
	response = rawCall(t, fixture.ctx, fixture.srv, toolCall(ToolSetOrganizationModel, arguments, extra))
	refusal, ok := response["error"].(map[string]any)
	require.True(t, ok, response)
	require.EqualValues(t, mcp.INVALID_PARAMS, refusal["code"])
	require.Len(t, fixture.credentials.opened, 1, "the refused retry opens no operation")
}

// Without a requestState key a credential write that waits for a value fails
// naming the setting, and never carries the page's URL.
func TestWithoutAURLElicitorACredentialWriteFails(t *testing.T) {
	fixture := newOrgFixture(t)
	svc, _ := newService(t)
	fixture.srv = NewMCPServer(svc, "test", WithOrganizations(fixture.orgs), WithLifecycle(t.Context()))
	response := rawCall(t, fixture.ctx, fixture.srv, toolCall(ToolSetOrganizationModel, modelArguments(nil), modernMeta(true)))
	require.Equal(t, true, response["result"].(map[string]any)["isError"], response)
	require.Contains(t, resultText(t, response), "oauth.encryptionKey")
	require.NotContains(t, mustJSON(t, response), fixture.credentials.pending(t).status.URL)
	require.Nil(t, fixture.get(t, mcGVR, orgNS, "claude"))
}

// A client without URL elicitation is refused with the elicitation's
// message and without the page's URL, which would reach the model; nothing is
// written. A dry run asks for nothing and answers its result.
func TestCredentialWithoutURLElicitationIsRefusedWithoutTheURL(t *testing.T) {
	arguments := map[string]any{"organization": "payments", "name": "claude", "provider": "Anthropic", "model": "claude-sonnet-4-6"}
	for name, call := range map[string]func(*orgFixture) map[string]any{
		"2026-07-28": func(fixture *orgFixture) map[string]any {
			return rawCall(t, fixture.ctx, fixture.srv, toolCall(ToolSetOrganizationModel, arguments, modernMeta(false)))
		},
		"2025-11-25": func(fixture *orgFixture) map[string]any {
			ctx := legacyContext(t, fixture, mcp.ProtocolVersion20251125, false)
			return rawCall(t, ctx, fixture.srv, toolCall(ToolSetOrganizationModel, arguments, nil))
		},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newOrgFixture(t)
			response := call(fixture)
			require.Nil(t, response["error"], response)
			result := response["result"].(map[string]any)
			require.Equal(t, true, result["isError"], result)
			operation := fixture.credentials.pending(t)
			text := resultText(t, response)
			require.NotEmpty(t, text)
			require.NotContains(t, text, operation.status.URL)
			require.NotContains(t, mustJSON(t, response), operation.status.URL)
			require.Nil(t, fixture.get(t, mcGVR, orgNS, "claude"))
		})
	}

	t.Run("dry run", func(t *testing.T) {
		dryRun := map[string]any{"dryRun": true}
		for key, value := range arguments {
			dryRun[key] = value
		}
		fixture := newOrgFixture(t)
		response := rawCall(t, fixture.ctx, fixture.srv, toolCall(ToolSetOrganizationModel, dryRun, modernMeta(false)))
		result := response["result"].(map[string]any)
		require.NotEqual(t, true, result["isError"], result)
		require.NotContains(t, resultText(t, response), `"elicitation":`)
		require.Nil(t, fixture.get(t, mcGVR, orgNS, "claude"))
	})
}

// A credential write answers as its outputSchema declares: a dry run, and
// the write repeated after the person's save, in apply and commit modes.
func TestCredentialWriteAnswersItsOutputSchema(t *testing.T) {
	arguments := map[string]any{"organization": "payments", "name": "claude", "provider": "Anthropic", "model": "claude-sonnet-4-6"}

	t.Run("dry run", func(t *testing.T) {
		dryRun := map[string]any{"dryRun": true}
		for key, value := range arguments {
			dryRun[key] = value
		}
		structuredCredentialResult(t, newOrgFixture(t), dryRun)
	})

	t.Run("apply", func(t *testing.T) {
		fixture := newOrgFixture(t)
		pendingCall(t, fixture, ToolSetOrganizationModel, arguments)
		fixture.credentials.save(t, fixture.dyn, "synthetic-value")
		structured, _ := structuredCredentialResult(t, fixture, arguments)
		require.NotEmpty(t, structured["credentials"])
	})

	t.Run("commit", func(t *testing.T) {
		commit := map[string]any{"mode": "commit"}
		for key, value := range arguments {
			commit[key] = value
		}
		fixture, _ := commitFixture(t, nil)
		pendingCall(t, fixture, ToolSetOrganizationModel, commit)
		fixture.credentials.save(t, fixture.dyn, "synthetic-value")
		structured, _ := structuredCredentialResult(t, fixture, commit)
		require.NotEmpty(t, structured["credentials"])
	})
}

// structuredCredentialResult calls set_organization_model as a client that
// declares URL elicitation and returns the structuredContent, validated against the
// outputSchema tools/list declares and equal to the JSON text, with the
// result's content.
func structuredCredentialResult(t *testing.T, fixture *orgFixture, arguments map[string]any) (map[string]any, []any) {
	t.Helper()
	response := rawCall(t, fixture.ctx, fixture.srv, toolCall(ToolSetOrganizationModel, arguments, modernMeta(true)))
	result := response["result"].(map[string]any)
	require.NotEqual(t, true, result["isError"], result)
	structured := result["structuredContent"].(map[string]any)
	require.NoError(t, outputSchema(t, fixture, ToolSetOrganizationModel).Validate(structured))
	content := result["content"].([]any)
	var text map[string]any
	require.NoError(t, json.Unmarshal([]byte(content[0].(map[string]any)["text"].(string)), &text))
	require.Equal(t, structured, text)
	return structured, content
}

// outputSchema compiles the outputSchema tools/list declares for the tool.
func outputSchema(t *testing.T, fixture *orgFixture, name string) *jsonschema.Schema {
	t.Helper()
	response := rawCall(t, fixture.ctx, fixture.srv, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"})
	for _, tool := range response["result"].(map[string]any)["tools"].([]any) {
		tool := tool.(map[string]any)
		if tool["name"] != name {
			continue
		}
		compiler := jsonschema.NewCompiler()
		require.NoError(t, compiler.AddResource("output.schema.json", tool["outputSchema"]))
		compiled, err := compiler.Compile("output.schema.json")
		require.NoError(t, err)
		return compiled
	}
	t.Fatalf("tools/list has no tool %s", name)
	return nil
}

// pendingInput is the URL elicitation a credential write waits on, as a
// 2026-07-28 client that declares URL elicitation receives it.
type pendingInput struct {
	Key         string
	OperationID string
	URL         string
	Message     string
}

// pendingCall calls tool with arguments as a client that declares URL
// elicitation and returns the one URL elicitation it answers.
func pendingCall(t *testing.T, fixture *orgFixture, tool string, arguments map[string]any) pendingInput {
	t.Helper()
	text, failed := fixture.call(t, tool, arguments)
	require.False(t, failed, text)
	return pendingOf(t, text)
}

// pendingOf reads the input_required answer fixture.call returned as text.
func pendingOf(t *testing.T, text string) pendingInput {
	t.Helper()
	var result struct {
		ResultType    string `json:"resultType"`
		InputRequests map[string]struct {
			Method string `json:"method"`
			Params struct {
				Mode    string `json:"mode"`
				URL     string `json:"url"`
				Message string `json:"message"`
			} `json:"params"`
		} `json:"inputRequests"`
	}
	require.NoError(t, json.Unmarshal([]byte(text), &result), text)
	require.Equal(t, "input_required", result.ResultType, text)
	require.Len(t, result.InputRequests, 1, text)
	for key, request := range result.InputRequests {
		require.Equal(t, "url", request.Params.Mode, text)
		require.True(t, strings.HasPrefix(key, credentialInputPrefix), key)
		return pendingInput{Key: key, OperationID: strings.TrimPrefix(key, credentialInputPrefix), URL: request.Params.URL, Message: request.Params.Message}
	}
	return pendingInput{}
}

// prepareModelOperation calls set_organization_model for model claude of
// payments, with extra arguments, and returns the elicitation it waits on.
func prepareModelOperation(t *testing.T, fixture *orgFixture, extra map[string]any) pendingInput {
	t.Helper()
	return pendingCall(t, fixture, ToolSetOrganizationModel, modelArguments(extra))
}

// modelArguments are the arguments of set_organization_model for model
// claude of payments, with extra.
func modelArguments(extra map[string]any) map[string]any {
	arguments := map[string]any{"organization": "payments", "name": "claude", "provider": "Anthropic", "model": "claude-sonnet-4-6"}
	maps.Copy(arguments, extra)
	return arguments
}

func TestCredentialInputPageStaysOutOfResourceJSON(t *testing.T) {
	credential := organizations.Credential{
		Secret:    "example",
		Key:       "token",
		State:     organizations.CredentialMissing,
		InputPage: &organizations.CredentialInputPage{OperationID: "operation", URL: "https://example.com/input", Message: "Enter the value"},
	}
	require.JSONEq(t, `{"secret":"example","key":"token","state":"missing"}`, mustJSON(t, credential))
}

func TestCredentialWriteToolsDeclareTheirOutputSchema(t *testing.T) {
	fixture := newOrgFixture(t)
	response := rawCall(t, fixture.ctx, fixture.srv, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"})
	declared := map[string]bool{}
	for _, tool := range response["result"].(map[string]any)["tools"].([]any) {
		tool := tool.(map[string]any)
		if schema, ok := tool["outputSchema"].(map[string]any); ok {
			credentialList, hasCredentials := schema["properties"].(map[string]any)["credentials"]
			if hasCredentials {
				items := credentialList.(map[string]any)["items"].(map[string]any)
				properties := items["properties"].(map[string]any)
				require.Contains(t, properties, "state")
				require.NotContains(t, properties, "elicitation", tool["name"])
			}
			declared[tool["name"].(string)] = hasCredentials
		}
	}
	for _, name := range []string{ToolSetOrganizationModel, ToolSetOrganizationConnector, ToolSetOrganizationEgress, ToolReplaceOrganizationCredential} {
		require.True(t, declared[name], name)
	}
}

// The credential operation is bound to the person and the OAuth client, not
// to the MCP session: the repeated call from another session, as after a
// reconnect, finds the same operation instead of opening a second one.
func TestACredentialOperationOutlivesTheSession(t *testing.T) {
	fixture := newOrgFixture(t)
	arguments := map[string]any{"organization": "payments", "name": "claude", "provider": "Anthropic", "model": "claude-sonnet-4-6"}
	first := pendingCall(t, fixture, ToolSetOrganizationModel, arguments)
	ctx := legacyContext(t, fixture, mcp.ProtocolVersion20251125, true)
	again := rawCall(t, ctx, fixture.srv, toolCall(ToolSetOrganizationModel, arguments, nil))
	refusal := again["error"].(map[string]any)
	require.EqualValues(t, mcp.URL_ELICITATION_REQUIRED, refusal["code"])
	elicitation := refusal["data"].(map[string]any)["elicitations"].([]any)[0].(map[string]any)
	require.Equal(t, first.URL, elicitation["url"])
	require.Len(t, fixture.credentials.operations, 1)
}
