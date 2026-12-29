package skills

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

const (
	// gitHostTimeout bounds one request to a Git host.
	gitHostTimeout = 5 * time.Second
	// gitHostCacheTTL is how long the answer about one token is reused. A
	// renewed token is another one, so it is asked about at once.
	gitHostCacheTTL = time.Minute
	// oauth2User is the user name a GitLab access token is sent with. Another
	// one (a deploy token) is not a token GitLab describes.
	oauth2User = "oauth2"
)

// GitHostConfig is a self-managed GitLab instance whose skills the
// installation agents clone with one read-only token, which the operator keeps
// in the Secret CloneSecretName (key BootSecretKey) of the agents namespaces.
type GitHostConfig struct {
	URL             string `json:"url"`
	CloneSecretName string `json:"cloneSecretName"`
	// CAFile adds a CA bundle for an instance with a private certificate.
	CAFile string `json:"caFile,omitempty"`
}

// CloneState says whether a host credential can clone.
type CloneState string

const (
	// CloneOK: GitLab accepts the token.
	CloneOK CloneState = "ok"
	// CloneMissing: the namespace has no such Secret, or no token in it.
	CloneMissing CloneState = "missing"
	// CloneRejected: GitLab refuses the token itself: it expired or was
	// revoked.
	CloneRejected CloneState = "rejected"
	// CloneInsufficient: the token may not read repositories.
	CloneInsufficient CloneState = "insufficient_scope"
	// CloneNotCovered: the token is valid and does not reach the project.
	CloneNotCovered CloneState = "not_covered"
	// CloneUnknown: it could not be checked.
	CloneUnknown CloneState = "unknown"
)

// Unusable reports whether an agent cannot clone with the credential.
func (s CloneState) Unusable() bool { return s != CloneOK && s != CloneUnknown }

// GitHostStatus is the state of one host credential in one namespace. It
// names no project, so everyone may see it.
type GitHostStatus struct {
	Host       string     `json:"host"`
	Namespace  string     `json:"namespace"`
	SecretName string     `json:"secretName"`
	State      CloneState `json:"state"`
	// ExpiresAt is the token expiry date (YYYY-MM-DD) as GitLab tells it.
	ExpiresAt string `json:"expiresAt,omitempty"`
	// Message says what is wrong and what the operator does about it; empty
	// while the state is ok.
	Message string `json:"message,omitempty"`
}

type gitHost struct {
	host       string
	base       *url.URL
	secretName string
	client     *http.Client
}

// GitHosts are the configured hosts. It reads their Secrets with the
// ServiceAccount, which may get exactly those, and asks each host with its own
// token only.
type GitHosts struct {
	hosts map[string]gitHost
	kube  kubernetes.Interface
	log   *slog.Logger

	mu    sync.Mutex
	cache map[string]cachedCheck
}

type cachedCheck struct {
	at     time.Time
	status GitHostStatus
}

// NormalizeGitHost spells a host the way the agent chart compares it: without
// case and without the port 443.
func NormalizeGitHost(host string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ":443")
}

// ParseGitHosts reads the JSON list of --skills-git-hosts. An unknown field is
// refused, so that a misspelled one is not a host without its CA.
func ParseGitHosts(value string) ([]GitHostConfig, error) {
	if strings.TrimSpace(value) == "" {
		return nil, nil
	}
	var configs []GitHostConfig
	decoder := json.NewDecoder(strings.NewReader(value))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&configs); err != nil {
		return nil, err
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("more than one JSON value")
	}
	return configs, nil
}

// NewGitHosts builds the hosts. Two entries of one host or of one Secret are
// refused: a credential belongs to one host.
func NewGitHosts(configs []GitHostConfig, kube kubernetes.Interface, log *slog.Logger) (*GitHosts, error) {
	if log == nil {
		log = slog.Default()
	}
	g := &GitHosts{hosts: map[string]gitHost{}, kube: kube, log: log, cache: map[string]cachedCheck{}}
	secrets := map[string]string{}
	for i, c := range configs {
		base, err := url.Parse(strings.TrimSuffix(c.URL, "/"))
		if err != nil || base.Scheme != "https" || base.Host == "" || base.User != nil || base.RawQuery != "" || base.Fragment != "" {
			return nil, fmt.Errorf("[%d]: url must be the https URL of a GitLab instance", i)
		}
		host := NormalizeGitHost(base.Host)
		switch other, dup := secrets[c.CloneSecretName]; {
		case host == "github.com":
			return nil, fmt.Errorf("[%d]: github.com is read with the skills credential of its own (--skills-git-auth-secret-name)", i)
		case c.CloneSecretName == "":
			return nil, fmt.Errorf("[%d]: %s needs cloneSecretName", i, host)
		case dup:
			return nil, fmt.Errorf("[%d]: the Secret %s is already the credential of %s, and a credential is sent to one host only", i, c.CloneSecretName, other)
		case g.hosts[host].host != "":
			return nil, fmt.Errorf("[%d]: %s is configured twice", i, host)
		}
		client, err := gitHostClient(c.CAFile)
		if err != nil {
			return nil, fmt.Errorf("[%d]: %s: %w", i, host, err)
		}
		secrets[c.CloneSecretName] = host
		g.hosts[host] = gitHost{host: host, base: base, secretName: c.CloneSecretName, client: client}
	}
	return g, nil
}

// gitHostClient trusts the CA bundle beside the system roots and follows no
// redirect: the token goes to the configured host and nowhere else.
func gitHostClient(caFile string) (*http.Client, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if caFile != "" {
		pem, err := os.ReadFile(caFile) // #nosec G304 -- the operator configures the path
		if err != nil {
			return nil, err
		}
		roots, err := x509.SystemCertPool()
		if err != nil {
			roots = x509.NewCertPool()
		}
		if !roots.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("%s holds no PEM certificate", caFile)
		}
		transport.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	}
	return &http.Client{Timeout: gitHostTimeout, Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}, nil
}

// SecretNames are the credential Secrets by host.
func (g *GitHosts) SecretNames() map[string]string {
	if g == nil {
		return nil
	}
	names := map[string]string{}
	for host, h := range g.hosts {
		names[host] = h.secretName
	}
	return names
}

// Status checks every host credential in every namespace, by host and
// namespace.
func (g *GitHosts) Status(ctx context.Context, namespaces []string) []GitHostStatus {
	if g == nil {
		return nil
	}
	out := make([]GitHostStatus, len(g.hosts)*len(namespaces))
	var wg sync.WaitGroup
	for i, host := range slices.Sorted(maps.Keys(g.hosts)) {
		for j, ns := range namespaces {
			wg.Go(func() { out[i*len(namespaces)+j] = g.Check(ctx, ns, host) })
		}
	}
	wg.Wait()
	return out
}

// Check asks host about the token of its Secret in namespace: whether GitLab
// still accepts it, for which scopes and until when. No project is involved.
func (g *GitHosts) Check(ctx context.Context, namespace, host string) GitHostStatus {
	h, st, credential, ok := g.credential(ctx, namespace, host)
	if !ok {
		return st
	}
	return g.checkToken(ctx, h, st, credential, gitHostCacheTTL)
}

// checkToken answers from an earlier answer that is younger than maxAge.
func (g *GitHosts) checkToken(ctx context.Context, h gitHost, st GitHostStatus, credential string, maxAge time.Duration) GitHostStatus {
	user, token, _ := strings.Cut(credential, ":")
	if user != oauth2User {
		st.State, st.Message = CloneUnknown, fmt.Sprintf("the credential for %s is not a GitLab access token (user name %s), so its expiry cannot be read", h.host, oauth2User)
		return st
	}
	key := fmt.Sprintf("%s %s %x", st.Namespace, h.host, sha256.Sum256([]byte(credential)))
	g.mu.Lock()
	cached, found := g.cache[key]
	g.mu.Unlock()
	if found && time.Since(cached.at) < maxAge {
		return cached.status
	}
	st = g.askAboutToken(ctx, h, st, token)
	if ctx.Err() == nil {
		g.mu.Lock()
		maps.DeleteFunc(g.cache, func(_ string, c cachedCheck) bool { return time.Since(c.at) >= gitHostCacheTTL })
		g.cache[key] = cachedCheck{at: time.Now(), status: st}
		g.mu.Unlock()
	}
	return st
}

func (g *GitHosts) askAboutToken(ctx context.Context, h gitHost, st GitHostStatus, token string) GitHostStatus {
	status, body, err := h.get(ctx, h.base.JoinPath("api/v4/personal_access_tokens/self"), func(r *http.Request) { r.Header.Set("PRIVATE-TOKEN", token) })
	var self struct {
		Active    *bool    `json:"active"`
		ExpiresAt string   `json:"expires_at"`
		Scopes    []string `json:"scopes"`
	}
	switch {
	case err != nil || (status != http.StatusOK && status != http.StatusUnauthorized):
		return g.unknown(st, status, err)
	case status == http.StatusUnauthorized:
		return rejected(st)
	case json.Unmarshal(body, &self) != nil || self.Active == nil:
		return g.unknown(st, status, errors.New("not a description of a token"))
	}
	st.ExpiresAt = self.ExpiresAt
	switch {
	case !*self.Active:
		return rejected(st)
	case !slices.ContainsFunc(self.Scopes, func(s string) bool {
		return s == "read_repository" || s == "write_repository" || s == "api"
	}):
		st.State, st.Message = CloneInsufficient, fmt.Sprintf("the token for %s in Secret %s/%s may not read repositories: an operator replaces it with one that has the scope read_repository", st.Host, st.Namespace, st.SecretName)
		return st
	}
	st.State = CloneOK
	return st
}

// CheckClone asks the host of repoURL whether its credential clones that
// repository. The answer tells whether the project exists: only a caller
// skill-manager confirmed as its reader gets it.
func (g *GitHosts) CheckClone(ctx context.Context, namespace, repoURL string) GitHostStatus {
	u, err := url.Parse(repoURL)
	if err != nil {
		return GitHostStatus{State: CloneUnknown}
	}
	h, st, credential, ok := g.credential(ctx, namespace, u.Host)
	if !ok {
		return st
	}
	target := h.base.JoinPath()
	target.Path = strings.TrimSuffix(strings.TrimRight(u.Path, "/"), ".git") + ".git/info/refs"
	target.RawQuery = "service=git-upload-pack"
	user, token, _ := strings.Cut(credential, ":")
	status, _, err := h.get(ctx, target, func(r *http.Request) { r.SetBasicAuth(user, token) })
	switch {
	case err == nil && status == http.StatusOK:
		st.State = CloneOK
		return st
	case err != nil || (status != http.StatusUnauthorized && status != http.StatusForbidden && status != http.StatusNotFound):
		return g.unknown(st, status, err)
	}
	// GitLab answers 401 both for a token that ended and for a valid group or
	// project token that does not reach the project. Only the token itself tells
	// them apart, asked anew: it may have ended since the last answer.
	switch about := g.checkToken(ctx, h, st, credential, 0); {
	case about.State.Unusable():
		return about
	case about.State == CloneOK || status != http.StatusUnauthorized:
		st.State, st.Message = CloneNotCovered, fmt.Sprintf("the token for %s in Secret %s/%s does not reach %s, which you can read: an operator moves the project into the group the token is for, or the agent names a Secret of its own (gitAuthSecretName)", st.Host, st.Namespace, st.SecretName, repoURL)
		return st
	}
	st.State, st.Message = CloneRejected, fmt.Sprintf("GitLab at %s refuses the credential in Secret %s/%s for %s, which you can read: it has expired, was revoked or does not reach the project. An operator renews it by writing a new one to the key %s of that Secret", st.Host, st.Namespace, st.SecretName, repoURL, BootSecretKey)
	return st
}

// credential reads host and its "<user>:<token>" in namespace; with ok false
// the status says why there is none.
func (g *GitHosts) credential(ctx context.Context, namespace, host string) (h gitHost, st GitHostStatus, credential string, ok bool) {
	host = NormalizeGitHost(host)
	st = GitHostStatus{Host: host, Namespace: namespace, State: CloneUnknown}
	if g == nil || g.hosts[host].host == "" {
		return h, st, "", false
	}
	h = g.hosts[host]
	st.SecretName = h.secretName
	secret, err := g.kube.CoreV1().Secrets(namespace).Get(ctx, h.secretName, metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		g.log.Warn("the credential of a Git host cannot be read", "host", host, "namespace", namespace, "secret", h.secretName, "error", err)
		st.Message = fmt.Sprintf("Secret %s/%s, the credential for %s, could not be read", namespace, h.secretName, host)
		return h, st, "", false
	}
	if err == nil {
		raw, decodeErr := base64.StdEncoding.DecodeString(string(bytes.TrimSpace(secret.Data[BootSecretKey])))
		if user, token, found := strings.Cut(strings.TrimSpace(string(raw)), ":"); decodeErr == nil && found && user != "" && token != "" {
			return h, st, user + ":" + token, true
		}
	}
	st.State = CloneMissing
	st.Message = fmt.Sprintf("there is no credential for %s: an operator writes base64(\"%s:<token>\") to the key %s of Secret %s/%s", host, oauth2User, BootSecretKey, namespace, h.secretName)
	return h, st, "", false
}

func rejected(st GitHostStatus) GitHostStatus {
	st.State = CloneRejected
	expiry := ""
	if st.ExpiresAt != "" {
		expiry = " (expiry date " + st.ExpiresAt + ")"
	}
	st.Message = fmt.Sprintf("GitLab at %s rejects the token in Secret %s/%s: it has expired or was revoked%s. An operator renews it by writing a new one to the key %s of that Secret", st.Host, st.Namespace, st.SecretName, expiry, BootSecretKey)
	return st
}

// unknown logs why host could not be asked; the answer stays without it, as
// it may name internal addresses.
func (g *GitHosts) unknown(st GitHostStatus, status int, err error) GitHostStatus {
	g.log.Warn("the credential of a Git host cannot be checked", "host", st.Host, "namespace", st.Namespace, "secret", st.SecretName, "status", status, "error", err)
	st.State, st.Message = CloneUnknown, fmt.Sprintf("GitLab at %s could not be asked about the token in Secret %s/%s", st.Host, st.Namespace, st.SecretName)
	return st
}

func (h gitHost) get(ctx context.Context, u *url.URL, authorize func(*http.Request)) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return 0, nil, err
	}
	authorize(req)
	resp, err := h.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	return resp.StatusCode, body, err
}
