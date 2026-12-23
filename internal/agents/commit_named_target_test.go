package agents

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/giantswarm/gitops-commit/forge/forgetest"

	"github.com/giantswarm/gitops-commit/provenance"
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
func listedAgentFixture(t *testing.T) (*approvalFixture, *forgetest.Remote) {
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
			res, err := svc.Delete(ctx, In(""), "alert-review", false, "", w)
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
	values := map[string]any{"agent": map[string]any{"name": "packaged"}, "modelConfig": map[string]any{"name": "default-model-config"}, ToolsValuesKey: []any{"preset:read-only"}}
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
	chart := ociRepository("tenant", DefaultChartSemver)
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
func editorFixture(t *testing.T, own *unstructured.Unstructured, more map[string][]byte, refused []schema.GroupVersionResource, objs ...runtime.Object) (*fixture, *forgetest.Remote, context.Context) {
	t.Helper()
	f, fake, ctx := organizationFixture(t)
	values := map[string]any{"agent": map[string]any{"name": "first"}, "modelConfig": map[string]any{"name": "own"}, ToolsValuesKey: []any{"preset:read-only"}}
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
	mustCreate(t, f, ociGVR, ociRepository(orgNS, DefaultChartSemver))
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
				_, err = f.svc.Delete(ctx, In(orgNS), "first", false, "", WriteOptions{Mode: ModeCommit})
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

// unfoundReleaseFixture is organizationFixture with agent-platform-operator's
// chart source in orgNS and the release first there, labelled with labels,
// whose file is in the content path and in other/ of giantswarm/elsewhere, a
// target that a caller could name.
func unfoundReleaseFixture(t *testing.T, labels map[string]any) (*fixture, *forgetest.Remote, context.Context) {
	t.Helper()
	f, fake, ctx := organizationFixture(t)
	values := map[string]any{"agent": map[string]any{"name": "first"}, "modelConfig": map[string]any{"name": "own"}, ToolsValuesKey: []any{"preset:read-only"}}
	file := []byte(ToYAML(BuildHelmRelease("first", orgNS, values, f.svc.cfg.Compose)))
	fake.AddBranch(orgRepo, "main", map[string][]byte{
		orgContent + "/kustomization.yaml":               []byte("resources:\n  - agent-manager\n"),
		orgContent + "/agent-manager/kustomization.yaml": []byte("resources:\n  - first.yaml\n"),
		orgContent + "/agent-manager/first.yaml":         file,
	})
	fake.AddBranch(elsewhereRepo, "main", map[string][]byte{
		"other/agent-manager/kustomization.yaml": []byte("resources:\n  - first.yaml\n"),
		"other/agent-manager/first.yaml":         file,
	})
	mustCreate(t, f, ociGVR, ociRepository(orgNS, DefaultChartSemver))
	mustCreate(t, f, hrGVR, helmRelease(orgNS, "first", values, true, labels))
	return f, fake, ctx
}

// In an organization namespace a target that the caller names is taken where
// agent-manager finds none only when it is the organization's content path
// (the owner's decision of 2026-12-03). update_agent and delete_agent of a
// release that no Kustomization lists (no labels, labels that the
// organization's Kustomization does not list, read by the caller or by
// agent-manager's ServiceAccount) or whose labels cannot be confirmed refuse
// another repository and path, and open no pull request there, also where
// git holds the release's file; they take the content path named. Without a
// named target the answers stay: use mode apply for a release that no
// Kustomization lists, and a conflict for labels that cannot be confirmed,
// which names the content path as the target to name. create_agent, whose
// target search ends there where a release's labels cannot be confirmed, is
// held to the same rule.
func TestAnOrganizationNamespaceTakesOnlyItsContentPathAsANamedTarget(t *testing.T) {
	const dir = orgContent + "/agent-manager"
	const nameContentPath = `name the organization's content path (repository giantswarm/mc-config, branch main, path "` + orgContent + `")`
	const refusal = "only the organization's content path " + orgContent + " of giantswarm/mc-config on main, which the Kustomization " + orgNS + " applies. The target you named, other of giantswarm/elsewhere on main, is another: name the content path, or leave repository, branch and path out; nothing was written"
	own := map[string]any{KustomizationNameLabel: orgNS, KustomizationNamespaceLabel: "flux-giantswarm"}
	unlisted := func() *unstructured.Unstructured {
		return ownKustomization(orgContent, "GitRepository", "mc-config", fluxInventory())
	}
	elsewhere := WriteOptions{Mode: ModeCommit, Repository: elsewhereRepo.String(), Branch: "main", Path: "other"}
	content := WriteOptions{Mode: ModeCommit, DryRun: true, Repository: orgRepo.String(), Branch: "main", Path: orgContent}
	for _, tc := range []struct {
		name   string
		labels map[string]any
		setup  func(*testing.T, *fixture)
		// unnamed is a part of the conflict that answers no named target.
		unnamed string
	}{
		{"no Flux labels", nil, nil, "use mode apply"},
		{"labels that the organization's Kustomization does not list", own, func(t *testing.T, f *fixture) {
			mustCreate(t, f, ksGVR, unlisted())
		}, "use mode apply"},
		{"labels that agent-manager's ServiceAccount finds unlisted", own, func(_ *testing.T, f *fixture) {
			refuse(f, "get", ksGVR)
			f.svc.cfg.KustomizationReader = kubetest.NewDynamicClient(unlisted())
		}, "use mode apply"},
		{"labels that cannot be confirmed: the Kustomization is gone", own, nil, nameContentPath + ", or call again once Flux applied the Kustomization"},
	} {
		for _, tool := range []struct {
			name  string
			write func(ctx context.Context, svc *Service, w WriteOptions) (*CommitResult, error)
		}{
			{"update_agent", func(ctx context.Context, svc *Service, w WriteOptions) (*CommitResult, error) {
				res, err := svc.Update(ctx, Update{Location: In(orgNS), Name: "first", Description: str("in git"), WriteOptions: w})
				if err != nil {
					return nil, err
				}
				return res.Commit, nil
			}},
			{"delete_agent", func(ctx context.Context, svc *Service, w WriteOptions) (*CommitResult, error) {
				res, err := svc.Delete(ctx, In(orgNS), "first", false, "", w)
				if err != nil {
					return nil, err
				}
				return res.Commit, nil
			}},
		} {
			t.Run(tc.name+"/"+tool.name, func(t *testing.T) {
				f, fake, ctx := unfoundReleaseFixture(t, tc.labels)
				if tc.setup != nil {
					tc.setup(t, f)
				}

				_, err := tool.write(ctx, f.svc, elsewhere)
				require.ErrorIs(t, err, ErrInvalid, "another target, named")
				assert.Contains(t, err.Error(), refusal)
				assert.Empty(t, fake.PullRequests(), "no pull request where the caller's target leads")

				named, err := tool.write(ctx, f.svc, content)
				require.NoError(t, err, "the content path, named")
				assert.Equal(t, orgRepo.String(), named.Repository)
				assert.Equal(t, dir, named.Directory)

				_, err = tool.write(ctx, f.svc, WriteOptions{Mode: ModeCommit})
				require.ErrorIs(t, err, ErrConflict, "no target named")
				assert.Contains(t, err.Error(), tc.unnamed)
			})
		}
	}

	t.Run("create_agent where a release's labels cannot be confirmed", func(t *testing.T) {
		f, fake, ctx := unfoundReleaseFixture(t, own)
		create := func(w WriteOptions) (*CreateResult, error) {
			return f.svc.Create(ctx, Spec{Location: In(orgNS), Name: "second", ModelConfig: "own", Toolset: []string{"preset:read-only"}, WriteOptions: w})
		}
		_, err := create(elsewhere)
		require.ErrorIs(t, err, ErrInvalid, "another target, named")
		assert.Contains(t, err.Error(), refusal)
		assert.Empty(t, fake.PullRequests())

		created, err := create(content)
		require.NoError(t, err, "the content path, named")
		assert.Equal(t, dir, created.Commit.Directory)

		_, err = create(WriteOptions{Mode: ModeCommit})
		require.ErrorIs(t, err, ErrConflict, "no target named")
		assert.Contains(t, err.Error(), nameContentPath)

		// The content path, named, takes no chart source file, as the one
		// agent-manager finds: the organization's Kustomization cannot apply
		// one, and agent-platform-operator keeps it live.
		require.NoError(t, f.dyn.Resource(ociGVR).Namespace(orgNS).Delete(ctx, "agent", metav1.DeleteOptions{}))
		named := content
		named.DryRun = false
		_, err = create(named)
		require.ErrorIs(t, err, ErrConflict, "no chart source of agent-platform-operator yet")
		assert.Contains(t, err.Error(), "agent-platform-operator")
		assert.Empty(t, fake.PullRequests())
	})
}

// Without the organizations commit mode (tenants.commit.repository), which
// names an organization's content path, an organization namespace takes no
// target that the caller names (giantswarm/agent-manager#555). Where
// agent-manager finds no target, for the release first, which carries no
// Flux labels, or for a new agent, update_agent, delete_agent and
// create_agent refuse another repository and path (unsupported) and open no
// pull request there, although git holds the release's file. A target that a
// Kustomization gives stays: the Kustomization flux-system/pay lists first,
// and each write goes to its target, named or not; another target named is
// refused, naming the found one. Where agent-manager finds no target, no
// answer asks the caller to name one, which would be refused: labels that
// cannot be confirmed (the Kustomization flux-system/pay is gone), in mode
// commit and in mode apply's refusal, a new agent that no object of the
// namespace gives a target, and one whose Namespace's Kustomization moves
// objects elsewhere keep their codes and name the organizations commit mode,
// with the way out that holds; mode apply's refusal of labels whose
// Kustomization the caller may not read gives no call again, which would not
// change it (giantswarm/agent-manager#577). Where agent-manager's read of the
// Namespace fails during the target search, so that it cannot tell whether
// the namespace belongs to an organization, these answers ask for no target
// either: they keep their codes, name that read with its error, and say to
// call again later, before the way out that holds in either case
// (giantswarm/agent-manager#579).
func TestAnOrganizationNamespaceWithoutTheOrganizationsCommitModeTakesNoNamedTarget(t *testing.T) {
	// withoutCommitMode is what the organizations service answers for every
	// namespace without the organizations commit mode
	// (organizations.Service.ContentLocation).
	withoutCommitMode := func(context.Context, string) (OrganizationNamespace, bool, error) {
		return OrganizationNamespace{}, false, nil
	}
	elsewhere := WriteOptions{Mode: ModeCommit, Repository: elsewhereRepo.String(), Branch: "main", Path: "other"}
	writes := []struct {
		name  string
		write func(ctx context.Context, svc *Service, w WriteOptions) (*CommitResult, error)
	}{
		{"update_agent", func(ctx context.Context, svc *Service, w WriteOptions) (*CommitResult, error) {
			res, err := svc.Update(ctx, Update{Location: In(orgNS), Name: "first", Description: str("in git"), WriteOptions: w})
			if err != nil {
				return nil, err
			}
			return res.Commit, nil
		}},
		{"delete_agent", func(ctx context.Context, svc *Service, w WriteOptions) (*CommitResult, error) {
			res, err := svc.Delete(ctx, In(orgNS), "first", false, "", w)
			if err != nil {
				return nil, err
			}
			return res.Commit, nil
		}},
		{"create_agent", func(ctx context.Context, svc *Service, w WriteOptions) (*CommitResult, error) {
			res, err := svc.Create(ctx, Spec{Location: In(orgNS), Name: "second", ModelConfig: "own", Toolset: []string{"preset:read-only"}, WriteOptions: w})
			if err != nil {
				return nil, err
			}
			return res.Commit, nil
		}},
	}

	for _, tool := range writes {
		t.Run("a target that the caller names/"+tool.name, func(t *testing.T) {
			f, fake, ctx := unfoundReleaseFixture(t, nil)
			f.svc.cfg.OrganizationContent = withoutCommitMode

			_, err := tool.write(ctx, f.svc, elsewhere)
			require.ErrorIs(t, err, ErrUnsupported)
			assert.Contains(t, err.Error(), "in the organization namespace "+orgNS+", mode commit takes a target that you name only where agent-manager finds none, and then only the organization's content path, which only the organizations commit mode names (tenants.commit.repository)")
			assert.Empty(t, fake.PullRequests(), "no pull request where the caller's target leads")
		})

		t.Run("a target that a Kustomization gives/"+tool.name, func(t *testing.T) {
			f, fake, ctx := unfoundReleaseFixture(t, map[string]any{KustomizationNameLabel: "pay", KustomizationNamespaceLabel: "flux-system"})
			f.svc.cfg.OrganizationContent = withoutCommitMode
			mustCreate(t, f, ksGVR, &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "kustomize.toolkit.fluxcd.io/v1", "kind": "Kustomization",
				"metadata": map[string]any{"name": "pay", "namespace": "flux-system"},
				"spec":     map[string]any{"path": "./tenants/pay", "prune": true, "sourceRef": map[string]any{"kind": "GitRepository", "name": "fleet"}},
				"status":   fluxInventory(releaseID(orgNS, "first")),
			}})
			// The release's file, as the fixture writes it elsewhere.
			file := fake.Files(elsewhereRepo, "main")["other/agent-manager/first.yaml"]
			require.NotEmpty(t, file)
			require.NoError(t, fake.Commit(ctx, fleetRepo, "main", "the agents of pay", map[string][]byte{
				"tenants/pay/kustomization.yaml":               []byte("resources:\n  - agent-manager\n"),
				"tenants/pay/agent-manager/kustomization.yaml": []byte("resources:\n  - first.yaml\n"),
				"tenants/pay/agent-manager/first.yaml":         file,
			}))

			named, err := tool.write(ctx, f.svc, WriteOptions{Mode: ModeCommit, DryRun: true, Repository: fleetRepo.String(), Branch: "main", Path: "tenants/pay"})
			require.NoError(t, err, "the Kustomization's target, named")
			assert.Equal(t, "tenants/pay/agent-manager", named.Directory)
			assert.Equal(t, "flux-system/pay", named.Kustomization)

			_, err = tool.write(ctx, f.svc, elsewhere)
			require.ErrorIs(t, err, ErrConflict, "another target, named")
			assert.Contains(t, err.Error(), `agent-manager finds the commit target of this write itself: repository giantswarm/fleet, branch main, path "tenants/pay", which the Flux Kustomization flux-system/pay applies`)
			assert.Empty(t, fake.PullRequests())

			found, err := tool.write(ctx, f.svc, WriteOptions{Mode: ModeCommit})
			require.NoError(t, err, "the Kustomization's target, not named")
			assert.Equal(t, fleetRepo.String(), found.Repository)
			assert.Equal(t, "tenants/pay/agent-manager", found.Directory)
			assert.Equal(t, "flux-system/pay", found.Kustomization)
			require.Len(t, fake.PullRequests(), 1)
		})
	}

	gone := map[string]any{KustomizationNameLabel: "pay", KustomizationNamespaceLabel: "flux-system"}
	const retry = ": call again once Flux applied the Kustomization"
	// moving is a Kustomization that lists the Namespace and moves its
	// objects elsewhere (spec.targetNamespace).
	moving := func(t *testing.T, f *fixture) {
		mustCreate(t, f, ksGVR, &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "kustomize.toolkit.fluxcd.io/v1", "kind": "Kustomization",
			"metadata": map[string]any{"name": "pay", "namespace": "flux-system"},
			"spec":     map[string]any{"path": "./tenants/pay", "prune": true, "targetNamespace": "elsewhere", "sourceRef": map[string]any{"kind": "GitRepository", "name": "fleet"}},
			"status":   fluxInventory(namespaceID(orgNS)),
		}})
		mustCreate(t, f, namespaceGVR, &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1", "kind": "Namespace",
			"metadata": map[string]any{"name": orgNS, "labels": gone},
		}})
	}
	for _, tc := range []struct {
		name   string
		labels map[string]any
		setup  func(*testing.T, *fixture)
		// tool is the write of writes, in mode.
		tool int
		mode string
		code error
		// wayOut is what the answer leaves the caller after the cause; empty
		// where no call again changes the answer.
		wayOut string
	}{
		{"labels that cannot be confirmed/update_agent", gone, nil, 0, ModeCommit, ErrConflict, retry},
		{"labels that cannot be confirmed/delete_agent", gone, nil, 1, ModeCommit, ErrConflict, retry},
		{"labels that cannot be confirmed/create_agent", gone, nil, 2, ModeCommit, ErrConflict, retry},
		{"no object of the namespace gives a target/create_agent", nil, nil, 2, ModeCommit, ErrInvalid, ": use mode apply"},
		{"a Kustomization that moves the Namespace's objects elsewhere/create_agent", nil, moving, 2, ModeCommit, ErrConflict, ": use mode apply"},
		{"labels that cannot be confirmed/mode apply/update_agent", gone, nil, 0, ModeApply, ErrGitOpsOwned, retry},
		{"labels of a Kustomization that the caller may not read/mode apply/update_agent", gone, func(_ *testing.T, f *fixture) {
			refuse(f, "get", ksGVR)
		}, 0, ModeApply, ErrGitOpsOwned, ""},
	} {
		t.Run("no target found/"+tc.name, func(t *testing.T) {
			f, fake, ctx := unfoundReleaseFixture(t, tc.labels)
			f.svc.cfg.OrganizationContent = withoutCommitMode
			if tc.setup != nil {
				tc.setup(t, f)
			}

			_, err := writes[tc.tool].write(ctx, f.svc, WriteOptions{Mode: tc.mode})
			require.ErrorIs(t, err, tc.code)
			assert.Contains(t, err.Error(), "in the organization namespace "+orgNS+", mode commit takes a target that you name only where agent-manager finds none, and then only the organization's content path, which only the organizations commit mode names (tenants.commit.repository), and this installation has none"+tc.wayOut)
			assert.NotContains(t, err.Error(), "repository, branch and path", "no answer asks for a target that would be refused")
			if tc.wayOut == "" {
				assert.NotContains(t, err.Error(), "call again", "a refused read stays refused however often Flux applies the Kustomization")
			}
			assert.Empty(t, fake.PullRequests())
		})
	}

	// failFrom makes read, Public or Holds of the fixture's fakeTenants, fail
	// from the caller's first read of a gvr object on, the target search's:
	// agent-manager's read of the Namespace that begins to fail after the
	// write's own reads of it (site, organizationPath) answered.
	failFrom := func(gvr schema.GroupVersionResource, read func(*fakeTenants) *atomic.Bool) func(*testing.T, *fixture) {
		return func(_ *testing.T, f *fixture) {
			failing := read(f.svc.cfg.Tenants.(*fakeTenants))
			f.dyn.PrependReactor("get", gvr.Resource, func(k8stesting.Action) (bool, runtime.Object, error) {
				failing.Store(true)
				return false, nil, nil
			})
		}
	}
	public := func(f *fakeTenants) *atomic.Bool { return &f.publicFails }
	holds := func(f *fakeTenants) *atomic.Bool { return &f.holdsFails }
	unread := "agent-manager could not read whether namespace " + orgNS + " belongs to an organization (" + errNamespaceRead.Error() + "), which decides the target that mode commit takes there: call again later"
	const orRetry = ", or call again once Flux applied the Kustomization"
	for _, tc := range []struct {
		name   string
		labels map[string]any
		setup  []func(*testing.T, *fixture)
		// tool is the write of writes, in mode.
		tool int
		mode string
		code error
		// wayOut is what the answer leaves the caller after it says to call
		// again later: its other way out, where one holds.
		wayOut string
	}{
		{"labels that cannot be confirmed/update_agent", gone, []func(*testing.T, *fixture){failFrom(ksGVR, public)}, 0, ModeCommit, ErrConflict, orRetry},
		{"no object of the namespace gives a target/create_agent", nil, []func(*testing.T, *fixture){failFrom(namespaceGVR, public)}, 2, ModeCommit, ErrInvalid, ", or use mode apply"},
		{"a Kustomization that moves the Namespace's objects elsewhere/create_agent", nil, []func(*testing.T, *fixture){moving, failFrom(namespaceGVR, public)}, 2, ModeCommit, ErrConflict, ", or use mode apply"},
		{"labels that cannot be confirmed/mode apply/update_agent", gone, []func(*testing.T, *fixture){failFrom(ksGVR, public)}, 0, ModeApply, ErrGitOpsOwned, orRetry},
		{"labels that cannot be confirmed, whether it is an organization namespace/mode apply/update_agent", gone, []func(*testing.T, *fixture){failFrom(ksGVR, holds)}, 0, ModeApply, ErrGitOpsOwned, orRetry},
		{"labels of a Kustomization that the caller may not read/mode apply/update_agent", gone, []func(*testing.T, *fixture){func(_ *testing.T, f *fixture) {
			refuse(f, "get", ksGVR)
		}, failFrom(ksGVR, public)}, 0, ModeApply, ErrGitOpsOwned, ""},
		// With the organizations commit mode, Config.OrganizationContent reads
		// the namespace first.
		{"labels that cannot be confirmed, the organizations commit mode's read/mode apply/update_agent", gone, []func(*testing.T, *fixture){func(_ *testing.T, f *fixture) {
			f.svc.cfg.OrganizationContent = func(context.Context, string) (OrganizationNamespace, bool, error) {
				return OrganizationNamespace{}, false, errNamespaceRead
			}
		}}, 0, ModeApply, ErrGitOpsOwned, orRetry},
	} {
		t.Run("the namespace read fails/"+tc.name, func(t *testing.T) {
			f, fake, ctx := unfoundReleaseFixture(t, tc.labels)
			f.svc.cfg.OrganizationContent = withoutCommitMode
			for _, setup := range tc.setup {
				setup(t, f)
			}

			_, err := writes[tc.tool].write(ctx, f.svc, WriteOptions{Mode: tc.mode})
			require.ErrorIs(t, err, tc.code)
			assert.Contains(t, err.Error(), unread+tc.wayOut)
			assert.NotContains(t, err.Error(), "repository, branch and path", "no answer asks for a target that the namespace may refuse")
			if tc.wayOut == "" {
				assert.NotContains(t, err.Error(), "once Flux applied", "a refused read stays refused however often Flux applies the Kustomization")
			}
			assert.Empty(t, fake.PullRequests())
		})
	}
}

// Where a Kustomization applies an object of an organization namespace from
// a source that gives no commit target, the organization's content path does
// not clear that refusal for a new agent, also where the organization
// fallback answers it for a later object: a release whose labels name the
// organization's own Kustomization, which the caller may not read and
// agent-manager's ServiceAccount finds listing it with a GitRepository that
// gives no target, or the Namespace whose labels do. create_agent answers the
// refusal, naming the source, and opens no pull request.
func TestAnOrganizationsPathDoesNotClearASourceRefusalForANewAgent(t *testing.T) {
	for _, tc := range []struct {
		name string
		// release: the release first carries the labels of the organization's
		// Kustomization, which lists it; else the Namespace does.
		release bool
	}{
		{"a later release", true},
		{"the Namespace", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, fake, ctx := organizationFixture(t)
			fake.AddBranch(orgRepo, "main", map[string][]byte{orgContent + "/kustomization.yaml": []byte("resources: []\n")})
			mustCreate(t, f, ksGVR, &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "kustomize.toolkit.fluxcd.io/v1", "kind": "Kustomization",
				"metadata": map[string]any{"name": "apps", "namespace": "flux-system"},
				"spec":     map[string]any{"path": "./", "prune": true, "sourceRef": map[string]any{"kind": "OCIRepository", "name": "apps"}},
				"status":   fluxInventory(sourceID(orgNS)),
			}})
			chart := ociRepository(orgNS, DefaultChartSemver)
			chart.SetLabels(map[string]string{KustomizationNameLabel: "apps", KustomizationNamespaceLabel: "flux-system"})
			mustCreate(t, f, ociGVR, chart)
			// The caller may not read the organization's own Kustomization; the
			// ServiceAccount reads it, and does not find its GitRepository.
			f.dyn.PrependReactor("get", ksGVR.Resource, func(a k8stesting.Action) (bool, runtime.Object, error) {
				if get, ok := a.(k8stesting.GetAction); !ok || get.GetName() != orgNS {
					return false, nil, nil
				}
				return true, nil, apierrors.NewForbidden(ksGVR.GroupResource(), orgNS, errors.New("an organization's members may not read its Kustomization"))
			})
			own := map[string]string{KustomizationNameLabel: orgNS, KustomizationNamespaceLabel: "flux-giantswarm"}
			listed := namespaceID(orgNS)
			if tc.release {
				listed = releaseID(orgNS, "first")
				mustCreate(t, f, hrGVR, helmRelease(orgNS, "first", map[string]any{"agent": map[string]any{"name": "first"}}, true, map[string]any{KustomizationNameLabel: orgNS, KustomizationNamespaceLabel: "flux-giantswarm"}))
			} else {
				refuse(f, "get", namespaceGVR)
				f.svc.cfg.OrganizationContent = func(_ context.Context, ns string) (OrganizationNamespace, bool, error) {
					return OrganizationNamespace{Content: provenance.Location{Repository: orgRepo, Branch: "main", Directory: orgContent}, NamespaceLabels: own}, ns == orgNS, nil
				}
			}
			f.svc.cfg.KustomizationReader = kubetest.NewDynamicClient(ownKustomization(orgContent, "GitRepository", "mc-config", fluxInventory(listed)))

			_, err := f.svc.Create(ctx, Spec{Location: In(orgNS), Name: "sre", ModelConfig: "own", Toolset: []string{"preset:read-only"}, WriteOptions: WriteOptions{Mode: ModeCommit}})
			require.ErrorIs(t, err, ErrInvalid)
			assert.Contains(t, err.Error(), "OCIRepository "+orgNS+"/agent is applied by the Flux Kustomization flux-system/apps from the OCIRepository flux-system/apps, which is not a git source")
			assert.Empty(t, fake.PullRequests())
		})
	}
}

// A new agent of a namespace that is no organization's takes a target that
// the caller names where no Kustomization owns the namespace's agents, also
// where the caller may not read the Namespace, which is cluster-scoped:
// refusing there would refuse a target to every caller who may not read
// Namespaces. A read of the Namespace that fails for another reason, here a
// timeout, is no proof that no Kustomization lists the Namespace: the create
// is refused with that error, and no pull request opens.
func TestANewAgentsNamespaceReadThatFailsRefusesANamedTarget(t *testing.T) {
	for _, tc := range []struct {
		name    string
		failure error
		// refused: the create fails on the read.
		refused bool
	}{
		{"the caller may not read the Namespace", apierrors.NewForbidden(namespaceGVR.GroupResource(), "tenant", errors.New("RBAC: a member may not get Namespaces")), false},
		{"the read times out", errors.New("dial tcp 10.0.0.1:443: i/o timeout"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, fake, ctx := gitOpsFixture(t, true)
			mustCreate(t, f, mcGVR, modelConfig("tenant", "default-model-config", "Anthropic", "m"))
			f.dyn.PrependReactor("get", namespaceGVR.Resource, func(a k8stesting.Action) (bool, runtime.Object, error) {
				if get, ok := a.(k8stesting.GetAction); !ok || get.GetName() != "tenant" {
					return false, nil, nil
				}
				return true, nil, tc.failure
			})
			_, err := f.svc.Create(ctx, Spec{Location: In("tenant"), Name: "sre", ModelConfig: "default-model-config", Toolset: []string{"preset:read-only"}, WriteOptions: WriteOptions{Mode: ModeCommit, Repository: fleetRepo.String(), Branch: "main", Path: "tenants"}})
			if !tc.refused {
				require.NoError(t, err, "the caller's target")
				assert.Len(t, fake.PullRequests(), 1)
				return
			}
			require.ErrorContains(t, err, "get Namespace tenant: dial tcp 10.0.0.1:443: i/o timeout")
			assert.False(t, isDomainError(err), "a failure of the backend: %v", err)
			assert.Empty(t, fake.PullRequests())
		})
	}
}

// A new agent's target search goes on past an object of the namespace that a
// Kustomization applies from a source that gives no commit target: the
// namespace's chart source, which flux-system/apps applies from an
// OCIRepository, does not hide the agent release that flux-system/tenants
// applies from git. create_agent without a named target goes to that
// release's Kustomization, the same target named is taken, and another named
// target is refused, naming the found one.
func TestANewAgentsTargetSearchGoesOnPastASourceThatGivesNoCommitTarget(t *testing.T) {
	f, fake, ctx := gitOpsFixture(t, true)
	mustCreate(t, f, mcGVR, modelConfig("tenant", "default-model-config", "Anthropic", "m"))
	mustCreate(t, f, ksGVR, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kustomize.toolkit.fluxcd.io/v1", "kind": "Kustomization",
		"metadata": map[string]any{"name": "apps", "namespace": "flux-system"},
		"spec":     map[string]any{"path": "./", "prune": true, "sourceRef": map[string]any{"kind": "OCIRepository", "name": "apps"}},
		"status":   fluxInventory(sourceID("tenant")),
	}})
	chart := ociRepository("tenant", DefaultChartSemver)
	chart.SetLabels(map[string]string{KustomizationNameLabel: "apps", KustomizationNamespaceLabel: "flux-system"})
	mustCreate(t, f, ociGVR, chart)
	mustCreate(t, f, ksGVR, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kustomize.toolkit.fluxcd.io/v1", "kind": "Kustomization",
		"metadata": map[string]any{"name": "tenants", "namespace": "flux-system"},
		"spec":     map[string]any{"path": "./tenants", "prune": true, "sourceRef": map[string]any{"kind": "GitRepository", "name": "fleet"}},
		"status":   fluxInventory(releaseID("tenant", "billing")),
	}})
	mustCreate(t, f, hrGVR, helmRelease("tenant", "billing", map[string]any{"agent": map[string]any{"name": "billing"}}, true, map[string]any{KustomizationNameLabel: "tenants", KustomizationNamespaceLabel: "flux-system"}))
	create := func(w WriteOptions) (*CreateResult, error) {
		w.Mode = ModeCommit
		return f.svc.Create(ctx, Spec{Location: In("tenant"), Name: "sre", ModelConfig: "default-model-config", Toolset: []string{"preset:read-only"}, WriteOptions: w})
	}

	found, err := create(WriteOptions{DryRun: true})
	require.NoError(t, err, "the chart source's OCIRepository ends no search")
	assert.Equal(t, fleetRepo.String(), found.Commit.Repository)
	assert.Equal(t, "tenants/agent-manager", found.Commit.Directory)
	assert.Equal(t, "flux-system/tenants", found.Commit.Kustomization)

	named, err := create(WriteOptions{DryRun: true, Repository: fleetRepo.String(), Branch: "main", Path: "tenants"})
	require.NoError(t, err, "the found target, named")
	assert.Equal(t, "flux-system/tenants", named.Commit.Kustomization)

	_, err = create(WriteOptions{Repository: elsewhereRepo.String(), Branch: "main", Path: "other"})
	require.ErrorIs(t, err, ErrConflict)
	assert.Contains(t, err.Error(), `agent-manager finds the commit target of this write itself: repository giantswarm/fleet, branch main, path "tenants", which the Flux Kustomization flux-system/tenants applies`)
	assert.Empty(t, fake.PullRequests())
}
