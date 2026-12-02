package agents

import (
	"context"
	"testing"

	"github.com/giantswarm/gitops-commit/commit"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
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

var elsewhereRepo = commit.Repository{Owner: "giantswarm", Name: "elsewhere"}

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

// An agent's Flux labels count, as applied from git and as its commit target,
// only when the Kustomization they name lists the release in its inventory.
// A release whose labels name another Kustomization (forged), or whose
// Kustomization does not list it, is written live in mode apply, and mode
// commit opens no pull request where the labels lead, even where git carries
// the release's file. Labels that cannot be confirmed, because the
// Kustomization is gone, still refuse the live write: Flux may still apply
// the release.
func TestAnAgentItsKustomizationDoesNotListIsWrittenLive(t *testing.T) {
	for _, tc := range []struct {
		name string
		// kustomization is the Kustomization of flux-system the labels name.
		kustomization string
		live          bool
		// refusal is what mode commit's conflict says.
		refusal string
	}{
		{"forged labels name another Kustomization", "other", true, "use mode apply"},
		{"its Kustomization does not list it", "agents", true, "use mode apply"},
		{"its Kustomization is gone", "gone", false, "repository, branch and path"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, fake, ctx := gitOpsFixture(t, true)
			withOtherKustomization(t, f)
			values := map[string]any{"agent": map[string]any{"name": "unlisted"}, "modelConfig": map[string]any{"name": "default-model-config"}, ToolsetValuesKey: []any{"preset:read-only"}}
			mustCreate(t, f, hrGVR, helmRelease("kagent", "unlisted", values, true, map[string]any{KustomizationNameLabel: tc.kustomization, KustomizationNamespaceLabel: "flux-system"}))
			file := []byte(ToYAML(BuildHelmRelease("unlisted", "kagent", values, f.svc.cfg.Compose)))
			require.NoError(t, fake.Commit(ctx, fleetRepo, "main", "unlisted", map[string][]byte{"agents/agent-manager/unlisted.yaml": file}))
			fake.AddBranch(elsewhereRepo, "main", map[string][]byte{
				"other/agent-manager/kustomization.yaml": []byte("resources:\n  - unlisted.yaml\n"),
				"other/agent-manager/unlisted.yaml":      file,
			})

			_, err := f.svc.Update(ctx, Update{Name: "unlisted", Description: str("in git"), WriteOptions: WriteOptions{Mode: ModeCommit}})
			require.ErrorIs(t, err, ErrConflict)
			assert.Contains(t, err.Error(), tc.refusal)
			assert.Empty(t, fake.PullRequests(), "no pull request where the labels lead")

			_, err = f.svc.Update(ctx, Update{Name: "unlisted", Description: str("live")})
			hr, getErr := f.dyn.Resource(hrGVR).Namespace("kagent").Get(ctx, "unlisted", metav1.GetOptions{})
			require.NoError(t, getErr)
			description, _, _ := unstructured.NestedString(hr.Object, "spec", "values", "agent", "description")
			if !tc.live {
				require.ErrorIs(t, err, ErrGitOpsOwned)
				assert.Contains(t, err.Error(), "mode commit")
				assert.Empty(t, description, "nothing is written live")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "live", description)
		})
	}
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
