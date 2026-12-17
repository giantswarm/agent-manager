package agents

import (
	"context"
	"fmt"
	"slices"

	"github.com/giantswarm/gitops-commit/forge"
)

// TestMergeReader answers, reading only, the merge GitHub computes for an
// open pull request (its test merge commit, refs/pull/N/merge): what a write
// in mode commit needs to check the tree its commit goes on before it brings
// the head of the open pull request up to date with the base.
type TestMergeReader interface {
	TestMerge(ctx context.Context, repo forge.Repository, number int) (TestMerge, error)
}

// TestMerge is GitHub's merge of an open pull request's head into its base.
// Mergeable is nil while GitHub has not computed it yet; SHA is the merge
// commit, a merge of the repository's whole trees with Git's semantics, and
// Parents its parents (the base's commit, then the head's).
type TestMerge struct {
	Mergeable *bool
	SHA       string
	Parents   []string
}

func (c *agentCommit) prospectiveMerge(ctx context.Context, reader TestMergeReader, pr forge.PullRequest) (*prospectiveAgentMerge, error) {
	repo := c.loc.Repository
	head, err := c.remote.Head(ctx, repo, pr.Head)
	if err != nil {
		return nil, commitError(c.gh, err)
	}
	base, err := c.remote.Head(ctx, repo, c.loc.Branch)
	if err != nil {
		return nil, commitError(c.gh, err)
	}
	sha, err := c.testMerge(ctx, reader, pr, head, base)
	if err != nil {
		return nil, err
	}
	return &prospectiveAgentMerge{pr: pr, head: head, base: base, sha: sha}, nil
}

// testMerge is the commit holding the merge of the open pull request pr into
// the base at the commits head and base, as GitHub computed it: a conflict
// anywhere in the repository is refused, as the merge the write makes would
// fail, and a merge GitHub has not computed for the current commits yet is
// refused to be called again. Nothing is written.
func (c *agentCommit) testMerge(ctx context.Context, reader TestMergeReader, pr forge.PullRequest, head, base string) (string, error) {
	merge, err := reader.TestMerge(ctx, c.loc.Repository, pr.Number)
	if err != nil {
		return "", commitError(c.gh, err)
	}
	switch {
	case merge.Mergeable != nil && !*merge.Mergeable:
		return "", fmt.Errorf("%w: the open pull request %s of this agent cannot be merged with %s without a conflict; nothing was written: bring the pull request up to date with %s, or close it, and call again", ErrConflict, pr.URL, c.loc.Branch, c.loc.Branch)
	case merge.Mergeable == nil || merge.SHA == "" || !slices.Equal(merge.Parents, []string{base, head}):
		return "", fmt.Errorf("%w: GitHub has not computed the merge of the open pull request %s of this agent with the current %s yet, which the checks need; nothing was written: call again shortly", ErrConflict, pr.URL, c.loc.Branch)
	}
	return merge.SHA, nil
}
