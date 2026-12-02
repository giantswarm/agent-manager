package agents

import (
	"context"
	"errors"
	"testing"

	"github.com/giantswarm/gitops-commit/commit"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stesting "k8s.io/client-go/testing"

	"github.com/giantswarm/agent-manager/internal/kube/kubetest"
)

// listedAgentFixture is the approval fixture whose release alert-review the
// Kustomization flux-system/agents lists (giantswarm/fleet, main, ./agents),
// with its file there. giantswarm/elsewhere carries the files of
// alert-review and of the live release verifier under other/, a target that
// a caller could name.
func listedAgentFixture(t *testing.T) (*approvalFixture, *commit.Fake) {
	t.Helper()
	a := newApprovalFixture(t, nil)
	fake := fromGit(t, a.fixture, true)
	hr, err := a.dyn.Resource(hrGVR).Namespace("kagent").Get(t.Context(), "alert-review", metav1.GetOptions{})
	require.NoError(t, err)
	hr.SetLabels(map[string]string{KustomizationNameLabel: "agents", KustomizationNamespaceLabel: "flux-system"})
	_, err = a.dyn.Resource(hrGVR).Namespace("kagent").Update(t.Context(), hr, metav1.UpdateOptions{})
	require.NoError(t, err)
	listIn(t, a.fixture, "flux-system", "agents", releaseID("kagent", "alert-review"))
	verifier, err := a.dyn.Resource(hrGVR).Namespace("kagent").Get(t.Context(), "verifier", metav1.GetOptions{})
	require.NoError(t, err)
	file := []byte(ToYAML(BuildHelmRelease("alert-review", "kagent", mustValues(hr), a.svc.cfg.Compose)))
	fake.AddBranch(fleetRepo, "main", map[string][]byte{
		"agents/kustomization.yaml":               []byte("resources:\n  - agent-manager\n"),
		"agents/agent-manager/kustomization.yaml": []byte("resources:\n  - alert-review.yaml\n"),
		"agents/agent-manager/alert-review.yaml":  file,
	})
	fake.AddBranch(elsewhereRepo, "main", map[string][]byte{
		"other/agent-manager/kustomization.yaml": []byte("resources:\n  - alert-review.yaml\n  - verifier.yaml\n"),
		"other/agent-manager/alert-review.yaml":  file,
		"other/agent-manager/verifier.yaml":      []byte(ToYAML(BuildHelmRelease("verifier", "kagent", mustValues(verifier), a.svc.cfg.Compose))),
	})
	return a, fake
}

// A target that the caller names (repository, branch, path) is taken in mode
// commit only where agent-manager finds no target of its own. Where a
// Kustomization lists the agent, every write tool refuses another target
// with a conflict that names the found one, and opens no pull request there,
// also where git carries the release's file; the found target named again is
// taken, with its Kustomization. A release that no Kustomization lists takes
// the caller's target, as before.
func TestACallerNamedTargetIsTakenOnlyWhereAgentManagerFindsNone(t *testing.T) {
	for _, tc := range []struct {
		tool  string
		write func(ctx context.Context, svc *Service, w WriteOptions) (*CommitResult, error)
	}{
		{"create_agent", func(ctx context.Context, svc *Service, w WriteOptions) (*CommitResult, error) {
			res, err := svc.Create(ctx, Spec{Name: "fresh", ModelConfig: "default-model-config", Tools: ToolList{{Selector: "server:github"}}, WriteOptions: w})
			if err != nil {
				return nil, err
			}
			return res.Commit, nil
		}},
		{"update_agent", func(ctx context.Context, svc *Service, w WriteOptions) (*CommitResult, error) {
			res, err := svc.UpdateAs(ctx, "update_agent", Update{Name: "alert-review", DisplayName: str("Alert review"), WriteOptions: w})
			if err != nil {
				return nil, err
			}
			return res.Commit, nil
		}},
		{"update_agent_access", func(ctx context.Context, svc *Service, w WriteOptions) (*CommitResult, error) {
			res, err := svc.UpdateAs(ctx, "update_agent_access", Update{Name: "alert-review", Tools: &ToolList{{Selector: "server:github"}}, WriteOptions: w})
			if err != nil {
				return nil, err
			}
			return res.Commit, nil
		}},
		{"set_agent_approval", func(ctx context.Context, svc *Service, w WriteOptions) (*CommitResult, error) {
			res, err := svc.SetApproval(ctx, SetApproval{Name: "alert-review", Settings: map[string]string{"server:github": "Ask"}, WriteOptions: w})
			if err != nil {
				return nil, err
			}
			return res.Commit, nil
		}},
		{"delete_agent", func(ctx context.Context, svc *Service, w WriteOptions) (*CommitResult, error) {
			res, err := svc.Delete(ctx, In(""), "alert-review", false, w)
			if err != nil {
				return nil, err
			}
			return res.Commit, nil
		}},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			a, fake := listedAgentFixture(t)
			ctx := dana(t)

			_, err := tc.write(ctx, a.svc, WriteOptions{Mode: ModeCommit, Repository: elsewhereRepo.String(), Branch: "main", Path: "other"})
			require.ErrorIs(t, err, ErrConflict)
			assert.Contains(t, err.Error(), `agent-manager finds the commit target of this write itself: repository giantswarm/fleet, branch main, path "agents", which the Flux Kustomization flux-system/agents applies`)
			assert.Contains(t, err.Error(), `yours (repository giantswarm/elsewhere, branch main, path "other") is another`)
			assert.Empty(t, fake.PullRequests(), "no pull request where the caller's target leads")

			found, err := tc.write(ctx, a.svc, WriteOptions{Mode: ModeCommit, DryRun: true, Repository: fleetRepo.String(), Branch: "main", Path: "agents"})
			require.NoError(t, err)
			assert.Equal(t, fleetRepo.String(), found.Repository)
			assert.Equal(t, "agents/agent-manager", found.Directory)
			assert.Equal(t, "flux-system/agents", found.Kustomization, "the found target, named again, is taken with its Kustomization")
		})
	}

	t.Run("a release that no Kustomization lists", func(t *testing.T) {
		a, _ := listedAgentFixture(t)
		res, err := a.svc.UpdateAs(dana(t), "update_agent", Update{Name: "verifier", Description: str("Checks the answers"), WriteOptions: WriteOptions{Mode: ModeCommit, DryRun: true, Repository: elsewhereRepo.String(), Branch: "main", Path: "other"}})
		require.NoError(t, err)
		assert.Equal(t, elsewhereRepo.String(), res.Commit.Repository, "the caller's target, where agent-manager finds none")
		assert.Equal(t, "update", filesByPath(res.Commit)["other/agent-manager/verifier.yaml"].Action)
		assert.Empty(t, res.Commit.Kustomization)
	})
}

// A release that a Kustomization lists and applies from a source that is no
// GitRepository (an OCIRepository here) has no file in a GitHub repository
// that Flux applies: mode commit refuses it, also with a target that the
// caller names, and names that source; mode apply refuses it as well, since
// Flux would undo a live write.
func TestAReleaseFromANonGitSourceIsRefusedNamingTheSource(t *testing.T) {
	f, fake, ctx := gitOpsFixture(t, true)
	mustCreate(t, f, ksGVR, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kustomize.toolkit.fluxcd.io/v1", "kind": "Kustomization",
		"metadata": map[string]any{"name": "apps", "namespace": "flux-system"},
		"spec":     map[string]any{"path": "./", "prune": true, "sourceRef": map[string]any{"kind": "OCIRepository", "name": "apps"}},
		"status":   fluxInventory(releaseID("kagent", "packaged")),
	}})
	values := map[string]any{"agent": map[string]any{"name": "packaged"}, "modelConfig": map[string]any{"name": "default-model-config"}, ToolsetValuesKey: []any{"preset:read-only"}}
	mustCreate(t, f, hrGVR, helmRelease("kagent", "packaged", values, true, map[string]any{KustomizationNameLabel: "apps", KustomizationNamespaceLabel: "flux-system"}))
	const source = "HelmRelease kagent/packaged is applied by the Flux Kustomization flux-system/apps from the OCIRepository flux-system/apps, which is not a git source"

	for _, w := range []WriteOptions{
		{Mode: ModeCommit},
		{Mode: ModeCommit, Repository: fleetRepo.String(), Branch: "main", Path: "agents"},
	} {
		_, err := f.svc.Update(ctx, Update{Name: "packaged", Description: str("in git"), WriteOptions: w})
		require.ErrorIs(t, err, ErrInvalid, "target named: %v", w.Repository != "")
		assert.Contains(t, err.Error(), source+": Flux applies it from there, so a file in a GitHub repository would not be applied")
	}
	assert.Empty(t, fake.PullRequests())

	_, err := f.svc.Update(ctx, Update{Name: "packaged", Description: str("live")})
	require.ErrorIs(t, err, ErrGitOpsOwned)
	assert.Contains(t, err.Error(), source+": a live write would be undone on the next reconciliation")
}

// An organization's members may not read the organization's own
// Kustomization. agent-manager's ServiceAccount reads it for them, and its
// inventory decides as it does for a caller who reads it: a release that it
// does not list (its labels forged) is refused in mode commit, no pull
// request opens in the content path, and mode apply writes it live; a listed
// release goes to the content path in mode commit and is refused in mode
// apply; labels it cannot confirm (no inventory yet) are refused in both. A
// ServiceAccount that may not read the Kustomization either keeps the answer
// of before: the content path in mode commit, unconfirmed, and the refusal of
// a live write.
func TestAnOrganizationsOwnKustomizationIsReadWithAgentManagersServiceAccount(t *testing.T) {
	const dir = orgContent + "/agent-manager"
	for _, tc := range []struct {
		name string
		// status is the Kustomization's status; nil: no inventory yet.
		status map[string]any
		// saRefused: agent-manager's ServiceAccount may not read it either.
		saRefused bool
		// commitErr and commitRefusal are mode commit's answer, nil when it
		// goes to the content path.
		commitErr     error
		commitRefusal string
		// applyErr and applyRefusal are mode apply's, nil when it writes live.
		applyErr     error
		applyRefusal string
	}{
		{"it lists the release", fluxInventory(releaseID(orgNS, "first")), false, nil, "", ErrGitOpsOwned, "is applied from git by Flux Kustomization \"" + orgNS + "\": a live write would be undone on the next reconciliation. Use mode commit to change it with a pull request in giantswarm/mc-config, directory " + dir + " on main"},
		{"it does not list the release, whose labels are forged", fluxInventory(releaseID(orgNS, "other")), false, ErrConflict, "does not list it in its inventory): use mode apply", nil, ""},
		{"it has recorded no inventory", nil, false, ErrConflict, "has recorded no inventory", ErrGitOpsOwned, "has recorded no inventory"},
		{"the ServiceAccount may not read it either", fluxInventory(releaseID(orgNS, "other")), true, nil, "", ErrGitOpsOwned, "cannot confirm"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, fake, ctx := organizationFixture(t)
			values := map[string]any{"agent": map[string]any{"name": "first"}, "modelConfig": map[string]any{"name": "own"}, ToolsetValuesKey: []any{"preset:read-only"}}
			fake.AddBranch(orgRepo, "main", map[string][]byte{
				orgContent + "/kustomization.yaml": []byte("resources:\n  - agent-manager\n"),
				dir + "/kustomization.yaml":        []byte("resources:\n  - first.yaml\n"),
				dir + "/first.yaml":                []byte(ToYAML(BuildHelmRelease("first", orgNS, values, f.svc.cfg.Compose))),
			})
			mustCreate(t, f, ociGVR, ociRepository(orgNS, "2.x"))
			mustCreate(t, f, hrGVR, helmRelease(orgNS, "first", values, true, map[string]any{KustomizationNameLabel: orgNS, KustomizationNamespaceLabel: "flux-giantswarm"}))
			refuse(f, "get", ksGVR)
			own := &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "kustomize.toolkit.fluxcd.io/v1", "kind": "Kustomization",
				"metadata": map[string]any{"name": orgNS, "namespace": "flux-giantswarm"},
				"spec":     map[string]any{"path": "./" + orgContent, "prune": true, "sourceRef": map[string]any{"kind": "GitRepository", "name": "mc-config"}},
			}}
			if tc.status != nil {
				own.Object["status"] = tc.status
			}
			sa := kubetest.NewDynamicClient(own)
			// The ServiceAccount reads Kustomizations, and no GitRepository.
			refused := []schema.GroupVersionResource{gitRepoGVR}
			if tc.saRefused {
				refused = append(refused, ksGVR)
			}
			for _, gvr := range refused {
				sa.PrependReactor("get", gvr.Resource, func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewForbidden(gvr.GroupResource(), "", errors.New("agent-manager's ServiceAccount has no such right"))
				})
			}
			f.svc.cfg.KustomizationReader = sa

			res, err := f.svc.Update(ctx, Update{Location: In(orgNS), Name: "first", Description: str("in git"), WriteOptions: WriteOptions{Mode: ModeCommit}})
			if tc.commitErr != nil {
				require.ErrorIs(t, err, tc.commitErr)
				assert.Contains(t, err.Error(), tc.commitRefusal)
				_, err = f.svc.Delete(ctx, In(orgNS), "first", false, WriteOptions{Mode: ModeCommit})
				require.ErrorIs(t, err, tc.commitErr)
				assert.Empty(t, fake.PullRequests(), "no pull request in the content path")
			} else {
				require.NoError(t, err)
				assert.Equal(t, orgRepo.String(), res.Commit.Repository)
				assert.Equal(t, dir, res.Commit.Directory, "the content path")
				assert.Empty(t, res.Commit.Kustomization)
				require.Len(t, fake.PullRequests(), 1)
			}

			_, err = f.svc.Update(ctx, Update{Location: In(orgNS), Name: "first", Description: str("live")})
			hr, getErr := f.dyn.Resource(hrGVR).Namespace(orgNS).Get(ctx, "first", metav1.GetOptions{})
			require.NoError(t, getErr)
			description, _, _ := unstructured.NestedString(hr.Object, "spec", "values", "agent", "description")
			if tc.applyErr != nil {
				require.ErrorIs(t, err, tc.applyErr)
				assert.Contains(t, err.Error(), tc.applyRefusal)
				assert.Empty(t, description, "nothing is written live")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "live", description)
		})
	}
}
