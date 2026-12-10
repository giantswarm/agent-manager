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

// grantIn answers the caller's SelfSubjectAccessReviews as RBAC that grants
// every right in namespace ns, and models too while models() is true, and
// nothing anywhere else: no wildcard, so not a cluster-admin.
func grantIn(f *orgFixture, ns string, models func() bool) {
	f.typed.PrependReactor("create", "selfsubjectaccessreviews", func(a k8stesting.Action) (bool, runtime.Object, error) {
		review := a.(k8stesting.CreateAction).GetObject().(*authorizationv1.SelfSubjectAccessReview)
		attributes := review.Spec.ResourceAttributes
		review.Status.Allowed = attributes != nil && attributes.Namespace == ns && attributes.Verb != "*" && attributes.Group != "*" && attributes.Resource != "*" &&
			(attributes.Resource != "modelconfigs" || models())
		return true, review, nil
	})
}

// installationWay is the way out that a refusal in the installation
// namespace kagent names: its RBAC, not an Organization's spec.admins.
const installationWay = "installation models in namespace kagent need this right from a RoleBinding there or a ClusterRoleBinding; for an organization's model, pass organization"

// installationFixture serves the installation's models in kagent and no
// organization, with objs.
func installationFixture(t *testing.T, objs ...runtime.Object) *orgFixture {
	t.Helper()
	return newOrgFixtureWith(t, func(configuration *organizations.Config) {
		configuration.Namespaces = nil
		configuration.PlatformNamespace = "kagent"
	}, objs...)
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
		review  authorizationv1.ResourceAttributes
		refusal string
		// granted checks the answer of a person granted review alone.
		granted func(t *testing.T, fixture *orgFixture, text string, failed bool)
	}{
		{
			"create", ToolSetOrganizationModel, map[string]any{"name": "new-model", "provider": "OpenAI", "model": "test-model", "noCredential": true},
			authorizationv1.ResourceAttributes{Namespace: "kagent", Verb: "create", Group: "api.kagent.dev", Resource: "modelconfigs"},
			"create modelconfigs.api.kagent.dev in kagent",
			func(t *testing.T, fixture *orgFixture, text string, failed bool) {
				require.False(t, failed, text)
				require.NotNil(t, fixture.get(t, mcGVR, "kagent", "new-model"))
			},
		},
		{
			// A create-only call never updates, so a name that is taken
			// answers already_exists to a person who may only create.
			"create only, name taken", ToolSetOrganizationModel, map[string]any{"name": "claude", "provider": "OpenAI", "model": "test-model", "noCredential": true, "create": true},
			authorizationv1.ResourceAttributes{Namespace: "kagent", Verb: "create", Group: "api.kagent.dev", Resource: "modelconfigs"},
			"create modelconfigs.api.kagent.dev in kagent",
			func(t *testing.T, _ *orgFixture, text string, failed bool) {
				require.True(t, failed, text)
				require.True(t, strings.HasPrefix(text, "already_exists:"), text)
			},
		},
		{
			"update", ToolSetOrganizationModel, map[string]any{"name": "claude", "displayName": "Claude"},
			authorizationv1.ResourceAttributes{Namespace: "kagent", Verb: "update", Group: "api.kagent.dev", Resource: "modelconfigs", Name: "claude"},
			"update modelconfigs.api.kagent.dev/claude in kagent",
			func(t *testing.T, fixture *orgFixture, text string, failed bool) {
				require.False(t, failed, text)
				require.Equal(t, "Claude", fixture.get(t, mcGVR, "kagent", "claude").GetAnnotations()[agents.DisplayNameAnnotation])
			},
		},
		{
			"replace credential", ToolReplaceOrganizationCredential, map[string]any{"secret": "tenant-credential-claude", "key": "apiKey"}, // #nosec G101 -- Secret and key names, no value.
			authorizationv1.ResourceAttributes{Namespace: "kagent", Verb: "update", Group: "api.kagent.dev", Resource: "modelconfigs"},
			"update modelconfigs.api.kagent.dev in kagent",
			func(t *testing.T, fixture *orgFixture, text string, failed bool) {
				require.False(t, failed, text)
				require.Len(t, fixture.credentials.opened, 1)
			},
		},
		{
			"delete", ToolDeleteOrganizationObject, map[string]any{"kind": "model", "name": "claude"},
			authorizationv1.ResourceAttributes{Namespace: "kagent", Verb: "delete", Group: "api.kagent.dev", Resource: "modelconfigs", Name: "claude"},
			"delete modelconfigs.api.kagent.dev/claude in kagent",
			func(t *testing.T, fixture *orgFixture, text string, failed bool) {
				require.False(t, failed, text)
				require.Nil(t, fixture.get(t, mcGVR, "kagent", "claude"))
			},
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
				fixture := installationFixture(t, claude, credential)
				if granted {
					grantOnly(fixture, test.review)
				} else {
					grantOnly(fixture)
				}
				text, failed := fixture.call(t, test.tool, test.arguments)
				if granted {
					test.granted(t, fixture, text, failed)
					return
				}
				require.True(t, failed, text)
				require.Equal(t, "forbidden: you may not "+test.refusal+"; "+installationWay, text)
				require.Empty(t, fixture.credentials.opened)
				for _, action := range fixture.dyn.Actions() {
					require.NotContains(t, []string{"create", "update", "patch", "delete"}, action.GetVerb(), "nothing is written, nor dry-run: %v", action)
				}
			})
		}
	}
}

// A refusal by the API server in the installation namespace names that
// namespace's RBAC as the way out, not an Organization's spec.admins: here
// the Secret probe of a new model's key, for a person who may create
// ModelConfigs there and may not create Secrets.
func TestInstallationRefusalsNameItsRBAC(t *testing.T) {
	fixture := installationFixture(t)
	grantOnly(fixture, authorizationv1.ResourceAttributes{Namespace: "kagent", Verb: "create", Group: "api.kagent.dev", Resource: "modelconfigs"})
	fixture.deny = func(_, verb, resource, _ string) bool { return verb == "create" && resource == "secrets" }
	text, failed := fixture.call(t, ToolSetOrganizationModel, map[string]any{"name": "new-model", "provider": "OpenAI", "model": "test-model"})
	require.True(t, failed, text)
	require.True(t, strings.HasPrefix(text, "forbidden: dry run of create credential Secret kagent/"), text)
	require.True(t, strings.HasSuffix(text, "; "+installationWay), text)
	require.Empty(t, fixture.credentials.opened)
}

// Without credential-api the credential form replaces an installation
// model's key, and asks for update on the installation's ModelConfigs as
// credential-api's path does: granted alone it prepares the form, refused it
// prepares nothing and writes nothing.
func TestInstallationModelFormReplaceAsksUpdateOnModelConfigs(t *testing.T) {
	for _, granted := range []bool{true, false} {
		t.Run(map[bool]string{true: "granted", false: "refused"}[granted], func(t *testing.T) {
			claude := model("claude", true)
			claude.SetNamespace("kagent")
			credential := &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "v1", "kind": "Secret", "type": "Opaque",
				"metadata": map[string]any{"name": "tenant-credential-claude", "namespace": "kagent"},
				"data":     map[string]any{"apiKey": "e30="}, // #nosec G101 -- the fake API server's Secret, no live value.
			}}
			fixture := newFormOrgFixtureWith(t, func(configuration *organizations.Config) {
				configuration.Namespaces = nil
				configuration.PlatformNamespace = "kagent"
				configuration.CredentialUIURL = "https://portal.example.com/model-credentials/{namespace}/{operation}"
			}, claude, credential)
			if granted {
				grantOnly(fixture, authorizationv1.ResourceAttributes{Namespace: "kagent", Verb: "update", Group: "api.kagent.dev", Resource: "modelconfigs"})
			} else {
				grantOnly(fixture)
			}
			text, failed := fixture.call(t, ToolReplaceOrganizationCredential, map[string]any{"secret": "tenant-credential-claude", "key": "apiKey"}) // #nosec G101 -- Secret and key names, no value.
			if granted {
				require.False(t, failed, text)
				require.Contains(t, text, "/model-credentials/kagent/")
				return
			}
			require.True(t, failed, text)
			require.Equal(t, "forbidden: you may not update modelconfigs.api.kagent.dev in kagent; "+installationWay, text)
			for _, action := range fixture.dyn.Actions() {
				require.NotContains(t, []string{"create", "update", "patch", "delete"}, action.GetVerb(), "nothing is written, nor dry-run: %v", action)
			}
		})
	}
}
