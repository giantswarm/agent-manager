package agents

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"path"
	"slices"
	"strings"
	"testing"

	"github.com/giantswarm/gitops-commit/forge/forgetest"
	"github.com/giantswarm/gitops-commit/layout"

	"github.com/giantswarm/gitops-commit/forge"
	"github.com/giantswarm/gitops-commit/provenance"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/yaml"
)

var (
	ksGVR      = schema.GroupVersionResource{Group: "kustomize.toolkit.fluxcd.io", Version: "v1", Resource: "kustomizations"}
	gitRepoGVR = schema.GroupVersionResource{Group: "source.toolkit.fluxcd.io", Version: "v1", Resource: "gitrepositories"}
	fleetRepo  = forge.Repository{Owner: "giantswarm", Name: "fleet"}
)

// gitOpsFixture is seeded() with the namespace's agents applied from git:
// Kustomization flux-system/agents builds ./agents of giantswarm/fleet on
// main, and it applies, and lists in its inventory, the chart source and the
// release "gitops", whose file agent-manager's directory carries. The caller
// holds a GitHub grant.
func gitOpsFixture(t *testing.T, prune bool) (*fixture, *forgetest.Remote, context.Context) {
	t.Helper()
	f := seeded(t)
	fake := fromGit(t, f, prune)
	listIn(t, f, "flux-system", "agents", sourceID("kagent"), releaseID("kagent", "gitops"))
	flux := map[string]any{KustomizationNameLabel: "agents", KustomizationNamespaceLabel: "flux-system"}
	src, err := f.dyn.Resource(ociGVR).Namespace("kagent").Get(context.Background(), "agent", metav1.GetOptions{})
	require.NoError(t, err)
	src.SetLabels(map[string]string{KustomizationNameLabel: "agents", KustomizationNamespaceLabel: "flux-system"})
	_, err = f.dyn.Resource(ociGVR).Namespace("kagent").Update(context.Background(), src, metav1.UpdateOptions{})
	require.NoError(t, err)
	values := map[string]any{"agent": map[string]any{"name": "gitops"}, "modelConfig": map[string]any{"name": "default-model-config"}, ToolsValuesKey: []any{"preset:read-only"}}
	mustCreate(t, f, hrGVR, helmRelease("kagent", "gitops", values, true, flux))
	fake.AddBranch(fleetRepo, "main", map[string][]byte{
		"agents/kustomization.yaml":               []byte("resources:\n  - agent-manager\n"),
		"agents/agent-manager/kustomization.yaml": []byte("resources:\n  - agent.yaml\n  - gitops.yaml\n"),
		"agents/agent-manager/agent.yaml":         []byte(ToYAML(BuildOCIRepository("kagent", f.svc.cfg.Compose))),
		"agents/agent-manager/gitops.yaml":        []byte(ToYAML(BuildHelmRelease("gitops", "kagent", values, f.svc.cfg.Compose))),
	})
	return f, fake, context.Background()
}

// fromGit gives f the Kustomization flux-system/agents, which builds ./agents
// of giantswarm/fleet on main and has recorded no inventory yet (listIn adds
// to it), and the caller a GitHub grant whose remote is the returned fake,
// with no branch yet.
func fromGit(t *testing.T, f *fixture, prune bool) *forgetest.Remote {
	t.Helper()
	fake := forgetest.NewRemote()
	f.svc.cfg.GitHub = func(token string) (GitHubRemote, error) {
		require.Equal(t, "ghu_person", token)
		return fake, nil
	}
	f.svc.cfg.GitHubUser = func(context.Context) (*GitHubUserAccessToken, error) {
		return &GitHubUserAccessToken{Login: "jane", Token: "ghu_person", App: "agent-manager"}, nil // #nosec G101 -- fixture grant
	}
	mustCreate(t, f, ksGVR, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kustomize.toolkit.fluxcd.io/v1", "kind": "Kustomization",
		"metadata": map[string]any{"name": "agents", "namespace": "flux-system"},
		"spec":     map[string]any{"path": "./agents", "prune": prune, "sourceRef": map[string]any{"kind": "GitRepository", "name": "fleet"}},
	}})
	mustCreate(t, f, gitRepoGVR, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "source.toolkit.fluxcd.io/v1", "kind": "GitRepository",
		"metadata": map[string]any{"name": "fleet", "namespace": "flux-system"},
		"spec":     map[string]any{"url": "https://github.com/giantswarm/fleet", "ref": map[string]any{"branch": "main"}},
	}})
	return fake
}

func filesByPath(c *CommitResult) map[string]CommitFile {
	out := map[string]CommitFile{}
	for _, file := range c.Files {
		out[file.Path] = file
	}
	return out
}

func TestApplyDryRunWritesNothing(t *testing.T) {
	f := seeded(t)
	ctx := context.Background()
	dry := WriteOptions{DryRun: true}

	res, err := f.svc.Create(ctx, Spec{Name: "sre", ModelConfig: "default-model-config", Toolset: []string{"preset:read-only"}, WriteOptions: dry})
	require.NoError(t, err)
	assert.True(t, res.DryRun)
	assert.Equal(t, ModeApply, res.Mode)
	assert.True(t, res.Created.HelmRelease)
	assert.Contains(t, res.Manifests.HelmRelease, "name: sre")
	_, err = f.svc.Get(ctx, In(""), "sre")
	assert.ErrorIs(t, err, ErrNotFound, "a dry run creates nothing")

	upd, err := f.svc.Update(ctx, Update{Name: "verifier", Description: str("new"), WriteOptions: dry})
	require.NoError(t, err)
	assert.Equal(t, []string{"agent.description"}, upd.Changed)
	got, err := f.svc.Get(ctx, In(""), "verifier")
	require.NoError(t, err)
	assert.NotEqual(t, "new", got.Values["agent"].(map[string]any)["description"], "a dry run changes nothing")

	del, err := f.svc.Delete(ctx, In(""), "verifier", false, "", dry)
	require.NoError(t, err)
	assert.True(t, del.HelmReleaseDeleted)
	assert.True(t, del.OCIRepositoryDeleted)
	_, err = f.svc.Get(ctx, In(""), "verifier")
	require.NoError(t, err, "a dry run deletes nothing")
}

func TestModeArguments(t *testing.T) {
	f := seeded(t)
	ctx := context.Background()
	spec := Spec{Name: "sre", ModelConfig: "default-model-config", Toolset: []string{"preset:read-only"}}

	spec.WriteOptions = WriteOptions{Mode: "push"}
	_, err := f.svc.Create(ctx, spec)
	assert.ErrorIs(t, err, ErrInvalid)
	spec.WriteOptions = WriteOptions{Repository: "giantswarm/fleet", Branch: "main"}
	_, err = f.svc.Create(ctx, spec)
	assert.ErrorIs(t, err, ErrInvalid, "a commit target without mode commit")
	spec.WriteOptions = WriteOptions{Mode: ModeCommit}
	_, err = f.svc.Create(ctx, spec)
	assert.ErrorIs(t, err, ErrUnsupported, "commit mode without the GitHub pin")
	assert.False(t, f.svc.Info(ctx).Capabilities["commit"])

	// The dry runs check the mode the same way.
	spec.WriteOptions = WriteOptions{Mode: "push"}
	_, err = f.svc.ValidateCreate(ctx, spec)
	assert.ErrorIs(t, err, ErrInvalid)
	spec.WriteOptions = WriteOptions{Mode: ModeCommit}
	_, err = f.svc.ValidateCreate(ctx, spec)
	assert.ErrorIs(t, err, ErrUnsupported)
	_, err = f.svc.ValidateUpdate(ctx, Update{Name: "verifier", Description: str("x"), WriteOptions: WriteOptions{Mode: "push"}})
	assert.ErrorIs(t, err, ErrInvalid)
	_, err = f.svc.ValidateUpdate(ctx, Update{Name: "verifier", Description: str("x"), WriteOptions: WriteOptions{Mode: ModeCommit}})
	assert.ErrorIs(t, err, ErrUnsupported)
}

func TestCommitCreateOpensThePullRequestAsThePerson(t *testing.T) {
	f, fake, ctx := gitOpsFixture(t, true)
	assert.True(t, f.svc.Info(ctx).Capabilities["commit"])
	spec := Spec{Name: "sre", ModelConfig: "default-model-config", Toolset: []string{"preset:read-only"}, WriteOptions: WriteOptions{Mode: ModeCommit, DryRun: true}}

	dry, err := f.svc.Create(ctx, spec)
	require.NoError(t, err)
	require.NotNil(t, dry.Commit)
	assert.Equal(t, "giantswarm/fleet", dry.Commit.Repository)
	assert.Equal(t, "main", dry.Commit.Base)
	assert.Equal(t, "agents/agent-manager", dry.Commit.Directory)
	assert.Equal(t, "flux-system/agents", dry.Commit.Kustomization)
	assert.True(t, strings.HasPrefix(dry.Commit.Branch, "agent-manager/create-kagent-sre_"), dry.Commit.Branch)
	assert.Empty(t, dry.Commit.PullRequest)
	files := filesByPath(dry.Commit)
	assert.Equal(t, "add", files["agents/agent-manager/sre.yaml"].Action)
	assert.Equal(t, dry.Manifests.HelmRelease, files["agents/agent-manager/sre.yaml"].Content, "the file is the dry run's manifest")
	assert.Equal(t, "unchanged", files["agents/agent-manager/agent.yaml"].Action, "the directory's chart source stays")
	assert.Equal(t, "update", files["agents/agent-manager/kustomization.yaml"].Action)
	assert.Empty(t, fake.PullRequests(), "a dry run opens nothing")

	spec.DryRun = false
	res, err := f.svc.Create(ctx, spec)
	require.NoError(t, err)
	require.Len(t, fake.PullRequests(), 1)
	pr := fake.PullRequests()[0]
	assert.Equal(t, pr.URL, res.Commit.PullRequest)
	assert.Equal(t, "jane", res.Commit.Author)
	assert.Equal(t, "feat(agents): add agent sre in kagent", pr.Title)
	assert.Contains(t, pr.Body, "@jane")
	assert.True(t, strings.HasPrefix(pr.Head, "agent-manager/create-kagent-sre_"), pr.Head)
	assert.Equal(t, pr.Head, res.Commit.Branch)
	head := fake.Files(fleetRepo, pr.Head)
	assert.Equal(t, dry.Manifests.HelmRelease, string(head["agents/agent-manager/sre.yaml"]))
	assert.Contains(t, string(head["agents/agent-manager/kustomization.yaml"]), "sre.yaml")
	assert.Equal(t, ManagedGitOps, res.Agent.Managed)
	_, err = f.svc.Get(ctx, In(""), "sre")
	assert.ErrorIs(t, err, ErrNotFound, "commit mode writes nothing live")
}

func TestCommitNeedsTheGitHubGrantAndATarget(t *testing.T) {
	f, _, ctx := gitOpsFixture(t, true)
	spec := Spec{Name: "sre", ModelConfig: "default-model-config", Toolset: []string{"preset:read-only"}, WriteOptions: WriteOptions{Mode: ModeCommit}}

	granted := f.svc.cfg.GitHubUser
	f.svc.cfg.GitHubUser = func(context.Context) (*GitHubUserAccessToken, error) {
		return nil, &GrantRequiredError{Apps: []string{"agent-manager"}, Reason: "grant it (core_auth_login app=agent-manager)"}
	}
	_, err := f.svc.Create(ctx, spec)
	_, isGrant := errors.AsType[*GrantRequiredError](err)
	require.True(t, isGrant, "%v", err)
	assert.Contains(t, err.Error(), "core_auth_login app=agent-manager")
	f.svc.cfg.GitHubUser = nil
	_, err = f.svc.Create(ctx, spec)
	require.ErrorIs(t, err, ErrUnsupported, "commit mode without the grant exchange")
	f.svc.cfg.GitHubUser = granted

	spec.Namespace = "tenant"
	_, err = f.svc.Create(ctx, spec)
	require.Error(t, err)
	mustCreate(t, f, mcGVR, modelConfig("tenant", "default-model-config", "Anthropic", "m"))
	_, err = f.svc.Create(ctx, spec)
	require.ErrorIs(t, err, ErrInvalid, "no Kustomization owns tenant")
	assert.Contains(t, err.Error(), "repository, branch and path")

	spec.Repository, spec.Branch, spec.Path = "giantswarm/fleet", "main", "tenants"
	spec.DryRun = true
	res, err := f.svc.Create(ctx, spec)
	require.NoError(t, err)
	assert.Equal(t, "tenants/agent-manager", res.Commit.Directory)
	files := filesByPath(res.Commit)
	assert.Equal(t, "add", files["tenants/agent-manager/agent.yaml"].Action, "a namespace without a chart source gets one")
	assert.Equal(t, "add", files["tenants/agent-manager/sre.yaml"].Action)

	spec.Name, spec.Namespace = "agent", ""
	spec.Repository, spec.Branch, spec.Path = "", "", ""
	_, err = f.svc.Create(ctx, spec)
	assert.ErrorIs(t, err, ErrInvalid, "an agent named like the chart source")
}

// The organization pay: its namespace, and its content path in the
// installation's repository, where the organizations commit mode writes its
// contents.
const (
	orgNS      = "agents-pay-x7k2q"
	orgContent = "agent-platform/organizations/pay"
)

var orgRepo = forge.Repository{Owner: "giantswarm", Name: "mc-config"}

// organizationFixture is gitOpsFixture with the organization namespace orgNS,
// its model config "own", and the organizations commit mode, which finds
// orgContent of orgRepo on main for orgNS. The namespace has no agent chart
// source, and orgRepo no branch yet.
func organizationFixture(t *testing.T) (*fixture, *forgetest.Remote, context.Context) {
	t.Helper()
	f, fake, ctx := gitOpsFixture(t, true)
	withTenants(f, &fakeTenants{namespaces: []string{orgNS}, owners: map[string]string{orgNS: "pay"}})
	mustCreate(t, f, mcGVR, modelConfig(orgNS, "own", "Anthropic", "claude-sonnet-4-6"))
	f.svc.cfg.OrganizationContent = func(_ context.Context, ns string) (OrganizationNamespace, bool, error) {
		return OrganizationNamespace{Content: provenance.Location{Repository: orgRepo, Branch: "main", Directory: orgContent}}, ns == orgNS, nil
	}
	return f, fake, ctx
}

// An organization's first agent goes to the organization's content path, where
// the organization tools commit its contents: no chart source, agent release or
// Namespace of its namespace is applied from git yet. The organization's
// Kustomization cannot apply a chart source, so the namespace must have
// agent-platform-operator's live one. The content path is a target that
// agent-manager finds: a target the caller names must be that one, and
// another is refused naming it. The Kustomization that applies the
// namespace's chart source wins over the content path.
func TestCommitCreatePutsAnOrganizationsFirstAgentInItsContentPath(t *testing.T) {
	f, fake, ctx := organizationFixture(t)
	fake.AddBranch(orgRepo, "main", map[string][]byte{orgContent + "/kustomization.yaml": []byte("resources: []\n")})
	spec := Spec{Location: In(orgNS), Name: "sre", ModelConfig: "own", Toolset: []string{"preset:read-only"}, WriteOptions: WriteOptions{Mode: ModeCommit, DryRun: true}}

	_, err := f.svc.Create(ctx, spec)
	require.ErrorIs(t, err, ErrConflict, "no chart source of agent-platform-operator yet")
	assert.Contains(t, err.Error(), "agent-platform-operator")
	mustCreate(t, f, ociGVR, ociRepository(orgNS, DefaultChartSemver))

	dry, err := f.svc.Create(ctx, spec)
	require.NoError(t, err)
	assert.Equal(t, "giantswarm/mc-config", dry.Commit.Repository)
	assert.Equal(t, "main", dry.Commit.Base)
	assert.Equal(t, "agent-platform/organizations/pay/agent-manager", dry.Commit.Directory)
	files := filesByPath(dry.Commit)
	assert.Equal(t, "add", files["agent-platform/organizations/pay/agent-manager/sre.yaml"].Action)
	assert.NotContains(t, files, "agent-platform/organizations/pay/agent-manager/agent.yaml", "the content path takes no chart source")
	assert.Equal(t, "update", files["agent-platform/organizations/pay/kustomization.yaml"].Action)
	assert.Contains(t, files["agent-platform/organizations/pay/kustomization.yaml"].Content, "agent-manager", "the content path lists the agent's directory")
	assert.Empty(t, fake.PullRequests(), "a dry run opens nothing")

	spec.DryRun = false
	res, err := f.svc.Create(ctx, spec)
	require.NoError(t, err)
	require.Len(t, fake.PullRequests(), 1)
	assert.Equal(t, res.Commit.PullRequest, fake.PullRequests()[0].URL)
	head := fake.Files(orgRepo, fake.PullRequests()[0].Head)
	assert.Equal(t, res.Manifests.HelmRelease, string(head["agent-platform/organizations/pay/agent-manager/sre.yaml"]))
	assert.Contains(t, string(head["agent-platform/organizations/pay/kustomization.yaml"]), "agent-manager")

	spec.DryRun = true
	spec.Repository, spec.Branch, spec.Path = "giantswarm/fleet", "main", "tenants"
	_, err = f.svc.Create(ctx, spec)
	require.ErrorIs(t, err, ErrConflict, "a target other than the content path")
	assert.Contains(t, err.Error(), `repository giantswarm/mc-config, branch main, path "agent-platform/organizations/pay"`)
	spec.Repository, spec.Branch, spec.Path = "giantswarm/mc-config", "main", orgContent
	dry, err = f.svc.Create(ctx, spec)
	require.NoError(t, err)
	assert.Equal(t, "agent-platform/organizations/pay/agent-manager", dry.Commit.Directory, "the content path, named by the caller")
	assert.NotContains(t, filesByPath(dry.Commit), "agent-platform/organizations/pay/agent-manager/agent.yaml", "the content path takes no chart source")
	assert.Len(t, fake.PullRequests(), 1, "a refused create opens nothing")

	src, err := f.dyn.Resource(ociGVR).Namespace(orgNS).Get(ctx, "agent", metav1.GetOptions{})
	require.NoError(t, err)
	src.SetLabels(map[string]string{KustomizationNameLabel: "agents", KustomizationNamespaceLabel: "flux-system"})
	_, err = f.dyn.Resource(ociGVR).Namespace(orgNS).Update(ctx, src, metav1.UpdateOptions{})
	require.NoError(t, err)
	listIn(t, f, "flux-system", "agents", sourceID(orgNS))
	spec.Repository, spec.Branch, spec.Path = "", "", ""
	dry, err = f.svc.Create(ctx, spec)
	require.NoError(t, err)
	assert.Equal(t, "giantswarm/fleet", dry.Commit.Repository, "the Kustomization of the chart source wins")
	assert.Equal(t, "agents/agent-manager", dry.Commit.Directory)
}

// Once an organization's first agent merged, its release carries the Flux
// labels of the organization's own Kustomization: agent-platform-operator's,
// in its Flux namespace, named after the organization namespace. A caller who
// can read it gets its target. An organization's members may not read it:
// create, update and delete in mode commit then go to the content path that
// Kustomization builds from, as the first agent did, with no chart source file
// and no Kustomization named in the answer; such an update keeps the rule of
// before giantswarm/agent-manager#532 and does not compare the namespace of the
// release's file. A refused read of a Kustomization of another name stays
// forbidden.
func TestCommitInAnOrganizationGoesToItsContentPathWhenItsKustomizationCannotBeRead(t *testing.T) {
	f, fake, ctx := organizationFixture(t)
	const dir = orgContent + "/agent-manager"
	values := func(name string) map[string]any {
		return map[string]any{"agent": map[string]any{"name": name}, "modelConfig": map[string]any{"name": "own"}, ToolsValuesKey: []any{"preset:read-only"}}
	}
	fake.AddBranch(orgRepo, "main", map[string][]byte{
		orgContent + "/kustomization.yaml": []byte("resources:\n  - agent-manager\n"),
		dir + "/kustomization.yaml":        []byte("resources:\n  - first.yaml\n"),
		dir + "/first.yaml":                []byte(ToYAML(BuildHelmRelease("first", orgNS, values("first"), f.svc.cfg.Compose))),
	})
	mustCreate(t, f, ociGVR, ociRepository(orgNS, DefaultChartSemver))
	mustCreate(t, f, hrGVR, helmRelease(orgNS, "first", values("first"), true, map[string]any{KustomizationNameLabel: orgNS, KustomizationNamespaceLabel: "flux-giantswarm"}))
	mustCreate(t, f, ksGVR, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kustomize.toolkit.fluxcd.io/v1", "kind": "Kustomization",
		"metadata": map[string]any{"name": orgNS, "namespace": "flux-giantswarm"},
		"spec":     map[string]any{"path": "./" + orgContent, "prune": true, "sourceRef": map[string]any{"kind": "GitRepository", "name": "fleet", "namespace": "flux-system"}},
		"status":   fluxInventory(releaseID(orgNS, "first")),
	}})
	dry := WriteOptions{Mode: ModeCommit, DryRun: true}
	create := Spec{Location: In(orgNS), Name: "second", ModelConfig: "own", Toolset: []string{"preset:read-only"}, WriteOptions: dry}

	created, err := f.svc.Create(ctx, create)
	require.NoError(t, err)
	assert.Equal(t, "flux-giantswarm/"+orgNS, created.Commit.Kustomization, "a caller who can read the Kustomization gets its target")

	// The release's file holds a second release of another namespace, in the
	// Kustomization's target and in the content path: the Kustomization lists
	// it and sets no spec.targetNamespace. A caller who reads the
	// Kustomization is refused, and a caller who may not read it is not (the
	// update below).
	otherNamespace := map[string][]byte{dir + "/first.yaml": []byte(ToYAML(BuildHelmRelease("first", "default", values("first"), f.svc.cfg.Compose)))}
	require.NoError(t, fake.Commit(ctx, fleetRepo, "main", "hand-made", otherNamespace))
	require.NoError(t, fake.Commit(ctx, orgRepo, "main", "hand-made", otherNamespace))
	listIn(t, f, "flux-giantswarm", orgNS, releaseID("default", "first"))
	_, err = f.svc.Update(ctx, Update{Location: In(orgNS), Name: "first", Description: str("reviews"), WriteOptions: dry})
	require.ErrorIs(t, err, ErrConflict)
	assert.Contains(t, err.Error(), dir+"/first.yaml in giantswarm/fleet")
	assert.Contains(t, err.Error(), "a second release")

	refuse(f, "get", ksGVR)
	created, err = f.svc.Create(ctx, create)
	require.NoError(t, err)
	assert.Equal(t, orgRepo.String(), created.Commit.Repository)
	assert.Equal(t, dir, created.Commit.Directory)
	assert.Empty(t, created.Commit.Kustomization)
	files := filesByPath(created.Commit)
	assert.Equal(t, "add", files[dir+"/second.yaml"].Action)
	assert.NotContains(t, files, dir+"/agent.yaml", "the content path takes no chart source")

	updated, err := f.svc.Update(ctx, Update{Location: In(orgNS), Name: "first", Description: str("reviews"), WriteOptions: dry})
	require.NoError(t, err)
	assert.Equal(t, orgRepo.String(), updated.Commit.Repository)
	assert.Equal(t, "update", filesByPath(updated.Commit)[dir+"/first.yaml"].Action)

	deleted, err := f.svc.Delete(ctx, In(orgNS), "first", false, "", dry)
	require.NoError(t, err)
	assert.Equal(t, orgRepo.String(), deleted.Commit.Repository)
	assert.Equal(t, "remove", filesByPath(deleted.Commit)[dir+"/first.yaml"].Action)
	assert.Empty(t, deleted.Commit.Kustomization)
	assert.Empty(t, deleted.Commit.LiveSteps, "no step by hand")

	mustCreate(t, f, hrGVR, helmRelease(orgNS, "elsewhere", values("elsewhere"), true, map[string]any{KustomizationNameLabel: "agents", KustomizationNamespaceLabel: "flux-giantswarm"}))
	_, err = f.svc.Update(ctx, Update{Location: In(orgNS), Name: "elsewhere", Description: str("x"), WriteOptions: dry})
	require.ErrorIs(t, err, ErrForbidden)
	assert.Contains(t, err.Error(), "get Kustomization flux-giantswarm/agents")
}

// The public namespace of the organization pay, and its public path in pay's
// content path.
const (
	pubNS   = "public-agents-pay"
	pubPath = orgContent + "/public"
)

// publicFixture is organizationFixture with pay's public namespace pubNS, its
// model config "own" and agent-platform-operator's chart source there; the
// organizations commit mode finds pubPath for pubNS. The content path and
// the public path start as create_organization leaves them.
func publicFixture(t *testing.T) (*fixture, *forgetest.Remote, context.Context) {
	t.Helper()
	f, fake, ctx := organizationFixture(t)
	withTenants(f, &fakeTenants{namespaces: []string{orgNS, pubNS}, owners: map[string]string{orgNS: "pay", pubNS: "pay"}, public: map[string]string{pubNS: "pay"}})
	f.svc.cfg.OrganizationContent = func(_ context.Context, ns string) (OrganizationNamespace, bool, error) {
		switch ns {
		case orgNS:
			return OrganizationNamespace{Content: provenance.Location{Repository: orgRepo, Branch: "main", Directory: orgContent}}, true, nil
		case pubNS:
			return OrganizationNamespace{Content: provenance.Location{Repository: orgRepo, Branch: "main", Directory: pubPath}, Public: true}, true, nil
		}
		return OrganizationNamespace{}, false, nil
	}
	mustCreate(t, f, mcGVR, modelConfig(pubNS, "own", "Anthropic", "claude-sonnet-4-6"))
	mustCreate(t, f, ociGVR, ociRepository(pubNS, DefaultChartSemver))
	fake.AddBranch(orgRepo, "main", map[string][]byte{
		orgContent + "/kustomization.yaml": []byte("resources: []\n"),
		pubPath + "/kustomization.yaml":    []byte("resources: []\n"),
	})
	return f, fake, ctx
}

// An agent of an organization's public namespace goes, in mode commit, to the
// organization's public path, found as the content path is found for the
// organization namespace: the public path itself while no Flux object of the
// namespace names a target, or when the caller may not read the
// Kustomization named after the namespace, and that Kustomization's target
// when the caller reads it. Its files land nowhere else: a target that the
// caller names is refused where agent-manager finds the public path, one
// that the Flux labels lead to is refused when it is not the public path,
// and so is a public namespace whose public path no organizations commit
// mode names. The public path takes no chart source:
// agent-platform-operator keeps it live. A public namespace that the
// configuration names is held to the same rules.
func TestCommitInAPublicNamespaceGoesToItsPublicPath(t *testing.T) {
	for _, configured := range []bool{false, true} {
		t.Run(fmt.Sprintf("configured=%v", configured), func(t *testing.T) {
			testCommitInAPublicNamespace(t, configured)
		})
	}
}

func testCommitInAPublicNamespace(t *testing.T, configured bool) {
	f, fake, ctx := publicFixture(t)
	if configured {
		f.svc.cfg.ManagedNamespaces = append(f.svc.cfg.ManagedNamespaces, pubNS)
	}
	dry := WriteOptions{Mode: ModeCommit, DryRun: true}
	create := Spec{Location: In(pubNS), Name: "sre", ModelConfig: "own", Toolset: []string{"preset:read-only"}, WriteOptions: dry}

	first, err := f.svc.Create(ctx, create)
	require.NoError(t, err)
	assert.Equal(t, orgRepo.String(), first.Commit.Repository)
	assert.Equal(t, pubPath+"/agent-manager", first.Commit.Directory, "the first public agent goes to the public path")
	assert.Empty(t, first.Commit.Kustomization)
	files := filesByPath(first.Commit)
	assert.Equal(t, "add", files[pubPath+"/agent-manager/sre.yaml"].Action)
	assert.Contains(t, files[pubPath+"/kustomization.yaml"].Content, "agent-manager", "the public path lists the agent's directory")
	assert.NotContains(t, files, pubPath+"/agent-manager/agent.yaml", "the public path takes no chart source")

	named := create
	named.Repository, named.Branch, named.Path = orgRepo.String(), "main", pubPath
	got, err := f.svc.Create(ctx, named)
	require.NoError(t, err)
	assert.Equal(t, pubPath+"/agent-manager", got.Commit.Directory, "the public path, named by the caller")
	assert.NotContains(t, filesByPath(got.Commit), pubPath+"/agent-manager/agent.yaml", "the public path takes no chart source")
	require.NoError(t, f.dyn.Resource(ociGVR).Namespace(pubNS).Delete(ctx, "agent", metav1.DeleteOptions{}))
	_, err = f.svc.Create(ctx, named)
	require.ErrorIs(t, err, ErrConflict, "no chart source of agent-platform-operator yet")
	assert.Contains(t, err.Error(), "agent-platform-operator")
	mustCreate(t, f, ociGVR, ociRepository(pubNS, DefaultChartSemver))
	for _, elsewhere := range []WriteOptions{
		{Repository: orgRepo.String(), Branch: "main", Path: orgContent},
		{Repository: orgRepo.String(), Branch: "staging", Path: pubPath},
		{Repository: fleetRepo.String(), Branch: "main", Path: pubPath},
	} {
		named.Repository, named.Branch, named.Path = elsewhere.Repository, elsewhere.Branch, elsewhere.Path
		_, err = f.svc.Create(ctx, named)
		require.ErrorIs(t, err, ErrConflict, "%+v", elsewhere)
		assert.Contains(t, err.Error(), `agent-manager finds the commit target of this write itself: repository giantswarm/mc-config, branch main, path "`+pubPath+`"`)
	}

	// A merged public agent's release carries the labels of the Kustomization
	// named after the public namespace.
	values := map[string]any{"agent": map[string]any{"name": "first"}, "modelConfig": map[string]any{"name": "own"}, ToolsValuesKey: []any{"preset:read-only"}}
	require.NoError(t, fake.Commit(ctx, orgRepo, "main", "first public agent", map[string][]byte{
		pubPath + "/kustomization.yaml":               []byte("resources:\n  - agent-manager\n"),
		pubPath + "/agent-manager/kustomization.yaml": []byte("resources:\n  - first.yaml\n"),
		pubPath + "/agent-manager/first.yaml":         []byte(ToYAML(BuildHelmRelease("first", pubNS, values, f.svc.cfg.Compose))),
	}))
	mustCreate(t, f, hrGVR, helmRelease(pubNS, "first", values, true, map[string]any{KustomizationNameLabel: pubNS, KustomizationNamespaceLabel: "flux-giantswarm"}))
	mustCreate(t, f, gitRepoGVR, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "source.toolkit.fluxcd.io/v1", "kind": "GitRepository",
		"metadata": map[string]any{"name": "mc-config", "namespace": "flux-giantswarm"},
		"spec":     map[string]any{"url": "https://github.com/giantswarm/mc-config", "ref": map[string]any{"branch": "main"}},
	}})
	publicKustomization := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kustomize.toolkit.fluxcd.io/v1", "kind": "Kustomization",
		"metadata": map[string]any{"name": pubNS, "namespace": "flux-giantswarm"},
		"spec":     map[string]any{"path": "./" + pubPath, "prune": true, "sourceRef": map[string]any{"kind": "GitRepository", "name": "mc-config"}},
		"status":   fluxInventory(releaseID(pubNS, "first")),
	}}
	mustCreate(t, f, ksGVR, publicKustomization)
	update := Update{Location: In(pubNS), Name: "first", Description: str("shared"), WriteOptions: dry}
	updated, err := f.svc.Update(ctx, update)
	require.NoError(t, err)
	assert.Equal(t, "flux-giantswarm/"+pubNS, updated.Commit.Kustomization, "a caller who reads the public Kustomization gets its target")
	assert.Equal(t, "update", filesByPath(updated.Commit)[pubPath+"/agent-manager/first.yaml"].Action)

	// The Flux labels lead to the content path: refused.
	require.NoError(t, unstructured.SetNestedField(publicKustomization.Object, "./"+orgContent, "spec", "path"))
	_, err = f.dyn.Resource(ksGVR).Namespace("flux-giantswarm").Update(ctx, publicKustomization, metav1.UpdateOptions{})
	require.NoError(t, err)
	_, err = f.svc.Update(ctx, update)
	require.ErrorIs(t, err, ErrConflict)
	assert.Contains(t, err.Error(), "The Flux labels of its objects lead to "+orgContent+" of giantswarm/mc-config on main, another target")
	_, err = f.svc.Delete(ctx, In(pubNS), "first", false, "", dry)
	require.ErrorIs(t, err, ErrConflict)

	refuse(f, "get", ksGVR)
	updated, err = f.svc.Update(ctx, update)
	require.NoError(t, err)
	assert.Equal(t, pubPath+"/agent-manager", updated.Commit.Directory, "the public path, when the caller may not read its Kustomization")
	assert.Empty(t, updated.Commit.Kustomization)
	deleted, err := f.svc.Delete(ctx, In(pubNS), "first", false, "", dry)
	require.NoError(t, err)
	assert.Equal(t, "remove", filesByPath(deleted.Commit)[pubPath+"/agent-manager/first.yaml"].Action)

	// Without the organizations commit mode no target is the public path.
	f.svc.cfg.OrganizationContent = nil
	named.Repository, named.Branch, named.Path = orgRepo.String(), "main", pubPath
	for _, spec := range []Spec{create, named} {
		_, err = f.svc.Create(ctx, spec)
		require.ErrorIs(t, err, ErrUnsupported, "no organizations commit mode names the public path (target named: %v)", spec.Repository != "")
	}
	_, err = f.svc.Update(ctx, update)
	require.ErrorIs(t, err, ErrUnsupported)
	assert.Empty(t, fake.PullRequests())
}

// delete_agent of the last agent in a target path without a kustomization.yaml,
// whose kustomization Flux generates, keeps the path with a .gitkeep: git
// keeps no empty directory, and the Kustomization that builds the path would
// fail on a path that does not exist before it prunes the agent's HelmRelease
// (giantswarm/agent-manager#502 items 3, 4 and 5). Every target keeps its
// path: an organization's content path, found when the caller may not read the
// organization's Kustomization and when that Kustomization, which the caller
// reads, builds it; the path of another Kustomization that applies the agent;
// and a path the caller names. A path with a kustomization.yaml, a .gitkeep
// that git carries already, an agent-manager directory that keeps another
// agent, and the repository's root, which no merge removes, get no new
// .gitkeep. A path whose kustomization.yml lists agent-manager's directory
// loses the entry with the directory, as a kustomization.yaml does
// (giantswarm/agent-manager#502 item 2).
// A path whose kustomization.yaml does not list the directory, which the
// delete therefore leaves as it is, does not refuse the delete on the branch
// that it commits to: the delete empties agent-manager's directory, and
// leaves nothing there for Flux to apply (giantswarm/agent-manager#573).
func TestCommitDeleteOfTheLastAgentKeepsItsTargetPath(t *testing.T) {
	const otherPath = "clusters/other"
	const contentDir = orgContent + "/agent-manager"
	for _, tc := range []struct {
		name string
		// target is how the delete finds its target: "refused", the
		// organization's Kustomization, which the caller may not read (its
		// content path); "own", that Kustomization, read; "other", another
		// Kustomization, read, which builds otherPath; "root", another
		// Kustomization, read, which builds the repository's root; "named", the
		// content path, which the caller names.
		target string
		more   map[string][]byte
		added  bool
		// unlisted is the target path's kustomization file that loses the
		// directory's entry, empty for none.
		unlisted string
	}{
		{"content path, its Kustomization refused", "refused", nil, true, ""},
		{"content path, its Kustomization read", "own", nil, true, ""},
		{"another Kustomization's path", "other", nil, true, ""},
		{"a path the caller names", "named", nil, true, ""},
		{"the repository's root, which no merge removes", "root", map[string][]byte{"README.md": []byte("fleet\n")}, false, ""},
		{"content path with a kustomization.yaml", "refused", map[string][]byte{orgContent + "/kustomization.yaml": []byte("resources:\n  - agent-manager\n")}, false, orgContent + "/kustomization.yaml"},
		{"content path with a kustomization.yaml that does not list the directory", "refused", map[string][]byte{orgContent + "/kustomization.yaml": []byte("resources: []\n")}, false, ""},
		{"content path with a .gitkeep", "refused", map[string][]byte{orgContent + "/.gitkeep": []byte("\n")}, false, ""},
		{"content path with another agent", "refused", map[string][]byte{
			contentDir + "/kustomization.yaml": []byte("resources:\n  - first.yaml\n  - second.yaml\n"),
			contentDir + "/second.yaml":        []byte("kind: HelmRelease\n"),
		}, false, ""},
		{"content path with a kustomization.yml that lists the directory", "refused", map[string][]byte{orgContent + "/kustomization.yml": []byte("resources:\n  - agent-manager\n")}, false, orgContent + "/kustomization.yml"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target, ks := orgContent, orgNS
			switch tc.target {
			case "other":
				target, ks = otherPath, "other"
			case "root":
				target, ks = "", "root"
			}
			dir, marker := path.Join(target, "agent-manager"), path.Join(target, ".gitkeep")
			f, fake, ctx := organizationFixture(t)
			values := map[string]any{"agent": map[string]any{"name": "first"}, "modelConfig": map[string]any{"name": "own"}, ToolsValuesKey: []any{"preset:read-only"}}
			base := map[string][]byte{
				dir + "/kustomization.yaml": []byte("resources:\n  - first.yaml\n"),
				dir + "/first.yaml":         []byte(ToYAML(BuildHelmRelease("first", orgNS, values, f.svc.cfg.Compose))),
			}
			maps.Copy(base, tc.more)
			fake.AddBranch(orgRepo, "main", base)
			mustCreate(t, f, ociGVR, ociRepository(orgNS, DefaultChartSemver))
			labels := map[string]any{KustomizationNameLabel: ks, KustomizationNamespaceLabel: "flux-giantswarm"}
			if tc.target == "named" {
				// agent-manager takes the caller's target where it finds
				// none: no Kustomization applies this release.
				labels = nil
			}
			mustCreate(t, f, hrGVR, helmRelease(orgNS, "first", values, true, labels))
			switch tc.target {
			case "own", "other", "root":
				mustCreate(t, f, gitRepoGVR, &unstructured.Unstructured{Object: map[string]any{
					"apiVersion": "source.toolkit.fluxcd.io/v1", "kind": "GitRepository",
					"metadata": map[string]any{"name": "mc-config", "namespace": "flux-giantswarm"},
					"spec":     map[string]any{"url": "https://github.com/giantswarm/mc-config", "ref": map[string]any{"branch": "main"}},
				}})
				mustCreate(t, f, ksGVR, &unstructured.Unstructured{Object: map[string]any{
					"apiVersion": "kustomize.toolkit.fluxcd.io/v1", "kind": "Kustomization",
					"metadata": map[string]any{"name": ks, "namespace": "flux-giantswarm"},
					"spec":     map[string]any{"path": "./" + target, "prune": true, "sourceRef": map[string]any{"kind": "GitRepository", "name": "mc-config"}},
					"status":   fluxInventory(releaseID(orgNS, "first")),
				}})
			default:
				refuse(f, "get", ksGVR)
			}
			w := WriteOptions{Mode: ModeCommit}
			if tc.target == "named" {
				w.Repository, w.Branch, w.Path = orgRepo.Owner+"/"+orgRepo.Name, "main", orgContent
			}

			dryRun := w
			dryRun.DryRun = true
			dry, err := f.svc.Delete(ctx, In(orgNS), "first", false, "", dryRun)
			require.NoError(t, err)
			assert.Equal(t, dir, dry.Commit.Directory, "the target is the case's path")
			assert.Equal(t, tc.target != "refused" && tc.target != "named", dry.Commit.Kustomization != "", "the target is found as the case says")
			assert.Equal(t, "remove", filesByPath(dry.Commit)[dir+"/first.yaml"].Action)
			_, dryMarker := filesByPath(dry.Commit)[marker]
			assert.Equal(t, tc.added, dryMarker, "a dry run shows the .gitkeep the pull request adds")

			res, err := f.svc.Delete(ctx, In(orgNS), "first", false, "", w)
			require.NoError(t, err)
			require.Len(t, fake.PullRequests(), 1)
			head := fake.Files(orgRepo, fake.PullRequests()[0].Head)
			_, kept := head[dir+"/first.yaml"]
			assert.False(t, kept, "the agent's file goes")
			assert.True(t, slices.ContainsFunc(slices.Collect(maps.Keys(head)), func(p string) bool { return target == "" || strings.HasPrefix(p, target+"/") }), "the target's path stays in git")
			_, added := filesByPath(res.Commit)[marker]
			assert.Equal(t, tc.added, added, "the .gitkeep is added only when the path would go and git lacks it")
			if tc.added {
				assert.Equal(t, "add", filesByPath(res.Commit)[marker].Action)
				assert.Contains(t, head, marker)
			}
			if tc.unlisted != "" {
				listed, err := layout.Resources(head[tc.unlisted])
				require.NoError(t, err)
				assert.NotContains(t, listed, "agent-manager", "%s no longer lists the directory", tc.unlisted)
				assert.NotContains(t, head, dir+"/kustomization.yaml", "the directory goes with its last file")
			}
		})
	}
}

// An agent write in mode commit whose target path, the directory above
// agent-manager's, has a kustomization.yml or a Kustomization and no
// kustomization.yaml lists the directory in that file (giantswarm/agent-manager#502
// item 2): one that lists it already, read as Kustomize reads it (as
// "./agent-manager/", "agent-manager/." or through a YAML alias), stays as it
// is; one that does not gains the entry, in its last resources key. Neither
// gets a kustomization.yaml beside it. So is agent-manager's directory with a
// kustomization file of another name: the write lists its file there. A path
// with two kustomization files is refused: Kustomize refuses it, and nothing
// is written. An organization's public path is held to the same rule.
func TestCommitChecksATargetPathWithAKustomizationFileOfAnotherName(t *testing.T) {
	for _, tc := range []struct {
		name   string
		public bool
		// files change the target path's files on the base branch: a path
		// below it and its content, "" to remove the file.
		files map[string]string
		// kustomization is the file below the target path that lists the
		// write's files, and edited whether the write changes it.
		kustomization string
		edited        bool
		// refused is the answer, "" when the write goes on.
		refused string
	}{
		{"kustomization.yml without the directory", false, map[string]string{"kustomization.yaml": "", "kustomization.yml": "resources:\n  - apps.yaml\n"}, "kustomization.yml", true, ""},
		{"Kustomization without the directory", false, map[string]string{"kustomization.yaml": "", "Kustomization": "resources:\n  - apps.yaml\n"}, "Kustomization", true, ""},
		{"kustomization.yml that lists the directory", false, map[string]string{"kustomization.yaml": "", "kustomization.yml": "resources:\n  - apps.yaml\n  - ./agent-manager/\n"}, "kustomization.yml", false, ""},
		{"kustomization.yml that lists agent-manager/.", false, map[string]string{"kustomization.yaml": "", "kustomization.yml": "resources:\n  - agent-manager/.\n"}, "kustomization.yml", false, ""},
		{"kustomization.yml that lists the directory through an alias", false, map[string]string{"kustomization.yaml": "", "kustomization.yml": "metadata:\n  name: &dir agent-manager\nresources:\n  - *dir\n"}, "kustomization.yml", false, ""},
		{"kustomization.yml whose last resources key does not list the directory", false, map[string]string{"kustomization.yaml": "", "kustomization.yml": "resources:\n  - agent-manager\nresources:\n  - apps.yaml\n"}, "kustomization.yml", true, ""},
		{"two kustomization files", false, map[string]string{"kustomization.yml": "resources:\n  - agent-manager\n"}, "", false, "conflict: multiple kustomization files: directory \"agents\" in giantswarm/fleet contains agents/kustomization.yaml, agents/kustomization.yml: Kustomize refuses a directory with more than one kustomization file, so Flux would apply nothing of it. Keep one, then call again; nothing was written"},
		{"agent-manager's directory with a kustomization.yml", false, map[string]string{"agent-manager/kustomization.yaml": "", "agent-manager/kustomization.yml": "resources:\n  - agent.yaml\n  - gitops.yaml\n"}, "agent-manager/kustomization.yml", true, ""},
		{"a public path's kustomization.yml without the directory", true, map[string]string{"kustomization.yaml": "", "kustomization.yml": "resources: []\n"}, "kustomization.yml", true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setup := func(t *testing.T) (*fixture, *forgetest.Remote, context.Context) { return gitOpsFixture(t, true) }
			repo, target := fleetRepo, "agents"
			spec := Spec{Name: "sre", ModelConfig: "default-model-config", Toolset: []string{"preset:read-only"}, WriteOptions: WriteOptions{Mode: ModeCommit}}
			if tc.public {
				setup, repo, target = publicFixture, orgRepo, pubPath
				spec.Location, spec.ModelConfig = In(pubNS), "own"
			}
			f, fake, ctx := setup(t)
			files := map[string][]byte{}
			for name, content := range tc.files {
				files[target+"/"+name] = nil
				if content != "" {
					files[target+"/"+name] = []byte(content)
				}
			}
			require.NoError(t, fake.Commit(ctx, repo, "main", "kustomization files", files))
			base := fake.Files(repo, "main")

			res, err := f.svc.Create(ctx, spec)
			if tc.refused != "" {
				require.ErrorIs(t, err, ErrConflict)
				assert.Equal(t, tc.refused, err.Error())
				assert.Empty(t, fake.PullRequests())
				return
			}
			require.NoError(t, err)
			require.Len(t, fake.PullRequests(), 1)
			head := fake.Files(repo, fake.PullRequests()[0].Head)
			assert.Equal(t, res.Manifests.HelmRelease, string(head[target+"/agent-manager/sre.yaml"]))
			p := target + "/" + tc.kustomization
			listed, err := layout.Resources(head[p])
			require.NoError(t, err)
			entry := "agent-manager"
			if path.Dir(tc.kustomization) == "agent-manager" {
				entry = "sre.yaml"
			}
			assert.True(t, slices.ContainsFunc(listed, func(r string) bool { return path.Clean(r) == entry }), "%s lists %s as Kustomize reads it", p, entry)
			if !tc.edited {
				assert.Equal(t, string(base[p]), string(head[p]), "%s stays as it is", p)
			}
			assert.NotContains(t, head, path.Join(path.Dir(p), "kustomization.yaml"), "no second kustomization file")
		})
	}
}

func TestApplyRefusesAGitOpsOwnedReleaseNamingTheTarget(t *testing.T) {
	f, _, ctx := gitOpsFixture(t, true)
	_, err := f.svc.Update(ctx, Update{Name: "gitops", Description: str("x")})
	require.ErrorIs(t, err, ErrGitOpsOwned)
	assert.Contains(t, err.Error(), "mode commit")
	assert.Contains(t, err.Error(), "giantswarm/fleet, directory agents/agent-manager on main")
	_, err = f.svc.Delete(ctx, In(""), "gitops", true, "", WriteOptions{})
	assert.ErrorIs(t, err, ErrGitOpsOwned)
}

func TestCommitRefusesAPlatformOwnedRelease(t *testing.T) {
	f, fake, ctx := gitOpsFixture(t, true)
	values := map[string]any{"agent": map[string]any{"name": "agent-manager-assistant"}, "modelConfig": map[string]any{"name": "default-model-config"}, ToolsValuesKey: []any{"preset:agent-platform"}}
	mustCreate(t, f, hrGVR, helmRelease("kagent", "agent-manager-assistant", values, true, map[string]any{PlatformManagedByLabel: PlatformManagedByValue, KustomizationNameLabel: "agents", KustomizationNamespaceLabel: "flux-system"}))
	commit := WriteOptions{Mode: ModeCommit}

	_, err := f.svc.Update(ctx, Update{Name: "agent-manager-assistant", Description: str("x"), WriteOptions: commit})
	require.ErrorIs(t, err, ErrConflict)
	assert.Contains(t, err.Error(), "ships with the Agent Platform")
	_, err = f.svc.ValidateUpdate(ctx, Update{Name: "agent-manager-assistant", Description: str("x"), WriteOptions: commit})
	require.ErrorIs(t, err, ErrConflict)
	_, err = f.svc.Delete(ctx, In(""), "agent-manager-assistant", false, "", commit)
	require.ErrorIs(t, err, ErrConflict)
	assert.Empty(t, fake.PullRequests())
}

func TestValidateUpdateFollowsTheWriteModesOwnershipRule(t *testing.T) {
	f, fake, ctx := gitOpsFixture(t, true)

	// Apply mode answers as update_agent would, force or not.
	_, err := f.svc.ValidateUpdate(ctx, Update{Name: "gitops", Description: str("reviews")})
	require.ErrorIs(t, err, ErrGitOpsOwned)
	assert.Contains(t, err.Error(), "mode commit")
	_, err = f.svc.ValidateUpdate(ctx, Update{Name: "gitops", Description: str("reviews"), Force: true})
	require.ErrorIs(t, err, ErrGitOpsOwned, "force never passes a GitOps-owned release, on the dry run as on the write")

	// Commit mode validates the change its pull request would carry: the
	// composed manifests, nothing written, no pull request opened.
	commit := WriteOptions{Mode: ModeCommit}
	dry, err := f.svc.ValidateUpdate(ctx, Update{Name: "gitops", Description: str("reviews"), WriteOptions: commit})
	require.NoError(t, err)
	assert.True(t, dry.Valid, dry.Errors)
	assert.Equal(t, "update", dry.Mode)
	assert.Contains(t, dry.Manifests.HelmRelease, "description: reviews")
	assert.Empty(t, fake.PullRequests(), "a dry run opens nothing")
	got, err := f.svc.Get(ctx, In(""), "gitops")
	require.NoError(t, err)
	assert.Equal(t, ManagedGitOps, got.Managed)
	_, described := got.Values["agent"].(map[string]any)["description"]
	assert.False(t, described, "a dry run changes nothing")

	// A violation comes back listed, as for a live release.
	dry, err = f.svc.ValidateUpdate(ctx, Update{Name: "gitops", Toolset: &[]string{"label:x=y"}, WriteOptions: commit})
	require.NoError(t, err)
	assert.False(t, dry.Valid)
	assert.Contains(t, strings.Join(dry.Errors, "\n"), "presets only")

	// The dry run needs no GitHub authorization: the pull request is the write's.
	dry, err = f.svc.ValidateUpdate(context.Background(), Update{Name: "gitops", Description: str("reviews"), WriteOptions: commit})
	require.NoError(t, err)
	assert.True(t, dry.Valid, dry.Errors)

	// A live release validates in commit mode too; the write refuses it with
	// its own conflict (TestCommitUpdateRewritesTheReleaseFile).
	dry, err = f.svc.ValidateUpdate(ctx, Update{Name: "verifier", Description: str("reviews"), WriteOptions: commit})
	require.NoError(t, err)
	assert.True(t, dry.Valid, dry.Errors)
}

func TestCommitUpdateRewritesTheReleaseFile(t *testing.T) {
	f, fake, ctx := gitOpsFixture(t, true)
	res, err := f.svc.Update(ctx, Update{Name: "gitops", Description: str("reviews"), WriteOptions: WriteOptions{Mode: ModeCommit}})
	require.NoError(t, err)
	assert.Equal(t, []string{"agent.description"}, res.Changed)
	require.Len(t, fake.PullRequests(), 1)
	assert.Equal(t, "chore(agents): update agent gitops in kagent", fake.PullRequests()[0].Title)
	head := fake.Files(fleetRepo, fake.PullRequests()[0].Head)
	assert.Equal(t, res.Manifests.HelmRelease, string(head["agents/agent-manager/gitops.yaml"]))
	assert.Contains(t, string(head["agents/agent-manager/gitops.yaml"]), "description: reviews")
	assert.Equal(t, "update", filesByPath(res.Commit)["agents/agent-manager/gitops.yaml"].Action)

	// A GitOps release defined elsewhere in the repository is refused.
	flux := map[string]any{KustomizationNameLabel: "agents", KustomizationNamespaceLabel: "flux-system"}
	mustCreate(t, f, hrGVR, helmRelease("kagent", "handmade", map[string]any{"agent": map[string]any{"name": "handmade"}}, true, flux))
	listIn(t, f, "flux-system", "agents", releaseID("kagent", "handmade"))
	_, err = f.svc.Update(ctx, Update{Name: "handmade", Description: str("x"), WriteOptions: WriteOptions{Mode: ModeCommit}})
	require.ErrorIs(t, err, ErrConflict)
	assert.Contains(t, err.Error(), "not in agent-manager's directory")

	// A release applied live has no repository to commit to.
	_, err = f.svc.Update(ctx, Update{Name: "verifier", Description: str("x"), WriteOptions: WriteOptions{Mode: ModeCommit}})
	require.ErrorIs(t, err, ErrConflict)
	assert.Contains(t, err.Error(), "use mode apply")
}

// In mode commit git is the source of an agent's values: a write that
// rewrites the release's file starts from spec.values of that file on the
// base branch, not from the live release's. A change merged that Flux has not
// applied yet stays, what it added and what it removed, and the write's own
// change goes on top of it; the answer's before is git's
// (giantswarm/agent-manager#530). update_agent_access saves through
// update_agent's path.
func TestCommitWritesStartFromTheReleaseFileInGit(t *testing.T) {
	const file = "agents/agent-manager/alert-review.yaml"
	commitMode := WriteOptions{Mode: ModeCommit}
	for _, tc := range []struct {
		name string
		// write saves the agent in mode commit, checks its answer's before
		// and returns its pull request.
		write func(t *testing.T, svc *Service) *CommitResult
		// own checks the write's own change in the values of the file.
		own func(t *testing.T, values map[string]any)
	}{
		{"update_agent", func(t *testing.T, svc *Service) *CommitResult {
			res, err := svc.UpdateAs(dana(t), "update_agent", Update{Name: "alert-review", DisplayName: str("Alert review"), WriteOptions: commitMode})
			require.NoError(t, err)
			assert.Equal(t, "Reviews the alerts", res.Before["agent"].(map[string]any)["description"])
			return res.Commit
		}, func(t *testing.T, values map[string]any) {
			assert.Equal(t, "Alert review", values["agent"].(map[string]any)["displayName"])
		}},
		{"set_agent_approval", func(t *testing.T, svc *Service) *CommitResult {
			res, err := svc.SetApproval(dana(t), SetApproval{Name: "alert-review", Settings: map[string]string{"tool:x_github_create_issue": "Block"}, WriteOptions: commitMode})
			require.NoError(t, err)
			assert.Contains(t, res.Before.Tools, ToolEntry{Selector: "tool:x_github_create_issue", Setting: "Ask"})
			return res.Commit
		}, func(t *testing.T, values map[string]any) {
			assert.Contains(t, values[ToolsValuesKey], map[string]any{"tool:x_github_create_issue": "Block"})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newApprovalFixture(t, nil)
			fake := fromGit(t, a.fixture, true)
			hr, err := a.dyn.Resource(hrGVR).Namespace("kagent").Get(t.Context(), "alert-review", metav1.GetOptions{})
			require.NoError(t, err)
			hr.SetLabels(map[string]string{KustomizationNameLabel: "agents", KustomizationNamespaceLabel: "flux-system"})
			require.NoError(t, unstructured.SetNestedField(hr.Object, "https://example.com/old.png", "spec", "values", "agent", "iconUrl"))
			_, err = a.dyn.Resource(hrGVR).Namespace("kagent").Update(t.Context(), hr, metav1.UpdateOptions{})
			require.NoError(t, err)
			listIn(t, a.fixture, "flux-system", "agents", releaseID("kagent", "alert-review"))
			// Merged, and not applied by Flux yet: the icon the live release
			// has is gone, and a description and a tool entry it lacks are new.
			merged := runtime.DeepCopyJSON(mustValues(hr))
			delete(merged["agent"].(map[string]any), "iconUrl")
			merged["agent"].(map[string]any)["description"] = "Reviews the alerts"
			merged[ToolsValuesKey] = append(merged[ToolsValuesKey].([]any), map[string]any{"tool:x_github_create_issue": "Ask"})
			fake.AddBranch(fleetRepo, "main", map[string][]byte{
				"agents/kustomization.yaml":               []byte("resources:\n  - agent-manager\n"),
				"agents/agent-manager/kustomization.yaml": []byte("resources:\n  - alert-review.yaml\n"),
				file: []byte(ToYAML(BuildHelmRelease("alert-review", "kagent", merged, a.svc.cfg.Compose))),
			})

			pr := tc.write(t, a.svc)
			require.Len(t, fake.PullRequests(), 1)
			var written struct {
				Spec struct {
					Values map[string]any `json:"values"`
				} `json:"spec"`
			}
			require.NoError(t, yaml.Unmarshal(fake.Files(fleetRepo, pr.Branch)[file], &written))
			agent := written.Spec.Values["agent"].(map[string]any)
			assert.Equal(t, "Reviews the alerts", agent["description"], "the merged change stays")
			assert.NotContains(t, agent, "iconUrl", "what the merged change removed stays removed")
			tc.own(t, written.Spec.Values)
		})
	}
}

// A write in mode commit starts from the release's file in git, and a delete
// removes that file, so a file there that does not hold the agent's
// HelmRelease is refused, naming the file, and no pull request opens. The
// file holds it when it is a HelmRelease of its API group and of its name,
// and not a second release of another namespace that the Kustomization
// applies too: one its inventory lists, while no spec.targetNamespace
// overrides the file's namespace (giantswarm/agent-manager#532, and #538 for
// the delete, which would remove that release and leave the agent's). A file
// of another namespace that the build moves into the release's namespace,
// and one that names no namespace, are accepted: the update rewrites it, the
// delete removes it. So is a file of the release alone with a leading "---",
// with the release on that line, with a trailing "---", or with documents of
// comments alone around it. Null values are
// {}; values that are no map refuse only the update, which starts from them.
func TestCommitUpdateAndDeleteTakeOnlyTheAgentsReleaseFile(t *testing.T) {
	const file = "agents/agent-manager/gitops.yaml"
	const release = "apiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata:\n  name: gitops\n"
	const otherNamespace = release + "  namespace: default\nspec:\n  values:\n    agent:\n      name: gitops\n    modelConfig:\n      name: default-model-config\n"
	writes := []struct {
		tool string
		// startsFromValues: the write starts from spec.values of the file.
		startsFromValues bool
		// action is what the pull request does with a file it accepts.
		action string
		write  func(ctx context.Context, svc *Service) (*CommitResult, error)
	}{
		{"update_agent", true, "update", func(ctx context.Context, svc *Service) (*CommitResult, error) {
			res, err := svc.Update(ctx, Update{Name: "gitops", Description: str("reviews"), WriteOptions: WriteOptions{Mode: ModeCommit}})
			if err != nil {
				return nil, err
			}
			return res.Commit, nil
		}},
		{"delete_agent", false, "remove", func(ctx context.Context, svc *Service) (*CommitResult, error) {
			res, err := svc.Delete(ctx, In(""), "gitops", false, "", WriteOptions{Mode: ModeCommit})
			if err != nil {
				return nil, err
			}
			return res.Commit, nil
		}},
	}
	for _, tc := range []struct {
		name, content string
		// kustomization is agents/kustomization.yaml in git, unchanged when
		// empty.
		kustomization string
		// targetNamespace is spec.targetNamespace of the Kustomization that
		// applies the file, and listed: its inventory lists the HelmRelease
		// default/gitops.
		targetNamespace string
		listed          bool
		// refused: the file does not hold the release, and every write
		// refuses it; badValues: it holds the release, and only a write that
		// starts from its values refuses it.
		refused, badValues bool
	}{
		{"not YAML", "spec: [\n", "", "", false, true, false},
		{"another kind", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: gitops\n  namespace: kagent\n", "", "", false, true, false},
		{"no apiVersion", "kind: HelmRelease\nmetadata:\n  name: gitops\n", "", "", false, true, false},
		{"another group", "apiVersion: example.com/v1\nkind: HelmRelease\nmetadata:\n  name: gitops\n", "", "", false, true, false},
		{"another release", "apiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata:\n  name: other\n  namespace: kagent\n", "", "", false, true, false},
		{"values that are no map", release + "spec:\n  values: none\n", "", "", false, false, true},
		{"a second release of another namespace", otherNamespace, "", "", true, true, false},
		{"another namespace that spec.targetNamespace overrides", otherNamespace, "", "kagent", true, false, false},
		{"another namespace that a kustomization.yaml overrides", otherNamespace, "namespace: kagent\nresources:\n  - agent-manager\n", "", false, false, false},
		{"no namespace and null values", release + "spec:\n  values:\n", "", "", false, false, false},
		{"a leading document separator", "---\n" + release, "", "", false, false, false},
		{"a trailing empty document", release + "---\n", "", "", false, false, false},
		{"the release on the document marker's line", "--- {apiVersion: helm.toolkit.fluxcd.io/v2, kind: HelmRelease, metadata: {name: gitops}}\n", "", "", false, false, false},
		{"documents of comments alone around the release", "# written by hand\n---\n" + release + "---\n# the end\n", "", "", false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, w := range writes {
				t.Run(w.tool, func(t *testing.T) {
					f, fake, ctx := gitOpsFixture(t, true)
					if tc.targetNamespace != "" {
						ks, err := f.dyn.Resource(ksGVR).Namespace("flux-system").Get(ctx, "agents", metav1.GetOptions{})
						require.NoError(t, err)
						require.NoError(t, unstructured.SetNestedField(ks.Object, tc.targetNamespace, "spec", "targetNamespace"))
						_, err = f.dyn.Resource(ksGVR).Namespace("flux-system").Update(ctx, ks, metav1.UpdateOptions{})
						require.NoError(t, err)
					}
					if tc.listed {
						listIn(t, f, "flux-system", "agents", releaseID("default", "gitops"))
					}
					files := map[string][]byte{file: []byte(tc.content)}
					if tc.kustomization != "" {
						files["agents/kustomization.yaml"] = []byte(tc.kustomization)
					}
					require.NoError(t, fake.Commit(ctx, fleetRepo, "main", "hand-made", files))
					res, err := w.write(ctx, f.svc)
					if refused := tc.refused || tc.badValues && w.startsFromValues; !refused {
						require.NoError(t, err)
						assert.Len(t, fake.PullRequests(), 1)
						assert.Equal(t, w.action, filesByPath(res)[file].Action)
						return
					}
					require.ErrorIs(t, err, ErrConflict)
					assert.Contains(t, err.Error(), file)
					assert.Empty(t, fake.PullRequests())
				})
			}
		})
	}
}

// A write in mode commit starts from the values of the release's file as
// they are in git: a block scalar that ends the file, with no newline after
// it, keeps its value, and the check of the file's documents does not add
// one.
func TestCommitUpdateKeepsABlockScalarThatEndsTheReleaseFile(t *testing.T) {
	const file = "agents/agent-manager/gitops.yaml"
	f, fake, ctx := gitOpsFixture(t, true)
	content := "apiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata:\n  name: gitops\nspec:\n  values:\n    agent:\n      description: |\n        reviews"
	require.NoError(t, fake.Commit(ctx, fleetRepo, "main", "hand-made", map[string][]byte{file: []byte(content)}))

	res, err := f.svc.Update(ctx, Update{Name: "gitops", DisplayName: str("GitOps"), WriteOptions: WriteOptions{Mode: ModeCommit}})
	require.NoError(t, err)
	var written struct {
		Spec struct {
			Values map[string]any `json:"values"`
		} `json:"spec"`
	}
	require.NoError(t, yaml.Unmarshal(fake.Files(fleetRepo, res.Commit.Branch)[file], &written))
	assert.Equal(t, "reviews", written.Spec.Values["agent"].(map[string]any)["description"])
}

// A release's file of more than one YAML document is refused in mode commit,
// naming the file, by every write that starts from it or removes it, and no
// pull request opens. The file here is the agent's release, then a second
// release of another namespace: agent-manager keeps the release alone in its
// file, so each write would take the second one out of git, and Flux would
// prune it (giantswarm/agent-manager#547).
func TestCommitWritesRefuseAReleaseFileOfMoreThanOneDocument(t *testing.T) {
	const file = "agents/agent-manager/alert-review.yaml"
	const second = "apiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata:\n  name: alert-review\n  namespace: default\n"
	commitMode := WriteOptions{Mode: ModeCommit}
	for _, tc := range []struct {
		tool  string
		write func(ctx context.Context, svc *Service) error
	}{
		{"update_agent", func(ctx context.Context, svc *Service) error {
			_, err := svc.UpdateAs(ctx, "update_agent", Update{Name: "alert-review", DisplayName: str("Alert review"), WriteOptions: commitMode})
			return err
		}},
		{"update_agent_access", func(ctx context.Context, svc *Service) error {
			_, err := svc.UpdateAs(ctx, "update_agent_access", Update{Name: "alert-review", Tools: &ToolList{{Selector: "server:github"}}, WriteOptions: commitMode})
			return err
		}},
		{"set_agent_approval", func(ctx context.Context, svc *Service) error {
			_, err := svc.SetApproval(ctx, SetApproval{Name: "alert-review", Settings: map[string]string{"server:github": "Ask"}, WriteOptions: commitMode})
			return err
		}},
		{"delete_agent", func(ctx context.Context, svc *Service) error {
			_, err := svc.Delete(ctx, In(""), "alert-review", false, "", commitMode)
			return err
		}},
		{"move_agent", func(ctx context.Context, svc *Service) error {
			_, err := svc.Move(ctx, Move{Name: "alert-review", From: "kagent", To: "tenant", Mode: ModeCommit})
			return err
		}},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			a, fake := listedAgentFixture(t)
			// A move finds its target before it reads the source's file.
			withTenant(t, a, fake)
			ctx := dana(t)
			release := fake.Files(fleetRepo, "main")[file]
			require.NotEmpty(t, release)
			require.NoError(t, fake.Commit(ctx, fleetRepo, "main", "hand-made", map[string][]byte{file: []byte(string(release) + "\n---\n" + second)}))

			err := tc.write(ctx, a.svc)
			require.ErrorIs(t, err, ErrConflict)
			assert.Contains(t, err.Error(), file+" in "+fleetRepo.String()+" on main holds 2 YAML documents")
			assert.Empty(t, fake.PullRequests())
		})
	}
}

func TestYAMLDocuments(t *testing.T) {
	for _, testCase := range []struct {
		name    string
		content string
		want    int
	}{
		{name: "duplicate keys", content: "kind: Secret\nkind: ConfigMap\n", want: 1},
		{name: "null and empty documents", content: "null\n---\nkind: ConfigMap\n---\n# empty\n---\n~\n", want: 1},
		{name: "empty stream"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			count, err := yamlDocuments([]byte(testCase.content))
			require.NoError(t, err)
			require.Equal(t, testCase.want, count)
		})
	}

	t.Run("malformed document", func(t *testing.T) {
		_, err := yamlDocuments([]byte("kind: ConfigMap\n---\ninvalid: [\n"))
		require.Error(t, err)
	})
}

func TestCommitDeleteOpensTheRemovingPullRequest(t *testing.T) {
	f, fake, ctx := gitOpsFixture(t, false)
	res, err := f.svc.Delete(ctx, In(""), "gitops", false, "", WriteOptions{Mode: ModeCommit})
	require.NoError(t, err)
	require.Len(t, fake.PullRequests(), 1)
	assert.Equal(t, "feat(agents): remove agent gitops in kagent", fake.PullRequests()[0].Title)
	files := filesByPath(res.Commit)
	assert.Equal(t, "remove", files["agents/agent-manager/gitops.yaml"].Action)
	_, keptSource := files["agents/agent-manager/agent.yaml"]
	assert.False(t, keptSource && files["agents/agent-manager/agent.yaml"].Action == "remove", "the verifier release still uses the chart source")
	assert.Contains(t, res.OCIRepositoryKept, "verifier")
	head := fake.Files(fleetRepo, fake.PullRequests()[0].Head)
	_, still := head["agents/agent-manager/gitops.yaml"]
	assert.False(t, still)
	require.Len(t, res.Commit.LiveSteps, 1, "a Kustomization that does not prune leaves the release")
	assert.True(t, strings.Contains(res.Commit.LiveSteps[0], "kubectl delete helmrelease -n kagent gitops"))
	_, err = f.svc.Get(ctx, In(""), "gitops")
	require.NoError(t, err, "commit mode deletes nothing live")

	// A second delete while its pull request is open adds to it: the head
	// lacks the release's file, which the pull request's first commit
	// removed, and the check of that file on the head lets it go on.
	again, err := f.svc.Delete(ctx, In(""), "gitops", false, "", WriteOptions{Mode: ModeCommit})
	require.NoError(t, err)
	assert.Equal(t, res.Commit.PullRequest, again.Commit.PullRequest)
	assert.Len(t, fake.PullRequests(), 1)
}

func str(s string) *string { return &s }

func TestCommitKeepsTheGrantRequiredApp(t *testing.T) {
	fixture, forge, _ := gitOpsFixture(t, true)
	fixture.svc.cfg.GitHubUser = func(context.Context) (*GitHubUserAccessToken, error) {
		return nil, &GrantRequiredError{Apps: []string{"github"}, Reason: "grant it"}
	}
	_, err := fixture.svc.Create(t.Context(), Spec{Name: "sre", ModelConfig: "default-model-config", Toolset: []string{"preset:read-only"}, WriteOptions: WriteOptions{Mode: ModeCommit}})
	grant, ok := errors.AsType[*GrantRequiredError](err)
	require.True(t, ok, "%v", err)
	require.Equal(t, []string{"github"}, grant.Apps)
	require.NotErrorIs(t, err, ErrInvalidToken)
	require.Empty(t, forge.PullRequests())
}

func TestGitHubRefusalNamesWhatRenewsTheToken(t *testing.T) {
	granted := &GitHubUserAccessToken{Login: "alice", Token: "granted", App: "manager-app"}

	err := GitHubRefusal(granted, &forge.AuthError{Op: "create branch", Status: 401})
	grant, isGrant := errors.AsType[*GrantRequiredError](err)
	require.True(t, isGrant)
	require.Equal(t, []string{"manager-app"}, grant.Apps)
	require.Contains(t, grant.Reason, "core_auth_login app=manager-app")
	require.NotContains(t, err.Error(), "server=agent-manager")

	err = GitHubRefusal(granted, &forge.AuthError{Op: "open pull request", Status: 403})
	require.ErrorIs(t, err, ErrForbidden)
	require.NotErrorIs(t, err, ErrAuthRequired)
	require.ErrorContains(t, err, "manager-app")
	require.ErrorContains(t, err, "installed on the repository")
	require.NotContains(t, err.Error(), "server=agent-manager")
}

// A 403 on a step that only reads is the App's permissions, which no new
// sign-in or grant changes: the answer names the step and the App and asks
// for no sign-in and no push access. A 401 on it still asks for the grant.
func TestAReadRefusedWith403NamesTheAppsPermissions(t *testing.T) {
	granted := &GitHubUserAccessToken{Login: "alice", Token: "granted", App: "manager-app"}
	reads := []string{forge.OpStatus, forge.OpHead, forge.OpReadFile, forge.OpListFiles, forge.OpFindPullRequest, forge.OpFindByPrefix, forge.OpMergedFiles}
	for _, op := range reads {
		t.Run(op, func(t *testing.T) {
			err := GitHubRefusal(granted, &forge.AuthError{Op: op, Status: http.StatusForbidden})
			require.ErrorIs(t, err, ErrForbidden)
			require.NotErrorIs(t, err, ErrAuthRequired)
			_, isGrant := errors.AsType[*GrantRequiredError](err)
			require.False(t, isGrant)
			require.ErrorContains(t, err, op)
			require.ErrorContains(t, err, "permissions")
			require.NotContains(t, err.Error(), "core_auth_login")
			require.NotContains(t, err.Error(), "push")
			require.ErrorContains(t, err, granted.App)
		})
	}

	err := GitHubRefusal(granted, &forge.AuthError{Op: forge.OpStatus, Status: http.StatusUnauthorized})
	_, isGrant := errors.AsType[*GrantRequiredError](err)
	require.True(t, isGrant)
	err = GitHubRefusal(granted, &forge.AuthError{Op: forge.OpCommit, Status: http.StatusForbidden})
	require.ErrorIs(t, err, ErrForbidden, "a write refused with 403 names what the App and the person lack")
}

func TestCommitResolvesProviderAuthorizationWithoutAnMCPProviderBearer(t *testing.T) {
	for _, authorized := range []bool{true, false} {
		t.Run(fmt.Sprintf("authorized=%v", authorized), func(t *testing.T) {
			fixture, forge, _ := gitOpsFixture(t, true)
			fixture.svc.cfg.GitHubUser = func(context.Context) (*GitHubUserAccessToken, error) {
				if !authorized {
					return nil, fmt.Errorf("%w: provider authorization is required", ErrAuthRequired)
				}
				return &GitHubUserAccessToken{Login: "jane", Token: "ghu_person"}, nil // #nosec G101 -- fixture provider grant
			}
			result, err := fixture.svc.Create(t.Context(), Spec{Name: "sre", ModelConfig: "default-model-config", Toolset: []string{"preset:read-only"}, WriteOptions: WriteOptions{Mode: ModeCommit}})
			if !authorized {
				require.ErrorIs(t, err, ErrAuthRequired)
				require.Empty(t, forge.PullRequests())
				return
			}
			require.NoError(t, err)
			require.Len(t, forge.PullRequests(), 1)
			require.Equal(t, "jane", result.Commit.Author)
		})
	}
}

// An agent whose file name makes it a secret file is refused: gitops-commit
// would encrypt it once and never update it.
func TestCommitRefusesAnAgentWhoseFileWouldBeEncrypted(t *testing.T) {
	f, fake, ctx := gitOpsFixture(t, true)
	spec := Spec{Name: "secret-sre", ModelConfig: "default-model-config", Toolset: []string{"preset:read-only"}, WriteOptions: WriteOptions{Mode: ModeCommit}}
	_, err := f.svc.Create(ctx, spec)
	require.ErrorIs(t, err, ErrInvalid)
	assert.Contains(t, err.Error(), "agents/agent-manager/secret-sre.yaml")
	assert.Contains(t, err.Error(), "pick another name")
	assert.Empty(t, fake.PullRequests())
}
