package organizations

import (
	"testing"

	"github.com/giantswarm/gitops-commit/provenance"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kubefake "k8s.io/client-go/kubernetes/fake"
)

// The agent tools find an organization's content path where the organization
// tools write its contents: the organizations repository and branch, and
// <content prefix>/<organization>, the organization that the namespace's label
// names. None for a namespace of no organization, and none without the
// organizations commit mode.
func TestContentLocationIsTheOrganizationsContentPath(t *testing.T) {
	finder := NewNamespaces(kubefake.NewClientset(
		orgNamespace("agents-payments-x7k2q", "payments"),
		orgNamespace("agents-unnamed-a1b2c", ""),
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "org-acme", Labels: map[string]string{"giantswarm.io/organization": "acme"}}},
	), nil, "kagent")
	commit, err := NewCommitConfig(func(string) (GitHubRemote, error) { return nil, nil }, "giantswarm/gazelle-config", "main", "management-clusters/gazelle/organizations", "")
	require.NoError(t, err)
	svc := &Service{cfg: Config{Namespaces: finder, Commit: commit}}

	org, ok, err := svc.ContentLocation(t.Context(), "agents-payments-x7k2q")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, provenance.Location{Repository: provenance.Repository{Owner: "giantswarm", Name: "gazelle-config"}, Branch: "main", Directory: "agent-platform/organizations/payments"}, org.Content)

	for _, ns := range []string{"agents-unnamed-a1b2c", "org-acme", "kagent", "missing"} {
		_, ok, err = svc.ContentLocation(t.Context(), ns)
		require.NoError(t, err)
		assert.False(t, ok, ns)
	}

	svc.cfg.Commit = nil
	_, ok, err = svc.ContentLocation(t.Context(), "agents-payments-x7k2q")
	require.NoError(t, err)
	assert.False(t, ok, "without the organizations commit mode")
}
