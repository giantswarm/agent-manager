package agents

import (
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// platformEditors is the installation's platform editors in these tests.
var platformEditors = []Subject{{Kind: "Group", Name: "oidc:team-platform"}, {Kind: "User", Name: "oidc:lead@example.com"}}

// authenticatedAs answers every SelfSubjectReview with the user and groups
// the API server authenticated the caller as.
func authenticatedAs(typed *kubefake.Clientset, username string, groups ...string) {
	typed.PrependReactor("create", "selfsubjectreviews", func(a k8stesting.Action) (bool, runtime.Object, error) {
		review := a.(k8stesting.CreateAction).GetObject().(*authenticationv1.SelfSubjectReview)
		review.Status.UserInfo.Username = username
		review.Status.UserInfo.Groups = groups
		return true, review, nil
	})
}

// editorsFixture is seeded() on an installation whose platform namespaces
// are kagent and public-agents, with the platform editors configured. The
// API server allows every write (allowCreate in newFixture): the caller is
// a cluster-admin.
func editorsFixture(t *testing.T) *fixture {
	t.Helper()
	f := seeded(t)
	f.svc.cfg.ManagedNamespaces = []string{"kagent", "public-agents"}
	f.svc.cfg.PlatformEditors = platformEditors
	return f
}

func TestOnlyPlatformEditorsCreateInThePlatformNamespaces(t *testing.T) {
	ctx := t.Context()
	spec := Spec{Name: "sre", ModelConfig: "default-model-config", Toolset: []string{"preset:read-only"}}

	f := editorsFixture(t)
	authenticatedAs(f.typed, "oidc:admin@example.com", "oidc:admins", "system:authenticated")
	_, err := f.svc.Create(ctx, spec)
	require.ErrorIs(t, err, ErrForbidden)
	assert.Contains(t, err.Error(), "only the platform editors")
	assert.Contains(t, err.Error(), "kagent")
	assert.Contains(t, err.Error(), "organization", "the refusal points to the person's team organization")
	hrs, err := f.dyn.Resource(hrGVR).Namespace("kagent").List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	assert.Len(t, hrs.Items, 1, "nothing was written")

	// A member of an editors group, and a user named as an editor, create.
	for name, who := range map[string][]string{"by-group": {"oidc:jane@example.com", "oidc:team-platform"}, "by-user": {"oidc:lead@example.com"}} {
		f := editorsFixture(t)
		authenticatedAs(f.typed, who[0], who[1:]...)
		s := spec
		s.Name = name
		_, err := f.svc.Create(ctx, s)
		require.NoError(t, err, name)
	}

	// Without editors, the API server alone decides, as before.
	f = seeded(t)
	authenticatedAs(f.typed, "oidc:admin@example.com", "oidc:admins")
	_, err = f.svc.Create(ctx, spec)
	require.NoError(t, err)
}

func TestPlatformEditorsHoldForDryRunsAndCommitMode(t *testing.T) {
	ctx := t.Context()
	spec := Spec{Name: "sre", ModelConfig: "default-model-config", Toolset: []string{"preset:read-only"}}

	f := editorsFixture(t)
	fake := fromGit(t, f, true)
	authenticatedAs(f.typed, "oidc:admin@example.com", "oidc:admins")
	for name, w := range map[string]WriteOptions{
		"apply dry run":  {DryRun: true},
		"commit":         {Mode: ModeCommit},
		"commit dry run": {Mode: ModeCommit, DryRun: true},
	} {
		s := spec
		s.WriteOptions = w
		_, err := f.svc.Create(ctx, s)
		require.ErrorIs(t, err, ErrForbidden, name)
		assert.Contains(t, err.Error(), "only the platform editors", name)

		// validate_agent names the refusal as a violation, with the
		// manifests, and nothing about the name.
		s.Name = "verifier"
		res, err := f.svc.ValidateCreate(ctx, s)
		require.NoError(t, err, name)
		assert.False(t, res.Valid, name)
		joined := strings.Join(res.Errors, "\n")
		assert.Contains(t, joined, "only the platform editors", name)
		assert.NotContains(t, joined, "already exists", name)
		assert.Contains(t, res.Manifests.HelmRelease, "kind: HelmRelease", name)
	}
	assert.Empty(t, fake.PullRequests())
}

func TestOnlyPlatformEditorsChangeOrDeleteInThePlatformNamespaces(t *testing.T) {
	ctx := t.Context()
	f := editorsFixture(t)
	fake := fromGit(t, f, true)
	authenticatedAs(f.typed, "oidc:admin@example.com", "oidc:admins")
	for name, w := range map[string]WriteOptions{
		"apply":          {},
		"apply dry run":  {DryRun: true},
		"commit":         {Mode: ModeCommit},
		"commit dry run": {Mode: ModeCommit, DryRun: true},
	} {
		_, err := f.svc.Update(ctx, Update{Name: "verifier", Description: str("x"), WriteOptions: w})
		require.ErrorIs(t, err, ErrForbidden, name)
		assert.Contains(t, err.Error(), "only the platform editors may change agents", name)
		_, err = f.svc.ValidateUpdate(ctx, Update{Name: "verifier", Description: str("x"), WriteOptions: w})
		require.ErrorIs(t, err, ErrForbidden, name)
		_, err = f.svc.SetApproval(ctx, SetApproval{Name: "verifier", Default: str(SettingAsk), WriteOptions: w})
		require.ErrorIs(t, err, ErrForbidden, name)
		_, err = f.svc.Delete(ctx, In(""), "verifier", false, w)
		require.ErrorIs(t, err, ErrForbidden, name)
		assert.Contains(t, err.Error(), "only the platform editors may delete agents", name)
	}
	// A bare Agent, forced, too.
	mustCreate(t, f, agentGVR, agentObject("public-agents", "bare", "", "", true, false))
	_, err := f.svc.Delete(ctx, In("public-agents"), "bare", true, WriteOptions{})
	require.ErrorIs(t, err, ErrForbidden)

	got, err := f.svc.Get(ctx, In(""), "verifier")
	require.NoError(t, err, "reads are untouched")
	assert.Equal(t, "Verifier", got.Values["agent"].(map[string]any)["displayName"])
	_, err = f.svc.Get(ctx, In("public-agents"), "bare")
	require.NoError(t, err, "nothing was deleted")
	assert.Empty(t, fake.PullRequests())

	// An editor changes and deletes.
	f = editorsFixture(t)
	authenticatedAs(f.typed, "oidc:jane@example.com", "oidc:team-platform")
	_, err = f.svc.Update(ctx, Update{Name: "verifier", Description: str("x")})
	require.NoError(t, err)
	_, err = f.svc.Delete(ctx, In(""), "verifier", false, WriteOptions{})
	require.NoError(t, err)
}

func TestPlatformEditorsHoldForAMoveAndLeaveOrganizationsAlone(t *testing.T) {
	ctx := t.Context()
	f := editorsFixture(t)
	f.svc.cfg.Tenants = &fakeTenants{namespaces: []string{"agents-pay"}, owners: map[string]string{"agents-pay": "pay"}}
	authenticatedAs(f.typed, "oidc:admin@example.com", "oidc:admins")

	// A move into or out of a platform namespace, in both modes.
	for _, m := range []Move{
		{Name: "verifier", From: "kagent", To: "agents-pay"},
		{Name: "verifier", From: "agents-pay", To: "public-agents", ToPublic: true},
		{Name: "verifier", From: "agents-pay", To: "public-agents", ToPublic: true, DryRun: true},
	} {
		_, err := f.svc.Move(ctx, m)
		require.ErrorIs(t, err, ErrForbidden, "%s to %s", m.From, m.To)
		assert.Contains(t, err.Error(), "only the platform editors may move agents")
	}

	// In an organization namespace the API server alone decides.
	mustCreate(t, f, mcGVR, modelConfig("agents-pay", "mc", "Ollama", "qwen3"))
	_, err := f.svc.Create(ctx, Spec{Location: In("agents-pay"), Name: "t1", ModelConfig: "mc", Toolset: []string{"preset:none"}})
	require.NoError(t, err)
	_, err = f.svc.Update(ctx, Update{Location: In("agents-pay"), Name: "t1", Description: str("x")})
	require.NoError(t, err)
	_, err = f.svc.Delete(ctx, In("agents-pay"), "t1", false, WriteOptions{})
	require.NoError(t, err)
}

func TestGetInfoOffersThePlatformNamespacesToPlatformEditorsOnly(t *testing.T) {
	ctx := t.Context()
	tenants := func() *fakeTenants {
		return &fakeTenants{namespaces: []string{"agents-pay", "public-agents-pay"}}
	}

	f := editorsFixture(t)
	f.svc.cfg.Tenants = tenants()
	authenticatedAs(f.typed, "oidc:admin@example.com", "oidc:admins")
	assert.Equal(t, []string{"agents-pay", "public-agents-pay"}, f.svc.Info(ctx).Namespaces.Managed, "a cluster-admin who is no editor is offered the organizations only")

	f = editorsFixture(t)
	f.svc.cfg.Tenants = tenants()
	authenticatedAs(f.typed, "oidc:jane@example.com", "oidc:team-platform")
	assert.Equal(t, []string{"kagent", "public-agents", "agents-pay", "public-agents-pay"}, f.svc.Info(ctx).Namespaces.Managed)

	// Who the caller is cannot be told: the platform namespaces are left out.
	f = editorsFixture(t)
	f.svc.cfg.Tenants = tenants()
	f.typed.PrependReactor("create", "selfsubjectreviews", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("the API server timed out")
	})
	assert.Equal(t, []string{"agents-pay", "public-agents-pay"}, f.svc.Info(ctx).Namespaces.Managed)

	// Without editors, as before.
	f = seeded(t)
	f.svc.cfg.ManagedNamespaces = []string{"kagent", "public-agents"}
	f.svc.cfg.Tenants = tenants()
	authenticatedAs(f.typed, "oidc:admin@example.com", "oidc:admins")
	assert.Equal(t, []string{"kagent", "public-agents", "agents-pay", "public-agents-pay"}, f.svc.Info(ctx).Namespaces.Managed)
}

func TestParsePlatformEditors(t *testing.T) {
	got, err := ParsePlatformEditors(`[{"apiGroup":"rbac.authorization.k8s.io","kind":"Group","name":"oidc:team-platform"},{"kind":"User","name":"oidc:lead@example.com"},{"kind":"ServiceAccount","name":"deployer","namespace":"flux-system"}]`)
	require.NoError(t, err)
	assert.Equal(t, []Subject{
		{APIGroup: "rbac.authorization.k8s.io", Kind: "Group", Name: "oidc:team-platform"},
		{Kind: "User", Name: "oidc:lead@example.com"},
		{Kind: "ServiceAccount", Name: "deployer", Namespace: "flux-system"},
	}, got)

	for _, empty := range []string{"", " ", "[]", "null"} {
		none, err := ParsePlatformEditors(empty)
		require.NoError(t, err, empty)
		assert.Empty(t, none, empty)
	}

	for raw, want := range map[string]string{
		`{"kind":"Group"}`:                       "cannot unmarshal",
		`[{"kind":"Role","name":"x"}]`:           "kind",
		`[{"kind":"Group","name":""}]`:           "name",
		`[{"kind":"ServiceAccount","name":"x"}]`: "namespace",
		`[{"kind":"Group","name":"x","nope":1}]`: "unknown field",
	} {
		_, err := ParsePlatformEditors(raw)
		require.Error(t, err, raw)
		assert.Contains(t, err.Error(), want, raw)
	}
}
