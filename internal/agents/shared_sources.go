package agents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/giantswarm/gitops-commit/forge"
	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/giantswarm/agent-manager/internal/chart"
	"github.com/giantswarm/agent-manager/internal/skillmanager"
	"github.com/giantswarm/agent-manager/internal/skills"
	"github.com/giantswarm/agent-manager/internal/sourceevidence"
)

// PublicSourceChecker classifies repositories and checks public pins and
// paths without a private grant.
type PublicSourceChecker interface {
	ReadChecker
	RequirePublicSource(ctx context.Context, repoURL, commit, path string) error
}

// RuntimeSourceChecker checks a source with the runtime installation App, never
// with a caller's token (skills.RuntimeAccess).
type RuntimeSourceChecker interface {
	// RequireRuntimeReadable refuses a source the App cannot read at commit
	// and path: skills.ErrRuntimeInaccessible.
	RequireRuntimeReadable(ctx context.Context, repoURL, commit, path string) error
}

// SourceEvidenceStore keeps the evidence of a successful private source
// preflight (sourceevidence.ConfigMapStore).
type SourceEvidenceStore interface {
	Put(ctx context.Context, e sourceevidence.Evidence) error
}

// ErrSourcePending marks a source that passed every check but that the
// runtime credential does not cover yet: it is provisionable, not
// inaccessible. Nothing is written for it.
var ErrSourcePending = errors.New("source_pending")

// sourcePreflight is what prepareSharedSources found: every effective git
// source with its access, and which entries are pending.
type sourcePreflight struct {
	// at is when the preflight ran: the evidence's validation time, which
	// orders proposals of the same agent.
	at        time.Time
	operation string
	name      string
	// agent is the name of the Agent the values render: agent.name where
	// set, the request's name otherwise.
	agent     string
	release   sourceevidence.Agent
	sources   []sourceevidence.Source
	pendingAt []string
	// unpublishedAt are configured sources whose runtime credential the
	// issuer has yet to publish in the namespace: pending too.
	unpublishedAt []string
	// chartVersion is the agent chart version checkValues validated and
	// rendered the values with.
	chartVersion string
	chartSource  string
}

// needsAdmission reports whether the proposal has a private source, shared or
// pending, which admission must decide on.
func (p *sourcePreflight) needsAdmission() bool {
	return p != nil && slices.ContainsFunc(p.sources, func(s sourceevidence.Source) bool {
		return s.Access == sourceevidence.AccessShared || s.Access == sourceevidence.AccessPending
	})
}

// privatePlugin reports whether the proposal holds the git plugin at url,
// commit and path as a private source, shared or pending.
func (p *sourcePreflight) privatePlugin(url, commit, path string) bool {
	if p == nil {
		return false
	}
	u := NormalizeSkillSourceURL(url)
	return slices.ContainsFunc(p.sources, func(s sourceevidence.Source) bool {
		return s.Kind == sourceevidence.KindPlugin && (s.Access == sourceevidence.AccessShared || s.Access == sourceevidence.AccessPending) &&
			strings.EqualFold(s.Repository, u) && strings.EqualFold(s.Commit, commit) && strings.Trim(s.Path, "/") == strings.Trim(path, "/")
	})
}

// pendingError refuses a proposal with a pending source; nil for none.
// recorded says whether its evidence was stored.
func (p *sourcePreflight) pendingError(recorded bool) error {
	if p == nil || len(p.pendingAt)+len(p.unpublishedAt) == 0 {
		return nil
	}
	note := ""
	if recorded {
		note = " The validation is recorded."
	}
	var reasons []string
	if len(p.pendingAt) > 0 {
		reasons = append(reasons, fmt.Sprintf("%s passed the access checks, but the runtime skills credential does not cover it yet; ask a platform admin to add the repository to the shared skills repositories", strings.Join(p.pendingAt, ", ")))
	}
	if len(p.unpublishedAt) > 0 {
		reasons = append(reasons, fmt.Sprintf("%s passed the access checks, but the runtime skills credential is not published in the namespace yet; agent-manager provisions it within a minute, call again then", strings.Join(p.unpublishedAt, ", ")))
	}
	return fmt.Errorf("%w: %w: %s; nothing was written.%s", ErrConflict, ErrSourcePending, strings.Join(reasons, "; "), note)
}

// privateSource is an effective git source that needs a private grant.
type privateSource struct {
	at     string
	kind   string
	url    string
	commit string
	path   string
	skills []string
}

// prepareSharedSources checks the effective template, including retained
// sources and extraAgentSpec overrides, before any persistent write. The
// generic chart already supports extraAgentSpec: use it to put credentials
// only on configured sources, while public sources fetch anonymously.
//
// Every effective private source (configured, or unlisted and not anonymously
// readable) needs the caller's write authority over the agent's release, the
// caller's own read of the repository at its pin and path, and, with
// SourceRuntime, the runtime App's read of it. A source removed by the
// request is no longer effective and is not checked. An unlisted private
// source that passes every check is pending: the runtime credential covers
// configured repositories only.
//
// release is the live HelmRelease an update writes, whose own namespace and
// name the caller's update access is reviewed on; nil for a create.
func (s *Service) prepareSharedSources(ctx context.Context, st *site, values map[string]any, operation, name string, release *unstructured.Unstructured) error {
	st.sources = nil
	cfg := st.compose
	if !cfg.SharedSkillsHere || cfg.SharedSkillsSecretName == "" {
		return nil
	}
	extra, _ := values["extraAgentSpec"].(map[string]any)
	if extra == nil {
		extra = map[string]any{}
	}
	pre := &sourcePreflight{at: time.Now(), operation: operation, name: name, agent: name}
	pre.release = sourceevidence.Agent{Namespace: st.fluxNS, Name: st.releaseName(name)}
	if block, _ := values["agent"].(map[string]any); block != nil {
		if rendered, _ := block["name"].(string); rendered != "" {
			pre.agent = rendered
		}
	}
	var private []privateSource
	var sharedAt []string
	public := map[string]bool{}
	for _, kind := range []string{skillsValuesKey, pluginsValuesKey} {
		list := effectiveArtifactSources(values, extra, kind)
		for i, entry := range list {
			item, _ := entry.(map[string]any)
			source, _ := item["source"].(map[string]any)
			git, _ := source["git"].(map[string]any)
			names, _ := item[skillsValuesKey].([]any)
			sourceKind := sourceevidence.KindSkill
			if kind == pluginsValuesKey {
				sourceKind = sourceevidence.KindPlugin
			}
			mount, _ := item["name"].(string)
			path, _ := source["path"].(string)
			if git == nil {
				// OCI and bucket sources take no credential, but they are
				// part of the proposal the evidence binds.
				s, ok, err := otherSource(source, fmt.Sprintf("%s[%d]", kind, i))
				if err != nil {
					return err
				}
				if ok {
					s.Kind, s.Name, s.Path, s.Skills = sourceKind, mount, path, anyStrings(names)
					pre.sources = append(pre.sources, s)
				}
				continue
			}
			raw, _ := git["url"].(string)
			u := NormalizeSkillSourceURL(raw)
			if u == "" {
				return invalidf("%s source %q must be a canonical HTTPS GitHub repository URL: this installation reads the skills of organization agents with a shared GitHub credential, which takes no repository on another host", kind, redactUserinfo(raw))
			}
			at := fmt.Sprintf("%s[%d]", kind, i)
			commit, _ := git["commit"].(string)
			evidence := sourceevidence.Source{Kind: sourceKind, Name: mount, Repository: u, Path: path, Commit: commit, Skills: anyStrings(names)}
			candidate := privateSource{at: at, kind: kind, url: raw, commit: commit, path: path, skills: anyStrings(names)}
			listed := slices.Contains(cfg.SharedSkillsSources, u)
			// Visibility comes first: a public repository, configured or
			// not, needs no private grant and gets no credential.
			isPublic, known := public[u]
			if !known && s.cfg.SharedSkillsPublic != nil {
				var err error
				if isPublic, err = s.anonymouslyReadable(ctx, raw); err != nil {
					return fmt.Errorf("%s: %w: whether the source is public could not be checked; try again shortly", at, skillmanager.ErrUnavailable)
				}
				public[u] = isPublic
			}
			switch {
			case isPublic:
				if err := s.cfg.SharedSkillsPublic.RequirePublicSource(ctx, raw, commit, path); err != nil {
					if errors.Is(err, skills.ErrNotFound) {
						return invalidf("%s: the public source's commit pin or path could not be read", at)
					}
					return fmt.Errorf("%s: %w: the public source's pin and path could not be checked", at, skillmanager.ErrUnavailable)
				}
				// A public repository grants no private authority.
				delete(git, "credentialRef")
				evidence.Access = sourceevidence.AccessPublic
			case listed:
				git["credentialRef"] = map[string]any{"name": cfg.SharedSkillsSecretName, "key": "token"}
				evidence.CredentialRef, evidence.Access = cfg.SharedSkillsSecretName, sourceevidence.AccessShared
				private = append(private, candidate)
				sharedAt = append(sharedAt, at)
			case s.cfg.SharedSkillsPublic == nil && s.cfg.SourceRuntime == nil:
				return invalidf("%s source %q is outside the configured shared repositories and its public access cannot be checked", kind, redactUserinfo(raw))
			case s.cfg.SourceRuntime == nil:
				return invalidf("%s source %q cannot be fetched anonymously and is outside the configured shared repositories; no agent or credential was written", kind, redactUserinfo(raw))
			default:
				delete(git, "credentialRef")
				evidence.Access = sourceevidence.AccessPending
				pre.pendingAt = append(pre.pendingAt, at)
				private = append(private, candidate)
			}
			pre.sources = append(pre.sources, evidence)
		}
		if len(list) > 0 {
			extra[kind] = list
		}
	}
	if err := s.requirePrivateSources(ctx, st, operation, name, release, private); err != nil {
		return err
	}
	if err := s.checkSharedPublication(ctx, st, pre, sharedAt); err != nil {
		return err
	}
	if len(extra) > 0 {
		values["extraAgentSpec"] = extra
	}
	// The chart's references would also reach unlisted public sources.
	delete(values, SkillsGitAuthValuesKey)
	delete(values, SkillsGitAuthRefsValuesKey)
	st.sources = pre
	return nil
}

// moveCopiedCuratedSources removes the curated skills or plugins list of each
// kind whose entries prepareSharedSources copied, pins and all, into a new
// extraAgentSpec override (the migration's save in mode commit). The override
// shadows the curated list, so the chart renders the same sources; and the
// pull request changes the curated lines too, so a person's repin of one of
// them merged while the pull request is in review conflicts in git rather
// than being shadowed by the override's older pin.
func moveCopiedCuratedSources(values map[string]any, kinds []string) {
	extra, _ := values["extraAgentSpec"].(map[string]any)
	for _, kind := range kinds {
		if _, overridden := extra[kind].([]any); overridden {
			delete(values, kind)
		}
	}
}

// keepOmittedAgentName removes agent.name from after where before omitted
// it (the chart then names the agent after the release, as before).
func keepOmittedAgentName(before, after map[string]any) {
	if _, had, _ := unstructured.NestedFieldNoCopy(before, "agent", "name"); had {
		return
	}
	agentBlock, _ := after["agent"].(map[string]any)
	if agentBlock == nil {
		return
	}
	delete(agentBlock, "name")
	if _, hadBlock := before["agent"]; !hadBlock && len(agentBlock) == 0 {
		delete(after, "agent")
	}
}

// beyondSharedReferences are the changed values paths that a save adding the
// shared references does not need (Update.OnlySharedReferences): anything but
// the skills and plugins overrides, the curated lists they replace, and the
// legacy skillsGitAuthSecretRef the shared reference supersedes.
func beyondSharedReferences(changed []string) []string {
	var out []string
	for _, p := range changed {
		switch {
		case p == skillsValuesKey || p == pluginsValuesKey,
			p == "extraAgentSpec",
			strings.HasPrefix(p, "extraAgentSpec."+skillsValuesKey),
			strings.HasPrefix(p, "extraAgentSpec."+pluginsValuesKey),
			p == SkillsGitAuthValuesKey || strings.HasPrefix(p, SkillsGitAuthValuesKey+"."),
			strings.HasPrefix(p, SkillsGitAuthRefsValuesKey):
		default:
			out = append(out, p)
		}
	}
	return out
}

// checkSharedPublication marks the configured sources of pre pending when
// the runtime credential they reference is provisionable but not published
// in the namespace yet. It only reads (previews too): publication stays with
// the issuer's refresh and, for a write, requireSharedCredential.
// sharedAt names those entries.
func (s *Service) checkSharedPublication(ctx context.Context, st *site, pre *sourcePreflight, sharedAt []string) error {
	if s.cfg.SharedSkillsSecret == nil || len(sharedAt) == 0 {
		return nil
	}
	published, err := s.cfg.SharedSkillsSecret.Published(ctx, st.ns())
	switch {
	case errors.Is(err, skills.ErrSharedSecretNotProvisioned):
		return fmt.Errorf("%w: the shared skills credential is not provisioned in %s, so its configured sources cannot be fetched there; nothing was written", ErrUnsupported, st.ns())
	case err != nil:
		return fmt.Errorf("%w: whether the shared skills credential is published in %s could not be read; nothing was written, try again shortly: %v", skillmanager.ErrUnavailable, st.ns(), err)
	case published:
		return nil
	}
	for i := range pre.sources {
		src := &pre.sources[i]
		if src.Access != sourceevidence.AccessShared {
			continue
		}
		// The proposed configuration keeps the credential reference, so
		// the evidence does too; a pending source is in no projection.
		src.Access = sourceevidence.AccessPending
	}
	pre.unpublishedAt = sharedAt
	return nil
}

// anonymouslyReadable reports whether SharedSkillsPublic reads raw without a
// token. Only a "not readable" or "not found" answer means private; any
// other failure (a rate limit, an outage) is an error, never a verdict.
func (s *Service) anonymouslyReadable(ctx context.Context, raw string) (bool, error) {
	err := s.cfg.SharedSkillsPublic.RequireReadable(ctx, raw)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, skills.ErrNotReadable), errors.Is(err, skills.ErrNotFound):
		return false, nil
	}
	return false, err
}

// otherSource is the evidence of an artifact source that is not git: an OCI
// image reference or an S3 object version. ok is false for none of them. An
// S3 endpoint that carries credentials (userinfo, a query or a fragment) is
// refused without echoing it: evidence holds no secret.
func otherSource(source map[string]any, at string) (sourceevidence.Source, bool, error) {
	if ref, _ := source["oci"].(string); ref != "" {
		if registry, _, _ := strings.Cut(ref, "/"); strings.Contains(registry, "@") {
			return sourceevidence.Source{}, false, invalidf("%s: the OCI reference must not carry credentials", at)
		}
		return sourceevidence.Source{OCI: ref, Access: sourceevidence.AccessOCI}, true, nil
	}
	bucket, _ := source["bucket"].(map[string]any)
	s3, _ := bucket["s3"].(map[string]any)
	if s3 == nil {
		return sourceevidence.Source{}, false, nil
	}
	str := func(k string) string { v, _ := s3[k].(string); return v }
	endpoint := str("endpoint")
	u, err := url.Parse(endpoint)
	if err != nil || u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.Contains(endpoint, "#") {
		return sourceevidence.Source{}, false, invalidf("%s: the S3 endpoint must be a plain HTTP(S) URL without credentials, query or fragment", at)
	}
	return sourceevidence.Source{Bucket: &sourceevidence.Bucket{
		Endpoint: endpoint, Region: str("region"), Bucket: str("bucket"), Key: str("key"), VersionID: str("versionId"),
	}, Access: sourceevidence.AccessBucket}, true, nil
}

func anyStrings(list []any) []string {
	var out []string
	for _, v := range list {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// refuseDroppedCredentials refuses a save that would take away a read
// credential the agent's own values give a source (Update.KeepCredentials).
// A source's own credentialRef must stay as it was; the legacy
// skillsGitAuthSecretRef may only go when every git source it reached now
// carries the shared reference.
func refuseDroppedCredentials(st *site, name string, before, after map[string]any) error {
	shared := st.compose.SharedSkillsSecretName
	beforeExtra, _ := before["extraAgentSpec"].(map[string]any)
	afterExtra, _ := after["extraAgentSpec"].(map[string]any)
	allShared := true
	for _, kind := range []string{skillsValuesKey, pluginsValuesKey} {
		was := effectiveArtifactSources(before, beforeExtra, kind)
		now := effectiveArtifactSources(after, afterExtra, kind)
		for i, entry := range now {
			item, _ := entry.(map[string]any)
			if _, ok, _ := unstructured.NestedMap(item, "source", "git"); !ok {
				continue
			}
			ref, _, _ := unstructured.NestedString(item, "source", "git", "credentialRef", "name")
			if ref != shared {
				allShared = false
			}
			if i >= len(was) {
				continue
			}
			old, _ := was[i].(map[string]any)
			own, _, _ := unstructured.NestedString(old, "source", "git", "credentialRef", "name")
			if own != "" && own != shared && own != ref {
				raw, _, _ := unstructured.NestedString(old, "source", "git", "url")
				return invalidf("agent %s's %s source %q reads with its own credential %s, which this save would replace; no agent or credential was written", st.describe(name), kind, redactUserinfo(raw), own)
			}
		}
	}
	legacy, _, _ := unstructured.NestedString(before, SkillsGitAuthValuesKey, "name")
	if legacy == "" {
		legacy = gitAuthRefs(before)[installationGitHost]
	}
	if legacy == "" || legacy == shared {
		return nil
	}
	if kept, _, _ := unstructured.NestedString(after, SkillsGitAuthValuesKey, "name"); kept == legacy || allShared {
		return nil
	}
	return invalidf("agent %s reads its git sources with its own credential %s, which this save would remove from sources outside the shared repositories; no agent or credential was written", st.describe(name), legacy)
}

// addsSharedReference reports whether after has a git source, as its whole
// entry (source, pin and all), that reads with the shared credential and
// that before lacks (Update.OnlySharedReferences).
func addsSharedReference(st *site, before, after map[string]any) bool {
	shared := st.compose.SharedSkillsSecretName
	refs := func(values map[string]any) map[string]bool {
		out := map[string]bool{}
		extra, _ := values["extraAgentSpec"].(map[string]any)
		for _, kind := range []string{skillsValuesKey, pluginsValuesKey} {
			for _, entry := range effectiveArtifactSources(values, extra, kind) {
				item, _ := entry.(map[string]any)
				if name, _, _ := unstructured.NestedString(item, "source", "git", "credentialRef", "name"); name == shared && shared != "" {
					key, _ := json.Marshal(item)
					out[kind+":"+string(key)] = true
				}
			}
		}
		return out
	}
	had := refs(before)
	for k := range refs(after) {
		if !had[k] {
			return true
		}
	}
	return false
}

// requirePrivateSources runs the checks of every private source: the caller's
// write authority, the caller's read at each pin and path (the pinner, as for
// a new source), then the runtime App's read. A refusal names the entry and
// never what GitHub answered the App.
func (s *Service) requirePrivateSources(ctx context.Context, st *site, operation, name string, release *unstructured.Unstructured, private []privateSource) error {
	if len(private) == 0 {
		return nil
	}
	if err := s.requireOrganizationWrite(ctx, st, operation, name, release); err != nil {
		return err
	}
	seen := map[string]bool{}
	var skillItems, pluginItems []skillmanager.Item
	var skillAt, pluginAt []string
	for _, p := range private {
		if err := requireFreshReadableRepo(ctx, s.pinner, seen, p.url, p.at); err != nil {
			return err
		}
		if !skills.CommitPattern.MatchString(p.commit) {
			return invalidf("%s has no full commit pin", p.at)
		}
		it := skillmanager.Item{Git: &skillmanager.Git{URL: p.url, Commit: p.commit}, Path: p.path}
		if p.kind == pluginsValuesKey {
			it.Skills = p.skills
			pluginItems, pluginAt = append(pluginItems, it), append(pluginAt, p.at)
		} else {
			skillItems, skillAt = append(skillItems, it), append(skillAt, p.at)
		}
	}
	gotSkills, gotPlugins, err := s.pinner.Resolve(ctx, skillItems, pluginItems)
	if err != nil {
		return pinError(err, func(i int) string { return skillAt[i] }, func(i int) string { return pluginAt[i] }, len(skillAt), len(pluginAt))
	}
	if len(gotSkills) != len(skillItems) || len(gotPlugins) != len(pluginItems) {
		return fmt.Errorf("%w: the pinner answered other items than it was asked", skillmanager.ErrUnavailable)
	}
	for i, got := range append(slices.Clone(gotSkills), gotPlugins...) {
		want := append(slices.Clone(skillItems), pluginItems...)[i]
		if got.Git == nil || !strings.EqualFold(got.Git.Commit, want.Git.Commit) {
			return invalidf("%s: commit %s could not be confirmed", append(slices.Clone(skillAt), pluginAt...)[i], want.Git.Commit)
		}
	}
	if s.cfg.SourceRuntime == nil {
		return nil
	}
	for _, p := range private {
		err := s.cfg.SourceRuntime.RequireRuntimeReadable(ctx, p.url, p.commit, p.path)
		switch {
		case err == nil:
		case errors.Is(err, skills.ErrRuntimeInaccessible):
			return fmt.Errorf("%w: %s: the platform's runtime skills GitHub App cannot read this source at its pin; no agent, commit or credential was written", ErrForbidden, p.at)
		default:
			return fmt.Errorf("%s: %w: the runtime skills GitHub App could not be asked", p.at, skillmanager.ErrUnavailable)
		}
	}
	return nil
}

// requireOrganizationWrite refuses a caller who may not write the agent's
// release in the Organization's namespace, in both write modes: create on
// HelmReleases for a new agent, update on the release for an existing one:
// release, the one the update writes, else the release the name maps to.
func (s *Service) requireOrganizationWrite(ctx context.Context, st *site, operation, name string, release *unstructured.Unstructured) error {
	if operation == "create" {
		return s.requireCreate(ctx, st, name)
	}
	ns, rel := st.fluxNS, st.releaseName(name)
	if release != nil {
		ns, rel = release.GetNamespace(), release.GetName()
	}
	access := s.createAccess(ns)
	access.Verb, access.Name = verbUpdate, rel
	review := &authorizationv1.SelfSubjectAccessReview{Spec: authorizationv1.SelfSubjectAccessReviewSpec{ResourceAttributes: access}}
	answer, err := st.fluxClient.Typed().AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, review, metav1.CreateOptions{})
	if err != nil {
		return wrapKube(err, "review update access to HelmRelease")
	}
	if !answer.Status.Allowed {
		return forbiddenf("private skill sources of %s need update access to HelmRelease %s/%s", st.describe(name), ns, rel)
	}
	return nil
}

// requireValidatedChartSource refuses, for a proposal with private sources,
// a live chart source the validation did not render: the OCIRepository
// ns/name, where it exists, must have the configured chart's URL and range,
// which checkValues rendered and the evidence vouches for, and no tag or
// digest, which Flux prefers to the range. Flux would install another
// chart's version with the values otherwise. A missing one is accepted only
// where the same request creates it from the configured chart (creates).
func (s *Service) requireValidatedChartSource(ctx context.Context, st *site, ns, name string, creates bool) error {
	if !st.sources.needsAdmission() {
		return nil
	}
	existing, err := st.flux.Resource(s.ociRepositoryGVR()).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		if creates {
			return requireSelectedChart(st, ns, name, "")
		}
		return conflictf("the chart source OCIRepository %s/%s the release names does not exist: private skill sources are validated against the configured chart only, so nothing was written; restore the chart source and call again", ns, name)
	}
	if err != nil {
		return wrapKube(err, fmt.Sprintf("get OCIRepository %s/%s", ns, name))
	}
	if err := configuredChartSource(st, existing, ns, name, "the chart source OCIRepository"); err != nil {
		return err
	}
	return requireSelectedChart(st, ns, name, artifactVersion(existing))
}

// requireSelectedChart confirms the version against the version Flux has
// resolved or the configured registry selection preflight resolved itself.
func requireSelectedChart(st *site, ns, name, resolved string) error {
	version := st.sources.chartVersion
	var filter *regexp.Regexp
	if st.compose.ChartSemverFilter != "" {
		var err error
		filter, err = regexp.Compile(st.compose.ChartSemverFilter)
		if err != nil {
			return conflictf("OCIRepository %s/%s has an invalid configured chart filter", ns, name)
		}
	}
	plain := strings.TrimPrefix(version, "v")
	if _, err := chart.LatestFiltered([]string{plain, "v" + plain}, st.compose.ChartSemver, filter); err != nil {
		return conflictf("OCIRepository %s/%s does not select agent chart %s under its configured range %s and tag filter; private skill sources need the chart Flux installs, so nothing was written", ns, name, version, st.compose.ChartSemver)
	}
	if resolved != "" && resolved != plain {
		return conflictf("the chart source OCIRepository %s/%s resolves agent chart %s, but the values were validated against %s: private skill sources need the chart Flux installs, so nothing was written; call again once Flux has reconciled the chart source", ns, name, resolved, st.sources.chartVersion)
	}
	if resolved == "" && st.sources.chartSource != chart.SourceRegistry {
		return conflictf("OCIRepository %s/%s has no resolved chart, and preflight used the embedded chart %s; private skill sources need the chart Flux installs, so nothing was written; call again when chart resolution succeeds", ns, name, version)
	}
	return nil
}

// configuredChartSource refuses source, the OCIRepository ns/name as what
// names it, unless it selects the configured chart: its URL and range, and no
// tag or digest, which Flux prefers to the range.
func configuredChartSource(st *site, source *unstructured.Unstructured, ns, name, what string) error {
	want := BuildOCIRepository(ns, st.compose)
	for _, field := range [][]string{{"spec", "url"}, {"spec", "ref", "semver"}, {"spec", "ref", "semverFilter"}, {"spec", "ref", "tag"}, {"spec", "ref", "digest"}} {
		got, _, _ := unstructured.NestedString(source.Object, field...)
		expected, _, _ := unstructured.NestedString(want.Object, field...)
		if got != expected {
			return conflictf("%s %s/%s has %s %q, not the configured %q: private skill sources are validated against the configured chart only, so nothing was written; move the chart source to the configured chart (the migrate command does) and call again", what, ns, name, strings.Join(field[1:], "."), got, expected)
		}
	}
	// The validation renders the chart's Helm layer; a layer selector picks
	// another artifact of the same reference.
	got, _, _ := unstructured.NestedFieldNoCopy(source.Object, "spec", "layerSelector")
	expected, _, _ := unstructured.NestedFieldNoCopy(want.Object, "spec", "layerSelector")
	if !equality.Semantic.DeepEqual(got, expected) {
		return conflictf("%s %s/%s has a different spec.layerSelector from the configured chart: private skill sources are validated against the configured chart only, so nothing was written; remove spec.layerSelector and call again", what, ns, name)
	}
	return nil
}

// requireChartSourceInGit has c check, on the revision the write goes on
// (a recheck: the base, or the prospective merge with an open pull request),
// the chart source the release hr names as agent-manager's directory defines
// it in Git, with the write planned there: Flux applies that definition after
// the merge, so it must be the configured chart as the live one must be
// (requireValidatedChartSource). A branch without the file leaves the live
// one, which is checked.
//
// Both the content the write plans for the file and the content the revision
// holds are checked: the write may leave the revision's as it is where the
// base already has the planned content. Where the target's Kustomization
// applies the live chart source (its Flux labels name it), the chart source
// must be defined in that file on the revision: one defined elsewhere, or
// removed by the revision (Flux would prune it), is refused, as it is not
// checked.
func (s *Service) requireChartSourceInGit(ctx context.Context, st *site, c *agentCommit, hr *unstructured.Unstructured) error {
	if !st.sources.needsAdmission() {
		return nil
	}
	ns, name, ok := releaseChartSource(hr)
	if !ok {
		return nil
	}
	managed := false
	if c.loc.kustomization != "" {
		live, err := st.flux.Resource(s.ociRepositoryGVR()).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
		switch {
		case apierrors.IsNotFound(err):
		case err != nil:
			return wrapKube(err, fmt.Sprintf("get OCIRepository %s/%s", ns, name))
		default:
			labels := live.GetLabels()
			managed = labels[KustomizationNamespaceLabel]+"/"+labels[KustomizationNameLabel] == c.loc.kustomization
		}
	}
	p := c.file(kindOCIRepository, name)
	check := func(b branchRead, content []byte) (bool, error) {
		objs, err := fileObjects(content)
		if err != nil {
			return false, conflictf("the chart source file %s in %s on %s cannot be read (%v): private skill sources are validated against the configured chart only, so nothing was written", p, b.loc.Repository, b.branchName(), err)
		}
		for _, o := range objs {
			if o.GetKind() == kindOCIRepository && o.GetName() == name && orDefault(o.GetNamespace(), ns) == ns {
				return true, configuredChartSource(st, o, ns, name, fmt.Sprintf("the chart source in %s on %s, OCIRepository", p, b.branchName()))
			}
		}
		return false, nil
	}
	c.recheck(func(ctx context.Context, b branchRead) error {
		found := false
		if content := b.files[p]; content != nil {
			ok, err := check(b, content)
			if err != nil {
				return err
			}
			found = found || ok
		}
		content, err := b.remote.ReadFile(ctx, b.loc.Repository, b.loc.Branch, p)
		switch {
		case errors.Is(err, forge.ErrFileNotFound):
		case err != nil:
			return commitError(b.gh, err)
		default:
			ok, err := check(b, content)
			if err != nil {
				return err
			}
			found = found || ok
		}
		if managed && !found {
			return conflictf("the chart source OCIRepository %s/%s, which the Kustomization %s applies, is not defined in %s on %s, where agent-manager checks it: private skill sources are validated against the configured chart only, so nothing was written; keep the chart source in that file and call again", ns, name, c.loc.kustomization, p, b.branchName())
		}
		return nil
	})
	return nil
}

// artifactVersion is the chart version of an OCIRepository's current
// artifact (status.artifact.revision, <version>@<digest>), "" before Flux
// resolved one.
func artifactVersion(source *unstructured.Unstructured) string {
	revision, _, _ := unstructured.NestedString(source.Object, "status", "artifact", "revision")
	version, _, _ := strings.Cut(revision, "@")
	version, _, _ = strings.Cut(version, "/")
	return strings.TrimPrefix(version, "v")
}

// requireValidatedRelease refuses, for a proposal with private sources, a
// HelmRelease that would install something other than what the validation
// rendered: one whose chartRef names no OCIRepository or one that is not
// the validated chart (requireValidatedChartSource), and one with Helm
// post-renderers, which change the rendered objects (a source pin among
// them) after the chart, past the dry run and the evidence, or a target
// namespace other than the release's, where the Agent the checks and the
// evidence describe is not. The last two are refused whatever sources the
// values name, since a post-renderer could add a private one past the scan.
// creates is set where the request creates a missing chart source.
func (s *Service) requireValidatedRelease(ctx context.Context, st *site, hr *unstructured.Unstructured, creates bool) error {
	if st.sources == nil {
		return nil
	}
	if renderers, _, _ := unstructured.NestedSlice(hr.Object, "spec", "postRenderers"); len(renderers) > 0 {
		return conflictf("HelmRelease %s/%s has post-renderers, which change the objects the chart renders after the checks: skill sources are validated against the chart's own output only, so nothing was written; remove the post-renderers and call again", hr.GetNamespace(), hr.GetName())
	}
	if target, _, _ := unstructured.NestedString(hr.Object, "spec", "targetNamespace"); target != "" && target != hr.GetNamespace() {
		return conflictf("HelmRelease %s/%s installs into namespace %s: skill sources are validated and recorded for the release's own namespace only, so nothing was written; remove spec.targetNamespace and call again", hr.GetNamespace(), hr.GetName(), target)
	}
	st.sources.release = sourceevidence.Agent{Namespace: hr.GetNamespace(), Name: hr.GetName()}
	_, _, name := renderedAgent(hr)
	if !st.sources.needsAdmission() {
		st.sources.agent = name
		return nil
	}
	if name != st.sources.agent {
		return conflictf("HelmRelease %s/%s renders Agent %s: private skill sources are validated and recorded for Agent %s only, so nothing was written; set values.agent.name to match and call again", hr.GetNamespace(), hr.GetName(), name, st.sources.agent)
	}
	sourceNS, source, ok := releaseChartSource(hr)
	if !ok {
		return conflictf("HelmRelease %s/%s names no OCIRepository chart source: private skill sources are validated against the configured chart only, so nothing was written", hr.GetNamespace(), hr.GetName())
	}
	return s.requireValidatedChartSource(ctx, st, sourceNS, source, creates)
}

// manifestObject is the object of a one-document manifest.
func manifestObject(manifest string) (*unstructured.Unstructured, error) {
	objs, err := fileObjects([]byte(manifest))
	if err != nil || len(objs) != 1 {
		return nil, fmt.Errorf("read the HelmRelease manifest: %d objects, %v", len(objs), err)
	}
	return objs[0], nil
}

// releaseChartSource is the namespace and name of the OCIRepository hr's
// chartRef names; ok is false for a release without one.
func releaseChartSource(hr *unstructured.Unstructured) (ns, name string, ok bool) {
	ref := chartRefOf(hr)
	if ref == nil || ref.Kind != kindOCIRepository || ref.Name == "" {
		return "", "", false
	}
	return orDefault(ref.Namespace, hr.GetNamespace()), ref.Name, true
}

// recordSourceEvidence is the last step before a write with a successful
// preflight, after every other check passed: it stores the proposal's
// evidence (not on a dry run) and refuses the write when it cannot, so no
// write succeeds without its evidence and admission projection. A proposal
// with a pending source is then refused, nothing else written for it. A
// write that fails after this leaves an abandoned proposal, which expires
// and, like every proposal, adds no runtime scope. It answers the result's
// WriteOutcome.SourceEvidence: "" when none applies. values is the release's
// final proposed configuration, which the evidence binds by digest.
func (s *Service) recordSourceEvidence(ctx context.Context, st *site, mode string, values map[string]any, dryRun bool) (string, error) {
	pre := st.sources
	if pre == nil {
		return "", nil
	}
	outcome := ""
	if s.cfg.SourceEvidence != nil && !dryRun {
		err := s.putSourceEvidence(ctx, st, mode, values)
		switch {
		case errors.Is(err, sourceevidence.ErrExpired):
			return "", fmt.Errorf("%w: source validation for agent %s expired before publication; repeat the call", ErrConflict, st.describe(pre.name))
		case errors.Is(err, sourceevidence.ErrSuperseded):
			return "", fmt.Errorf("%w: a later proposal of agent %s was validated meanwhile; nothing was written, read the agent again and repeat the call", ErrConflict, st.describe(pre.name))
		case err != nil:
			return "", fmt.Errorf("%w: the private source evidence of agent %s could not be stored, so nothing was written; try again shortly: %v", skillmanager.ErrUnavailable, st.describe(pre.name), err)
		}
		outcome = SourceEvidenceRecorded
	}
	return outcome, pre.pendingError(outcome == SourceEvidenceRecorded)
}

// SourceEvidenceRecorded is WriteOutcome.SourceEvidence of a write whose
// evidence was stored before it.
const SourceEvidenceRecorded = "recorded"

func (s *Service) putSourceEvidence(ctx context.Context, st *site, mode string, values map[string]any) error {
	pre := st.sources
	org, err := s.organizationOf(ctx, st)
	if err != nil {
		return err
	}
	config, err := sourceevidence.ConfigDigest(values)
	if err != nil {
		return err
	}
	e := sourceevidence.New(org, sourceevidence.Agent{Namespace: st.ns(), Name: pre.agent}, pre.operation, mode, VerifiedRequestedBy(ctx), config, pre.sources, pre.at)
	return s.cfg.SourceEvidence.Put(ctx, e.ForRelease(pre.release, pre.sources))
}

// organizationOf is the Organization of the site's namespace.
func (s *Service) organizationOf(ctx context.Context, st *site) (sourceevidence.Organization, error) {
	if s.cfg.OrganizationIdentity != nil {
		org, err := s.cfg.OrganizationIdentity(ctx, st.ns())
		if err != nil {
			return sourceevidence.Organization{}, fmt.Errorf("%w: the organization of %s could not be read: %v", ErrUnsupported, st.ns(), err)
		}
		return org, nil
	}
	org := sourceevidence.Organization{Namespace: st.ns()}
	if s.cfg.Tenants != nil {
		owners, err := s.cfg.Tenants.Owners(ctx)
		if err != nil {
			return sourceevidence.Organization{}, fmt.Errorf("%w: the organization of %s could not be read: %v", ErrUnsupported, st.ns(), err)
		}
		org.Name = owners[st.ns()]
	}
	return org, nil
}

func effectiveArtifactSources(values, extra map[string]any, kind string) []any {
	if list, ok := extra[kind].([]any); ok {
		return list
	}
	list, _ := values[kind].([]any)
	out := make([]any, 0, len(list))
	for _, entry := range list {
		item, _ := entry.(map[string]any)
		source := map[string]any{}
		for _, field := range []string{"git", "oci", "path"} {
			if value, ok := item[field]; ok {
				source[field] = value
			}
		}
		raw := map[string]any{"source": source}
		for _, field := range []string{"name", skillsValuesKey} {
			if value, ok := item[field]; ok {
				raw[field] = value
			}
		}
		// Do not introduce credentialRef into the curated git values: its
		// schema intentionally has no such field.
		out = append(out, (&unstructured.Unstructured{Object: raw}).DeepCopy().Object)
	}
	return out
}

// refreshSharedOverrides changes only git pins in the effective raw lists.
// An explicit list in the update replaces its override in mergedValues;
// otherwise even an empty override takes precedence over curated values.
func (s *Service) refreshSharedOverrides(ctx context.Context, st *site, values map[string]any, upd Update) (bool, bool, error) {
	if !upd.RefreshSkills || !st.compose.SharedSkillsHere || st.compose.SharedSkillsSecretName == "" {
		return false, false, nil
	}
	extra, _ := values["extraAgentSpec"].(map[string]any)
	skillList, hasSkills := extra[skillsValuesKey].([]any)
	pluginList, hasPlugins := extra[pluginsValuesKey].([]any)
	hasSkills = hasSkills && upd.Skills == nil
	hasPlugins = hasPlugins && upd.Plugins == nil
	template := map[string]any{}
	if hasSkills {
		template[skillsValuesKey] = skillList
	}
	if hasPlugins {
		template[pluginsValuesKey] = pluginList
	}
	// These are the same source shapes read from a rendered Agent. Reuse
	// those readers and the existing pinning path; leave non-git sources and
	// all raw fields in place rather than rebuilding the overrides.
	obj := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"template": template}}}
	sk := slices.DeleteFunc(skillsFromObject(obj), func(item Skill) bool { return item.Git == nil })
	pl := slices.DeleteFunc(pluginsFromObject(obj), func(item Plugin) bool { return item.Git == nil })
	pinnedSkills, pinnedPlugins, err := pinSources(ctx, s.pinner, sk, pl, true)
	if err != nil {
		return hasSkills, hasPlugins, err
	}
	pins := map[string][]string{}
	for _, item := range pinnedSkills {
		pins[skillsValuesKey] = append(pins[skillsValuesKey], item.Git.Commit)
	}
	for _, item := range pinnedPlugins {
		pins[pluginsValuesKey] = append(pins[pluginsValuesKey], item.Git.Commit)
	}
	for _, kind := range []string{skillsValuesKey, pluginsValuesKey} {
		list, _ := template[kind].([]any)
		index := 0
		for _, entry := range list {
			item, _ := entry.(map[string]any)
			source, _ := item["source"].(map[string]any)
			if git, ok := source["git"].(map[string]any); ok {
				git["commit"] = pins[kind][index]
				index++
			}
		}
	}
	return hasSkills, hasPlugins, nil
}

func (s *Service) requireSharedCredential(ctx context.Context, st *site, values map[string]any, dryRun bool) error {
	if dryRun || !st.compose.SharedSkillsHere || s.cfg.SharedSkillsSecret == nil {
		return nil
	}
	extra, _ := values["extraAgentSpec"].(map[string]any)
	for _, kind := range []string{skillsValuesKey, pluginsValuesKey} {
		for _, entry := range effectiveArtifactSources(values, extra, kind) {
			item, _ := entry.(map[string]any)
			name, _, _ := unstructured.NestedString(item, "source", "git", "credentialRef", "name")
			if name == st.compose.SharedSkillsSecretName {
				return s.cfg.SharedSkillsSecret.EnsureReady(ctx, st.ns())
			}
		}
	}
	return nil
}
