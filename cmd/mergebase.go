package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/giantswarm/gitops-commit/forge"

	"github.com/giantswarm/agent-manager/internal/agents"
)

// mergeBaseRemote is a GitHub remote that also answers the merge base of two
// commits (agents.MergeBaseReader) with GitHub's compare API, as the caller:
// a read, which lets a commit-mode write check the merge it would make
// before it makes it.
type mergeBaseRemote struct {
	agents.GitHubRemote
	apiURL string
	token  string
	client *http.Client
}

func withMergeBase(remote agents.GitHubRemote, apiURL, token string) mergeBaseRemote {
	return mergeBaseRemote{GitHubRemote: remote, apiURL: strings.TrimRight(apiURL, "/"), token: token, client: &http.Client{Timeout: 30 * time.Second}}
}

// MergeBase implements agents.MergeBaseReader: base and head are commit SHAs
// or branch names.
func (r mergeBaseRemote) MergeBase(ctx context.Context, repo forge.Repository, base, head string) (string, error) {
	owner, name, ok := strings.Cut(repo.String(), "/")
	if !ok {
		return "", fmt.Errorf("repository %q is not owner/name", repo.String())
	}
	u := fmt.Sprintf("%s/repos/%s/%s/compare/%s...%s", r.apiURL, url.PathEscape(owner), url.PathEscape(name), url.PathEscape(base), url.PathEscape(head))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+r.token)
	resp, err := r.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("compare %s...%s in %s: %w", base, head, repo, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return "", &forge.AuthError{Op: "compare", Status: resp.StatusCode}
		}
		return "", fmt.Errorf("compare %s...%s in %s: GitHub answered %s", base, head, repo, resp.Status)
	}
	var body struct {
		MergeBaseCommit struct {
			SHA string `json:"sha"`
		} `json:"merge_base_commit"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&body); err != nil {
		return "", fmt.Errorf("compare %s...%s in %s: %w", base, head, repo, err)
	}
	return body.MergeBaseCommit.SHA, nil
}
