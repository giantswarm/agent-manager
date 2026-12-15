// Package skillmanager is agent-manager's client of skill-manager's REST API
// (giantswarm/skill-manager, docs/api.md): it pins skills and plugins through
// POST /v1/resolve and lists the skill catalogue through GET /v1/skills, as
// the caller.
package skillmanager

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"k8s.io/utils/lru"

	"github.com/giantswarm/agent-manager/internal/idtoken"
	"github.com/giantswarm/agent-manager/internal/skills"
)

// The errors of a call beyond skill-manager's 400, 403 and 404, which wrap
// skills.ErrUnresolvable (400 and 404 on a resolve), skills.ErrNotReadable
// (403), *GrantRequiredError (a 403 with code grant_required) and
// ErrInvalid (400 and 404 on a list).
var (
	// ErrUnavailable: skill-manager, or GitHub or a registry behind it,
	// could not answer (5xx, unreachable, or an answer that is not the API's).
	ErrUnavailable = errors.New("skill-manager unavailable")
	// ErrUnauthenticated: skill-manager refused the bearer (401).
	ErrUnauthenticated = errors.New("skill-manager refused the bearer")
	// ErrInvalid: skill-manager refused a list request (400, 404), e.g. a
	// source it does not serve.
	ErrInvalid = errors.New("skill-manager refused the request")
)

// GrantRequiredError is skill-manager refusing a call that needs the
// person's grant of its GitHub App, which they have not given: a 403 whose
// body is {"code": "grant_required", "apps": [<app>], ...}, with
// "connectUrl" when skill-manager keeps the grant itself.
type GrantRequiredError struct {
	// App is the provider App, by muster's name for it.
	App string
	// ConnectURL is where the person connects GitHub to skill-manager, bound
	// to them; empty when muster keeps the grant. It is a link for the
	// person's browser only: never in Error, a log or a model-visible answer.
	ConnectURL string
}

func (e *GrantRequiredError) Error() string {
	if e.ConnectURL != "" {
		return fmt.Sprintf("skill-manager reads this private repository with your GitHub authorization, which you have not given: connect GitHub to skill-manager when your client asks you to (or grant the GitHub App %s in muster, core_auth_login app=%s), then call again", e.App, e.App)
	}
	return fmt.Sprintf("skill-manager reads this private repository with your grant of the GitHub App %s, which you have not given: grant it in muster (core_auth_login app=%s), then call again", e.App, e.App)
}

// resolvePath is skill-manager's pinning call.
const resolvePath = "/v1/resolve"

// The lists of a resolve, as its errors name them.
const (
	ListSkills  = "skills"
	ListPlugins = "plugins"
)

// ResolveError is skill-manager refusing one item of a resolve: Item is its
// index in List (-1 when the answer names none). It wraps the sentinel of
// its status.
type ResolveError struct {
	List    string
	Item    int
	Status  int
	Message string
	kind    error
}

func (e *ResolveError) Error() string {
	return fmt.Sprintf("%v: skill-manager (%d): %s", e.kind, e.Status, e.Message)
}

func (e *ResolveError) Unwrap() error { return e.kind }

// Config configures the client.
type Config struct {
	// URL is skill-manager's base URL (http://skill-manager.agent-platform.svc:8080).
	URL string
	// Token is the bearer of a resolve with no caller on its context: the
	// service token of the migrate command. Empty sends none.
	Token string
	// HTTPClient overrides the client (tests); default 30s timeout.
	HTTPClient *http.Client
}

// Client calls skill-manager as the caller.
type Client struct {
	base  *url.URL
	token string
	http  *http.Client

	// formats are the git plugins' formats resolve reported, by
	// formatKey.
	formats *lru.Cache
}

// New builds the client of skill-manager at cfg.URL.
func New(cfg Config) (*Client, error) {
	u, err := url.Parse(strings.TrimSuffix(cfg.URL, "/"))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("skill-manager URL %q must be an http(s) URL", cfg.URL)
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	return &Client{base: u, token: cfg.Token, http: hc, formats: lru.New(maxFormats)}, nil
}

// URL is skill-manager's base URL.
func (c *Client) URL() string { return c.base.String() }

// Git is a git source: a URL with a ref to resolve or a commit to keep.
type Git struct {
	URL    string `json:"url"`
	Ref    string `json:"ref,omitempty"`
	Commit string `json:"commit,omitempty"`
}

// OCI is an image source.
type OCI struct {
	Ref string `json:"ref"`
}

// Item is a skill or plugin of a resolve, in skill-manager's shape.
type Item struct {
	Name   string   `json:"name,omitempty"`
	Path   string   `json:"path,omitempty"`
	Skills []string `json:"skills,omitempty"`
	// ClaudeFormat answers, for a git plugin, whether it is Claude-format;
	// true in a request refuses one that is not.
	ClaudeFormat *bool `json:"claudeFormat,omitempty"`
	Git          *Git  `json:"git,omitempty"`
	OCI          *OCI  `json:"oci,omitempty"`
}

type resolveBody struct {
	Skills  []Item `json:"skills"`
	Plugins []Item `json:"plugins"`
}

// Resolve pins skills and plugins in one call, as the caller: a git item to
// a commit (its ref's; no ref: the configured source's holding its path,
// else the default branch; a commit is kept), an OCI item to its digest.
// skill-manager refuses a repository the caller cannot read and a path
// missing at the commit. Every git plugin's format is remembered for
// ClaudeFormatPlugin.
func (c *Client) Resolve(ctx context.Context, skillItems, pluginItems []Item) ([]Item, []Item, error) {
	if skillItems == nil {
		skillItems = []Item{}
	}
	if pluginItems == nil {
		pluginItems = []Item{}
	}
	raw, err := c.do(ctx, http.MethodPost, resolvePath, nil, resolveBody{Skills: skillItems, Plugins: pluginItems})
	if err != nil {
		return nil, nil, err
	}
	var out resolveBody
	if err := json.Unmarshal(raw, &out); err != nil || len(out.Skills) != len(skillItems) || len(out.Plugins) != len(pluginItems) {
		return nil, nil, fmt.Errorf("%w: POST /v1/resolve answered other items than it was asked", ErrUnavailable)
	}
	for list, items := range map[string][]Item{ListSkills: out.Skills, ListPlugins: out.Plugins} {
		for i, it := range items {
			switch {
			case it.Git != nil && !skills.CommitPattern.MatchString(it.Git.Commit):
				return nil, nil, fmt.Errorf("%w: POST /v1/resolve answered no commit for %s[%d]", ErrUnavailable, list, i)
			case it.OCI != nil && !skills.DigestRefPattern.MatchString(it.OCI.Ref):
				return nil, nil, fmt.Errorf("%w: POST /v1/resolve answered no digest for %s[%d]", ErrUnavailable, list, i)
			case it.Git == nil && it.OCI == nil:
				return nil, nil, fmt.Errorf("%w: POST /v1/resolve answered no source for %s[%d]", ErrUnavailable, list, i)
			}
		}
	}
	caller := c.callerKey(ctx)
	for i, it := range out.Plugins {
		if it.Git == nil || it.ClaudeFormat == nil {
			continue
		}
		// Under the item as skill-manager answered it and as it was asked
		// (the URL and path an agent's values keep).
		c.formats.Add(formatKey(caller, it.Git.URL, it.Git.Commit, it.Path), *it.ClaudeFormat)
		if asked := pluginItems[i]; asked.Git != nil {
			c.formats.Add(formatKey(caller, asked.Git.URL, it.Git.Commit, asked.Path), *it.ClaudeFormat)
		}
	}
	return out.Skills, out.Plugins, nil
}

// ClaudeFormatPlugin answers from the formats resolve reported to the same
// caller, else resolves the plugin at commit as the caller to learn it: one
// person's lookup never answers another's, who skill-manager checks again.
func (c *Client) ClaudeFormatPlugin(ctx context.Context, repoURL, commit, at string) (bool, error) {
	if claude, ok := c.formats.Get(formatKey(c.callerKey(ctx), repoURL, commit, at)); ok {
		return claude.(bool), nil
	}
	_, got, err := c.Resolve(ctx, nil, []Item{{Path: at, Git: &Git{URL: repoURL, Commit: commit}}})
	if err != nil {
		return false, err
	}
	if got[0].ClaudeFormat == nil {
		return false, fmt.Errorf("%w: POST /v1/resolve answered no claudeFormat for the plugin %s", ErrUnavailable, repoURL)
	}
	return *got[0].ClaudeFormat, nil
}

// maxFormats bounds the remembered plugin formats.
const maxFormats = 4096

// formatKey keys a plugin's format by the caller skill-manager checked it
// for, its repository, commit and path, the path cleaned as skill-manager
// cleans it ("./p/" is "p", "." is "").
func formatKey(caller, repoURL, commit, at string) string {
	at = path.Clean("/" + strings.TrimSpace(at))[1:]
	return caller + " " + strings.TrimSpace(repoURL) + "@" + commit + ":" + at
}

// callerKey names the caller of a resolve by a digest of the bearer it
// sends, so no bearer is kept.
func (c *Client) callerKey(ctx context.Context) string {
	bearer, _ := idtoken.FromContext(ctx)
	if bearer == "" {
		bearer = c.token
	}
	sum := sha256.Sum256([]byte(bearer))
	return hex.EncodeToString(sum[:])
}

// Skills is GET /v1/skills: the catalogue of every configured source, or of
// source alone; refresh bypasses skill-manager's cache.
func (c *Client) Skills(ctx context.Context, source string, refresh bool) (map[string]any, error) {
	q := url.Values{}
	if source != "" {
		q.Set("source", source)
	}
	if refresh {
		q.Set("refresh", "true")
	}
	raw, err := c.do(ctx, http.MethodGet, "/v1/skills", q, nil)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil || out == nil {
		return nil, fmt.Errorf("%w: GET /v1/skills answered no JSON object", ErrUnavailable)
	}
	return out, nil
}

// maxAnswer bounds what is read of an answer.
const maxAnswer = 8 << 20

func (c *Client) do(ctx context.Context, method, p string, q url.Values, body any) ([]byte, error) {
	u := *c.base
	u.Path = path.Join(u.Path, p)
	u.RawQuery = q.Encode()
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), rd)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	if err := c.authorize(ctx, req, p); err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %s %s: %v", ErrUnavailable, method, p, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer))
	if err != nil {
		return nil, fmt.Errorf("%w: %s %s: %v", ErrUnavailable, method, p, err)
	}
	if resp.StatusCode/100 == 2 {
		return raw, nil
	}
	return nil, answerError(method, p, resp.StatusCode, raw)
}

// authorize sets the bearer as agent-manager received it, the caller's ID
// token; with no caller, the service token on POST /v1/resolve, the one call
// skill-manager takes it on.
func (c *Client) authorize(ctx context.Context, req *http.Request, p string) error {
	bearer, _ := idtoken.FromContext(ctx)
	if bearer == "" && p == resolvePath {
		bearer = c.token
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	return nil
}

// connectRequired stands for skill-manager's text of a refusal that carries
// a connect link.
const connectRequired = "the private repository needs your GitHub connection to skill-manager"

// answerError maps skill-manager's refusal
// ({"error": "...", "item": n, "list": "skills" | "plugins"}).
func answerError(method, p string, status int, raw []byte) error {
	var body struct {
		Error string   `json:"error"`
		Item  *int     `json:"item"`
		List  string   `json:"list"`
		Code  string   `json:"code"`
		Apps  []string `json:"apps"`
		// ConnectURL never goes into an error's text.
		ConnectURL string `json:"connectUrl"`
	}
	msg := strings.TrimSpace(string(raw))
	// A field of the wrong type fails the decode but leaves the others set.
	parsed := json.Unmarshal(raw, &body) == nil
	switch {
	case body.ConnectURL != "" || bytes.Contains(raw, []byte(`"connectUrl"`)):
		// Nothing of an answer carrying a connect link is quoted, whether it
		// decoded or not: its text may repeat the link.
		msg = connectRequired
	case parsed && body.Error != "":
		msg = body.Error
	}
	if msg == "" {
		msg = http.StatusText(status)
	}
	resolve := p == resolvePath
	var kind error
	switch {
	case status == http.StatusForbidden && body.Code == "grant_required" && len(body.Apps) > 0 && body.Apps[0] != "":
		kind = &GrantRequiredError{App: body.Apps[0], ConnectURL: body.ConnectURL}
	case status == http.StatusForbidden:
		kind = skills.ErrNotReadable
	case status == http.StatusUnauthorized:
		kind = ErrUnauthenticated
	case resolve && (status == http.StatusBadRequest || status == http.StatusNotFound):
		kind = skills.ErrUnresolvable
	case status == http.StatusBadRequest || status == http.StatusNotFound:
		kind = ErrInvalid
	default:
		kind = ErrUnavailable
	}
	if !resolve {
		return fmt.Errorf("%w: skill-manager %s %s (%d): %s", kind, method, p, status, msg)
	}
	e := &ResolveError{List: body.List, Item: -1, Status: status, Message: msg, kind: kind}
	if body.Item != nil {
		e.Item = *body.Item
	}
	return e
}
