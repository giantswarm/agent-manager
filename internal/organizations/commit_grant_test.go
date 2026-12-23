package organizations

import (
	"net/http"
	"testing"

	"github.com/giantswarm/gitops-commit/forge/forgetest"

	"github.com/giantswarm/gitops-commit/forge"
	"github.com/giantswarm/gitops-commit/provenance"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/agent-manager/internal/agents"
)

func TestOrganizationCommitGitHubRefusals(t *testing.T) {
	for _, operation := range []string{forge.OpCreateBranch, forge.OpReadFile, forge.OpCommit, forge.OpOpenPullRequest} {
		for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
			t.Run(operation+"/"+http.StatusText(status), func(t *testing.T) {
				repository := forge.Repository{Owner: "acme", Name: "config"}
				remote := forgetest.NewRemote()
				remote.AddBranch(repository, "main", map[string][]byte{})
				remote.Fail = map[string]error{operation: &forge.AuthError{Op: operation, Status: status}}
				location := provenance.Location{Repository: repository, Branch: "main"}
				writer := &orgCommit{
					cfg:    &CommitConfig{Objects: location},
					remote: remote,
					gh:     &agents.GitHubUserAccessToken{App: "agent-manager"},
				}
				_, err := writer.land(t.Context(), []forge.Change{{Location: location, Files: map[string][]byte{"organization.yaml": []byte("kind: Organization\n")}}}, []string{"organization.yaml"}, nil, nil, "change", "Change organization", "Change organization")
				if status == http.StatusUnauthorized {
					var required *agents.GrantRequiredError
					require.ErrorAs(t, err, &required)
					require.Equal(t, []string{"agent-manager"}, required.Apps)
				} else {
					require.ErrorIs(t, err, agents.ErrForbidden)
				}
				require.Empty(t, remote.PullRequests())
			})
		}
	}
}
