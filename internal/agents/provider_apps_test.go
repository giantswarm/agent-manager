package agents

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/giantswarm/mcp-toolkit/urlelicitation"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	"github.com/giantswarm/agent-manager/internal/kagent"
	"github.com/giantswarm/agent-manager/internal/kagent/kagenttest"
)

const musterAuthority = "muster.giantswarm.io"

// fakeProviderApps answers for each provider App as muster would.
type fakeProviderApps struct {
	granted map[string]bool
	err     map[string]error
	calls   []string
	tokens  []string
}

func (f *fakeProviderApps) ProviderAppGranted(_ context.Context, bearer, app string) (bool, error) {
	f.calls, f.tokens = append(f.calls, app), append(f.tokens, bearer)
	return f.granted[app], f.err[app]
}

// forgePolicy is a curated forge EgressPolicy as agent-platform derives it:
// git Basic from <app>/git, the API under /api/ Bearer from <app>/api.
func forgePolicy(name, app, authority string) *unstructured.Unstructured {
	auth := func(use string) map[string]any {
		return map[string]any{"header": "Authorization", "prefix": "Bearer ", "credentialProvider": map[string]any{"name": authority, "path": app + "/" + use}}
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
		runtime.Object(forgePolicy("gitlab", "gitlab", musterAuthority)),
		forgePolicy("chatgpt", "chatgpt", musterAuthority),
		forgePolicy("other", "vault", "vault.example.com"),
		egressPolicy("kagent", "plain", "https://example.com|Authorization"),
	)
}

// newProviderAppFixture is a service over providerAppObjects that asks apps.
func newProviderAppFixture(t *testing.T, apps *fakeProviderApps, refs ...string) *Service {
	t.Helper()
	svc, _, _ := newBoundSessionFixtureWith(t, providerAppObjects(t, refs...)...)
	svc.cfg.ProviderApps, svc.cfg.MusterCredentialProvider = apps, musterAuthority
	return svc
}

// A start on an agent that reaches a forge with the person's own credential
// is refused grant_required naming the App muster holds no grant of, one App
// at a time, until the person has granted each; muster is asked as the
// caller, and only for the policies the agent references whose credential
// muster's provider serves.
func TestStartSessionAsksForTheProviderAppsTheAgentsPoliciesNeed(t *testing.T) {
	apps := &fakeProviderApps{granted: map[string]bool{}}
	svc := newProviderAppFixture(t, apps, "gitlab", "chatgpt", "other", "plain")
	ctx := asPerson(t.Context(), "admin@lab.local")

	for _, app := range []string{"chatgpt", "gitlab"} {
		_, err := svc.StartSession(ctx, StartSession{Name: "sre", NoWorkspace: true})
		grant, ok := errors.AsType[*GrantRequiredError](err)
		require.True(t, ok, "%v", err)
		assert.Equal(t, app, grant.App)
		assert.Contains(t, grant.Reason, "core_auth_login app="+app)
		assert.Empty(t, grant.ConnectURL)
		apps.granted[app] = true
	}
	assert.Equal(t, []string{"chatgpt", "chatgpt", "gitlab"}, apps.calls)
	assert.Equal(t, []string{callerToken, callerToken, callerToken}, apps.tokens)

	_, err := svc.StartSession(ctx, StartSession{Name: "sre", NoWorkspace: true})
	require.NoError(t, err)
}

// muster asking the caller for the grant with a URL mode elicitation refuses
// the start with that error, which the MCP server relays.
func TestStartSessionStopsAtMustersURLElicitation(t *testing.T) {
	apps := &fakeProviderApps{err: map[string]error{"gitlab": fmt.Errorf("muster: %w", urlelicitation.ErrURLElicitationRequired)}}
	svc := newProviderAppFixture(t, apps, "gitlab")
	_, err := svc.StartSession(asPerson(t.Context(), "admin@lab.local"), StartSession{Name: "sre", NoWorkspace: true})
	require.ErrorIs(t, err, urlelicitation.ErrURLElicitationRequired)
}

// A caller who may use the agent but not list the namespace's EgressPolicies
// starts it: muster stays the gate of what it releases.
func TestStartSessionStartsWhenTheCallerMayNotListEgressPolicies(t *testing.T) {
	apps := &fakeProviderApps{}
	f := newFixture(t, providerAppObjects(t, "gitlab"))
	f.dyn.PrependReactor("list", "egresspolicies", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, forbiddenErr("egresspolicies")
	})
	_, conn := kagenttest.New(t)
	f.svc.cfg.Sessions, f.svc.cfg.Bindings = kagent.NewClient(conn), &fakeBindings{}
	f.svc.cfg.ProviderApps, f.svc.cfg.MusterCredentialProvider = apps, musterAuthority
	_, err := f.svc.StartSession(asPerson(t.Context(), "admin@lab.local"), StartSession{Name: "sre", NoWorkspace: true})
	require.NoError(t, err)
	assert.Empty(t, apps.calls)
}

// An agent that references no policy of muster's provider, or none at all,
// starts without asking muster; neither does an installation that names no
// credential provider.
func TestStartSessionAsksNothingWithoutMusterCredentials(t *testing.T) {
	for name, test := range map[string]struct {
		refs      []string
		authority string
	}{
		"no refs":                 {},
		"other providers only":    {refs: []string{"other", "plain"}, authority: musterAuthority},
		"no credential provider":  {refs: []string{"gitlab"}},
		"refs to missing objects": {refs: []string{"gone"}, authority: musterAuthority},
	} {
		t.Run(name, func(t *testing.T) {
			apps := &fakeProviderApps{}
			svc := newProviderAppFixture(t, apps, test.refs...)
			svc.cfg.MusterCredentialProvider = test.authority
			_, err := svc.StartSession(asPerson(t.Context(), "admin@lab.local"), StartSession{Name: "sre", NoWorkspace: true})
			require.NoError(t, err)
			assert.Empty(t, apps.calls)
		})
	}
}

// muster failing to answer for an App does not block the start: the egress
// gateway still gets the credential from muster only, which stays the gate.
func TestStartSessionStartsWhenMusterDoesNotAnswerForAnApp(t *testing.T) {
	apps := &fakeProviderApps{err: map[string]error{"gitlab": errors.New("Provider App 'gitlab' not found")}}
	svc := newProviderAppFixture(t, apps, "gitlab")
	_, err := svc.StartSession(asPerson(t.Context(), "admin@lab.local"), StartSession{Name: "sre", NoWorkspace: true})
	require.NoError(t, err)
	assert.Equal(t, []string{"gitlab"}, apps.calls)
}
