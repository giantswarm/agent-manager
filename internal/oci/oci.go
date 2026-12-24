// Package oci is the minimal OCI distribution client agent-manager needs:
// pulls with the registry's bearer-token challenge (RFC 6750 style
// Www-Authenticate), anonymous unless the registry's host has credentials
// (WithCredentials; they answer a Basic challenge too), the tag list of a repository, one file out of a Helm
// chart archive, and the digest a tag resolves to — the way Flux's
// source-controller reads the agent chart, and the way a tagged skill image is
// pinned to the digest kagent requires. A registry a user names (a skill or
// plugin reference) is asked through NewPublicRegistry: never by IP address,
// on public addresses only, for every redirect, token realm and pagination
// link too. The one registry the operator configures with a CA or credentials
// of its own is asked through NewPrivateRegistry.
package oci

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	// HelmChartLayerMediaType is the media type of a chart archive layer.
	HelmChartLayerMediaType = "application/vnd.cncf.helm.chart.content.v1.tar+gzip"

	ociManifestMediaType = "application/vnd.oci.image.manifest.v1+json"
	// manifestAccept lists every manifest media type a HEAD may resolve: a
	// skill image can be a single-platform manifest or an index.
	manifestAccept = ociManifestMediaType + ", application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.v2+json, application/vnd.docker.distribution.manifest.list.v2+json"

	// maxChartBytes bounds the archive read: the agent chart is a few KiB.
	maxChartBytes = 8 << 20
)

var (
	// ErrNotFound is a registry's 404: the repository, tag or blob is not there.
	ErrNotFound = errors.New("not found")
	// ErrHostNotAllowed is a host a public registry client does not ask: an
	// IP address, as the registry, a redirect, a token realm or a
	// pagination link.
	ErrHostNotAllowed = errors.New("registry host not allowed")

	// errNotPublic is PublicClient's refusal to dial an address.
	errNotPublic = errors.New("not a public address")

	errTooManyRedirects = errors.New("stopped after 10 redirects")
)

// bearerPrefix starts the Authorization header of a token.
const bearerPrefix = "Bearer "

// digestPattern is a sha256 digest as the registry reports it.
var digestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// Reference is a parsed registry repository.
type Reference struct {
	// Host is the registry host, e.g. gsoci.azurecr.io.
	Host string
	// Repository is the path within the registry, e.g. charts/giantswarm/agent.
	Repository string
	// Insecure selects plain HTTP (tests).
	Insecure bool
}

// ParseChartURL parses oci://<host>/<repository>, the form a Flux
// OCIRepository carries.
func ParseChartURL(ociURL string) (Reference, error) {
	u, err := url.Parse(ociURL)
	if err != nil {
		return Reference{}, fmt.Errorf("parse chart URL %q: %w", ociURL, err)
	}
	if u.Scheme != "oci" || u.Host == "" || strings.Trim(u.Path, "/") == "" {
		return Reference{}, fmt.Errorf("chart URL %q must look like oci://<registry>/<repository>", ociURL)
	}
	return Reference{Host: u.Host, Repository: strings.Trim(u.Path, "/")}, nil
}

// ImageReference is a parsed image reference: <host>/<repository>[:<tag>][@<digest>].
type ImageReference struct {
	Reference
	Tag    string
	Digest string
}

// Pinned renders the reference by digest, the immutable form.
func (r ImageReference) Pinned() string {
	return r.Host + "/" + r.Repository + "@" + r.Digest
}

// ParseImageReference parses <host>/<repository>[:<tag>][@sha256:<digest>].
// The registry host is required (no Docker Hub defaulting): a skill reference
// names where it comes from.
func ParseImageReference(ref string) (ImageReference, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" || strings.ContainsAny(ref, " \t\n") {
		return ImageReference{}, fmt.Errorf("OCI reference %q is empty or contains whitespace", ref)
	}
	out := ImageReference{}
	rest := ref
	if at := strings.Index(rest, "@"); at >= 0 {
		out.Digest = rest[at+1:]
		rest = rest[:at]
		if !digestPattern.MatchString(out.Digest) {
			return ImageReference{}, fmt.Errorf("OCI reference %q: digest must be sha256:<64 hex digits>", ref)
		}
	}
	slash := strings.Index(rest, "/")
	if slash <= 0 {
		return ImageReference{}, fmt.Errorf("OCI reference %q must be <registry>/<repository>[:<tag>][@sha256:<digest>]", ref)
	}
	out.Host, rest = rest[:slash], rest[slash+1:]
	if !strings.ContainsAny(out.Host, ".:") && out.Host != "localhost" {
		return ImageReference{}, fmt.Errorf("OCI reference %q must start with the registry host (e.g. registry.example.io/skills/runbooks:1.4.0)", ref)
	}
	if colon := strings.LastIndex(rest, ":"); colon >= 0 {
		out.Tag, rest = rest[colon+1:], rest[:colon]
	}
	if rest == "" || strings.HasPrefix(rest, "/") || strings.HasSuffix(rest, "/") {
		return ImageReference{}, fmt.Errorf("OCI reference %q has no repository", ref)
	}
	out.Repository = rest
	return out, nil
}

// Name is the last path segment of the repository (the chart name).
func (r Reference) Name() string {
	parts := strings.Split(r.Repository, "/")
	return parts[len(parts)-1]
}

// owns reports whether u is on the registry's own origin.
func (r Reference) owns(u *url.URL) bool {
	base, err := url.Parse(r.baseURL())
	return err == nil && sameOrigin(u, base)
}

// sameOrigin compares scheme, host and port, a scheme's default port spelled
// out or not.
func sameOrigin(a, b *url.URL) bool {
	return a.Scheme == b.Scheme && strings.EqualFold(a.Hostname(), b.Hostname()) && portOf(a) == portOf(b)
}

func portOf(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if u.Scheme == "http" {
		return "80"
	}
	return "443"
}

func (r Reference) baseURL() string {
	scheme := "https"
	if r.Insecure {
		scheme = "http"
	}
	return scheme + "://" + r.Host
}

// Registry talks to OCI registries. It is safe for concurrent use.
type Registry struct {
	http *http.Client
	// creds are the Basic credentials a host, or its token endpoint, is
	// asked with; a host without any is asked anonymously.
	creds map[string]Basic
	mu    sync.Mutex
	// tokens caches the bearer per host and scope until it expires.
	tokens map[string]token
	// public is a client of registries a user names: see NewPublicRegistry.
	public bool
}

// Basic is a registry's username and password.
type Basic struct {
	Username string
	Password string
}

type token struct {
	value   string
	expires time.Time
}

// NewRegistry builds a client with sensible timeouts. A redirect to another
// origin carries no Authorization header, a subdomain or another port of the
// same host included, where net/http would keep it.
func NewRegistry(client *http.Client) *Registry {
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}
	c := *client
	checkRedirect := c.CheckRedirect
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if !sameOrigin(req.URL, via[0].URL) {
			req.Header.Del("Authorization")
		}
		if checkRedirect != nil {
			return checkRedirect(req, via)
		}
		if len(via) >= 10 {
			return errTooManyRedirects
		}
		return nil
	}
	return &Registry{http: &c, tokens: map[string]token{}}
}

// NewPublicRegistry builds a client of registries a user names, such as a
// skill or plugin image. It asks no host by IP address, follows a redirect,
// a token realm or a pagination link only to a host it would ask itself, and
// an error names the status, never the answer's body. A nil client dials
// public addresses only (PublicClient).
func NewPublicRegistry(client *http.Client) *Registry {
	if client == nil {
		client = PublicClient(60 * time.Second)
	}
	r := &Registry{tokens: map[string]token{}, public: true}
	c := *client
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errTooManyRedirects
		}
		return r.allowed(req.URL.Host)
	}
	r.http = &c
	return r
}

// allowed refuses, in a public registry client, a host that is an IP
// address.
func (c *Registry) allowed(host string) error {
	if !c.public {
		return nil
	}
	name := host
	if h, _, err := net.SplitHostPort(host); err == nil {
		name = h
	}
	if _, err := netip.ParseAddr(strings.Trim(name, "[]")); err == nil {
		return fmt.Errorf("%w: %s is an IP address", ErrHostNotAllowed, host)
	}
	return nil
}

// PublicClient is an HTTP client that dials public addresses only: no
// loopback, private, link-local, unspecified, multicast or other
// special-purpose address, whatever a name resolves to.
func PublicClient(timeout time.Duration) *http.Client {
	dialer := &net.Dialer{Timeout: 10 * time.Second, Control: func(_, address string, _ syscall.RawConn) error {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return err
		}
		ip, err := netip.ParseAddr(host)
		if err != nil || !public(ip) {
			return fmt.Errorf("%s is %w", host, errNotPublic)
		}
		return nil
	}}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DialContext = dialer.DialContext
	return &http.Client{Timeout: timeout, Transport: transport}
}

// nonPublic are the special-purpose ranges (RFC 6890 and successors) the
// net/netip predicates do not cover: shared address space (CGNAT, used for
// pod and service networks), IETF protocol assignments, benchmarking,
// documentation, reserved, and their IPv6 counterparts.
var nonPublic = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"),
}

// public reports whether ip is a public unicast address.
func public(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return false
	}
	for _, p := range nonPublic {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

// WithCredentials has the registry ask the token endpoint of each host in
// creds with its credentials: a private registry's pulls.
func (c *Registry) WithCredentials(creds map[string]Basic) *Registry {
	c.creds = creds
	return c
}

// ListTags returns the repository's tags.
func (c *Registry) ListTags(ctx context.Context, ref Reference) ([]string, error) {
	var tags []string
	next := fmt.Sprintf("%s/v2/%s/tags/list?n=1000", ref.baseURL(), ref.Repository)
	for next != "" {
		resp, err := c.do(ctx, ref, http.MethodGet, next, "")
		if err != nil {
			return nil, err
		}
		var body struct {
			Tags []string `json:"tags"`
		}
		err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body)
		link := resp.Header.Get("Link")
		_ = resp.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("decode tags of %s: %w", ref.Repository, err)
		}
		tags = append(tags, body.Tags...)
		next = nextLink(ref, link)
	}
	return tags, nil
}

// nextLink resolves an RFC 5988 pagination link relative to the registry.
func nextLink(ref Reference, header string) string {
	if header == "" || !strings.Contains(header, `rel="next"`) {
		return ""
	}
	start := strings.Index(header, "<")
	end := strings.Index(header, ">")
	if start < 0 || end <= start {
		return ""
	}
	target := header[start+1 : end]
	if strings.HasPrefix(target, "/") {
		return ref.baseURL() + target
	}
	return target
}

// ManifestDigest resolves a tag to the digest of its manifest: the registry's
// Docker-Content-Digest on a HEAD, else the sha256 of the manifest body.
func (c *Registry) ManifestDigest(ctx context.Context, ref Reference, tag string) (string, error) {
	manifestURL := fmt.Sprintf("%s/v2/%s/manifests/%s", ref.baseURL(), ref.Repository, url.PathEscape(tag))
	resp, err := c.do(ctx, ref, http.MethodHead, manifestURL, manifestAccept)
	if err != nil {
		return "", err
	}
	digest := resp.Header.Get("Docker-Content-Digest")
	_ = resp.Body.Close()
	if digestPattern.MatchString(digest) {
		return digest, nil
	}
	resp, err = c.do(ctx, ref, http.MethodGet, manifestURL, manifestAccept)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("read manifest %s:%s: %w", ref.Repository, tag, err)
	}
	sum := sha256.Sum256(body)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// ImageLabels reads the labels of the image at digest from its config: for an
// index, the config of its first image manifest (attestations, platform
// unknown, skipped), since a multi-arch image carries one set of labels per
// platform, built from one Dockerfile.
func (c *Registry) ImageLabels(ctx context.Context, ref Reference, digest string) (map[string]string, error) {
	manifest, err := c.imageManifest(ctx, ref, digest)
	if err != nil {
		return nil, err
	}
	if len(manifest.Manifests) > 0 {
		child := ""
		for _, m := range manifest.Manifests {
			if m.Platform == nil || m.Platform.OS != "unknown" {
				child = m.Digest
				break
			}
		}
		if child == "" {
			return nil, fmt.Errorf("index %s@%s lists no image manifest", ref.Repository, digest)
		}
		if manifest, err = c.imageManifest(ctx, ref, child); err != nil {
			return nil, err
		}
		digest = child
	}
	if !digestPattern.MatchString(manifest.Config.Digest) {
		return nil, fmt.Errorf("manifest %s@%s names no image config", ref.Repository, digest)
	}
	var config struct {
		Config struct {
			Labels map[string]string `json:"Labels"`
		} `json:"config"`
	}
	if err := c.getJSON(ctx, ref, fmt.Sprintf("%s/v2/%s/blobs/%s", ref.baseURL(), ref.Repository, manifest.Config.Digest), "", &config); err != nil {
		return nil, err
	}
	return config.Config.Labels, nil
}

// imageManifest is an image manifest or an index, as far as ImageLabels
// reads it.
type imageManifest struct {
	Config struct {
		Digest string `json:"digest"`
	} `json:"config"`
	Manifests []struct {
		Digest   string `json:"digest"`
		Platform *struct {
			OS string `json:"os"`
		} `json:"platform"`
	} `json:"manifests"`
}

func (c *Registry) imageManifest(ctx context.Context, ref Reference, digest string) (*imageManifest, error) {
	var m imageManifest
	if err := c.getJSON(ctx, ref, fmt.Sprintf("%s/v2/%s/manifests/%s", ref.baseURL(), ref.Repository, digest), manifestAccept, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

// getJSON decodes the JSON document at target, at most 1 MiB.
func (c *Registry) getJSON(ctx context.Context, ref Reference, target, accept string, into any) error {
	resp, err := c.do(ctx, ref, http.MethodGet, target, accept)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(into); err != nil {
		return fmt.Errorf("decode %s: %w", target, err)
	}
	return nil
}

// ReadChartFile pulls the chart at tag and returns the named file from the
// archive (relative to the chart root, e.g. values.schema.json).
func (c *Registry) ReadChartFile(ctx context.Context, ref Reference, tag, file string) ([]byte, error) {
	archive, err := c.ReadChart(ctx, ref, tag)
	if err != nil {
		return nil, err
	}
	return extractFile(bytes.NewReader(archive), ref.Name(), file)
}

// ReadChart pulls the chart at tag and returns its gzipped tar archive.
func (c *Registry) ReadChart(ctx context.Context, ref Reference, tag string) ([]byte, error) {
	manifestURL := fmt.Sprintf("%s/v2/%s/manifests/%s", ref.baseURL(), ref.Repository, url.PathEscape(tag))
	resp, err := c.do(ctx, ref, http.MethodGet, manifestURL, ociManifestMediaType)
	if err != nil {
		return nil, err
	}
	var manifest struct {
		Layers []struct {
			MediaType string `json:"mediaType"`
			Digest    string `json:"digest"`
			Size      int64  `json:"size"`
		} `json:"layers"`
	}
	err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&manifest)
	_ = resp.Body.Close()
	if err != nil {
		return nil, fmt.Errorf("decode manifest %s:%s: %w", ref.Repository, tag, err)
	}
	var digest string
	for _, l := range manifest.Layers {
		if l.MediaType == HelmChartLayerMediaType {
			digest = l.Digest
			break
		}
	}
	if digest == "" {
		return nil, fmt.Errorf("%s:%s has no Helm chart layer (%s)", ref.Repository, tag, HelmChartLayerMediaType)
	}
	blobURL := fmt.Sprintf("%s/v2/%s/blobs/%s", ref.baseURL(), ref.Repository, digest)
	blob, err := c.do(ctx, ref, http.MethodGet, blobURL, "")
	if err != nil {
		return nil, err
	}
	defer func() { _ = blob.Body.Close() }()
	archive, err := io.ReadAll(io.LimitReader(blob.Body, maxChartBytes))
	if err != nil {
		return nil, fmt.Errorf("read chart %s:%s: %w", ref.Repository, tag, err)
	}
	return archive, nil
}

// extractFile finds <chartName>/<file> in a gzipped tar chart archive.
func extractFile(r io.Reader, chartName, file string) ([]byte, error) {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return nil, fmt.Errorf("chart archive is not gzip: %w", err)
	}
	defer func() { _ = gz.Close() }()
	want := chartName + "/" + file
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("%s not found in chart archive", want)
		}
		if err != nil {
			return nil, fmt.Errorf("read chart archive: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg || strings.TrimPrefix(hdr.Name, "./") != want {
			continue
		}
		return io.ReadAll(io.LimitReader(tr, maxChartBytes))
	}
}

// do performs one request, answering the registry's challenge (authorize).
func (c *Registry) do(ctx context.Context, ref Reference, method, target, accept string) (*http.Response, error) {
	scope := "repository:" + ref.Repository + ":pull"
	resp, err := c.request(ctx, ref, method, target, accept, c.cachedAuthorization(ref.Host, scope))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		challenge := resp.Header.Get("Www-Authenticate")
		_ = resp.Body.Close()
		authorization, err := c.authorize(ctx, ref, challenge, scope)
		if err != nil {
			return nil, err
		}
		resp, err = c.request(ctx, ref, method, target, accept, authorization)
		if err != nil {
			return nil, err
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		var err error
		if c.public {
			// A user names this registry: its answer's body stays out of
			// the error the user reads.
			err = fmt.Errorf("%s %s/%s: registry answered %d", method, ref.Host, ref.Repository, resp.StatusCode)
		} else {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			err = fmt.Errorf("%s %s: HTTP %d: %s", method, target, resp.StatusCode, strings.TrimSpace(string(body)))
		}
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound {
			err = fmt.Errorf("%w: %w", ErrNotFound, err)
		}
		return nil, err
	}
	return resp, nil
}

// request sends authorization to the registry's own origin only: a pagination
// link may name another one.
func (c *Registry) request(ctx context.Context, ref Reference, method, target, accept, authorization string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, target, nil)
	if err != nil {
		return nil, err
	}
	if err := c.allowed(req.URL.Host); err != nil {
		return nil, fmt.Errorf("%s %s: %w", method, req.URL.Host, err)
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	if authorization != "" && ref.owns(req.URL) {
		req.Header.Set("Authorization", authorization)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", method, req.URL.Host, c.transportError(req.URL.Host, err))
	}
	return resp, nil
}

// transportError is what the error of a request to host says to who reads it,
// get_info's callers for the chart: never the URL a redirect led to, whose
// query may be a signature, and for an address PublicClient refused to dial
// not that address, so that a name does not tell what it resolves to. A
// public registry client names the host the user named, any other one the host
// that failed.
func (c *Registry) transportError(host string, err error) error {
	cause := err
	var failed *url.Error
	if errors.As(err, &failed) {
		cause = failed.Err
		if u, perr := url.Parse(failed.URL); perr == nil && u.Host != host && !c.public {
			host = u.Host
			cause = fmt.Errorf("redirected to %s: %w", host, cause)
		}
	}
	if errors.Is(err, errNotPublic) {
		return fmt.Errorf("%w: %s resolves to %w", ErrHostNotAllowed, host, errNotPublic)
	}
	return cause
}

func (c *Registry) cachedAuthorization(host, scope string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if t, ok := c.tokens[host+" "+scope]; ok && time.Now().Before(t.expires) {
		return bearerPrefix + t.value
	}
	return ""
}

// authorize answers a 401's challenge with the Authorization header to repeat
// the request with: the registry's credentials themselves on a Basic
// challenge, else a token of the bearer challenge's endpoint.
func (c *Registry) authorize(ctx context.Context, ref Reference, challenge, scope string) (string, error) {
	if scheme, _, _ := strings.Cut(strings.TrimSpace(challenge), " "); strings.EqualFold(scheme, "Basic") {
		b, ok := c.creds[ref.Host]
		if !ok {
			return "", fmt.Errorf("registry answered 401: it wants a user and password, and there are no credentials for %s", ref.Host)
		}
		return "Basic " + base64.StdEncoding.EncodeToString([]byte(b.Username+":"+b.Password)), nil
	}
	tok, err := c.fetchToken(ctx, ref, challenge, scope)
	if err != nil {
		return "", err
	}
	return bearerPrefix + tok, nil
}

// fetchToken follows a `Bearer realm="…",service="…",scope="…"` challenge
// with the registry's credentials, else anonymously. Credentials go only to a
// realm on the registry's own host, over https unless the reference is
// insecure: a challenge cannot send them elsewhere. The challenge's own scope is used when present (a registry may
// ask for a narrower scope than pull, e.g. metadata_read for the tag list).
func (c *Registry) fetchToken(ctx context.Context, ref Reference, challenge, fallbackScope string) (string, error) {
	host := ref.Host
	params := parseChallenge(challenge)
	realm := params["realm"]
	if realm == "" {
		return "", fmt.Errorf("registry answered 401 without a bearer realm (%q)", challenge)
	}
	q := url.Values{}
	if s := params["service"]; s != "" {
		q.Set("service", s)
	}
	scope := params["scope"]
	if scope == "" {
		scope = fallbackScope
	}
	q.Set("scope", scope)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, realm+"?"+q.Encode(), nil)
	if err != nil {
		return "", err
	}
	if err := c.allowed(req.URL.Host); err != nil {
		return "", fmt.Errorf("registry %s token realm: %w", host, err)
	}
	if b, ok := c.creds[host]; ok {
		if req.URL.Host != host || (req.URL.Scheme != "https" && !ref.Insecure) {
			return "", fmt.Errorf("registry %s: its token realm %s is not on its own host over https: its credentials are not sent there", host, realm)
		}
		req.SetBasicAuth(b.Username, b.Password)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("registry %s token realm: %w", host, c.transportError(req.URL.Host, err))
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("token endpoint %s: HTTP %d", realm, resp.StatusCode)
	}
	var body struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body); err != nil {
		return "", fmt.Errorf("decode token: %w", err)
	}
	tok := body.AccessToken
	if tok == "" {
		tok = body.Token
	}
	if tok == "" {
		return "", fmt.Errorf("token endpoint %s returned no token", realm)
	}
	ttl := time.Duration(body.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = 60 * time.Second
	}
	c.mu.Lock()
	c.tokens[host+" "+fallbackScope] = token{value: tok, expires: time.Now().Add(ttl - 10*time.Second)}
	c.mu.Unlock()
	return tok, nil
}

// parseChallenge splits `Bearer k="v",k2="v2"` into its parameters.
func parseChallenge(header string) map[string]string {
	out := map[string]string{}
	rest := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(header), "Bearer"))
	for _, part := range strings.Split(rest, ",") {
		kv := strings.SplitN(strings.TrimSpace(part), "=", 2)
		if len(kv) != 2 {
			continue
		}
		out[strings.TrimSpace(kv[0])] = strings.Trim(strings.TrimSpace(kv[1]), `"`)
	}
	return out
}
