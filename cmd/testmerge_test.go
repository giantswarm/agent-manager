package cmd

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/giantswarm/gitops-commit/forge"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/agent-manager/internal/agents"
)

// The prospective merge is GitHub's test merge of the pull request, asked as
// the caller with reads only: its mergeable state, its merge commit and that
// commit's parents.
func TestTestMergeAsksGitHubsPullRequestMerge(t *testing.T) {
	var paths, auths, methods []string
	status := http.StatusOK
	pull := `{"mergeable":true,"merge_commit_sha":"merge-sha"}`
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths, auths, methods = append(paths, r.URL.EscapedPath()), append(auths, r.Header.Get("Authorization")), append(methods, r.Method)
		if status != http.StatusOK {
			w.WriteHeader(status)
			return
		}
		switch r.URL.EscapedPath() {
		case "/repos/giantswarm/fleet/pulls/7":
			_, _ = w.Write([]byte(pull))
		case "/repos/giantswarm/fleet/commits/merge-sha":
			_, _ = w.Write([]byte(`{"sha":"merge-sha","parents":[{"sha":"base-sha"},{"sha":"head-sha"}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ts.Close()
	var remote agents.GitHubRemote = withTestMerge(nil, ts.URL+"/", "user-token")
	reader, ok := remote.(agents.TestMergeReader)
	require.True(t, ok)
	repo := forge.Repository{Owner: "giantswarm", Name: "fleet"}

	got, err := reader.TestMerge(t.Context(), repo, 7)
	require.NoError(t, err)
	require.NotNil(t, got.Mergeable)
	assert.True(t, *got.Mergeable)
	assert.Equal(t, "merge-sha", got.SHA)
	assert.Equal(t, []string{"base-sha", "head-sha"}, got.Parents)
	assert.Equal(t, []string{"/repos/giantswarm/fleet/pulls/7", "/repos/giantswarm/fleet/commits/merge-sha"}, paths)
	assert.Equal(t, []string{"Bearer user-token", "Bearer user-token"}, auths)
	assert.Equal(t, []string{http.MethodGet, http.MethodGet}, methods, "reads only")

	// A conflict, and a merge GitHub has not computed yet, read no commit.
	for _, body := range []string{`{"mergeable":false,"merge_commit_sha":"merge-sha"}`, `{"mergeable":null,"merge_commit_sha":null}`} {
		paths, pull = nil, body
		got, err = reader.TestMerge(t.Context(), repo, 7)
		require.NoError(t, err)
		assert.Empty(t, got.Parents)
		assert.Len(t, paths, 1)
	}

	status = http.StatusForbidden
	_, err = reader.TestMerge(t.Context(), repo, 7)
	require.ErrorIs(t, err, forge.ErrAuth)
	status = http.StatusNotFound
	_, err = reader.TestMerge(t.Context(), repo, 7)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "user-token")
}
