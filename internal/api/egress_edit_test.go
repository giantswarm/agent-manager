package api

import (
	"testing"

	"github.com/giantswarm/gitops-commit/forge/forgetest"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/giantswarm/agent-manager/internal/agents"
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

// set_organization_egress_policy and delete_organization_object refuse a
// curated EgressPolicy (the platform's label or agent-platform-operator's
// copy) and one whose destinations carry what the tool cannot write; nothing
// is written.
func TestOrganizationEgressWritesRefuseCuratedAndUnwritablePolicies(t *testing.T) {
	plain := map[string]any{"origin": "https://github.com"}
	provider := map[string]any{"origin": "https://github.com", "authentication": map[string]any{
		"header": "Authorization", "prefix": "Basic ", "credentialProvider": map[string]any{"name": "muster.giantswarm.io", "path": "github/git"},
	}}
	overrides := map[string]any{"origin": "https://gitlab.example.com", "overrides": []any{map[string]any{
		"match":          map[string]any{"path": map[string]any{"prefix": "/api/"}},
		"authentication": map[string]any{"header": "Authorization", "secretKeyRef": map[string]any{"name": "gitlab", "key": "token"}},
	}}}
	for name, tc := range map[string]struct {
		labels map[string]string
		dest   map[string]any
		want   string
	}{
		"operator copy":       {labels: map[string]string{agents.OperatorObjectLabel: "curated"}, dest: plain, want: "agent-platform-operator's"},
		"platform curated":    {labels: map[string]string{agents.CuratedLabel: "true"}, dest: plain, want: "curated by the platform"},
		"credential provider": {dest: provider, want: "from credentialProvider"},
		"overrides":           {dest: overrides, want: "has overrides"},
	} {
		t.Run(name, func(t *testing.T) {
			live := egressPolicy("forge", tc.dest)
			live.SetLabels(tc.labels)
			f := newOrgFixture(t, live)
			text, failed := f.call(t, ToolSetOrganizationEgress, map[string]any{
				"organization": "payments", "name": "forge", "destinations": []any{map[string]any{"origin": "https://example.com"}},
			})
			require.True(t, failed, text)
			require.Contains(t, text, "conflict:")
			require.Contains(t, text, tc.want)
			require.Zero(t, consumerWrites(f))
			if tc.labels != nil {
				text, failed = f.call(t, ToolDeleteOrganizationObject, map[string]any{"organization": "payments", "kind": organizations.KindEgressPolicy, "name": "forge"})
				require.True(t, failed, text)
				require.Contains(t, text, "conflict:")
				require.NotNil(t, f.get(t, egressGVR, orgNS, "forge"))
			}
		})
	}
}
