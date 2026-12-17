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

// The merge base is GitHub's compare answer, asked as the caller with a read.
func TestMergeBaseAsksGitHubsCompare(t *testing.T) {
	var path, auth, method string
	status := http.StatusOK
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, auth, method = r.URL.EscapedPath(), r.Header.Get("Authorization"), r.Method
		if status != http.StatusOK {
			w.WriteHeader(status)
			return
		}
		_, _ = w.Write([]byte(`{"merge_base_commit":{"sha":"abc123"},"files":[]}`))
	}))
	defer ts.Close()
	var remote agents.GitHubRemote = withMergeBase(nil, ts.URL+"/", "user-token")
	reader, ok := remote.(agents.MergeBaseReader)
	require.True(t, ok)
	repo := forge.Repository{Owner: "giantswarm", Name: "fleet"}
	got, err := reader.MergeBase(t.Context(), repo, "base-sha", "head-sha")
	require.NoError(t, err)
	assert.Equal(t, "abc123", got)
	assert.Equal(t, "/repos/giantswarm/fleet/compare/base-sha...head-sha", path)
	assert.Equal(t, "Bearer user-token", auth)
	assert.Equal(t, http.MethodGet, method)

	status = http.StatusForbidden
	_, err = reader.MergeBase(t.Context(), repo, "base-sha", "head-sha")
	require.ErrorIs(t, err, forge.ErrAuth)
	status = http.StatusNotFound
	_, err = reader.MergeBase(t.Context(), repo, "base-sha", "head-sha")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "user-token")
}
