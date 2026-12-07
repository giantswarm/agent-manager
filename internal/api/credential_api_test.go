package api

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/giantswarm/credential-api/client"
	"github.com/giantswarm/credential-api/destinations"
	"github.com/giantswarm/mcp-oauth/handler"
	"github.com/giantswarm/mcp-oauth/providers"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/giantswarm/agent-manager/internal/organizations"
)

// newModelCredential is the name credential-api gives the new credential of
// model claude in the fake.
const newModelCredential = "tenant-credential-modelconfig-claude-x7k2q" // #nosec G101 -- a Secret's name

// listEntry is the entry of secret in the stored credential-destinations list
// of ns.
func listEntry(t *testing.T, fixture *orgFixture, ns, secret string) []string {
	t.Helper()
	list := fixture.get(t, configMapGVR, ns, destinations.ConfigMapName)
	require.NotNil(t, list, "the credential-destinations list of %s", ns)
	data, _, err := unstructured.NestedStringMap(list.Object, "data")
	require.NoError(t, err)
	return destinations.List(data).Entry(secret)
}

func liveAPIKeySecret(t *testing.T, fixture *orgFixture, ns string) string {
	t.Helper()
	model := fixture.get(t, mcGVR, ns, "claude")
	require.NotNil(t, model)
	secret, _, err := unstructured.NestedString(model.Object, "spec", "apiKeySecret")
	require.NoError(t, err)
	return secret
}

// A new model's credential is entered on credential-api's page: the call
// opens an operation for a new credential, writes nothing and answers
// pending; the call repeated after the person's save writes the model naming
// the credential credential-api made.
func TestANewCredentialIsEnteredOnCredentialAPIsPageThenTheObjectIsWritten(t *testing.T) {
	fixture := newOrgFixture(t)
	result := prepareModelOperation(t, fixture, nil)
	require.True(t, result.Pending)
	require.Equal(t, organizations.CredentialMissing, result.Credentials[0].State)
	require.Nil(t, fixture.get(t, mcGVR, orgNS, "claude"))

	require.Len(t, fixture.credentials.opened, 1)
	request := fixture.credentials.opened[0]
	require.Equal(t, client.VerbCreate, request.Verb)
	require.Equal(t, "tenant-credential-modelconfig-claude", request.Secret)
	require.Equal(t, client.ModeApply, request.Mode)
	require.Equal(t, orgNS, request.Namespace)
	require.Equal(t, client.Person{Issuer: "https://identity.example.com", Subject: "a"}, request.Person)
	require.Equal(t, []client.Consumer{{Kind: "ModelConfig", Name: "claude", Destinations: []string{"provider:Anthropic"}}}, request.Consumers)
	require.Equal(t, []string{"apiKey"}, request.Fields.Required)
	require.Equal(t, "string", request.Fields.Properties["apiKey"].Type)
	require.True(t, request.Fields.Properties["apiKey"].WriteOnly)
	operation := fixture.credentials.pending(t)
	require.Equal(t, operation.status.ID, pendingElicitation(t, result).ElicitationID)
	require.Equal(t, operation.status.URL, result.Credentials[0].Elicitation.URL)

	again := prepareModelOperation(t, fixture, nil)
	require.Equal(t, pendingElicitation(t, result).ElicitationID, pendingElicitation(t, again).ElicitationID, "the repeated call finds the same operation")
	require.Nil(t, fixture.get(t, mcGVR, orgNS, "claude"))

	_, saved := saveAndRepeat(t, fixture, "synthetic-value", ToolSetOrganizationModel, modelArguments(nil))
	require.Equal(t, newModelCredential, saved.Credentials[0].Secret)
	require.Equal(t, organizations.CredentialPresent, saved.Credentials[0].State)
	require.Empty(t, saved.Credentials[0].Next, "a saved credential asks nothing of the person")
	require.Nil(t, saved.Credentials[0].Elicitation)
	require.Equal(t, newModelCredential, liveAPIKeySecret(t, fixture, orgNS))
	require.Equal(t, []string{"provider:Anthropic"}, listEntry(t, fixture, orgNS, newModelCredential))
}

// In commit mode the person's save makes an encrypted file for the
// repository's recipients; the repeated call opens one pull request with the
// model, the encrypted Secret and the whole destination list, writes nothing
// live and acknowledges the file.
func TestANewCredentialInCommitModeLandsInOnePullRequest(t *testing.T) {
	fixture, forge := commitFixture(t, nil)
	arguments := modelArguments(map[string]any{"mode": "commit"})
	result := prepareModelOperation(t, fixture, arguments)
	request := fixture.credentials.opened[0]
	require.Equal(t, client.ModeCommit, request.Mode)
	require.NotEmpty(t, request.Recipients)
	require.Empty(t, forge.PullRequests())

	operation, saved := saveAndRepeat(t, fixture, "synthetic-value", ToolSetOrganizationModel, arguments)
	require.Equal(t, organizations.CredentialCommitted, saved.Credentials[0].State)
	require.Len(t, forge.PullRequests(), 1)
	head := forge.Files(mcRepo, forge.PullRequests()[0].Head)
	model := parseFile(t, head[paymentsPath+"/modelconfig-claude.yaml"])
	secret, _, _ := unstructured.NestedString(model.Object, "spec", "apiKeySecret")
	require.Equal(t, newModelCredential, secret)
	secretFile := paymentsPath + "/" + newModelCredential + "-secret.enc.yaml"
	require.Equal(t, string(operation.file), string(head[secretFile]))
	list := parseFile(t, head[paymentsPath+"/destinations.yaml"])
	require.Equal(t, destinations.ConfigMapName, list.GetName())
	data, _, err := unstructured.NestedStringMap(list.Object, "data")
	require.NoError(t, err)
	require.Equal(t, []string{"provider:Anthropic"}, destinations.List(data).Entry(newModelCredential))
	for _, raw := range head {
		require.NotContains(t, string(raw), "synthetic-value")
	}
	require.Contains(t, commitFiles(t, mustJSON(t, saved)), secretFile)
	require.Equal(t, []string{pendingElicitation(t, result).ElicitationID}, fixture.credentials.acked)
	require.Nil(t, fixture.get(t, mcGVR, orgNS, "claude"), "nothing live")
	requireNoSecret(t, fixture, newModelCredential)
}

func mustJSON(t *testing.T, value any) string {
	t.Helper()
	raw, err := json.Marshal(value)
	require.NoError(t, err)
	return string(raw)
}

// In commit mode a namespace with neither a live destination list nor a list
// file in git is refused: credential-api opens no operation there.
func TestCommitModeWithoutADestinationListIsRefused(t *testing.T) {
	fixture, forge := commitFixture(t, nil)
	require.NoError(t, fixture.dyn.Tracker().Delete(configMapGVR, orgNS, destinations.ConfigMapName))
	text, failed := fixture.call(t, ToolSetOrganizationModel, modelArguments(map[string]any{"mode": "commit"}))
	require.True(t, failed, text)
	require.True(t, strings.HasPrefix(text, "conflict:"), text)
	require.Contains(t, text, "the platform has not set namespace "+orgNS+" up for credentials yet")
	require.Empty(t, fixture.credentials.operations)
	require.Empty(t, forge.PullRequests())
}

// A namespace the platform has not set up, without its destination list, is
// refused: credential-api opens no operation there.
func TestANamespaceWithoutADestinationListIsRefused(t *testing.T) {
	fixture := newOrgFixture(t)
	text, failed := fixture.call(t, ToolSetOrganizationModel, modelArguments(nil))
	require.True(t, failed, text)
	require.True(t, strings.HasPrefix(text, "conflict:"), text)
	require.Contains(t, text, "the platform has not set namespace "+orgNS+" up for credentials yet")
	require.Nil(t, fixture.get(t, mcGVR, orgNS, "claude"))
	require.Len(t, fixture.credentials.opened, 1)
	require.Empty(t, fixture.credentials.operations)
}

// A credential whose destination list entry would exceed its size limit is
// refused with conflict, without the advice to start over: a repeat cannot
// succeed while no destination is removed.
func TestAFullDestinationListIsRefused(t *testing.T) {
	fixture := newOrgFixture(t)
	ensureDestinationLists(t, fixture)
	fixture.credentials.mu.Lock()
	fixture.credentials.listFull = true
	fixture.credentials.mu.Unlock()
	text, failed := fixture.call(t, ToolSetOrganizationModel, modelArguments(nil))
	require.True(t, failed, text)
	require.True(t, strings.HasPrefix(text, "conflict:"), text)
	require.Contains(t, text, "would exceed its size limit")
	require.NotContains(t, text, "another requestId")
	require.Nil(t, fixture.get(t, mcGVR, orgNS, "claude"))
	require.Empty(t, fixture.credentials.operations)
}

// A new credential of the model's own name reuses a credential the list
// already allows where the model sends it: no operation opens, and the model
// names that credential.
func TestANewCredentialReusesAListedCredentialThatAllowsItsDestinations(t *testing.T) {
	fixture := newOrgFixture(t)
	seedUsableSecret(t, fixture, "tenant-credential-shared", "apiKey", "provider:Anthropic")
	text, failed := fixture.call(t, ToolSetOrganizationModel, modelArguments(nil))
	require.False(t, failed, text)
	var result organizations.ResourceResult
	require.NoError(t, json.Unmarshal([]byte(text), &result))
	require.False(t, result.Pending, text)
	require.Equal(t, "tenant-credential-shared", result.Credentials[0].Secret)
	require.Equal(t, organizations.CredentialPresent, result.Credentials[0].State)
	require.Empty(t, result.Credentials[0].Next, "a reused credential asks nothing of the person")
	require.Empty(t, fixture.credentials.opened)
	require.Equal(t, "tenant-credential-shared", liveAPIKeySecret(t, fixture, orgNS))
}

// A listed credential that does not allow where the model sends it, or that
// another object reads with another key, is not reused.
func TestANewCredentialDoesNotReuseACredentialThatCannotServeIt(t *testing.T) {
	for name, seed := range map[string]func(t *testing.T, fixture *orgFixture){
		"another destination": func(t *testing.T, fixture *orgFixture) {
			seedUsableSecret(t, fixture, "tenant-credential-shared", "apiKey", "provider:OpenAI")
		},
		"another key": func(t *testing.T, fixture *orgFixture) {
			seedUsableSecret(t, fixture, "tenant-credential-shared", "token", "provider:Anthropic")
			auth := map[string]any{"header": "x-api-key", "secretKeyRef": map[string]any{"name": "tenant-credential-shared", "key": "token"}}
			require.NoError(t, fixture.dyn.Tracker().Create(egressGVR, egressPolicy("anthropic", map[string]any{"origin": "https://api.anthropic.com", "authentication": auth}), orgNS))
		},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newOrgFixture(t)
			seed(t, fixture)
			result := prepareModelOperation(t, fixture, nil)
			require.Equal(t, "tenant-credential-modelconfig-claude", result.Credentials[0].Secret)
			require.Len(t, fixture.credentials.opened, 1)
		})
	}
}

// An existing credential the list does not allow where the written object
// sends it asks the person to allow it: the operation names no field, and
// once allowed, the repeated call writes the object.
func TestAnExistingCredentialIsAllowedForANewDestination(t *testing.T) {
	fixture := newOrgFixture(t)
	seedUsableSecret(t, fixture, "tenant-credential-shared", "apiKey", "provider:OpenAI")
	arguments := modelArguments(map[string]any{"credentialSecret": sharedSecret})
	result := prepareModelOperation(t, fixture, arguments)
	require.Equal(t, organizations.CredentialDestinationsMissing, result.Credentials[0].State)
	require.Contains(t, result.Credentials[0].Next, "allow credential tenant-credential-shared")
	require.Nil(t, fixture.get(t, mcGVR, orgNS, "claude"))

	require.Len(t, fixture.credentials.opened, 1)
	request := fixture.credentials.opened[0]
	require.Equal(t, client.VerbUpdate, request.Verb)
	require.Empty(t, request.Fields.Properties)
	require.Equal(t, "tenant-credential-shared", request.Secret)
	require.Equal(t, []client.Consumer{{Kind: "ModelConfig", Name: "claude", Destinations: []string{"provider:Anthropic"}}}, request.Consumers)

	saveAndRepeat(t, fixture, "", ToolSetOrganizationModel, arguments)
	require.Equal(t, "tenant-credential-shared", liveAPIKeySecret(t, fixture, orgNS))
	require.ElementsMatch(t, []string{"provider:Anthropic", "provider:OpenAI"}, listEntry(t, fixture, orgNS, "tenant-credential-shared"))
	require.Equal(t, map[string]any{"apiKey": encoded(liveValue)}, secretData(t, fixture, "tenant-credential-shared"))
}

// An operation the person cancelled ends the write: the repeated call is
// refused with conflict and writes nothing.
func TestACancelledCredentialOperationWritesNothing(t *testing.T) {
	fixture := newOrgFixture(t)
	prepareModelOperation(t, fixture, nil)
	fixture.credentials.cancel(t)
	text, failed := fixture.call(t, ToolSetOrganizationModel, modelArguments(nil))
	require.True(t, failed, text)
	require.True(t, strings.HasPrefix(text, "conflict:"), text)
	require.Contains(t, text, "cancelled")
	require.Nil(t, fixture.get(t, mcGVR, orgNS, "claude"))
}

// Without credential-api a write that needs a person to enter a credential
// is refused; one whose credential is present is written.
func TestWithoutCredentialAPIACredentialCannotBeEntered(t *testing.T) {
	fixture := newOrgFixtureWith(t, func(cfg *organizations.Config) { cfg.CredentialAPI = nil })
	text, failed := fixture.call(t, ToolSetOrganizationModel, modelArguments(nil))
	require.True(t, failed, text)
	require.True(t, strings.HasPrefix(text, "unsupported:"), text)
	require.Contains(t, text, "no credential-api is configured")
	require.Nil(t, fixture.get(t, mcGVR, orgNS, "claude"))

	seedSecret(t, fixture, "tenant-credential-modelconfig-claude", "apiKey")
	text, failed = fixture.call(t, ToolSetOrganizationModel, modelArguments(nil))
	require.False(t, failed, text)
	require.NotNil(t, fixture.get(t, mcGVR, orgNS, "claude"))
}

// A delegated caller cannot open a credential operation: the person signs in
// on credential-api's page as themselves.
func TestADelegatedCallerCannotOpenACredentialOperation(t *testing.T) {
	fixture := newOrgFixture(t)
	fixture.ctx = handler.ContextWithUserInfo(t.Context(), &providers.UserInfo{Issuer: "https://identity.example.com", ClientID: "platform", ID: "a", Email: "alice@example.com", ActorSubject: "agent"})
	text, failed := fixture.call(t, ToolSetOrganizationModel, modelArguments(nil))
	require.True(t, failed, text)
	require.True(t, strings.HasPrefix(text, "unauthenticated:"), text)
	require.Empty(t, fixture.credentials.opened)
	require.Nil(t, fixture.get(t, mcGVR, orgNS, "claude"))
}

// A connector's credential cannot be entered or allowed yet: a connector
// write that needs either is refused before any operation opens, and so is
// replacing a credential a connector reads.
func TestAConnectorsCredentialIsRefused(t *testing.T) {
	fixture := newOrgFixture(t)
	text, failed := fixture.call(t, ToolSetOrganizationConnector, map[string]any{"organization": "payments", "name": "gh", "url": "https://mcp.github.example/mcp", "credentialHeader": "Authorization"})
	require.True(t, failed, text)
	require.True(t, strings.HasPrefix(text, "unsupported:"), text)
	require.Contains(t, text, "a connector's credential cannot be entered or allowed yet")
	require.Empty(t, fixture.credentials.opened)
	require.Nil(t, fixture.get(t, connGVR, orgNS, "gh"))

	fixture = newOrgFixture(t, connector("gh", ghSecret, "token"))
	seedSecret(t, fixture, ghSecret, "token")
	text, failed = fixture.call(t, ToolReplaceOrganizationCredential, map[string]any{"organization": "payments", "secret": ghSecret, "key": "token"})
	require.True(t, failed, text)
	require.True(t, strings.HasPrefix(text, "unsupported:"), text)
	require.Empty(t, fixture.credentials.opened)
}
