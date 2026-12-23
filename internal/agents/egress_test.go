package agents

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"
)

func TestEgressReadBack(t *testing.T) {
	values := map[string]any{"agent": map[string]any{"egress": []any{"https://github.com:443", 7}}}
	require.Equal(t, []string{"https://github.com:443"}, egressFromValues(values))
	require.Nil(t, egressFromValues(map[string]any{"agent": map[string]any{}}))
	obj := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"egress": []any{"https://*.githubusercontent.com"}}}}
	require.Equal(t, []string{"https://*.githubusercontent.com"}, egressFromObject(obj, nil))
	require.Nil(t, egressFromObject(&unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{}}}, nil))
}

// A tls:// destination passes create, validate and update into agent.egress
// unchanged; one without a port is refused by the chart's schema before
// anything is written.
func TestTLSEgressOnCreateValidateAndUpdate(t *testing.T) {
	f := seeded(t)
	ctx := t.Context()
	tls := []string{"tls://db.example.com:5432", "https://github.com"}
	spec := Spec{Name: "dba", ModelConfig: "default-model-config", Toolset: []string{"preset:read-only"}, Egress: tls}

	dry, err := f.svc.ValidateCreate(ctx, spec)
	require.NoError(t, err)
	require.True(t, dry.Valid, dry.Errors)
	_, err = f.svc.Create(ctx, spec)
	require.NoError(t, err)
	require.Equal(t, []any{"tls://db.example.com:5432", "https://github.com"}, mustValues(mustGet(t, f, "dba"))["agent"].(map[string]any)["egress"])

	res, err := f.svc.Update(ctx, Update{Name: "verifier", Egress: &[]string{"tls://*.kafka.example.com:9093"}})
	require.NoError(t, err)
	require.Equal(t, []any{"tls://*.kafka.example.com:9093"}, res.After["agent"].(map[string]any)["egress"])

	const want = `/agent/egress/0: 'tls://db.example.com' does not match pattern`
	spec.Name, spec.Egress = "dba-2", []string{"tls://db.example.com"}
	_, err = f.svc.Create(ctx, spec)
	require.ErrorIs(t, err, ErrInvalid)
	require.ErrorContains(t, err, want)
	dry, err = f.svc.ValidateCreate(ctx, spec)
	require.NoError(t, err)
	require.False(t, dry.Valid)
	require.True(t, containsLine(dry.Errors, want), dry.Errors)
	_, err = f.svc.Update(ctx, Update{Name: "verifier", Egress: &[]string{"tls://db.example.com"}})
	require.ErrorIs(t, err, ErrInvalid)
	require.ErrorContains(t, err, want)
}

// egressPolicy is an EgressPolicy of ns; an origin given as "origin|header"
// carries a credential sent in that header.
func egressPolicy(ns, name string, origins ...string) *unstructured.Unstructured {
	dests := make([]any, 0, len(origins))
	for _, o := range origins {
		origin, header, _ := strings.Cut(o, "|")
		d := map[string]any{"origin": origin}
		if header != "" {
			d["authentication"] = map[string]any{"header": header, "prefix": "Bearer ", "secretKeyRef": map[string]any{"name": name + "-token", "key": "token"}}
		}
		dests = append(dests, d)
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": kagentAPI, "kind": "EgressPolicy",
		"metadata": map[string]any{"name": name, "namespace": ns},
		"spec":     map[string]any{"destinations": dests},
	}}
}

func TestEgressPolicyRefsReadBack(t *testing.T) {
	values := map[string]any{"agent": map[string]any{"egressPolicyRefs": []any{"github", 7}}}
	require.Equal(t, []string{"github"}, egressPolicyRefsFromValues(values))
	require.Nil(t, egressPolicyRefsFromValues(map[string]any{}))
	obj := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"egressPolicyRefs": []any{map[string]any{"name": "github"}, map[string]any{"name": "go-modules"}}}}}
	require.Equal(t, []string{"github", "go-modules"}, egressPolicyRefsFromObject(obj))
	require.Nil(t, egressPolicyRefsFromObject(&unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{}}}))
}

// list_egress_policies reports each origin and, for one with a credential,
// its header and the Secret and key the value comes from, by name; it never
// reads a Secret, and a destination without a credential names none.
func TestListEgressPolicies(t *testing.T) {
	f := seeded(t)
	mustCreate(t, f, egressGVR, egressPolicy("kagent", "go-modules", "https://proxy.golang.org", "https://sum.golang.org"))
	mustCreate(t, f, egressGVR, egressPolicy("kagent", "github", "https://api.github.com|Authorization", "https://github.com"))
	mustCreate(t, f, egressGVR, egressPolicy("tenant", "elsewhere", "https://example.com"))

	list, err := f.svc.ListEgressPolicies(t.Context(), Location{})
	require.NoError(t, err)
	for i := range list {
		require.NotEmpty(t, list[i].ETag)
		list[i].ETag = ""
	}
	require.Equal(t, []EgressPolicy{
		{Name: "github", Namespace: "kagent", Destinations: []EgressDestination{
			{Origin: "https://api.github.com", CredentialHeader: "Authorization", CredentialSecret: "github-token", CredentialKey: "token"},
			{Origin: "https://github.com"},
		}},
		{Name: "go-modules", Namespace: "kagent", Destinations: []EgressDestination{{Origin: "https://proxy.golang.org"}, {Origin: "https://sum.golang.org"}}},
	}, list)
	b, err := json.Marshal(list)
	require.NoError(t, err)
	require.Contains(t, string(b), `{"origin":"https://api.github.com","credentialHeader":"Authorization","credentialSecret":"github-token","credentialKey":"token"}`)
	require.Contains(t, string(b), `{"origin":"https://github.com"}`)
	require.NotContains(t, string(b), "Bearer")
	requireNoSecretRead(t, f, "egresspolicies")
}

// A secretKeyRef without a name names no credential: the key goes only with
// the Secret's name, as on a ModelConfig.
func TestEgressPolicyOfNamesNoKeyWithoutTheSecret(t *testing.T) {
	obj := egressPolicy("kagent", "github", "https://api.github.com|Authorization")
	dests, _, _ := unstructured.NestedSlice(obj.Object, "spec", "destinations")
	delete(dests[0].(map[string]any)["authentication"].(map[string]any)["secretKeyRef"].(map[string]any), "name")
	require.NoError(t, unstructured.SetNestedSlice(obj.Object, dests, "spec", "destinations"))
	require.Equal(t, []EgressDestination{{Origin: "https://api.github.com", CredentialHeader: "Authorization"}}, EgressPolicyOf(obj).Destinations)
}

// requireNoSecretRead fails when the fixture's clients were asked for a
// Secret: a list names a credential's Secret, never reads it. listed is the
// resource the list read, which the recorded actions must hold, so the check
// cannot pass on a client the fixture does not record.
func requireNoSecretRead(t *testing.T, f *fixture, listed string) {
	t.Helper()
	require.True(t, slices.ContainsFunc(f.dyn.Actions(), func(a k8stesting.Action) bool {
		return a.GetVerb() == "list" && a.GetResource().Resource == listed
	}), "the fixture recorded no list of %s", listed)
	for _, a := range f.dyn.Actions() {
		require.NotEqual(t, "secrets", a.GetResource().Resource, "dynamic %s", a.GetVerb())
	}
	for _, a := range f.typed.Actions() {
		require.NotEqual(t, "secrets", a.GetResource().Resource, "typed %s", a.GetVerb())
	}
}

// egressPolicyRefs pass create, validate and update into
// agent.egressPolicyRefs, render as the Agent's spec.egressPolicyRefs and
// read back on get; a name with no EgressPolicy in the namespace is refused,
// naming the entry and the valid ones.
func TestEgressPolicyRefsOnCreateValidateUpdateAndGet(t *testing.T) {
	f := seeded(t)
	ctx := t.Context()
	mustCreate(t, f, egressGVR, egressPolicy("kagent", "github", "https://github.com"))
	mustCreate(t, f, egressGVR, egressPolicy("kagent", "go-modules", "https://proxy.golang.org"))
	spec := Spec{Name: "gopher", ModelConfig: "default-model-config", Toolset: []string{"preset:read-only"}, Egress: []string{"https://example.com"}, EgressPolicyRefs: []string{"github", "go-modules"}}

	dry, err := f.svc.ValidateCreate(ctx, spec)
	require.NoError(t, err)
	require.True(t, dry.Valid, dry.Errors)
	require.Contains(t, dry.Manifests.HelmRelease, "egressPolicyRefs")
	rendered := f.dryRuns.last("Agent")
	require.NotNil(t, rendered)
	require.Equal(t, []string{"github", "go-modules"}, egressPolicyRefsFromObject(rendered))

	_, err = f.svc.Create(ctx, spec)
	require.NoError(t, err)
	agentBlock := mustValues(mustGet(t, f, "gopher"))["agent"].(map[string]any)
	require.Equal(t, []any{"github", "go-modules"}, agentBlock["egressPolicyRefs"])
	require.Equal(t, []any{"https://example.com"}, agentBlock["egress"])
	got, err := f.svc.Get(ctx, Location{}, "gopher")
	require.NoError(t, err)
	require.Equal(t, []string{"github", "go-modules"}, got.EgressPolicyRefs)

	res, err := f.svc.Update(ctx, Update{Name: "gopher", EgressPolicyRefs: &[]string{"go-modules"}})
	require.NoError(t, err)
	require.Equal(t, []any{"go-modules"}, res.After["agent"].(map[string]any)["egressPolicyRefs"])
	require.Equal(t, []any{"https://example.com"}, res.After["agent"].(map[string]any)["egress"])
	res, err = f.svc.Update(ctx, Update{Name: "gopher", EgressPolicyRefs: &[]string{}})
	require.NoError(t, err)
	require.NotContains(t, res.After["agent"].(map[string]any), "egressPolicyRefs")

	const want = `egressPolicyRefs: EgressPolicy "npm" does not exist in namespace kagent; valid: github, go-modules`
	spec.Name, spec.EgressPolicyRefs = "gopher-2", []string{"github", "npm"}
	_, err = f.svc.Create(ctx, spec)
	require.ErrorIs(t, err, ErrInvalid)
	require.ErrorContains(t, err, want)
	dry, err = f.svc.ValidateCreate(ctx, spec)
	require.NoError(t, err)
	require.False(t, dry.Valid)
	require.True(t, containsLine(dry.Errors, want), dry.Errors)
	_, err = f.svc.Update(ctx, Update{Name: "gopher", EgressPolicyRefs: &[]string{"npm"}})
	require.ErrorIs(t, err, ErrInvalid)
	require.ErrorContains(t, err, `EgressPolicy "npm" does not exist`)
	upd, err := f.svc.ValidateUpdate(ctx, Update{Name: "gopher", EgressPolicyRefs: &[]string{"npm"}})
	require.NoError(t, err)
	require.False(t, upd.Valid)
	require.True(t, containsLine(upd.Errors, `EgressPolicy "npm" does not exist`), upd.Errors)
}

// A namespace without EgressPolicies says so instead of listing none.
func TestEgressPolicyRefsWithoutPolicies(t *testing.T) {
	f := seeded(t)
	_, err := f.svc.Create(t.Context(), Spec{Name: "gopher", ModelConfig: "default-model-config", Toolset: []string{"preset:read-only"}, EgressPolicyRefs: []string{"github"}})
	require.ErrorIs(t, err, ErrInvalid)
	require.ErrorContains(t, err, `EgressPolicy "github" does not exist in namespace kagent (no EgressPolicies there`)
}

// An agent on a coding Harness reaches its Harness's origins and the
// EgressPolicies the platform curates only: an egressPolicyRefs entry that
// is not curated is refused, at create, validate and update, and on a move
// to a coding Harness of an agent that picks one; a curated one (the
// platform's label or agent-platform-operator's copy) is taken.
func TestEgressPolicyRefsOnCodingHarness(t *testing.T) {
	const want = "egressPolicyRefs github: an agent on coding Harness claude reaches its Harness's origins, which the platform sets, and the EgressPolicies the platform curates"
	f, ctx := claudeFixture(t, coderValues("preset:read-only"))
	mustCreate(t, f, egressGVR, egressPolicy("kagent", "github", "https://github.com"))
	forge := egressPolicy("kagent", "forge", "https://gitlab.example.com")
	forge.SetLabels(map[string]string{CuratedLabel: "true"})
	mustCreate(t, f, egressGVR, forge)
	chatgpt := egressPolicy("kagent", "chatgpt", "https://chatgpt.com")
	chatgpt.SetLabels(map[string]string{OperatorObjectLabel: "curated"})
	mustCreate(t, f, egressGVR, chatgpt)

	spec := coderSpec("preset:read-only")
	spec.Name, spec.EgressPolicyRefs = "coder-2", []string{"forge", "github"}
	_, err := f.svc.Create(ctx, spec)
	require.ErrorIs(t, err, ErrInvalid)
	require.ErrorContains(t, err, want)
	dry, err := f.svc.ValidateCreate(ctx, spec)
	require.NoError(t, err)
	require.True(t, containsLine(dry.Errors, want), dry.Errors)

	_, err = f.svc.Update(ctx, Update{Name: "coder", EgressPolicyRefs: &[]string{"github"}})
	require.ErrorIs(t, err, ErrInvalid)
	require.ErrorContains(t, err, want)

	spec.EgressPolicyRefs = []string{"forge", "chatgpt"}
	dry, err = f.svc.ValidateCreate(ctx, spec)
	require.NoError(t, err)
	require.True(t, dry.Valid, dry.Errors)
	_, err = f.svc.Create(ctx, spec)
	require.NoError(t, err)
	require.Equal(t, []any{"forge", "chatgpt"}, mustValues(mustGet(t, f, "coder-2"))["agent"].(map[string]any)["egressPolicyRefs"])
	res, err := f.svc.Update(ctx, Update{Name: "coder", EgressPolicyRefs: &[]string{"chatgpt"}})
	require.NoError(t, err)
	require.Equal(t, []any{"chatgpt"}, res.After["agent"].(map[string]any)["egressPolicyRefs"])

	_, err = f.svc.Update(ctx, Update{Name: "verifier", EgressPolicyRefs: &[]string{"github"}})
	require.NoError(t, err)
	claude := "claude"
	_, err = f.svc.Update(ctx, Update{Name: "verifier", Harness: &claude})
	require.ErrorIs(t, err, ErrInvalid)
	require.ErrorContains(t, err, "egressPolicyRefs github: an agent on coding Harness claude")
}

// On kagent 2 the template sits under spec.template.inline and the agent's own
// origins are the EgressPolicy <agent>-egress, which the view reports as its
// egress, not as a picked policy.
func TestAgentFromAKagent2Object(t *testing.T) {
	obj := agentObject("kagent", "sre", "sre", "kagent", true, true)
	template, _, _ := unstructured.NestedMap(obj.Object, "spec", "template")
	require.NoError(t, unstructured.SetNestedMap(obj.Object, map[string]any{"inline": template}, "spec", "template"))
	require.NoError(t, unstructured.SetNestedSlice(obj.Object, []any{
		map[string]any{"name": "github"},
		map[string]any{"name": "sre-egress"},
	}, "spec", "egressPolicyRefs"))
	own := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": kagentAPI, "kind": "EgressPolicy",
		"metadata": map[string]any{"name": "sre-egress", "namespace": "kagent"},
		"spec": map[string]any{"destinations": []any{
			map[string]any{"origin": "https://github.com:443"},
			map[string]any{"origin": "tls://db.example.com:5432"},
		}},
	}}

	a := agentFromObject(obj, nil, own, nil)
	require.Equal(t, "desc sre", a.Description)
	require.Equal(t, "default-model-config", a.ModelConfig)
	require.Equal(t, "You are sre", a.SystemMessage)
	require.Len(t, a.Skills, 1)
	require.Equal(t, []ToolBinding{{Server: "sre"}}, a.Tools)
	require.Equal(t, []string{"https://github.com:443", "tls://db.example.com:5432"}, a.Egress)
	require.Equal(t, []string{"github"}, a.EgressPolicyRefs)

	require.Nil(t, agentFromObject(obj, nil, nil, nil).Egress, "no readable policy: no origins, never another agent's")
	require.Equal(t, "sre-egress", ownEgressPolicyName(obj))
	require.Empty(t, ownEgressPolicyName(agentObject("kagent", "sre", "sre", "kagent", true, true)), "kagent 1 carries spec.egress")

	require.NoError(t, unstructured.SetNestedMap(obj.Object, map[string]any{"ref": map[string]any{"name": "shared"}}, "spec", "template"))
	a = agentFromObject(obj, nil, own, nil)
	require.Equal(t, []string{"https://github.com:443", "tls://db.example.com:5432"}, a.Egress, "an Agent on an AgentTemplate is kagent 2 too")
	require.Equal(t, []string{"github"}, a.EgressPolicyRefs)
	require.Nil(t, agentTemplate(obj))
}

// list_egress_policies reports a credential a credentialProvider serves and
// each override with its path prefix and credential, and marks a policy the
// platform curates and agent-platform-operator's copy of one as curated.
func TestListEgressPoliciesProvidersOverridesAndCurated(t *testing.T) {
	f := seeded(t)
	forge := egressPolicy("kagent", "github", "https://github.com")
	require.NoError(t, unstructured.SetNestedSlice(forge.Object, []any{map[string]any{
		"origin": "https://github.com",
		"authentication": map[string]any{"header": "Authorization", "prefix": "Basic ",
			"credentialProvider": map[string]any{"name": "muster.giantswarm.io", "path": "github/git"}},
		"overrides": []any{map[string]any{
			"match": map[string]any{"path": map[string]any{"prefix": "/api/"}},
			"authentication": map[string]any{"header": "Authorization", "prefix": "Bearer ",
				"credentialProvider": map[string]any{"name": "muster.giantswarm.io", "path": "github/api"}},
		}},
	}}, "spec", "destinations"))
	forge.SetLabels(map[string]string{CuratedLabel: "true"})
	mustCreate(t, f, egressGVR, forge)
	copied := egressPolicy("kagent", "chatgpt", "https://chatgpt.com")
	copied.SetLabels(map[string]string{OperatorObjectLabel: "curated"})
	mustCreate(t, f, egressGVR, copied)
	notCurated := egressPolicy("kagent", "go-modules", "https://proxy.golang.org")
	notCurated.SetLabels(map[string]string{CuratedLabel: "false"})
	mustCreate(t, f, egressGVR, notCurated)

	list, err := f.svc.ListEgressPolicies(t.Context(), Location{})
	require.NoError(t, err)
	for i := range list {
		require.NotEmpty(t, list[i].ETag)
		list[i].ETag = ""
	}
	provider := func(path string) *EgressCredentialProvider {
		return &EgressCredentialProvider{Name: "muster.giantswarm.io", Path: path}
	}
	require.Equal(t, []EgressPolicy{
		{Name: "chatgpt", Namespace: "kagent", Destinations: []EgressDestination{{Origin: "https://chatgpt.com"}}, Curated: true},
		{Name: "github", Namespace: "kagent", Curated: true, Destinations: []EgressDestination{{
			Origin: "https://github.com", CredentialHeader: "Authorization", CredentialProvider: provider("github/git"),
			Overrides: []EgressOverride{{PathPrefix: "/api/", CredentialHeader: "Authorization", CredentialProvider: provider("github/api")}},
		}}},
		{Name: "go-modules", Namespace: "kagent", Destinations: []EgressDestination{{Origin: "https://proxy.golang.org"}}},
	}, list)
	b, err := json.Marshal(list[1])
	require.NoError(t, err)
	require.JSONEq(t, `{"name":"github","namespace":"kagent","curated":true,"destinations":[{"origin":"https://github.com","credentialHeader":"Authorization",
		"credentialProvider":{"name":"muster.giantswarm.io","path":"github/git"},
		"overrides":[{"pathPrefix":"/api/","credentialHeader":"Authorization","credentialProvider":{"name":"muster.giantswarm.io","path":"github/api"}}]}]}`, string(b))
	requireNoSecretRead(t, f, "egresspolicies")
}

// An agent whose own origins would render as a curated EgressPolicy
// (<agent>-egress) is refused at create, validate and update; one without
// origins of its own, or whose <agent>-egress is not curated, is not.
func TestOwnEgressRefusedOverACuratedPolicy(t *testing.T) {
	f := seeded(t)
	ctx := t.Context()
	curated := egressPolicy("kagent", "gopher-egress", "https://github.com")
	curated.SetLabels(map[string]string{OperatorObjectLabel: "curated"})
	mustCreate(t, f, egressGVR, curated)
	const want = "EgressPolicy kagent/gopher-egress, which the platform curates"

	spec := Spec{Name: "gopher", ModelConfig: "default-model-config", Toolset: []string{"preset:read-only"}, Egress: []string{"https://example.com"}}
	_, err := f.svc.Create(ctx, spec)
	require.ErrorIs(t, err, ErrConflict)
	require.ErrorContains(t, err, want)
	dry, err := f.svc.ValidateCreate(ctx, spec)
	require.NoError(t, err)
	require.False(t, dry.Valid)
	require.True(t, containsLine(dry.Errors, want), dry.Errors)

	spec.Egress = nil
	_, err = f.svc.Create(ctx, spec)
	require.NoError(t, err)
	_, err = f.svc.Update(ctx, Update{Name: "gopher", Egress: &[]string{"https://example.com"}})
	require.ErrorIs(t, err, ErrConflict)
	require.ErrorContains(t, err, want)

	mustCreate(t, f, egressGVR, egressPolicy("kagent", "verifier-egress", "https://github.com"))
	_, err = f.svc.Update(ctx, Update{Name: "verifier", Egress: &[]string{"https://example.com"}})
	require.NoError(t, err)
}

// A coding agent reaches a Harness origin that a curated EgressPolicy
// carries through that policy, with the Session person's credential, rather
// than as a raw origin of its own: the policy joins egressPolicyRefs and the
// origin leaves egress. A policy the platform does not curate is not used.
func TestCodingAgentReachesCuratedHarnessOriginsThroughThePolicy(t *testing.T) {
	f, ctx := claudeFixture(t, nil)
	mustCreate(t, f, egressGVR, egressPolicy("kagent", "mirror", "https://*.githubusercontent.com"))
	spec := coderSpec("preset:read-only")

	_, err := f.svc.Create(ctx, spec)
	require.NoError(t, err)
	agent := mustValues(mustGet(t, f, "coder"))["agent"].(map[string]any)
	require.Equal(t, []any{"https://github.com", "https://*.githubusercontent.com"}, agent["egress"], "no curated policy: the Harness's raw origins")
	require.NotContains(t, agent, "egressPolicyRefs")

	github := egressPolicy("kagent", "github", "https://github.com", "https://api.github.com")
	github.SetLabels(map[string]string{OperatorObjectLabel: "curated"})
	mustCreate(t, f, egressGVR, github)
	res, err := f.svc.Update(ctx, Update{Name: "coder", Toolset: &[]string{"preset:read-only"}})
	require.NoError(t, err)
	agent = res.After["agent"].(map[string]any)
	require.Equal(t, []any{"https://*.githubusercontent.com"}, agent["egress"])
	require.Equal(t, []any{"github"}, agent["egressPolicyRefs"])
}

func TestReferCuratedEgress(t *testing.T) {
	curated := CuratedEgressOrigins([]EgressPolicy{
		{Name: "github", Curated: true, Destinations: []EgressDestination{{Origin: "https://github.com"}, {Origin: "https://api.github.com"}}},
		{Name: "chatgpt", Curated: true, Destinations: []EgressDestination{{Origin: "https://chatgpt.com"}}},
		{Name: "own", Destinations: []EgressDestination{{Origin: "https://pypi.org"}}},
	})
	require.Equal(t, map[string][]string{"https://github.com": {"github"}, "https://api.github.com": {"github"}, "https://chatgpt.com": {"chatgpt"}}, curated)

	block := map[string]any{"egress": []any{"https://github.com", "https://pypi.org", "https://api.github.com"}, "egressPolicyRefs": []any{"own"}}
	moved, added := ReferCuratedEgress(block, curated)
	require.Equal(t, []string{"https://github.com", "https://api.github.com"}, moved)
	require.Equal(t, []string{"github"}, added)
	require.Equal(t, map[string]any{"egress": []any{"https://pypi.org"}, "egressPolicyRefs": []any{"own", "github"}}, block)

	block = map[string]any{"egress": []any{"https://chatgpt.com"}, "egressPolicyRefs": []any{"chatgpt"}}
	moved, added = ReferCuratedEgress(block, curated)
	require.Equal(t, []string{"https://chatgpt.com"}, moved)
	require.Empty(t, added, "referenced already")
	require.Equal(t, map[string]any{"egress": []any{}, "egressPolicyRefs": []any{"chatgpt"}}, block, "egress stays stated")

	block = map[string]any{"egress": []any{"https://pypi.org"}}
	moved, added = ReferCuratedEgress(block, curated)
	require.Empty(t, moved)
	require.Empty(t, added)
	require.Equal(t, map[string]any{"egress": []any{"https://pypi.org"}}, block)
}

// A caller who may not list the namespace's EgressPolicies writes a coding
// agent with its Harness's raw origins; an egressPolicyRefs entry is then
// refused as forbidden, since whether it is curated cannot be read.
func TestCodingAgentWhenEgressPoliciesCannotBeListed(t *testing.T) {
	f, ctx := claudeFixture(t, nil)
	f.dyn.PrependReactor("list", "egresspolicies", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, forbiddenErr("egresspolicies")
	})
	spec := coderSpec("preset:read-only")

	_, err := f.svc.Create(ctx, spec)
	require.NoError(t, err)
	require.Equal(t, []any{"https://github.com", "https://*.githubusercontent.com"}, mustValues(mustGet(t, f, "coder"))["agent"].(map[string]any)["egress"])

	spec.Name, spec.EgressPolicyRefs = "coder-2", []string{"github"}
	_, err = f.svc.Create(ctx, spec)
	require.ErrorIs(t, err, ErrForbidden)
}

func TestCanonicalOrigin(t *testing.T) {
	for origin, want := range map[string]string{
		"https://github.com":                  "https://github.com",
		"https://GitHub.com:443":              "https://github.com",
		"http://example.com:80":               "http://example.com",
		"http://example.com:443":              "http://example.com:443",
		"https://*.githubusercontent.com:443": "https://*.githubusercontent.com",
		"https://models.example.com:8443":     "https://models.example.com:8443",
		"tls://db.example.com:443":            "tls://db.example.com:443",
		"not an origin":                       "not an origin",
	} {
		require.Equal(t, want, canonicalOrigin(origin), origin)
	}
}

// An origin that spells out its scheme's default port is the origin a curated
// policy carries without it, and the other way round.
func TestReferCuratedEgressComparesCanonicalOrigins(t *testing.T) {
	curated := CuratedEgressOrigins([]EgressPolicy{
		{Name: "github", Curated: true, Destinations: []EgressDestination{{Origin: "https://github.com:443"}, {Origin: "https://api.github.com"}}},
	})
	block := map[string]any{"egress": []any{"https://github.com", "https://api.github.com:443"}}
	moved, added := ReferCuratedEgress(block, curated)
	require.Equal(t, []string{"https://github.com", "https://api.github.com:443"}, moved)
	require.Equal(t, []string{"github"}, added)
}

func TestKeylessModelOrigin(t *testing.T) {
	subscription := func(mutate func(spec map[string]any)) *unstructured.Unstructured {
		mc := modelConfig("kagent", "chatgpt-subscription", "OpenAI", "gpt-5.6-luna")
		spec := mc.Object["spec"].(map[string]any)
		spec["openAI"] = map[string]any{"apiFormat": "responses", "baseUrl": "https://chatgpt.com/backend-api/codex"}
		if mutate != nil {
			mutate(spec)
		}
		return mc
	}
	baseURL := func(u string) func(map[string]any) {
		return func(spec map[string]any) { spec["openAI"].(map[string]any)["baseUrl"] = u }
	}
	tests := []struct {
		name string
		mc   *unstructured.Unstructured
		want string
	}{
		{"keyless model", subscription(nil), "https://chatgpt.com"},
		{"default port dropped, host lowercased", subscription(baseURL("https://ChatGPT.com:443/backend-api/codex")), "https://chatgpt.com"},
		{"other port kept", subscription(baseURL("https://models.example.com:8443/v1")), "https://models.example.com:8443"},
		{"key of its own", subscription(func(spec map[string]any) { spec["apiKeySecret"] = "openai" }), ""},
		{"actor JWT", subscription(func(spec map[string]any) { spec["actorJwt"] = map[string]any{"audiences": []any{"models"}} }), ""},
		{"token passthrough", subscription(func(spec map[string]any) { spec["tokenPassthrough"] = true }), ""},
		{"no baseUrl", modelConfig("kagent", "gpt", "OpenAI", "gpt-5.1-codex"), ""},
		{"relative baseUrl", subscription(baseURL("/v1")), ""},
		{"unknown provider", modelConfig("kagent", "x", "Unknown", "x"), ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, KeylessModelOrigin(tt.mc))
		})
	}
}

func TestReferModelEgress(t *testing.T) {
	curated := map[string][]string{"https://chatgpt.com": {"chatgpt"}, "https://github.com": {"github"}}

	block := map[string]any{"egressPolicyRefs": []any{"github"}}
	added, removed := ReferModelEgress(block, curated, "https://chatgpt.com", "", nil)
	require.Equal(t, []string{"chatgpt"}, added)
	require.Empty(t, removed)
	require.Equal(t, []any{"github", "chatgpt"}, block["egressPolicyRefs"])

	added, removed = ReferModelEgress(block, curated, "https://chatgpt.com", "https://chatgpt.com", nil)
	require.Empty(t, added, "referenced already")
	require.Empty(t, removed, "same model")

	added, removed = ReferModelEgress(block, curated, "", "https://chatgpt.com", []string{"github"})
	require.Empty(t, added)
	require.Equal(t, []string{"chatgpt"}, removed, "the model moved to a key of its own")
	require.Equal(t, []any{"github"}, block["egressPolicyRefs"])

	block = map[string]any{"egressPolicyRefs": []any{"github"}}
	added, removed = ReferModelEgress(block, map[string][]string{"https://github.com": {"github"}}, "", "https://github.com", []string{"github"})
	require.Empty(t, added)
	require.Empty(t, removed, "the Harness's origins keep it")

	block = map[string]any{"egressPolicyRefs": []any{"chatgpt"}}
	_, removed = ReferModelEgress(block, curated, "", "https://chatgpt.com", nil)
	require.Equal(t, []string{"chatgpt"}, removed)
	require.NotContains(t, block, "egressPolicyRefs", "no reference left")

	block = map[string]any{}
	added, removed = ReferModelEgress(block, curated, "https://models.example.com", "", nil)
	require.Empty(t, added, "no curated policy holds the origin")
	require.Empty(t, removed)
	require.Equal(t, map[string]any{}, block)
}

// A coding agent on a model without a key of its own reaches the model through
// the curated EgressPolicy that holds its origin, with the Session person's
// credential; moved to a model with a key, it loses that reference.
func TestCodingAgentReachesAKeylessModelThroughThePolicy(t *testing.T) {
	f, ctx := codingFixture(t)
	chatgpt := egressPolicy("kagent", "chatgpt", "https://chatgpt.com")
	chatgpt.SetLabels(map[string]string{OperatorObjectLabel: "curated"})
	mustCreate(t, f, egressGVR, chatgpt)
	subscription := modelConfig("kagent", "chatgpt-subscription", "OpenAI", "gpt-5.6-luna")
	subscription.Object["spec"].(map[string]any)["openAI"] = map[string]any{"apiFormat": "responses", "baseUrl": "https://chatgpt.com/backend-api/codex"}
	mustCreate(t, f, f.svc.modelConfigGVR(), subscription)
	keyed := modelConfig("kagent", "openai-key", "OpenAI", "gpt-5.1-codex")
	keyed.Object["spec"].(map[string]any)["openAI"] = map[string]any{"apiFormat": "responses", "baseUrl": "https://chatgpt.com/backend-api/codex"}
	keyed.Object["spec"].(map[string]any)["apiKeySecret"] = "openai"
	mustCreate(t, f, f.svc.modelConfigGVR(), keyed)

	spec := coderSpec("preset:read-only")
	spec.Harness, spec.ModelConfig = "codex", "chatgpt-subscription"
	_, err := f.svc.Create(ctx, spec)
	require.NoError(t, err)
	require.Equal(t, []any{"chatgpt"}, mustValues(mustGet(t, f, "coder"))["agent"].(map[string]any)["egressPolicyRefs"])

	model := "openai-key"
	res, err := f.svc.Update(ctx, Update{Name: "coder", ModelConfig: &model})
	require.NoError(t, err)
	require.NotContains(t, res.After["agent"].(map[string]any), "egressPolicyRefs", "a key of its own: no person's credential")
}

// keylessModelFixture is codingFixture with a curated EgressPolicy chatgpt, a
// model without a key of its own behind it and one with a key.
func keylessModelFixture(t *testing.T) (*fixture, context.Context) {
	t.Helper()
	f, ctx := codingFixture(t)
	for name, origin := range map[string]string{"chatgpt": "https://chatgpt.com", "github": "https://github.com"} {
		policy := egressPolicy("kagent", name, origin)
		policy.SetLabels(map[string]string{OperatorObjectLabel: "curated"})
		mustCreate(t, f, egressGVR, policy)
	}
	for name, key := range map[string]string{"chatgpt-subscription": "", "openai-key": "openai"} {
		mc := modelConfig("kagent", name, "OpenAI", "gpt-5.6-luna")
		spec := mc.Object["spec"].(map[string]any)
		spec["openAI"] = map[string]any{"apiFormat": "responses", "baseUrl": "https://chatgpt.com/backend-api/codex"}
		if key != "" {
			spec["apiKeySecret"] = key
		}
		mustCreate(t, f, f.svc.modelConfigGVR(), mc)
	}
	return f, ctx
}

// An agent on a kagent Harness reaches a model without a key of its own as a
// coding agent does: through the curated EgressPolicy of the model's origin, at
// validate, create and every change of model.
func TestKagentAgentReachesAKeylessModelThroughThePolicy(t *testing.T) {
	f, ctx := keylessModelFixture(t)
	refs := func(values map[string]any) any { return values["agent"].(map[string]any)["egressPolicyRefs"] }
	spec := Spec{Name: "gopher", ModelConfig: "chatgpt-subscription", Toolset: []string{"preset:read-only"}}

	dry, err := f.svc.ValidateCreate(ctx, spec)
	require.NoError(t, err)
	require.True(t, dry.Valid, dry.Errors)
	raw, err := json.Marshal(dry)
	require.NoError(t, err)
	require.Contains(t, string(raw), "chatgpt\\n", "the manifests name the policy")
	_, err = f.svc.Create(ctx, spec)
	require.NoError(t, err)
	require.Equal(t, []any{"chatgpt"}, refs(mustValues(mustGet(t, f, "gopher"))))

	keyed, keyless := "openai-key", "chatgpt-subscription"
	res, err := f.svc.Update(ctx, Update{Name: "gopher", ModelConfig: &keyed})
	require.NoError(t, err)
	require.Nil(t, refs(res.After), "a key of its own: no person's credential")
	res, err = f.svc.Update(ctx, Update{Name: "gopher", ModelConfig: &keyless})
	require.NoError(t, err)
	require.Equal(t, []any{"chatgpt"}, refs(res.After))
	res, err = f.svc.Update(ctx, Update{Name: "gopher", EgressPolicyRefs: &[]string{"github"}})
	require.NoError(t, err)
	require.Equal(t, []any{"github", "chatgpt"}, refs(res.After), "the model still needs its policy")
	res, err = f.svc.Update(ctx, Update{Name: "gopher", ModelConfig: &keyed, EgressPolicyRefs: &[]string{"chatgpt"}})
	require.NoError(t, err)
	require.Equal(t, []any{"chatgpt"}, refs(res.After), "named by the caller")
}

// An agent that leaves a coding Harness leaves the curated policies of that
// Harness's origins behind and keeps its model's.
func TestLeavingACodingHarnessDropsItsCuratedPolicies(t *testing.T) {
	f, ctx := keylessModelFixture(t)
	spec := coderSpec("preset:read-only")
	spec.Harness, spec.ModelConfig = "codex", "chatgpt-subscription"
	_, err := f.svc.Create(ctx, spec)
	require.NoError(t, err)
	require.ElementsMatch(t, []any{"github", "chatgpt"}, mustValues(mustGet(t, f, "coder"))["agent"].(map[string]any)["egressPolicyRefs"])

	kagentHarness := "kagent"
	res, err := f.svc.Update(ctx, Update{Name: "coder", Harness: &kagentHarness})
	require.NoError(t, err)
	agent := res.After["agent"].(map[string]any)
	require.Equal(t, []any{"chatgpt"}, agent["egressPolicyRefs"])
	require.NotContains(t, agent, "egress")

	res, err = f.svc.Update(ctx, Update{Name: "coder", Harness: &kagentHarness, EgressPolicyRefs: &[]string{"github"}})
	require.NoError(t, err)
	require.Equal(t, []any{"github", "chatgpt"}, res.After["agent"].(map[string]any)["egressPolicyRefs"], "named by the caller")
}

// A caller who may not list EgressPolicies still creates an agent on such a
// model, without the reference.
func TestKagentAgentOnAKeylessModelWhenPoliciesCannotBeListed(t *testing.T) {
	f, ctx := keylessModelFixture(t)
	f.dyn.PrependReactor("list", "egresspolicies", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, forbiddenErr("egresspolicies")
	})
	_, err := f.svc.Create(ctx, Spec{Name: "gopher", ModelConfig: "chatgpt-subscription", Toolset: []string{"preset:read-only"}})
	require.NoError(t, err)
	require.NotContains(t, mustValues(mustGet(t, f, "gopher"))["agent"], "egressPolicyRefs")
}

// A cluster that does not serve EgressPolicies lists its agents without the
// origins those carry.
func TestListAgentsWithoutTheEgressPolicyCRD(t *testing.T) {
	f := seeded(t)
	f.dyn.PrependReactor("list", "egresspolicies", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewNotFound(egressGVR.GroupResource(), "")
	})
	st, err := f.svc.site(t.Context(), In("kagent"))
	require.NoError(t, err)
	policies, err := f.svc.egressPoliciesByName(t.Context(), st)
	require.NoError(t, err)
	require.Empty(t, policies)
}
