package agents

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/giantswarm/agent-manager/internal/kube/kubetest"
)

// failedKustomization is a Kustomization namespace/name whose last apply
// failed.
func failedKustomization(namespace, name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kustomize.toolkit.fluxcd.io/v1", "kind": "Kustomization",
		"metadata": map[string]any{"name": name, "namespace": namespace},
		"spec":     map[string]any{"path": "./agents", "sourceRef": map[string]any{"kind": "GitRepository", "name": "fleet"}},
		"status": map[string]any{
			"lastAppliedRevision":   "main@sha1:aaa",
			"lastAttemptedRevision": "main@sha1:bbb",
			"conditions": []any{map[string]any{
				"type": "Ready", "status": "False", "reason": "ReconciliationFailed", "message": "HelmRelease/other dry-run failed",
			}},
		},
	}}
}

// get_agent_status reports the Flux Kustomization that applies a release from
// git, so a change merged to git that Flux fails to apply reads as failed
// rather than waiting. An organization's own Kustomization, which its members
// may not read, is read by agent-manager's ServiceAccount and gives no
// message, which may concern every object it applies. The release's own
// generation is reported.
func TestStatusReportsTheReleasesKustomization(t *testing.T) {
	t.Run("read as the caller", func(t *testing.T) {
		f, _, ctx := gitOpsFixture(t, true)
		ks, err := f.dyn.Resource(ksGVR).Namespace("flux-system").Get(ctx, "agents", metav1.GetOptions{})
		require.NoError(t, err)
		failed := failedKustomization("flux-system", "agents")
		require.NoError(t, unstructured.SetNestedField(ks.Object, failed.Object["status"].(map[string]any)["conditions"], "status", "conditions"))
		require.NoError(t, unstructured.SetNestedField(ks.Object, "main@sha1:aaa", "status", "lastAppliedRevision"))
		_, err = f.dyn.Resource(ksGVR).Namespace("flux-system").Update(ctx, ks, metav1.UpdateOptions{})
		require.NoError(t, err)

		st, err := f.svc.Status(ctx, In(""), "gitops")
		require.NoError(t, err)
		require.NotNil(t, st.HelmRelease)
		got := st.HelmRelease.Kustomization
		require.NotNil(t, got)
		assert.Equal(t, KustomizationStatus{Name: "agents", Namespace: "flux-system", Ready: boolPtr(false), Reason: "ReconciliationFailed", Message: "HelmRelease/other dry-run failed", LastAppliedRevision: "main@sha1:aaa"}, *got)
	})

	t.Run("an organization's own, read by the ServiceAccount", func(t *testing.T) {
		f, remote, ctx := organizationFixture(t)
		mustCreate(t, f, ociGVR, ociRepository(orgNS, DefaultChartSemver))
		seedSharedAgent(t, f, remote, ModeCommit, migrationValues(f))
		f.svc.cfg.KustomizationReader = kubetest.NewDynamicClient(failedKustomization("flux-giantswarm", orgNS))

		st, err := f.svc.Status(ctx, In(orgNS), "existing")
		require.NoError(t, err)
		require.NotNil(t, st.HelmRelease)
		got := st.HelmRelease.Kustomization
		require.NotNil(t, got)
		assert.Equal(t, KustomizationStatus{Name: orgNS, Namespace: "flux-giantswarm", Ready: boolPtr(false), Reason: "ReconciliationFailed", LastAppliedRevision: "main@sha1:aaa", LastAttemptedRevision: "main@sha1:bbb"}, *got)
	})

	t.Run("no labels", func(t *testing.T) {
		f, remote, ctx := organizationFixture(t)
		mustCreate(t, f, ociGVR, ociRepository(orgNS, DefaultChartSemver))
		seedSharedAgent(t, f, remote, ModeApply, migrationValues(f))
		hr, err := f.dyn.Resource(hrGVR).Namespace(orgNS).Get(ctx, "existing", metav1.GetOptions{})
		require.NoError(t, err)
		hr.SetGeneration(9)
		hr.SetUID("uid-existing")
		updated, err := f.dyn.Resource(hrGVR).Namespace(orgNS).Update(ctx, hr, metav1.UpdateOptions{})
		require.NoError(t, err)
		st, err := f.svc.Status(ctx, In(orgNS), "existing")
		require.NoError(t, err)
		require.NotNil(t, st.HelmRelease)
		assert.Nil(t, st.HelmRelease.Kustomization)
		assert.Equal(t, int64(9), st.HelmRelease.Generation, "the release's own generation, which a Ready condition may lag")
		require.NotEmpty(t, st.HelmRelease.ETag)
		agent, err := f.svc.Get(ctx, In(orgNS), "existing")
		require.NoError(t, err)
		assert.Equal(t, agent.ETag, st.HelmRelease.ETag, "the etag get_agent reports")
		assert.Equal(t, releaseETag(updated), st.HelmRelease.ETag)
	})
}
