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

// testMergeRemote is a GitHub remote that also answers the merge GitHub
// computes for an open pull request (agents.TestMergeReader), as the caller:
// reads, which let a commit-mode write check the merge it would make before
// it makes it.
type testMergeRemote struct {
	agents.GitHubRemote
	apiURL string
	token  string
	client *http.Client
}

func withTestMerge(remote agents.GitHubRemote, apiURL, token string) testMergeRemote {
	return testMergeRemote{GitHubRemote: remote, apiURL: strings.TrimRight(apiURL, "/"), token: token, client: &http.Client{Timeout: 30 * time.Second}}
}

// TestMerge implements agents.TestMergeReader: the pull request's mergeable
// state and test merge commit, and that commit's parents.
func (r testMergeRemote) TestMerge(ctx context.Context, repo forge.Repository, number int) (agents.TestMerge, error) {
	owner, name, ok := strings.Cut(repo.String(), "/")
	if !ok {
		return agents.TestMerge{}, fmt.Errorf("repository %q is not owner/name", repo.String())
	}
	base := fmt.Sprintf("%s/repos/%s/%s", r.apiURL, url.PathEscape(owner), url.PathEscape(name))
	var pr struct {
		Mergeable      *bool  `json:"mergeable"`
		MergeCommitSHA string `json:"merge_commit_sha"`
	}
	if err := r.get(ctx, fmt.Sprintf("%s/pulls/%d", base, number), "pull request", &pr); err != nil {
		return agents.TestMerge{}, err
	}
	out := agents.TestMerge{Mergeable: pr.Mergeable, SHA: pr.MergeCommitSHA}
	if pr.Mergeable == nil || !*pr.Mergeable || pr.MergeCommitSHA == "" {
		return out, nil
	}
	var commit struct {
		Parents []struct {
			SHA string `json:"sha"`
		} `json:"parents"`
	}
	if err := r.get(ctx, fmt.Sprintf("%s/commits/%s", base, url.PathEscape(pr.MergeCommitSHA)), "merge commit", &commit); err != nil {
		return agents.TestMerge{}, err
	}
	for _, p := range commit.Parents {
		out.Parents = append(out.Parents, p.SHA)
	}
	return out, nil
}

func (r testMergeRemote) get(ctx context.Context, u, what string, into any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+r.token)
	resp, err := r.client.Do(req)
	if err != nil {
		return fmt.Errorf("read the %s: %w", what, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return &forge.AuthError{Op: "read " + what, Status: resp.StatusCode}
		}
		return fmt.Errorf("read the %s: GitHub answered %s", what, resp.Status)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(into); err != nil {
		return fmt.Errorf("read the %s: %w", what, err)
	}
	return nil
}
