package skills

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const runtimeCommit = "3333333333333333333333333333333333333333"

// The runtime App's own token asks for the commit and the path; a repository
// it cannot read is refused without GitHub's answer.
func TestRuntimeAccessChecksTheAppAtThePinAndPath(t *testing.T) {
	var auth []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = append(auth, r.Header.Get("Authorization"))
		switch {
		case r.URL.Path == "/repos/example/readable/commits/"+runtimeCommit:
			_, _ = w.Write([]byte(`{}`))
		case r.URL.Path == "/repos/example/readable/contents/runbooks" && r.URL.Query().Get("ref") == runtimeCommit:
			_, _ = w.Write([]byte(`[{"type":"file","name":"SKILL.md"}]`))
		case r.URL.Path == "/repos/example/readable/contents/README.md":
			_, _ = w.Write([]byte(`{"type":"file","name":"README.md"}`))
		case strings.HasPrefix(r.URL.Path, "/repos/example/limited/"):
			w.Header().Set("X-RateLimit-Remaining", "0")
			http.Error(w, "API rate limit exceeded", http.StatusForbidden)
		case strings.HasPrefix(r.URL.Path, "/repos/example/secondary/"):
			w.Header().Set("X-RateLimit-Remaining", "4000")
			http.Error(w, `{"message":"You have exceeded a secondary rate limit. Please wait a few minutes before you try again."}`, http.StatusForbidden)
		case strings.HasPrefix(r.URL.Path, "/repos/example/denied/"):
			w.Header().Set("X-RateLimit-Remaining", "4000")
			http.Error(w, `{"message":"Resource not accessible by integration"}`, http.StatusForbidden)
		case strings.HasPrefix(r.URL.Path, "/repos/example/broken/"):
			http.Error(w, "upstream secret detail", http.StatusBadGateway)
		default:
			http.Error(w, `{"message":"Not Found: hidden-detail"}`, http.StatusNotFound)
		}
	}))
	defer srv.Close()
	access := NewRuntimeAccess(srv.URL, StaticToken("app-installation-token"), srv.Client())
	ctx := t.Context()

	require.NoError(t, access.RequireRuntimeReadable(ctx, "https://github.com/example/readable", runtimeCommit, "runbooks"))
	assert.Equal(t, []string{"Bearer app-installation-token", "Bearer app-installation-token"}, auth, "the App's token, never a caller's")

	for name, c := range map[string]struct{ repo, commit, path string }{
		"repository": {"https://github.com/example/hidden", runtimeCommit, ""},
		"path":       {"https://github.com/example/readable", runtimeCommit, "missing"},
		"file":       {"https://github.com/example/readable", runtimeCommit, "README.md"},
		"commit":     {"https://github.com/example/readable", strings.Repeat("4", 40), ""},
		"no pin":     {"https://github.com/example/readable", "main", ""},
	} {
		t.Run(name, func(t *testing.T) {
			err := access.RequireRuntimeReadable(ctx, c.repo, c.commit, c.path)
			require.ErrorIs(t, err, ErrRuntimeInaccessible)
			assert.NotContains(t, err.Error(), "hidden-detail")
		})
	}
	err := access.RequireRuntimeReadable(ctx, "https://github.com/example/broken", runtimeCommit, "")
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrRuntimeInaccessible)
	assert.NotContains(t, err.Error(), "upstream secret detail")

	err = access.RequireRuntimeReadable(ctx, "https://github.com/example/limited", runtimeCommit, "")
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrRuntimeInaccessible, "a rate-limited 403 is unavailable, not inaccessible")

	err = access.RequireRuntimeReadable(ctx, "https://github.com/example/secondary", runtimeCommit, "")
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrRuntimeInaccessible, "a headerless secondary rate limit is unavailable too")
	assert.NotContains(t, err.Error(), "secondary rate limit", "GitHub's answer is not disclosed")

	err = access.RequireRuntimeReadable(ctx, "https://github.com/example/denied", runtimeCommit, "")
	require.ErrorIs(t, err, ErrRuntimeInaccessible, "a genuine access denial stays inaccessible")
}
