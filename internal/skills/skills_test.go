package skills

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/agent-manager/internal/oci"
	"github.com/giantswarm/agent-manager/internal/oci/ocitest"
	"github.com/giantswarm/agent-manager/internal/tags/tagstest"
)

// The commits the fake's refs resolve to.
const (
	headCommit    = "0123456789abcdef0123456789abcdef01234567"
	featureCommit = "89abcdef0123456789abcdef0123456789abcdef"
	tagCommit     = "fedcba9876543210fedcba9876543210fedcba98"
)

func fakeGitHub(t *testing.T) (*httptest.Server, *int) {
	hits := 0
	var mu sync.Mutex
	count := func() { mu.Lock(); hits++; mu.Unlock() }
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/giantswarm/agent-skills", func(w http.ResponseWriter, r *http.Request) {
		count()
		assert.Equal(t, "Bearer secret", r.Header.Get("Authorization"))
		_ = json.NewEncoder(w).Encode(map[string]any{"default_branch": "main"})
	})
	mux.HandleFunc("/repos/giantswarm/agent-skills/commits/", func(w http.ResponseWriter, r *http.Request) {
		count()
		switch strings.TrimPrefix(r.URL.Path, "/repos/giantswarm/agent-skills/commits/") {
		case "main":
			_ = json.NewEncoder(w).Encode(map[string]any{"sha": headCommit})
		case "feature":
			_ = json.NewEncoder(w).Encode(map[string]any{"sha": featureCommit})
		case "v1.2.0":
			_ = json.NewEncoder(w).Encode(map[string]any{"sha": tagCommit})
		default:
			http.Error(w, `{"message":"No commit found for SHA: nope"}`, http.StatusUnprocessableEntity)
		}
	})
	mux.HandleFunc("/repos/giantswarm/agent-skills/git/trees/"+headCommit, func(w http.ResponseWriter, _ *http.Request) {
		count()
		_ = json.NewEncoder(w).Encode(map[string]any{"truncated": false, "tree": []map[string]any{
			{"path": "README.md", "type": "blob"},
			{"path": "agent-self-awareness/SKILL.md", "type": "blob"},
			{"path": "nested/runbooks/SKILL.md", "type": "blob"},
			{"path": "noname/SKILL.md", "type": "blob"},
			{"path": "agent-self-awareness", "type": "tree"},
		}})
	})
	mux.HandleFunc("/repos/giantswarm/agent-skills/git/trees/"+featureCommit, func(w http.ResponseWriter, _ *http.Request) {
		count()
		_ = json.NewEncoder(w).Encode(map[string]any{"truncated": false, "tree": []map[string]any{{"path": "README.md", "type": "blob"}}})
	})
	mux.HandleFunc("/repos/giantswarm/agent-skills/contents/", func(w http.ResponseWriter, r *http.Request) {
		count()
		assert.Equal(t, "application/vnd.github.raw+json", r.Header.Get("Accept"))
		assert.Equal(t, headCommit, r.URL.Query().Get("ref"), "files are read at the resolved commit, not the moving branch")
		switch strings.TrimPrefix(r.URL.Path, "/repos/giantswarm/agent-skills/contents/") {
		case "agent-self-awareness/SKILL.md":
			_, _ = w.Write([]byte("---\nname: self-awareness\ndescription: Knows what it is.\n---\n# body\n"))
		case "nested/runbooks/SKILL.md":
			_, _ = w.Write([]byte("---\nname: runbooks\ndescription: |\n  Operates things.\nmetadata:\n  author: sre\n  tags: \"Triage, kubernetes, bad_tag\"\n---\n"))
		case "noname/SKILL.md":
			_, _ = w.Write([]byte("# no frontmatter at all\n"))
		case "plugins/agent/plugin.json", "plugins/both/plugin.json", "plugins/both/.claude-plugin/plugin.json", "plugins/claude/.claude-plugin/plugin.json":
			_, _ = w.Write([]byte(`{"name":"p"}`))
		case "plugins/broken/plugin.json":
			http.Error(w, `{"message":"Server Error"}`, http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	})
	// A private repository looks like a missing one to an anonymous caller.
	mux.HandleFunc("/repos/giantswarm/private-skills", func(w http.ResponseWriter, r *http.Request) {
		count()
		if r.Header.Get("Authorization") == "" {
			http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"default_branch": "trunk", "private": true})
	})
	mux.HandleFunc("/repos/giantswarm/private-skills/commits/trunk", func(w http.ResponseWriter, _ *http.Request) {
		count()
		_ = json.NewEncoder(w).Encode(map[string]any{"sha": tagCommit})
	})
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return ts, &hits
}

func TestDiscoverMirrorsThePortalSemantics(t *testing.T) {
	ts, hits := fakeGitHub(t)
	d := New(Config{Repositories: []string{"https://github.com/giantswarm/agent-skills.git"}, APIURL: ts.URL, Tokens: StaticToken("secret"), CacheTTL: time.Minute, Tags: tagstest.Rule()}, nil)

	res, err := d.List(context.Background(), "", "", false)
	require.NoError(t, err)
	require.Len(t, res.Repositories, 1)
	repo := res.Repositories[0]
	assert.Equal(t, "https://github.com/giantswarm/agent-skills", repo.RepoURL, "the URL is canonicalized")
	assert.Equal(t, "main", repo.Ref)
	assert.Equal(t, headCommit, repo.Commit, "the branch is resolved to the commit an agent pins")
	assert.False(t, repo.Truncated)
	assert.Empty(t, repo.Error)
	assert.Equal(t, []Skill{
		{Name: "self-awareness", Description: "Knows what it is.", Path: "agent-self-awareness"},
		{Name: "runbooks", Description: "Operates things.", Path: "nested/runbooks", Tags: []string{"triage", "kubernetes"}},
		{Name: "noname", Description: "", Path: "noname"},
	}, repo.Skills, "sorted by path; the directory names a skill without frontmatter")

	encoded, err := json.Marshal(res)
	require.NoError(t, err)
	var shape map[string]any
	require.NoError(t, json.Unmarshal(encoded, &shape))
	assert.NotContains(t, shape, "skills", "each skill is listed once, under its repository")
	assert.Equal(t, 1, strings.Count(string(encoded), `"agent-self-awareness"`))

	before := *hits
	_, err = d.List(context.Background(), "", "", false)
	require.NoError(t, err)
	assert.Equal(t, before, *hits, "the second list is served from the cache")
	_, err = d.List(context.Background(), "", "", true)
	require.NoError(t, err)
	assert.Greater(t, *hits, before, "refresh bypasses the cache")

	// An explicit ref is read at that ref's head.
	res, err = d.List(context.Background(), "", "feature", false)
	require.NoError(t, err)
	assert.Equal(t, featureCommit, res.Repositories[0].Commit)
	assert.Equal(t, "feature", res.Repositories[0].Ref)
	assert.Empty(t, res.Repositories[0].Skills, "the feature branch carries no skill")
}

func TestListRejectsNonGitHubRepositoriesAndReportsUnreadableOnes(t *testing.T) {
	ts, _ := fakeGitHub(t)
	d := New(Config{APIURL: ts.URL, Tokens: StaticToken("secret")}, nil)
	_, err := d.List(context.Background(), "https://gitlab.com/x/y", "", false)
	assert.Error(t, err)

	res, err := d.List(context.Background(), "https://github.com/giantswarm/does-not-exist", "", false)
	require.NoError(t, err)
	require.Len(t, res.Repositories, 1)
	assert.NotEmpty(t, res.Repositories[0].Error)
	assert.Empty(t, res.Repositories[0].Skills)
}

func TestResolverPinsGitRefs(t *testing.T) {
	ts, _ := fakeGitHub(t)
	calls := 0
	ctx := context.Background()
	r := NewResolver(ts.URL, StaticToken("secret"), nil, nil)
	repo := "https://github.com/giantswarm/agent-skills"

	for ref, want := range map[string]string{"": headCommit, "main": headCommit, "feature": featureCommit, "v1.2.0": tagCommit, tagCommit: tagCommit} {
		got, err := r.GitHead(ctx, repo, ref)
		require.NoError(t, err, ref)
		assert.Equal(t, want, got, "ref %q", ref)
	}
	_, err := r.GitHead(ctx, repo, "nope")
	require.ErrorIs(t, err, ErrUnresolvable)
	assert.Contains(t, err.Error(), repo)
	_, err = r.GitHead(ctx, "https://gitlab.com/x/y", "main")
	assert.ErrorIs(t, err, ErrUnresolvable)

	// A private repository without a token: an error naming the repository
	// and the missing credential, never a crash; with a token it resolves.
	anonymous := NewResolver(ts.URL, nil, nil, nil)
	_, err = anonymous.GitHead(ctx, "https://github.com/giantswarm/private-skills", "")
	require.ErrorIs(t, err, ErrUnresolvable)
	assert.Contains(t, err.Error(), "https://github.com/giantswarm/private-skills")
	assert.Contains(t, err.Error(), "skills GitHub App")
	// The anonymous visibility check tells "private or missing" (a 404)
	// from a failed lookup.
	assert.ErrorIs(t, anonymous.RequireReadable(ctx, "https://github.com/giantswarm/private-skills"), ErrNotFound)
	// A missing repository is not cached: the in-process pinner sees one
	// created or made public at once, as before.
	notFound := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
	}))
	defer notFound.Close()
	uncached := NewResolver(notFound.URL, nil, nil, nil)
	for range 2 {
		assert.ErrorIs(t, uncached.RequireReadable(ctx, "https://github.com/giantswarm/private-skills"), ErrNotFound)
	}
	assert.Equal(t, 2, calls, "a not-found answer is asked again")
	got, err := r.GitHead(ctx, "https://github.com/giantswarm/private-skills", "")
	require.NoError(t, err)
	assert.Equal(t, tagCommit, got)
}

// The check that decides whether a source skips the private checks caches
// no verdict: a repository made private, or public again, is seen at once.
func TestPublicCheckerSeesARepositoryMadePrivate(t *testing.T) {
	private, calls := false, 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		if private {
			http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"private":false}`))
	}))
	defer ts.Close()
	checker := PublicChecker{Resolver: NewResolver(ts.URL, nil, nil, nil)}
	repo := "https://github.com/giantswarm/agent-skills"
	require.NoError(t, checker.RequireReadable(t.Context(), repo))
	private = true
	require.ErrorIs(t, checker.RequireReadable(t.Context(), repo), ErrNotFound, "no cached public verdict")
	// Made public again: seen at once too, never refused from a cache.
	private = false
	require.NoError(t, checker.RequireReadable(t.Context(), repo), "no cached private verdict")
	assert.Equal(t, 3, calls, "every write asks afresh")
}

// The in-process pinner's read check for the private source preflight never
// reuses a cached public verdict: a repository made private after the cached
// answer is refused at once, and the fresh answer replaces the cached one.
func TestResolverFreshReadSeesARepositoryMadePrivate(t *testing.T) {
	private := false
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if private {
			_, _ = w.Write([]byte(`{"private":true}`))
			return
		}
		_, _ = w.Write([]byte(`{"private":false}`))
	}))
	defer ts.Close()
	r := NewResolver(ts.URL, StaticToken("secret"), nil, nil)
	repo := "https://github.com/giantswarm/agent-skills"
	require.NoError(t, r.RequireReadable(t.Context(), repo), "public, and cached")
	private = true
	require.NoError(t, r.RequireReadable(t.Context(), repo), "the cached verdict")
	require.ErrorIs(t, r.RequireReadableFresh(t.Context(), repo), ErrNotReadable, "no cached public verdict")
	require.ErrorIs(t, r.RequireReadable(t.Context(), repo), ErrNotReadable, "the fresh answer replaced the cached one")
}

// A plugin is Claude-format by kagent's rule: a .claude-plugin/plugin.json
// manifest and no root plugin.json.
func TestResolverTellsClaudeFormatPlugins(t *testing.T) {
	ts, _ := fakeGitHub(t)
	r := NewResolver(ts.URL, StaticToken("secret"), nil, nil)
	repo := "https://github.com/giantswarm/agent-skills"
	for path, want := range map[string]bool{"plugins/agent": false, "plugins/both": false, "/plugins/claude/": true, "plugins/none": false} {
		got, err := r.ClaudeFormatPlugin(t.Context(), repo, headCommit, path)
		require.NoError(t, err, path)
		assert.Equal(t, want, got, path)
	}
	_, err := r.ClaudeFormatPlugin(t.Context(), repo, headCommit, "plugins/broken")
	require.ErrorIs(t, err, ErrUnresolvable)
	assert.Contains(t, err.Error(), repo)
	_, err = r.ClaudeFormatPlugin(t.Context(), "https://gitlab.com/x/y", headCommit, "")
	assert.ErrorIs(t, err, ErrUnresolvable)
}

func TestResolverPinsOCITags(t *testing.T) {
	f := ocitest.New(t, "giantswarm/skills/kubectl")
	f.Tags = []string{"1.4.0", "latest"}
	ctx := context.Background()
	r := NewResolver("", nil, nil, oci.NewRegistry(nil))
	insecure := func(ref string) string { return f.Host() + "/" + f.Repo + ref }

	// The fake speaks plain HTTP; ParseImageReference yields a secure
	// reference, so resolve through an insecure one the same way.
	pinned, err := r.resolveInsecure(ctx, insecure(":1.4.0"))
	require.NoError(t, err)
	assert.Equal(t, insecure("@"+ocitest.Digest("1.4.0")), pinned)
	pinned, err = r.resolveInsecure(ctx, insecure(""))
	require.NoError(t, err)
	assert.Equal(t, insecure("@"+ocitest.Digest("latest")), pinned, "no tag means latest")
	_, err = r.resolveInsecure(ctx, insecure(":missing"))
	require.ErrorIs(t, err, ErrUnresolvable)

	digest := "sha256:5b0bcabd1ed22e9fb1310cf6c2dec7cdef19f0ad69efa1f392e94a4333501270"
	pinned, err = r.OCIDigest(ctx, "ghcr.io/giantswarm/skills/kubectl:1.4.0@"+digest)
	require.NoError(t, err)
	assert.Equal(t, "ghcr.io/giantswarm/skills/kubectl@"+digest, pinned, "a digest needs no registry call")
	_, err = r.OCIDigest(ctx, "kubectl:1.4.0")
	assert.ErrorIs(t, err, ErrUnresolvable, "the registry host is required")
}

// The default resolver asks a registry a user names as a public one: never
// by IP address.
func TestResolverRefusesAnOCIRegistryByIPAddress(t *testing.T) {
	_, err := NewResolver("", nil, nil, nil).OCIDigest(t.Context(), "127.0.0.1:5000/skills/kubectl:1.4.0")
	require.ErrorIs(t, err, ErrUnresolvable)
	assert.ErrorContains(t, err, "is an IP address")
}

// The default resolver dials public addresses only, also when the caller
// passes its own HTTP client for GitHub: a registry name that resolves to
// loopback is refused before any connection.
func TestResolverDialsOCIRegistriesOnPublicAddressesWhateverTheClient(t *testing.T) {
	var mu sync.Mutex
	conns := 0
	srv := httptest.NewUnstartedServer(http.NotFoundHandler())
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			mu.Lock()
			conns++
			mu.Unlock()
		}
	}
	srv.Start()
	t.Cleanup(srv.Close)
	_, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	require.NoError(t, err)
	host := net.JoinHostPort("localhost", port)

	_, err = NewResolver("", nil, &http.Client{}, nil).OCIDigest(t.Context(), host+"/skills/kubectl:1.4.0")
	require.ErrorIs(t, err, ErrUnresolvable)
	assert.ErrorContains(t, err, "resolves to not a public address")
	mu.Lock()
	defer mu.Unlock()
	assert.Zero(t, conns, "the loopback registry gets no connection")
}

// resolveInsecure is OCIDigest against a plain-HTTP registry (tests only).
func (r *Resolver) resolveInsecure(ctx context.Context, ref string) (string, error) {
	img, err := oci.ParseImageReference(ref)
	if err != nil {
		return "", err
	}
	img.Insecure = true
	tag := img.Tag
	if tag == "" {
		tag = "latest"
	}
	digest, err := r.registry.ManifestDigest(ctx, img.Reference, tag)
	if err != nil {
		return "", ErrUnresolvable
	}
	img.Digest = digest
	return img.Pinned(), nil
}

func TestParseFrontmatter(t *testing.T) {
	assert.Equal(t, map[string]string{"name": "a", "description": "b c"}, scalars(frontmatter("---\nname: a\ndescription: b c\nlist: [1]\n---\nrest")))
	assert.Empty(t, scalars(frontmatter("no frontmatter")))
	assert.Empty(t, scalars(frontmatter("---\nname: unterminated\n")))
}

func TestMetadataTags(t *testing.T) {
	long := strings.Repeat("a", 64)
	tests := []struct {
		name    string
		content string
		want    []string
	}{
		{name: "no frontmatter", content: "# body", want: nil},
		{name: "no metadata", content: "---\nname: a\n---\n", want: nil},
		{name: "metadata without tags", content: "---\nmetadata:\n  author: me\n---\n", want: nil},
		{name: "comma-joined, normalized, deduplicated", content: "---\nmetadata:\n  tags: \" Triage, kubernetes,triage,, \"\n---\n", want: []string{"triage", "kubernetes"}},
		{name: "malformed tags dropped", content: "---\nmetadata:\n  tags: \"ok, bad_tag, -lead, trail-, a--b, " + long + ", two words\"\n---\n", want: []string{"ok"}},
		{name: "a list is not the spec's string", content: "---\nmetadata:\n  tags: [a, b]\n---\n", want: nil},
		{name: "metadata not a map", content: "---\nmetadata: x\n---\n", want: nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, metadataTags(frontmatter(tc.content), tagstest.Rule()))
		})
	}
	assert.Nil(t, metadataTags(frontmatter("---\nmetadata:\n  tags: ok\n---\n"), nil), "a chart without tags: no skill tags")
	assert.Equal(t, map[string]string{"name": "a"}, scalars(frontmatter("---\nname: a\nmetadata:\n  tags: x\n---\n")), "metadata stays out of the scalar fields")
}

func TestRequireReadableServesPublicRepositoriesOnly(t *testing.T) {
	ts, hits := fakeGitHub(t)
	r := NewResolver(ts.URL, StaticToken("secret"), nil, nil)
	ctx := context.Background()
	private := "https://github.com/giantswarm/private-skills"

	require.NoError(t, r.RequireReadable(ctx, "https://github.com/giantswarm/agent-skills"), "a public repository is everyone's")
	err := r.RequireReadable(ctx, private)
	require.ErrorIs(t, err, ErrNotReadable, "a private repository is skill-manager's to check")
	assert.Contains(t, err.Error(), private)
	assert.Contains(t, err.Error(), "skill-manager")

	before := *hits
	require.ErrorIs(t, r.RequireReadable(ctx, private), ErrNotReadable)
	assert.Equal(t, before, *hits, "answers are cached")
}

func TestAppMintsAndRenewsInstallationTokens(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	pemKey := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	minted := 0
	expiry := time.Now().Add(time.Hour)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodPost, r.Method)
		require.Equal(t, "/app/installations/42/access_tokens", r.URL.Path)
		claims := jwt.RegisteredClaims{}
		_, err := jwt.ParseWithClaims(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), &claims, func(*jwt.Token) (any, error) { return &key.PublicKey, nil }, jwt.WithValidMethods([]string{"RS256"}))
		require.NoError(t, err, "the App JWT is signed with the App's key")
		assert.Equal(t, "1234", claims.Issuer)
		minted++
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"token": fmt.Sprintf("ghs_%d", minted), "expires_at": expiry})
	}))
	defer ts.Close()

	app, err := NewApp(ts.URL, "1234", "42", pemKey, nil)
	require.NoError(t, err)
	ctx := context.Background()
	for range 3 {
		tok, err := app.Token(ctx)
		require.NoError(t, err)
		assert.Equal(t, "ghs_1", tok)
	}
	expiry = time.Now().Add(2 * time.Hour)
	app.expires = time.Now().Add(time.Minute) // about to expire
	tok, err := app.Token(ctx)
	require.NoError(t, err)
	assert.Equal(t, "ghs_2", tok)

	_, err = NewApp(ts.URL, "", "42", pemKey, nil)
	require.Error(t, err)
	_, err = NewApp(ts.URL, "1234", "42", []byte("not a key"), nil)
	require.Error(t, err)
}

func TestExpiredEntryOnTheSameCommitIsRenewedWithoutRereading(t *testing.T) {
	ts, hits := fakeGitHub(t)
	d := New(Config{Repositories: []string{"https://github.com/giantswarm/agent-skills"}, APIURL: ts.URL, Tokens: StaticToken("secret"), CacheTTL: time.Nanosecond}, nil)

	first, err := d.List(context.Background(), "", "", false)
	require.NoError(t, err)
	require.Len(t, first.Repositories[0].Skills, 3)
	before := *hits
	again, err := d.List(context.Background(), "", "", false)
	require.NoError(t, err)
	assert.Equal(t, first.Repositories[0].Skills, again.Repositories[0].Skills)
	assert.Equal(t, 2, *hits-before, "an expired entry costs the repository and its head commit, not every SKILL.md")
}

func TestAReadOutlivesACallerThatGivesUp(t *testing.T) {
	ts, _ := fakeGitHub(t)
	d := New(Config{Repositories: []string{"https://github.com/giantswarm/agent-skills"}, APIURL: ts.URL, Tokens: StaticToken("secret"), CacheTTL: time.Minute}, nil)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res, err := d.List(ctx, "", "", false)
	require.NoError(t, err)
	assert.False(t, res.Repositories[0].Truncated, "a cancelled caller does not truncate the listing")
	assert.Len(t, res.Repositories[0].Skills, 3)
}
