package skills

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestScopedAppMintsRepositoryLimitedReadTokensAndRevokes(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	pemKey := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	var bodies []map[string]any
	var revoked []string
	minted := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/app/installations/42/access_tokens":
			var body map[string]any
			if r.ContentLength != 0 {
				require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
				assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
			}
			bodies = append(bodies, body)
			minted++
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"token": fmt.Sprintf("ghs_%d", minted), "expires_at": time.Now().Add(time.Hour)})
		case r.Method == http.MethodDelete && r.URL.Path == "/installation/token":
			revoked = append(revoked, r.Header.Get("Authorization"))
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	}))
	defer ts.Close()

	app, err := NewApp(ts.URL, "1234", "42", pemKey, nil)
	require.NoError(t, err)
	_, err = app.Scoped(nil)
	require.Error(t, err, "a scoped token needs a repository")

	scoped, err := app.Scoped([]string{"claude-code", "agent-skills-internal"})
	require.NoError(t, err)
	ctx := context.Background()
	tok, _, err := scoped.TokenValidFor(ctx, time.Minute)
	require.NoError(t, err)
	assert.Equal(t, "ghs_1", tok)
	again, _, err := scoped.TokenValidFor(ctx, time.Minute)
	require.NoError(t, err)
	assert.Equal(t, tok, again, "the scoped token is cached")
	require.Len(t, bodies, 1)
	assert.Equal(t, []any{"agent-skills-internal", "claude-code"}, bodies[0]["repositories"])
	assert.Equal(t, map[string]any{"contents": "read"}, bodies[0]["permissions"])

	// The App's own token is apart: the whole installation, no body.
	whole, err := app.Token(ctx)
	require.NoError(t, err)
	assert.Equal(t, "ghs_2", whole)
	require.Len(t, bodies, 2)
	assert.Nil(t, bodies[1])

	require.NoError(t, scoped.Revoke(ctx, tok))
	assert.Equal(t, []string{"Bearer ghs_1"}, revoked)
	next, _, err := scoped.TokenValidFor(ctx, time.Minute)
	require.NoError(t, err)
	assert.Equal(t, "ghs_3", next, "a revoked token is not handed out again")
}

func TestScopedAppRejectsInvalidOrOversizedScopesBeforeHTTP(t *testing.T) {
	app := &App{}
	many := make([]string, 501)
	for i := range many {
		many[i] = fmt.Sprintf("repo-%d", i)
	}
	for _, repos := range [][]string{nil, {""}, {"owner/repo"}, {"."}, {".."}, {"repo?query"}, {"repo#fragment"}, many} {
		_, err := app.Scoped(repos)
		require.Error(t, err)
	}
	scoped, err := app.Scoped([]string{"Repo", "repo", "other"})
	require.NoError(t, err)
	assert.Equal(t, []string{"other", "repo"}, scoped.Repositories())
}
