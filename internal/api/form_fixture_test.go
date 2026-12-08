package api

import (
	"testing"

	"github.com/giantswarm/gitops-commit/commit"

	"k8s.io/apimachinery/pkg/runtime"

	"github.com/giantswarm/agent-manager/internal/organizations"
)

// newFormOrgFixture is newOrgFixture without credential-api: the credential
// form takes the value (a synthetic UI URL and an isolated operation store).
func newFormOrgFixture(t *testing.T, objs ...runtime.Object) *orgFixture {
	t.Helper()
	return newFormOrgFixtureWith(t, nil, objs...)
}

// newFormOrgFixtureWith is newOrgFixtureWith on the credential form.
func newFormOrgFixtureWith(t *testing.T, configure func(*organizations.Config), objs ...runtime.Object) *orgFixture {
	t.Helper()
	return newOrgFixtureWith(t, func(cfg *organizations.Config) {
		cfg.CredentialAPI = nil
		cfg.CredentialUIURL = "https://portal.example.com/credentials?operation={operation}" // #nosec G101 -- a synthetic UI URL
		cfg.CredentialOperations = organizations.NewCredentialOperations(operationMaps(t))
		if configure != nil {
			configure(cfg)
		}
	}, objs...)
}

// commitFormFixture is commitFixture on the credential form.
func commitFormFixture(t *testing.T, base map[string][]byte, objs ...runtime.Object) (*orgFixture, *commit.Fake) {
	t.Helper()
	return commitFormFixtureWith(t, base, nil, objs...)
}

// commitFormFixtureWith is commitFixtureWith on the credential form.
func commitFormFixtureWith(t *testing.T, base map[string][]byte, wrap func(*commit.Fake) organizations.GitHubRemote, objs ...runtime.Object) (*orgFixture, *commit.Fake) {
	t.Helper()
	return commitFixtureOn(t, newFormOrgFixtureWith, base, wrap, objs...)
}
