package agents

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

// A new agent of an organization namespace, which agent-platform-operator
// creates without Flux labels, goes to the directory of the organization's
// own Kustomization of the Flux namespace, the one whose spec.targetNamespace
// names the namespace, found by agent-manager's ServiceAccount, which lists
// Kustomizations there only. A Kustomization that applies another directory
// than the content path, and a second one that applies into the namespace,
// are conflicts; without the Flux namespace the content path stays the
// answer and the ServiceAccount lists nothing.
func TestANewAgentGoesWhereTheOrganizationsKustomizationAppliesIntoItsNamespace(t *testing.T) {
	source := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "source.toolkit.fluxcd.io/v1", "kind": "GitRepository",
		"metadata": map[string]any{"name": "mc-config", "namespace": "flux-giantswarm"},
		"spec":     map[string]any{"url": "https://github.com/giantswarm/mc-config", "ref": map[string]any{"branch": "main"}},
	}}
	ns := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": orgNS}}}
	into := func(name, path string) *unstructured.Unstructured {
		ks := ownKustomization(path, "GitRepository", "mc-config", fluxInventory())
		ks.SetName(name)
		ks.Object["spec"].(map[string]any)["targetNamespace"] = orgNS
		return ks
	}
	for _, tc := range []struct {
		name          string
		fluxNamespace string
		more          []*unstructured.Unstructured
		path          string
		want          error
		lists         bool
	}{
		{name: "the organization's Kustomization applies the content path", fluxNamespace: "flux-giantswarm", path: orgContent, lists: true},
		{name: "it applies another directory", fluxNamespace: "flux-giantswarm", path: "tenants/pay", want: ErrConflict, lists: true},
		{name: "a second Kustomization applies into the namespace", fluxNamespace: "flux-giantswarm", path: orgContent, more: []*unstructured.Unstructured{into("second", orgContent)}, want: ErrConflict, lists: true},
		{name: "no Flux namespace configured", path: orgContent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			objs := []runtime.Object{source, ns, into(orgNS, tc.path)}
			for _, ks := range tc.more {
				objs = append(objs, ks)
			}
			f, fake, ctx := organizationFixture(t)
			fake.AddBranch(orgRepo, "main", map[string][]byte{orgContent + "/kustomization.yaml": []byte("resources: []\n")})
			mustCreate(t, f, ociGVR, ociRepository(orgNS, DefaultChartSemver))
			sa := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
				ksGVR: "KustomizationList", gitRepoGVR: "GitRepositoryList", namespaceGVR: "NamespaceList",
			}, objs...)
			f.svc.cfg.KustomizationReader = sa
			f.svc.cfg.OrganizationsFluxNamespace = tc.fluxNamespace

			created, err := f.svc.Create(ctx, Spec{Location: In(orgNS), Name: "second", ModelConfig: "own", Toolset: []string{"preset:read-only"}, WriteOptions: WriteOptions{Mode: ModeCommit, DryRun: true}})
			if tc.want != nil {
				require.ErrorIs(t, err, tc.want)
			} else {
				require.NoError(t, err)
				assert.Equal(t, orgContent+"/agent-manager", created.Commit.Directory)
			}
			var lists []string
			for _, action := range sa.Actions() {
				if action.GetVerb() == "list" && action.GetResource() == ksGVR {
					lists = append(lists, action.GetNamespace())
				}
			}
			if tc.lists {
				assert.Equal(t, []string{"flux-giantswarm"}, lists, "the ServiceAccount lists Kustomizations in the Flux namespace only")
			} else {
				assert.Empty(t, lists)
			}
		})
	}
}
