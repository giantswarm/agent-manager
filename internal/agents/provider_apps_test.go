package agents

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/giantswarm/mcp-toolkit/urlelicitation"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	"github.com/giantswarm/agent-manager/internal/kagent"
	"github.com/giantswarm/agent-manager/internal/kagent/kagenttest"
	"github.com/giantswarm/agent-manager/internal/kube"
	"github.com/giantswarm/agent-manager/internal/muster"
)

const musterCredentialProvider = "muster.giantswarm.io"

// fakeProviderApps answers for muster's provider Apps gitlab and chatgpt as
// muster would.
type fakeProviderApps struct {
	granted    map[string]bool
	err        error
	requestErr map[string]error
	requested  []string
	tokens     []string
}

func (f *fakeProviderApps) ProviderAppsGranted(_ context.Context, bearer string) (map[string]bool, error) {
	f.tokens = append(f.tokens, bearer)
	return map[string]bool{"gitlab": f.granted["gitlab"], "chatgpt": f.granted["chatgpt"], "unrelated": false}, f.err
}

func (f *fakeProviderApps) RequestProviderAppGrant(_ context.Context, _, app string) (bool, error) {
	f.requested = append(f.requested, app)
	return f.granted["requested "+app], f.requestErr[app]
}

// forgePolicy is a curated forge EgressPolicy as agent-platform derives it:
// git Basic from <app>/git, the API under /api/ Bearer from <app>/api.
func forgePolicy(name, app, credentialProvider string) *unstructured.Unstructured {
	auth := func(use string) map[string]any {
		return map[string]any{"header": "Authorization", "prefix": "Bearer ", "credentialProvider": map[string]any{"name": credentialProvider, "path": app + "/" + use}}
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": kagentAPI, "kind": "EgressPolicy",
		"metadata": map[string]any{"name": name, "namespace": "kagent", "labels": map[string]any{CuratedLabel: "true"}},
		"spec": map[string]any{"destinations": []any{map[string]any{
			"origin":         "https://gitlab.example.com",
			"authentication": auth("git"),
			"overrides":      []any{map[string]any{"match": map[string]any{"path": map[string]any{"prefix": "/api/"}}, "authentication": auth("api")}},
		}}},
	}}
}

// providerAppObjects is agent sre referencing refs, beside the forge
// policies gitlab (App gitlab), chatgpt (App chatgpt), other (another
// credential provider) and plain (no credential provider).
func providerAppObjects(t *testing.T, refs ...string) []runtime.Object {
	t.Helper()
	objs := sessionAgent("sre", []any{"preset:read-only"})
	if len(refs) > 0 {
		list := make([]any, 0, len(refs))
		for _, r := range refs {
			list = append(list, map[string]any{"name": r})
		}
		require.NoError(t, unstructured.SetNestedSlice(objs[1].(*unstructured.Unstructured).Object, list, "spec", "egressPolicyRefs"))
	}
	return append(objs,
		runtime.Object(forgePolicy("gitlab", "gitlab", musterCredentialProvider)),
		forgePolicy("chatgpt", "chatgpt", musterCredentialProvider),
		forgePolicy("other", "vault", "vault.example.com"),
		egressPolicy("kagent", "plain", "https://example.com|Authorization"),
	)
}

// newProviderAppFixture is a service over providerAppObjects that asks apps.
func newProviderAppFixture(t *testing.T, apps *fakeProviderApps, refs ...string) (*Service, *fakeBindings) {
	t.Helper()
	svc, _, bindings := newBoundSessionFixtureWith(t, providerAppObjects(t, refs...)...)
	svc.cfg.ProviderApps, svc.cfg.MusterCredentialProvider = apps, musterCredentialProvider
	return svc, bindings
}

// A start on an agent that reaches origins with the person's own credential is
// refused grant_required naming every App muster holds no grant of, and only
// those the agent's policies take from muster's credential provider.
func TestStartSessionAsksForTheProviderAppsTheAgentsPoliciesNeed(t *testing.T) {
	apps := &fakeProviderApps{granted: map[string]bool{}}
	svc, bindings := newProviderAppFixture(t, apps, "gitlab", "chatgpt", "other", "plain")
	ctx := asPerson(t.Context(), "admin@lab.local")

	for _, missing := range [][]string{{"chatgpt", "gitlab"}, {"gitlab"}} {
		_, err := svc.StartSession(ctx, StartSession{Name: "sre", NoWorkspace: true})
		grant, ok := errors.AsType[*GrantRequiredError](err)
		require.True(t, ok, "%v", err)
		assert.Equal(t, missing, grant.Apps)
		for _, app := range missing {
			assert.Contains(t, grant.Reason, "core_auth_login app="+app)
		}
		assert.Empty(t, grant.ConnectURL)
		apps.granted[missing[0]] = true
	}
	require.Empty(t, bindings.Bound, "nothing was started")

	_, err := svc.StartSession(ctx, StartSession{Name: "sre", NoWorkspace: true})
	require.NoError(t, err)
	assert.Equal(t, []string{callerToken, callerToken, callerToken}, apps.tokens, "one read per start, as the caller")
	require.Len(t, bindings.Bound, 1)
	assert.Equal(t, []string{"chatgpt", "gitlab", muster.Provider}, bindings.Bound[0].Binding.Providers, "the binding lists what the policies name, no more")
}

// muster asking the caller for the grant with a URL mode elicitation refuses
// the start with that error, which the MCP server relays; an App muster
// answers as granted by then is not asked for again.
func TestStartSessionStopsAtMustersURLElicitation(t *testing.T) {
	apps := &fakeProviderApps{
		granted:    map[string]bool{"requested chatgpt": true},
		requestErr: map[string]error{"gitlab": fmt.Errorf("muster: %w", urlelicitation.ErrURLElicitationRequired)},
	}
	svc, bindings := newProviderAppFixture(t, apps, "gitlab", "chatgpt")
	_, err := svc.StartSession(asPerson(t.Context(), "admin@lab.local"), StartSession{Name: "sre", NoWorkspace: true})
	require.ErrorIs(t, err, urlelicitation.ErrURLElicitationRequired)
	require.Equal(t, []string{"chatgpt", "gitlab"}, apps.requested)
	require.Empty(t, bindings.Bound)
}

// A start whose caller may not list the namespace's EgressPolicies, nor
// agent-manager's ServiceAccount, binds muster alone and says so.
func TestStartSessionBindsNoProviderAppWhenThePoliciesCannotBeRead(t *testing.T) {
	apps := &fakeProviderApps{}
	f := newFixture(t, providerAppObjects(t, "gitlab"))
	f.dyn.PrependReactor("list", "egresspolicies", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, forbiddenErr("egresspolicies")
	})
	_, conn := kagenttest.New(t)
	bindings := &fakeBindings{}
	f.svc.cfg.Sessions, f.svc.cfg.Bindings, f.svc.cfg.ToolsetBound = kagent.NewClient(conn), bindings, true
	f.svc.cfg.ProviderApps, f.svc.cfg.MusterCredentialProvider = apps, musterCredentialProvider
	started, err := f.svc.StartSession(asPerson(t.Context(), "admin@lab.local"), StartSession{Name: "sre", NoWorkspace: true})
	require.NoError(t, err)
	assert.Contains(t, started.Warning, "without your credentials")
	assert.Contains(t, started.Warning, "gitlab")
	assert.Empty(t, apps.tokens)
	require.Len(t, bindings.Bound, 1)
	assert.Equal(t, []string{muster.Provider}, bindings.Bound[0].Binding.Providers)
}

// agent-manager's ServiceAccount reads the policies a caller may not.
func TestStartSessionReadsThePoliciesWithTheServiceAccountFirst(t *testing.T) {
	apps := &fakeProviderApps{granted: map[string]bool{"gitlab": true}}
	svc, bindings := newProviderAppFixture(t, apps, "gitlab")
	reader := newFixture(t, providerAppObjects(t, "gitlab"))
	svc.cfg.ApprovalReader = kube.FromInterfaces(reader.dyn, nil, nil)
	_, err := svc.StartSession(asPerson(t.Context(), "admin@lab.local"), StartSession{Name: "sre", NoWorkspace: true})
	require.NoError(t, err)
	require.Len(t, bindings.Bound, 1)
	assert.Equal(t, []string{"gitlab", muster.Provider}, bindings.Bound[0].Binding.Providers)
	require.True(t, slices.ContainsFunc(reader.dyn.Actions(), func(a k8stesting.Action) bool {
		return a.Matches("list", "egresspolicies")
	}))
}

// An agent that references no policy of muster's provider, or none at all,
// starts without asking muster and binds muster alone; so does one on an
// installation that names no credential provider.
func TestStartSessionAsksNothingWithoutMusterCredentials(t *testing.T) {
	for name, test := range map[string]struct {
		refs               []string
		credentialProvider string
	}{
		"no refs":                 {},
		"other providers only":    {refs: []string{"other", "plain"}, credentialProvider: musterCredentialProvider},
		"no credential provider":  {refs: []string{"gitlab"}},
		"refs to missing objects": {refs: []string{"gone"}, credentialProvider: musterCredentialProvider},
	} {
		t.Run(name, func(t *testing.T) {
			apps := &fakeProviderApps{}
			svc, bindings := newProviderAppFixture(t, apps, test.refs...)
			svc.cfg.MusterCredentialProvider = test.credentialProvider
			_, err := svc.StartSession(asPerson(t.Context(), "admin@lab.local"), StartSession{Name: "sre", NoWorkspace: true})
			require.NoError(t, err)
			assert.Empty(t, apps.tokens)
			require.Len(t, bindings.Bound, 1)
			assert.Equal(t, []string{muster.Provider}, bindings.Bound[0].Binding.Providers)
		})
	}
}

// muster failing to say which grants it holds refuses the start: the Session
// would run without the person's credential and nobody would know why.
func TestStartSessionIsRefusedWhenMusterDoesNotAnswer(t *testing.T) {
	apps := &fakeProviderApps{err: errors.New("Rate limit exceeded")}
	svc, bindings := newProviderAppFixture(t, apps, "gitlab")
	_, err := svc.StartSession(asPerson(t.Context(), "admin@lab.local"), StartSession{Name: "sre", NoWorkspace: true})
	require.ErrorContains(t, err, "Rate limit exceeded")
	require.ErrorContains(t, err, "gitlab")
	require.Empty(t, bindings.Bound)
}

// Where muster does not take a bound Session's actor JWT, a Session of an
// agent without a provider App has nothing to bind.
func TestASessionWithoutAnyProviderIsNotBound(t *testing.T) {
	svc, bindings := newProviderAppFixture(t, &fakeProviderApps{})
	svc.cfg.ToolsetBound = false
	_, err := svc.StartSession(asPerson(t.Context(), "admin@lab.local"), StartSession{Name: "sre", NoWorkspace: true})
	require.NoError(t, err)
	require.Empty(t, bindings.Bound)
}
