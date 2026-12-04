package api

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"strings"
	"testing"

	"github.com/giantswarm/credential-api/client"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/giantswarm/agent-manager/internal/agents"
	"github.com/giantswarm/agent-manager/internal/organizations"
)

func vertexCredential(t *testing.T) map[string]any {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	encoded, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	// #nosec G101 -- the private key is generated for this test, not a stored credential.
	return map[string]any{"type": "service_account", "project_id": "vertex-test", "client_email": "agent@vertex-test.iam.gserviceaccount.com", "private_key": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: encoded})), "token_uri": "https://oauth2.googleapis.com/token"}
}

func TestInstallationModelEndpointRejectsCredentials(t *testing.T) {
	for _, endpoint := range []string{
		"https://user:synthetic-value@models.example/v1",
		"https://models.example/v1?api_key=synthetic-value",
		"https://models.example/v1?%61pi_key=synthetic-value",
		"https://models.example/v1?api_key_synthetic-value",
		"https://models.example/v1?safe=value;api_key=synthetic-value",
		"https://models.example/v1#synthetic-value",
	} {
		t.Run(endpoint, func(t *testing.T) {
			fixture := newOrgFixtureWith(t, func(configuration *organizations.Config) {
				configuration.Namespaces = nil
				configuration.PlatformNamespace = "kagent"
			})
			answer, failed := fixture.call(t, ToolSetOrganizationModel, map[string]any{
				"name": "new-model", "provider": "OpenAI", "model": "test-model", "endpoint": endpoint, "noCredential": true,
			})
			require.True(t, failed)
			require.NotContains(t, answer, "synthetic-value")
			require.Nil(t, fixture.get(t, mcGVR, "kagent", "new-model"))
		})
	}
}

func TestInstallationDefaultMovePreservesExternalOwnership(t *testing.T) {
	for _, owner := range []string{"Helm", "agentlab", "another-controller", "helm-annotations"} {
		t.Run(owner, func(t *testing.T) {
			previous := model("managed-default", true)
			previous.SetNamespace("kagent")
			if owner == "helm-annotations" {
				annotations := previous.GetAnnotations()
				annotations["meta.helm.sh/release-name"] = "platform-models"
				previous.SetAnnotations(annotations)
			} else {
				previous.SetLabels(map[string]string{agents.ManagedByLabel: owner})
			}
			fixture := newOrgFixtureWith(t, func(configuration *organizations.Config) {
				configuration.Namespaces = nil
				configuration.PlatformNamespace = "kagent"
			}, previous)
			answer, failed := fixture.call(t, ToolSetOrganizationModel, map[string]any{
				"name": "new-model", "provider": "OpenAI", "model": "test-model", "noCredential": true, "default": true,
			})
			require.True(t, failed, answer)
			require.True(t, marked(fixture.get(t, mcGVR, "kagent", "managed-default")))
			require.Nil(t, fixture.get(t, mcGVR, "kagent", "new-model"))
		})
	}
}

func TestInstallationDefaultMoveAllowsOwnedAndUnmanagedModels(t *testing.T) {
	for _, owner := range []string{"", agents.ManagedByValue, agents.PortalManagedByValue} {
		t.Run(owner, func(t *testing.T) {
			previous := model("previous-default", true)
			previous.SetNamespace("kagent")
			previous.SetLabels(map[string]string{agents.ManagedByLabel: owner})
			fixture := newOrgFixtureWith(t, func(configuration *organizations.Config) {
				configuration.Namespaces = nil
				configuration.PlatformNamespace = "kagent"
			}, previous)
			answer, failed := fixture.call(t, ToolSetOrganizationModel, map[string]any{
				"name": "new-model", "provider": "OpenAI", "model": "test-model", "noCredential": true, "default": true,
				"endpoint": "https://models.example/v1?api-version=2026-01-01",
			})
			require.False(t, failed, answer)
			require.False(t, marked(fixture.get(t, mcGVR, "kagent", "previous-default")))
			require.True(t, marked(fixture.get(t, mcGVR, "kagent", "new-model")))
		})
	}
}

// requireGoogleKeyFileField says request asks for key as a Google service
// account key file.
func requireGoogleKeyFileField(t *testing.T, request client.Request, key string) {
	t.Helper()
	field, ok := request.Fields.Properties[key]
	require.True(t, ok, "field %s of %v", key, request.Fields)
	require.Equal(t, "file", field.Type)
	require.Equal(t, client.MediaTypeJSON, field.ContentMediaType)
	var schema struct {
		Schema     string                    `json:"$schema"`
		Type       string                    `json:"type"`
		Required   []string                  `json:"required"`
		Properties map[string]map[string]any `json:"properties"`
	}
	require.NoError(t, json.Unmarshal(field.ContentSchema, &schema))
	require.Equal(t, "https://json-schema.org/draft/2020-12/schema", schema.Schema)
	require.Equal(t, "object", schema.Type)
	require.ElementsMatch(t, []string{"type", "project_id", "private_key_id", "private_key", "client_email"}, schema.Required)
	require.Equal(t, "service_account", schema.Properties["type"]["const"])
	for _, name := range []string{"project_id", "private_key_id", "private_key", "client_email"} {
		require.Equal(t, "string", schema.Properties[name]["type"], name)
	}
	require.True(t, field.WriteOnly)
	require.Contains(t, request.Fields.Required, key)
}

// saveAndRepeat plays the person's save of the one pending operation and
// repeats the call of tool with arguments, which must succeed.
func saveAndRepeat(t *testing.T, fixture *orgFixture, value, tool string, arguments map[string]any) (*fakeOperation, organizations.ResourceResult) {
	t.Helper()
	operation := fixture.credentials.save(t, fixture.dyn, value)
	text, failed := fixture.call(t, tool, arguments)
	require.False(t, failed, text)
	var result organizations.ResourceResult
	require.NoError(t, json.Unmarshal([]byte(text), &result))
	require.False(t, result.Pending, text)
	return operation, result
}

func vertexKey(t *testing.T) string {
	t.Helper()
	encoded, err := json.Marshal(vertexCredential(t))
	require.NoError(t, err)
	return string(encoded)
}

func TestVertexCredentialOperations(t *testing.T) {
	for _, provider := range []string{"AnthropicVertexAI", "GeminiVertexAI"} {
		t.Run(provider, func(t *testing.T) {
			fixture := newOrgFixture(t)
			arguments := map[string]any{"provider": provider, "projectID": "vertex-test", "location": "global"}
			result := prepareModelOperation(t, fixture, arguments)
			require.Equal(t, "GOOGLE_APPLICATION_CREDENTIALS", result.Credentials[0].Key)
			requireGoogleKeyFileField(t, fixture.credentials.opened[0], "GOOGLE_APPLICATION_CREDENTIALS")
			operation, saved := saveAndRepeat(t, fixture, vertexKey(t), ToolSetOrganizationModel, modelArguments(arguments))
			require.Equal(t, operation.status.Secret, saved.Credentials[0].Secret)
			model := fixture.get(t, mcGVR, orgNS, "claude")
			require.NotNil(t, model)
			stored, _, _ := unstructured.NestedString(model.Object, "spec", "provider")
			require.Equal(t, provider, stored)
			text, failed := fixture.call(t, ToolReplaceOrganizationCredential, map[string]any{"organization": "payments", "secret": operation.status.Secret, "key": "GOOGLE_APPLICATION_CREDENTIALS"})
			require.False(t, failed, text)
			replace := fixture.credentials.opened[len(fixture.credentials.opened)-1]
			require.Equal(t, client.ActionReplace, replace.Action)
			requireGoogleKeyFileField(t, replace, "GOOGLE_APPLICATION_CREDENTIALS")
		})
	}
}

func TestVertexCredentialSavePreservesConsumerStatus(t *testing.T) {
	for _, provider := range []string{"AnthropicVertexAI", "GeminiVertexAI"} {
		t.Run(provider, func(t *testing.T) {
			fixture := newOrgFixture(t)
			arguments := modelArguments(map[string]any{"provider": provider, "projectID": "vertex-test", "location": "global"})
			prepareModelOperation(t, fixture, arguments)
			first, _ := saveAndRepeat(t, fixture, vertexKey(t), ToolSetOrganizationModel, arguments)
			require.NoError(t, fixture.dyn.Tracker().Delete(secretGVR, orgNS, first.status.Secret))
			arguments["model"] = "vertex-model-edited"
			prepareModelOperation(t, fixture, arguments)
			model := fixture.get(t, mcGVR, orgNS, "claude")
			require.NoError(t, unstructured.SetNestedField(model.Object, "Ready", "status", "phase"))
			_, err := fixture.dyn.Resource(mcGVR).Namespace(orgNS).UpdateStatus(t.Context(), model, metav1.UpdateOptions{})
			require.NoError(t, err)
			saveAndRepeat(t, fixture, vertexKey(t), ToolSetOrganizationModel, arguments)
			stored := fixture.get(t, mcGVR, orgNS, "claude")
			modelID, _, _ := unstructured.NestedString(stored.Object, "spec", "model")
			require.Equal(t, "vertex-model-edited", modelID)
			phase, _, _ := unstructured.NestedString(stored.Object, "status", "phase")
			require.Equal(t, "Ready", phase)
		})
	}
}

func TestInstallationModelCredentialAuthorization(t *testing.T) {
	fixture := newOrgFixtureWith(t, func(configuration *organizations.Config) {
		configuration.Namespaces = nil
		configuration.PlatformNamespace = "kagent"
	})
	arguments := modelArguments(map[string]any{"organization": ""})
	prepareModelOperation(t, fixture, arguments)
	require.Len(t, fixture.credentials.opened, 1)
	require.Equal(t, "kagent", fixture.credentials.opened[0].Namespace)
	operation := fixture.credentials.save(t, fixture.dyn, "installation-test-key")
	fixture.deny = func(namespace, verb, resource, name string) bool { return resource == "*" }
	text, failed := fixture.call(t, ToolSetOrganizationModel, arguments)
	require.True(t, failed, text)
	require.Nil(t, fixture.get(t, mcGVR, "kagent", "claude"))
	require.NotContains(t, text, operation.status.URL)
	_, failed = fixture.call(t, ToolSetOrganizationModel, map[string]any{"name": "another", "provider": "OpenAI", "model": "test"})
	require.True(t, failed)
}

func TestInstallationModelCredentialSave(t *testing.T) {
	fixture := newOrgFixtureWith(t, func(configuration *organizations.Config) {
		configuration.Namespaces = nil
		configuration.PlatformNamespace = "kagent"
	})
	arguments := modelArguments(map[string]any{"organization": "", "provider": "GeminiVertexAI", "projectID": "vertex-test", "location": "global"})
	prepareModelOperation(t, fixture, arguments)
	operation, _ := saveAndRepeat(t, fixture, vertexKey(t), ToolSetOrganizationModel, arguments)
	require.NotNil(t, fixture.get(t, mcGVR, "kagent", "claude"))
	edit, failed := fixture.call(t, ToolSetOrganizationModel, map[string]any{"name": "claude", "model": "gemini-2.5-flash", "default": true})
	require.False(t, failed, edit)
	replace := map[string]any{"secret": operation.status.Secret, "key": "GOOGLE_APPLICATION_CREDENTIALS"}
	text, failed := fixture.call(t, ToolReplaceOrganizationCredential, replace)
	require.False(t, failed, text)
	requireGoogleKeyFileField(t, fixture.credentials.opened[len(fixture.credentials.opened)-1], "GOOGLE_APPLICATION_CREDENTIALS")
	saveAndRepeat(t, fixture, vertexKey(t), ToolReplaceOrganizationCredential, replace)
	deleted, failed := fixture.call(t, ToolDeleteOrganizationObject, map[string]any{"kind": "model", "name": "claude"})
	require.False(t, failed, deleted)
	require.Nil(t, fixture.get(t, mcGVR, "kagent", "claude"))
	require.NotNil(t, fixture.get(t, secretGVR, "kagent", operation.status.Secret))
}

// An installation whose credential-api does not serve the namespace of its models (with organizations, until the
// installation moves them to the Platform public namespace) refuses an installation model's key and names the git
// path, writing nothing.
func TestInstallationModelKeyIsRefusedWhereCredentialAPIDoesNotServeTheNamespace(t *testing.T) {
	fixture := newOrgFixtureWith(t, func(configuration *organizations.Config) {
		configuration.Namespaces = nil
		configuration.PlatformNamespace = "kagent"
	})
	fixture.credentials.notServed = map[string]bool{"kagent": true}
	text, failed := fixture.call(t, ToolSetOrganizationModel, modelArguments(map[string]any{"organization": "", "provider": "GeminiVertexAI", "projectID": "vertex-test", "location": "global"}))
	require.True(t, failed, text)
	require.True(t, strings.HasPrefix(text, "unsupported:"), text)
	require.Contains(t, text, "encrypted Secret in the installation's git")
	require.Nil(t, fixture.get(t, mcGVR, "kagent", "claude"))
}

func TestInstallationModelToolsKeepOrganizationManagementDisabled(t *testing.T) {
	fixture := newOrgFixtureWith(t, func(configuration *organizations.Config) {
		configuration.Namespaces = nil
		configuration.PlatformNamespace = "kagent"
	})
	answer, failed := fixture.call(t, ToolListOrganizations, nil)
	require.False(t, failed, answer)
	require.JSONEq(t, `{"organizations":[]}`, answer)
	for _, tool := range []string{ToolCreateOrganization, ToolSetOrganizationConnector, ToolSetOrganizationEgress} {
		answer, failed := fixture.call(t, tool, map[string]any{"organization": "payments", "name": "blocked"})
		require.True(t, failed, answer)
	}
	answer, failed = fixture.call(t, ToolSetOrganizationModel, map[string]any{"organization": "payments", "name": "blocked", "provider": "Ollama", "model": "test", "noCredential": true})
	require.True(t, failed, answer)
	require.Empty(t, fixture.dyn.Actions())
}

func TestInstallationCredentialWritesOnlyOwnedSecrets(t *testing.T) {
	external := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Secret", "type": "Opaque",
		"metadata": map[string]any{"name": "kagent-vertex-credentials", "namespace": "kagent", "labels": map[string]any{"app.kubernetes.io/managed-by": "Helm"}},
		"data":     map[string]any{"credentials.json": "e30=", "other": "e30="},
	}}
	fixture := newOrgFixtureWith(t, func(configuration *organizations.Config) {
		configuration.Namespaces = nil
		configuration.PlatformNamespace = "kagent"
	}, external)
	vertex := map[string]any{"provider": "GeminiVertexAI", "model": "gemini-2.5-flash", "projectID": "vertex-test", "location": "europe-west1"}
	withSecret := func(name, secret string) map[string]any {
		arguments := map[string]any{"name": name, "credentialSecret": secret, "credentialKey": "credentials.json"}
		for key, value := range vertex {
			arguments[key] = value
		}
		return arguments
	}

	answer, failed := fixture.call(t, ToolSetOrganizationModel, withSecret("gitops-model", "kagent-vertex-credentials"))
	require.False(t, failed, answer)
	var result organizations.ResourceResult
	require.NoError(t, json.Unmarshal([]byte(answer), &result))
	require.Empty(t, result.CredentialOperation)
	require.NotNil(t, fixture.get(t, mcGVR, "kagent", "gitops-model"))

	answer, failed = fixture.call(t, ToolReplaceOrganizationCredential, map[string]any{"secret": "kagent-vertex-credentials", "key": "credentials.json"}) // #nosec G101 -- Secret and key names, no value.
	require.True(t, failed, answer)
	require.Contains(t, answer, "where it is managed")

	answer, failed = fixture.call(t, ToolSetOrganizationModel, withSecret("missing-model", "external-missing"))
	require.True(t, failed, answer)
	require.Contains(t, answer, "where it is managed")
	require.Nil(t, fixture.get(t, mcGVR, "kagent", "missing-model"))
	require.Equal(t, external.Object["data"], fixture.get(t, secretGVR, "kagent", "kagent-vertex-credentials").Object["data"])
}

func TestOrganizationModelsRefuseInstallationSettings(t *testing.T) {
	for name, extra := range map[string]map[string]any{
		"endpoint":              {"endpoint": "https://models.example/v1"},
		"insecureSkipTLSVerify": {"insecureSkipTLSVerify": true},
		"noCredential":          {"noCredential": true},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newOrgFixture(t)
			arguments := map[string]any{"organization": "payments", "name": "claude", "provider": "Anthropic", "model": "claude-sonnet-4-6"}
			for key, value := range extra {
				arguments[key] = value
			}
			answer, failed := fixture.call(t, ToolSetOrganizationModel, arguments)
			require.True(t, failed, answer)
			require.Contains(t, answer, "apply only to installation models")
			require.Nil(t, fixture.get(t, mcGVR, orgNS, "claude"))
		})
	}
	fixture := newOrgFixture(t)
	result := prepareModelOperation(t, fixture, map[string]any{"endpoint": "", "insecureSkipTLSVerify": false, "noCredential": false})
	require.NotEmpty(t, result.CredentialOperation)
}

func TestOrganizationModelInsecureSkipTLSVerifyFalseClearsDisableVerify(t *testing.T) {
	model := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "api.kagent.dev/v1alpha3", "kind": "ModelConfig",
		"metadata": map[string]any{"name": "claude", "namespace": orgNS},
		"spec": map[string]any{ // #nosec G101 -- Secret and key names, no value.
			"provider": "Anthropic", "model": "claude-sonnet-4-6",
			"apiKeySecret": "tenant-credential-claude", "apiKeySecretKey": "ANTHROPIC_API_KEY",
			"tls": map[string]any{"disableVerify": true},
		},
	}}
	fixture := newOrgFixture(t, model)
	seedSecret(t, fixture, "tenant-credential-claude", "ANTHROPIC_API_KEY")
	answer, failed := fixture.call(t, ToolSetOrganizationModel, map[string]any{"organization": "payments", "name": "claude", "insecureSkipTLSVerify": false})
	require.False(t, failed, answer)
	stored := fixture.get(t, mcGVR, orgNS, "claude")
	_, found, _ := unstructured.NestedFieldNoCopy(stored.Object, "spec", "tls")
	require.False(t, found)
}

func TestInstallationKeylessModelProviderChangeAsksForACredential(t *testing.T) {
	keyless := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "api.kagent.dev/v1alpha3", "kind": "ModelConfig",
		"metadata": map[string]any{"name": "local", "namespace": "kagent"},
		"spec":     map[string]any{"provider": "Ollama", "model": "qwen3:0.6b", "ollama": map[string]any{"host": "http://ollama.models:11434"}},
	}}
	fixture := newOrgFixtureWith(t, func(configuration *organizations.Config) {
		configuration.Namespaces = nil
		configuration.PlatformNamespace = "kagent"
	}, keyless)
	ensureDestinationLists(t, fixture)

	answer, failed := fixture.call(t, ToolSetOrganizationModel, map[string]any{"name": "local", "displayName": "Local model"})
	require.False(t, failed, answer)
	require.Contains(t, fixture.logs.String(), `"msg":"organization model written"`)
	require.Contains(t, fixture.logs.String(), `"credential":false`)

	answer, failed = fixture.call(t, ToolSetOrganizationModel, map[string]any{"name": "local", "provider": "OpenAI", "model": "gpt-5"})
	require.False(t, failed, answer)
	var result organizations.ResourceResult
	require.NoError(t, json.Unmarshal([]byte(answer), &result))
	require.NotEmpty(t, result.CredentialOperation, answer)
	require.Equal(t, organizations.CredentialPrefix+"modelconfig-local", result.Credentials[0].Secret)
	provider, _, _ := unstructured.NestedString(fixture.get(t, mcGVR, "kagent", "local").Object, "spec", "provider")
	require.Equal(t, "Ollama", provider)
}

func TestVertexCredentialOperationsStayInTheirOrganization(t *testing.T) {
	fixture := newOrgFixture(t, organizationIn("billing", billingNS))
	fixture.deny = func(namespace, _, _, _ string) bool { return namespace == billingNS }
	answer, failed := fixture.call(t, ToolSetOrganizationModel, map[string]any{
		"organization": "billing", "name": "gemini", "provider": "GeminiVertexAI", "model": "gemini-2.5-flash", "projectID": "vertex-test", "location": "europe-west1",
	})
	require.True(t, failed, answer)
	require.Nil(t, fixture.get(t, mcGVR, billingNS, "gemini"))
	require.Empty(t, fixture.credentials.opened)

	arguments := modelArguments(map[string]any{"provider": "GeminiVertexAI", "projectID": "vertex-test", "location": "europe-west1"})
	prepareModelOperation(t, fixture, arguments)
	require.Equal(t, orgNS, fixture.credentials.opened[0].Namespace)
	fixture.credentials.save(t, fixture.dyn, vertexKey(t))
	fixture.deny = func(namespace, _, _, _ string) bool { return namespace == orgNS }
	answer, failed = fixture.call(t, ToolSetOrganizationModel, arguments)
	require.True(t, failed, answer)
	require.NotContains(t, answer, "PRIVATE KEY")
	require.Nil(t, fixture.get(t, mcGVR, orgNS, "claude"))
}

func keylessModel(namespace, provider string) *unstructured.Unstructured {
	spec := map[string]any{"provider": provider, "model": "m"}
	switch provider {
	case "GeminiVertexAI":
		spec["geminiVertexAI"] = map[string]any{"projectID": "vertex-test", "location": "europe-west1"}
	case "AnthropicVertexAI":
		spec["anthropicVertexAI"] = map[string]any{"projectID": "vertex-test", "location": "europe-west1"}
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "api.kagent.dev/v1alpha3", "kind": "ModelConfig",
		"metadata": map[string]any{"name": "claude", "namespace": namespace},
		"spec":     spec,
	}}
}

func TestKeylessEditsOpenAFormOutsideInstallationModels(t *testing.T) {
	for _, test := range []struct{ namespace, provider string }{
		{orgNS, "GeminiVertexAI"},
		{orgNS, "AnthropicVertexAI"},
		{orgNS, "Anthropic"},
		{"kagent", "GeminiVertexAI"},
	} {
		t.Run(test.namespace+"/"+test.provider, func(t *testing.T) {
			fixture := newOrgFixtureWith(t, func(configuration *organizations.Config) {
				if test.namespace == "kagent" {
					configuration.Namespaces = nil
					configuration.PlatformNamespace = "kagent"
				}
			}, keylessModel(test.namespace, test.provider))
			ensureDestinationLists(t, fixture)
			args := map[string]any{"name": "claude", "displayName": "Edited"}
			if test.namespace == orgNS {
				args["organization"] = "payments"
			}
			answer, failed := fixture.call(t, ToolSetOrganizationModel, args)
			require.False(t, failed, answer)
			var result organizations.ResourceResult
			require.NoError(t, json.Unmarshal([]byte(answer), &result))
			require.NotEmpty(t, result.CredentialOperation, answer)
			require.Equal(t, organizations.CredentialPrefix+"modelconfig-claude", result.Credentials[0].Secret)
			stored := fixture.get(t, mcGVR, test.namespace, "claude")
			secret, _, _ := unstructured.NestedString(stored.Object, "spec", "apiKeySecret")
			require.Empty(t, secret)
			require.Empty(t, stored.GetAnnotations()["ui.giantswarm.io/display-name"])
		})
	}
}

func TestVertexProjectChangeNeedsANewKey(t *testing.T) {
	fixture := newOrgFixture(t)
	arguments := modelArguments(map[string]any{"provider": "GeminiVertexAI", "projectID": "vertex-test", "location": "europe-west1"})
	prepareModelOperation(t, fixture, arguments)
	operation, _ := saveAndRepeat(t, fixture, vertexKey(t), ToolSetOrganizationModel, arguments)
	seedSecret(t, fixture, "tenant-credential-other", "GOOGLE_APPLICATION_CREDENTIALS")

	for _, secret := range []string{"", operation.status.Secret, "tenant-credential-other"} {
		arguments := map[string]any{"organization": "payments", "name": "claude", "projectID": "vertex-other"}
		if secret != "" {
			arguments["credentialSecret"] = secret
		}
		answer, failed := fixture.call(t, ToolSetOrganizationModel, arguments)
		require.True(t, failed, secret+": "+answer)
	}
	project, _, _ := unstructured.NestedString(fixture.get(t, mcGVR, orgNS, "claude").Object, "spec", "geminiVertexAI", "projectID")
	require.Equal(t, "vertex-test", project)

	move := modelArguments(map[string]any{"provider": "", "model": "", "projectID": "vertex-other", "credentialSecret": "tenant-credential-claude-other"}) // #nosec G101 -- a Secret name, no value.
	prepareModelOperation(t, fixture, move)
	requireGoogleKeyFileField(t, fixture.credentials.opened[len(fixture.credentials.opened)-1], "GOOGLE_APPLICATION_CREDENTIALS")
	moved, _ := saveAndRepeat(t, fixture, vertexKey(t), ToolSetOrganizationModel, move)
	stored := fixture.get(t, mcGVR, orgNS, "claude")
	project, _, _ = unstructured.NestedString(stored.Object, "spec", "geminiVertexAI", "projectID")
	require.Equal(t, "vertex-other", project)
	secret, _, _ := unstructured.NestedString(stored.Object, "spec", "apiKeySecret")
	require.Equal(t, moved.status.Secret, secret)
}

func TestNewVertexModelOnAnExistingSecretReplacesIt(t *testing.T) {
	fixture := newOrgFixture(t)
	seedSecret(t, fixture, "tenant-credential-shared", "GOOGLE_APPLICATION_CREDENTIALS")
	arguments := modelArguments(map[string]any{"provider": "GeminiVertexAI", "projectID": "vertex-test", "location": "europe-west1", "credentialSecret": "tenant-credential-shared"}) // #nosec G101 -- a Secret name, no value.
	result := prepareModelOperation(t, fixture, arguments)
	require.Equal(t, organizations.CredentialReplace, result.Credentials[0].State)
	request := fixture.credentials.opened[0]
	require.Equal(t, client.ActionReplace, request.Action)
	requireGoogleKeyFileField(t, request, "GOOGLE_APPLICATION_CREDENTIALS")
	require.Nil(t, fixture.get(t, mcGVR, orgNS, "claude"))
	saveAndRepeat(t, fixture, vertexKey(t), ToolSetOrganizationModel, arguments)
	secret, _, _ := unstructured.NestedString(fixture.get(t, mcGVR, orgNS, "claude").Object, "spec", "apiKeySecret")
	require.Equal(t, "tenant-credential-shared", secret)
}
