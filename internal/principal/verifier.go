package principal

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
	"syscall"

	"github.com/giantswarm/mcp-oauth/providers/oidc"
	oauthserver "github.com/giantswarm/mcp-oauth/server"
)

// Refusal is a principal token agent-manager does not serve, with the HTTP
// answer it gets.
type Refusal struct {
	// Status is 401 for a token that does not verify, 403 for a verified
	// token that is no principal's own, 503 when Dex does not answer and 500
	// when the configuration does not let agent-manager fetch Dex's keys.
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
	validator *oauthserver.OIDCValidator
	log       *slog.Logger
}

// Option configures NewVerifier.
type Option func(*options)

type options struct {
	keys oauthserver.TrustedIssuer
	log  *slog.Logger
}

// WithKeys fetches the issuer's signing keys as keys says: its JwksURL,
// AllowPrivateIPJWKS, AllowPrivateIPJWKSHosts and RootCAs. Give it the
// trusted issuer entry people's tokens of the same Dex are validated with,
// so both paths reach Dex with one address policy and one CA. Its Issuer,
// audiences and claim rules are not used.
func WithKeys(keys oauthserver.TrustedIssuer) Option {
	return func(o *options) { o.keys = keys }
}

// WithLogger logs refusals to log.
func WithLogger(log *slog.Logger) Option {
	return func(o *options) { o.log = log }
}

// NewVerifier validates cfg and builds its verifier. The token is validated
// by mcp-oauth's trusted-issuer validator, the one people's tokens of a
// trusted issuer go through, with the key source WithKeys gives; without it,
// the keys are Dex's <issuer>/keys behind mcp-oauth's SSRF guard.
func NewVerifier(cfg Config, opts ...Option) (*Verifier, error) {
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("organization principals: %w", err)
	}
	if err := oidc.ValidateIssuerURL(cfg.Issuer); err != nil {
		return nil, fmt.Errorf("organization principals: issuer: %w", err)
	}
	o := options{log: slog.Default()}
	for _, opt := range opts {
		opt(&o)
	}
	jwksURL := o.keys.JwksURL
	if jwksURL == "" {
		jwksURL = strings.TrimRight(cfg.Issuer, "/") + "/keys"
	}
	// Audiences stay unset: aud is checked after the signature, on its own,
	// for its own answer.
	validator, err := oauthserver.NewOIDCValidator([]oauthserver.TrustedIssuer{{
		Issuer:                  cfg.Issuer,
		JwksURL:                 jwksURL,
		AllowPrivateIPJWKS:      o.keys.AllowPrivateIPJWKS, //nolint:staticcheck // carries the person path's own entry through unchanged
		AllowPrivateIPJWKSHosts: o.keys.AllowPrivateIPJWKSHosts,
		RootCAs:                 o.keys.RootCAs,
	}})
	if err != nil {
		return nil, fmt.Errorf("organization principals: %w", err)
	}
	return &Verifier{cfg: cfg, validator: validator, log: o.log}, nil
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
	identity, err := v.validator.Validate(ctx, token, nil)
	switch {
	case errors.Is(err, oidc.ErrJWKSFetchFailed) && transient(err):
		return Principal{}, &Refusal{Status: http.StatusServiceUnavailable,
			Reason: "the Dex issuer that signs organization principals' tokens did not answer for its keys; try again shortly", err: err}
	case errors.Is(err, oidc.ErrJWKSFetchFailed):
		return Principal{}, &Refusal{Status: http.StatusInternalServerError,
			Reason: "agent-manager may not fetch the keys of " + v.cfg.Issuer + " as configured (address policy, CA or JWKS URL); retrying does not help until its configuration changes", err: err}
	case errors.Is(err, oauthserver.ErrIssuerNotTrusted), errors.Is(err, oidc.ErrIssuerMismatch):
		return Principal{}, invalid("the token is from another issuer, not "+v.cfg.Issuer, err)
	case errors.Is(err, oidc.ErrTokenExpired):
		return Principal{}, invalid("the token has expired", err)
	case errors.Is(err, oidc.ErrTokenNotValidYet):
		return Principal{}, invalid("the token is not valid yet", err)
	case err != nil:
		return Principal{}, invalid("the token does not verify against the keys of "+v.cfg.Issuer, err)
	}
	claims := identity.Claims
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

// transient reports whether a key fetch failed because Dex did not answer
// (a 5xx or 429, a refused or reset connection, a timeout, a name lookup that
// may resolve later), which a retry may get past. Anything else, such as an
// address the policy refuses, a certificate the CA does not sign or a 404, is
// configuration.
func transient(err error) bool {
	if status, ok := errors.AsType[*oidc.JWKSStatusError](err); ok {
		return status.StatusCode >= http.StatusInternalServerError || status.StatusCode == http.StatusTooManyRequests
	}
	if errors.Is(err, oidc.ErrRestrictedAddress) {
		return false
	}
	if dns, ok := errors.AsType[*net.DNSError](err); ok {
		return !dns.IsNotFound
	}
	if netErr, ok := errors.AsType[net.Error](err); ok && netErr.Timeout() {
		return true
	}
	return errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.ErrUnexpectedEOF)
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
			// A token that does not verify is anyone's to send, unauthenticated
			// and not rate limited here: it is logged at debug level only.
			level := slog.LevelWarn
			if refusal.Status == http.StatusUnauthorized {
				level = slog.LevelDebug
			}
			v.log.Log(r.Context(), level, "organization principal refused", "status", refusal.Status, "reason", refusal.Reason, "error", refusal.err, "path", r.URL.Path)
			Refuse(w, refusal)
			return
		}
		v.log.DebugContext(r.Context(), "organization principal", "principal", p.Subject(), "organization", p.Organization, "path", r.URL.Path)
		principal.ServeHTTP(w, r.WithContext(ContextWith(r.Context(), p)))
	})
}

// Refuse answers a refusal as RFC 6750 does: invalid_token with 401,
// insufficient_scope with 403, and no error code with 500 or 503.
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
