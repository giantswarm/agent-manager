// Command migrate-shared-skills gives the agents saved before the shared
// skills credential was enabled its reference, once per installation, as the
// administrator who runs it. See docs/shared-private-skills.md.
//
//	AGENT_MANAGER_TOKEN=<bearer> go run ./hack/migrate-shared-skills --url https://agent-manager.example          # preview
//	AGENT_MANAGER_TOKEN=<bearer> go run ./hack/migrate-shared-skills --url https://agent-manager.example --apply  # write
//
// It calls agent-manager's REST API, the service behind the MCP tools, with
// the caller's bearer token: every write is update_agent without a field to
// change, which adds the reference to the listed sources and nothing else. A
// release Flux applies from git gets a pull request as the caller (mode
// commit); any other release is written live (mode apply). Nothing else is
// stored: a later run computes the report again from the agents, their pull
// requests and their status.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/giantswarm/agent-manager/internal/agents"
)

// The states of one agent in the report.
const (
	// StateCompleted: the release holds the reference, its current
	// generation is applied, and the Agent is Ready on it.
	StateCompleted = "completed"
	// StatePreparing: the release holds the reference and kagent is
	// preparing (or has not observed) the applied generation.
	StatePreparing = "preparing"
	// StateFailed: preparation of the applied generation failed, or a call
	// failed; kagent's own retries continue, the script forces none.
	StateFailed = "failed"
	// StateProposed: a preview found the change to make (no write).
	StateProposed = "proposed"
	// StatePendingReview: a pull request of the agent is open; it is merged
	// by a person, never written to by the script.
	StatePendingReview = "pending-review"
	// StatePendingFlux: git holds the reference and Flux has not applied it.
	StatePendingFlux = "pending-flux"
	// StateRefused: agent-manager refused the change (an unlisted private
	// source, valuesFrom, an unconfirmed owner); nothing was written.
	StateRefused = "refused"
	// StateConflict: the agent changed since it was read; run again.
	StateConflict = "conflict"
	// StateNotNeeded: no listed git source, so no reference to add.
	StateNotNeeded = "not-needed"
	// StateSkipped: no release agent-manager writes (platform or bare).
	StateSkipped = "skipped"
)

// Result is one agent's line of the report.
type Result struct {
	Namespace   string `json:"namespace"`
	Name        string `json:"name"`
	Mode        string `json:"mode,omitempty"`
	State       string `json:"state"`
	Generation  int64  `json:"generation,omitempty"`
	PullRequest string `json:"pullRequest,omitempty"`
	Detail      string `json:"detail,omitempty"`
}

// Report is the run's answer.
type Report struct {
	Apply      bool           `json:"apply"`
	SecretName string         `json:"secretName"`
	Agents     []Result       `json:"agents"`
	Counts     map[string]int `json:"counts"`
}

// Options say what a run does.
type Options struct {
	Apply      bool
	Namespaces []string
}

// errSharedOff: shared mode is off, so no agent is migrated or reported so.
var errSharedOff = errors.New("shared skills credentials are off on this installation (get_info has no sharedSkills): no agent is migrated, and none is reported migrated")

// Run migrates or previews every agent of the organization namespaces.
func Run(ctx context.Context, c api, o Options) (*Report, error) {
	info, err := c.Info(ctx)
	if err != nil {
		return nil, fmt.Errorf("read get_info: %w", err)
	}
	shared := info.SharedSkills
	if shared == nil || shared.SecretName == "" {
		return nil, errSharedOff
	}
	if o.Apply && (shared.Error != "" || shared.RefreshedAt == nil) {
		// agent-manager checks the namespace's Secret again on each write.
		return nil, fmt.Errorf("the shared skills credential is not ready (%s): nothing was written; run again once get_info.sharedSkills reports a refresh without an error", orDefault(redact(shared.Error), "never refreshed"))
	}
	rep := &Report{Apply: o.Apply, SecretName: shared.SecretName, Agents: []Result{}, Counts: map[string]int{}}
	namespaces := shared.Namespaces
	if len(o.Namespaces) > 0 {
		namespaces = nil
		for _, ns := range o.Namespaces {
			if !slices.Contains(shared.Namespaces, ns) {
				rep.add(Result{Namespace: ns, State: StateFailed, Detail: "not an organization namespace that get_info.sharedSkills lists"})
				continue
			}
			namespaces = append(namespaces, ns)
		}
	}
	for _, ns := range namespaces {
		list, err := c.List(ctx, ns)
		if err != nil {
			rep.add(Result{Namespace: ns, State: StateFailed, Detail: "list agents: " + redact(err.Error())})
			continue
		}
		for _, a := range list {
			rep.add(migrateOne(ctx, c, o, shared.SecretName, a))
		}
	}
	return rep, nil
}

func (r *Report) add(res Result) {
	r.Agents = append(r.Agents, res)
	r.Counts[res.State]++
}

func migrateOne(ctx context.Context, c api, o Options, secret string, a agents.Agent) Result {
	res := Result{Namespace: a.Namespace, Name: a.Name, Generation: a.Generation}
	switch a.Managed {
	case agents.ManagedHelmRelease:
		res.Mode = agents.ModeApply
	case agents.ManagedGitOps:
		res.Mode = agents.ModeCommit
	case agents.ManagedUnconfirmed:
		// Flux may apply it: agent-manager changes it in git only.
		res.Mode = agents.ModeCommit
	case agents.ManagedUnknown:
		res.State, res.Detail = StateFailed, "the release cannot be read: "+redact(orDefault(a.ReleaseWithheld, "ownership unknown"))
		return res
	default:
		res.State, res.Detail = StateSkipped, "no release agent-manager writes ("+a.Managed+")"
		return res
	}
	// newPullRequest: never add to a pull request opened after the preview.
	// keepCredentials, keepGrants: agent-manager refuses, at the preview and
	// again at the write, a save that would take away a credential of the
	// agent's own or one of its approval grants. onlySharedReferences: the
	// write changes nothing where the values it starts from at the write
	// (git may have merged the change since the preview) hold every
	// reference.
	body := updateBody{ETag: a.ETag, Mode: res.Mode, DryRun: true, NewPullRequest: res.Mode == agents.ModeCommit, KeepCredentials: true, KeepGrants: true, OnlySharedReferences: true}
	if a.ETag == "" {
		body.ExpectedGeneration = a.Generation
	}
	preview, err := c.Update(ctx, a.Namespace, a.Name, body)
	if err != nil {
		return failure(res, err)
	}
	// The save starts from preview.Before: the live values in mode apply,
	// the file in git in mode commit. Write only where it adds a reference.
	want := references(preview.After, secret)
	if len(want) == 0 {
		res.State, res.Detail = StateNotNeeded, "no git source of the shared repositories; nothing written"
		return res
	}
	// heldAt reports whether the release's file at commit sha of the base
	// holds want: a preview of the file as that commit held it.
	heldAt := func(sha string, want map[string]bool) bool {
		at := body
		at.DryRun, at.FileRevision = true, sha
		p, err := c.Update(ctx, a.Namespace, a.Name, at)
		return err == nil && contains(references(p.Before, secret), want)
	}
	if contains(references(preview.Before, secret), want) {
		if !contains(references(a.Values, secret), want) {
			// Git holds every reference, the release not yet.
			revision := ""
			if preview.Commit != nil {
				revision = preview.Commit.BaseRevision
			}
			return pendingFlux(ctx, c, res, revision, func(sha string) bool { return heldAt(sha, want) }, func() bool { return liveLacks(ctx, c, res, secret, want) })
		}
		if o.Apply && res.Mode == agents.ModeApply {
			// The release holds the references: the save writes nothing,
			// but settles approval grants a write before it left at an
			// earlier generation (its settlement interrupted), where the
			// caller keeps them all. The preview leaves them alone.
			settle := body
			settle.DryRun = false
			if _, err := c.Update(ctx, a.Namespace, a.Name, settle); err != nil {
				return failure(res, err)
			}
		}
		return preparation(ctx, c, res, a.Generation, a.ETag, secret, a.Values)
	}
	if preview.Commit != nil && preview.Commit.OpenPullRequest != "" {
		// Never add to an open pull request: it may hold a person's change
		// that the migration, planned on the base, would replace.
		res.State, res.PullRequest = StatePendingReview, preview.Commit.OpenPullRequest
		res.Detail = "a pull request of the agent is open: merge it, or close it, then run again"
		return res
	}
	if !o.Apply {
		res.State, res.Detail = StateProposed, "would change "+fmt.Sprint(preview.Changed)
		return res
	}
	body.DryRun = false
	done, err := c.Update(ctx, a.Namespace, a.Name, body)
	if err != nil {
		return failure(res, err)
	}
	if res.Mode == agents.ModeCommit {
		if done.Commit == nil || done.Commit.PullRequest == "" {
			// No pull request: git held the change by the write (a merge
			// since the preview). Flux may have applied it since the
			// listing: read the release again.
			// The references are the ones of the file the write read, which
			// may hold a pin merged since the preview.
			read := references(done.After, secret)
			if len(read) == 0 {
				// The file the write read holds no shared source any more
				// (a merge since the preview removed it): nothing to add.
				res.State, res.Detail = StateNotNeeded, "git no longer holds a git source of the shared repositories (changed since the preview); nothing written"
				return res
			}
			want = read
			return afterMerge(ctx, c, res, secret, want, func(sha string) bool { return heldAt(sha, want) })
		}
		res.State, res.PullRequest = StatePendingReview, done.Commit.PullRequest
		res.Detail = "pull request opened: preparation starts once it is merged and Flux applied it"
		return res
	}
	res.Generation = done.Agent.Generation
	return preparation(ctx, c, res, done.Agent.Generation, done.Agent.ETag, secret, done.After)
}

// afterMerge reports an agent whose git file already held the references by
// the write, from the release as it is now: preparing once it holds them,
// otherwise waiting on Flux.
func afterMerge(ctx context.Context, c api, res Result, secret string, want map[string]bool, heldAt func(sha string) bool) Result {
	list, err := c.List(ctx, res.Namespace)
	if err != nil {
		return failure(res, err)
	}
	for _, a := range list {
		if a.Name != res.Name {
			continue
		}
		res.Generation = a.Generation
		if contains(references(a.Values, secret), want) {
			return preparation(ctx, c, res, a.Generation, a.ETag, secret, a.Values)
		}
		// No commit of git that holds the references is known here: the
		// commit Flux attempted is read to tell.
		return pendingFlux(ctx, c, res, "", heldAt, func() bool { return liveLacks(ctx, c, res, secret, want) })
	}
	res.State, res.Detail = StateFailed, "the agent is no longer listed"
	return res
}

// liveLacks reports whether the agent's release, listed again now, still
// lacks a reference of want; false when it cannot be read.
func liveLacks(ctx context.Context, c api, res Result, secret string, want map[string]bool) bool {
	list, err := c.List(ctx, res.Namespace)
	if err != nil {
		return false
	}
	for _, a := range list {
		if a.Name == res.Name {
			return !contains(references(a.Values, secret), want)
		}
	}
	return false
}

// waitingReasons are the reasons of a Kustomization's Ready False that wait
// rather than fail: Flux applies once they clear.
var waitingReasons = []string{"DependencyNotReady", "Progressing", "ProgressingWithRetry", "ArtifactFailed", "SourceNotReady"}

// pendingFlux reports an agent whose git file holds the references and whose
// release does not yet. It is failed only where the Flux Kustomization that
// applies the release failed its attempt at a commit that holds the
// references: revision (CommitResult.BaseRevision of the preview that saw
// them), or the attempted commit when heldAt, a preview of the file at it,
// finds them there (unrelated commits may have moved the branch since). A
// failure of a commit without them, or a reason that waits, stays
// pending-flux with the Kustomization's state in the detail.
// A Ready Kustomization that applied a commit holding the references, while
// the release read again (stillMissing) lacks them, is failed too: the
// references do not reach the release.
func pendingFlux(ctx context.Context, c api, res Result, revision string, heldAt func(sha string) bool, stillMissing func() bool) Result {
	res.State, res.Detail = StatePendingFlux, "git holds the references; Flux has not applied them all to the release yet"
	st, err := c.Status(ctx, res.Namespace, res.Name)
	if err != nil {
		return failure(res, err)
	}
	if st.HelmRelease == nil || st.HelmRelease.Kustomization == nil {
		return res
	}
	k := st.HelmRelease.Kustomization
	holds := func(rev string) bool {
		sha := attemptedCommit(rev)
		if revision != "" && strings.HasSuffix(rev, revision) {
			return true
		}
		return sha != "" && sha != revision && heldAt != nil && heldAt(sha)
	}
	if k.Ready != nil && *k.Ready && k.LastAppliedRevision != "" && holds(k.LastAppliedRevision) && stillMissing != nil && stillMissing() {
		// Flux applied a commit whose file holds the references, and the
		// release read after it still lacks them: something on the way
		// (a Kustomize patch, another source of the release) removes them.
		res.State, res.Detail = StateFailed, fmt.Sprintf("the Flux Kustomization %s/%s applied %s, whose release file holds the references, but the release lacks them: a Kustomize patch or another source of the release overrides them", k.Namespace, k.Name, k.LastAppliedRevision)
		return res
	}
	if k.Ready == nil || *k.Ready {
		return res
	}
	what := fmt.Sprintf("the Flux Kustomization %s/%s that applies the release is not ready (%s", k.Namespace, k.Name, orDefault(k.Reason, "no reason"))
	if k.LastAttemptedRevision != "" {
		what += ", attempted " + k.LastAttemptedRevision
	}
	what += ")"
	if k.Message != "" {
		what += ": " + redact(k.Message)
	}
	if !slices.Contains(waitingReasons, k.Reason) {
		if holds(k.LastAttemptedRevision) {
			res.State, res.Detail = StateFailed, "git holds the references, and "+what
			return res
		}
	}
	res.Detail += "; " + what
	return res
}

// staleReady reports whether the Agent's Ready condition names an earlier
// generation than the Agent's: it describes the Agent before the change,
// whatever the status's own observedGeneration says.
func staleReady(a *agents.ObjectStatus) bool {
	for _, c := range a.Conditions {
		if c.Type == "Ready" {
			return c.ObservedGeneration != 0 && c.ObservedGeneration < a.Generation
		}
	}
	return false
}

// commitSHA is a full git commit SHA (SHA-1 or SHA-256).
var commitSHA = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

// attemptedCommit is the commit of a Kustomization's revision
// ("main@sha1:<sha>", "sha1:<sha>" or the bare SHA); empty when it names none.
func attemptedCommit(revision string) string {
	sha := revision[strings.LastIndex(revision, ":")+1:]
	if !commitSHA.MatchString(sha) {
		return ""
	}
	return sha
}

// preparation reports kagent's preparation of the release's generation: an
// old Ready on an earlier generation is not completion, nor is an Agent
// whose rendered spec lacks a shared reference of values (the values of
// that generation).
// etag is the release's etag (UID and generation) as the run read or wrote
// it; a status of another release, also one replaced under the same name at
// the same generation, is a conflict.
func preparation(ctx context.Context, c api, res Result, generation int64, etag, secret string, values map[string]any) Result {
	want := sharedSources(values, secret)
	st, err := c.Status(ctx, res.Namespace, res.Name)
	if err != nil {
		return failure(res, err)
	}
	if done, out := releaseApplied(st, res, generation, etag); !done {
		return out
	}
	// The status reads the Agent before its release. Read it again: this
	// Agent is read after Flux was seen to apply the generation, so it is
	// not the one rendered before.
	if st, err = c.Status(ctx, res.Namespace, res.Name); err != nil {
		return failure(res, err)
	}
	if done, out := releaseApplied(st, res, generation, etag); !done {
		return out
	}
	res.Detail = redact(st.Summary)
	missing := unrendered(st, secret, want)
	switch {
	case st.Agent == nil || !st.Agent.Exists:
		res.State, res.Detail = StatePreparing, "the release has not rendered its Agent yet"
	case len(missing) > 0:
		// Flux applied the generation that holds the references and the
		// Agent read after it renders a source without the credential: the
		// chart does not pass it on, or the Agent is not the release's.
		res.State, res.Detail = StateFailed, "the release holds the shared reference, but the rendered Agent reads "+strings.Join(missing, ", ")+" without it (does the chart version render extraAgentSpec credentialRef?)"
	case st.Agent.ObservedGeneration < st.Agent.Generation || staleReady(st.Agent):
		// kagent has not observed the rendered change: a failure or a Ready
		// reported now is of the earlier generation.
		res.State, res.Detail = StatePreparing, "kagent has not observed the Agent's current generation yet"
	case st.Verdict == agents.VerdictFailed:
		res.State = StateFailed
	case st.Verdict == agents.VerdictReady:
		res.State = StateCompleted
	default:
		res.State = StatePreparing
	}
	return res
}

// releaseApplied reports whether Flux applied the release's generation:
// its Ready condition True at it. Otherwise out is the agent's state: a
// failed or stalled release is failed, anything else still preparing,
// whatever the Agent rendered before reports.
func releaseApplied(st *agents.Status, res Result, generation int64, etag string) (bool, Result) {
	var ready, stalled *agents.Condition
	if st.HelmRelease != nil {
		for i, cond := range st.HelmRelease.Conditions {
			switch cond.Type {
			case "Ready":
				ready = &st.HelmRelease.Conditions[i]
			case "Stalled":
				stalled = &st.HelmRelease.Conditions[i]
			}
		}
	}
	switch {
	case st.HelmRelease != nil && etag != "" && st.HelmRelease.ETag != "" && st.HelmRelease.ETag != etag:
		// Another release than the one this run read or wrote: replaced,
		// or saved again since.
		res.State, res.Detail = StateConflict, "the release changed or was replaced since this run read it; run again"
	case st.HelmRelease != nil && st.HelmRelease.Generation > generation:
		// Another save changed the release since this run read it, whatever
		// Flux has observed yet: its state is not the migration's.
		res.State, res.Detail = StateConflict, fmt.Sprintf("the release changed since this run read generation %d (now %d); run again", generation, st.HelmRelease.Generation)
	case ready != nil && ready.ObservedGeneration > generation:
		res.State, res.Detail = StateConflict, fmt.Sprintf("the release changed since this run read generation %d (Flux observed %d); run again", generation, ready.ObservedGeneration)
	case stalled != nil && stalled.Status == "True" && stalled.ObservedGeneration == generation:
		// helm-controller gave up on this generation: no retry follows,
		// whatever Ready says yet.
		res.State, res.Detail = StateFailed, "Flux stalled applying the release: "+redact(stalled.Message)
	case ready == nil || ready.ObservedGeneration < generation:
		res.State, res.Detail = StatePreparing, fmt.Sprintf("Flux has not applied generation %d of the release yet", generation)
	case ready.Status == "True":
		return true, res
	case ready.Status == "False" && st.Verdict == agents.VerdictFailed:
		// A False Ready the status reads as waiting stays preparing.
		res.State, res.Detail = StateFailed, "Flux failed to apply the release: "+redact(ready.Message)
	default:
		// Unknown: helm-controller is upgrading the release.
		res.State, res.Detail = StatePreparing, fmt.Sprintf("Flux is applying generation %d of the release", generation)
	}
	return false, res
}

func failure(res Result, err error) Result {
	res.Detail = redact(err.Error())
	var e *apiError
	if errors.As(err, &e) {
		switch e.Code {
		case "invalid_request", "gitops_owned", "unsupported":
			res.State = StateRefused
			return res
		case "conflict":
			res.State = StateConflict
			return res
		}
	}
	res.State = StateFailed
	return res
}

// references are the git skills and plugins of the values' overrides that
// read with the shared credential, each as its whole entry (source, pin and
// all), so a reference on another pin or source does not count.
func references(values map[string]any, secret string) map[string]bool {
	out := map[string]bool{}
	extra, _ := values["extraAgentSpec"].(map[string]any)
	for _, kind := range []string{"skills", "plugins"} {
		list, _ := extra[kind].([]any)
		for _, entry := range list {
			item, _ := entry.(map[string]any)
			source, _ := item["source"].(map[string]any)
			git, _ := source["git"].(map[string]any)
			ref, _ := git["credentialRef"].(map[string]any)
			if name, _ := ref["name"].(string); name == secret {
				key, _ := json.Marshal(item)
				out[kind+":"+string(key)] = true
			}
		}
	}
	return out
}

// gitSource is a git source of a skill or plugin, as the rendered Agent
// reports it.
type gitSource struct{ kind, name, url, commit, path, key string }

// sharedSources are the git sources of the values' overrides that read with
// the shared credential.
func sharedSources(values map[string]any, secret string) []gitSource {
	var out []gitSource
	extra, _ := values["extraAgentSpec"].(map[string]any)
	for _, kind := range []string{"skill", "plugin"} {
		list, _ := extra[kind+"s"].([]any)
		for _, entry := range list {
			item, _ := entry.(map[string]any)
			source, _ := item["source"].(map[string]any)
			git, _ := source["git"].(map[string]any)
			ref, _ := git["credentialRef"].(map[string]any)
			if name, _ := ref["name"].(string); name == secret {
				src := gitSource{kind: kind}
				src.name, _ = item["name"].(string)
				src.url, _ = git["url"].(string)
				src.commit, _ = git["commit"].(string)
				src.path, _ = source["path"].(string)
				src.key, _ = ref["key"].(string)
				out = append(out, src)
			}
		}
	}
	return out
}

// unrendered names the sources of want that the status's rendered Agent
// does not read with the shared credential (Secret and key) as the same
// entry: kind, name, URL, commit and path.
func unrendered(st *agents.Status, secret string, want []gitSource) []string {
	var missing []string
	for _, w := range want {
		found := st.Agent != nil && slices.ContainsFunc(st.Agent.GitSources, func(r agents.RenderedGitSource) bool {
			return r.Kind == w.kind && r.Name == w.name && r.URL == w.url && r.Commit == w.commit && r.Path == w.path &&
				r.CredentialRef == secret && r.CredentialKey == w.key
		})
		if !found {
			missing = append(missing, fmt.Sprintf("%s %s (%s)", w.kind, orDefault(w.name, "unnamed"), redact(w.url)))
		}
	}
	return missing
}

// contains reports whether have holds every entry of want.
func contains(have, want map[string]bool) bool {
	for k := range want {
		if !have[k] {
			return false
		}
	}
	return true
}

// userinfo is the credentials part of a URL; query the query string and
// fragment, which can carry tokens too.
var (
	userinfo = regexp.MustCompile(`://[^/\s@]+@`)
	query    = regexp.MustCompile(`(://[^\s"'?#]*)[?#][^\s"']*`)
)

// redact drops URL credentials and query strings from text the report
// prints.
func redact(s string) string {
	return query.ReplaceAllString(userinfo.ReplaceAllString(s, "://"), "${1}?[redacted]")
}

func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

type namespaceList []string

func (n *namespaceList) String() string     { return fmt.Sprint(*n) }
func (n *namespaceList) Set(v string) error { *n = append(*n, v); return nil }

func main() {
	os.Exit(run(context.Background(), os.Args[1:], os.Getenv("AGENT_MANAGER_TOKEN"), os.Stdout, os.Stderr))
}

func run(ctx context.Context, args []string, token string, stdout, stderr io.Writer) int {
	return runWith(ctx, http.DefaultTransport, args, token, stdout, stderr)
}

// runWith is run over transport (tests pass a TLS test server's).
func runWith(ctx context.Context, transport http.RoundTripper, args []string, token string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("migrate-shared-skills", flag.ContinueOnError)
	fs.SetOutput(stderr)
	base := fs.String("url", "", "agent-manager's base URL (the REST API is under /api/v1)")
	apply := fs.Bool("apply", false, "write: without it the run is a preview and writes nothing")
	var namespaces namespaceList
	fs.Var(&namespaces, "namespace", "organization namespace to migrate; repeat it; default: every one get_info lists")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *base == "" || token == "" {
		_, _ = fmt.Fprintln(stderr, "migrate-shared-skills needs --url and the caller's bearer token in AGENT_MANAGER_TOKEN")
		return 2
	}
	// The bearer goes over TLS only (RFC 6750 5.2), and never follows a
	// redirect, which could lead elsewhere or to plain HTTP.
	if u, err := url.Parse(*base); err != nil || u.Scheme != "https" || u.Host == "" {
		_, _ = fmt.Fprintln(stderr, "--url must be an https:// URL: the bearer token is never sent over plain HTTP")
		return 2
	}
	c := &restClient{base: *base, token: token, http: &http.Client{
		Timeout:       2 * time.Minute,
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	rep, err := Run(ctx, c, Options{Apply: *apply, Namespaces: namespaces})
	if err != nil {
		_, _ = fmt.Fprintln(stderr, redact(err.Error()))
		return 1
	}
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(rep)
	if rep.Counts[StateFailed] > 0 || rep.Counts[StateConflict] > 0 {
		return 1
	}
	return 0
}
