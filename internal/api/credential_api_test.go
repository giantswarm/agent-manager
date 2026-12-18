package api

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"filippo.io/age"
	"github.com/giantswarm/credential-api/client"
	"github.com/giantswarm/gitops-commit/sopsenc"
	"github.com/giantswarm/mcp-oauth/handler"
	"github.com/giantswarm/mcp-oauth/providers"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	"github.com/giantswarm/agent-manager/internal/organizations"
)

// newModelCredential is the name credential-api gives the new credential of
// model claude in the fake.
const newModelCredential = "tenant-credential-modelconfig-claude-x7k2q" // #nosec G101 -- a Secret's name

func liveAPIKeySecret(t *testing.T, fixture *orgFixture, ns string) string {
	t.Helper()
	model := fixture.get(t, mcGVR, ns, "claude")
	require.NotNil(t, model)
	secret, _, err := unstructured.NestedString(model.Object, "spec", "apiKeySecret")
	require.NoError(t, err)
	return secret
}

// A new model's credential is entered on credential-api's page: the call
// opens an operation for a new credential, writes nothing and answers a URL
// elicitation of the operation's page; the call repeated after the person's save writes the model naming
// the credential credential-api made.
func TestANewCredentialIsEnteredOnCredentialAPIsPageThenTheObjectIsWritten(t *testing.T) {
	fixture := newOrgFixture(t)
	result := prepareModelOperation(t, fixture, nil)
	require.Nil(t, fixture.get(t, mcGVR, orgNS, "claude"))

	require.Len(t, fixture.credentials.opened, 1)
	request := fixture.credentials.opened[0]
	require.Equal(t, client.VerbCreate, request.Verb)
	require.Equal(t, "tenant-credential-modelconfig-claude-", request.GenerateName)
	require.Empty(t, request.Name)
	require.Equal(t, client.ModeApply, request.Mode)
	require.Equal(t, orgNS, request.Namespace)
	require.Equal(t, client.Person{Issuer: "https://identity.example.com", Subject: "a"}, request.Person)
	require.Equal(t, []client.Consumer{{Kind: "ModelConfig", Name: "claude"}}, request.Consumers)
	require.Equal(t, []string{"apiKey"}, request.Fields.Required)
	require.Equal(t, "string", request.Fields.Properties["apiKey"].Type)
	require.True(t, request.Fields.Properties["apiKey"].WriteOnly)
	operation := fixture.credentials.pending(t)
	require.Equal(t, operation.status.ID, result.OperationID)
	require.Equal(t, operation.status.URL, result.URL)

	again := prepareModelOperation(t, fixture, nil)
	require.Equal(t, result.OperationID, again.OperationID, "the repeated call finds the same operation")
	require.Len(t, fixture.credentials.operations, 1)
	require.Nil(t, fixture.get(t, mcGVR, orgNS, "claude"))

	_, saved := saveAndRepeat(t, fixture, "synthetic-value", ToolSetOrganizationModel, modelArguments(nil))
	require.Equal(t, newModelCredential, saved.Credentials[0].Secret)
	require.Equal(t, organizations.CredentialPresent, saved.Credentials[0].State)
	require.Empty(t, saved.Credentials[0].Next, "a saved credential asks nothing of the person")
	require.Equal(t, newModelCredential, liveAPIKeySecret(t, fixture, orgNS))
}

// In commit mode the person's save makes an encrypted file for the
// repository's recipients; the repeated call takes it from the operation's
// status and opens one pull request with the model and the encrypted Secret,
// writing nothing live.
func TestANewCredentialInCommitModeLandsInOnePullRequest(t *testing.T) {
	fixture, forge := commitFixture(t, nil)
	arguments := modelArguments(map[string]any{"mode": "commit"})
	result := prepareModelOperation(t, fixture, arguments)
	request := fixture.credentials.opened[0]
	require.Equal(t, client.ModeCommit, request.Mode)
	require.NotEmpty(t, request.Recipients)
	require.Empty(t, forge.PullRequests())

	operation, saved := saveAndRepeat(t, fixture, "synthetic-value", ToolSetOrganizationModel, arguments)
	require.False(t, saved.Pending)
	require.Equal(t, organizations.CredentialCommitted, saved.Credentials[0].State)
	require.Len(t, forge.PullRequests(), 1)
	head := forge.Files(mcRepo, forge.PullRequests()[0].Head)
	model := parseFile(t, head[paymentsPath+"/modelconfig-claude.yaml"])
	secret, _, _ := unstructured.NestedString(model.Object, "spec", "apiKeySecret")
	require.Equal(t, newModelCredential, secret)
	secretFile := paymentsPath + "/" + newModelCredential + "-secret.enc.yaml"
	require.Equal(t, operation.status.File, string(head[secretFile]))
	require.NotContains(t, head, paymentsPath+"/destinations.yaml")
	for _, raw := range head {
		require.NotContains(t, string(raw), "synthetic-value")
	}
	require.Contains(t, commitFiles(t, mustJSON(t, saved)), secretFile)
	require.Equal(t, operation.status.ID, result.OperationID)
	require.Nil(t, fixture.get(t, mcGVR, orgNS, "claude"), "nothing live")
	requireNoSecret(t, fixture, newModelCredential)
}

func TestCommitRejectsModelAtSecretPathBeforeOpeningCredentialPage(t *testing.T) {
	for _, dryRun := range []bool{true, false} {
		fixture, repository := commitFixture(t, map[string][]byte{
			".sops.yaml": sopsCovering(t, `^agent-platform/organizations/.*(secret|credential).*.yaml$`),
		})
		arguments := modelArguments(map[string]any{
			"name": "claude-credential", "mode": "commit", "dryRun": dryRun,
		})
		answer, failed := fixture.call(t, ToolSetOrganizationModel, arguments)
		require.True(t, failed, answer)
		require.Contains(t, answer, "only v1 Secrets may be written to a secret file")
		require.Empty(t, fixture.credentials.opened)
		require.Empty(t, repository.PullRequests())
	}
}

func TestCommitRejectsModelWhenTheSOPSRuleChangesDuringCredentialEntry(t *testing.T) {
	fixture, repository := commitFixture(t, nil)
	arguments := modelArguments(map[string]any{"mode": "commit"})
	prepareModelOperation(t, fixture, arguments)
	fixture.credentials.save(t, fixture.dyn, "synthetic-value")

	rules := strings.ReplaceAll(
		string(repository.Files(mcRepo, "main")[".sops.yaml"]),
		`.*\.enc\.yaml$`,
		`.*\.yaml$`,
	)
	require.NoError(t, repository.Commit(t.Context(), mcRepo, "main", "widen SOPS rule", map[string][]byte{".sops.yaml": []byte(rules)}))

	answer, failed := fixture.call(t, ToolSetOrganizationModel, arguments)
	require.True(t, failed, answer)
	require.Contains(t, answer, "only v1 Secrets may be written to a secret file")
	require.Len(t, fixture.credentials.opened, 1)
	require.Empty(t, repository.PullRequests())
}

func mustJSON(t *testing.T, value any) string {
	t.Helper()
	raw, err := json.Marshal(value)
	require.NoError(t, err)
	return string(raw)
}

// In commit mode the encrypted file is committed only when its plaintext
// metadata is the operation's: the Secret credential-api named in the
// operation's namespace, the keys asked for and the recipients sent. Any
// other file is refused with conflict and no pull request opens.
func TestCommitModeRefusesAnEncryptedFileThatIsNotTheOperations(t *testing.T) {
	other, err := age.GenerateX25519Identity()
	require.NoError(t, err)
	for name, tamper := range map[string]func(*sopsenc.Secret, *[]string){
		"another name":      func(secret *sopsenc.Secret, _ *[]string) { secret.Name = "tenant-credential-other" },
		"another namespace": func(secret *sopsenc.Secret, _ *[]string) { secret.Namespace = "agents-other" },
		"another key": func(secret *sopsenc.Secret, _ *[]string) {
			secret.Data = map[string][]byte{"token": []byte("synthetic-value")}
		},
		"an extra key":      func(secret *sopsenc.Secret, _ *[]string) { secret.Data["extra"] = []byte("synthetic-value") },
		"another recipient": func(_ *sopsenc.Secret, recipients *[]string) { *recipients = []string{other.Recipient().String()} },
		"an extra recipient": func(_ *sopsenc.Secret, recipients *[]string) {
			*recipients = append(*recipients, other.Recipient().String())
		},
	} {
		t.Run(name, func(t *testing.T) {
			fixture, forge := commitFixture(t, nil)
			fixture.credentials.tamper = tamper
			arguments := modelArguments(map[string]any{"mode": "commit"})
			prepareModelOperation(t, fixture, arguments)
			fixture.credentials.save(t, fixture.dyn, "synthetic-value")
			text, failed := fixture.call(t, ToolSetOrganizationModel, arguments)
			require.True(t, failed, text)
			require.True(t, strings.HasPrefix(text, "conflict:"), text)
			require.Contains(t, text, "encrypted file of credential "+newModelCredential)
			require.NotContains(t, text, "synthetic-value")
			require.Empty(t, forge.PullRequests())
			require.Nil(t, fixture.get(t, mcGVR, orgNS, "claude"))
		})
	}
}

// The objects are written naming the Secret the operation reports, so in
// either mode an operation that saved another Secret than the one asked for
// is refused with conflict and nothing is written: for a create the name
// must be generated from the generateName sent, for an update it is the name
// sent.
func TestAnOperationThatSavedAnotherSecretIsRefused(t *testing.T) {
	for name, savedAs := range map[string]string{ // #nosec G101 -- Secret names, no values
		"another Secret":  "tenant-credential-other",
		"no random part":  "tenant-credential-modelconfig-claude-",
		"no name at all":  "",
		"a longer prefix": "tenant-credential-modelconfig-claudex-x7k2q",
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newOrgFixture(t)
			prepareModelOperation(t, fixture, nil)
			operation := fixture.credentials.pending(t)
			operation.status.Name = savedAs
			if savedAs == "" {
				operation.status.Name = "tenant-credential-unnamed"
			}
			fixture.credentials.save(t, fixture.dyn, "synthetic-value")
			if savedAs == "" {
				operation.status.Name = ""
			}
			text, failed := fixture.call(t, ToolSetOrganizationModel, modelArguments(nil))
			require.True(t, failed, text)
			require.True(t, strings.HasPrefix(text, "conflict:"), text)
			require.Contains(t, text, "not the one asked for")
			require.Nil(t, fixture.get(t, mcGVR, orgNS, "claude"), "no model names the other Secret")
		})
	}
}

// An object may name any existing credential of its namespace: the caller's
// RBAC on the object decides where it is sent. A second object on an
// existing credential, sending it to another provider or origin, opens no
// operation and asks nothing of the person.
func TestASecondObjectOnAnExistingCredentialAsksNothing(t *testing.T) {
	fixture := newOrgFixture(t, model("claude", true))
	seedSecret(t, fixture, claudeSecret, "apiKey")
	text, failed := fixture.call(t, ToolSetOrganizationModel, map[string]any{"organization": "payments", "name": "gpt", "provider": "OpenAI", "model": "gpt-5", "credentialSecret": claudeSecret})
	require.False(t, failed, text)
	var result organizations.ResourceResult
	require.NoError(t, json.Unmarshal([]byte(text), &result))
	require.False(t, result.Pending, text)
	require.Equal(t, organizations.CredentialPresent, result.Credentials[0].State)
	require.Empty(t, result.Credentials[0].Next)
	require.Empty(t, fixture.credentials.opened)
	gpt := fixture.get(t, mcGVR, orgNS, "gpt")
	require.NotNil(t, gpt)
	require.Equal(t, claudeSecret, gpt.Object["spec"].(map[string]any)["apiKeySecret"])

	text, failed = fixture.call(t, ToolSetOrganizationEgress, map[string]any{"organization": "payments", "name": "anthropic", "destinations": []any{
		map[string]any{"origin": "https://api.anthropic.com", "credentialHeader": "x-api-key", "credentialSecret": claudeSecret, "credentialKey": "apiKey"},
	}})
	require.False(t, failed, text)
	require.Empty(t, fixture.credentials.opened)
	require.NotNil(t, fixture.get(t, egressGVR, orgNS, "anthropic"))
}

// A new credential without credentialSecret is always a new Secret, even
// where an existing one of the namespace could serve: nothing is reused that
// the caller did not name.
func TestANewCredentialWithoutCredentialSecretIsANewSecret(t *testing.T) {
	fixture := newOrgFixture(t)
	seedSecret(t, fixture, sharedSecret, "apiKey")
	prepareModelOperation(t, fixture, nil)
	require.Len(t, fixture.credentials.opened, 1)
	require.Equal(t, client.VerbCreate, fixture.credentials.opened[0].Verb)
	require.Equal(t, "tenant-credential-modelconfig-claude-", fixture.credentials.opened[0].GenerateName)
	require.Empty(t, fixture.credentials.opened[0].Name)
}

// A caller who may not create the credential Secret is refused by the
// existence dry run, before any operation opens: the namespace's RBAC
// decides who may name or enter a credential.
func TestACallerWhoMayNotCreateTheSecretIsRefused(t *testing.T) {
	fixture := newOrgFixture(t)
	seedSecret(t, fixture, sharedSecret, "apiKey")
	fixture.dyn.PrependReactor("create", "secrets", func(action k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(action.GetResource().GroupResource(), "", errors.New("RBAC: an editor may not create Secrets"))
	})
	for name, arguments := range map[string]map[string]any{
		"an existing credential": modelArguments(map[string]any{"credentialSecret": sharedSecret}),
		"a new credential":       modelArguments(nil),
	} {
		t.Run(name, func(t *testing.T) {
			text, failed := fixture.call(t, ToolSetOrganizationModel, arguments)
			require.True(t, failed, text)
			require.True(t, strings.HasPrefix(text, "forbidden:"), text)
			require.Empty(t, fixture.credentials.opened)
			require.Nil(t, fixture.get(t, mcGVR, orgNS, "claude"))
		})
	}
}

// An operation the person cancelled ends the write: the repeated call is
// refused with conflict and writes nothing.
func TestACancelledCredentialOperationWritesNothing(t *testing.T) {
	fixture := newOrgFixture(t)
	firstAttempt := map[string]any{argRequestID: "first"}
	first := prepareModelOperation(t, fixture, firstAttempt)
	fixture.credentials.cancel(t)
	text, failed := fixture.call(t, ToolSetOrganizationModel, modelArguments(firstAttempt))
	require.True(t, failed, text)
	require.True(t, strings.HasPrefix(text, "conflict:"), text)
	require.Contains(t, text, "cancelled")
	require.Nil(t, fixture.get(t, mcGVR, orgNS, "claude"))
	next := prepareModelOperation(t, fixture, map[string]any{argRequestID: "second"})
	require.NotEqual(t, first.OperationID, next.OperationID)
	require.Len(t, fixture.credentials.operations, 2)
}

// Without credential-api the credential form takes the value: with neither
// it nor a credential UI URL a write that needs a person to enter a
// credential is refused, and one whose credential is present is written.
func TestWithoutCredentialAPIACredentialCannotBeEntered(t *testing.T) {
	fixture := newOrgFixtureWith(t, func(cfg *organizations.Config) { cfg.CredentialAPI = nil })
	text, failed := fixture.call(t, ToolSetOrganizationModel, modelArguments(nil))
	require.True(t, failed, text)
	require.True(t, strings.HasPrefix(text, "unsupported:"), text)
	require.Contains(t, text, "no credential UI URL is configured")
	require.Nil(t, fixture.get(t, mcGVR, orgNS, "claude"))

	seedSecret(t, fixture, "tenant-credential-claude", "apiKey")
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

// A connector's credential cannot be entered yet: a connector write that
// needs one is refused before any operation opens, and so is
// replacing a credential a connector reads.
func TestAConnectorsCredentialIsRefused(t *testing.T) {
	fixture := newOrgFixture(t)
	text, failed := fixture.call(t, ToolSetOrganizationConnector, map[string]any{"organization": "payments", "name": "gh", "url": "https://mcp.github.example/mcp", "credentialHeader": "Authorization"})
	require.True(t, failed, text)
	require.True(t, strings.HasPrefix(text, "unsupported:"), text)
	require.Contains(t, text, "a connector's credential cannot be entered yet")
	require.Empty(t, fixture.credentials.opened)
	require.Nil(t, fixture.get(t, connGVR, orgNS, "gh"))

	fixture = newOrgFixture(t, connector("gh", ghSecret, "token"))
	seedSecret(t, fixture, ghSecret, "token")
	text, failed = fixture.call(t, ToolReplaceOrganizationCredential, map[string]any{"organization": "payments", "secret": ghSecret, "key": "token"})
	require.True(t, failed, text)
	require.True(t, strings.HasPrefix(text, "unsupported:"), text)
	require.Empty(t, fixture.credentials.opened)
}
