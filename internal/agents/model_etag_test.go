package agents

import (
	"testing"

	apov1alpha1 "github.com/giantswarm/agent-platform-operator/api/v1alpha1"
	toolkitk8s "github.com/giantswarm/mcp-toolkit/k8s"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/types"
)

func TestModelConfigETag(t *testing.T) {
	mc := modelConfig("kagent", "claude", "Anthropic", "claude-sonnet-4-6")
	mc.SetUID(types.UID("uid-1"))
	mc.SetGeneration(2)
	plain := ModelConfigETag(mc)
	require.Equal(t, toolkitk8s.ETag(mc), plain, "a model without a display name or a default mark has the plain etag")

	mc.SetAnnotations(map[string]string{toolkitk8s.DisplayNameAnnotation: "Sonnet"})
	named := ModelConfigETag(mc)
	require.NotEqual(t, plain, named, "a rename changes the etag")

	mc.SetAnnotations(map[string]string{toolkitk8s.DisplayNameAnnotation: "Sonnet", apov1alpha1.DefaultModelConfigAnnotation: "true"})
	require.NotEqual(t, named, ModelConfigETag(mc), "the default mark changes the etag")
}
