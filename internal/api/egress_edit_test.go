package api

import (
	"testing"

	"github.com/giantswarm/gitops-commit/forge/forgetest"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/giantswarm/agent-manager/internal/organizations"
)

func TestEditEgressPolicyChecksTheOriginalOrigins(t *testing.T) {
	const policyName = "outbound"
	original := []any{map[string]any{"origin": "https://api.example.com"}}
	updated := []any{map[string]any{"origin": "https://new.example.com"}}
	arguments := map[string]any{
		"organization": "payments", "name": policyName,
		"destinations": updated, "expectedDestinations": original,
	}

	t.Run("unchanged live policy", func(t *testing.T) {
		fixture := newOrgFixture(t, egressPolicy(policyName, original[0].(map[string]any)))
		text, failed := fixture.call(t, ToolSetOrganizationEgress, arguments)
		require.False(t, failed, text)
		destinations, _, err := unstructured.NestedSlice(fixture.get(t, egressGVR, orgNS, policyName).Object, "spec", "destinations")
		require.NoError(t, err)
		require.Equal(t, updated, destinations)
	})

	t.Run("deleted policy", func(t *testing.T) {
		fixture := newOrgFixture(t)
		text, failed := fixture.call(t, ToolSetOrganizationEgress, arguments)
		require.True(t, failed, text)
		require.Contains(t, text, "conflict:")
		require.Zero(t, consumerWrites(fixture))
	})

	t.Run("Git is ahead of Flux", func(t *testing.T) {
		live := egressPolicy(policyName, original[0].(map[string]any))
		live.SetLabels(fromGitLabels("payments"))
		git := egressPolicy(policyName, map[string]any{"origin": "https://other.example.com"})
		fixture, remote := commitFixture(t, map[string][]byte{
			paymentsPath + "/egresspolicy-outbound.yaml": gitManifest(t, git),
		}, live)
		text, failed := fixture.call(t, ToolSetOrganizationEgress, map[string]any{
			"organization": "payments", "name": policyName, "mode": "commit",
			"destinations": updated, "expectedDestinations": original,
		})
		require.True(t, failed, text)
		require.Contains(t, text, "conflict:")
		require.Empty(t, remote.PullRequests())
	})

	t.Run("Git advances before cutting the PR branch", func(t *testing.T) {
		file := paymentsPath + "/egresspolicy-outbound.yaml"
		live := egressPolicy(policyName, original[0].(map[string]any))
		live.SetLabels(fromGitLabels("payments"))
		other := gitManifest(t, egressPolicy(policyName, map[string]any{"origin": "https://other.example.com"}))
		remote := &racingRemote{file: file, content: other}
		fixture, forge := commitFixtureWith(t, map[string][]byte{file: gitManifest(t, live)}, func(fake *forgetest.Remote) organizations.GitHubRemote {
			remote.Remote = fake
			return remote
		}, live)

		text, failed := fixture.call(t, ToolSetOrganizationEgress, map[string]any{
			"organization": "payments", "name": policyName, "mode": "commit",
			"destinations": updated, "expectedDestinations": original,
		})
		require.True(t, failed, text)
		require.Contains(t, text, "conflict:")
		require.Empty(t, forge.PullRequests())
		require.Equal(t, other, forge.Files(mcRepo, "main")[file])
	})
}
