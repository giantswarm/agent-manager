package principal

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/giantswarm/mcp-oauth/providers/oidc"
)

// keysTTL is how long discovery and the JWKS answer from cache. An unknown
// kid refetches the JWKS sooner, bounded by mcp-oauth's backoff.
const keysTTL = 10 * time.Minute

// Refusal is a principal token agent-manager does not serve, with the HTTP
// answer it gets.
type Refusal struct {
	// Status is 401 for a token that does not verify, 403 for a verified
	// token that is no principal's own, 503 when Dex cannot be asked.
	Status int
	// Reason says why, in words a caller can act on.
	Reason string
	err    error
}

func (r *Refusal) Error() string { return r.Reason }

func (r *Refusal) Unwrap() error { return r.err }

func invalid(reason string, err error) *Refusal {
	return &Refusal{Status: http.StatusUnauthorized, Reason: reason, err: err}
}

func forbidden(reason string) *Refusal {
	return &Refusal{Status: http.StatusForbidden, Reason: reason}
}

// Verifier verifies an organization principal's token for agent-manager's
// audience against the configured Dex issuer's keys.
type Verifier struct {
	cfg       Config
	discovery *oidc.DiscoveryClient
	jwks      *oidc.JWKSClient
	log       *slog.Logger
}

// Option configures NewVerifier.
type Option func(*options)

type options struct {
	httpClient   *http.Client
	roots        *x509.CertPool
	privateHosts []string
	log          *slog.Logger
}

// WithHTTPClient fetches discovery and the JWKS with client (tests: a TLS
// test server's client) instead of mcp-oauth's SSRF-guarded one.
func WithHTTPClient(client *http.Client) Option {
	return func(o *options) { o.httpClient = client }
}

// WithRootCAs verifies the issuer's TLS certificate against roots instead of
// the system pool (a Dex with a private CA).
func WithRootCAs(roots *x509.CertPool) Option {
	return func(o *options) { o.roots = roots }
}

// WithPrivateHosts lets the listed hosts, besides the issuer's own, resolve
// to an RFC 1918 or RFC 4193 address for discovery and the JWKS: a jwks_uri
// on another in-cluster host.
func WithPrivateHosts(hosts []string) Option {
	return func(o *options) { o.privateHosts = hosts }
}

// WithLogger logs refusals to log.
func WithLogger(log *slog.Logger) Option {
	return func(o *options) { o.log = log }
}

// NewVerifier validates cfg and builds its verifier. Discovery and the JWKS
// keep mcp-oauth's SSRF guard, lifted only for the issuer's own host (an
// in-cluster Dex) and the hosts WithPrivateHosts lists.
func NewVerifier(cfg Config, opts ...Option) (*Verifier, error) {
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("organization principals: %w", err)
	}
	if err := oidc.ValidateIssuerURL(cfg.Issuer); err != nil {
		return nil, fmt.Errorf("organization principals: issuer: %w", err)
	}
	issuer, err := url.Parse(cfg.Issuer)
	if err != nil {
		return nil, fmt.Errorf("organization principals: issuer: %w", err)
	}
	o := options{log: slog.Default()}
	for _, opt := range opts {
		opt(&o)
	}
	hosts := append([]string{issuer.Hostname()}, o.privateHosts...)
	httpClient := o.httpClient
	jwksOptions := oidc.JWKSClientOptions{CacheTTL: keysTTL, Logger: o.log, HTTPClient: httpClient,
		AllowPrivateIPHosts: hosts, RootCAs: o.roots}
	if httpClient == nil {
		httpClient = oidc.NewHostScopedPrivateIPHTTPClient(hosts, oidc.DefaultHTTPTimeout, o.roots)
	} else {
		// A client of the caller's own reaches the issuer wherever it is.
		jwksOptions.AllowPrivateIP = true
	}
	return &Verifier{
		cfg:       cfg,
		discovery: oidc.NewDiscoveryClient(httpClient, keysTTL, o.log),
		jwks:      oidc.NewJWKSClientWithOptions(jwksOptions),
		log:       o.log,
	}, nil
}

// Tools are the tools a principal is served.
func (v *Verifier) Tools() []string { return slices.Clone(v.cfg.Tools) }

// Clients are the configured principal clients, sorted.
func (v *Verifier) Clients() []string {
	out := make([]string, 0, len(v.cfg.Clients))
	for client := range v.cfg.Clients {
		out = append(out, client)
	}
	slices.Sort(out)
	return out
}

// claimed are the claims that route a bearer, read before it is verified.
type claimed struct {
	Issuer          string `json:"iss"`
	Subject         string `json:"sub"`
	AuthorizedParty string `json:"azp"`
}

// Claims reports whether token is one this verifier answers for, from its
// unverified claims: a JWT of the configured issuer whose azp is a
// configured principal client, or whose sub is a Dex client's own, with no
// connector, so no person's. Such a token is verified here and never handed
// to a person's path; any other token is.
func (v *Verifier) Claims(token string) bool {
	var c claimed
	if err := oidc.UnmarshalUnverifiedClaims(token, &c); err != nil {
		return false
	}
	if strings.TrimRight(c.Issuer, "/") != strings.TrimRight(v.cfg.Issuer, "/") {
		return false
	}
	if _, ok := v.cfg.Clients[c.AuthorizedParty]; ok {
		return true
	}
	_, client := clientOfSubject(c.Subject)
	return client
}

// Verify verifies token as an organization principal's: Dex's signature,
// iss, exp and nbf (30 s of skew), aud holding agent-manager's own client,
// azp a configured principal client and sub that client's own subject, so
// that a person who signed in through the principal's client is refused.
// The organization is the one the configuration maps azp to.
func (v *Verifier) Verify(ctx context.Context, token string) (Principal, error) {
	doc, err := v.discovery.Discover(ctx, v.cfg.Issuer)
	if err != nil {
		return Principal{}, &Refusal{Status: http.StatusServiceUnavailable,
			Reason: "the Dex issuer that signs organization principals' tokens could not be asked for its keys; try again shortly", err: err}
	}
	// Audience is checked below, on its own, for its own answer.
	claims, err := oidc.ValidateIDToken(ctx, token, v.jwks, doc.JWKSUri, v.cfg.Issuer, nil)
	switch {
	case errors.Is(err, oidc.ErrJWKSFetchFailed):
		return Principal{}, &Refusal{Status: http.StatusServiceUnavailable,
			Reason: "the Dex issuer that signs organization principals' tokens could not be asked for its keys; try again shortly", err: err}
	case errors.Is(err, oidc.ErrIssuerMismatch):
		return Principal{}, invalid("the token is from another issuer, not "+v.cfg.Issuer, err)
	case errors.Is(err, oidc.ErrTokenExpired):
		return Principal{}, invalid("the token has expired", err)
	case errors.Is(err, oidc.ErrTokenNotValidYet):
		return Principal{}, invalid("the token is not valid yet", err)
	case err != nil:
		return Principal{}, invalid("the token does not verify against the keys of "+v.cfg.Issuer, err)
	}
	if !slices.Contains([]string(claims.Audience), v.cfg.Audience) {
		return Principal{}, invalid(fmt.Sprintf("the token is for another audience, not %s: an organization's principal calls agent-manager with a token for agent-manager's own Dex client", v.cfg.Audience), nil)
	}
	organization, ok := v.cfg.Clients[claims.AuthorizedParty]
	if !ok {
		client := claims.AuthorizedParty
		if client == "" {
			client, _ = clientOfSubject(claims.Subject)
		}
		return Principal{}, forbidden(fmt.Sprintf("the token is client %s's, which is no organization's principal here", orUnknown(client)))
	}
	if claims.Subject != DexClientSubject(claims.AuthorizedParty) || claims.Act != nil {
		return Principal{}, forbidden(fmt.Sprintf("the token is not client %s's own: a person who signed in through an organization principal's client is no principal", claims.AuthorizedParty))
	}
	return Principal{Client: claims.AuthorizedParty, Organization: organization, Expiry: claims.Expiry.Time()}, nil
}

func orUnknown(s string) string {
	if s == "" {
		return "unknown"
	}
	return s
}

// bearer is the request's bearer token, if it has one.
func bearer(r *http.Request) (string, bool) {
	scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	token = strings.TrimSpace(token)
	return token, token != ""
}

// Route hands a request whose bearer is an organization principal's (Claims)
// to principal once the token verifies, with the principal on its context,
// and refuses it otherwise; every other request goes to person unchanged.
func (v *Verifier) Route(person, principal http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, ok := bearer(r)
		if !ok || !v.Claims(token) {
			person.ServeHTTP(w, r)
			return
		}
		p, err := v.Verify(r.Context(), token)
		if err != nil {
			refusal, ok := errors.AsType[*Refusal](err)
			if !ok {
				refusal = invalid("the token does not verify", err)
			}
			v.log.WarnContext(r.Context(), "organization principal refused", "status", refusal.Status, "reason", refusal.Reason, "error", refusal.err, "path", r.URL.Path)
			Refuse(w, refusal)
			return
		}
		v.log.DebugContext(r.Context(), "organization principal", "principal", p.Subject(), "organization", p.Organization, "path", r.URL.Path)
		principal.ServeHTTP(w, r.WithContext(ContextWith(r.Context(), p)))
	})
}

// Refuse answers a refusal as RFC 6750 does: invalid_token with 401,
// insufficient_scope with 403, and no error code with 503.
func Refuse(w http.ResponseWriter, refusal *Refusal) {
	description := strings.NewReplacer(`"`, "'", `\`, "/").Replace(refusal.Reason)
	switch refusal.Status {
	case http.StatusUnauthorized:
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token", error_description="`+description+`"`)
	case http.StatusForbidden:
		w.Header().Set("WWW-Authenticate", `Bearer error="insufficient_scope", error_description="`+description+`"`)
	}
	http.Error(w, refusal.Reason, refusal.Status)
}
