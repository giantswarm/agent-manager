package agents

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

const musterAuthority = "muster.giantswarm.io"

// fakeProviderApps answers core_auth_login app=<name> as muster would.
type fakeProviderApps struct {
	connected map[string]bool
	signIn    map[string]string
	err       map[string]error
	calls     []string
	tokens    []string
}

func (f *fakeProviderApps) ProviderAppSignIn(_ context.Context, bearer, app string) (bool, string, error) {
	f.calls, f.tokens = append(f.calls, app), append(f.tokens, bearer)
	return f.connected[app], f.signIn[app], f.err[app]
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

// newProviderAppFixture is agent sre referencing refs, beside the forge
// policies gitlab (App gitlab), chatgpt (App chatgpt), other (another
// credential provider) and plain (no credential provider).
func newProviderAppFixture(t *testing.T, apps *fakeProviderApps, refs ...string) *Service {
	t.Helper()
	objs := sessionAgent("sre", []any{"preset:read-only"})
	if len(refs) > 0 {
		list := make([]any, 0, len(refs))
		for _, r := range refs {
			list = append(list, map[string]any{"name": r})
		}
		require.NoError(t, unstructured.SetNestedSlice(objs[1].(*unstructured.Unstructured).Object, list, "spec", "egressPolicyRefs"))
	}
	objs = append(objs,
		runtime.Object(forgePolicy("gitlab", "gitlab", musterAuthority)),
		forgePolicy("chatgpt", "chatgpt", musterAuthority),
		forgePolicy("other", "vault", "vault.example.com"),
		egressPolicy("kagent", "plain", "https://example.com|Authorization"),
	)
	svc, _, _ := newBoundSessionFixtureWith(t, objs...)
	svc.cfg.ProviderApps, svc.cfg.MusterCredentialProvider = apps, musterAuthority
	return svc
}

// A start on an agent that reaches a forge with the person's own sign-in is
// refused auth_required, naming each App muster holds no grant of with how
// to grant it, until the person has; muster is asked as the caller, once
// per App, and only for the policies the agent references whose credential
// muster's provider serves.
func TestStartSessionAsksForTheProviderAppsTheAgentsPoliciesNeed(t *testing.T) {
	apps := &fakeProviderApps{
		signIn: map[string]string{"gitlab": "https://muster.example.com/oauth/start?s=1", "chatgpt": "Open https://auth.openai.com/codex/device and enter ABCD-1234"},
	}
	svc := newProviderAppFixture(t, apps, "gitlab", "chatgpt", "other", "plain")
	ctx := asPerson(t.Context(), "admin@lab.local")

	_, err := svc.StartSession(ctx, StartSession{Name: "sre", NoWorkspace: true})
	require.ErrorIs(t, err, ErrAuthRequired)
	assert.Contains(t, err.Error(), "provider App chatgpt: Open https://auth.openai.com/codex/device and enter ABCD-1234; provider App gitlab: https://muster.example.com/oauth/start?s=1")
	assert.Equal(t, []string{"chatgpt", "gitlab"}, apps.calls)
	assert.Equal(t, []string{callerToken, callerToken}, apps.tokens)

	apps.calls, apps.connected = nil, map[string]bool{"gitlab": true, "chatgpt": true}
	_, err = svc.StartSession(ctx, StartSession{Name: "sre", NoWorkspace: true})
	require.NoError(t, err)
	assert.Equal(t, []string{"chatgpt", "gitlab"}, apps.calls)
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
