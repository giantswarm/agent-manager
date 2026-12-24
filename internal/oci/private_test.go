package oci

import (
	"encoding/base64"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// privateServer is a TLS registry whose handler sees every request behind
// Basic auth, and the files that reach it.
func privateServer(t *testing.T, handler http.HandlerFunc) (Reference, PrivateRegistryFiles) {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if user, pass, ok := r.BasicAuth(); !ok || user != "puller" || pass != "fixture" {
			w.Header().Set("Www-Authenticate", `Basic realm="registry"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		handler(w, r)
	}))
	t.Cleanup(srv.Close)
	ref := Reference{Host: strings.TrimPrefix(srv.URL, "https://"), Repository: "a/b"}
	dir := t.TempDir()
	files := PrivateRegistryFiles{DockerConfig: filepath.Join(dir, "config.json"), CA: filepath.Join(dir, "ca.crt")}
	require.NoError(t, os.WriteFile(files.CA, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600))
	auth := base64.StdEncoding.EncodeToString([]byte("puller:fixture"))
	require.NoError(t, os.WriteFile(files.DockerConfig, []byte(`{"auths":{"`+ref.Host+`":{"auth":"`+auth+`"},"other.example.com":{"auth":"`+auth+`"}}}`), 0o600))
	return ref, files
}

// elsewhere is another host, counting what reaches it and refusing any
// credentials.
func elsewhere(t *testing.T) (string, *int) {
	t.Helper()
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		assert.Empty(t, r.Header.Get("Authorization"), "no credentials reach another host")
		_, _ = w.Write([]byte(`{"tags":["2"]}`))
	}))
	t.Cleanup(srv.Close)
	return srv.URL, &hits
}

// The operator's registry may be private; what it points to may not.
func TestPrivateRegistryFollowsToPublicAddressesOnly(t *testing.T) {
	other, hits := elsewhere(t)
	other = strings.Replace(other, "127.0.0.1", "localhost", 1)
	for name, handler := range map[string]http.HandlerFunc{
		"redirect": func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, other+"/x?sig=signature", http.StatusFound)
		},
		"pagination link": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Link", `<`+other+`/x>; rel="next"`)
			_, _ = w.Write([]byte(`{"tags":["1"]}`))
		},
	} {
		t.Run(name, func(t *testing.T) {
			ref, files := privateServer(t, handler)
			reg, err := NewPrivateRegistry(ref, files)
			require.NoError(t, err)
			_, err = reg.ListTags(t.Context(), ref)
			require.ErrorIs(t, err, ErrHostNotAllowed)
			assert.NotContains(t, err.Error(), "signature")
			assert.NotContains(t, strings.ReplaceAll(err.Error(), ref.Host, ""), "127.0.0.1", "what the name resolves to is not told")
			assert.Zero(t, *hits)
		})
	}
}

// Another host that may be asked gets neither the credentials, on the same
// address with another port included, nor trust through the registry's CA.
func TestPrivateRegistryKeepsCredentialsAndCAToItsHost(t *testing.T) {
	other, hits := elsewhere(t)
	target := other
	ref, files := privateServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("n") != "" && strings.HasPrefix(r.URL.Path, "/v2/a/b/") {
			http.Redirect(w, r, target+"/x", http.StatusFound)
			return
		}
		w.Header().Set("Link", `<`+target+`/x>; rel="next"`)
		_, _ = w.Write([]byte(`{"tags":["1"]}`))
	})
	reg, err := NewPrivateRegistry(ref, files)
	require.NoError(t, err)
	// The test's other host is on loopback, which the client refuses.
	ot := reg.http.Transport.(originTransport)
	ot.other = http.DefaultTransport
	reg.http.Transport = ot

	tags, err := reg.ListTags(t.Context(), ref)
	require.NoError(t, err)
	assert.Equal(t, []string{"2"}, tags)
	assert.Equal(t, 1, *hits, "the redirect is followed without the credentials")

	// A pagination link is a request of its own.
	resp, err := reg.request(t.Context(), ref, http.MethodGet, other+"/x", "", "Basic secret")
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	assert.Equal(t, 2, *hits)

	// Every httptest TLS server has the same certificate, so the CA would
	// verify this one if it were trusted for it.
	tlsElsewhere := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(tlsElsewhere.Close)
	target = tlsElsewhere.URL + "/blob?sig=signature&path="
	_, err = reg.ListTags(t.Context(), ref)
	require.ErrorContains(t, err, "x509")
	assert.ErrorContains(t, err, "redirected to "+strings.TrimPrefix(tlsElsewhere.URL, "https://"))
	assert.NotContains(t, err.Error(), "signature", "a redirect's URL may be signed")
}

func TestPrivateRegistryNamesWhatIsWrongWithItsFiles(t *testing.T) {
	ref, files := privateServer(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"tags":["1"]}`)) })
	empty := filepath.Join(t.TempDir(), "empty")
	require.NoError(t, os.WriteFile(empty, []byte("x"), 0o600))
	for name, tc := range map[string]struct {
		ref   Reference
		files PrivateRegistryFiles
		want  string
	}{
		"no CA file":              {ref, PrivateRegistryFiles{CA: files.CA + ".absent"}, "read registry CA"},
		"no certificate":          {ref, PrivateRegistryFiles{CA: empty}, "holds no PEM certificate"},
		"no credentials file":     {ref, PrivateRegistryFiles{DockerConfig: files.DockerConfig + ".absent"}, "read registry config"},
		"no credentials for host": {Reference{Host: "registry.example.com", Repository: "a/b"}, files, "has no credentials for registry.example.com"},
	} {
		_, err := NewPrivateRegistry(tc.ref, tc.files)
		assert.ErrorContains(t, err, tc.want, name)
	}

	reg, err := NewPrivateRegistry(ref, PrivateRegistryFiles{CA: files.CA})
	require.NoError(t, err)
	_, err = reg.ListTags(t.Context(), ref)
	require.ErrorContains(t, err, "there are no credentials for "+ref.Host, "without credentials")

	// A registry a user names stays on public addresses, this one's too.
	_, err = NewPublicRegistry(nil).ListTags(t.Context(), Reference{Host: strings.Replace(ref.Host, "127.0.0.1", "localhost", 1), Repository: "a/b"})
	require.ErrorIs(t, err, ErrHostNotAllowed)
}
