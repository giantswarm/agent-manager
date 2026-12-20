package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"testing"
	"time"

	gitforge "github.com/giantswarm/gitops-commit/forge"
	"github.com/giantswarm/gitops-commit/forge/forgetest"
	"github.com/giantswarm/gitops-commit/provenance"
	"github.com/giantswarm/mcp-oauth/handler"
	"github.com/giantswarm/mcp-oauth/providers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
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
func (resolver) RequireReadableFresh(context.Context, string) error      { return nil }

// privateRepos is the anonymous reader: every repository is private, which
// the shared credential is for (a public one gets no credential).
type privateRepos struct{ resolver }

func (privateRepos) RequireReadable(context.Context, string) error { return skills.ErrNotReadable }
func (privateRepos) RequirePublicSource(context.Context, string, string, string) error {
	return skills.ErrNotReadable
}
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
	typed *kubefake.Clientset
	calls *[]string
	// beforePatch, where set, runs before each update_agent request is
	// served, told whether it is a dry run.
	beforePatch func(dryRun bool)
}

// noSecretWrites fails for any write of a Secret the typed client served.
func noSecretWrites(t *testing.T, typed *kubefake.Clientset) {
	t.Helper()
	for _, act := range typed.Actions() {
		if act.GetResource().Resource == "secrets" && act.GetVerb() != "get" && act.GetVerb() != "list" && act.GetVerb() != "watch" {
			t.Errorf("unexpected %s of a Secret", act.GetVerb())
		}
	}
}

const orgsContent = "organizations/pay"

var orgsRepo = gitforge.Repository{Owner: "giantswarm", Name: "organizations"}

func newRESTInstallation(t *testing.T, values map[string]any, generation int64, grants approvalgrants.Store) *restInstallation {
	return newRESTInstallationIn(t, values, generation, grants, nil)
}

// newRESTInstallationIn is newRESTInstallation; with a forge, the release
// carries the labels of the organization's Flux Kustomization, which the
// caller may not read (so Flux may apply it: mode commit), and its file is
// in the organization's content path of the forge, which the caller's
// GitHub grant reaches.
func newRESTInstallationIn(t *testing.T, values map[string]any, generation int64, grants approvalgrants.Store, forge *forgetest.Remote) *restInstallation {
	compose := sharedCompose
	hr := agents.BuildHelmRelease("live", orgNS, values, compose)
	if forge != nil {
		hr.SetLabels(map[string]string{agents.KustomizationNameLabel: orgNS, agents.KustomizationNamespaceLabel: "flux-giantswarm"})
		forge.AddBranch(orgsRepo, "main", map[string][]byte{
			orgsContent + "/kustomization.yaml":               []byte("resources:\n- agent-manager\n"),
			orgsContent + "/agent-manager/kustomization.yaml": []byte("resources:\n- live.yaml\n"),
			orgsContent + "/agent-manager/live.yaml":          []byte(agents.ToYAML(hr)),
		})
	}
	hr.SetUID("uid-live")
	hr.SetGeneration(generation)
	require.NoError(t, unstructured.SetNestedSlice(hr.Object, []any{map[string]any{"type": "Ready", "status": "True", "observedGeneration": generation}}, "status", "conditions"))
	mc := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "api.kagent.dev/v1alpha3", "kind": "ModelConfig",
		"metadata": map[string]any{"name": "own", "namespace": orgNS},
		"spec":     map[string]any{"provider": "Anthropic", "model": "claude-sonnet-4-6"},
	}}
	// The release's chart source, the configured chart as Flux resolved it:
	// private skill sources are validated against that chart only.
	chartSource := agents.BuildOCIRepository(orgNS, compose)
	require.NoError(t, unstructured.SetNestedField(chartSource.Object, chart.EmbeddedSchemaVersion+"@sha256:0000", "status", "artifact", "revision"))
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		hrGVR: "HelmReleaseList", ociGVR: "OCIRepositoryList", agentGVR: "AgentList", serverGVR: "RemoteMCPServerList", mcGVR: "ModelConfigList",
		egressGVR: "EgressPolicyList", ksGVR: "KustomizationList",
	}, hr, mc, chartSource, renderedAgent(values, 1))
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
		SharedSkillsSecret: shared, SharedSkillsPublic: privateRepos{},
	}
	if grants != nil {
		cfg.Grants = grants
	}
	if forge != nil {
		dyn.PrependReactor("get", "kustomizations", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(ksGVR.GroupResource(), orgNS, errors.New("the caller may not read the organization's Kustomization"))
		})
		cfg.GitHub = func(token string) (agents.GitHubRemote, error) {
			if token != "ghu_person" {
				return nil, errors.New("not the caller's grant")
			}
			return forge, nil
		}
		cfg.GitHubUser = func(context.Context) (*agents.GitHubUserAccessToken, error) {
			return &agents.GitHubUserAccessToken{Login: "admin", Token: "ghu_person", App: "agent-manager"}, nil // #nosec G101 -- fixture grant
		}
		cfg.OrganizationContent = func(_ context.Context, ns string) (agents.OrganizationNamespace, bool, error) {
			return agents.OrganizationNamespace{Content: provenance.Location{Repository: orgsRepo, Branch: "main", Directory: orgsContent}}, ns == orgNS, nil
		}
	}
	svc := agents.New(callerIdentity{kube.NewServiceAccountProvider(kube.FromInterfaces(dyn, typed, typed.Discovery()))}, embeddedChart{}, nil, agents.InProcessPinner(resolver{}), cfg, nil)
	mux := http.NewServeMux()
	amapi.NewREST(svc, nil).Register(mux)
	calls := &[]string{}
	inst := &restInstallation{dyn: dyn, typed: typed, calls: calls}
	inst.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The OAuth layer in front of the handlers: the bearer is the
		// person's, whose identity the handlers act as.
		if r.Header.Get("Authorization") != "Bearer person-token" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":"unauthenticated","message":"no bearer"}}`))
			return
		}
		*calls = append(*calls, r.Method+" "+r.URL.Path)
		if r.Method == http.MethodPatch && inst.beforePatch != nil {
			body, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			var upd struct {
				DryRun bool `json:"dryRun"`
			}
			require.NoError(t, json.Unmarshal(body, &upd))
			r.Body = io.NopCloser(bytes.NewReader(body))
			inst.beforePatch(upd.DryRun)
		}
		ctx := handler.ContextWithUserInfo(r.Context(), &providers.UserInfo{ID: "dex-admin", Email: "admin@example.com", EmailVerified: true})
		mux.ServeHTTP(w, r.WithContext(ctx))
	}))
	t.Cleanup(inst.srv.Close)
	return inst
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

	// get_agent_status judges the release: a stall of an earlier generation
	// does not fail the applied one; a stall of the applied one does.
	for _, tc := range []struct {
		stalledAt int64
		code      int
		state     string
	}{{1, 0, StateCompleted}, {2, 1, StateFailed}} {
		require.NoError(t, unstructured.SetNestedSlice(live.Object, []any{
			map[string]any{"type": "Ready", "status": "True", "reason": "UpgradeSucceeded", "observedGeneration": int64(2)},
			map[string]any{"type": "Stalled", "status": "True", "reason": "RetriesExceeded", "message": "retries exhausted", "observedGeneration": tc.stalledAt},
		}, "status", "conditions"))
		require.NoError(t, dyn.Tracker().Update(hrGVR, live, orgNS))
		out.Reset()
		errOut.Reset()
		assert.Equal(t, tc.code, runWith(t.Context(), srv.Client().Transport, []string{"--url", srv.URL}, "person-token", &out, &errOut), errOut.String())
		rep = Report{}
		require.NoError(t, json.Unmarshal(out.Bytes(), &rep), out.String())
		require.Len(t, rep.Agents, 1)
		assert.Equal(t, tc.state, rep.Agents[0].State, "stalled at generation %d: %s", tc.stalledAt, rep.Agents[0].Detail)
	}

	errOut.Reset()
	assert.Equal(t, 1, runWith(t.Context(), srv.Client().Transport, []string{"--url", srv.URL}, "other-token", &out, &errOut))
	assert.Contains(t, errOut.String(), "unauthenticated")
}

// A Git-owned agent is migrated through the REST handlers in mode commit,
// as the caller's GitHub grant. A pull request of the agent opened between
// the preview and the write is not written to: the REST write refuses it
// (newPullRequest), its head stays as the person left it, and the agent is
// reported pending-review. Without one, the write opens the migration's pull
// request and nothing is written live.
func TestCommandMigratesAGitOwnedAgentThroughTheRESTHandlers(t *testing.T) {
	for _, openedMeanwhile := range []bool{true, false} {
		t.Run(map[bool]string{true: "pull request opened after the preview", false: "no pull request"}[openedMeanwhile], func(t *testing.T) {
			values := agents.BuildValues(agents.Spec{Name: "live", ModelConfig: "own", Toolset: []string{"preset:read-only"}}, sharedCompose)
			values["extraAgentSpec"] = withRef(false)["extraAgentSpec"]
			forge := forgetest.NewRemote()
			inst := newRESTInstallationIn(t, values, 1, nil, forge)
			var personHead string
			patches := 0
			inst.beforePatch = func(dryRun bool) {
				patches++
				if dryRun || !openedMeanwhile {
					return
				}
				// A person opens a pull request of the agent after the
				// preview read the base.
				ctx := t.Context()
				personHead = agents.Head(agents.CommitDirectory + "/update-" + orgNS + "-live")
				require.NoError(t, forge.CreateBranch(ctx, orgsRepo, personHead, "main"))
				require.NoError(t, forge.Commit(ctx, orgsRepo, personHead, "a person's change", map[string][]byte{orgsContent + "/agent-manager/live.yaml": []byte("# person\n")}))
				_, err := forge.OpenPullRequest(ctx, orgsRepo, personHead, "main", "a person's change", "")
				require.NoError(t, err)
			}

			var out, errOut bytes.Buffer
			runWith(t.Context(), inst.srv.Client().Transport, []string{"--url", inst.srv.URL, "--apply"}, "person-token", &out, &errOut)
			var rep Report
			require.NoError(t, json.Unmarshal(out.Bytes(), &rep), out.String()+errOut.String())
			require.Len(t, rep.Agents, 1)
			got := rep.Agents[0]
			assert.Equal(t, agents.ModeCommit, got.Mode)
			if openedMeanwhile {
				assert.Equal(t, StateConflict, got.State, "the REST write refuses the open pull request: %s", got.Detail)
				assert.Contains(t, got.Detail, "is open")
			} else {
				assert.Equal(t, StatePendingReview, got.State, got.Detail)
			}
			assert.Equal(t, 2, patches, "a preview, then the write")
			live, err := inst.dyn.Resource(hrGVR).Namespace(orgNS).Get(t.Context(), "live", metav1.GetOptions{})
			require.NoError(t, err)
			assert.Equal(t, int64(1), live.GetGeneration(), "nothing is written live")
			require.Len(t, forge.PullRequests(), 1)
			if openedMeanwhile {
				assert.Equal(t, personHead, forge.PullRequests()[0].Head, "the person's pull request is the only one")
				assert.Equal(t, "# person\n", string(forge.Files(orgsRepo, personHead)[orgsContent+"/agent-manager/live.yaml"]), "its head is not written to")
				return
			}
			migration := forge.PullRequests()[0]
			assert.Equal(t, migration.URL, got.PullRequest)
			assert.Contains(t, string(forge.Files(orgsRepo, migration.Head)[orgsContent+"/agent-manager/live.yaml"]), secret, "the migration's pull request adds the reference")

			// Reruns while the migration's pull request is in review, a
			// preview and an apply, report it pending-review with its link and
			// leave its branch as it is.
			head := forge.Files(orgsRepo, migration.Head)
			for _, args := range [][]string{{"--url", inst.srv.URL}, {"--url", inst.srv.URL, "--apply"}} {
				var out, errOut bytes.Buffer
				assert.Equal(t, 0, runWith(t.Context(), inst.srv.Client().Transport, args, "person-token", &out, &errOut), errOut.String())
				var rep Report
				require.NoError(t, json.Unmarshal(out.Bytes(), &rep), out.String()+errOut.String())
				require.Len(t, rep.Agents, 1)
				assert.Equal(t, StatePendingReview, rep.Agents[0].State, "%v: %s", args, rep.Agents[0].Detail)
				assert.Equal(t, migration.URL, rep.Agents[0].PullRequest, "%v", args)
				require.Len(t, forge.PullRequests(), 1, "no second pull request")
				assert.Equal(t, head, forge.Files(orgsRepo, migration.Head), "the migration's branch is not written to")
			}
		})
	}
}

// interruptedSettlement is the production grants store (ConfigMaps) whose
// first settlement after a migration's live write fails: the write landed,
// the grants did not follow.
type interruptedSettlement struct {
	approvalgrants.Store
	failed bool
}

func (s *interruptedSettlement) Replace(ctx context.Context, r approvalgrants.Record) error {
	if !s.failed && r.MigrationFrom == 0 && len(r.Grants) > 0 {
		s.failed = true
		return errors.New("grants store unavailable")
	}
	return s.Store.Replace(ctx, r)
}

// configMapGrants is a ConfigMap grants store and a reader that opens a
// fresh store over the same ConfigMaps, as agent-manager does after a
// restart.
func configMapGrants() (*interruptedSettlement, func() approvalgrants.Store) {
	client := kubefake.NewClientset()
	// The fake keeps no resourceVersion; the API server always does.
	version := 0
	client.PrependReactor("*", "configmaps", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if a, ok := action.(k8stesting.CreateAction); ok && (action.GetVerb() == "create" || action.GetVerb() == "update") {
			version++
			a.GetObject().(*corev1.ConfigMap).ResourceVersion = strconv.Itoa(version)
		}
		return false, nil, nil
	})
	cms := client.CoreV1().ConfigMaps("agent-platform")
	return &interruptedSettlement{Store: approvalgrants.NewConfigMapStore(cms)}, func() approvalgrants.Store { return approvalgrants.NewConfigMapStore(cms) }
}

// A live migration whose release write landed and whose grant settlement
// was interrupted leaves the grant at the earlier generation. A preview
// rerun leaves the record alone; an apply rerun settles it at the release's
// generation through the nothing-to-write save, without writing the release
// or republishing the credential. After an unrelated change of the release
// since, the grant stays stale.
func TestCommandSettlesGrantsOfAnInterruptedMigration(t *testing.T) {
	for _, unrelated := range []bool{false, true} {
		t.Run(map[bool]string{false: "rerun", true: "unrelated change before the rerun"}[unrelated], func(t *testing.T) {
			values := agents.BuildValues(agents.Spec{Name: "live", ModelConfig: "own"}, sharedCompose)
			values["tools"] = []any{"server:github", map[string]any{"tool:x_github_merge_pull_request": "Allow"}}
			values["extraAgentSpec"] = withRef(false)["extraAgentSpec"]
			grants, restarted := configMapGrants()
			agent := approvalgrants.Agent{UID: "uid-live", Namespace: orgNS, Name: "live"}
			seed, err := grants.Get(t.Context(), agent)
			require.NoError(t, err)
			seed.Grants = []approvalgrants.Grant{{Entry: "tool:x_github_merge_pull_request", Server: "github", ConnectorNamespace: "muster", ConnectorUID: "uid-github", GrantedBy: "dana@example.com", Generation: 1}}
			require.NoError(t, grants.Store.Replace(t.Context(), seed))
			inst := newRESTInstallation(t, values, 1, grants)
			run := func(args ...string) (int, string) {
				var out, errOut bytes.Buffer
				code := runWith(t.Context(), inst.srv.Client().Transport, append([]string{"--url", inst.srv.URL}, args...), "person-token", &out, &errOut)
				return code, out.String() + errOut.String()
			}

			code, out := run("--apply")
			require.Equal(t, 1, code, "the interrupted settlement is reported failed: %s", out)
			live, err := inst.dyn.Resource(hrGVR).Namespace(orgNS).Get(t.Context(), "live", metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, int64(2), live.GetGeneration(), "the release write landed")
			interrupted, err := restarted().Get(t.Context(), agent)
			require.NoError(t, err)
			require.Equal(t, int64(1), interrupted.Grants[0].Generation)
			require.Equal(t, int64(1), interrupted.MigrationFrom, "the migration was recorded before its write, in the ConfigMap")
			require.NotEmpty(t, interrupted.MigrationValues, "with the digest of the values it writes")
			wantGen := int64(2)
			if unrelated {
				live.SetAnnotations(map[string]string{"edited": "out-of-band"})
				_, err = inst.dyn.Resource(hrGVR).Namespace(orgNS).Update(t.Context(), live, metav1.UpdateOptions{})
				require.NoError(t, err)
				wantGen = 1
			}

			code, out = run()
			require.Equal(t, 0, code, out)
			after, err := restarted().Get(t.Context(), agent)
			require.NoError(t, err)
			assert.Equal(t, interrupted, after, "a preview leaves the grants alone")

			inst.dyn.ClearActions()
			inst.typed.ClearActions()
			_, out = run("--apply")
			after, err = restarted().Get(t.Context(), agent)
			require.NoError(t, err)
			require.Len(t, after.Grants, 1)
			assert.Equal(t, wantGen, after.Grants[0].Generation, out)
			if !unrelated {
				assert.Zero(t, after.MigrationFrom, "the settlement clears the persisted marker")
				assert.Empty(t, after.MigrationValues)
			}
			for _, act := range inst.dyn.Actions() {
				if upd, ok := act.(k8stesting.UpdateAction); ok && act.GetResource().Resource == "helmreleases" {
					assert.NotEmpty(t, upd.(interface{ GetUpdateOptions() metav1.UpdateOptions }).GetUpdateOptions().DryRun, "the release is not written")
				}
			}
			noSecretWrites(t, inst.typed)
		})
	}
}
