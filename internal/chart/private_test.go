package chart

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/agent-manager/internal/oci"
	"github.com/giantswarm/agent-manager/internal/oci/ocitest"
)

// The chart's versions and schema come from a registry with a private CA and
// credentials, on a Basic and on a Bearer challenge; a failure is in Info and
// the embedded chart validates; a Secret that arrives later needs no restart.
func TestResolverReadsAPrivateRegistry(t *testing.T) {
	for name, basic := range map[string]bool{"basic": true, "bearer": false} {
		t.Run(name, func(t *testing.T) {
			f := ocitest.NewTLS(t, "charts/agent")
			f.Files["2.8.0"] = map[string]string{"Chart.yaml": "apiVersion: v2\nname: agent\nversion: 2.8.0\n", "values.schema.json": `{"type":"object"}`}
			f.Tags = []string{"2.7.0", "2.8.0"}
			f.Credentials = &oci.Basic{Username: "puller", Password: "fixture"}
			f.BasicChallenge = basic
			dir := t.TempDir()
			write := func(name, content string) string {
				p := filepath.Join(dir, name)
				require.NoError(t, os.WriteFile(p, []byte(content), 0o600)) // #nosec G703 -- a fixture in the test's own directory
				return p
			}
			good := oci.PrivateRegistryFiles{
				CA:           write("ca.crt", string(f.CA())),
				DockerConfig: write("config.json", `{"auths":{"`+f.Host()+`":{"username":"puller","password":"fixture"}}}`),
			}
			resolver := func(files oci.PrivateRegistryFiles) *Resolver {
				r, err := NewResolver("oci://"+f.Host()+"/"+f.Repo, "2.x", time.Hour, nil, nil, WithPrivateRegistry(files))
				require.NoError(t, err)
				return r
			}

			info := resolver(good).Info(t.Context())
			assert.Empty(t, info.Error)
			assert.Equal(t, "2.8.0", info.LatestVersion)
			assert.Equal(t, "2.8.0", info.SchemaVersion)
			assert.Equal(t, SourceRegistry, info.SchemaSource)

			for name, tc := range map[string]struct {
				files oci.PrivateRegistryFiles
				want  string
			}{
				"no settings":       {oci.PrivateRegistryFiles{}, "x509"},
				"wrong CA":          {oci.PrivateRegistryFiles{CA: write("wrong.crt", otherCA(t)), DockerConfig: good.DockerConfig}, "x509"},
				"no credentials":    {oci.PrivateRegistryFiles{CA: good.CA}, "401"},
				"wrong credentials": {oci.PrivateRegistryFiles{CA: good.CA, DockerConfig: write("wrong.json", `{"auths":{"`+f.Host()+`":{"username":"puller","password":"wrong-fixture"}}}`)}, "401"},
			} {
				info := resolver(tc.files).Info(t.Context())
				assert.Contains(t, info.Error, tc.want, name)
				assert.NotContains(t, info.Error, "wrong-fixture", name)
				assert.Equal(t, SourceEmbedded, info.SchemaSource, name)
			}

			late := oci.PrivateRegistryFiles{CA: good.CA, DockerConfig: filepath.Join(dir, "late.json")}
			r := resolver(late)
			assert.Contains(t, r.Info(t.Context()).Error, "read registry config")
			raw, err := os.ReadFile(good.DockerConfig)
			require.NoError(t, err)
			write("late.json", string(raw))
			r.fetched = time.Time{}
			info = r.Info(t.Context())
			assert.Empty(t, info.Error)
			assert.Equal(t, SourceRegistry, info.SchemaSource)
		})
	}
}

// otherCA is a CA that signed nothing here.
func otherCA(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}
