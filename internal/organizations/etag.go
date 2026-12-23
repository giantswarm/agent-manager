package organizations

import (
	"encoding/json"
	"fmt"

	apov1alpha1 "github.com/giantswarm/agent-platform-operator/api/v1alpha1"
	toolkitk8s "github.com/giantswarm/mcp-toolkit/k8s"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/giantswarm/agent-manager/internal/agents"
)

// organizationETag is an Organization's etag, as list_organizations and
// get_organization answer it and update_organization and
// delete_organization check it: its uid and generation, which track the
// spec, and its display name, an annotation that does not raise the
// generation. An Organization without a display name has k8s.ETag's etag of
// its uid and generation alone.
func organizationETag(org metav1.Object) string {
	name := org.GetAnnotations()[apov1alpha1.DisplayNameAnnotation]
	if name == "" {
		return toolkitk8s.ETag(org)
	}
	return toolkitk8s.ETag(org, name)
}

// bindingETag is a member RoleBinding's etag, as list_organization_members
// answers it for each of the binding's members and remove_organization_member
// checks it: its uid and generation and its subjects, which a RoleBinding
// holds outside any spec, so the generation does not track them.
func bindingETag(binding *unstructured.Unstructured) string {
	subjects, _, _ := unstructured.NestedSlice(binding.Object, "subjects")
	raw, _ := json.Marshal(subjects)
	return toolkitk8s.ETag(binding, string(raw))
}

// resourceETag is the etag of an organization object of kind, as its list
// answers it and delete_organization_object checks it: a model's covers its
// display name and default mark (agents.ModelConfigETag); a connector's and
// an egress policy's are their uid and generation.
func resourceETag(kind string, obj *unstructured.Unstructured) string {
	if kind == KindModel {
		return agents.ModelConfigETag(obj)
	}
	return toolkitk8s.ETag(obj)
}

// checkETag refuses a write whose etag is not current, the etag of what the
// write just read, as a conflict. An empty etag is no check. read names the
// tool that reads it again.
func checkETag(what, read, current, etag string) error {
	if etag == "" || etag == current {
		return nil
	}
	return fmt.Errorf("%w: %s changed since it was read (etag %s is stale): read it again with %s and apply the change to what it holds now", agents.ErrConflict, what, etag, read)
}
