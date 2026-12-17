package skills

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// ErrRuntimeInaccessible marks a source the runtime installation App cannot
// read at its pin. It carries no GitHub answer: nothing about a repository the
// App cannot read is disclosed.
var ErrRuntimeInaccessible = errors.New("the runtime GitHub App cannot read this source")

// RuntimeAccess checks a source with the runtime installation App's own
// token, never a caller's: the App must read the repository's contents at the
// pinned commit and path.
type RuntimeAccess struct {
	gh *github
}

// NewRuntimeAccess checks through the GitHub API at apiURL with tokens, the
// runtime installation App's whole-installation token.
func NewRuntimeAccess(apiURL string, tokens TokenSource, client *http.Client) *RuntimeAccess {
	return &RuntimeAccess{gh: newGitHub(apiURL, tokens, client)}
}

// RequireRuntimeReadable refuses repoURL unless the App reads commit and,
// when set, path at it (contents: read). A 403 or 404 is
// ErrRuntimeInaccessible; any other failure is returned without GitHub's body.
func (r *RuntimeAccess) RequireRuntimeReadable(ctx context.Context, repoURL, commit, path string) error {
	err := checkPinnedSource(ctx, r.gh, repoURL, commit, path)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ErrNotFound):
		return ErrRuntimeInaccessible
	default:
		return errors.New("the runtime GitHub App's source check failed")
	}
}

func checkPinnedSource(ctx context.Context, gh *github, repoURL, commit, path string) error {
	owner, repo, err := parseRepoURL(repoURL)
	if err != nil || !CommitPattern.MatchString(commit) {
		return ErrNotFound
	}
	targets := []string{fmt.Sprintf("%s/repos/%s/%s/commits/%s", gh.apiURL, owner, repo, commit)}
	if p := strings.Trim(path, "/"); p != "" {
		segments := strings.Split(p, "/")
		for i, s := range segments {
			segments[i] = url.PathEscape(s)
		}
		targets = append(targets, fmt.Sprintf("%s/repos/%s/%s/contents/%s?ref=%s", gh.apiURL, owner, repo, strings.Join(segments, "/"), commit))
	}
	for _, target := range targets {
		if _, err := gh.get(ctx, target, "application/vnd.github+json"); err != nil {
			var api *apiError
			if errors.As(err, &api) && !api.rateLimited && (api.status == http.StatusNotFound || api.status == http.StatusForbidden) {
				return ErrNotFound
			}
			return err
		}
	}
	return nil
}
