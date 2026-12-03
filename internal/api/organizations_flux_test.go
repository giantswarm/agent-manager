package api

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/giantswarm/gitops-commit/target"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/yaml"

	"github.com/giantswarm/agent-manager/internal/agents"
	"github.com/giantswarm/agent-manager/internal/kube/kubetest"
	"github.com/giantswarm/agent-manager/internal/organizations"
)

// fluxNS is the namespace of the fixtures' Flux Kustomizations
// (fromGitLabels).
const fluxNS = "flux-giantswarm"

// withKustomizationReader builds the organization tools again with reader as
// agent-manager's ServiceAccount client for Flux Kustomizations
// (organizations.Config.KustomizationReader).
func (f *orgFixture) withKustomizationReader(t *testing.T, reader dynamic.Interface) {
	t.Helper()
	f.cfg.KustomizationReader = reader
	f.orgs = organizations.New(f.provider, f.cfg, slog.New(slog.NewJSONHandler(f.logs, nil)))
	svc, _ := newService(t)
	f.srv = NewMCPServer(svc, "test", WithOrganizations(f.orgs), WithLifecycle(t.Context()))
}

// refuseKustomizations makes the API server refuse every read of a Flux
// Kustomization through dyn, as RBAC refuses an organization's members.
func refuseKustomizations(dyn *dynamicfake.FakeDynamicClient) {
	dyn.PrependReactor("get", target.KustomizationGVR.Resource, func(a k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: target.KustomizationGVR.Group, Resource: target.KustomizationGVR.Resource}, a.(k8stesting.GetAction).GetName(), errors.New("RBAC: access denied"))
	})
}

// fluxOutcome is a write's answer: the prefix and a part of its error, or,
// with no prefix, a write that goes through.
type fluxOutcome struct{ prefix, contains string }

func (o fluxOutcome) check(t *testing.T, text string, isErr bool) {
	t.Helper()
	if o.prefix == "" {
		require.False(t, isErr, text)
		return
	}
	require.True(t, isErr, text)
	assert.True(t, strings.HasPrefix(text, o.prefix), text)
	assert.Contains(t, text, o.contains)
}

// The organization tools count an existing object's Flux labels only when
// the Kustomization they name lists the object in its inventory, as the agent
// tools do (giantswarm/giantswarm#39600): forged labels, or labels that the
// inventory does not list, make it an object written live. Labels that
// cannot be confirmed refuse a live write and name the cause. Where the
// caller may not read the organization's own Kustomization, which its members
// may not, agent-manager's ServiceAccount reads it; where neither may, mode
// commit goes on as before the inventory rule. delete_organization_object of
// a model, in each mode.
func TestAnOrganizationObjectsFluxLabelsCountOnlyWhenItsKustomizationListsIt(t *testing.T) {
	labelled := func(ks string) *unstructured.Unstructured {
		claude := model("claude", true)
		claude.SetLabels(fromGitLabels(ks))
		return claude
	}
	notGit := kubetest.Kustomization(fluxNS, orgNS, labelled(orgNS))
	require.NoError(t, unstructured.SetNestedField(notGit.Object, "OCIRepository", "spec", "sourceRef", "kind"))
	serviceAccount := func(objs ...runtime.Object) func(*testing.T, *orgFixture) {
		return func(t *testing.T, f *orgFixture) {
			refuseKustomizations(f.dyn)
			f.withKustomizationReader(t, kubetest.NewDynamicClient(objs...))
		}
	}
	for _, tc := range []struct {
		name string
		// claude is the live model; more are the fixture's other objects.
		claude        *unstructured.Unstructured
		more          []runtime.Object
		setup         func(*testing.T, *orgFixture)
		apply, commit fluxOutcome
	}{
		{name: "listed by the organization's own Kustomization", claude: labelled(orgNS),
			apply: fluxOutcome{"gitops_owned:", "applied from git by the Flux Kustomization " + fluxNS + "/" + orgNS}},
		{name: "forged: the labels of another Kustomization", claude: labelled("apps"), more: []runtime.Object{kubetest.Kustomization(fluxNS, "apps")},
			commit: fluxOutcome{"conflict:", "does not list it in its inventory"}},
		{name: "missing from the inventory of the organization's own Kustomization", claude: labelled(orgNS), more: []runtime.Object{kubetest.Kustomization(fluxNS, orgNS)},
			commit: fluxOutcome{"conflict:", "does not list it in its inventory"}},
		{name: "its Kustomization is gone", claude: labelled(orgNS),
			setup: func(t *testing.T, f *orgFixture) {
				require.NoError(t, f.dyn.Tracker().Delete(target.KustomizationGVR, fluxNS, orgNS))
			},
			apply: fluxOutcome{"gitops_owned:", "which does not exist"}, commit: fluxOutcome{"conflict:", "which does not exist"}},
		{name: "applied from a source that is not git", claude: labelled(orgNS), more: []runtime.Object{notGit},
			apply: fluxOutcome{"gitops_owned:", "which is not a git source"}, commit: fluxOutcome{"invalid_request:", "which is not a git source"}},
		{name: "the caller may not read it, the ServiceAccount finds it listed", claude: labelled(orgNS),
			setup: serviceAccount(kubetest.Kustomization(fluxNS, orgNS, labelled(orgNS))),
			apply: fluxOutcome{"gitops_owned:", "applied from git"}},
		{name: "the caller may not read it, the ServiceAccount finds it unlisted", claude: labelled(orgNS),
			setup:  serviceAccount(kubetest.Kustomization(fluxNS, orgNS)),
			commit: fluxOutcome{"conflict:", "does not list it in its inventory"}},
		{name: "neither may read it", claude: labelled(orgNS),
			setup: func(t *testing.T, f *orgFixture) {
				reader := kubetest.NewDynamicClient()
				refuseKustomizations(reader)
				refuseKustomizations(f.dyn)
				f.withKustomizationReader(t, reader)
			},
			apply: fluxOutcome{"gitops_owned:", "cannot confirm"}},
		// The ServiceAccount reads the organization's own Kustomization
		// only: its inventory, which would make the labels forged, is not
		// asked.
		{name: "the caller may not read another Kustomization", claude: labelled("apps"),
			setup: serviceAccount(kubetest.Kustomization(fluxNS, "apps")),
			apply: fluxOutcome{"gitops_owned:", "cannot confirm"}},
	} {
		for _, mode := range []string{agents.ModeApply, agents.ModeCommit} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				objs := append([]runtime.Object{tc.claude.DeepCopy()}, tc.more...)
				var (
					f            *orgFixture
					pullRequests = func() int { return 0 }
				)
				want := tc.apply
				if mode == agents.ModeCommit {
					want = tc.commit
					g, fake := commitFixture(t, map[string][]byte{
						paymentsPath + "/kustomization.yaml":      []byte("resources:\n  - modelconfig-claude.yaml\n"),
						paymentsPath + "/modelconfig-claude.yaml": gitManifest(t, model("claude", true)),
					}, objs...)
					f, pullRequests = g, func() int { return len(fake.PullRequests()) }
				} else {
					f = newOrgFixture(t, objs...)
				}
				if tc.setup != nil {
					tc.setup(t, f)
				}
				text, isErr := f.call(t, ToolDeleteOrganizationObject, map[string]any{"organization": "payments", "kind": "model", "name": "claude", "mode": mode})
				want.check(t, text, isErr)
				switch {
				case want.prefix != "":
					requireNothingWritten(t, f)
					assert.Zero(t, pullRequests())
				case mode == agents.ModeCommit:
					assert.Equal(t, 1, pullRequests())
					assert.NotNil(t, f.get(t, mcGVR, orgNS, "claude"), "nothing live")
				default:
					assert.Nil(t, f.get(t, mcGVR, orgNS, "claude"), "deleted live")
				}
			})
		}
	}
}

// update_organization holds the Organization to the same rule, read as the
// caller: the installation's Kustomization applies it, and agent-manager's
// ServiceAccount does not read that one for the caller.
func TestAnOrganizationsFluxLabelsCountOnlyWhenItsKustomizationListsIt(t *testing.T) {
	file := organization("payments", nil)
	delete(file.Object, "status")
	file.SetAnnotations(map[string]string{organizations.PruneAnnotation: organizations.PruneDisabled})
	fileYAML, err := yaml.Marshal(file.Object)
	require.NoError(t, err)
	for _, tc := range []struct {
		name          string
		more          []runtime.Object
		setup         func(*testing.T, *orgFixture)
		apply, commit fluxOutcome
	}{
		{name: "listed by the installation's Kustomization",
			apply: fluxOutcome{"gitops_owned:", "Organization payments is applied from git by the Flux Kustomization " + fluxNS + "/flux"}},
		{name: "forged: its Kustomization does not list it", more: []runtime.Object{kubetest.Kustomization(fluxNS, "flux")},
			commit: fluxOutcome{"conflict:", "does not list it in its inventory"}},
		{name: "its Kustomization is gone",
			setup: func(t *testing.T, f *orgFixture) {
				require.NoError(t, f.dyn.Tracker().Delete(target.KustomizationGVR, fluxNS, "flux"))
			},
			apply: fluxOutcome{"gitops_owned:", "which does not exist"}, commit: fluxOutcome{"conflict:", "which does not exist"}},
		{name: "the caller may not read it",
			setup: func(t *testing.T, f *orgFixture) {
				refuseKustomizations(f.dyn)
				f.withKustomizationReader(t, kubetest.NewDynamicClient(kubetest.Kustomization(fluxNS, "flux")))
			},
			apply: fluxOutcome{"gitops_owned:", "cannot confirm"}},
	} {
		for _, mode := range []string{agents.ModeApply, agents.ModeCommit} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				live := organization("payments", fromGitLabels("flux"))
				live.SetAnnotations(map[string]string{organizations.PruneAnnotation: organizations.PruneDisabled})
				objs := append([]runtime.Object{live}, tc.more...)
				var (
					f            *orgFixture
					pullRequests = func() int { return 0 }
				)
				want := tc.apply
				if mode == agents.ModeCommit {
					want = tc.commit
					g, fake := commitFixture(t, map[string][]byte{
						objectsPath + "/kustomization.yaml": []byte("resources:\n  - payments.yaml\n"),
						paymentsFile:                        fileYAML,
					}, objs...)
					f, pullRequests = g, func() int { return len(fake.PullRequests()) }
				} else {
					f = newOrgFixture(t, objs...)
				}
				if tc.setup != nil {
					tc.setup(t, f)
				}
				text, isErr := f.call(t, ToolUpdateOrganization, map[string]any{"name": "payments", "displayName": "Payments", "mode": mode})
				want.check(t, text, isErr)
				switch {
				case want.prefix != "":
					requireNothingWritten(t, f)
					assert.Zero(t, pullRequests())
				case mode == agents.ModeCommit:
					assert.Equal(t, 1, pullRequests())
				default:
					assert.Equal(t, []any{"displayName"}, decode(t, text)["changed"])
				}
			})
		}
	}
}

// A credential follows its consumer's Kustomization: the credential route
// offers mode commit for a consumer that the Kustomization lists, and mode
// apply for one whose labels it does not list, whose credential the form
// then saves live.
func TestACredentialFollowsTheInventoryOfItsConsumersKustomization(t *testing.T) {
	consumer := func(ks string) *unstructured.Unstructured {
		gh := connector("gh", ghSecret, "token")
		require.NoError(t, unstructured.SetNestedField(gh.Object, "https://mcp.example.com/mcp", "spec", "url"))
		gh.SetLabels(fromGitLabels(ks))
		return gh
	}
	for name, tc := range map[string]struct {
		objs []runtime.Object
		mode string
	}{
		"listed": {[]runtime.Object{consumer("payments")}, agents.ModeCommit},
		"forged": {[]runtime.Object{consumer("apps"), kubetest.Kustomization(fluxNS, "apps")}, agents.ModeApply},
	} {
		t.Run(name, func(t *testing.T) {
			f, _ := commitFixture(t, nil, tc.objs...)
			r := newRoute(t, f)
			status, text := r.do(t, r.ctx, http.MethodGet, credentialsPath+ghSecret+"?kind=RemoteMCPServer&name=gh", nil)
			require.Equal(t, http.StatusOK, status, text)
			assert.Equal(t, tc.mode, decode(t, text)["mode"])
		})
	}

	f := newOrgFixture(t, consumer("apps"), kubetest.Kustomization(fluxNS, "apps"))
	answer, failed := f.call(t, ToolSetOrganizationConnector, map[string]any{"organization": "payments", "name": "gh"})
	require.False(t, failed, answer)
	var result organizations.ResourceResult
	require.NoError(t, json.Unmarshal([]byte(answer), &result))
	require.True(t, result.Pending, answer)
	confirmation := confirmOperation(t, f, result.CredentialOperation)
	status, answer, _ := operationHTTP(t, f, http.MethodPost, result.CredentialOperation, confirmation.Version, valuesBody(t, result, "synthetic-value"), nil)
	require.Equal(t, http.StatusOK, status, answer)
	assert.NotNil(t, f.get(t, secretGVR, orgNS, ghSecret), "the credential is saved live")
}
