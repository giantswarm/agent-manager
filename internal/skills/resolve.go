package skills

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/giantswarm/agent-manager/internal/oci"
)

// Immutable skill sources as the api.kagent.dev/v1alpha3 template requires
// them: a full git commit id, an OCI reference by digest.
var (
	// CommitPattern is a full commit id (40 or 64 hex characters).
	CommitPattern = regexp.MustCompile(`^([0-9a-fA-F]{40}|[0-9a-fA-F]{64})$`)
	// DigestRefPattern is <repository>@sha256:<digest>.
	DigestRefPattern = regexp.MustCompile(`^[^\s@]+@sha256:[0-9a-f]{64}$`)
)

// ErrUnresolvable marks a reference that could not be resolved to a pin; the
// message names the repository or image and the reason.
var ErrUnresolvable = errors.New("unresolvable skill reference")

// Resolver pins skill references: a git branch or tag to its head commit, a
// repository to its default branch, an OCI tag to its digest. It is the
// composer's path to immutable sources and the migration's.
type Resolver struct {
	gh       *github
	registry *oci.Registry

	mu     sync.Mutex
	access map[string]accessEntry
}

// ErrNotReadable marks a private skill repository the person asking cannot
// read: no agent of theirs may reference it.
var ErrNotReadable = errors.New("skill repository not readable")

// ErrNotFound marks a GitHub 404: a missing repository or ref, or, without a
// token, a private one. Other lookup failures (rate limits, outages) do not
// carry it.
var ErrNotFound = errors.New("not found on GitHub")

// NewResolver builds a resolver for the GitHub API at apiURL (tokens nil for
// anonymous) and the OCI registries skill references name. client is the
// GitHub API's only. registry may be nil: then a public registry client that
// dials public addresses only (oci.NewPublicRegistry(nil)), whatever client
// is, since a user names the registry.
func NewResolver(apiURL string, tokens TokenSource, client *http.Client, registry *oci.Registry) *Resolver {
	if registry == nil {
		registry = oci.NewPublicRegistry(nil)
	}
	return &Resolver{gh: newGitHub(apiURL, tokens, client), registry: registry, access: map[string]accessEntry{}}
}

// accessTTL is how long a person's answer for a repository is reused.
const accessTTL = 5 * time.Minute

type accessEntry struct {
	err   error
	until time.Time
}

// RequireReadable refuses a private repoURL: the in-process pinner has no
// verified GitHub identity of the caller to check read access with, so it
// serves public repositories only; skill-manager checks a private one with
// the caller's own grant.
func (r *Resolver) RequireReadable(ctx context.Context, repoURL string) error {
	owner, repo, err := parseRepoURL(repoURL)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUnresolvable, err)
	}
	key := strings.ToLower(owner + "/" + repo)
	r.mu.Lock()
	e, ok := r.access[key]
	r.mu.Unlock()
	if ok && time.Now().Before(e.until) {
		return e.err
	}
	return r.ask(ctx, repoURL, owner, repo)
}

// RequireReadableFresh is RequireReadable asking GitHub every time: a
// cached verdict is never reused, and the answer replaces it. The private
// source preflight asks it so, since a repository public when cached may be
// private by now.
func (r *Resolver) RequireReadableFresh(ctx context.Context, repoURL string) error {
	owner, repo, err := parseRepoURL(repoURL)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUnresolvable, err)
	}
	return r.ask(ctx, repoURL, owner, repo)
}

// ask asks GitHub and caches a readable or not-readable verdict.
func (r *Resolver) ask(ctx context.Context, repoURL, owner, repo string) error {
	key := strings.ToLower(owner + "/" + repo)
	err := r.readable(ctx, repoURL, owner, repo)
	if err != nil && !errors.Is(err, ErrNotReadable) {
		return err // a failed lookup, a missing repository included, is not cached
	}
	r.mu.Lock()
	r.access[key] = accessEntry{err: err, until: time.Now().Add(accessTTL)}
	r.mu.Unlock()
	return err
}

// RequirePublic asks GitHub, every time and without a cache, whether
// repoURL is public: nil for a public repository, ErrNotReadable for a
// private one, ErrNotFound for one the token cannot see. A write's decision
// to exempt a source from the private checks, or to require them, thus
// follows a visibility change at once in either direction. Asked with the
// runtime App's token it spends the App's rate limit, not the anonymous one.
func (r *Resolver) RequirePublic(ctx context.Context, repoURL string) error {
	owner, repo, err := parseRepoURL(repoURL)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUnresolvable, err)
	}
	return r.readable(ctx, repoURL, owner, repo)
}

// PublicChecker is a Resolver whose RequireReadable is RequirePublic: the
// check of whether a source may skip the private checks.
type PublicChecker struct{ *Resolver }

// RequireReadable is RequirePublic.
func (p PublicChecker) RequireReadable(ctx context.Context, repoURL string) error {
	return p.RequirePublic(ctx, repoURL)
}

// RequirePublicSource checks the pin and path without credentials. A
// repository whose visibility changed after RequirePublic cannot pass using
// the credentials that were used to read its metadata.
func (p PublicChecker) RequirePublicSource(ctx context.Context, repoURL, commit, path string) error {
	anonymous := *p.gh
	anonymous.tokens = StaticToken("")
	return checkPinnedSource(ctx, &anonymous, repoURL, commit, path)
}

func (r *Resolver) readable(ctx context.Context, repoURL, owner, repo string) error {
	meta, err := r.gh.repository(ctx, owner, repo)
	if err != nil {
		return r.unresolvable(ctx, repoURL, "the visibility", err)
	}
	if meta.Private {
		return fmt.Errorf("%w: %s is private, and only skill-manager checks who may read a private repository; pin it through skill-manager (--skill-manager-url)", ErrNotReadable, repoURL)
	}
	return nil
}

// GitHead resolves ref (a branch, tag or commit; empty for the default
// branch) of repoURL to the commit it points at. A ref that is already a full
// commit id is returned as it is without a lookup. A repository that cannot be
// read — private without a token, or missing — is ErrUnresolvable naming it.
func (r *Resolver) GitHead(ctx context.Context, repoURL, ref string) (string, error) {
	if CommitPattern.MatchString(ref) {
		return ref, nil
	}
	owner, repo, err := parseRepoURL(repoURL)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrUnresolvable, err)
	}
	if ref == "" {
		if ref, err = r.gh.defaultBranch(ctx, owner, repo); err != nil {
			return "", r.unresolvable(ctx, repoURL, "its default branch", err)
		}
	}
	sha, err := r.gh.headCommit(ctx, owner, repo, ref)
	if err != nil {
		return "", r.unresolvable(ctx, repoURL, "ref "+ref, err)
	}
	return sha, nil
}

// ClaudeFormatPlugin reports whether the plugin at path of repoURL at commit
// is Claude-format: a .claude-plugin/plugin.json manifest and no root
// plugin.json, the rule kagent's plugin materializer applies. A plugin with
// neither manifest is not Claude-format.
func (r *Resolver) ClaudeFormatPlugin(ctx context.Context, repoURL, commit, path string) (bool, error) {
	owner, repo, err := parseRepoURL(repoURL)
	if err != nil {
		return false, fmt.Errorf("%w: %v", ErrUnresolvable, err)
	}
	for _, manifest := range []string{"plugin.json", ".claude-plugin/plugin.json"} {
		_, err := r.gh.raw(ctx, owner, repo, joinPluginPath(path, manifest), commit)
		var api *apiError
		switch {
		case err == nil:
			return manifest != "plugin.json", nil
		case errors.As(err, &api) && api.status == http.StatusNotFound:
			continue
		default:
			return false, r.unresolvable(ctx, repoURL, "the plugin manifest at "+commit, err)
		}
	}
	return false, nil
}

func joinPluginPath(dir, file string) string {
	dir = strings.Trim(dir, "/")
	if dir == "" {
		return file
	}
	return dir + "/" + file
}

// unresolvable explains a failed GitHub lookup: a 404 is a private or missing
// repository, which without a token cannot be told apart.
func (r *Resolver) unresolvable(ctx context.Context, repoURL, what string, err error) error {
	var api *apiError
	if errors.As(err, &api) && api.status == http.StatusNotFound {
		if token, _ := r.gh.tokens.Token(ctx); token == "" {
			return fmt.Errorf("%w: %w: %s of %s could not be resolved: GitHub answered 404 without a token — the repository is private or does not exist; a private skill repository needs the skills GitHub App installed on it (or a GITHUB_TOKEN that can read it)", ErrUnresolvable, ErrNotFound, what, repoURL)
		}
		return fmt.Errorf("%w: %w: %s of %s could not be resolved: GitHub answered 404 — the repository does not exist, the ref is unknown, or the skills GitHub App is not installed on it", ErrUnresolvable, ErrNotFound, what, repoURL)
	}
	return fmt.Errorf("%w: %s of %s could not be resolved: %v", ErrUnresolvable, what, repoURL, err)
}

// OCIDigest pins an OCI reference: one already carrying a digest is returned
// in its pinned form; a tagged one (no tag: latest) is resolved against the
// registry.
func (r *Resolver) OCIDigest(ctx context.Context, ref string) (string, error) {
	img, err := oci.ParseImageReference(ref)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrUnresolvable, err)
	}
	if img.Digest != "" {
		return img.Pinned(), nil
	}
	tag := img.Tag
	if tag == "" {
		tag = "latest"
	}
	digest, err := r.registry.ManifestDigest(ctx, img.Reference, tag)
	if err != nil {
		return "", fmt.Errorf("%w: OCI skill %s could not be resolved to a digest: %v", ErrUnresolvable, ref, err)
	}
	img.Digest = digest
	return img.Pinned(), nil
}
