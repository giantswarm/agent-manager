package agents

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/giantswarm/gitops-commit/forge"
)

// MergeBaseReader finds the merge base of two commits of a repository, as
// GitHub's compare API answers it, reading only: what a write in mode commit
// needs to check the tree its commit goes on before it brings the head of an
// open pull request up to date with the base. "" when the commits share no
// history.
type MergeBaseReader interface {
	MergeBase(ctx context.Context, repo forge.Repository, base, head string) (string, error)
}

// mergedRev is the revision a mergedTree reads as the merge of head and base.
// It is no commit SHA or branch name of any repository.
const mergedRev = "agent-manager:prospective-merge"

// errMergeConflict marks a file that the open pull request and the base both
// changed since their merge base, differently.
var errMergeConflict = errors.New("changed on both sides")

// mergedTree is remote reading mergedRev as the tree that bringing head up to
// date with base would leave, a file at a time: a three-way merge on whole
// files against their merge base. A file both sides changed differently is
// errMergeConflict. Every other revision reads as remote does.
type mergedTree struct {
	GitHubRemote
	mergeBase, head, base string

	mu    sync.Mutex
	files map[string]mergedFile
}

type mergedFile struct {
	content []byte
	ok      bool
	err     error
}

func newMergedTree(remote GitHubRemote, mergeBase, head, base string) *mergedTree {
	return &mergedTree{GitHubRemote: remote, mergeBase: mergeBase, head: head, base: base, files: map[string]mergedFile{}}
}

// ReadFile implements forge.Reader.
func (m *mergedTree) ReadFile(ctx context.Context, repo forge.Repository, ref, path string) ([]byte, error) {
	if ref != mergedRev {
		return m.GitHubRemote.ReadFile(ctx, repo, ref, path)
	}
	f := m.merged(ctx, repo, path)
	switch {
	case f.err != nil:
		return nil, f.err
	case !f.ok:
		return nil, fmt.Errorf("%w: %s in the merge", forge.ErrFileNotFound, path)
	}
	return f.content, nil
}

// ListFiles implements forge.Lister: the files of dir that the merge keeps.
func (m *mergedTree) ListFiles(ctx context.Context, repo forge.Repository, ref, dir string) ([]string, error) {
	if ref != mergedRev {
		return m.GitHubRemote.ListFiles(ctx, repo, ref, dir)
	}
	var all []string
	for _, rev := range []string{m.mergeBase, m.head, m.base} {
		if rev == "" {
			continue
		}
		paths, err := m.GitHubRemote.ListFiles(ctx, repo, rev, dir)
		if err != nil {
			return nil, err
		}
		all = append(all, paths...)
	}
	slices.Sort(all)
	var out []string
	for _, p := range slices.Compact(all) {
		f := m.merged(ctx, repo, p)
		if f.err != nil {
			return nil, f.err
		}
		if f.ok {
			out = append(out, p)
		}
	}
	return out, nil
}

func (m *mergedTree) merged(ctx context.Context, repo forge.Repository, path string) mergedFile {
	m.mu.Lock()
	f, done := m.files[path]
	m.mu.Unlock()
	if done {
		return f
	}
	f = m.merge(ctx, repo, path)
	m.mu.Lock()
	m.files[path] = f
	m.mu.Unlock()
	return f
}

func (m *mergedTree) merge(ctx context.Context, repo forge.Repository, path string) mergedFile {
	read := func(rev string) mergedFile {
		if rev == "" {
			return mergedFile{}
		}
		content, err := m.GitHubRemote.ReadFile(ctx, repo, rev, path)
		switch {
		case errors.Is(err, forge.ErrFileNotFound):
			return mergedFile{}
		case err != nil:
			return mergedFile{err: err}
		}
		return mergedFile{content: content, ok: true}
	}
	head, base, origin := read(m.head), read(m.base), read(m.mergeBase)
	for _, f := range []mergedFile{head, base, origin} {
		if f.err != nil {
			return f
		}
	}
	same := func(a, b mergedFile) bool { return a.ok == b.ok && string(a.content) == string(b.content) }
	switch {
	case same(head, base), same(base, origin):
		return head
	case same(head, origin):
		return base
	}
	return mergedFile{err: fmt.Errorf("%w: %s", errMergeConflict, path)}
}
