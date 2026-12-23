package agents

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/giantswarm/gitops-commit/forge"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

// releaseID, sourceID and namespaceID are the inventory ids Flux records for
// what a Kustomization applied (namespace_name_group_kind): an agent's
// HelmRelease, a namespace's agent chart source, and a Namespace.
func releaseID(ns, name string) string {
	return ns + "_" + name + "_helm.toolkit.fluxcd.io_HelmRelease"
}

func sourceID(ns string) string {
	return ns + "_agent_source.toolkit.fluxcd.io_OCIRepository"
}

func namespaceID(ns string) string {
	return "_" + ns + "__Namespace"
}

// fluxInventory is a Kustomization's status that records ids as applied.
func fluxInventory(ids ...string) map[string]any {
	entries := make([]any, 0, len(ids))
	for _, id := range ids {
		entries = append(entries, map[string]any{"id": id, "v": "v1"})
	}
	return map[string]any{"inventory": map[string]any{"entries": entries}}
}

// listIn adds ids to the inventory of the Kustomization namespace/name.
func listIn(t *testing.T, f *fixture, namespace, name string, ids ...string) {
	t.Helper()
	ks, err := f.dyn.Resource(ksGVR).Namespace(namespace).Get(context.Background(), name, metav1.GetOptions{})
	require.NoError(t, err)
	entries, _, _ := unstructured.NestedSlice(ks.Object, "status", "inventory", "entries")
	for _, id := range ids {
		entries = append(entries, map[string]any{"id": id, "v": "v1"})
	}
	require.NoError(t, unstructured.SetNestedSlice(ks.Object, entries, "status", "inventory", "entries"))
	_, err = f.dyn.Resource(ksGVR).Namespace(namespace).Update(context.Background(), ks, metav1.UpdateOptions{})
	require.NoError(t, err)
}

var elsewhereRepo = forge.Repository{Owner: "giantswarm", Name: "elsewhere"}

// withOtherKustomization adds to gitOpsFixture the Kustomization
// flux-system/other, which builds ./other of giantswarm/elsewhere on main and
// lists none of the namespace's agent objects in its inventory.
func withOtherKustomization(t *testing.T, f *fixture) {
	t.Helper()
	mustCreate(t, f, ksGVR, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kustomize.toolkit.fluxcd.io/v1", "kind": "Kustomization",
		"metadata": map[string]any{"name": "other", "namespace": "flux-system"},
		"spec":     map[string]any{"path": "./other", "prune": true, "sourceRef": map[string]any{"kind": "GitRepository", "name": "elsewhere"}},
		"status":   fluxInventory(releaseID("payments", "billing")),
	}})
	mustCreate(t, f, gitRepoGVR, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "source.toolkit.fluxcd.io/v1", "kind": "GitRepository",
		"metadata": map[string]any{"name": "elsewhere", "namespace": "flux-system"},
		"spec":     map[string]any{"url": "https://github.com/giantswarm/elsewhere", "ref": map[string]any{"branch": "main"}},
	}})
}

// requireOwnership checks that list_agents (its summary), get_agent and
// get_agent_status report the ownership of the agent name at loc as managed:
// gitOpsOwned for gitops alone, and gitOpsUnconfirmed for unconfirmed alone.
func requireOwnership(t *testing.T, ctx context.Context, svc *Service, loc Location, name, managed string) {
	t.Helper()
	gitOps, unconfirmed := managed == ManagedGitOps, managed == ManagedUnconfirmed
	list, err := svc.List(ctx, loc, nil)
	require.NoError(t, err)
	i := slices.IndexFunc(list, func(a Agent) bool { return a.Name == name })
	require.GreaterOrEqual(t, i, 0, "list_agents lists %s", name)
	listed := list[i].Summary()
	assert.Equal(t, managed, listed.Managed, "list_agents")
	assert.Equal(t, unconfirmed, listed.GitOpsUnconfirmed != "", "list_agents: %s", listed.GitOpsUnconfirmed)

	got, err := svc.Get(ctx, loc, name)
	require.NoError(t, err)
	assert.Equal(t, managed, got.Managed, "get_agent")
	require.NotNil(t, got.HelmRelease)
	assert.Equal(t, gitOps, got.HelmRelease.GitOpsOwned, "get_agent")
	assert.Equal(t, unconfirmed, got.HelmRelease.GitOpsUnconfirmed != "", "get_agent: %s", got.HelmRelease.GitOpsUnconfirmed)

	status, err := svc.Status(ctx, loc, name)
	require.NoError(t, err)
	require.NotNil(t, status.HelmRelease)
	assert.Equal(t, gitOps, status.HelmRelease.GitOpsOwned, "get_agent_status")
	assert.Equal(t, unconfirmed, status.HelmRelease.GitOpsUnconfirmed != "", "get_agent_status: %s", status.HelmRelease.GitOpsUnconfirmed)
}

// An agent's Flux labels count, as applied from git and as its commit target,
// only when the Kustomization they name lists the release in its inventory
// and applies to the cluster Flux runs on. A release whose labels name
// another Kustomization (forged), whose Kustomization does not list it, or
// whose Kustomization lists it but applies to another cluster
// (spec.kubeConfig, through a Secret or a ConfigMap), is written live in mode
// apply, and mode commit opens no pull request where the labels lead, even
// where git carries the release's file. Labels that cannot be confirmed,
// because the Kustomization is gone or the caller may not read it, still
// refuse the live write and delete: Flux may still apply the release.
// list_agents, get_agent and get_agent_status report the release as the
// writes treat it: live as helmrelease, the others as unconfirmed, none as
// gitops.
func TestAnAgentItsKustomizationDoesNotListIsWrittenLive(t *testing.T) {
	for _, tc := range []struct {
		name string
		// kustomization is the Kustomization of flux-system the labels name;
		// refused: the caller may not read it.
		kustomization string
		// kubeConfig, where set, is the spec.kubeConfig of the Kustomization
		// agents, which then lists the release: it applies the release to
		// another cluster.
		kubeConfig map[string]any
		refused    bool
		live       bool
		// commitErr and refusal are what mode commit answers.
		commitErr error
		refusal   string
	}{
		{"forged labels name another Kustomization", "other", nil, false, true, ErrConflict, "use mode apply"},
		{"its Kustomization does not list it", "agents", nil, false, true, ErrConflict, "use mode apply"},
		{"its Kustomization is gone", "gone", nil, false, false, ErrConflict, "repository, branch and path"},
		{"the caller may not read its Kustomization", "agents", nil, true, false, ErrForbidden, "get Kustomization flux-system/agents"},
		{"its Kustomization lists it and applies to another cluster through a Secret", "agents", map[string]any{"secretRef": map[string]any{"name": "wc1-kubeconfig", "key": "value"}}, false, true, ErrConflict, "applies to another cluster"},
		{"its Kustomization lists it and applies to another cluster through a ConfigMap", "agents", map[string]any{"configMapRef": map[string]any{"name": "wc1-kubeconfig"}}, false, true, ErrConflict, "applies to another cluster"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, fake, ctx := gitOpsFixture(t, true)
			withOtherKustomization(t, f)
			values := map[string]any{"agent": map[string]any{"name": "unlisted"}, "modelConfig": map[string]any{"name": "default-model-config"}, ToolsetValuesKey: []any{"preset:read-only"}}
			mustCreate(t, f, hrGVR, helmRelease("kagent", "unlisted", values, true, map[string]any{KustomizationNameLabel: tc.kustomization, KustomizationNamespaceLabel: "flux-system"}))
			if tc.kubeConfig != nil {
				listIn(t, f, "flux-system", "agents", releaseID("kagent", "unlisted"))
				ks, err := f.dyn.Resource(ksGVR).Namespace("flux-system").Get(ctx, "agents", metav1.GetOptions{})
				require.NoError(t, err)
				require.NoError(t, unstructured.SetNestedMap(ks.Object, tc.kubeConfig, "spec", "kubeConfig"))
				_, err = f.dyn.Resource(ksGVR).Namespace("flux-system").Update(ctx, ks, metav1.UpdateOptions{})
				require.NoError(t, err)
			}
			file := []byte(ToYAML(BuildHelmRelease("unlisted", "kagent", values, f.svc.cfg.Compose)))
			require.NoError(t, fake.Commit(ctx, fleetRepo, "main", "unlisted", map[string][]byte{"agents/agent-manager/unlisted.yaml": file}))
			fake.AddBranch(elsewhereRepo, "main", map[string][]byte{
				"other/agent-manager/kustomization.yaml": []byte("resources:\n  - unlisted.yaml\n"),
				"other/agent-manager/unlisted.yaml":      file,
			})
			if tc.refused {
				refuse(f, "get", ksGVR)
			}
			managed := ManagedUnconfirmed
			if tc.live {
				managed = ManagedHelmRelease
			}
			requireOwnership(t, ctx, f.svc, In(""), "unlisted", managed)

			commitMode := WriteOptions{Mode: ModeCommit}
			_, err := f.svc.Update(ctx, Update{Name: "unlisted", Description: str("in git"), WriteOptions: commitMode})
			require.ErrorIs(t, err, tc.commitErr)
			assert.Contains(t, err.Error(), tc.refusal)
			_, err = f.svc.Delete(ctx, In(""), "unlisted", false, "", commitMode)
			require.ErrorIs(t, err, tc.commitErr)
			assert.Empty(t, fake.PullRequests(), "no pull request where the labels lead")

			_, updateErr := f.svc.Update(ctx, Update{Name: "unlisted", Description: str("live")})
			hr, getErr := f.dyn.Resource(hrGVR).Namespace("kagent").Get(ctx, "unlisted", metav1.GetOptions{})
			require.NoError(t, getErr)
			description, _, _ := unstructured.NestedString(hr.Object, "spec", "values", "agent", "description")
			_, deleteErr := f.svc.Delete(ctx, In(""), "unlisted", false, "", WriteOptions{})
			_, getErr = f.dyn.Resource(hrGVR).Namespace("kagent").Get(ctx, "unlisted", metav1.GetOptions{})
			if !tc.live {
				require.ErrorIs(t, updateErr, ErrGitOpsOwned)
				assert.Contains(t, updateErr.Error(), "mode commit")
				assert.Empty(t, description, "nothing is written live")
				require.ErrorIs(t, deleteErr, ErrGitOpsOwned)
				require.NoError(t, getErr, "nothing is deleted live")
				return
			}
			require.NoError(t, updateErr)
			assert.Equal(t, "live", description)
			require.NoError(t, deleteErr)
			require.True(t, apierrors.IsNotFound(getErr), "the release is deleted live: %v", getErr)
		})
	}
}

// The resolver reads a Kustomization's GitRepository only once the
// Kustomization's inventory listed the release: a read of it that fails,
// refused or not, leaves the release GitOps-owned in list_agents, get_agent
// and get_agent_status, and mode apply refuses it.
func TestAListedReleaseWhoseSourceCannotBeReadStaysGitOpsOwned(t *testing.T) {
	for name, failure := range map[string]error{
		"refused":   apierrors.NewForbidden(gitRepoGVR.GroupResource(), "fleet", errors.New("platform-user may not read GitRepositories")),
		"timed out": errors.New("dial tcp 10.0.0.1:443: i/o timeout"),
	} {
		t.Run(name, func(t *testing.T) {
			f, _, ctx := gitOpsFixture(t, true)
			f.dyn.PrependReactor("get", gitRepoGVR.Resource, func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, failure
			})
			requireOwnership(t, ctx, f.svc, In(""), "gitops", ManagedGitOps)
			_, err := f.svc.Update(ctx, Update{Name: "gitops", Description: str("live")})
			require.ErrorIs(t, err, ErrGitOpsOwned)
		})
	}
}

// fluxGets counts the GETs of Kustomizations and of GitRepositories that
// client received since its actions were cleared.
func fluxGets(client *dynamicfake.FakeDynamicClient) (kustomizations, gitRepositories int) {
	for _, action := range client.Actions() {
		if action.GetVerb() != "get" {
			continue
		}
		switch action.GetResource() {
		case ksGVR:
			kustomizations++
		case gitRepoGVR:
			gitRepositories++
		}
	}
	return kustomizations, gitRepositories
}

// One request reads each Flux Kustomization, and its GitRepository, at most
// once, however many agents it reports: list_agents of three releases that
// one Kustomization lists and one whose forged labels name another, and a
// write in mode commit with its answer. An organization's member, whose read
// of the organization's own Kustomization is refused, is refused once, and
// agent-manager's ServiceAccount reads it once for every release.
func TestARequestReadsEachKustomizationOnce(t *testing.T) {
	t.Run("a caller who reads the Kustomizations", func(t *testing.T) {
		f, _, ctx := gitOpsFixture(t, true)
		withOtherKustomization(t, f)
		for _, name := range []string{"second", "third"} {
			mustCreate(t, f, hrGVR, helmRelease("kagent", name, map[string]any{"agent": map[string]any{"name": name}}, true, map[string]any{KustomizationNameLabel: "agents", KustomizationNamespaceLabel: "flux-system"}))
			listIn(t, f, "flux-system", "agents", releaseID("kagent", name))
		}
		mustCreate(t, f, hrGVR, helmRelease("kagent", "forged", map[string]any{"agent": map[string]any{"name": "forged"}}, true, map[string]any{KustomizationNameLabel: "other", KustomizationNamespaceLabel: "flux-system"}))

		f.dyn.ClearActions()
		list, err := f.svc.List(ctx, In(""), nil)
		require.NoError(t, err)
		managed := map[string]string{}
		for _, a := range list {
			managed[a.Name] = a.Managed
		}
		assert.Equal(t, map[string]string{"verifier": ManagedHelmRelease, "gitops": ManagedGitOps, "second": ManagedGitOps, "third": ManagedGitOps, "forged": ManagedHelmRelease}, managed)
		kustomizations, gitRepositories := fluxGets(f.dyn)
		assert.Equal(t, 2, kustomizations, "flux-system/agents and flux-system/other, once each")
		assert.Equal(t, 1, gitRepositories, "the GitRepository of flux-system/agents, the only Kustomization that lists a release")

		f.dyn.ClearActions()
		_, err = f.svc.Update(ctx, Update{Name: "gitops", Description: str("x"), WriteOptions: WriteOptions{Mode: ModeCommit, DryRun: true}})
		require.NoError(t, err)
		kustomizations, gitRepositories = fluxGets(f.dyn)
		assert.Equal(t, 1, kustomizations, "the write and its answer share one read")
		assert.Equal(t, 1, gitRepositories)
	})

	t.Run("an organization's member", func(t *testing.T) {
		own := ownKustomization(orgContent, "GitRepository", "mc-config", fluxInventory(releaseID(orgNS, "first"), releaseID(orgNS, "second")))
		f, _, ctx := editorFixture(t, own, nil, []schema.GroupVersionResource{gitRepoGVR})
		mustCreate(t, f, hrGVR, helmRelease(orgNS, "second", map[string]any{"agent": map[string]any{"name": "second"}}, true, map[string]any{KustomizationNameLabel: orgNS, KustomizationNamespaceLabel: "flux-giantswarm"}))
		sa, ok := f.svc.cfg.KustomizationReader.(*dynamicfake.FakeDynamicClient)
		require.True(t, ok)

		f.dyn.ClearActions()
		sa.ClearActions()
		list, err := f.svc.List(ctx, In(orgNS), nil)
		require.NoError(t, err)
		require.Len(t, list, 2)
		for _, a := range list {
			assert.Equal(t, ManagedGitOps, a.Managed, a.Name)
		}
		refused, _ := fluxGets(f.dyn)
		assert.Equal(t, 1, refused, "the caller's refused read, once")
		kustomizations, gitRepositories := fluxGets(sa)
		assert.Equal(t, 1, kustomizations, "agent-manager's ServiceAccount reads the organization's Kustomization once")
		assert.Equal(t, 1, gitRepositories, "and is refused its GitRepository once")
	})
}

// A read of the Flux objects that fails on the way, a timeout and not an
// answer of the API server, is a failure of the backend, not an invalid
// request: the caller calls again.
func TestAFailedFluxReadIsNoInvalidRequest(t *testing.T) {
	f, fake, ctx := gitOpsFixture(t, true)
	f.dyn.PrependReactor("get", "kustomizations", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("dial tcp 10.0.0.1:443: i/o timeout")
	})
	_, err := f.svc.Update(ctx, Update{Name: "gitops", Description: str("x"), WriteOptions: WriteOptions{Mode: ModeCommit}})
	require.ErrorContains(t, err, "i/o timeout")
	assert.False(t, isDomainError(err), "%v", err)
	assert.Empty(t, fake.PullRequests())
}

// A new agent's commit target comes only from Flux objects that a
// Kustomization lists: the namespace's chart source whose labels are forged
// leads nowhere, and the agent goes where the Kustomization that lists the
// namespace's release builds. A Namespace gives the directory of the
// Kustomization that lists it, and none while that Kustomization does not.
func TestANewAgentGoesWhereAListedFluxObjectLeads(t *testing.T) {
	f, _, ctx := gitOpsFixture(t, true)
	withOtherKustomization(t, f)
	src, err := f.dyn.Resource(ociGVR).Namespace("kagent").Get(ctx, "agent", metav1.GetOptions{})
	require.NoError(t, err)
	src.SetLabels(map[string]string{KustomizationNameLabel: "other", KustomizationNamespaceLabel: "flux-system"})
	_, err = f.dyn.Resource(ociGVR).Namespace("kagent").Update(ctx, src, metav1.UpdateOptions{})
	require.NoError(t, err)
	spec := Spec{Name: "sre", ModelConfig: "default-model-config", Toolset: []string{"preset:read-only"}, WriteOptions: WriteOptions{Mode: ModeCommit, DryRun: true}}

	dry, err := f.svc.Create(ctx, spec)
	require.NoError(t, err)
	assert.Equal(t, fleetRepo.String(), dry.Commit.Repository, "the Kustomization that lists the release, not the chart source's forged one")
	assert.Equal(t, "agents/agent-manager", dry.Commit.Directory)
	assert.Equal(t, "flux-system/agents", dry.Commit.Kustomization)

	mustCreate(t, f, mcGVR, modelConfig("tenant", "default-model-config", "Anthropic", "m"))
	mustCreate(t, f, ksGVR, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kustomize.toolkit.fluxcd.io/v1", "kind": "Kustomization",
		"metadata": map[string]any{"name": "tenants", "namespace": "flux-system"},
		"spec":     map[string]any{"path": "./tenants", "prune": true, "sourceRef": map[string]any{"kind": "GitRepository", "name": "fleet"}},
		"status":   fluxInventory(),
	}})
	mustCreate(t, f, namespaceGVR, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Namespace",
		"metadata": map[string]any{"name": "tenant", "labels": map[string]any{KustomizationNameLabel: "tenants", KustomizationNamespaceLabel: "flux-system"}},
	}})
	spec.Namespace = "tenant"
	_, err = f.svc.Create(ctx, spec)
	require.ErrorIs(t, err, ErrInvalid, "the Kustomization the Namespace's labels name does not list it")
	assert.Contains(t, err.Error(), "repository, branch and path")

	listIn(t, f, "flux-system", "tenants", namespaceID("tenant"))
	dry, err = f.svc.Create(ctx, spec)
	require.NoError(t, err)
	assert.Equal(t, fleetRepo.String(), dry.Commit.Repository)
	assert.Equal(t, "tenants/agent-manager", dry.Commit.Directory)
	assert.Equal(t, "flux-system/tenants", dry.Commit.Kustomization)
}
