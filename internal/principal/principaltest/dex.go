// Package principaltest is a fake Dex issuer for the organization principal
// tests: discovery and a JWKS over TLS, and the tokens Dex would sign. No
// real Dex and no person's token is involved.
package principaltest

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	oauthserver "github.com/giantswarm/mcp-oauth/server"
	"github.com/go-jose/go-jose/v4"
	josejwt "github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/agent-manager/internal/principal"
)

// Dex is a fake Dex issuer at URL.
type Dex struct {
	URL string
	srv *httptest.Server
	key *rsa.PrivateKey
	// down makes discovery and the JWKS answer 503.
	down atomic.Bool
}

// NewDex starts a fake Dex, closed when the test ends.
func NewDex(t *testing.T) *Dex {
	t.Helper()
	d := &Dex{key: Key(t)}
	d.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if d.down.Load() {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]string{
				"issuer": d.URL, "jwks_uri": d.URL + "/keys",
				"authorization_endpoint": d.URL + "/auth", "token_endpoint": d.URL + "/token",
			})
		case "/keys":
			_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{
				{Key: &d.key.PublicKey, KeyID: "k1", Algorithm: string(jose.RS256), Use: "sig"},
			}})
		default:
			http.NotFound(w, r)
		}
	}))
	d.URL = d.srv.URL
	t.Cleanup(d.srv.Close)
	return d
}

// Keys is the key source of a trusted issuer entry for the fake, as an
// in-cluster Dex is configured: its JWKS at <issuer>/keys, reached by
// mcp-oauth's own JWKS client with every address allowed (the fake listens
// on loopback) and the fake's certificate as the only root.
func (d *Dex) Keys() oauthserver.TrustedIssuer {
	// The fake listens on loopback, which only the deprecated switch reaches.
	return oauthserver.TrustedIssuer{Issuer: d.URL, JwksURL: d.URL + "/keys", AllowPrivateIPJWKS: true, RootCAs: d.RootCAs()} //nolint:staticcheck // see above
}

// RootCAs trusts the fake's certificate alone.
func (d *Dex) RootCAs() *x509.CertPool {
	roots := x509.NewCertPool()
	roots.AddCert(d.srv.Certificate())
	return roots
}

// Close stops the fake: its address refuses connections.
func (d *Dex) Close() { d.srv.Close() }

// SetDown makes Dex stop (true) or start (false) answering.
func (d *Dex) SetDown(down bool) { d.down.Store(down) }

// Claims are the claims of the token Dex issues client for audience with
// client_credentials when audience lists client in trustedPeers: aud holds
// both, azp is client, sub is client's own.
func (d *Dex) Claims(client, audience string) map[string]any {
	now := time.Now()
	return map[string]any{
		"iss": d.URL, "aud": []string{audience, client}, "azp": client,
		"sub": principal.DexClientSubject(client), "iat": now.Unix(), "exp": now.Add(10 * time.Minute).Unix(),
	}
}

// Sign signs claims with Dex's key.
func (d *Dex) Sign(t *testing.T, claims map[string]any) string {
	t.Helper()
	return SignWith(t, d.key, claims)
}

// Key is a fresh RSA key.
func Key(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	return key
}

// SignWith signs claims with key under Dex's kid: a counterfeit when key is not
// Dex's.
func SignWith(t *testing.T, key *rsa.PrivateKey, claims map[string]any) string {
	t.Helper()
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key},
		(&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", "k1"))
	require.NoError(t, err)
	token, err := josejwt.Signed(signer).Claims(claims).Serialize()
	require.NoError(t, err)
	return token
}

// PersonSubject is the sub of a person who signed in to Dex through
// connector: user_id and conn_id.
func PersonSubject(user, connector string) string {
	raw := append(binary.AppendUvarint([]byte{0x0a}, uint64(len(user))), user...)
	raw = append(binary.AppendUvarint(append(raw, 0x12), uint64(len(connector))), connector...)
	return base64.RawURLEncoding.EncodeToString(raw)
}
