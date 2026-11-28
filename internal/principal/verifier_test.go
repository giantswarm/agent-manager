package principal_test

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/agent-manager/internal/principal"
	"github.com/giantswarm/agent-manager/internal/principal/principaltest"
)

const (
	audience  = "agent-manager"
	client    = "bumblebee-principal"
	otherOrgs = "payments-principal"
)

// verifier verifies d's tokens for agent-manager's audience, with two
// principals configured.
func verifier(t *testing.T, d *principaltest.Dex) *principal.Verifier {
	t.Helper()
	v, err := principal.NewVerifier(principal.Config{
		Issuer: d.URL, Audience: audience,
		Clients: map[string]string{client: "bumblebee", otherOrgs: "payments"},
		Tools:   []string{"list_organization_members"},
	}, principal.WithHTTPClient(d.Client()), principal.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))
	require.NoError(t, err)
	return v
}

func TestVerifyAcceptsThePrincipalsOwnToken(t *testing.T) {
	d := principaltest.NewDex(t)
	p, err := verifier(t, d).Verify(t.Context(), d.Sign(t, d.Claims(client, audience)))
	require.NoError(t, err)
	assert.Equal(t, client, p.Client)
	assert.Equal(t, "bumblebee", p.Organization, "the organization comes from the configuration")
	assert.Equal(t, "client:bumblebee-principal", p.Subject())
	assert.WithinDuration(t, time.Now().Add(10*time.Minute), p.Expiry, time.Minute)
}

// Every token a principal's route may not serve is refused with its own
// answer: 401 for one that does not verify, 403 for one that is no
// principal's own, 503 when Dex cannot be asked.
func TestVerifyRefuses(t *testing.T) {
	d := principaltest.NewDex(t)
	otherKey := principaltest.Key(t)
	for name, tc := range map[string]struct {
		token  func() string
		status int
		reason string
	}{
		"a token for another audience": {func() string {
			c := d.Claims(client, audience)
			c["aud"] = []string{"forge-pro", client}
			return d.Sign(t, c)
		}, http.StatusUnauthorized, "another audience, not agent-manager"},
		"muster's inbound principal token, for the principal's client alone": {func() string {
			c := d.Claims(client, audience)
			c["aud"] = client
			delete(c, "azp")
			return d.Sign(t, c)
		}, http.StatusUnauthorized, "another audience"},
		"an azp no organization's principal": {func() string {
			return d.Sign(t, d.Claims("forge-devctl", audience))
		}, http.StatusForbidden, "client forge-devctl's, which is no organization's principal"},
		"agent-manager's own client token": {func() string {
			c := d.Claims(audience, audience)
			c["aud"] = audience
			delete(c, "azp")
			return d.Sign(t, c)
		}, http.StatusForbidden, "client agent-manager's, which is no organization's principal"},
		"a person who signed in through the principal's client": {func() string {
			c := d.Claims(client, audience)
			c["sub"] = principaltest.PersonSubject("alice", "ldap")
			c["email"] = "alice@example.com"
			return d.Sign(t, c)
		}, http.StatusForbidden, "not client bumblebee-principal's own"},
		"another principal's subject": {func() string {
			c := d.Claims(client, audience)
			c["sub"] = principal.DexClientSubject(otherOrgs)
			return d.Sign(t, c)
		}, http.StatusForbidden, "not client bumblebee-principal's own"},
		"a delegated token": {func() string {
			c := d.Claims(client, audience)
			c["act"] = map[string]any{"sub": "someone"}
			return d.Sign(t, c)
		}, http.StatusForbidden, "not client bumblebee-principal's own"},
		"an expired token": {func() string {
			c := d.Claims(client, audience)
			c["exp"] = time.Now().Add(-time.Minute).Unix()
			return d.Sign(t, c)
		}, http.StatusUnauthorized, "expired"},
		"a token not valid yet": {func() string {
			c := d.Claims(client, audience)
			c["nbf"] = time.Now().Add(5 * time.Minute).Unix()
			return d.Sign(t, c)
		}, http.StatusUnauthorized, "not valid yet"},
		"another issuer": {func() string {
			c := d.Claims(client, audience)
			c["iss"] = "https://dex.example.com"
			return d.Sign(t, c)
		}, http.StatusUnauthorized, "another issuer"},
		"a signature by another key": {func() string {
			return principaltest.SignWith(t, otherKey, d.Claims(client, audience))
		}, http.StatusUnauthorized, "does not verify"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := verifier(t, d).Verify(t.Context(), tc.token())
			refusal, ok := errors.AsType[*principal.Refusal](err)
			require.True(t, ok, "%v", err)
			assert.Equal(t, tc.status, refusal.Status)
			assert.Contains(t, refusal.Reason, tc.reason)
		})
	}

	t.Run("Dex not answering", func(t *testing.T) {
		v := verifier(t, d)
		d.SetDown(true)
		t.Cleanup(func() { d.SetDown(false) })
		_, err := v.Verify(t.Context(), d.Sign(t, d.Claims(client, audience)))
		refusal, ok := errors.AsType[*principal.Refusal](err)
		require.True(t, ok, "%v", err)
		assert.Equal(t, http.StatusServiceUnavailable, refusal.Status)
	})
}

// A token is a principal's to verify when the configured issuer signed it
// for a principal client, or for any client's own identity; a person's
// token and another issuer's are left to the person's path.
func TestClaims(t *testing.T) {
	d := principaltest.NewDex(t)
	v := verifier(t, d)
	assert.True(t, v.Claims(d.Sign(t, d.Claims(client, audience))))
	assert.True(t, v.Claims(d.Sign(t, d.Claims("forge-devctl", audience))), "any Dex client's own token")

	person := d.Claims("muster", audience)
	person["sub"] = principaltest.PersonSubject("alice", "ldap")
	assert.False(t, v.Claims(d.Sign(t, person)), "a person's token through another client")

	throughPrincipal := d.Claims(client, audience)
	throughPrincipal["sub"] = principaltest.PersonSubject("alice", "ldap")
	assert.True(t, v.Claims(d.Sign(t, throughPrincipal)), "a person through a principal's client is refused here, not served as a person")

	other := d.Claims(client, audience)
	other["iss"] = "https://identity.example.com"
	assert.False(t, v.Claims(d.Sign(t, other)), "another issuer's token")
	assert.False(t, v.Claims("opaque-access-token"))
}

func TestRoute(t *testing.T) {
	d := principaltest.NewDex(t)
	v := verifier(t, d)
	var reached string
	var got principal.Principal
	person := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached = "person"
		_, isPrincipal := principal.FromContext(r.Context())
		assert.False(t, isPrincipal)
	})
	served := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached = "principal"
		got, _ = principal.FromContext(r.Context())
	})
	h := v.Route(person, served)
	do := func(token string) *httptest.ResponseRecorder {
		reached = ""
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/mcp", nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	do(d.Sign(t, d.Claims(client, audience)))
	assert.Equal(t, "principal", reached)
	assert.Equal(t, "bumblebee", got.Organization)

	do("")
	assert.Equal(t, "person", reached, "no bearer: the person's path answers")
	do("opaque-access-token")
	assert.Equal(t, "person", reached, "this server's own access token: the person's path")

	wrongAudience := d.Claims(client, audience)
	wrongAudience["aud"] = []string{"forge-pro", client}
	rec := do(d.Sign(t, wrongAudience))
	assert.Empty(t, reached, "refused before anything is served")
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
	assert.Contains(t, rec.Header().Get("WWW-Authenticate"), `error="invalid_token"`)

	rec = do(d.Sign(t, d.Claims("forge-devctl", audience)))
	assert.Empty(t, reached)
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Contains(t, rec.Header().Get("WWW-Authenticate"), `error="insufficient_scope"`)
	assert.Contains(t, rec.Body.String(), "no organization's principal")
}

func TestConfig(t *testing.T) {
	clients, err := principal.ParseClients(" bumblebee-principal=bumblebee , payments-principal=payments,")
	require.NoError(t, err)
	assert.Equal(t, map[string]string{client: "bumblebee", otherOrgs: "payments"}, clients)
	for _, bad := range []string{"bumblebee-principal", "=bumblebee", "a=b,a=c"} {
		_, err := principal.ParseClients(bad)
		assert.Error(t, err, bad)
	}
	assert.Equal(t, []string{"a", "b"}, principal.ParseList(" a, b,,a "))

	valid := principal.Config{Issuer: "https://dex.example.com", Audience: audience, Clients: map[string]string{client: "bumblebee"}, Tools: []string{"t"}}
	require.NoError(t, valid.Validate())
	for name, mutate := range map[string]func(*principal.Config){
		"no issuer":                  func(c *principal.Config) { c.Issuer = "" },
		"no audience":                func(c *principal.Config) { c.Audience = "" },
		"no client":                  func(c *principal.Config) { c.Clients = nil },
		"the audience as a client":   func(c *principal.Config) { c.Clients = map[string]string{audience: "bumblebee"} },
		"no organization name":       func(c *principal.Config) { c.Clients = map[string]string{client: "Bumble Bee"} },
		"no tool served a principal": func(c *principal.Config) { c.Tools = nil },
	} {
		c := valid
		mutate(&c)
		assert.Error(t, c.Validate(), name)
	}
	_, err = principal.NewVerifier(principal.Config{Issuer: "http://dex.example.com", Audience: audience, Clients: map[string]string{client: "bumblebee"}, Tools: []string{"t"}})
	assert.Error(t, err, "the issuer must be https")
}
