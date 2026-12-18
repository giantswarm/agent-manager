package skills

import (
	"bytes"
	"context"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// TokenSource hands out the token GitHub requests go out with.
type TokenSource interface {
	Token(ctx context.Context) (string, error)
}

// StaticToken is a fixed token (empty: anonymous).
type StaticToken string

// Token returns the token.
func (t StaticToken) Token(context.Context) (string, error) { return string(t), nil }

// App mints installation tokens of a GitHub App: short-lived (an hour),
// limited to the repositories and permissions of the installation, at the
// App's own rate limit. No personal token is involved.
type App struct {
	apiURL         string
	appID          string
	installationID string
	key            *rsa.PrivateKey
	http           *http.Client

	mu      sync.Mutex
	token   string
	expires time.Time
}

// appTokenRenewal is how long before its expiry an installation token is
// replaced.
const appTokenRenewal = 5 * time.Minute

// NewApp builds the token source of the App appID's installation
// installationID from the App's PEM private key.
func NewApp(apiURL, appID, installationID string, privateKeyPEM []byte, client *http.Client) (*App, error) {
	if strings.TrimSpace(appID) == "" || strings.TrimSpace(installationID) == "" {
		return nil, fmt.Errorf("github app: the App ID and the installation ID are required")
	}
	key, err := jwt.ParseRSAPrivateKeyFromPEM(privateKeyPEM)
	if err != nil {
		return nil, fmt.Errorf("github app: parse the private key: %w", err)
	}
	if apiURL == "" {
		apiURL = "https://api.github.com"
	}
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	return &App{apiURL: strings.TrimRight(apiURL, "/"), appID: strings.TrimSpace(appID), installationID: strings.TrimSpace(installationID), key: key, http: client}, nil
}

// Token returns a valid installation token, minting a new one when the
// current one is about to expire.
func (a *App) Token(ctx context.Context) (string, error) {
	token, _, err := a.TokenValidFor(ctx, appTokenRenewal)
	return token, err
}

// TokenValidFor returns an installation token that stays valid for at least
// d, and its expiry, minting a new one when the current one expires sooner.
func (a *App) TokenValidFor(ctx context.Context, d time.Duration) (string, time.Time, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.token != "" && time.Now().Add(d).Before(a.expires) {
		return a.token, a.expires, nil
	}
	token, expires, err := a.mint(ctx, nil)
	if err != nil {
		return "", time.Time{}, err
	}
	a.token, a.expires = token, expires
	return a.token, a.expires, nil
}

// mint asks GitHub for a new installation token. body, when set, narrows it
// (repositories, permissions); nil asks for the whole installation.
func (a *App) mint(ctx context.Context, body []byte) (string, time.Time, error) {
	now := time.Now()
	// The App's own JWT: issued a minute in the past against clock drift,
	// valid for less than GitHub's ten-minute cap.
	signed, err := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.RegisteredClaims{
		Issuer:    a.appID,
		IssuedAt:  jwt.NewNumericDate(now.Add(-time.Minute)),
		ExpiresAt: jwt.NewNumericDate(now.Add(9 * time.Minute)),
	}).SignedString(a.key)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("github app: sign the App JWT: %w", err)
	}
	target := a.apiURL + "/app/installations/" + a.installationID + "/access_tokens"
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, reader)
	if err != nil {
		return "", time.Time{}, err
	}
	req.Header.Set("Authorization", "Bearer "+signed)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.http.Do(req)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("github app: POST %s: %w", target, err)
	}
	defer func() { _ = resp.Body.Close() }()
	answer, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusCreated {
		return "", time.Time{}, fmt.Errorf("github app: POST %s returned %d: %s", target, resp.StatusCode, firstLine(strings.TrimSpace(string(answer))))
	}
	var out struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := json.Unmarshal(answer, &out); err != nil || out.Token == "" {
		return "", time.Time{}, fmt.Errorf("github app: no token in the answer of POST %s", target)
	}
	return out.Token, out.ExpiresAt, nil
}

// revoke ends an installation token before its expiry (DELETE
// /installation/token, authenticated with the token itself). A token GitHub
// no longer knows counts as revoked.
func (a *App) revoke(ctx context.Context, token string) error {
	target := a.apiURL + "/installation/token"
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, target, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	resp, err := a.http.Do(req)
	if err != nil {
		return fmt.Errorf("github app: DELETE %s: %w", target, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusUnauthorized {
		answer, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		return fmt.Errorf("github app: DELETE %s returned %d: %s", target, resp.StatusCode, firstLine(strings.TrimSpace(string(answer))))
	}
	return nil
}

// Scoped returns a token source of the same installation whose tokens read
// only the named repositories (their names under the installation's
// account, without the owner) with contents: read. Its tokens are cached
// apart from the App's own.
func (a *App) Scoped(repositories []string) (*ScopedApp, error) {
	repositories = slices.Clone(repositories)
	for i, repository := range repositories {
		repositories[i] = strings.ToLower(repository)
		if !repositoryName.MatchString(repository) || repository == "." || repository == ".." {
			return nil, fmt.Errorf("github app: invalid scoped repository name")
		}
	}
	slices.Sort(repositories)
	repositories = slices.Compact(repositories)
	if len(repositories) == 0 || len(repositories) > 500 {
		return nil, fmt.Errorf("github app: a scoped token needs between 1 and 500 repositories")
	}
	body, err := json.Marshal(map[string]any{
		"repositories": repositories,
		"permissions":  map[string]string{"contents": "read"},
	})
	if err != nil {
		return nil, err
	}
	return &ScopedApp{app: a, body: body, repositories: append([]string(nil), repositories...)}, nil
}

var repositoryName = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

// ScopedApp mints installation tokens limited to a list of repositories,
// read-only. It implements InstallationTokens.
type ScopedApp struct {
	app          *App
	body         []byte
	repositories []string

	mu      sync.Mutex
	token   string
	expires time.Time
}

// Repositories are the repositories its tokens read.
func (s *ScopedApp) Repositories() []string { return append([]string(nil), s.repositories...) }

// TokenValidFor returns a scoped token valid for at least d and its expiry.
func (s *ScopedApp) TokenValidFor(ctx context.Context, d time.Duration) (string, time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.token != "" && time.Now().Add(d).Before(s.expires) {
		return s.token, s.expires, nil
	}
	token, expires, err := s.app.mint(ctx, s.body)
	if err != nil {
		return "", time.Time{}, err
	}
	s.token, s.expires = token, expires
	return s.token, s.expires, nil
}

// Revoke ends token at GitHub, and forgets it when it is the cached one.
func (s *ScopedApp) Revoke(ctx context.Context, token string) error {
	if token == "" {
		return nil
	}
	s.mu.Lock()
	if s.token == token {
		s.token, s.expires = "", time.Time{}
	}
	s.mu.Unlock()
	return s.app.revoke(ctx, token)
}
