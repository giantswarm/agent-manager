package agents

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

// With the organizations' Flux namespace configured
// (Config.OrganizationsFluxNamespace), agent-manager's ServiceAccount reads an
// organization's own Kustomization for a caller who may not only where the
// release's namespace label names that namespace. A release whose labels name
// the organization's Kustomization in another namespace is the caller's
// refused read, which the ServiceAccount does not repeat: update_agent and
// create_agent in mode commit answer forbidden, and mode apply refuses the
// live write it cannot confirm. A release whose namespace label is missing or
// empty carries no Flux labels: mode commit refuses it, mode apply writes it
// live, and a new agent goes to the content path. Without the configured
// namespace the name label alone decides, as before: the ServiceAccount
// reads the Kustomization in the namespace the label names, is refused there,
// as its right covers the Flux namespace only, and mode commit takes the
// content path without the inventory check.
func TestTheServiceAccountReadsAnOrganizationsKustomizationOnlyInTheFluxNamespace(t *testing.T) {
	const dir = orgContent + "/agent-manager"
	for _, tc := range []struct {
		name string
		// fluxNamespace is Config.OrganizationsFluxNamespace, labels the
		// release's Flux labels.
		fluxNamespace string
		labels        map[string]string
		// saReads: the ServiceAccount reads Kustomizations.
		saReads bool
		// commitErr, createErr and applyErr are the answers of update_agent
		// and create_agent in mode commit and of update_agent in mode apply;
		// nil: the write goes through (the content path in mode commit).
		commitErr, createErr, applyErr error
	}{
		{"the labels name another namespace", "flux-giantswarm", map[string]string{KustomizationNameLabel: orgNS, KustomizationNamespaceLabel: "flux-system"}, false, ErrForbidden, ErrForbidden, ErrGitOpsOwned},
		{"the labels name no namespace", "flux-giantswarm", map[string]string{KustomizationNameLabel: orgNS}, false, ErrConflict, nil, nil},
		{"the namespace label is empty", "flux-giantswarm", map[string]string{KustomizationNameLabel: orgNS, KustomizationNamespaceLabel: ""}, false, ErrConflict, nil, nil},
		{"no Flux namespace configured: the name label alone decides", "", map[string]string{KustomizationNameLabel: orgNS, KustomizationNamespaceLabel: "flux-system"}, true, nil, nil, ErrGitOpsOwned},
	} {
		t.Run(tc.name, func(t *testing.T) {
			own := ownKustomization(orgContent, "GitRepository", "mc-config", fluxInventory(releaseID(orgNS, "first")))
			f, fake, ctx := editorFixture(t, own, nil, []schema.GroupVersionResource{gitRepoGVR})
			f.svc.cfg.OrganizationsFluxNamespace = tc.fluxNamespace
			sa, ok := f.svc.cfg.KustomizationReader.(*dynamicfake.FakeDynamicClient)
			require.True(t, ok)
			sa.PrependReactor("get", ksGVR.Resource, func(a k8stesting.Action) (bool, runtime.Object, error) {
				if a.GetNamespace() == "flux-giantswarm" {
					return false, nil, nil
				}
				return true, nil, apierrors.NewForbidden(ksGVR.GroupResource(), "", errors.New("agent-manager's ServiceAccount may read Kustomizations in the Flux namespace only"))
			})
			hr, err := f.dyn.Resource(hrGVR).Namespace(orgNS).Get(ctx, "first", metav1.GetOptions{})
			require.NoError(t, err)
			hr.SetLabels(tc.labels)
			_, err = f.dyn.Resource(hrGVR).Namespace(orgNS).Update(ctx, hr, metav1.UpdateOptions{})
			require.NoError(t, err)
			// requireReads checks the ServiceAccount's reads of what, then
			// clears them.
			requireReads := func(what string) {
				t.Helper()
				kustomizations, _ := fluxGets(sa)
				if tc.saReads {
					assert.NotZero(t, kustomizations, "%s: the ServiceAccount reads the Kustomization the name label names", what)
				} else {
					assert.Zero(t, kustomizations, "%s: the ServiceAccount reads nothing", what)
				}
				sa.ClearActions()
			}
			answer := func(err, want error, what string) {
				t.Helper()
				if want == nil {
					require.NoError(t, err, what)
					return
				}
				require.ErrorIs(t, err, want, what)
			}
			sa.ClearActions()

			updated, err := f.svc.Update(ctx, Update{Location: In(orgNS), Name: "first", Description: str("in git"), WriteOptions: WriteOptions{Mode: ModeCommit, DryRun: true}})
			answer(err, tc.commitErr, "update_agent in mode commit")
			if tc.commitErr == nil {
				assert.Equal(t, dir, updated.Commit.Directory, "the content path, without the inventory check")
			}
			if errors.Is(tc.commitErr, ErrForbidden) {
				assert.Contains(t, err.Error(), "get Kustomization flux-system/"+orgNS, "the caller's refused read is the answer")
			}
			requireReads("update_agent in mode commit")

			created, err := f.svc.Create(ctx, Spec{Location: In(orgNS), Name: "second", ModelConfig: "own", Toolset: []string{"preset:read-only"}, WriteOptions: WriteOptions{Mode: ModeCommit, DryRun: true}})
			answer(err, tc.createErr, "create_agent in mode commit")
			if tc.createErr == nil {
				assert.Equal(t, dir, created.Commit.Directory)
			}
			requireReads("create_agent in mode commit")

			_, err = f.svc.Update(ctx, Update{Location: In(orgNS), Name: "first", Description: str("live")})
			answer(err, tc.applyErr, "update_agent in mode apply")
			if tc.applyErr != nil {
				assert.Contains(t, err.Error(), "cannot confirm")
			}
			requireReads("update_agent in mode apply")
			assert.Empty(t, fake.PullRequests())
		})
	}
}
