package api

import (
	"encoding/base64"
	"encoding/json"
	"maps"
	"strings"
	"testing"

	"github.com/giantswarm/credential-api/client"
	"github.com/giantswarm/gitops-commit/forge/forgetest"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/yaml"

	"github.com/giantswarm/agent-manager/internal/organizations"
)

// Secret names, no credentials.
const (
	sharedSecret = "tenant-credential-shared" // #nosec G101 -- a Secret's name
	claudeSecret = "tenant-credential-claude" // #nosec G101 -- a Secret's name
	ghSecret     = "tenant-credential-gh"     // #nosec G101 -- a Secret's name
	githubSecret = "tenant-credential-github" // #nosec G101 -- a Secret's name
)

func sharedModel(key string) *unstructured.Unstructured {
	consumer := model("claude", true)
	_ = unstructured.SetNestedField(consumer.Object, sharedSecret, "spec", "apiKeySecret")
	_ = unstructured.SetNestedField(consumer.Object, key, "spec", "apiKeySecretKey")
	return consumer
}

func sharedEgress() *unstructured.Unstructured {
	auth := map[string]any{"header": "Authorization", "secretKeyRef": map[string]any{"name": sharedSecret, "key": "token"}}
	return egressPolicy("github",
		map[string]any{"origin": "https://api.github.com", "authentication": auth},
		map[string]any{"origin": "https://uploads.github.com", "authentication": auth},
		map[string]any{"origin": "https://example.com"},
	)
}

func replaceCredential(t *testing.T, fixture *orgFixture, extra map[string]any) pendingInput {
	t.Helper()
	return pendingCall(t, fixture, ToolReplaceOrganizationCredential, replaceArguments(extra))
}

// consumerWrites counts the writes, dry runs aside, of the kinds that read a
// credential Secret.
func consumerWrites(fixture *orgFixture) int {
	count := 0
	for _, action := range fixture.dyn.Actions() {
		switch action.GetResource().Resource {
		case "modelconfigs", "remotemcpservers", "egresspolicies":
		default:
			continue
		}
		switch typed := action.(type) {
		case k8stesting.CreateActionImpl:
			if len(typed.CreateOptions.DryRun) == 0 {
				count++
			}
		case k8stesting.UpdateActionImpl:
			if len(typed.UpdateOptions.DryRun) == 0 {
				count++
			}
		case k8stesting.PatchActionImpl, k8stesting.DeleteActionImpl:
			count++
		}
	}
	return count
}

// replaceArguments are replace_organization_credential's arguments for key
// token of sharedSecret in payments, with extra.
func replaceArguments(extra map[string]any) map[string]any {
	arguments := map[string]any{"organization": "payments", "secret": sharedSecret, "key": "token"}
	maps.Copy(arguments, extra)
	return arguments
}

// secretData is the data of the stored Secret name in orgNS.
func secretData(t *testing.T, fixture *orgFixture, name string) map[string]any {
	t.Helper()
	secret := fixture.get(t, secretGVR, orgNS, name)
	require.NotNil(t, secret, "Secret %s", name)
	data, _, err := unstructured.NestedMap(secret.Object, "data")
	require.NoError(t, err)
	return data
}

func encoded(value string) string { return base64.StdEncoding.EncodeToString([]byte(value)) }

// A rotation is an update with every key: a Secret several objects read is
// replaced for all of them, the person enters the whole value again, the
// operation lists each object, and once the person saved it, the repeated
// call writes no object.
func TestReplaceCredentialOpensAReplaceForEveryConsumerAndWritesNoObject(t *testing.T) {
	egress := sharedEgress()
	fixture := newOrgFixture(t, sharedModel("token"), egress)
	seedSecret(t, fixture, sharedSecret, "token")

	result := replaceCredential(t, fixture, nil)
	require.Equal(t, fixture.credentials.pending(t).status.URL, result.URL)
	require.Contains(t, result.Message, sharedSecret)

	require.Len(t, fixture.credentials.opened, 1)
	request := fixture.credentials.opened[0]
	require.Equal(t, client.VerbUpdate, request.Verb)
	require.Equal(t, sharedSecret, request.Name)
	require.Empty(t, request.GenerateName)
	require.Equal(t, orgNS, request.Namespace)
	require.Equal(t, client.ModeApply, request.Mode)
	require.ElementsMatch(t, []client.Consumer{
		{Kind: "ModelConfig", Name: "claude"},
		{Kind: "EgressPolicy", Name: "github"},
	}, request.Consumers)
	require.Equal(t, []string{"token"}, request.Fields.Required)
	require.True(t, request.Fields.Properties["token"].WriteOnly)

	fixture.credentials.save(t, fixture.dyn, "rotated-value")
	text, failed := fixture.call(t, ToolReplaceOrganizationCredential, replaceArguments(nil))
	require.False(t, failed, text)
	require.NotContains(t, text, "rotated-value")
	var saved organizations.ResourceResult
	require.NoError(t, json.Unmarshal([]byte(text), &saved))
	require.False(t, saved.Pending, text)
	require.Equal(t, organizations.KindCredential, saved.Kind)
	require.Equal(t, sharedSecret, saved.Name)
	require.Equal(t, organizations.CredentialPresent, saved.Credentials[0].State)
	require.Len(t, fixture.credentials.opened, 2)
	require.Equal(t, fixture.credentials.opened[0], fixture.credentials.opened[1], "the repeated call finds the same operation")
	require.Equal(t, map[string]any{"token": encoded("rotated-value")}, secretData(t, fixture, sharedSecret))
	require.Zero(t, consumerWrites(fixture))
	destinations, _, err := unstructured.NestedSlice(fixture.get(t, egressGVR, orgNS, "github").Object, "spec", "destinations")
	require.NoError(t, err)
	want, _, err := unstructured.NestedSlice(egress.Object, "spec", "destinations")
	require.NoError(t, err)
	require.Equal(t, want, destinations)
}

// The operation asks for every key the Secret's consumers read, so the
// whole Secret credential-api writes keeps each of them.
func TestReplaceCredentialAsksForEveryKeyItsConsumersRead(t *testing.T) {
	fixture := newOrgFixture(t, sharedModel("apiKey"), sharedEgress())
	seedSecret(t, fixture, sharedSecret, "token")
	replaceCredential(t, fixture, nil)
	require.Len(t, fixture.credentials.opened, 1)
	fields := fixture.credentials.opened[0].Fields
	require.Equal(t, []string{"apiKey", "token"}, fields.Required)
	for _, key := range fields.Required {
		require.Equal(t, "string", fields.Properties[key].Type, key)
		require.True(t, fields.Properties[key].WriteOnly, key)
	}
}

func TestReplaceSharedCredentialKeepsExternalModelConsumersUnchanged(t *testing.T) {
	editable := sharedModel("token")
	external := editable.DeepCopy()
	external.SetName("chart-model")
	external.SetLabels(map[string]string{"app.kubernetes.io/managed-by": "Helm"})
	fixture := newOrgFixture(t, editable, external)
	seedSecret(t, fixture, sharedSecret, "token")

	replaceCredential(t, fixture, nil)
	require.Len(t, fixture.credentials.opened[0].Consumers, 2)
	fixture.credentials.save(t, fixture.dyn, "rotated-value")
	text, failed := fixture.call(t, ToolReplaceOrganizationCredential, replaceArguments(nil))
	require.False(t, failed, text)
	require.Zero(t, consumerWrites(fixture))
	require.Equal(t, external.Object, fixture.get(t, mcGVR, orgNS, "chart-model").Object)
	require.Equal(t, map[string]any{"token": encoded("rotated-value")}, secretData(t, fixture, sharedSecret))
}

func TestReplaceCredentialRefusals(t *testing.T) {
	for _, scenario := range []struct {
		name, prefix, contains string
		seed                   bool
		objects                func() []*unstructured.Unstructured
	}{
		{"unreferenced Secret", "not_found:", "nothing in " + orgNS + " uses key token", true, func() []*unstructured.Unstructured {
			return []*unstructured.Unstructured{model("claude", true)}
		}},
		{"only another key referenced", "not_found:", "uses key token", true, func() []*unstructured.Unstructured {
			return []*unstructured.Unstructured{sharedModel("apiKey")}
		}},
		{"consumer applied from git", "gitops_owned:", "mode commit", true, func() []*unstructured.Unstructured {
			consumer := sharedModel("token")
			consumer.SetLabels(fromGitLabels("payments"))
			return []*unstructured.Unstructured{consumer}
		}},
		{"read by a connector", "unsupported:", "a connector's credential cannot be entered yet", true, func() []*unstructured.Unstructured {
			return []*unstructured.Unstructured{sharedModel("token"), connector("gh", sharedSecret, "token")}
		}},
		{"a Secret that does not exist", "not_found:", "does not exist", false, func() []*unstructured.Unstructured {
			return []*unstructured.Unstructured{sharedModel("token")}
		}},
		{"not a credential Secret", "invalid_request:", "must start with tenant-credential-", true, nil},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			var objects []*unstructured.Unstructured
			if scenario.objects != nil {
				objects = scenario.objects()
			}
			fixture := newOrgFixture(t, runtimeObjects(objects)...)
			if scenario.seed {
				seedSecret(t, fixture, sharedSecret, "token")
			}
			secret := sharedSecret
			if scenario.objects == nil {
				secret = "other-secret"
			}
			text, failed := fixture.call(t, ToolReplaceOrganizationCredential, replaceArguments(map[string]any{"secret": secret}))
			require.True(t, failed, text)
			require.True(t, strings.HasPrefix(text, scenario.prefix), text)
			require.Contains(t, text, scenario.contains)
			require.NotContains(t, text, `"elicitation":`)
			require.Empty(t, fixture.credentials.opened)
			if scenario.seed {
				require.Equal(t, map[string]any{"token": encoded(liveValue)}, secretData(t, fixture, sharedSecret))
			}
		})
	}
}

func runtimeObjects(objects []*unstructured.Unstructured) []runtime.Object {
	out := make([]runtime.Object, 0, len(objects))
	for _, object := range objects {
		out = append(out, object)
	}
	return out
}

func gitManifest(t *testing.T, object *unstructured.Unstructured) []byte {
	t.Helper()
	file := object.DeepCopy()
	file.SetNamespace("")
	raw, err := yaml.Marshal(file.Object)
	require.NoError(t, err)
	return raw
}

// In commit mode the pull request carries the encrypted Secret credential-api
// made, taken from the operation's status, and no consumer file.
func TestReplaceCredentialCommitsTheSecretOnly(t *testing.T) {
	modelFile, egressFile := paymentsPath+"/modelconfig-claude.yaml", paymentsPath+"/egresspolicy-github.yaml"
	base := map[string][]byte{
		modelFile:                            gitManifest(t, sharedModel("token")),
		egressFile:                           gitManifest(t, sharedEgress()),
		paymentsPath + "/kustomization.yaml": []byte("resources:\n  - modelconfig-claude.yaml\n  - egresspolicy-github.yaml\n"),
	}
	secretFile := paymentsPath + "/" + sharedSecret + "-secret.enc.yaml"
	liveModel, liveEgress := sharedModel("token"), sharedEgress()
	liveModel.SetLabels(fromGitLabels("payments"))
	liveEgress.SetLabels(fromGitLabels("payments"))
	fixture, forge := commitFixture(t, base, liveModel, liveEgress)
	seedSecret(t, fixture, sharedSecret, "token")

	replaceCredential(t, fixture, map[string]any{"mode": "commit"})
	require.Equal(t, 1, kustomizationReads(fixture.dyn), "the replace reads the consumers' Kustomization once")
	request := fixture.credentials.opened[0]
	require.Equal(t, client.ModeCommit, request.Mode)
	require.Equal(t, client.VerbUpdate, request.Verb)
	require.NotEmpty(t, request.Recipients)
	require.Equal(t, []string{"token"}, request.Fields.Required)
	require.Empty(t, forge.PullRequests())

	operation := fixture.credentials.save(t, fixture.dyn, "rotated-value")
	text, failed := fixture.call(t, ToolReplaceOrganizationCredential, replaceArguments(map[string]any{"mode": "commit"}))
	require.False(t, failed, text)
	require.Len(t, forge.PullRequests(), 1)
	head := forge.Files(mcRepo, forge.PullRequests()[0].Head)
	require.Equal(t, base[modelFile], head[modelFile])
	require.Equal(t, base[egressFile], head[egressFile])
	require.Equal(t, operation.status.File, string(head[secretFile]))
	require.Contains(t, string(head[secretFile]), "ENC[AES256_GCM,")
	require.NotContains(t, head, paymentsPath+"/destinations.yaml")
	for _, raw := range head {
		require.NotContains(t, string(raw), "rotated-value")
	}
	require.Zero(t, consumerWrites(fixture))
}

// In commit mode the person confirms what git applies after the merge: a
// consumer file that git changed ahead of Flux is the consumer the page
// lists, not the live object.
func TestReplaceCredentialInCommitModeConfirmsTheConsumersInGit(t *testing.T) {
	modelFile, egressFile := paymentsPath+"/modelconfig-claude.yaml", paymentsPath+"/egresspolicy-github.yaml"
	auth := map[string]any{"header": "Authorization", "secretKeyRef": map[string]any{"name": sharedSecret, "key": "token"}}
	inGit := egressPolicy("github", map[string]any{"origin": "https://api.github.example.com", "authentication": auth})
	base := map[string][]byte{
		modelFile:                            gitManifest(t, sharedModel("token")),
		egressFile:                           gitManifest(t, inGit),
		paymentsPath + "/kustomization.yaml": []byte("resources:\n  - modelconfig-claude.yaml\n  - egresspolicy-github.yaml\n"),
	}
	liveModel, liveEgress := sharedModel("token"), sharedEgress()
	liveModel.SetLabels(fromGitLabels("payments"))
	liveEgress.SetLabels(fromGitLabels("payments"))
	remote := &movingRemote{
		directory: paymentsPath,
		move:      map[string][]byte{egressFile: nil},
	}
	fixture, repository := commitFixtureWith(t, base, func(fake *forgetest.Remote) organizations.GitHubRemote {
		remote.Remote = fake
		return remote
	}, liveModel, liveEgress)
	seedSecret(t, fixture, sharedSecret, "token")

	replaceCredential(t, fixture, map[string]any{"mode": "commit"})
	require.NotContains(t, repository.Files(mcRepo, "main"), egressFile)
	require.Equal(t, []client.Consumer{
		{Kind: "EgressPolicy", Name: "github"},
		{Kind: "ModelConfig", Name: "claude"},
	}, fixture.credentials.opened[0].Consumers)
}

// In commit mode a consumer written live is refused, as the set tools refuse
// it: no file in git defines it, so its Secret stays out of git.
func TestReplaceCredentialCommitRefusesALiveConsumer(t *testing.T) {
	liveModel := sharedModel("token")
	liveModel.SetLabels(fromGitLabels("payments"))
	fixture, forge := commitFixture(t, map[string][]byte{paymentsPath + "/modelconfig-claude.yaml": gitManifest(t, sharedModel("token"))}, liveModel, sharedEgress())
	seedSecret(t, fixture, sharedSecret, "token")
	text, failed := fixture.call(t, ToolReplaceOrganizationCredential, replaceArguments(map[string]any{"mode": "commit"}))
	require.True(t, failed, text)
	require.True(t, strings.HasPrefix(text, "conflict:"), text)
	require.Contains(t, text, "EgressPolicy "+orgNS+"/github was written live")
	require.NotContains(t, text, `"elicitation":`)
	require.Empty(t, fixture.credentials.opened)
	require.Empty(t, forge.PullRequests())
}

// A consumer tool's operation lists every live object that names the
// Secret, the planned write in place of its live object.
func TestCredentialOperationListsLiveConsumers(t *testing.T) {
	t.Run("planned write replaces its live object", func(t *testing.T) {
		fixture := newOrgFixture(t, model("claude", true))
		prepareModelOperation(t, fixture, map[string]any{"credentialKey": "token"})
		require.Equal(t, []client.Consumer{{Kind: "ModelConfig", Name: "claude"}}, fixture.credentials.opened[0].Consumers)
	})
	t.Run("another object that sends the Secret", func(t *testing.T) {
		auth := map[string]any{"header": "x-api-key", "secretKeyRef": map[string]any{"name": claudeSecret, "key": "apiKey"}}
		fixture := newOrgFixture(t, egressPolicy("anthropic", map[string]any{"origin": "https://api.anthropic.com", "authentication": auth}))
		prepareModelOperation(t, fixture, map[string]any{"credentialSecret": claudeSecret})
		require.Equal(t, []client.Consumer{
			{Kind: "ModelConfig", Name: "claude"},
			{Kind: "EgressPolicy", Name: "anthropic"},
		}, fixture.credentials.opened[0].Consumers)
	})
}
