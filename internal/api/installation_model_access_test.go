package api

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	"github.com/giantswarm/agent-manager/internal/agents"
	"github.com/giantswarm/agent-manager/internal/organizations"
)

// grantOnly answers the caller's SelfSubjectAccessReviews as RBAC that grants
// granted and nothing else: no wildcard, so not a cluster-admin. The writes
// and their dry runs stay the fixture's to answer, so a refusal with nothing
// granted is the review's alone.
func grantOnly(f *orgFixture, granted ...authorizationv1.ResourceAttributes) {
	f.typed.PrependReactor("create", "selfsubjectaccessreviews", func(a k8stesting.Action) (bool, runtime.Object, error) {
		review := a.(k8stesting.CreateAction).GetObject().(*authorizationv1.SelfSubjectAccessReview)
		review.Status.Allowed = review.Spec.ResourceAttributes != nil && slices.Contains(granted, *review.Spec.ResourceAttributes)
		return true, review, nil
	})
}

// An installation model's tool asks, as the person, for its own verb on
// ModelConfigs in the installation namespace, and that namespace's RBAC
// decides: a person granted only that verb there passes without
// cluster-admin; one without it is refused, by the verb, the resource and the
// namespace, before any write, dry run or credential operation. A
// cluster-admin, whom every review allows, passes as before
// (TestInstallationModelCredentialSave).
func TestInstallationModelToolsAskForTheirVerbOnModelConfigs(t *testing.T) {
	for _, test := range []struct {
		name, tool string
		arguments  map[string]any
		// review is what the tool asks; refusal is how its refusal names it.
		review   authorizationv1.ResourceAttributes
		refusal  string
		finished func(t *testing.T, fixture *orgFixture)
	}{
		{
			"create", ToolSetOrganizationModel, map[string]any{"name": "new-model", "provider": "OpenAI", "model": "test-model", "noCredential": true},
			authorizationv1.ResourceAttributes{Namespace: "kagent", Verb: "create", Group: "api.kagent.dev", Resource: "modelconfigs"},
			"create modelconfigs.api.kagent.dev in kagent",
			func(t *testing.T, fixture *orgFixture) {
				require.NotNil(t, fixture.get(t, mcGVR, "kagent", "new-model"))
			},
		},
		{
			"update", ToolSetOrganizationModel, map[string]any{"name": "claude", "displayName": "Claude"},
			authorizationv1.ResourceAttributes{Namespace: "kagent", Verb: "update", Group: "api.kagent.dev", Resource: "modelconfigs", Name: "claude"},
			"update modelconfigs.api.kagent.dev/claude in kagent",
			func(t *testing.T, fixture *orgFixture) {
				require.Equal(t, "Claude", fixture.get(t, mcGVR, "kagent", "claude").GetAnnotations()[agents.DisplayNameAnnotation])
			},
		},
		{
			"replace credential", ToolReplaceOrganizationCredential, map[string]any{"secret": "tenant-credential-claude", "key": "apiKey"}, // #nosec G101 -- Secret and key names, no value.
			authorizationv1.ResourceAttributes{Namespace: "kagent", Verb: "update", Group: "api.kagent.dev", Resource: "modelconfigs"},
			"update modelconfigs.api.kagent.dev in kagent",
			func(t *testing.T, fixture *orgFixture) { require.Len(t, fixture.credentials.opened, 1) },
		},
		{
			"delete", ToolDeleteOrganizationObject, map[string]any{"kind": "model", "name": "claude"},
			authorizationv1.ResourceAttributes{Namespace: "kagent", Verb: "delete", Group: "api.kagent.dev", Resource: "modelconfigs", Name: "claude"},
			"delete modelconfigs.api.kagent.dev/claude in kagent",
			func(t *testing.T, fixture *orgFixture) { require.Nil(t, fixture.get(t, mcGVR, "kagent", "claude")) },
		},
	} {
		for _, granted := range []bool{true, false} {
			name := test.name + "/refused"
			if granted {
				name = test.name + "/granted"
			}
			t.Run(name, func(t *testing.T) {
				claude := model("claude", true)
				claude.SetNamespace("kagent")
				credential := &unstructured.Unstructured{Object: map[string]any{
					"apiVersion": "v1", "kind": "Secret", "type": "Opaque",
					"metadata": map[string]any{"name": "tenant-credential-claude", "namespace": "kagent"},
					"data":     map[string]any{"apiKey": "e30="}, // #nosec G101 -- the fake API server's Secret, no live value.
				}}
				fixture := newOrgFixtureWith(t, func(configuration *organizations.Config) {
					configuration.Namespaces = nil
					configuration.PlatformNamespace = "kagent"
				}, claude, credential)
				if granted {
					grantOnly(fixture, test.review)
				} else {
					grantOnly(fixture)
				}
				text, failed := fixture.call(t, test.tool, test.arguments)
				if granted {
					require.False(t, failed, text)
					test.finished(t, fixture)
					return
				}
				require.True(t, failed, text)
				require.True(t, strings.HasPrefix(text, "forbidden: you may not "+test.refusal+"; "), text)
				require.Empty(t, fixture.credentials.opened)
				for _, action := range fixture.dyn.Actions() {
					require.NotContains(t, []string{"create", "update", "patch", "delete"}, action.GetVerb(), "nothing is written, nor dry-run: %v", action)
				}
			})
		}
	}
}
