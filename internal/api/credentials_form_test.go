package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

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

// liveValueForm is the value of the credential Secrets the tests seed; no tool
// answer may carry it.
const liveValueForm = "sk-live-0123456789abcdef" // #nosec G101 -- a test value

var secretGVRForm = schema.GroupVersionResource{Version: "v1", Resource: "secrets"}

// seedSecretForm puts a credential Secret holding liveValueForm in the fake API
// server, where the tools find it by a dry-run create and never read it.
func seedSecretForm(t *testing.T, f *orgFixture, name, key string) {
	t.Helper()
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Secret", "type": "Opaque",
		"metadata": map[string]any{"name": name, "namespace": orgNS},
		"data":     map[string]any{key: base64.StdEncoding.EncodeToString([]byte(liveValueForm))},
	}}
	_, err := f.dyn.Resource(secretGVRForm).Namespace(orgNS).Create(t.Context(), u, metav1.CreateOptions{})
	require.NoError(t, err)
}

// Every organization tool, called with arguments that reach its answer:
// none of them carries a credential Secret's value, whether the Secret is
// present or replaced.
func TestNoOrganizationToolAnswerCarriesASecretValueForm(t *testing.T) {
	f := newFormOrgFixture(t, organization("payments", nil), model("claude", true))
	seedSecretForm(t, f, "tenant-credential-claude", "apiKey")
	seedSecretForm(t, f, "tenant-credential-gh", "token")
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
		ToolSetOrganizationConnector:  {"organization": "payments", "name": "gh", "url": "https://mcp.github.example/mcp", "credentialHeader": "Authorization"},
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
		assert.NotContains(t, text, liveValueForm, tool)
		assert.NotContains(t, text, "c2stbGl2ZS0wMTIzNDU2Nzg5YWJjZGVm", tool)
	}
}

// rawCallForm sends one JSON-RPC message and answers the whole response.
func rawCallForm(t *testing.T, ctx context.Context, srv *mcpserver.MCPServer, msg map[string]any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(msg)
	require.NoError(t, err)
	out, err := json.Marshal(srv.HandleMessage(ctx, raw))
	require.NoError(t, err)
	var parsed map[string]any
	require.NoError(t, json.Unmarshal(out, &parsed), string(out))
	return parsed
}

func toolCallForm(name string, args map[string]any, extra map[string]any) map[string]any {
	params := map[string]any{"name": name, "arguments": args}
	for k, v := range extra {
		params[k] = v
	}
	return map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": params}
}

// modernMetaForm is the _meta of a 2026-07-28 request; withURL declares URL
// elicitation.
func modernMetaForm(withURL bool) map[string]any {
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

// legacySessionForm is a client session of a protocol before 2026-07-28 that keeps the
// capabilities it declared at initialize.
type legacySessionForm struct {
	mu           sync.Mutex
	capabilities mcp.ClientCapabilities
	version      string
	ch           chan mcp.JSONRPCNotification
}

func (s *legacySessionForm) Initialize()                                         {}
func (s *legacySessionForm) Initialized() bool                                   { return true }
func (s *legacySessionForm) NotificationChannel() chan<- mcp.JSONRPCNotification { return s.ch }
func (s *legacySessionForm) SessionID() string                                   { return "legacy" }
func (s *legacySessionForm) GetClientInfo() mcp.Implementation                   { return mcp.Implementation{} }
func (s *legacySessionForm) SetClientInfo(mcp.Implementation)                    {}
func (s *legacySessionForm) GetClientCapabilities() mcp.ClientCapabilities {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.capabilities
}
func (s *legacySessionForm) SetClientCapabilities(c mcp.ClientCapabilities) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.capabilities = c
}
func (s *legacySessionForm) ProtocolVersion() string { return s.version }
func (s *legacySessionForm) SetProtocolVersion(v string) {
	s.version = v
}

// legacyContextForm initializes a session of a protocol before 2026-07-28 that
// declares, or not, URL elicitation.
func legacyContextForm(t *testing.T, f *orgFixture, version string, withURL bool) context.Context {
	t.Helper()
	session := &legacySessionForm{ch: make(chan mcp.JSONRPCNotification, 16)}
	require.NoError(t, f.srv.RegisterSession(f.ctx, session))
	t.Cleanup(func() { f.srv.UnregisterSession(context.Background(), session.SessionID()) })
	ctx := f.srv.WithContext(f.ctx, session)
	capabilities := map[string]any{}
	if withURL {
		capabilities["elicitation"] = map[string]any{"url": map[string]any{}}
	}
	res := rawCallForm(t, ctx, f.srv, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{
		"protocolVersion": version, "capabilities": capabilities, "clientInfo": map[string]any{"name": "t", "version": "0"},
	}})
	require.Nil(t, res["error"], res)
	return ctx
}

// resultTextForm is the text of a tools/call result.
func resultTextForm(t *testing.T, res map[string]any) string {
	t.Helper()
	result, ok := res["result"].(map[string]any)
	require.True(t, ok, res)
	content, _ := result["content"].([]any)
	require.NotEmpty(t, content, res)
	return content[0].(map[string]any)["text"].(string)
}

// A missing credential is answered with a URL elicitation of its form: a
// -32042 error before protocol 2026-07-28, an input_required result from
// it; a client without URL elicitation gets the link as text. No shape
// carries a value.
func TestAMissingCredentialIsAURLElicitationForm(t *testing.T) {
	arguments := map[string]any{"organization": "payments", "name": "claude", "provider": "Anthropic", "model": "claude-sonnet-4-6"}
	for _, modern := range []bool{false, true} {
		t.Run(fmt.Sprintf("modern=%v", modern), func(t *testing.T) {
			fixture := newFormOrgFixture(t)
			ctx := fixture.ctx
			var extra map[string]any
			if modern {
				extra = modernMetaForm(true)
			} else {
				ctx = legacyContextForm(t, fixture, mcp.ProtocolVersion20251125, true)
			}
			response := rawCallForm(t, ctx, fixture.srv, toolCallForm(ToolSetOrganizationModel, arguments, extra))
			var elicitation map[string]any
			if modern {
				require.Nil(t, response["error"], response)
				result := response["result"].(map[string]any)
				require.Equal(t, "input_required", result["resultType"])
				requests := result["inputRequests"].(map[string]any)
				require.Len(t, requests, 1)
				for key, request := range requests {
					elicitation = request.(map[string]any)["params"].(map[string]any)
					// From 2026-07-28 the input request key identifies the
					// elicitation; its params carry no elicitationId.
					require.NotContains(t, elicitation, "elicitationId")
					elicitation["elicitationId"] = strings.TrimPrefix(key, credentialInputPrefix)
				}
			} else {
				refusal := response["error"].(map[string]any)
				require.EqualValues(t, mcp.URL_ELICITATION_REQUIRED, refusal["code"])
				requests := refusal["data"].(map[string]any)["elicitations"].([]any)
				require.Len(t, requests, 1)
				elicitation = requests[0].(map[string]any)
			}
			require.Equal(t, "url", elicitation["mode"])
			link, err := url.Parse(elicitation["url"].(string))
			require.NoError(t, err)
			id := link.Query().Get("operation")
			require.NotEmpty(t, id)
			require.NotEmpty(t, elicitation["elicitationId"])
			require.Nil(t, fixture.get(t, mcGVR, orgNS, "claude"))
			if modern {
				accepted := modernMetaForm(true)
				accepted["inputResponses"] = map[string]any{credentialInputPrefix + elicitation["elicitationId"].(string): map[string]any{"action": "accept"}}
				retry := rawCallForm(t, ctx, fixture.srv, toolCallForm(ToolSetOrganizationModel, arguments, accepted))
				require.Equal(t, "input_required", retry["result"].(map[string]any)["resultType"], "accepting navigation does not save a credential")
			}
			confirmation := confirmOperation(t, fixture, id)
			status, body, _ := operationHTTP(t, fixture, http.MethodPost, id, confirmation.Version, valuesBody(t, confirmation.Result, "synthetic-value"), nil)
			require.Equal(t, http.StatusOK, status, body)
			if !modern {
				session := mcpserver.ClientSessionFromContext(ctx).(*legacySessionForm)
				select {
				case notification := <-session.ch:
					raw, err := json.Marshal(notification)
					require.NoError(t, err)
					require.Contains(t, string(raw), "notifications/elicitation/complete")
					require.Contains(t, string(raw), elicitation["elicitationId"])
				case <-time.After(3 * time.Second):
					t.Fatal("no elicitation completion notification")
				}
			}
			retry := rawCallForm(t, ctx, fixture.srv, toolCallForm(ToolSetOrganizationModel, arguments, extra))
			require.Nil(t, retry["error"], retry)
			require.Contains(t, resultTextForm(t, retry), `"state":"present"`)
		})
	}
}

func TestCredentialInputCanBeCancelledWithoutWritingForm(t *testing.T) {
	for action, outcome := range map[string]string{"decline": "declined", "cancel": "cancelled"} {
		t.Run(action, func(t *testing.T) {
			fixture := newFormOrgFixture(t)
			arguments := map[string]any{"organization": "payments", "name": "claude", "provider": "Anthropic", "model": "claude-sonnet-4-6"}
			response := rawCallForm(t, fixture.ctx, fixture.srv, toolCallForm(ToolSetOrganizationModel, arguments, modernMetaForm(true)))
			requests := response["result"].(map[string]any)["inputRequests"].(map[string]any)
			key := ""
			for name := range requests {
				key = name
			}
			extra := modernMetaForm(true)
			extra["inputResponses"] = map[string]any{key: map[string]any{"action": action}}
			response = rawCallForm(t, fixture.ctx, fixture.srv, toolCallForm(ToolSetOrganizationModel, arguments, extra))
			require.Equal(t, true, response["result"].(map[string]any)["isError"], response)
			require.Contains(t, resultTextForm(t, response), "Credential input was "+outcome)
			require.Nil(t, fixture.get(t, mcGVR, orgNS, "claude"))
			require.Nil(t, fixture.get(t, secretGVRForm, orgNS, "tenant-credential-claude"))
		})
	}
}

func TestCredentialFallbackAndDryRunForm(t *testing.T) {
	fixture := newFormOrgFixture(t)
	result := prepareModelOperationForm(t, fixture, nil)
	require.True(t, result.Pending)
	require.NotEmpty(t, result.Credentials[0].FormURL)
	require.Contains(t, result.Credentials[0].Next, "Never send the value")
	fixture = newFormOrgFixture(t)
	text, failed := fixture.call(t, ToolSetOrganizationModel, map[string]any{"organization": "payments", "name": "claude", "provider": "Anthropic", "model": "claude-sonnet-4-6", "dryRun": true})
	require.False(t, failed, text)
	require.NotContains(t, text, "credentialOperation")
	require.Nil(t, fixture.get(t, mcGVR, orgNS, "claude"))
}

func TestCredentialWithoutURLElicitationIsAStructuredResultWithAResourceLinkForm(t *testing.T) {
	arguments := map[string]any{"organization": "payments", "name": "claude", "provider": "Anthropic", "model": "claude-sonnet-4-6"}

	t.Run("apply", func(t *testing.T) {
		fixture := newFormOrgFixture(t)
		structured, content := structuredCredentialResultForm(t, fixture, arguments)
		credential := structured["credentials"].([]any)[0].(map[string]any)
		formURL := credential["formUrl"].(string)
		require.Contains(t, formURL, "https://portal.example.com/credentials?operation=")
		require.Contains(t, credential["next"], formURL)
		require.Len(t, content, 2)
		link := content[1].(map[string]any)
		require.Equal(t, "resource_link", link["type"])
		require.Equal(t, formURL, link["uri"])
		require.Equal(t, map[string]any{"audience": []any{"user"}}, link["annotations"])
	})

	t.Run("before resource_link", func(t *testing.T) {
		fixture := newFormOrgFixture(t)
		ctx := legacyContextForm(t, fixture, mcp.ProtocolVersion20250326, false)
		response := rawCallForm(t, ctx, fixture.srv, toolCallForm(ToolSetOrganizationModel, arguments, nil))
		result := response["result"].(map[string]any)
		require.NotEqual(t, true, result["isError"], result)
		require.NotNil(t, result["structuredContent"])
		require.Len(t, result["content"].([]any), 1)
	})

	t.Run("dry run", func(t *testing.T) {
		dryRun := map[string]any{"dryRun": true}
		for key, value := range arguments {
			dryRun[key] = value
		}
		structuredCredentialResultForm(t, newFormOrgFixture(t), dryRun)
	})

	t.Run("commit", func(t *testing.T) {
		commit := map[string]any{"mode": "commit"}
		for key, value := range arguments {
			commit[key] = value
		}
		fixture, _ := commitFormFixture(t, nil)
		structured, _ := structuredCredentialResultForm(t, fixture, commit)
		require.NotEmpty(t, structured["credentials"])
	})
}

// structuredCredentialResultForm calls set_organization_model without URL
// elicitation and returns the structuredContent, validated against the
// outputSchemaForm tools/list declares and equal to the JSON text, with the
// result's content.
func structuredCredentialResultForm(t *testing.T, fixture *orgFixture, arguments map[string]any) (map[string]any, []any) {
	t.Helper()
	response := rawCallForm(t, fixture.ctx, fixture.srv, toolCallForm(ToolSetOrganizationModel, arguments, modernMetaForm(false)))
	result := response["result"].(map[string]any)
	require.NotEqual(t, true, result["isError"], result)
	structured := result["structuredContent"].(map[string]any)
	require.NoError(t, outputSchemaForm(t, fixture, ToolSetOrganizationModel).Validate(structured))
	content := result["content"].([]any)
	var text map[string]any
	require.NoError(t, json.Unmarshal([]byte(content[0].(map[string]any)["text"].(string)), &text))
	require.Equal(t, structured, text)
	return structured, content
}

// outputSchemaForm compiles the outputSchema tools/list declares for the tool.
func outputSchemaForm(t *testing.T, fixture *orgFixture, name string) *jsonschema.Schema {
	t.Helper()
	response := rawCallForm(t, fixture.ctx, fixture.srv, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"})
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

func TestCredentialWriteToolsDeclareTheirOutputSchemaForm(t *testing.T) {
	fixture := newFormOrgFixture(t)
	response := rawCallForm(t, fixture.ctx, fixture.srv, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"})
	declared := map[string]bool{}
	for _, tool := range response["result"].(map[string]any)["tools"].([]any) {
		tool := tool.(map[string]any)
		if schema, ok := tool["outputSchema"].(map[string]any); ok {
			_, hasCredentials := schema["properties"].(map[string]any)["credentials"]
			declared[tool["name"].(string)] = hasCredentials
		}
	}
	for _, name := range []string{ToolSetOrganizationModel, ToolSetOrganizationConnector, ToolSetOrganizationEgress} {
		require.True(t, declared[name], name)
	}
}
