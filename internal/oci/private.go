package oci

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"
	"os"
	"time"
)

// PrivateRegistryFiles are the files of the registry the operator configures:
// mounted Secrets, each optional.
type PrivateRegistryFiles struct {
	// DockerConfig is a Docker config file with the registry's credentials
	// (LoadDockerConfig).
	DockerConfig string
	// CA is a PEM bundle the registry's certificate chains to, trusted
	// beside the system's.
	CA string
}

// NewPrivateRegistry builds the client of the one registry the operator
// configures, ref's, which may be on a private address. The CA and the
// credentials are for its own origin only: any other origin it points to (a
// redirect to blob storage, a token realm, a pagination link) is asked with
// the system's CAs, without credentials, and on public addresses only, as a
// registry a user names is.
func NewPrivateRegistry(ref Reference, files PrivateRegistryFiles) (*Registry, error) {
	own := http.DefaultTransport.(*http.Transport).Clone()
	if files.CA != "" {
		pool, err := caPool(files.CA)
		if err != nil {
			return nil, err
		}
		own.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	}
	const timeout = 60 * time.Second
	r := NewRegistry(&http.Client{Timeout: timeout, Transport: originTransport{ref: ref, own: own, other: PublicClient(timeout).Transport}})
	if files.DockerConfig != "" {
		creds, err := LoadDockerConfig(files.DockerConfig)
		if err != nil {
			return nil, err
		}
		b, ok := creds[ref.Host]
		if !ok {
			return nil, fmt.Errorf("registry config %s has no credentials for %s", files.DockerConfig, ref.Host)
		}
		r.WithCredentials(map[string]Basic{ref.Host: b})
	}
	return r, nil
}

func caPool(path string) (*x509.CertPool, error) {
	pem, err := os.ReadFile(path) // #nosec G304 -- the operator's mounted Secret
	if err != nil {
		return nil, fmt.Errorf("read registry CA: %w", err)
	}
	pool, err := x509.SystemCertPool()
	if err != nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("registry CA %s holds no PEM certificate", path)
	}
	return pool, nil
}

// originTransport sends the requests to ref's origin through own and every
// other one through other.
type originTransport struct {
	ref        Reference
	own, other http.RoundTripper
}

func (t originTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.ref.owns(req.URL) {
		return t.own.RoundTrip(req)
	}
	return t.other.RoundTrip(req)
}
