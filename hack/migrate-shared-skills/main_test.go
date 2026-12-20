package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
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
	settles []string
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
	// normalize: the save changes values although no reference is missing.
	normalize bool
	// beforeWrite runs between the preview and the write.
	beforeWrite func()
	// afterStatus runs after each status read.
	afterStatus func()
	// mergedMeanwhile: git holds the change by the commit, which opens no
	// pull request; appliedMeanwhile: Flux applied it too before the call
	// returned.
	mergedMeanwhile, appliedMeanwhile bool
	// merged, where set, is what git holds by the write instead of the
	// preview's change (a person's merge with another pin).
	merged map[string]any
	// afterWrite runs after a write.
	afterWrite func()
	// ksReady, ksReason, ksMessage, ksAttempted are the Ready state, its
	// reason and message, and the last attempted revision of the Flux
	// Kustomization that applies the release; nil reports none.
	ksReady                                     *bool
	ksReason, ksMessage, ksAttempted, ksApplied string
	// gitRevision is the commit the git file is read at; gitAt what the
	// file held at earlier commits (a preview with fileRevision), the live
	// values where unset.
	gitRevision string
	gitAt       map[string]map[string]any
	// dropsGrant: the save would drop an approval grant of the agent.
	dropsGrant bool
	// statusETag, where set, is the release etag the status reports: a
	// release replaced under the same name.
	statusETag string
	// verdicts is the preparation verdict per Agent generation.
	verdicts map[int64]string
	// agentGen, observed are the Agent object's generation and kagent's.
	agentGen, observed int64
	// hrObserved, hrStatus are the HelmRelease Ready condition's
	// observedGeneration and status.
	hrObserved int64
	hrStatus   string
	// dropsCredentialRef: the chart renders the skills without their
	// credentialRef (a chart version that does not pass it on);
	// dropsRefOf renders the named skill alone without it.
	dropsCredentialRef bool
	dropsRefOf         string
	// readyCondGen, where set, is the observedGeneration of the Agent's
	// Ready condition, which may lag the status's.
	readyCondGen int64
}

// rendered is the Agent's spec.template skills as the chart renders the
// values' overrides, without credentialRef where dropRef.
func rendered(values map[string]any, dropRef bool) []agents.RenderedGitSource {
	return renderedWithout(values, func(string) bool { return dropRef })
}

// renderedWithout is rendered without the credentialRef of the skills drop
// names.
func renderedWithout(values map[string]any, drop func(name string) bool) []agents.RenderedGitSource {
	var out []agents.RenderedGitSource
	extra, _ := values["extraAgentSpec"].(map[string]any)
	list, _ := extra["skills"].([]any)
	for _, entry := range list {
		item, _ := entry.(map[string]any)
		git, _ := item["source"].(map[string]any)["git"].(map[string]any)
		src := agents.RenderedGitSource{Kind: "skill"}
		src.Name, _ = item["name"].(string)
		src.URL, _ = git["url"].(string)
		src.Commit, _ = git["commit"].(string)
		src.Path, _ = item["source"].(map[string]any)["path"].(string)
		if ref, _ := git["credentialRef"].(map[string]any); ref != nil && !drop(src.Name) {
			src.CredentialRef, _ = ref["name"].(string)
			src.CredentialKey, _ = ref["key"].(string)
		}
		out = append(out, src)
	}
	return out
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
	st := &agents.Status{Verdict: v, Summary: "Harness: " + v + " fetching https://x-access-token:secret@github.com/example/shared-skills",
		Agent: &agents.ObjectStatus{Exists: true, Generation: fa.agentGen, ObservedGeneration: fa.observed,
			GitSources: renderedWithout(fa.a.Values, func(n string) bool { return fa.dropsCredentialRef || n == fa.dropsRefOf })},
		HelmRelease: &agents.HelmReleaseStatus{Exists: true, Generation: fa.a.Generation, ETag: orDefault(fa.statusETag, fa.a.ETag), Conditions: []agents.Condition{{Type: "Ready", Status: fa.hrStatus, ObservedGeneration: fa.hrObserved}}},
	}
	if fa.readyCondGen != 0 {
		st.Agent.Conditions = []agents.Condition{{Type: "Ready", Status: "True", ObservedGeneration: fa.readyCondGen}}
	}
	if fa.ksReady != nil {
		st.HelmRelease.Kustomization = &agents.KustomizationStatus{Name: orgNS, Namespace: "flux-giantswarm", Ready: fa.ksReady, Reason: fa.ksReason, Message: fa.ksMessage, LastAttemptedRevision: fa.ksAttempted, LastAppliedRevision: fa.ksApplied}
	}
	if fa.afterStatus != nil {
		fa.afterStatus()
	}
	return st, nil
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
	if body.FileRevision != "" {
		if body.Mode != agents.ModeCommit || !body.DryRun {
			return nil, &apiError{Status: 400, Code: "invalid_request", Message: "fileRevision takes a full commit SHA, in a dry run of mode commit only"}
		}
		current = fa.a.Values
		if at, ok := fa.gitAt[body.FileRevision]; ok {
			current = at
		}
		res := &agents.UpdateResult{Before: current, After: migrated(current), Agent: fa.a}
		res.Commit = &agents.CommitResult{BaseRevision: body.FileRevision}
		return res, nil
	}
	res := &agents.UpdateResult{Before: current, After: migrated(current), Changed: []string{}, Agent: fa.a}
	// With onlySharedReferences, a save that adds no reference writes and
	// drops nothing, so keepGrants refuses nothing.
	addsRef := !reflect.DeepEqual(migrated(current), current)
	if fa.dropsGrant && body.KeepGrants && (addsRef || !body.OnlySharedReferences) {
		return nil, &apiError{Status: 400, Code: "invalid_request", Message: "this save would drop approval grants of agent " + name + ": tool:x_github_merge_pull_request on github (saved by bob@example.com, not a connector admin of github); nothing was written"}
	}
	if own := droppedOwn(current, res.After); body.KeepCredentials && own != "" {
		return nil, &apiError{Status: 400, Code: "invalid_request", Message: "agent " + name + " reads with its own credential " + own + ", which this save would remove; no agent or credential was written"}
	}
	if !reflect.DeepEqual(res.After, current) {
		res.Changed = append(res.Changed, "extraAgentSpec.skills")
	}
	if fa.normalize {
		// Every save in shared mode rewrites the effective sources.
		res.Changed = append(res.Changed, "extraAgentSpec.plugins")
	}
	if body.Mode == agents.ModeCommit {
		res.Commit = &agents.CommitResult{BaseRevision: fa.gitRevision}
		if len(res.Changed) > 0 {
			res.Commit.OpenPullRequest = fa.openPR
		}
	}
	if !body.DryRun && body.OnlySharedReferences && !addsRef {
		// onlySharedReferences: a save that adds no reference writes
		// nothing, whatever it would normalize.
		res.Changed = []string{}
	}
	if !body.DryRun && len(res.Changed) == 0 {
		// Nothing to write; agent-manager settles grants of an earlier
		// generation.
		f.settles = append(f.settles, body.Mode+":"+name)
	}
	if body.DryRun || len(res.Changed) == 0 {
		return res, nil
	}
	if fa.beforeWrite != nil {
		fa.beforeWrite()
	}
	if fa.afterWrite != nil {
		defer fa.afterWrite()
	}
	if body.Mode == agents.ModeCommit && fa.mergedMeanwhile {
		if fa.merged != nil {
			res.Before, res.After, res.Changed = fa.merged, fa.merged, []string{}
		}
		fa.git = res.After
		f.writes = append(f.writes, "nothing-to-commit:"+name)
		if fa.appliedMeanwhile {
			fa.a.Values, fa.a.Generation, fa.hrObserved = res.After, fa.a.Generation+1, fa.a.Generation+1
			fa.agentGen++
			fa.observed = fa.agentGen
		}
		return res, nil
	}
	if body.Mode == agents.ModeCommit && fa.openPR != "" {
		if body.NewPullRequest {
			return nil, &apiError{Status: 409, Code: "conflict", Message: "the pull request " + fa.openPR + " of this agent is open"}
		}
		f.writes = append(f.writes, "added-to:"+name)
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

// migrated is what agent-manager's save in shared mode makes of values:
// every git skill of the shared repository reads with the reference, any
// other source loses its own credential, and so does the agent.
func migrated(values map[string]any) map[string]any {
	var out map[string]any
	data, _ := json.Marshal(values)
	_ = json.Unmarshal(data, &out)
	delete(out, "skillsGitAuthSecretRef")
	extra, _ := out["extraAgentSpec"].(map[string]any)
	list, _ := extra["skills"].([]any)
	for _, entry := range list {
		git, _ := entry.(map[string]any)["source"].(map[string]any)["git"].(map[string]any)
		switch {
		case git == nil:
		case git["url"] == repo:
			git["credentialRef"] = map[string]any{"name": secret, "key": "token"}
		default:
			delete(git, "credentialRef")
		}
	}
	return out
}

// droppedOwn is agent-manager's keepCredentials rule: the credential of the
// agent's own the save would take away, if any. A source's own credentialRef
// must stay; skillsGitAuthSecretRef may go when every git source gets the
// shared reference.
func droppedOwn(before, after map[string]any) string {
	sources := func(values map[string]any) []map[string]any {
		var out []map[string]any
		extra, _ := values["extraAgentSpec"].(map[string]any)
		list, _ := extra["skills"].([]any)
		for _, entry := range list {
			git, _ := entry.(map[string]any)["source"].(map[string]any)["git"].(map[string]any)
			out = append(out, git)
		}
		return out
	}
	name := func(git map[string]any) string {
		ref, _ := git["credentialRef"].(map[string]any)
		n, _ := ref["name"].(string)
		return n
	}
	was, now := sources(before), sources(after)
	allShared := true
	for i, git := range now {
		if git == nil {
			continue
		}
		if name(git) != secret {
			allShared = false
		}
		if i >= len(was) {
			continue
		}
		if own := name(was[i]); own != "" && own != secret && own != name(git) {
			return own
		}
	}
	legacy, _ := before["skillsGitAuthSecretRef"].(map[string]any)
	if n, _ := legacy["name"].(string); n != "" && !allShared {
		return n
	}
	return ""
}

// twoSkills are two skills of the shared repository, each with the
// reference or not.
func twoSkills(first, second bool) map[string]any {
	values := withRef(first)
	other := withRef(second)["extraAgentSpec"].(map[string]any)["skills"].([]any)[0].(map[string]any)
	other["name"] = "postmortems"
	extra := values["extraAgentSpec"].(map[string]any)
	extra["skills"] = append(extra["skills"].([]any), other)
	return values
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

// A Ready Agent whose rendered spec does not read the shared sources with the
// credential (a chart version that does not pass credentialRef on) is not
// completion, however ready the release and the Agent report.
func TestReferenceMissingFromTheRenderedAgentIsNotCompletion(t *testing.T) {
	f := &fakeAPI{info: sharedInfo()}
	f.add("live", agents.ManagedHelmRelease, withRef(true), func(a *fakeAgent) {
		a.verdicts[1] = agents.VerdictReady
		a.dropsCredentialRef = true
	})
	got := states(must(Run(context.Background(), f, Options{Apply: true})))
	assert.Empty(t, f.writes, "the values already hold the reference")
	assert.Equal(t, StateFailed, got["live"].State)
	assert.Contains(t, got["live"].Detail, "skill runbooks")
	assert.Contains(t, got["live"].Detail, "without it")

	f.agents["live"].dropsCredentialRef = false
	got = states(must(Run(context.Background(), f, Options{Apply: true})))
	assert.Equal(t, StateCompleted, got["live"].State, "the rendered Agent reads with the credential")

	// Two skills of the same repository at the same pin: one rendered with
	// the credential does not stand for the other.
	f = &fakeAPI{info: sharedInfo()}
	f.add("two", agents.ManagedHelmRelease, twoSkills(true, true), func(a *fakeAgent) {
		a.verdicts[1] = agents.VerdictReady
		a.dropsRefOf = "postmortems"
	})
	got = states(must(Run(context.Background(), f, Options{})))
	assert.Equal(t, StateFailed, got["two"].State)
	assert.Contains(t, got["two"].Detail, "skill postmortems")
	assert.NotContains(t, got["two"].Detail, "skill runbooks")
}

// A Ready condition of an earlier Agent generation is not completion, even
// where the status's own observedGeneration is current.
func TestStaleReadyConditionIsNotCompletion(t *testing.T) {
	f := &fakeAPI{info: sharedInfo()}
	f.add("live", agents.ManagedHelmRelease, withRef(true), func(a *fakeAgent) {
		a.agentGen, a.observed, a.readyCondGen = 2, 2, 1
		a.verdicts[2] = agents.VerdictReady
	})
	got := states(must(Run(context.Background(), f, Options{})))
	assert.Equal(t, StatePreparing, got["live"].State)
	f.agents["live"].readyCondGen = 2
	got = states(must(Run(context.Background(), f, Options{})))
	assert.Equal(t, StateCompleted, got["live"].State, "a Ready of the current generation")
}

// A release that helm-controller stalled on at the generation judged is
// failed, whether its Ready is missing, of an earlier generation or Unknown;
// a Stalled of an earlier generation does not fail the new one.
func TestStalledReleaseIsFailed(t *testing.T) {
	stalled := func(gen int64) agents.Condition {
		return agents.Condition{Type: "Stalled", Status: "True", ObservedGeneration: gen, Message: "retries exhausted"}
	}
	ready := func(status string, gen int64) agents.Condition {
		return agents.Condition{Type: "Ready", Status: status, ObservedGeneration: gen}
	}
	cases := map[string]struct {
		conditions []agents.Condition
		want       string
	}{
		"current stall, no Ready":         {[]agents.Condition{stalled(4)}, StateFailed},
		"current stall, stale Ready":      {[]agents.Condition{ready("True", 3), stalled(4)}, StateFailed},
		"current stall, Ready Unknown":    {[]agents.Condition{ready("Unknown", 4), stalled(4)}, StateFailed},
		"stale stall, no Ready":           {[]agents.Condition{stalled(3)}, StatePreparing},
		"stale stall, Ready Unknown":      {[]agents.Condition{ready("Unknown", 4), stalled(3)}, StatePreparing},
		"stale stall, current Ready True": {[]agents.Condition{ready("True", 4), stalled(3)}, ""},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			st := &agents.Status{HelmRelease: &agents.HelmReleaseStatus{Exists: true, Generation: 4, Conditions: c.conditions}}
			applied, res := releaseApplied(st, Result{}, 4, "")
			assert.Equal(t, c.want == "", applied)
			assert.Equal(t, c.want, res.State)
			if c.want == StateFailed {
				assert.Contains(t, res.Detail, "retries exhausted")
			}
		})
	}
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
	// The same upgrade of an agent whose earlier generation failed.
	g.verdicts[1] = agents.VerdictFailed
	got = states(must(Run(context.Background(), f, Options{})))
	assert.Equal(t, StatePreparing, got["gitops"].State, "the earlier generation's failure is not the applied one's")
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

// The script writes only where the save adds a reference: a save that would
// only rewrite other values is not made, and a release that holds part of
// git's references is pending Flux, not completed.
func TestWritesOnlyMissingReferences(t *testing.T) {
	f := &fakeAPI{info: sharedInfo()}
	public := withRef(false)
	public["extraAgentSpec"].(map[string]any)["skills"].([]any)[0].(map[string]any)["source"].(map[string]any)["git"].(map[string]any)["url"] = "https://github.com/example/public"
	f.add("public", agents.ManagedHelmRelease, public, func(a *fakeAgent) { a.normalize = true })
	f.add("done", agents.ManagedHelmRelease, withRef(true), func(a *fakeAgent) {
		a.normalize, a.agentGen, a.observed, a.verdicts[1] = true, 1, 1, agents.VerdictReady
	})
	f.add("partial", agents.ManagedGitOps, twoSkills(true, false), func(a *fakeAgent) { a.git = twoSkills(true, true) })
	rep, err := Run(context.Background(), f, Options{Apply: true})
	require.NoError(t, err)
	assert.Empty(t, f.writes, "no save adds a reference")
	got := states(rep)
	assert.Equal(t, StateNotNeeded, got["public"].State)
	assert.Equal(t, StateCompleted, got["done"].State)
	assert.Equal(t, StatePendingFlux, got["partial"].State, "the release lacks a reference git holds")
}

// A pull request opened between the preview and the write is not added to:
// the write asks for a pull request of its own and is refused.
func TestPullRequestOpenedAfterThePreview(t *testing.T) {
	f := &fakeAPI{info: sharedInfo()}
	f.add("gitops", agents.ManagedGitOps, withRef(false), nil)
	f.agents["gitops"].beforeWrite = func() { f.agents["gitops"].openPR = "https://github.com/example/gitops/pull/9" }
	rep, err := Run(context.Background(), f, Options{Apply: true})
	require.NoError(t, err)
	assert.Empty(t, f.writes)
	assert.Equal(t, StateConflict, rep.Agents[0].State)
}

// A status read that took the Agent before Flux rendered the generation and
// the release after is not completion: the Agent read again follows it.
func TestMixedStatusSnapshotIsNotCompletion(t *testing.T) {
	f := &fakeAPI{info: sharedInfo()}
	f.add("live", agents.ManagedHelmRelease, withRef(true), func(a *fakeAgent) {
		// The release's generation 3 holds the reference and Flux reports
		// it Ready; the Agent read first is generation 1, Ready, rendered
		// before. Flux renders generation 2 of the Agent right after.
		a.verdicts[1], a.verdicts[2] = agents.VerdictReady, agents.VerdictReady
		a.afterStatus = func() { a.agentGen = 2 }
	})
	rep, err := Run(context.Background(), f, Options{})
	require.NoError(t, err)
	assert.Equal(t, StatePreparing, rep.Agents[0].State)
	assert.Empty(t, f.writes)
}

// A release replaced under the same name at the same generation, Ready with
// a Ready Agent, is not the migrated release the run read: its status names
// another etag, and the agent is a conflict, not completed.
func TestReplacedReleaseIsAConflict(t *testing.T) {
	f := &fakeAPI{info: sharedInfo()}
	f.add("live", agents.ManagedHelmRelease, withRef(true), func(a *fakeAgent) {
		a.verdicts[1] = agents.VerdictReady
		a.statusETag = "uid-replacement-3"
	})
	rep, err := Run(context.Background(), f, Options{})
	require.NoError(t, err)
	assert.Equal(t, StateConflict, rep.Agents[0].State)
	assert.Contains(t, rep.Agents[0].Detail, "replaced")

	f.agents["live"].statusETag = ""
	rep, err = Run(context.Background(), f, Options{})
	require.NoError(t, err)
	assert.Equal(t, StateCompleted, rep.Agents[0].State, "the release the run read")
}

// The script asks agent-manager to keep the agent's own credentials: a save
// that would take a source's own credential away, or the agent's while a
// source would not get the shared reference, is refused before any write.
// The agent's own reference may give way to the shared one where every git
// source gets the shared one.
func TestUnrelatedCredentialsAreKept(t *testing.T) {
	f := &fakeAPI{info: sharedInfo()}
	own := twoSkills(false, false)
	other := own["extraAgentSpec"].(map[string]any)["skills"].([]any)[1].(map[string]any)["source"].(map[string]any)["git"].(map[string]any)
	other["url"], other["credentialRef"] = "https://github.com/example/team-skills", map[string]any{"name": "team-token", "key": "token"}
	f.add("own-source", agents.ManagedHelmRelease, own, nil)
	mixed := twoSkills(false, false)
	mixed["extraAgentSpec"].(map[string]any)["skills"].([]any)[1].(map[string]any)["source"].(map[string]any)["git"].(map[string]any)["url"] = "https://github.com/example/public"
	mixed["skillsGitAuthSecretRef"] = map[string]any{"name": "team-token"}
	f.add("own-agent-mixed", agents.ManagedGitOps, mixed, nil)
	listedOnly := withRef(false)
	listedOnly["skillsGitAuthSecretRef"] = map[string]any{"name": "team-token"}
	f.add("own-agent-listed", agents.ManagedGitOps, listedOnly, nil)

	rep, err := Run(context.Background(), f, Options{})
	require.NoError(t, err)
	got := states(rep)
	assert.Equal(t, StateProposed, got["own-agent-listed"].State, "the shared reference replaces the agent's own on every source")

	rep, err = Run(context.Background(), f, Options{Apply: true})
	require.NoError(t, err)
	got = states(rep)
	for _, name := range []string{"own-source", "own-agent-mixed"} {
		assert.Equal(t, StateRefused, got[name].State, name)
		assert.Contains(t, got[name].Detail, "own credential team-token", name)
	}
	assert.Equal(t, StatePendingReview, got["own-agent-listed"].State)
	assert.Equal(t, []string{"commit:own-agent-listed"}, f.writes)
}

// A merge between the preview and the write leaves the commit nothing to
// propose: no pull request is reported. The agent is reported from the
// release as it is once the write returns: pending Flux while Flux has not
// applied the merge, completed where it has and kagent prepared it.
func TestMergedBetweenPreviewAndWrite(t *testing.T) {
	f := &fakeAPI{info: sharedInfo()}
	f.add("gitops", agents.ManagedGitOps, withRef(false), func(a *fakeAgent) { a.mergedMeanwhile = true })
	f.add("applied", agents.ManagedGitOps, withRef(false), func(a *fakeAgent) {
		a.mergedMeanwhile, a.appliedMeanwhile, a.verdicts[2] = true, true, agents.VerdictReady
	})
	rep, err := Run(context.Background(), f, Options{Apply: true})
	require.NoError(t, err)
	assert.Equal(t, []string{"nothing-to-commit:gitops", "nothing-to-commit:applied"}, f.writes)
	got := states(rep)
	assert.Equal(t, StatePendingFlux, got["gitops"].State)
	assert.Empty(t, got["gitops"].PullRequest)
	assert.Equal(t, StateCompleted, got["applied"].State, "the listing's values were read before Flux applied the merge")
	assert.Equal(t, int64(4), got["applied"].Generation)

	// A person's merge with another pin and its reference, applied before
	// the write returns: the release holds the references of the file the
	// write read, not the preview's.
	repinned := withRef(true)
	repinned["extraAgentSpec"].(map[string]any)["skills"].([]any)[0].(map[string]any)["source"].(map[string]any)["git"].(map[string]any)["commit"] = "fedcba9876543210fedcba9876543210fedcba98"
	f = &fakeAPI{info: sharedInfo()}
	f.add("repinned", agents.ManagedGitOps, withRef(false), func(a *fakeAgent) {
		a.mergedMeanwhile, a.appliedMeanwhile, a.merged, a.verdicts[2] = true, true, repinned, agents.VerdictReady
	})
	rep, err = Run(context.Background(), f, Options{Apply: true})
	require.NoError(t, err)
	assert.Equal(t, StateCompleted, rep.Agents[0].State)

	// A person's merge removed the shared source meanwhile: the write opens
	// nothing, and the script does not claim Flux is to apply references
	// git no longer holds.
	f = &fakeAPI{info: sharedInfo()}
	f.add("removed", agents.ManagedGitOps, withRef(false), func(a *fakeAgent) {
		a.mergedMeanwhile, a.merged = true, map[string]any{"agent": map[string]any{"name": "removed"}}
	})
	rep, err = Run(context.Background(), f, Options{Apply: true})
	require.NoError(t, err)
	assert.Equal(t, StateNotNeeded, rep.Agents[0].State, rep.Agents[0].Detail)
	assert.Contains(t, rep.Agents[0].Detail, "changed since the preview")
}

// A merge Flux fails to apply is reported failed, with the Kustomization's
// reason, where the failed attempt is of a commit that holds the references.
// A failure of another commit, which may be an earlier one, and a reason
// that waits, stay pending-flux with the Kustomization's state.
func TestFluxFailingToApplyIsReported(t *testing.T) {
	const merged = "1111111111111111111111111111111111111111"
	notReady, ready := false, true
	for _, tc := range []struct {
		name              string
		ready             *bool
		reason, attempted string
		want              string
	}{
		{"failed on the merged commit", &notReady, "ReconciliationFailed", "main@sha1:" + merged, StateFailed},
		{"failed on an earlier commit", &notReady, "ReconciliationFailed", "main@sha1:0000000000000000000000000000000000000000", StatePendingFlux},
		{"failed on the merged commit, unrelated commits since", &notReady, "ReconciliationFailed", "main@sha1:" + merged, StateFailed},
		{"waiting on a dependency", &notReady, "DependencyNotReady", "main@sha1:" + merged, StatePendingFlux},
		{"ready", &ready, "ReconciliationSucceeded", "main@sha1:" + merged, StatePendingFlux},
		{"ready, applied a commit before the merge", &ready, "ReconciliationSucceeded", "main@sha1:0000000000000000000000000000000000000000", StatePendingFlux},
		{"ready, applied the merged commit", &ready, "ReconciliationSucceeded", "main@sha1:" + merged, StateFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeAPI{info: sharedInfo()}
			f.add("gitops", agents.ManagedGitOps, withRef(false), func(a *fakeAgent) {
				a.git, a.gitRevision = withRef(true), merged
				a.gitAt = map[string]map[string]any{merged: withRef(true)}
				if strings.HasPrefix(tc.name, "ready, applied") {
					// Flux applied it, and the release still lacks the
					// references (a patch removes them).
					a.ksApplied = tc.attempted
				}
				if strings.Contains(tc.name, "unrelated") {
					// The preview reads the head, a later commit than the
					// one Flux attempted, which holds the references too.
					a.gitRevision = "2222222222222222222222222222222222222222"
				}
				a.ksReady, a.ksReason, a.ksAttempted = tc.ready, tc.reason, tc.attempted
				a.ksMessage = "kustomize build failed: fetching https://x-access-token:secret@github.com/example/gitops"
			})
			rep, err := Run(context.Background(), f, Options{})
			require.NoError(t, err)
			got := rep.Agents[0]
			assert.Equal(t, tc.want, got.State)
			assert.NotContains(t, got.Detail, "secret@")
			if !*tc.ready {
				assert.Contains(t, got.Detail, "Flux Kustomization flux-giantswarm/"+orgNS)
				assert.Contains(t, got.Detail, tc.reason)
				assert.Contains(t, got.Detail, tc.attempted)
			}
		})
	}
}

// The migration's save, by a person who would drop an approval grant of the
// agent, is refused at the preview and never written.
func TestApprovalGrantsAreKept(t *testing.T) {
	f := &fakeAPI{info: sharedInfo()}
	f.add("granted", agents.ManagedHelmRelease, withRef(false), func(a *fakeAgent) { a.dropsGrant = true })
	for _, apply := range []bool{false, true} {
		rep, err := Run(context.Background(), f, Options{Apply: apply})
		require.NoError(t, err)
		assert.Equal(t, StateRefused, rep.Agents[0].State)
		assert.Contains(t, rep.Agents[0].Detail, "approval grants")
	}
	assert.Empty(t, f.writes)

	// An agent that already holds the reference is reported from its
	// status, not refused for a grant the caller could not keep.
	f = &fakeAPI{info: sharedInfo()}
	f.add("migrated", agents.ManagedHelmRelease, withRef(true), func(a *fakeAgent) {
		a.dropsGrant, a.verdicts[1] = true, agents.VerdictReady
	})
	rep, err := Run(context.Background(), f, Options{Apply: true})
	require.NoError(t, err)
	assert.Equal(t, StateCompleted, rep.Agents[0].State)
	assert.Empty(t, f.writes)
}

// A save of another person after the migration's write is not reported as
// the migration's state: where Flux observed the later generation, and where
// the release's Ready still describes the migration's generation, applied
// and Ready, while the release is already at a later one, which may lack the
// reference.
func TestSupersededMigrationIsAConflict(t *testing.T) {
	for name, after := range map[string]func(a *fakeAgent){
		"Flux observed the later generation": func(a *fakeAgent) { a.hrObserved, a.a.Generation = 5, 5 },
		"Ready still describes the migration": func(a *fakeAgent) {
			a.hrObserved, a.observed, a.agentGen, a.a.Generation = 4, 2, 2, 5
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakeAPI{info: sharedInfo()}
			f.add("live", agents.ManagedHelmRelease, withRef(false), func(a *fakeAgent) {
				a.verdicts[2] = agents.VerdictReady
				a.afterWrite = func() { after(a) }
			})
			rep, err := Run(context.Background(), f, Options{Apply: true})
			require.NoError(t, err)
			assert.Equal(t, StateConflict, rep.Agents[0].State)
			assert.Contains(t, rep.Agents[0].Detail, "run again")
		})
	}
}

// Credentials in URLs, as userinfo or in a query string, never reach the
// report.
func TestRedact(t *testing.T) {
	got := redact(`fetch https://x-access-token:s3cret@github.com/a/b?token=abc&x=1 failed; see "https://example.com/p#access_token=xyz"`)
	assert.NotContains(t, got, "s3cret")
	assert.NotContains(t, got, "abc")
	assert.NotContains(t, got, "xyz")
	assert.Contains(t, got, "https://github.com/a/b?[redacted]")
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
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
			assert.Equal(t, "true", r.URL.Query().Get("readOnly"), "discovery only reads")
			_ = json.NewEncoder(w).Encode(map[string]any{"agents": []agents.Agent{{Name: "live", Namespace: orgNS, Managed: agents.ManagedHelmRelease, Generation: 2, ETag: "etag-2", Values: withRef(false)}}})
		case "PATCH /api/v1/agents/" + orgNS + "/live":
			var body updateBody
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			patches = append(patches, body)
			written := agents.Agent{Name: "live", Namespace: orgNS, Managed: agents.ManagedHelmRelease, Generation: 2, ETag: "etag-2"}
			if !body.DryRun {
				written.Generation, written.ETag = 3, "etag-3"
			}
			_ = json.NewEncoder(w).Encode(agents.UpdateResult{Before: withRef(false), After: withRef(true), Changed: []string{"extraAgentSpec.skills"}, Agent: written})
		case "GET /api/v1/agents/" + orgNS + "/live/status":
			_ = json.NewEncoder(w).Encode(agents.Status{Name: "live", Namespace: orgNS, Verdict: agents.VerdictReady,
				Agent:       &agents.ObjectStatus{Exists: true, Generation: 2, ObservedGeneration: 2, GitSources: rendered(withRef(true), false)},
				HelmRelease: &agents.HelmReleaseStatus{Exists: true, Generation: 3, ETag: "etag-3", Conditions: []agents.Condition{{Type: "Ready", Status: "True", ObservedGeneration: 3}}},
			})
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()

	transport := srv.Client().Transport
	var out, errOut bytes.Buffer
	require.Equal(t, 0, runWith(context.Background(), transport, []string{"--url", srv.URL}, "person-token", &out, &errOut), errOut.String())
	guarded := updateBody{ETag: "etag-2", Mode: agents.ModeApply, DryRun: true, KeepCredentials: true, KeepGrants: true, OnlySharedReferences: true}
	assert.Equal(t, []updateBody{guarded}, patches)
	var rep Report
	require.NoError(t, json.Unmarshal(out.Bytes(), &rep))
	assert.Equal(t, StateProposed, rep.Agents[0].State)

	// --apply sends the same save again, written.
	patches = nil
	out.Reset()
	require.Equal(t, 0, runWith(context.Background(), transport, []string{"--url", srv.URL, "--apply"}, "person-token", &out, &errOut), errOut.String())
	write := guarded
	write.DryRun = false
	assert.Equal(t, []updateBody{guarded, write}, patches, "a preview, then the write")
	rep = Report{}
	require.NoError(t, json.Unmarshal(out.Bytes(), &rep))
	assert.True(t, rep.Apply)
	assert.Equal(t, StateCompleted, rep.Agents[0].State)
	assert.Equal(t, int64(3), rep.Agents[0].Generation)

	errOut.Reset()
	assert.Equal(t, 1, runWith(context.Background(), transport, []string{"--url", srv.URL}, "other-token", &out, &errOut))
	assert.Contains(t, errOut.String(), "unauthenticated")
	assert.Equal(t, 2, runWith(context.Background(), transport, []string{"--url", srv.URL}, "", &out, &errOut))
}

// The bearer token never travels over plain HTTP: an http:// URL is refused
// before any request, and a redirect is not followed.
func TestBearerOnlyOverTLS(t *testing.T) {
	var plain []string
	plainSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		plain = append(plain, r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer plainSrv.Close()
	var out, errOut bytes.Buffer
	assert.Equal(t, 2, runWith(context.Background(), http.DefaultTransport, []string{"--url", plainSrv.URL}, "person-token", &out, &errOut))
	assert.Contains(t, errOut.String(), "https://")

	redirecting := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", plainSrv.URL+"/api/v1/info")
		w.WriteHeader(http.StatusFound)
	}))
	defer redirecting.Close()
	errOut.Reset()
	assert.Equal(t, 1, runWith(context.Background(), redirecting.Client().Transport, []string{"--url", redirecting.URL}, "person-token", &out, &errOut))
	assert.Empty(t, plain, "the plain HTTP server received no request, so no token")
}
