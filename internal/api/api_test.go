package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	brandmcpgo "github.com/giantswarm/mcp-toolkit/brand/mcpgo"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/giantswarm/agent-manager/internal/agents"
	"github.com/giantswarm/agent-manager/internal/chart"
	"github.com/giantswarm/agent-manager/internal/kube"
	"github.com/giantswarm/agent-manager/internal/kube/kubetest"
	"github.com/giantswarm/agent-manager/internal/tags/tagstest"
)

const (
	skillsRepo = "https://github.com/giantswarm/agent-skills"
	mainHead   = "0123456789abcdef0123456789abcdef01234567"
)

type embeddedChart struct{}

func (embeddedChart) Schema(context.Context) chart.Schema { return chart.EmbeddedSchema() }
func (embeddedChart) Info(context.Context) chart.Info {
	return chart.Info{OCIURL: agents.DefaultChartOCIURL, Semver: agents.DefaultChartSemver, SchemaVersion: chart.EmbeddedSchemaVersion, SchemaSource: chart.SourceEmbedded}
}
func (embeddedChart) Name() string        { return "agent" }
func (embeddedChart) OCIURL() string      { return agents.DefaultChartOCIURL }
func (embeddedChart) SemverRange() string { return agents.DefaultChartSemver }

// pinner resolves every ref of skillsRepo to mainHead.
type pinner struct{}

func (pinner) GitHead(_ context.Context, repoURL, ref string) (string, error) {
	if repoURL != skillsRepo {
		return "", fmt.Errorf("unresolvable skill reference: %s", repoURL)
	}
	return mainHead, nil
}
func (pinner) RequireReadable(context.Context, string) error { return nil }

func (pinner) OCIDigest(_ context.Context, ref string) (string, error) {
	return "", fmt.Errorf("unresolvable skill reference: %s", ref)
}

var (
	hrGVR     = schema.GroupVersionResource{Group: "helm.toolkit.fluxcd.io", Version: "v2", Resource: "helmreleases"}
	ociGVR    = schema.GroupVersionResource{Group: "source.toolkit.fluxcd.io", Version: "v1", Resource: "ocirepositories"}
	agentGVR  = schema.GroupVersionResource{Group: "api.kagent.dev", Version: "v1alpha3", Resource: "agents"}
	serverGVR = schema.GroupVersionResource{Group: "api.kagent.dev", Version: "v1alpha3", Resource: "remotemcpservers"}
	mcGVR     = schema.GroupVersionResource{Group: "api.kagent.dev", Version: "v1alpha3", Resource: "modelconfigs"}
	egressGVR = schema.GroupVersionResource{Group: "api.kagent.dev", Version: "v1alpha3", Resource: "egresspolicies"}
)

func newService(t *testing.T) (*agents.Service, *dynamicfake.FakeDynamicClient) {
	t.Helper()
	return newServiceAllowed(t, true)
}

// newServiceAllowed answers every create-access review with allowed.
func newServiceAllowed(t *testing.T, allowed bool) (*agents.Service, *dynamicfake.FakeDynamicClient) {
	t.Helper()
	return newServiceWithChart(t, allowed, embeddedChart{})
}

func newServiceWithChart(t *testing.T, allowed bool, source agents.ChartSource) (*agents.Service, *dynamicfake.FakeDynamicClient) {
	t.Helper()
	return newServiceWithPinner(t, allowed, source, agents.InProcessPinner(pinner{}), agents.Config{DefaultNamespace: "kagent", Version: "test", Tags: tagstest.Rule()})
}

// newServiceWithPinner is newServiceWithChart pinning sources with p and
// configured by cfg.
func newServiceWithPinner(t *testing.T, allowed bool, source agents.ChartSource, p agents.SkillPinner, cfg agents.Config) (*agents.Service, *dynamicfake.FakeDynamicClient) {
	t.Helper()
	mc := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "api.kagent.dev/v1alpha3", "kind": "ModelConfig",
		"metadata": map[string]any{"name": "default-model-config", "namespace": "kagent"},
		"spec":     map[string]any{"provider": "Anthropic", "model": "claude-sonnet-4-6"},
	}}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		hrGVR: "HelmReleaseList", ociGVR: "OCIRepositoryList", agentGVR: "AgentList", serverGVR: "RemoteMCPServerList", mcGVR: "ModelConfigList",
		egressGVR: "EgressPolicyList",
	}, mc, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "api.kagent.dev/v1alpha3", "kind": "EgressPolicy",
		"metadata": map[string]any{"name": "github", "namespace": "kagent"},
		"spec":     map[string]any{"destinations": []any{map[string]any{"origin": "https://github.com"}}},
	}})
	kubetest.AnswerDryRuns(dyn)
	typed := kubefake.NewClientset()
	kubetest.ServeFluxAPIs(typed)
	typed.PrependReactor("create", "selfsubjectaccessreviews", func(a k8stesting.Action) (bool, runtime.Object, error) {
		review := a.(k8stesting.CreateAction).GetObject().(*authorizationv1.SelfSubjectAccessReview)
		review.Status.Allowed = allowed
		return true, review, nil
	})
	client := kube.FromInterfaces(dyn, typed, typed.Discovery())
	svc := agents.New(kube.NewServiceAccountProvider(client), source, nil, p, cfg, nil)
	return svc, dyn
}

func do(t *testing.T, h http.Handler, method, path string, body any) (int, map[string]any) {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		require.NoError(t, json.NewEncoder(&buf).Encode(body))
	}
	req := httptest.NewRequest(method, path, &buf)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out map[string]any
	if rec.Body.Len() > 0 && strings.Contains(rec.Header().Get("Content-Type"), "json") {
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out), rec.Body.String())
	}
	return rec.Code, out
}

func errorMessage(body map[string]any) string {
	msg, _ := body["detail"].(string)
	return msg
}

func TestRESTLifecycle(t *testing.T) {
	svc, _ := newService(t)
	mux := http.NewServeMux()
	NewREST(svc, nil).Register(mux)

	code, info := do(t, mux, http.MethodGet, Prefix+"/info", nil)
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, "test", info["version"])
	assert.Equal(t, "api.kagent.dev/v1alpha3", info["apiVersions"].(map[string]any)["agent"])
	assert.Equal(t, "api.kagent.dev/v1alpha3", info["apiVersions"].(map[string]any)["agentTemplate"])
	assert.Equal(t, "kagent", info["harness"].(map[string]any)["name"])
	assert.Equal(t, false, info["capabilities"].(map[string]any)["commit"])
	assert.Equal(t, true, info["capabilities"].(map[string]any)["tags"])

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, Prefix+"/openapi.yaml", nil))
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), "x-mcp-tool: create_agent")
	assert.Contains(t, rec.Body.String(), `expectedGeneration: { type: integer, description: "Replaced by etag; this argument will be removed. The generation`)

	readOnly := []string{"preset:read-only"}
	code, body := do(t, mux, http.MethodPost, Prefix+"/agents", map[string]any{"name": "sre", "modelConfig": "nope", "toolset": readOnly})
	assert.Equal(t, http.StatusBadRequest, code)
	assert.Equal(t, "invalid_request", body["code"])

	code, body = do(t, mux, http.MethodPost, Prefix+"/agents", map[string]any{"name": "sre", "modelConfig": "default-model-config", "displayName": "SRE", "toolset": readOnly, "unknown": 1})
	assert.Equal(t, http.StatusBadRequest, code, "unknown fields are rejected: %v", body)

	// No toolset: 400 naming the presets. The removed arguments: 400 with the reason.
	code, body = do(t, mux, http.MethodPost, Prefix+"/agents", map[string]any{"name": "sre", "modelConfig": "default-model-config"})
	assert.Equal(t, http.StatusBadRequest, code, body)
	for _, want := range []string{"toolset is required", "preset:read-only", "preset:none", "preset:infrastructure", "preset:agent-platform", "preset:full"} {
		assert.Contains(t, errorMessage(body), want)
	}
	code, body = do(t, mux, http.MethodPost, Prefix+"/agents", map[string]any{"name": "sre", "modelConfig": "default-model-config", "toolset": readOnly, "toolNames": []string{"x_a_b"}})
	assert.Equal(t, http.StatusBadRequest, code, body)
	assert.Contains(t, errorMessage(body), "toolNames never narrowed anything against muster")
	code, body = do(t, mux, http.MethodPost, Prefix+"/agents", map[string]any{"name": "sre", "modelConfig": "default-model-config", "toolset": readOnly, "runtime": "python"})
	assert.Equal(t, http.StatusBadRequest, code, body)
	assert.Contains(t, errorMessage(body), "runtime is gone")
	code, body = do(t, mux, http.MethodPost, Prefix+"/agents", map[string]any{"name": "sre", "modelConfig": "default-model-config", "toolset": readOnly, "skills": map[string]any{"gitRefs": []any{}, "gitAuthSecretName": "tok"}})
	assert.Equal(t, http.StatusBadRequest, code, body)
	assert.Contains(t, errorMessage(body), "skills.gitAuthSecretName moved")

	code, body = do(t, mux, http.MethodPost, Prefix+"/agents/validate", map[string]any{"name": "sre", "modelConfig": "default-model-config"})
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, false, body["valid"], "a dry run without a toolset is invalid: %v", body["errors"])
	code, body = do(t, mux, http.MethodPost, Prefix+"/agents/validate", map[string]any{"name": "sre", "modelConfig": "default-model-config", "toolset": []string{}})
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, false, body["valid"])
	assert.Contains(t, body["errors"].([]any)[0], "preset:none")
	code, _ = do(t, mux, http.MethodPost, Prefix+"/agents/validate", map[string]any{"name": "sre", "modelConfig": "default-model-config", "toolset": readOnly, "runtime": "go"})
	assert.Equal(t, http.StatusBadRequest, code, "validate answers the removed argument the same way")
	code, body = do(t, mux, http.MethodPost, Prefix+"/agents/validate", map[string]any{"name": "sre", "modelConfig": "default-model-config", "toolset": readOnly})
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, true, body["valid"], body["errors"])
	assert.Equal(t, []any{"preset:read-only"}, body["manifests"].(map[string]any)["values"].(map[string]any)["tools"])

	code, body = do(t, mux, http.MethodPost, Prefix+"/agents", map[string]any{"name": "sre", "modelConfig": "default-model-config", "displayName": "SRE", "toolset": readOnly, "tags": []string{"ops", "triage"},
		"skills": []map[string]any{{"git": map[string]any{"url": skillsRepo, "ref": "main"}, "path": "runbooks"}}})
	require.Equal(t, http.StatusCreated, code, body)
	assert.Equal(t, true, body["created"].(map[string]any)["helmRelease"])
	assert.Equal(t, true, body["created"].(map[string]any)["ociRepository"])
	assert.Equal(t, []any{"preset:read-only"}, body["agent"].(map[string]any)["toolset"])
	_, implicit := body["agent"].(map[string]any)["implicitFullAccess"]
	assert.False(t, implicit)
	skills := body["agent"].(map[string]any)["skills"].([]any)
	require.Len(t, skills, 1)
	assert.Equal(t, mainHead, skills[0].(map[string]any)["git"].(map[string]any)["commit"], "the branch is written and reported as its head commit")

	code, body = do(t, mux, http.MethodPost, Prefix+"/agents", map[string]any{"name": "sre", "modelConfig": "default-model-config", "toolset": readOnly})
	assert.Equal(t, http.StatusConflict, code, body)

	code, body = do(t, mux, http.MethodGet, Prefix+"/agents?namespace=kagent", nil)
	assert.Equal(t, http.StatusOK, code)
	require.Len(t, body["agents"], 1)
	summary := body["agents"].([]any)[0].(map[string]any)
	assert.Equal(t, "SRE", summary["displayName"])
	assert.Equal(t, []any{"preset:read-only"}, summary["toolset"])
	assert.NotContains(t, summary, "values")
	assert.NotContains(t, summary, "skills")
	code, body = do(t, mux, http.MethodGet, Prefix+"/agents?namespace=kagent&details=true", nil)
	assert.Equal(t, http.StatusOK, code)
	require.Len(t, body["agents"], 1)
	assert.Contains(t, body["agents"].([]any)[0], "values")
	for _, tc := range []struct {
		name  string
		query string
		want  int
	}{
		{name: "no filter", query: "", want: 1},
		{name: "empty filter", query: "&tags=", want: 1},
		{name: "any of them matches", query: "&tags=nope&tags=triage", want: 1},
		{name: "comma-joined, case and spaces ignored", query: "&tags=nope,%20OPS%20", want: 1},
		{name: "none matches", query: "&tags=nope", want: 0},
	} {
		t.Run("tags filter/"+tc.name, func(t *testing.T) {
			code, body := do(t, mux, http.MethodGet, Prefix+"/agents?namespace=kagent"+tc.query, nil)
			assert.Equal(t, http.StatusOK, code)
			assert.Len(t, body["agents"], tc.want)
		})
	}

	code, body = do(t, mux, http.MethodGet, Prefix+"/agents/kagent/sre", nil)
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, "SRE", body["displayName"])
	assert.Equal(t, "helmrelease", body["managed"])
	assert.Equal(t, []any{"preset:read-only"}, body["toolset"])

	code, body = do(t, mux, http.MethodPatch, Prefix+"/agents/kagent/sre", map[string]any{"description": "helps", "toolset": []string{"preset:read-only", "server:github"}})
	assert.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, []any{"agent.description", "tools"}, body["changed"])
	assert.Equal(t, []any{"preset:read-only", "server:github"}, body["after"].(map[string]any)["tools"])
	code, body = do(t, mux, http.MethodPatch, Prefix+"/agents/kagent/sre", map[string]any{"refreshSkills": true})
	assert.Equal(t, http.StatusOK, code, body)
	assert.Empty(t, body["changed"], "already at the default-branch head")
	code, body = do(t, mux, http.MethodPatch, Prefix+"/agents/kagent/sre", map[string]any{"toolNames": []string{"x_a_b"}})
	assert.Equal(t, http.StatusBadRequest, code, body)
	assert.Contains(t, errorMessage(body), "toolNames never narrowed")
	code, body = do(t, mux, http.MethodPatch, Prefix+"/agents/kagent/sre", map[string]any{"runtime": "go"})
	assert.Equal(t, http.StatusBadRequest, code, body)
	assert.Contains(t, errorMessage(body), "runtime is gone")
	code, body = do(t, mux, http.MethodPatch, Prefix+"/agents/kagent/sre", map[string]any{"toolset": []string{}})
	assert.Equal(t, http.StatusBadRequest, code, body)
	assert.Contains(t, errorMessage(body), "preset:none")
	code, body = do(t, mux, http.MethodPost, Prefix+"/agents/validate", map[string]any{"name": "sre", "update": true, "toolNames": []string{"x"}})
	assert.Equal(t, http.StatusBadRequest, code, body)
	code, body = do(t, mux, http.MethodPost, Prefix+"/agents/validate", map[string]any{
		"name": "sre", "update": true, "tools": []string{"server:github"}, "toolset": readOnly,
		"approval": map[string]any{"settings": map[string]string{"server:github": "Ask"}},
	})
	require.Equal(t, http.StatusBadRequest, code, body)
	require.Contains(t, errorMessage(body), "pass tools or the deprecated toolset")
	code, body = do(t, mux, http.MethodPost, Prefix+"/agents/validate", map[string]any{"name": "sre", "update": true, "default": ""})
	require.Equal(t, http.StatusOK, code, body)
	// The dry run takes mode and checks it as the write does.
	code, body = do(t, mux, http.MethodPost, Prefix+"/agents/validate", map[string]any{"name": "sre", "update": true, "description": "helps", "mode": "push"})
	assert.Equal(t, http.StatusBadRequest, code, body)
	assert.Contains(t, errorMessage(body), "want apply or commit")
	code, body = do(t, mux, http.MethodPost, Prefix+"/agents/validate", map[string]any{"name": "sre", "update": true, "description": "helps", "mode": "commit"})
	assert.Equal(t, http.StatusNotImplemented, code, body)
	assert.Equal(t, "unsupported", body["code"], "commit mode is not configured here")
	code, body = do(t, mux, http.MethodPost, Prefix+"/agents/validate", map[string]any{"name": "sre", "update": true, "description": "helps", "mode": "apply"})
	assert.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, true, body["valid"], body["errors"])

	code, body = do(t, mux, http.MethodGet, Prefix+"/agents/kagent/sre/status", nil)
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, "progressing", body["verdict"])

	code, body = do(t, mux, http.MethodGet, Prefix+"/modelconfigs", nil)
	assert.Equal(t, http.StatusOK, code)
	assert.Len(t, body["modelConfigs"], 1)

	code, body = do(t, mux, http.MethodGet, Prefix+"/egresspolicies", nil)
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, []any{map[string]any{"name": "github", "namespace": "kagent", "destinations": []any{map[string]any{"origin": "https://github.com"}}}}, withoutETags(t, body["egressPolicies"]))

	code, body = do(t, mux, http.MethodGet, Prefix+"/skills", nil)
	assert.Equal(t, http.StatusNotImplemented, code, body)

	code, body = do(t, mux, http.MethodDelete, Prefix+"/agents/kagent/sre", nil)
	assert.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, true, body["helmReleaseDeleted"])
	assert.Equal(t, true, body["ociRepositoryDeleted"])

	code, _ = do(t, mux, http.MethodGet, Prefix+"/agents/kagent/sre", nil)
	assert.Equal(t, http.StatusNotFound, code)
}

type mcpHandler interface {
	HandleMessage(ctx context.Context, message json.RawMessage) mcp.JSONRPCMessage
}

func callTool(t *testing.T, srv mcpHandler, name string, args map[string]any) (string, bool) {
	t.Helper()
	return callToolCtx(t, context.Background(), srv, name, args)
}

func callToolCtx(t *testing.T, ctx context.Context, srv mcpHandler, name string, args map[string]any) (string, bool) {
	t.Helper()
	req := map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}}
	raw, err := json.Marshal(req)
	require.NoError(t, err)
	out, err := json.Marshal(srv.HandleMessage(ctx, raw))
	require.NoError(t, err)
	var parsed struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(out, &parsed))
	if parsed.Error != nil {
		return parsed.Error.Message, true
	}
	require.NotEmpty(t, parsed.Result.Content, string(out))
	return parsed.Result.Content[0].Text, parsed.Result.IsError
}

// hints is the annotation block of tools/list. The pointers catch an omitted
// hint, which a client reads as the spec default.
type hints struct {
	ReadOnlyHint    *bool `json:"readOnlyHint"`
	DestructiveHint *bool `json:"destructiveHint"`
	IdempotentHint  *bool `json:"idempotentHint"`
	OpenWorldHint   *bool `json:"openWorldHint"`
}

func annotations(readOnlyHint, destructiveHint, idempotentHint, openWorldHint bool) hints {
	return hints{&readOnlyHint, &destructiveHint, &idempotentHint, &openWorldHint}
}

// The hint values, so the table below reads as words rather than as four
// positional booleans.
const (
	readOnly, writes          = true, false
	destructive, additive     = true, false
	idempotent, notIdempotent = true, false
	openWorld, closedWorld    = true, false
)

// wantHints is the annotation every tool must advertise. Reads are read-only and
// never destructive; create only adds (it refuses a name that exists); update
// overwrites in place, and re-resolves a ref, so it is neither additive nor
// idempotent; delete is destructive. Open-world is the tools that resolve a
// caller-named GitHub repository or OCI reference.
var wantHints = map[string]hints{
	ToolGetInfo:            annotations(readOnly, additive, notIdempotent, closedWorld),
	ToolListAgents:         annotations(readOnly, additive, notIdempotent, closedWorld),
	ToolGetAgent:           annotations(readOnly, additive, notIdempotent, closedWorld),
	ToolGetAgentStatus:     annotations(readOnly, additive, notIdempotent, closedWorld),
	ToolListModelConfigs:   annotations(readOnly, additive, notIdempotent, closedWorld),
	ToolListEgressPolicies: annotations(readOnly, additive, notIdempotent, closedWorld),
	ToolValidateAgent:      annotations(readOnly, additive, notIdempotent, openWorld),
	ToolListSkills:         annotations(readOnly, additive, notIdempotent, openWorld),
	ToolCreateAgent:        annotations(writes, additive, notIdempotent, openWorld),
	ToolUpdateAgent:        annotations(writes, destructive, notIdempotent, closedWorld),
	ToolUpdateAgentAccess:  annotations(writes, destructive, notIdempotent, openWorld),
	// set_agent_approval converges on its settings and may drop grants.
	ToolSetAgentApproval:   annotations(writes, destructive, idempotent, closedWorld),
	ToolListApprovalGrants: annotations(readOnly, additive, notIdempotent, closedWorld),
	ToolDeleteAgent:        annotations(writes, destructive, notIdempotent, closedWorld),
	// move_agent deletes the source, and kagent the agent's Sessions with it.
	ToolMoveAgent:      annotations(writes, destructive, notIdempotent, closedWorld),
	ToolListSessions:   annotations(readOnly, additive, notIdempotent, closedWorld),
	ToolGetSession:     annotations(readOnly, additive, notIdempotent, closedWorld),
	ToolGetSessionTurn: annotations(readOnly, additive, notIdempotent, closedWorld),
	// start_session messages an agent, which acts on the world with its tools.
	ToolStartSession: annotations(writes, additive, notIdempotent, openWorld),
	// send_session_message too, and the person's answer lets a paused tool call run.
	ToolSendSessionMessage: annotations(writes, additive, notIdempotent, openWorld),
	// delete_session ends a conversation for good, so clients ask first.
	// rename_session sets the name it is given: the same call twice changes
	// nothing more.
	ToolRenameSession:  annotations(writes, additive, idempotent, closedWorld),
	ToolDeleteSession:  annotations(writes, destructive, notIdempotent, closedWorld),
	ToolToolchainUsers: annotations(readOnly, additive, notIdempotent, closedWorld),
	// The organization tools act on the cluster only. A create adds; a set or
	// a member change converges on the arguments (idempotent) and may
	// replace what was there; a delete erases.
	ToolListOrganizations:             annotations(readOnly, additive, notIdempotent, closedWorld),
	ToolGetOrganization:               annotations(readOnly, additive, notIdempotent, closedWorld),
	ToolListOrganizationMembers:       annotations(readOnly, additive, notIdempotent, closedWorld),
	ToolListOrganizationConnector:     annotations(readOnly, additive, notIdempotent, closedWorld),
	ToolCreateOrganization:            annotations(writes, additive, notIdempotent, closedWorld),
	ToolUpdateOrganization:            annotations(writes, destructive, idempotent, closedWorld),
	ToolDeleteOrganization:            annotations(writes, destructive, notIdempotent, closedWorld),
	ToolAddOrganizationMember:         annotations(writes, additive, idempotent, closedWorld),
	ToolRemoveOrganizationMember:      annotations(writes, destructive, idempotent, closedWorld),
	ToolSetOrganizationModel:          annotations(writes, destructive, idempotent, closedWorld),
	ToolSetOrganizationConnector:      annotations(writes, destructive, idempotent, closedWorld),
	ToolSetOrganizationEgress:         annotations(writes, destructive, idempotent, closedWorld),
	ToolDeleteOrganizationObject:      annotations(writes, destructive, notIdempotent, closedWorld),
	ToolReplaceOrganizationCredential: annotations(writes, destructive, idempotent, closedWorld),
}

func TestMCPToolsMirrorREST(t *testing.T) {
	svc, dyn := newService(t)
	srv := NewMCPServer(svc, "test")

	listReq, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"})
	out, _ := json.Marshal(srv.HandleMessage(context.Background(), listReq))
	var listed struct {
		Result struct {
			Tools []struct {
				Name        string `json:"name"`
				Description string `json:"description"`
				InputSchema struct {
					Properties map[string]any `json:"properties"`
					Required   []string       `json:"required"`
				} `json:"inputSchema"`
				Annotations hints `json:"annotations"`
			} `json:"tools"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal(out, &listed))
	names := map[string]bool{}
	for _, tool := range listed.Result.Tools {
		names[tool.Name] = true
		for _, removed := range []string{"toolNames", "runtime"} {
			_, has := tool.InputSchema.Properties[removed]
			assert.False(t, has, "%s still declares %s", tool.Name, removed)
		}
		switch tool.Name {
		case ToolCreateAgent:
			assert.EqualValues(t, 128, tool.InputSchema.Properties["toolset"].(map[string]any)["maxItems"])
			assert.EqualValues(t, agents.MaxToolEntries, tool.InputSchema.Properties["tools"].(map[string]any)["maxItems"])
			assert.NotContains(t, tool.InputSchema.Required, "toolset", "tools or the deprecated toolset")
			assert.NotContains(t, tool.InputSchema.Required, "modelConfig", "omitted, the namespace default")
			assert.Contains(t, tool.InputSchema.Properties["toolset"].(map[string]any)["description"], "preset:none")
			skills := tool.InputSchema.Properties["skills"].(map[string]any)
			assert.Equal(t, "array", skills["type"], "skills is a list")
			assert.NotContains(t, tool.InputSchema.Properties, "refreshSkills")
		case ToolUpdateAgent:
			for _, access := range []string{"tools", "toolset", "refreshSkills", "skills", "harness", "default"} {
				assert.NotContains(t, tool.InputSchema.Properties, access, "update_agent changes what an agent is, not %s", access)
			}
		case ToolUpdateAgentAccess:
			assert.Contains(t, tool.InputSchema.Properties, "tools")
			assert.Contains(t, tool.InputSchema.Properties, "toolset")
			assert.Contains(t, tool.InputSchema.Properties, "refreshSkills")
			assert.NotContains(t, tool.InputSchema.Properties, "default")
			assert.NotContains(t, tool.InputSchema.Properties, "systemMessage")
		case ToolSetAgentApproval:
			assert.Contains(t, tool.InputSchema.Properties, "settings")
			assert.Contains(t, tool.InputSchema.Properties, "default")
			assert.NotContains(t, tool.InputSchema.Properties, "tools")
		case ToolValidateAgent:
			assert.Contains(t, tool.InputSchema.Properties, "toolset")
			assert.NotContains(t, tool.InputSchema.Required, "toolset")
		}
		switch tool.Name {
		case ToolCreateAgent, ToolUpdateAgent, ToolValidateAgent:
			tags, ok := tool.InputSchema.Properties["tags"].(map[string]any)
			require.True(t, ok, "%s takes tags", tool.Name)
			assert.Equal(t, "array", tags["type"], "%s: tags is a list", tool.Name)
			assert.NotContains(t, tool.InputSchema.Required, "tags")
		}
		switch tool.Name {
		case ToolCreateAgent, ToolUpdateAgent, ToolUpdateAgentAccess, ToolSetAgentApproval, ToolDeleteAgent:
			for _, arg := range []string{"mode", "dryRun", "repository", "branch", "path"} {
				assert.Contains(t, tool.InputSchema.Properties, arg, "%s takes %s", tool.Name, arg)
			}
			assert.Equal(t, []any{agents.ModeApply, agents.ModeCommit}, tool.InputSchema.Properties["mode"].(map[string]any)["enum"])
		case ToolMoveAgent:
			// Both sides of a move take the target agent-manager finds.
			for _, arg := range []string{"repository", "branch", "path"} {
				assert.NotContains(t, tool.InputSchema.Properties, arg, "%s takes no commit target", tool.Name)
			}
		case ToolStartSession:
			assert.ElementsMatch(t, []string{"name"}, tool.InputSchema.Required, "message is optional")
			assert.Contains(t, tool.InputSchema.Properties, "message")
		case ToolSendSessionMessage:
			assert.ElementsMatch(t, []string{"sessionId"}, tool.InputSchema.Required, "message is optional")
			assert.ElementsMatch(t, []string{"sessionId", "message", "requestId"}, slices.Collect(maps.Keys(tool.InputSchema.Properties)), "the person answers a paused turn, never an argument")
		case ToolDeleteSession:
			assert.ElementsMatch(t, []string{"sessionId"}, tool.InputSchema.Required)
		case ToolRenameSession:
			assert.ElementsMatch(t, []string{"sessionId", "sessionName"}, tool.InputSchema.Required)
		}
		want, known := wantHints[tool.Name]
		require.True(t, known, "no expected hints for %s", tool.Name)
		assert.Equal(t, want, tool.Annotations, tool.Name)
	}
	for _, want := range AllToolNames() {
		assert.True(t, names[want], "tool %s missing", want)
	}
	assert.Len(t, listed.Result.Tools, len(AllToolNames()))

	text, isErr := callTool(t, srv, ToolGetInfo, nil)
	require.False(t, isErr, text)
	assert.NotContains(t, text, "\n", "tool results are compact JSON")
	assert.Contains(t, text, `"identity":"serviceAccount"`)
	assert.Contains(t, text, `"agent":"api.kagent.dev/v1alpha3"`)
	assert.Contains(t, text, `"semver":"\u003e=4.0.0-0 \u003c5.0.0-0"`)

	text, isErr = callTool(t, srv, ToolCreateAgent, map[string]any{"name": "sre", "modelConfig": "nope", "toolset": []string{"preset:read-only"}})
	assert.True(t, isErr)
	assert.True(t, strings.HasPrefix(text, "invalid_request:"), text)

	// Refused without a toolset, naming the presets; the removed arguments are explained.
	text, isErr = callTool(t, srv, ToolCreateAgent, map[string]any{"name": "sre", "modelConfig": "default-model-config"})
	assert.True(t, isErr)
	for _, want := range []string{"invalid_request:", "toolset is required", "preset:read-only", "preset:none", "preset:infrastructure", "preset:agent-platform", "preset:full"} {
		assert.Contains(t, text, want)
	}
	text, isErr = callTool(t, srv, ToolCreateAgent, map[string]any{"name": "sre", "modelConfig": "default-model-config", "toolNames": []string{"x_a_b"}})
	assert.True(t, isErr)
	assert.Contains(t, text, "toolNames never narrowed anything against muster")
	text, isErr = callTool(t, srv, ToolCreateAgent, map[string]any{"name": "sre", "modelConfig": "default-model-config", "toolset": []string{"preset:full"}, "runtime": "python"})
	assert.True(t, isErr)
	assert.Contains(t, text, "runtime is gone")
	text, isErr = callTool(t, srv, ToolCreateAgent, map[string]any{"name": "sre", "modelConfig": "default-model-config", "toolset": []string{"preset:full"}, "skills": map[string]any{"gitRefs": []any{}}})
	assert.True(t, isErr)
	assert.Contains(t, text, "skills is a list now")
	text, isErr = callTool(t, srv, ToolValidateAgent, map[string]any{"name": "sre", "modelConfig": "default-model-config", "toolset": []string{"toolset:shared"}})
	require.False(t, isErr, text)
	assert.Contains(t, text, `"valid":false`)
	assert.Contains(t, text, "reserved")

	text, isErr = callTool(t, srv, ToolCreateAgent, map[string]any{
		"name": "sre", "modelConfig": "default-model-config", "displayName": "SRE", "tags": []string{"ops"},
		"skills":  []map[string]any{{"git": map[string]any{"url": skillsRepo, "ref": "main"}, "path": "runbooks"}},
		"toolset": []string{"preset:read-only", "workflow:incident-triage"},
	})
	require.False(t, isErr, text)
	var created map[string]any
	require.NoError(t, json.Unmarshal([]byte(text), &created))
	assert.Equal(t, true, created["created"].(map[string]any)["helmRelease"])
	assert.Equal(t, []any{"preset:read-only", "workflow:incident-triage"}, created["agent"].(map[string]any)["toolset"])

	hr, err := dyn.Resource(hrGVR).Namespace("kagent").Get(context.Background(), "sre", metav1.GetOptions{})
	require.NoError(t, err)
	values, _, _ := unstructured.NestedMap(hr.Object, "spec", "values")
	assert.Equal(t, []any{map[string]any{"name": "runbooks", "path": "runbooks", "git": map[string]any{"url": skillsRepo, "commit": mainHead}}}, values["skills"], "the chart's skills list, pinned")
	assert.Equal(t, []any{"preset:read-only", "workflow:incident-triage"}, values["tools"])
	_, hasMuster := values["muster"]
	assert.False(t, hasMuster, "no muster.url configured: nothing composed, the chart default applies")

	// update: an explicit "" clears, absent leaves.
	text, isErr = callTool(t, srv, ToolUpdateAgent, map[string]any{"name": "sre", "displayName": "", "description": "helps"})
	require.False(t, isErr, text)
	assert.Contains(t, text, `"agent.description"`)
	assert.Contains(t, text, `"agent.displayName"`)

	// update_agent_access replaces the toolset as a whole; [] and the removed arguments are refused.
	text, isErr = callTool(t, srv, ToolUpdateAgent, map[string]any{"name": "sre", "toolset": []string{"preset:none"}})
	assert.True(t, isErr)
	assert.Contains(t, text, "update_agent does not take toolset: use update_agent_access")
	text, isErr = callTool(t, srv, ToolUpdateAgentAccess, map[string]any{"name": "sre", "description": "x"})
	assert.True(t, isErr)
	assert.Contains(t, text, "update_agent_access does not take description: use update_agent")
	text, isErr = callTool(t, srv, ToolUpdateAgentAccess, map[string]any{"name": "sre", "default": "Ask"})
	assert.True(t, isErr)
	assert.Contains(t, text, "update_agent_access does not take default: use set_agent_approval")
	text, isErr = callTool(t, srv, ToolUpdateAgentAccess, map[string]any{"name": "sre", "toolset": []string{"preset:none"}})
	require.False(t, isErr, text)
	assert.Contains(t, text, `"changed":["tools"]`)
	text, isErr = callTool(t, srv, ToolUpdateAgentAccess, map[string]any{"name": "sre", "toolset": []string{}})
	assert.True(t, isErr)
	assert.Contains(t, text, "preset:none")
	text, isErr = callTool(t, srv, ToolUpdateAgent, map[string]any{"name": "sre", "toolNames": []string{"x_a_b"}})
	assert.True(t, isErr)
	assert.Contains(t, text, "toolNames never narrowed")
	text, isErr = callTool(t, srv, ToolUpdateAgentAccess, map[string]any{"name": "sre", "refreshSkills": true})
	require.False(t, isErr, text)
	assert.Contains(t, text, `"changed":[]`, "already at the head: nothing changes")
	text, isErr = callTool(t, srv, ToolGetAgent, map[string]any{"name": "sre"})
	require.False(t, isErr, text)
	assert.Contains(t, text, `"toolset":["preset:none"]`)
	assert.Contains(t, text, `"commit":"`+mainHead+`"`)

	text, isErr = callTool(t, srv, ToolValidateAgent, map[string]any{
		"name": "sre", "update": true, "tools": []string{"server:github"}, "toolset": []string{"preset:read-only"}, "default": "",
		"approval": map[string]any{"settings": map[string]string{"server:github": "Ask"}},
	})
	require.True(t, isErr, text)
	require.Contains(t, text, "pass tools or the deprecated toolset")
	text, isErr = callTool(t, srv, ToolValidateAgent, map[string]any{"name": "sre", "update": true, "runtime": "rust"})
	assert.True(t, isErr)
	assert.Contains(t, text, "runtime is gone")
	text, isErr = callTool(t, srv, ToolValidateAgent, map[string]any{"name": "sre", "update": true, "description": "helps", "mode": "push"})
	assert.True(t, isErr)
	assert.Contains(t, text, "want apply or commit")
	text, isErr = callTool(t, srv, ToolValidateAgent, map[string]any{"name": "sre", "update": true, "description": "helps", "mode": "commit"})
	assert.True(t, isErr)
	assert.True(t, strings.HasPrefix(text, "unsupported:"), text)

	text, isErr = callTool(t, srv, ToolGetAgentStatus, map[string]any{"name": "sre"})
	require.False(t, isErr, text)
	assert.Contains(t, text, `"verdict":"progressing"`)

	text, isErr = callTool(t, srv, ToolListAgents, nil)
	require.False(t, isErr, text)
	assert.Contains(t, text, `"name":"sre"`)
	assert.Contains(t, text, `"toolset":["preset:none"]`)
	assert.NotContains(t, text, `"values"`, "the summary leaves the values to get_agent")
	assert.NotContains(t, text, `"skills"`)
	text, isErr = callTool(t, srv, ToolListAgents, map[string]any{"details": true})
	require.False(t, isErr, text)
	assert.Contains(t, text, `"values"`, "details reports every agent in full")
	assert.Contains(t, text, `"commit":"`+mainHead+`"`)
	for _, tc := range []struct {
		name string
		tags any
		want bool
	}{
		{name: "no filter", tags: nil, want: true},
		{name: "empty filter", tags: []string{}, want: true},
		{name: "any of them, case and spaces ignored", tags: []string{"nope", " OPS "}, want: true},
		{name: "none matches", tags: []string{"nope"}, want: false},
		{name: "one string", tags: "OPS", want: true},
		{name: "one string, none matches", tags: "nope", want: false},
		{name: "comma-joined string", tags: "nope, ops", want: true},
		{name: "comma-joined element", tags: []string{"nope,ops"}, want: true},
	} {
		args := map[string]any{}
		if tc.tags != nil {
			args["tags"] = tc.tags
		}
		text, isErr = callTool(t, srv, ToolListAgents, args)
		require.False(t, isErr, text)
		if tc.want {
			assert.Contains(t, text, `"name":"sre"`, tc.name)
		} else {
			assert.Equal(t, `{"agents":[]}`, text, tc.name)
		}
	}

	text, isErr = callTool(t, srv, ToolDeleteAgent, map[string]any{"name": "sre"})
	require.False(t, isErr, text)
	assert.Contains(t, text, `"ociRepositoryDeleted":true`)

	text, isErr = callTool(t, srv, ToolGetAgent, map[string]any{"name": "sre"})
	assert.True(t, isErr)
	assert.True(t, strings.HasPrefix(text, "not_found:"), text)
}

func TestClassifyMapsEverySentinel(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{agents.ErrNotFound, http.StatusNotFound, "not_found"},
		{agents.ErrInvalid, http.StatusBadRequest, "invalid_request"},
		{agents.ErrConflict, http.StatusConflict, "conflict"},
		{agents.ErrForbidden, http.StatusForbidden, "forbidden"},
		{agents.ErrInvalidToken, http.StatusUnauthorized, "invalid_token"},
		{agents.ErrUnsupported, http.StatusNotImplemented, "unsupported"},
		{agents.ErrGitOpsOwned, http.StatusConflict, "gitops_owned"},
		{agents.ErrAuthRequired, http.StatusForbidden, "auth_required"},
		{&agents.GrantRequiredError{Apps: []string{"github"}}, http.StatusForbidden, "grant_required"},
		{errors.New("boom"), http.StatusBadGateway, "backend_error"},
	} {
		answer, _ := classify(fmt.Errorf("%w: detail", tc.err))
		assert.Equal(t, tc.status, answer.Status, tc.code)
		assert.Equal(t, tc.code, answer.Code)
	}
}

// The MCP error leads with the code once: the sentinel's own text is not
// repeated after it.
func TestMCPErrorsCarryTheCodeOnce(t *testing.T) {
	sre := map[string]any{"name": "sre", "modelConfig": "default-model-config", "toolset": []string{"preset:read-only"}}

	svc, _ := newServiceAllowed(t, false)
	text, isErr := callTool(t, NewMCPServer(svc, "test"), ToolCreateAgent, sre)
	assert.True(t, isErr)
	assert.True(t, strings.HasPrefix(text, "forbidden: create HelmRelease kagent/sre: "), text)

	svc, _ = newService(t)
	srv := NewMCPServer(svc, "test")
	text, isErr = callTool(t, srv, ToolCreateAgent, sre)
	require.False(t, isErr, text)
	text, isErr = callTool(t, srv, ToolCreateAgent, sre)
	assert.True(t, isErr)
	assert.True(t, strings.HasPrefix(text, "conflict: HelmRelease kagent/sre already exists"), text)

	for _, c := range errorTypes {
		got := errResult(fmt.Errorf("%w: detail", c.sentinel)).Content[0].(mcp.TextContent).Text
		assert.Equal(t, c.problem.Code+": detail", got)
	}
	got := errResult(errors.New("boom")).Content[0].(mcp.TextContent).Text
	assert.Equal(t, "backend_error: boom", got)
}

func TestErrResultNamesTheMissingGrant(t *testing.T) {
	res := errResult(fmt.Errorf("create: %w", &agents.GrantRequiredError{Apps: []string{"github"}, Reason: "grant it"}))
	require.True(t, res.IsError)
	require.Equal(t, "grant_required: grant it", res.Content[0].(mcp.TextContent).Text)
	raw, err := json.Marshal(res)
	require.NoError(t, err)
	var wire struct {
		StructuredContent map[string]any `json:"structuredContent"`
	}
	require.NoError(t, json.Unmarshal(raw, &wire))
	require.Equal(t, map[string]any{"status": "grant_required", "apps": []any{"github"}, "message": "grant it"}, wire.StructuredContent)
	require.Len(t, res.Content, 2)
	var serialized map[string]any
	require.NoError(t, json.Unmarshal([]byte(res.Content[1].(mcp.TextContent).Text), &serialized))
	require.Equal(t, wire.StructuredContent, serialized, "the second text block is the structured content serialized")
}

// REST answers a problem; its deprecated member error repeats it for clients
// of the older body.
func TestRESTErrorsAreProblems(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		want string
	}{
		"described by its status": {
			err: fmt.Errorf("%w: no agent sre", agents.ErrNotFound),
			want: `{"type": "about:blank", "title": "Not Found", "status": 404, "detail": "no agent sre", "code": "not_found",
				"error": {"code": "not_found", "message": "not found: no agent sre"}}`,
		},
		"a missing grant": {
			err: fmt.Errorf("create: %w", &agents.GrantRequiredError{Apps: []string{"github"}, Reason: "grant it", ConnectURL: "https://skills.example.test/connect"}),
			want: `{"type": "https://github.com/giantswarm/mcp-toolkit/blob/main/docs/problems.md#grant_required", "title": "Provider App grant required",
				"status": 403, "detail": "grant it", "code": "grant_required", "apps": ["github"], "connectUrl": "https://skills.example.test/connect",
				"error": {"code": "grant_required", "message": "create: grant_required: grant it", "grant": {"app": "github", "connectUrl": "https://skills.example.test/connect"}}}`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			NewREST(nil, nil).writeError(rec, tc.err)
			require.Equal(t, "application/problem+json", rec.Header().Get("Content-Type"))
			require.JSONEq(t, tc.want, rec.Body.String())
		})
	}
}

type toolApprovalChart struct{ embeddedChart }

func (toolApprovalChart) Schema(context.Context) chart.Schema {
	approvalSchema := chart.EmbeddedSchema()
	approvalSchema.Document = runtime.DeepCopyJSONValue(approvalSchema.Document)
	properties := approvalSchema.Document.(map[string]any)["properties"].(map[string]any)
	properties["tools"] = map[string]any{"type": "array"}
	properties["default"] = map[string]any{"type": "string"}
	return approvalSchema
}

func TestValidateAgentOutputAcrossProtocolVersions(t *testing.T) {
	for _, version := range mcp.ValidProtocolVersions {
		t.Run(version, func(t *testing.T) {
			fixture := newPublicFixture(t, in(ownModel(), "kagent"))
			createSRE(t, fixture)
			ctx := fixture.ctx
			var params map[string]any
			if version == mcp.ProtocolVersion20260728 {
				params = modernMeta(false)
			} else {
				ctx = legacyContext(t, fixture, version, false)
			}
			listing := rawCall(t, ctx, fixture.srv, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list", "params": params})
			var definition map[string]any
			for _, item := range listing["result"].(map[string]any)["tools"].([]any) {
				tool := item.(map[string]any)
				if tool["name"] == ToolValidateAgent {
					definition = tool
					break
				}
			}
			require.NotNil(t, definition)
			var schema *jsonschema.Schema
			if version >= mcp.ProtocolVersion20250618 {
				compiler := jsonschema.NewCompiler()
				require.NoError(t, compiler.AddResource("validation.json", definition["outputSchema"]))
				var err error
				schema, err = compiler.Compile("validation.json")
				require.NoError(t, err)
			} else {
				require.NotContains(t, definition, "outputSchema")
			}

			for _, test := range []struct {
				args  map[string]any
				valid bool
			}{
				{map[string]any{"name": "example", "modelConfig": "own", "tools": []any{"preset:read-only"}}, true},
				{map[string]any{"name": "example", "organization": "payments"}, false},
				{map[string]any{"name": "sre", "organization": "payments", "update": true, "approval": map[string]any{"settings": map[string]any{"server:unknown": "Allow"}}}, false},
				{map[string]any{"name": "sre", "organization": "payments", "public": true, "update": true, "description": "changed"}, true},
			} {
				args := test.args
				response := rawCall(t, ctx, fixture.srv, toolCall(ToolValidateAgent, args, params))
				var text map[string]any
				require.NoError(t, json.Unmarshal([]byte(resultText(t, response)), &text))
				require.Equal(t, args["organization"], text["organization"])
				require.Equal(t, args["public"], text["public"])
				require.Equal(t, test.valid, text["valid"], text)
				if args["approval"] != nil {
					require.NotEmpty(t, text["refused"])
				}
				result := response["result"].(map[string]any)
				if schema == nil {
					require.NotContains(t, result, "structuredContent")
					continue
				}
				require.Equal(t, text, result["structuredContent"])
				require.NoError(t, schema.Validate(result["structuredContent"]))
			}
			failure := rawCall(t, ctx, fixture.srv, toolCall(ToolValidateAgent, map[string]any{"name": "missing", "update": true}, params))
			require.Contains(t, resultText(t, failure), "not_found")
			require.Equal(t, true, failure["result"].(map[string]any)["isError"])
		})
	}
}

func TestValidateClearsToolDefaultWithoutSaving(t *testing.T) {
	service, cluster := newServiceWithChart(t, true, toolApprovalChart{})
	router := http.NewServeMux()
	NewREST(service, nil).Register(router)
	code, result := do(t, router, http.MethodPost, Prefix+"/agents", map[string]any{"name": "sre", "modelConfig": "default-model-config", "tools": []string{"preset:read-only"}})
	require.Equal(t, http.StatusCreated, code, result)
	releases := cluster.Resource(hrGVR).Namespace("kagent")
	release, err := releases.Get(t.Context(), "sre", metav1.GetOptions{})
	require.NoError(t, err)
	require.NoError(t, unstructured.SetNestedField(release.Object, "Ask", "spec", "values", agents.ToolApprovalValuesKey))
	release, err = releases.Update(t.Context(), release, metav1.UpdateOptions{})
	require.NoError(t, err)

	proposal := map[string]any{"name": "sre", "update": true, "default": ""}
	code, result = do(t, router, http.MethodPost, Prefix+"/agents/validate", proposal)
	require.Equal(t, http.StatusOK, code, result)
	require.Equal(t, true, result["valid"], result["errors"])
	require.NotContains(t, result["manifests"].(map[string]any)["values"], agents.ToolApprovalValuesKey)
	text, isError := callTool(t, NewMCPServer(service, "test"), ToolValidateAgent, proposal)
	require.False(t, isError, text)
	var preview agents.ValidateResult
	require.NoError(t, json.Unmarshal([]byte(text), &preview))
	require.True(t, preview.Valid, preview.Errors)
	require.NotContains(t, preview.Manifests.Values, agents.ToolApprovalValuesKey)
	stored, err := releases.Get(t.Context(), "sre", metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, release.Object, stored.Object)
}

func TestValidateRequestPreservesUpdateFields(t *testing.T) {
	var request validateRequest
	require.NoError(t, json.Unmarshal([]byte(`{"name":"sre","update":true,"tags":[],"tools":["server:github"],"toolApproval":"","approval":{"settings":{"server:github":"Ask"}}}`), &request))
	require.NotNil(t, request.update)
	require.Nil(t, request.update.Egress)
	require.NotNil(t, request.update.Tags)
	require.Empty(t, *request.update.Tags)
	require.Equal(t, &agents.ToolList{{Selector: "server:github"}}, request.update.Tools)
	require.NotNil(t, request.update.ToolApproval)
	require.Empty(t, *request.update.ToolApproval)
	require.Equal(t, &agents.ApprovalChange{Settings: map[string]string{"server:github": "Ask"}}, request.approval)
}

func TestTagsArgRefusesWhatIsNotAString(t *testing.T) {
	tests := []struct {
		name    string
		args    map[string]any
		want    []string
		invalid bool
	}{
		{name: "absent", args: map[string]any{}},
		{name: "null", args: map[string]any{"tags": nil}},
		{name: "one string, comma-joined", args: map[string]any{"tags": "a, B"}, want: []string{"a", "b"}},
		{name: "list", args: map[string]any{"tags": []any{"a", "b,c"}}, want: []string{"a", "b", "c"}},
		{name: "number", args: map[string]any{"tags": 1}, invalid: true},
		{name: "object", args: map[string]any{"tags": map[string]any{"a": "b"}}, invalid: true},
		{name: "list of numbers", args: map[string]any{"tags": []any{"a", 1}}, invalid: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var req mcp.CallToolRequest
			req.Params.Arguments = tc.args
			got, err := tagsArg(req)
			if tc.invalid {
				require.ErrorIs(t, err, agents.ErrInvalid)
				return
			}
			require.NoError(t, err)
			for _, tag := range tc.want {
				assert.Contains(t, got, tag)
			}
			assert.Len(t, got, len(tc.want))
		})
	}
}

func TestUpdateAgentArgumentsKeepOrClearTags(t *testing.T) {
	tests := []struct {
		name string
		args map[string]any
		want *[]string
	}{
		{name: "absent keeps them", args: map[string]any{"name": "sre"}, want: nil},
		{name: "null keeps them", args: map[string]any{"name": "sre", "tags": nil}, want: nil},
		{name: "empty list clears them", args: map[string]any{"name": "sre", "tags": []any{}}, want: &[]string{}},
		{name: "list replaces them", args: map[string]any{"name": "sre", "tags": []any{"ops"}}, want: &[]string{"ops"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var req mcp.CallToolRequest
			req.Params.Arguments = tc.args
			var upd agents.Update
			require.NoError(t, req.BindArguments(&upd))
			assert.Equal(t, tc.want, upd.Tags)
		})
	}
}

// The initialize result advertises the Giant Swarm logo as the server's icon,
// which muster stores on the MCPServer and the developer portal shows.
func TestNewMCPServer_AdvertisesTheGiantSwarmIcon(t *testing.T) {
	initReq := []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"0"}}}`)
	raw, err := json.Marshal(NewMCPServer(nil, "test").HandleMessage(t.Context(), initReq))
	require.NoError(t, err)
	var resp struct {
		Result mcp.InitializeResult `json:"result"`
	}
	require.NoError(t, json.Unmarshal(raw, &resp), string(raw))
	assert.Equal(t, "agent-manager", resp.Result.ServerInfo.Name)
	assert.Equal(t, []mcp.Icon{brandmcpgo.GiantSwarmIcon()}, resp.Result.ServerInfo.Icons)
}

func TestToolsetMaxItemsUsesTheServerLifecycle(t *testing.T) {
	require.Zero(t, toolsetMaxItems(t.Context(), nil))
	svc, _ := newService(t)
	require.Equal(t, 128, toolsetMaxItems(t.Context(), svc))
	require.Equal(t, 128, toolsetMaxItems(nil, svc)) //nolint:staticcheck // nil is the unset WithLifecycle option.
}
