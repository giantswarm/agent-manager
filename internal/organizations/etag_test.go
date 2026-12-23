package organizations

import (
	"testing"

	apov1alpha1 "github.com/giantswarm/agent-platform-operator/api/v1alpha1"
	toolkitk8s "github.com/giantswarm/mcp-toolkit/k8s"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestOrganizationETag(t *testing.T) {
	org := &unstructured.Unstructured{Object: map[string]any{"metadata": map[string]any{"name": "payments", "uid": "uid-1", "generation": int64(3)}}}
	plain := organizationETag(org)
	require.Equal(t, toolkitk8s.ETag(org), plain, "an organization without a display name has the plain etag")
	org.SetAnnotations(map[string]string{apov1alpha1.DisplayNameAnnotation: "Payments"})
	require.NotEqual(t, plain, organizationETag(org), "a rename changes the etag")
}

func TestBindingETagChangesWithItsSubjects(t *testing.T) {
	binding := &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"name": "organization-editors", "uid": "uid-1"},
		"subjects": []any{map[string]any{"kind": "Group", "name": "payments-team"}},
	}}
	one := bindingETag(binding)
	require.Equal(t, one, bindingETag(binding.DeepCopy()))
	binding.Object["subjects"] = append(binding.Object["subjects"].([]any), map[string]any{"kind": "Group", "name": "auditors"})
	require.NotEqual(t, one, bindingETag(binding))
}

func TestCheckETag(t *testing.T) {
	require.NoError(t, checkETag("Organization payments", "get_organization", "W/a", ""))
	require.NoError(t, checkETag("Organization payments", "get_organization", "W/a", "W/a"))
	require.ErrorContains(t, checkETag("Organization payments", "get_organization", "W/a", "W/b"), "read it again with get_organization")
}
