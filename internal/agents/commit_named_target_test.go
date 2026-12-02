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

	t.Run("a Kustomization the caller may not read", func(t *testing.T) {
		a, fake := listedAgentFixture(t)
		refuse(a.fixture, "get", ksGVR)
		_, err := a.svc.UpdateAs(dana(t), "update_agent", Update{Name: "alert-review", Description: str("Reviews"), WriteOptions: WriteOptions{Mode: ModeCommit, Repository: elsewhereRepo.String(), Branch: "main", Path: "other"}})
		require.ErrorIs(t, err, ErrForbidden, "a read that failed is no proof that no target exists")
		assert.Contains(t, err.Error(), "get Kustomization flux-system/agents")
		assert.Empty(t, fake.PullRequests())
	})
}

// A release that a Kustomization lists and applies from a source that is no
// GitRepository (an OCIRepository here) has no file in a GitHub repository
// that Flux applies: mode commit refuses it, also with a target that the
// caller names, and names that source; mode apply refuses it as well, since
// Flux would undo a live write. A new agent of a namespace whose objects come
// from such a source takes the caller's target.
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

	// A new agent is not what the Kustomization applies: where the
	// namespace's chart source comes from that source, agent-manager finds no
	// target for it, and the caller's target is taken.
	mustCreate(t, f, mcGVR, modelConfig("tenant", "default-model-config", "Anthropic", "m"))
	chart := ociRepository("tenant", "2.x")
	chart.SetLabels(map[string]string{KustomizationNameLabel: "apps", KustomizationNamespaceLabel: "flux-system"})
	mustCreate(t, f, ociGVR, chart)
	listIn(t, f, "flux-system", "apps", sourceID("tenant"))
	create := Spec{Location: In("tenant"), Name: "sre", ModelConfig: "default-model-config", Toolset: []string{"preset:read-only"}, WriteOptions: WriteOptions{Mode: ModeCommit, DryRun: true}}
	_, err = f.svc.Create(ctx, create)
	require.ErrorIs(t, err, ErrInvalid)
	assert.Contains(t, err.Error(), "OCIRepository tenant/agent is applied by the Flux Kustomization flux-system/apps from the OCIRepository flux-system/apps, which is not a git source")
	create.Repository, create.Branch, create.Path = fleetRepo.String(), "main", "tenants"
	created, err := f.svc.Create(ctx, create)
	require.NoError(t, err, "the caller's target, where agent-manager finds none")
	assert.Equal(t, "tenants/agent-manager", created.Commit.Directory)
}

// editorFixture is organizationFixture with the release first of orgNS,
// whose labels name the organization's own Kustomization (flux-giantswarm,
// named orgNS), and its file in the content path and in more. The caller may
// not read Kustomizations, as an organization's members may not;
// agent-manager's ServiceAccount reads own, the organization's Kustomization,
// and objs, and is refused the resources of refused.
func editorFixture(t *testing.T, own *unstructured.Unstructured, more map[string][]byte, refused []schema.GroupVersionResource, objs ...runtime.Object) (*fixture, *commit.Fake, context.Context) {
	t.Helper()
	f, fake, ctx := organizationFixture(t)
	values := map[string]any{"agent": map[string]any{"name": "first"}, "modelConfig": map[string]any{"name": "own"}, ToolsetValuesKey: []any{"preset:read-only"}}
	file := []byte(ToYAML(BuildHelmRelease("first", orgNS, values, f.svc.cfg.Compose)))
	files := map[string][]byte{
		orgContent + "/kustomization.yaml":               []byte("resources:\n  - agent-manager\n"),
		orgContent + "/agent-manager/kustomization.yaml": []byte("resources:\n  - first.yaml\n"),
		orgContent + "/agent-manager/first.yaml":         file,
	}
	for p, content := range more {
		files[p] = content
		if content == nil {
			files[p] = file
		}
	}
	fake.AddBranch(orgRepo, "main", files)
	mustCreate(t, f, ociGVR, ociRepository(orgNS, "2.x"))
	mustCreate(t, f, hrGVR, helmRelease(orgNS, "first", values, true, map[string]any{KustomizationNameLabel: orgNS, KustomizationNamespaceLabel: "flux-giantswarm"}))
	refuse(f, "get", ksGVR)
	sa := kubetest.NewDynamicClient(append([]runtime.Object{own}, objs...)...)
	for _, gvr := range refused {
		sa.PrependReactor("get", gvr.Resource, func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(gvr.GroupResource(), "", errors.New("agent-manager's ServiceAccount has no such right"))
		})
	}
	f.svc.cfg.KustomizationReader = sa
	return f, fake, ctx
}

// ownKustomization is the organization's own Kustomization, flux-giantswarm
// named orgNS, which builds path from the source of kind sourceKind, with
// status (nil: no inventory yet).
func ownKustomization(path, sourceKind, sourceName string, status map[string]any) *unstructured.Unstructured {
	ks := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kustomize.toolkit.fluxcd.io/v1", "kind": "Kustomization",
		"metadata": map[string]any{"name": orgNS, "namespace": "flux-giantswarm"},
		"spec":     map[string]any{"path": "./" + path, "prune": true, "sourceRef": map[string]any{"kind": sourceKind, "name": sourceName}},
	}}
	if status != nil {
		ks.Object["status"] = status
	}
	return ks
}

// An organization's members may not read the organization's own
// Kustomization. agent-manager's ServiceAccount reads it for them, and its
// inventory decides as it does for a caller who reads it: a release that it
// does not list (its labels forged) is refused in mode commit, no pull
// request opens in the content path, and mode apply writes it live; a listed
// release goes to the content path in mode commit and is refused in mode
// apply; labels it cannot confirm (no inventory yet) are refused in both; a
// release that it applies from a source that is no git source is refused in
// both, naming the source, also with a target the caller names. A
// ServiceAccount that may not read the Kustomization either keeps the answer
// of before: the content path in mode commit, unconfirmed, and the refusal of
// a live write. A new agent goes to the content path where the release does
// not stop it. The ServiceAccount holds no right on GitRepositories.
// list_agents, get_agent and get_agent_status report the release as the
// writes treat it: gitops where the inventory lists it, helmrelease where its
// labels are forged, and unconfirmed where nothing confirms them.
func TestAnOrganizationsOwnKustomizationIsReadWithAgentManagersServiceAccount(t *testing.T) {
	const dir = orgContent + "/agent-manager"
	const fromOCI = "HelmRelease " + orgNS + "/first is applied by the Flux Kustomization flux-giantswarm/" + orgNS + " from the OCIRepository flux-giantswarm/apps, which is not a git source"
	for _, tc := range []struct {
		name string
		// own is the organization's Kustomization.
		own *unstructured.Unstructured
		// saRefused: agent-manager's ServiceAccount may not read it either.
		saRefused bool
		// commitErr and commitRefusal are mode commit's answer, nil when it
		// goes to the content path; namedErr is its answer with the content
		// path named, createErr the one of a new agent.
		commitErr     error
		commitRefusal string
		namedErr      error
		createErr     error
		// applyErr and applyRefusal are mode apply's, nil when it writes live.
		applyErr     error
		applyRefusal string
		// managed is what list_agents, get_agent and get_agent_status report.
		managed string
	}{
		{"it lists the release", ownKustomization(orgContent, "GitRepository", "mc-config", fluxInventory(releaseID(orgNS, "first"))), false, nil, "", nil, nil, ErrGitOpsOwned, "is applied from git by Flux Kustomization \"" + orgNS + "\": a live write would be undone on the next reconciliation. Use mode commit to change it with a pull request in giantswarm/mc-config, directory " + dir + " on main", ManagedGitOps},
		{"it does not list the release, whose labels are forged", ownKustomization(orgContent, "GitRepository", "mc-config", fluxInventory(releaseID(orgNS, "other"))), false, ErrConflict, "does not list it in its inventory): use mode apply", nil, nil, nil, "", ManagedHelmRelease},
		{"it has recorded no inventory", ownKustomization(orgContent, "GitRepository", "mc-config", nil), false, ErrConflict, "has recorded no inventory", nil, ErrConflict, ErrGitOpsOwned, "has recorded no inventory", ManagedUnconfirmed},
		{"it applies the release from an OCIRepository", ownKustomization(orgContent, "OCIRepository", "apps", fluxInventory(releaseID(orgNS, "first"))), false, ErrInvalid, fromOCI + ": Flux applies it from there, so a file in a GitHub repository would not be applied", ErrInvalid, ErrInvalid, ErrGitOpsOwned, fromOCI + ": a live write would be undone", ManagedGitOps},
		{"the ServiceAccount may not read it either", ownKustomization(orgContent, "GitRepository", "mc-config", fluxInventory(releaseID(orgNS, "other"))), true, nil, "", nil, nil, ErrGitOpsOwned, "cannot confirm", ManagedUnconfirmed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			refused := []schema.GroupVersionResource{gitRepoGVR}
			if tc.saRefused {
				refused = append(refused, ksGVR)
			}
			f, fake, ctx := editorFixture(t, tc.own, nil, refused)
			requireOwnership(t, ctx, f.svc, In(orgNS), "first", tc.managed)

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
			named := WriteOptions{Mode: ModeCommit, DryRun: true, Repository: orgRepo.String(), Branch: "main", Path: orgContent}
			_, err = f.svc.Update(ctx, Update{Location: In(orgNS), Name: "first", Description: str("named"), WriteOptions: named})
			if tc.namedErr != nil {
				require.ErrorIs(t, err, tc.namedErr, "the content path, named")
			} else {
				require.NoError(t, err, "the content path, named")
			}
			created, err := f.svc.Create(ctx, Spec{Location: In(orgNS), Name: "second", ModelConfig: "own", Toolset: []string{"preset:read-only"}, WriteOptions: WriteOptions{Mode: ModeCommit, DryRun: true}})
			if tc.createErr != nil {
				require.ErrorIs(t, err, tc.createErr, "a new agent")
			} else {
				require.NoError(t, err, "a new agent")
				assert.Equal(t, dir, created.Commit.Directory, "a new agent goes to the content path")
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

// Where agent-manager's ServiceAccount may read the organization's
// Kustomization and its GitRepository too, it resolves that Kustomization's
// target, as for a caller who reads it, also where it builds another path
// than the content path: a caller who names that target is taken, and one
// who names the content path is refused, naming the Kustomization's target.
func TestAServiceAccountThatResolvesTheOrganizationsKustomizationGivesItsTarget(t *testing.T) {
	const path = "tenants/pay"
	source := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "source.toolkit.fluxcd.io/v1", "kind": "GitRepository",
		"metadata": map[string]any{"name": "mc-config", "namespace": "flux-giantswarm"},
		"spec":     map[string]any{"url": "https://github.com/giantswarm/mc-config", "ref": map[string]any{"branch": "main"}},
	}}
	own := ownKustomization(path, "GitRepository", "mc-config", fluxInventory(releaseID(orgNS, "first")))
	f, _, ctx := editorFixture(t, own, map[string][]byte{path + "/agent-manager/first.yaml": nil}, nil, source)
	update := func(w WriteOptions) (*UpdateResult, error) {
		w.Mode, w.DryRun = ModeCommit, true
		return f.svc.Update(ctx, Update{Location: In(orgNS), Name: "first", Description: str("in git"), WriteOptions: w})
	}

	res, err := update(WriteOptions{})
	require.NoError(t, err)
	assert.Equal(t, path+"/agent-manager", res.Commit.Directory)
	assert.Equal(t, "flux-giantswarm/"+orgNS, res.Commit.Kustomization)
	res, err = update(WriteOptions{Repository: orgRepo.String(), Branch: "main", Path: path})
	require.NoError(t, err, "the Kustomization's target, named")
	assert.Equal(t, path+"/agent-manager", res.Commit.Directory)
	_, err = update(WriteOptions{Repository: orgRepo.String(), Branch: "main", Path: orgContent})
	require.ErrorIs(t, err, ErrConflict, "the content path, named")
	assert.Contains(t, err.Error(), `repository giantswarm/mc-config, branch main, path "`+path+`"`)
}
