package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/giantswarm/mcp-oauth/handler"
	"github.com/giantswarm/mcp-oauth/providers"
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
	amapi "github.com/giantswarm/agent-manager/internal/api"
	"github.com/giantswarm/agent-manager/internal/approvalgrants"
	"github.com/giantswarm/agent-manager/internal/chart"
	"github.com/giantswarm/agent-manager/internal/kube"
	"github.com/giantswarm/agent-manager/internal/kube/kubetest"
	"github.com/giantswarm/agent-manager/internal/skills"
)

var (
	hrGVR     = schema.GroupVersionResource{Group: "helm.toolkit.fluxcd.io", Version: "v2", Resource: "helmreleases"}
	ociGVR    = schema.GroupVersionResource{Group: "source.toolkit.fluxcd.io", Version: "v1", Resource: "ocirepositories"}
	agentGVR  = schema.GroupVersionResource{Group: "api.kagent.dev", Version: "v1alpha3", Resource: "agents"}
	serverGVR = schema.GroupVersionResource{Group: "api.kagent.dev", Version: "v1alpha3", Resource: "remotemcpservers"}
	mcGVR     = schema.GroupVersionResource{Group: "api.kagent.dev", Version: "v1alpha3", Resource: "modelconfigs"}
	egressGVR = schema.GroupVersionResource{Group: "api.kagent.dev", Version: "v1alpha3", Resource: "egresspolicies"}
	ksGVR     = schema.GroupVersionResource{Group: "kustomize.toolkit.fluxcd.io", Version: "v1", Resource: "kustomizations"}
)

const headCommit = "0123456789abcdef0123456789abcdef01234567"

type embeddedChart struct{}

// Schema is the embedded schema with the tool list the approval settings
// take.
func (embeddedChart) Schema(context.Context) chart.Schema {
	s := chart.EmbeddedSchema()
	doc := runtime.DeepCopyJSONValue(s.Document).(map[string]any)
	props := doc["properties"].(map[string]any)
	props[agents.ToolsValuesKey] = map[string]any{"type": "array", "maxItems": float64(agents.MaxToolEntries)}
	s.Document = doc
	return s
}
func (embeddedChart) Info(context.Context) chart.Info {
	return chart.Info{OCIURL: agents.DefaultChartOCIURL, Semver: agents.DefaultChartSemver, SchemaVersion: chart.EmbeddedSchemaVersion, SchemaSource: chart.SourceEmbedded}
}
func (embeddedChart) Name() string        { return "agent" }
func (embeddedChart) OCIURL() string      { return agents.DefaultChartOCIURL }
func (embeddedChart) SemverRange() string { return agents.DefaultChartSemver }

// resolver pins nothing new: the migration keeps every pin.
type resolver struct{}

func (resolver) GitHead(context.Context, string, string) (string, error) { return headCommit, nil }
func (resolver) RequireReadable(context.Context, string) error           { return nil }
func (resolver) OCIDigest(_ context.Context, ref string) (string, error) {
	return "", errors.New("unresolvable " + ref)
}

// callerIdentity is agent-manager acting with the caller's Kubernetes
// identity, as it does with OAuth: access reviews are the person's.
type callerIdentity struct{ kube.Provider }

func (callerIdentity) Identity() string { return kube.IdentityCaller }

// orgTenants is one organization namespace.
type orgTenants struct{}

func (orgTenants) Names(context.Context) ([]string, error) { return []string{orgNS}, nil }
func (orgTenants) Holds(_ context.Context, ns string) (bool, error) {
	return ns == orgNS, nil
}
func (orgTenants) Owners(context.Context) (map[string]string, error) {
	return map[string]string{orgNS: "pay"}, nil
}
func (orgTenants) PublicOwners(context.Context) (map[string]string, error) { return nil, nil }
func (orgTenants) Public(context.Context, string) (bool, error)            { return false, nil }

// tokens is the GitHub App's scoped installation token of the shared
// repositories.
type tokens struct{}

func (tokens) TokenValidFor(context.Context, time.Duration) (string, time.Time, error) {
	return "shared-token", time.Now().Add(time.Hour), nil
}
func (tokens) Repositories() []string               { return []string{"shared-skills"} }
func (tokens) Revoke(context.Context, string) error { return nil }

// renderOnUpgrade is helm-controller and kagent on a write of the release:
// the release's generation moves and Flux reports it applied, and the chart
// renders the Agent from the written values' overrides, which kagent
// prepares and reports Ready.
func renderOnUpgrade(t *testing.T, dyn *dynamicfake.FakeDynamicClient) {
	dyn.PrependReactor("update", "helmreleases", func(a k8stesting.Action) (bool, runtime.Object, error) {
		upd := a.(k8stesting.UpdateAction)
		if len(upd.(interface{ GetUpdateOptions() metav1.UpdateOptions }).GetUpdateOptions().DryRun) > 0 {
			return false, nil, nil
		}
		hr := upd.GetObject().(*unstructured.Unstructured)
		gen := hr.GetGeneration() + 1
		hr.SetGeneration(gen)
		require.NoError(t, unstructured.SetNestedSlice(hr.Object, []any{map[string]any{"type": "Ready", "status": "True", "reason": "UpgradeSucceeded", "observedGeneration": gen}}, "status", "conditions"))
		values, _, _ := unstructured.NestedMap(hr.Object, "spec", "values")
		require.NoError(t, dyn.Tracker().Update(agentGVR, renderedAgent(values, 2), orgNS))
		return false, nil, nil
	})
}

// renderedAgent is the Agent the chart renders from values, at generation,
// Ready on it.
func renderedAgent(values map[string]any, generation int64) *unstructured.Unstructured {
	extra, _ := values["extraAgentSpec"].(map[string]any)
	template := map[string]any{}
	if list, ok := extra["skills"].([]any); ok {
		template["skills"] = runtime.DeepCopyJSONValue(list)
	}
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "api.kagent.dev/v1alpha3", "kind": "Agent",
		"metadata": map[string]any{"name": "live", "namespace": orgNS, "generation": generation, "labels": map[string]any{
			"helm.toolkit.fluxcd.io/name": "live", "helm.toolkit.fluxcd.io/namespace": orgNS,
		}},
		"spec": map[string]any{"harnessRef": map[string]any{"name": "kagent"}, "template": template},
		"status": map[string]any{"observedGeneration": generation, "desiredRevision": "r1", "latestSuccessfulRevision": "r1", "conditions": []any{
			map[string]any{"type": "Accepted", "status": "True"}, map[string]any{"type": "ResolvedRefs", "status": "True"},
			map[string]any{"type": "Compatible", "status": "True"}, map[string]any{"type": "Ready", "status": "True"},
		}},
	}}
	return obj
}

// The script, as the person who runs it with their bearer token, calls the
// real REST handlers of agent-manager over TLS: get_info, the read-only
// listing, update_agent's preview and its live write in shared mode, and the
// status that reports the applied generation's preparation. The write adds
// only the shared reference to the release.
var sharedCompose = agents.ComposeConfig{ChartOCIURL: agents.DefaultChartOCIURL, ChartName: "agent", ChartSemver: agents.DefaultChartSemver,
	SharedSkillsSecretName: secret, SharedSkillsSources: []string{agents.NormalizeSkillSourceURL(repo)}}

// restInstallation is agent-manager in shared mode with one agent "live"
// of values at generation, behind its real REST handlers and an OAuth layer
// that takes the person's bearer. calls records the requests it served.
type restInstallation struct {
	srv   *httptest.Server
	dyn   *dynamicfake.FakeDynamicClient
	calls *[]string
}

func newRESTInstallation(t *testing.T, values map[string]any, generation int64, grants approvalgrants.Store) restInstallation {
	compose := sharedCompose
	hr := agents.BuildHelmRelease("live", orgNS, values, compose)
	hr.SetUID("uid-live")
	hr.SetGeneration(generation)
	require.NoError(t, unstructured.SetNestedSlice(hr.Object, []any{map[string]any{"type": "Ready", "status": "True", "observedGeneration": generation}}, "status", "conditions"))
	mc := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "api.kagent.dev/v1alpha3", "kind": "ModelConfig",
		"metadata": map[string]any{"name": "own", "namespace": orgNS},
		"spec":     map[string]any{"provider": "Anthropic", "model": "claude-sonnet-4-6"},
	}}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		hrGVR: "HelmReleaseList", ociGVR: "OCIRepositoryList", agentGVR: "AgentList", serverGVR: "RemoteMCPServerList", mcGVR: "ModelConfigList",
		egressGVR: "EgressPolicyList", ksGVR: "KustomizationList",
	}, hr, mc, renderedAgent(values, 1))
	kubetest.AnswerDryRuns(dyn)
	renderOnUpgrade(t, dyn)
	typed := kubefake.NewClientset()
	kubetest.ServeFluxAPIs(typed)
	typed.PrependReactor("create", "selfsubjectaccessreviews", func(a k8stesting.Action) (bool, runtime.Object, error) {
		review := a.(k8stesting.CreateAction).GetObject().(*authorizationv1.SelfSubjectAccessReview)
		review.Status.Allowed = true
		return true, review, nil
	})
	shared := skills.NewSharedSecret(tokens{}, typed, secret, 1, func(context.Context) ([]string, error) { return []string{orgNS}, nil }, nil)
	require.NoError(t, shared.Refresh(t.Context()))
	cfg := agents.Config{
		DefaultNamespace: "kagent", Version: "test", Tenants: orgTenants{}, Compose: compose,
		SharedSkillsSecret: shared, SharedSkillsPublic: resolver{},
	}
	if grants != nil {
		cfg.Grants = grants
	}
	svc := agents.New(callerIdentity{kube.NewServiceAccountProvider(kube.FromInterfaces(dyn, typed, typed.Discovery()))}, embeddedChart{}, nil, agents.InProcessPinner(resolver{}), cfg, nil)
	mux := http.NewServeMux()
	amapi.NewREST(svc, nil).Register(mux)
	calls := &[]string{}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The OAuth layer in front of the handlers: the bearer is the
		// person's, whose identity the handlers act as.
		if r.Header.Get("Authorization") != "Bearer person-token" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":"unauthenticated","message":"no bearer"}}`))
			return
		}
		*calls = append(*calls, r.Method+" "+r.URL.Path)
		ctx := handler.ContextWithUserInfo(r.Context(), &providers.UserInfo{ID: "dex-admin", Email: "admin@example.com", EmailVerified: true})
		mux.ServeHTTP(w, r.WithContext(ctx))
	}))
	t.Cleanup(srv.Close)
	return restInstallation{srv: srv, dyn: dyn, calls: calls}
}

func TestCommandMigratesThroughTheRESTHandlers(t *testing.T) {
	values := agents.BuildValues(agents.Spec{Name: "live", ModelConfig: "own", Toolset: []string{"preset:read-only"}, Description: "kept"}, sharedCompose)
	values["extraAgentSpec"] = withRef(false)["extraAgentSpec"]
	inst := newRESTInstallation(t, values, 1, nil)
	srv, dyn := inst.srv, inst.dyn

	var out, errOut bytes.Buffer
	require.Equal(t, 0, runWith(t.Context(), srv.Client().Transport, []string{"--url", srv.URL}, "person-token", &out, &errOut), errOut.String())
	var rep Report
	require.NoError(t, json.Unmarshal(out.Bytes(), &rep), out.String())
	require.Len(t, rep.Agents, 1)
	assert.Equal(t, StateProposed, rep.Agents[0].State, rep.Agents[0].Detail)
	live, err := dyn.Resource(hrGVR).Namespace(orgNS).Get(t.Context(), "live", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, int64(1), live.GetGeneration(), "a preview writes nothing")

	out.Reset()
	*inst.calls = nil
	require.Equal(t, 0, runWith(t.Context(), srv.Client().Transport, []string{"--url", srv.URL, "--apply"}, "person-token", &out, &errOut), errOut.String())
	rep = Report{}
	require.NoError(t, json.Unmarshal(out.Bytes(), &rep), out.String())
	require.Len(t, rep.Agents, 1)
	assert.Equal(t, StateCompleted, rep.Agents[0].State, rep.Agents[0].Detail)
	assert.Equal(t, int64(2), rep.Agents[0].Generation, "the written generation")
	patches := slices.DeleteFunc(slices.Clone(*inst.calls), func(c string) bool { return c != "PATCH /api/v1/agents/"+orgNS+"/live" })
	assert.Len(t, patches, 2, "a preview, then the write: %v", *inst.calls)
	live, err = dyn.Resource(hrGVR).Namespace(orgNS).Get(t.Context(), "live", metav1.GetOptions{})
	require.NoError(t, err)
	written, _, _ := unstructured.NestedMap(live.Object, "spec", "values")
	want := runtime.DeepCopyJSON(values)
	want["extraAgentSpec"] = withRef(true)["extraAgentSpec"]
	assert.Equal(t, want, written, "only the shared reference is added; pins and settings stay")

	errOut.Reset()
	assert.Equal(t, 1, runWith(t.Context(), srv.Client().Transport, []string{"--url", srv.URL}, "other-token", &out, &errOut))
	assert.Contains(t, errOut.String(), "unauthenticated")
}

// A live migration whose release write landed and whose grant settlement
// was interrupted leaves the grant at the earlier generation. A preview
// rerun leaves the record alone; an apply rerun settles it at the release's
// generation through the nothing-to-write save, without writing the release.
func TestCommandSettlesGrantsOfAnInterruptedMigration(t *testing.T) {
	values := agents.BuildValues(agents.Spec{Name: "live", ModelConfig: "own"}, sharedCompose)
	values["tools"] = []any{"server:github", map[string]any{"tool:x_github_merge_pull_request": "Allow"}}
	values["extraAgentSpec"] = withRef(true)["extraAgentSpec"]
	grants := approvalgrants.NewMemoryStore()
	agent := approvalgrants.Agent{UID: "uid-live", Namespace: orgNS, Name: "live"}
	grants.Put(agent, approvalgrants.Grant{Entry: "tool:x_github_merge_pull_request", Server: "github", ConnectorNamespace: "muster", ConnectorUID: "uid-github", GrantedBy: "dana@example.com", Generation: 1})
	inst := newRESTInstallation(t, values, 2, grants)
	before, err := grants.Get(t.Context(), agent)
	require.NoError(t, err)

	var out, errOut bytes.Buffer
	require.Equal(t, 0, runWith(t.Context(), inst.srv.Client().Transport, []string{"--url", inst.srv.URL}, "person-token", &out, &errOut), errOut.String())
	after, err := grants.Get(t.Context(), agent)
	require.NoError(t, err)
	assert.Equal(t, before, after, "a preview leaves the grants alone")

	inst.dyn.ClearActions()
	out.Reset()
	require.Equal(t, 0, runWith(t.Context(), inst.srv.Client().Transport, []string{"--url", inst.srv.URL, "--apply"}, "person-token", &out, &errOut), errOut.String())
	after, err = grants.Get(t.Context(), agent)
	require.NoError(t, err)
	require.Len(t, after.Grants, 1)
	assert.Equal(t, int64(2), after.Grants[0].Generation, "the grant holds for the release again: %s", out.String())
	for _, act := range inst.dyn.Actions() {
		if upd, ok := act.(k8stesting.UpdateAction); ok && act.GetResource().Resource == "helmreleases" {
			assert.NotEmpty(t, upd.(interface{ GetUpdateOptions() metav1.UpdateOptions }).GetUpdateOptions().DryRun, "the release is not written")
		}
	}
}
