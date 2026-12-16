package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/agent-manager/internal/agents"
	"github.com/giantswarm/agent-manager/internal/skills"
)

const (
	orgNS  = "agents-pay"
	secret = "agent-platform-shared-skills-token"
	repo   = "https://github.com/example/shared-skills"
)

func withRef(ref bool) map[string]any {
	git := map[string]any{"url": repo, "commit": "0123456789abcdef0123456789abcdef01234567"}
	if ref {
		git["credentialRef"] = map[string]any{"name": secret, "key": "token"}
	}
	return map[string]any{"extraAgentSpec": map[string]any{"skills": []any{map[string]any{"name": "runbooks", "source": map[string]any{"git": git}}}}}
}

// fakeAPI is agent-manager as the script sees it: each agent's live values,
// what git holds for a GitOps one, its open pull request, and its preparation
// status per generation.
type fakeAPI struct {
	info    agents.InfoResponse
	agents  map[string]*fakeAgent
	order   []string
	writes  []string
	listErr error
}

type fakeAgent struct {
	a agents.Agent
	// git is what the release's file in git holds (mode commit).
	git map[string]any
	// openPR is the URL of the agent's open pull request.
	openPR string
	// refuse, conflict, fail answer the update.
	refuse, conflict bool
	fail             error
	// verdicts is the preparation verdict per Agent generation.
	verdicts map[int64]string
	// agentGen, observed are the Agent object's generation and kagent's.
	agentGen, observed int64
	// hrObserved, hrStatus are the HelmRelease Ready condition's
	// observedGeneration and status.
	hrObserved int64
	hrStatus   string
}

func (f *fakeAPI) add(name, managed string, values map[string]any, opts func(*fakeAgent)) {
	fa := &fakeAgent{a: agents.Agent{Name: name, Namespace: orgNS, Managed: managed, Generation: 3, ETag: "e3", Values: values},
		verdicts: map[int64]string{1: agents.VerdictFailed}, agentGen: 1, observed: 1, hrObserved: 3, hrStatus: "True"}
	fa.git = values
	if opts != nil {
		opts(fa)
	}
	if f.agents == nil {
		f.agents = map[string]*fakeAgent{}
	}
	f.agents[name] = fa
	f.order = append(f.order, name)
}

func (f *fakeAPI) Info(context.Context) (agents.InfoResponse, error) { return f.info, nil }

func (f *fakeAPI) List(_ context.Context, ns string) ([]agents.Agent, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	var out []agents.Agent
	for _, n := range f.order {
		if f.agents[n].a.Namespace == ns {
			out = append(out, f.agents[n].a)
		}
	}
	return out, nil
}

func (f *fakeAPI) Status(_ context.Context, _, name string) (*agents.Status, error) {
	fa := f.agents[name]
	v := fa.verdicts[fa.agentGen]
	if v == "" {
		v = agents.VerdictProgressing
	}
	return &agents.Status{Verdict: v, Summary: "Harness: " + v + " fetching https://x-access-token:secret@github.com/example/shared-skills",
		Agent:       &agents.ObjectStatus{Exists: true, Generation: fa.agentGen, ObservedGeneration: fa.observed},
		HelmRelease: &agents.HelmReleaseStatus{Exists: true, Conditions: []agents.Condition{{Type: "Ready", Status: fa.hrStatus, ObservedGeneration: fa.hrObserved}}},
	}, nil
}

func (f *fakeAPI) Update(_ context.Context, _, name string, body updateBody) (*agents.UpdateResult, error) {
	fa := f.agents[name]
	switch {
	case fa.refuse:
		return nil, &apiError{Status: 400, Code: "invalid_request", Message: "skills source \"https://github.com/example/private\" cannot be fetched anonymously and is outside the configured shared repositories; no agent or credential was written"}
	case fa.conflict || body.ETag != fa.a.ETag:
		return nil, &apiError{Status: 409, Code: "conflict", Message: "agent changed since it was read"}
	case fa.fail != nil:
		return nil, fa.fail
	}
	current := fa.a.Values
	if body.Mode == agents.ModeCommit {
		current = fa.git
	}
	res := &agents.UpdateResult{After: current, Changed: []string{}, Agent: fa.a}
	if hasGit(current) && !hasReference(current, secret) {
		res.After, res.Changed = withRef(true), []string{"extraAgentSpec.skills"}
	}
	if body.Mode == agents.ModeCommit {
		res.Commit = &agents.CommitResult{}
		if len(res.Changed) > 0 {
			res.Commit.OpenPullRequest = fa.openPR
		}
	}
	if body.DryRun || len(res.Changed) == 0 {
		return res, nil
	}
	f.writes = append(f.writes, body.Mode+":"+name)
	if body.Mode == agents.ModeCommit {
		fa.openPR = "https://github.com/example/gitops/pull/7"
		res.Commit.PullRequest = fa.openPR
		return res, nil
	}
	fa.a.Values, fa.a.Generation = res.After, fa.a.Generation+1
	fa.a.ETag = fmt.Sprintf("e%d", fa.a.Generation)
	fa.agentGen++
	res.Agent = fa.a
	return res, nil
}

func hasGit(values map[string]any) bool {
	extra, _ := values["extraAgentSpec"].(map[string]any)
	list, _ := extra["skills"].([]any)
	return len(list) > 0
}

func sharedInfo() agents.InfoResponse {
	now := time.Now()
	return agents.InfoResponse{SharedSkills: &agents.SharedSkillsInfo{BootSecretStatus: skills.BootSecretStatus{SecretName: secret, Namespaces: []string{orgNS}, RefreshedAt: &now}, Sources: []string{repo}}}
}

func states(rep *Report) map[string]Result {
	out := map[string]Result{}
	for _, r := range rep.Agents {
		out[r.Name] = r
	}
	return out
}

func installation() *fakeAPI {
	f := &fakeAPI{info: sharedInfo()}
	f.add("live", agents.ManagedHelmRelease, withRef(false), nil)
	f.add("gitops", agents.ManagedGitOps, withRef(false), nil)
	f.add("private", agents.ManagedHelmRelease, withRef(false), func(a *fakeAgent) { a.refuse = true })
	f.add("plain", agents.ManagedHelmRelease, map[string]any{"agent": map[string]any{"name": "plain"}}, nil)
	f.add("platform", agents.ManagedPlatform, nil, nil)
	f.add("unconfirmed", agents.ManagedUnconfirmed, withRef(false), nil)
	f.add("withheld", agents.ManagedUnknown, nil, func(a *fakeAgent) { a.a.ReleaseWithheld = "the caller may not read HelmReleases" })
	return f
}

// A preview writes nothing and names what an apply would do; an apply writes
// each eligible agent through the existing update path, in the mode its
// owner takes, and reports the rest with their reason.
func TestPreviewThenApply(t *testing.T) {
	f := installation()
	rep, err := Run(context.Background(), f, Options{})
	require.NoError(t, err)
	assert.Empty(t, f.writes, "a preview writes nothing")
	got := states(rep)
	assert.Equal(t, StateProposed, got["live"].State)
	assert.Equal(t, agents.ModeApply, got["live"].Mode)
	assert.Equal(t, StateProposed, got["gitops"].State)
	assert.Equal(t, agents.ModeCommit, got["gitops"].Mode)
	assert.Equal(t, StateRefused, got["private"].State)
	assert.Contains(t, got["private"].Detail, "outside the configured shared repositories")
	assert.Equal(t, StateNotNeeded, got["plain"].State)
	assert.Equal(t, StateSkipped, got["platform"].State)
	assert.Equal(t, StateProposed, got["unconfirmed"].State)
	assert.Equal(t, agents.ModeCommit, got["unconfirmed"].Mode, "Flux may apply it: only git changes it")
	assert.Equal(t, StateFailed, got["withheld"].State, "an unreadable release is not reported as done")
	assert.Contains(t, got["withheld"].Detail, "may not read")

	rep, err = Run(context.Background(), f, Options{Apply: true})
	require.NoError(t, err)
	assert.Equal(t, []string{"apply:live", "commit:gitops", "commit:unconfirmed"}, f.writes)
	got = states(rep)
	assert.Equal(t, StatePreparing, got["live"].State, "the write starts preparation of a new generation")
	assert.Equal(t, int64(4), got["live"].Generation)
	assert.Equal(t, StatePendingReview, got["gitops"].State)
	assert.Equal(t, "https://github.com/example/gitops/pull/7", got["gitops"].PullRequest)
	assert.Equal(t, StateRefused, got["private"].State)
}

// A rerun repeats no completed work, recognises the open pull request
// instead of proposing another one, and follows the change through Flux and
// kagent's preparation of the applied generation.
func TestRerunFollowsTheAppliedGeneration(t *testing.T) {
	f := installation()
	_, err := Run(context.Background(), f, Options{Apply: true})
	require.NoError(t, err)
	f.writes = nil

	rep, err := Run(context.Background(), f, Options{Apply: true})
	require.NoError(t, err)
	assert.Empty(t, f.writes, "nothing is written twice")
	got := states(rep)
	assert.Equal(t, StatePreparing, got["live"].State)
	assert.Equal(t, StatePendingReview, got["gitops"].State)
	assert.Equal(t, "https://github.com/example/gitops/pull/7", got["gitops"].PullRequest)

	// The merge lands in git; Flux has not applied it yet.
	g := f.agents["gitops"]
	g.git, g.openPR = withRef(true), ""
	got = states(must(Run(context.Background(), f, Options{})))
	assert.Equal(t, StatePendingFlux, got["gitops"].State, "an unapplied merge is not completion")

	// Flux applied it: a new release generation; the Agent's old Ready
	// condition is from the previous generation.
	g.a.Values, g.a.Generation = withRef(true), 4
	g.hrObserved = 3
	got = states(must(Run(context.Background(), f, Options{})))
	assert.Equal(t, StatePreparing, got["gitops"].State)
	// Flux is upgrading the new generation; the old Agent is still Ready.
	g.hrObserved, g.hrStatus, g.verdicts[1] = 4, "Unknown", agents.VerdictReady
	got = states(must(Run(context.Background(), f, Options{})))
	assert.Equal(t, StatePreparing, got["gitops"].State, "an upgrade in progress is not completion")
	// Flux rendered it; kagent still reports the failure of the earlier
	// Agent generation.
	g.hrStatus, g.agentGen, g.verdicts[2] = "True", 2, agents.VerdictFailed
	got = states(must(Run(context.Background(), f, Options{})))
	assert.Equal(t, StatePreparing, got["gitops"].State, "kagent has not observed the new Agent generation")
	g.observed, g.verdicts[2] = 2, agents.VerdictReady
	got = states(must(Run(context.Background(), f, Options{})))
	assert.Equal(t, StateCompleted, got["gitops"].State)

	// The previously failing live agent enters preparation and recovers.
	l := f.agents["live"]
	l.hrObserved = 4
	got = states(must(Run(context.Background(), f, Options{})))
	assert.Equal(t, StatePreparing, got["live"].State)
	l.observed, l.verdicts[2] = 2, agents.VerdictFailed
	got = states(must(Run(context.Background(), f, Options{})))
	assert.Equal(t, StateFailed, got["live"].State, "a failure of the applied generation is reported, not retried")
	assert.NotContains(t, got["live"].Detail, "secret@", "URL credentials never reach the report")
	l.verdicts[2] = agents.VerdictReady
	got = states(must(Run(context.Background(), f, Options{})))
	assert.Equal(t, StateCompleted, got["live"].State)
	assert.Empty(t, f.writes)
}

func must(rep *Report, err error) *Report {
	if err != nil {
		panic(err)
	}
	return rep
}

// An open pull request of the agent, a person's or an earlier run's, is
// never added to: the migration is planned on the base and would replace a
// pending change there.
func TestOpenPullRequestIsNotWrittenTo(t *testing.T) {
	f := &fakeAPI{info: sharedInfo()}
	f.add("gitops", agents.ManagedGitOps, withRef(false), func(a *fakeAgent) { a.openPR = "https://github.com/example/gitops/pull/3" })
	rep, err := Run(context.Background(), f, Options{Apply: true})
	require.NoError(t, err)
	assert.Empty(t, f.writes)
	assert.Equal(t, Result{Namespace: orgNS, Name: "gitops", Mode: agents.ModeCommit, State: StatePendingReview, Generation: 3,
		PullRequest: "https://github.com/example/gitops/pull/3", Detail: "a pull request of the agent is open: merge it, or close it, then run again"}, rep.Agents[0])
}

// One agent's failure or a concurrent edit does not stop the others, and the
// run exits non-zero so the administrator runs it again.
func TestPartialFailureAndConcurrentEdit(t *testing.T) {
	f := &fakeAPI{info: sharedInfo()}
	f.add("edited", agents.ManagedHelmRelease, withRef(false), func(a *fakeAgent) { a.conflict = true })
	f.add("broken", agents.ManagedHelmRelease, withRef(false), func(a *fakeAgent) { a.fail = errors.New("connection reset") })
	f.add("live", agents.ManagedHelmRelease, withRef(false), nil)
	rep, err := Run(context.Background(), f, Options{Apply: true})
	require.NoError(t, err)
	got := states(rep)
	assert.Equal(t, StateConflict, got["edited"].State)
	assert.Equal(t, StateFailed, got["broken"].State)
	assert.Equal(t, StatePreparing, got["live"].State)
	assert.Equal(t, []string{"apply:live"}, f.writes, "the edited agent keeps the person's values")
}

// With shared mode off no agent is reported migrated; an apply waits for a
// credential that is ready.
func TestSharedModeOffAndCredentialNotReady(t *testing.T) {
	f := installation()
	f.info.SharedSkills = nil
	_, err := Run(context.Background(), f, Options{})
	require.ErrorIs(t, err, errSharedOff)

	f = installation()
	f.info.SharedSkills.Error = "publish to agents-pay: forbidden"
	_, err = Run(context.Background(), f, Options{Apply: true})
	require.ErrorContains(t, err, "not ready")
	assert.Empty(t, f.writes)
	_, err = Run(context.Background(), f, Options{})
	require.NoError(t, err, "a preview still reports")
}

// A requested namespace that shared mode does not cover is reported, not
// dropped, so a typo does not look like a migrated installation.
func TestUnknownNamespaceIsReported(t *testing.T) {
	f := installation()
	rep, err := Run(context.Background(), f, Options{Namespaces: []string{"agents-pya", orgNS}})
	require.NoError(t, err)
	assert.Equal(t, Result{Namespace: "agents-pya", State: StateFailed, Detail: "not an organization namespace that get_info.sharedSkills lists"}, rep.Agents[0])
	assert.Equal(t, StateProposed, states(rep)["live"].State)
}

// The command calls the REST API with the caller's bearer, previews by
// default, and exits non-zero when shared mode is off.
func TestCommandCallsTheRESTAPIAsTheCaller(t *testing.T) {
	var patches []updateBody
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer person-token" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":"unauthenticated","message":"no bearer"}}`))
			return
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v1/info":
			_ = json.NewEncoder(w).Encode(sharedInfo())
		case "GET /api/v1/agents":
			assert.Equal(t, orgNS, r.URL.Query().Get("namespace"))
			_ = json.NewEncoder(w).Encode(map[string]any{"agents": []agents.Agent{{Name: "live", Namespace: orgNS, Managed: agents.ManagedHelmRelease, Generation: 2, ETag: "etag-2", Values: withRef(false)}}})
		case "PATCH /api/v1/agents/" + orgNS + "/live":
			var body updateBody
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			patches = append(patches, body)
			_ = json.NewEncoder(w).Encode(agents.UpdateResult{After: withRef(true), Changed: []string{"extraAgentSpec.skills"}})
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()

	var out, errOut bytes.Buffer
	require.Equal(t, 0, run(context.Background(), []string{"--url", srv.URL}, "person-token", &out, &errOut), errOut.String())
	assert.Equal(t, []updateBody{{ETag: "etag-2", Mode: agents.ModeApply, DryRun: true}}, patches)
	var rep Report
	require.NoError(t, json.Unmarshal(out.Bytes(), &rep))
	assert.Equal(t, StateProposed, rep.Agents[0].State)

	errOut.Reset()
	assert.Equal(t, 1, run(context.Background(), []string{"--url", srv.URL}, "other-token", &out, &errOut))
	assert.Contains(t, errOut.String(), "unauthenticated")
	assert.Equal(t, 2, run(context.Background(), []string{"--url", srv.URL}, "", &out, &errOut))
}
