package agents

import (
	"strconv"

	toolkitk8s "github.com/giantswarm/mcp-toolkit/k8s"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// ModelConfigETag is a ModelConfig's etag, as list_model_configs answers it
// and delete_organization_object checks it: its uid and generation, which
// track the spec, and its display name and default mark, which do not raise
// the generation. A ModelConfig with neither has k8s.ETag's etag of its uid
// and generation alone. model-manager builds the same etag.
func ModelConfigETag(obj *unstructured.Unstructured) string {
	name, marked := toolkitk8s.DisplayName(obj), IsMarkedDefault(obj)
	if name == "" && !marked {
		return toolkitk8s.ETag(obj)
	}
	return toolkitk8s.ETag(obj, name, strconv.FormatBool(marked))
}
