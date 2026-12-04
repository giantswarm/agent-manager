package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	apov1alpha1 "github.com/giantswarm/agent-platform-operator/api/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/giantswarm/agent-manager/internal/agents"
)

// modelBlock is the provider block key of the ModelConfig obj, or nil.
func modelBlock(t *testing.T, obj *unstructured.Unstructured, key string) map[string]any {
	t.Helper()
	require.NotNil(t, obj)
	block, _, err := unstructured.NestedMap(obj.Object, "spec", key)
	require.NoError(t, err)
	return block
}

// withSettings is model claude with the platform model's settings: prompt
// caching for 5m, a token limit of 32000 and a display name.
func withSettings() *unstructured.Unstructured {
	m := model("claude", true)
	m.SetAnnotations(map[string]string{agents.DisplayNameAnnotation: "Claude Sonnet", apov1alpha1.DefaultModelConfigAnnotation: "true"})
	_ = unstructured.SetNestedField(m.Object, map[string]any{"promptCaching": true, "cacheTTL": "5m", "maxTokens": int64(32000)}, "spec", "anthropic")
	return m
}

// A new Anthropic model caches for 5m by default and takes the token limit
// and the display name; promptCaching false turns the default off.
func TestSetModelNewAnthropicModelCachesByDefault(t *testing.T) {
	fixture := newOrgFixture(t)
	seedSecret(t, fixture, "tenant-credential-modelconfig-claude", "apiKey")
	text, failed := fixture.call(t, ToolSetOrganizationModel, map[string]any{"organization": "payments", "name": "claude", "provider": "Anthropic", "model": "claude-sonnet-5-5", "maxTokens": 32000, "displayName": "Claude Sonnet"})
	require.False(t, failed, text)
	live := fixture.get(t, mcGVR, orgNS, "claude")
	assert.Equal(t, map[string]any{"promptCaching": true, "cacheTTL": "5m", "maxTokens": int64(32000)}, modelBlock(t, live, "anthropic"))
	assert.Equal(t, "Claude Sonnet", live.GetAnnotations()[agents.DisplayNameAnnotation])

	fixture = newOrgFixture(t)
	seedSecret(t, fixture, "tenant-credential-modelconfig-claude", "apiKey")
	text, failed = fixture.call(t, ToolSetOrganizationModel, map[string]any{"organization": "payments", "name": "claude", "provider": "Anthropic", "model": "claude-sonnet-5-5", "promptCaching": false})
	require.False(t, failed, text)
	assert.Equal(t, map[string]any{"promptCaching": false}, modelBlock(t, fixture.get(t, mcGVR, orgNS, "claude"), "anthropic"))
}

// An update that omits the settings keeps them, also caching that is off:
// only a new model gets the default. Each argument changes its own setting;
// "" and 0 remove the display name and the token limit.
func TestSetModelUpdateKeepsTheStoredSettings(t *testing.T) {
	fixture := newOrgFixture(t, withSettings())
	seedSecret(t, fixture, "tenant-credential-claude", "apiKey")
	text, failed := fixture.call(t, ToolSetOrganizationModel, map[string]any{"organization": "payments", "name": "claude", "model": "claude-opus-5"})
	require.False(t, failed, text)
	live := fixture.get(t, mcGVR, orgNS, "claude")
	assert.Equal(t, "claude-opus-5", liveModelSpec(t, fixture))
	assert.Equal(t, map[string]any{"promptCaching": true, "cacheTTL": "5m", "maxTokens": int64(32000)}, modelBlock(t, live, "anthropic"))
	assert.Equal(t, "Claude Sonnet", live.GetAnnotations()[agents.DisplayNameAnnotation])

	text, failed = fixture.call(t, ToolSetOrganizationModel, map[string]any{"organization": "payments", "name": "claude", "cacheTTL": "1h", "maxTokens": 0, "displayName": ""})
	require.False(t, failed, text)
	live = fixture.get(t, mcGVR, orgNS, "claude")
	assert.Equal(t, map[string]any{"promptCaching": true, "cacheTTL": "1h"}, modelBlock(t, live, "anthropic"))
	assert.NotContains(t, live.GetAnnotations(), agents.DisplayNameAnnotation)
	assert.True(t, marked(live), "the default mark stays")

	off := model("claude", true)
	_ = unstructured.SetNestedField(off.Object, false, "spec", "anthropic", "promptCaching")
	fixture = newOrgFixture(t, off)
	seedSecret(t, fixture, "tenant-credential-claude", "apiKey")
	text, failed = fixture.call(t, ToolSetOrganizationModel, map[string]any{"organization": "payments", "name": "claude", "maxTokens": 16000})
	require.False(t, failed, text)
	assert.Equal(t, map[string]any{"promptCaching": false, "maxTokens": int64(16000)}, modelBlock(t, fixture.get(t, mcGVR, orgNS, "claude"), "anthropic"))
}

// A provider without prompt caching gets no default; its token limit goes
// into its own block; a negative or malformed setting is refused, and
// nothing is written. A setting the provider's block does not have is
// refused by the API server's strict dry run, which this fake client does
// not do: TestEnvtestOrganizationWritesAreStrict in internal/organizations
// pins it.
func TestSetModelSettingsFollowTheProvider(t *testing.T) {
	fixture := newOrgFixture(t)
	seedSecret(t, fixture, "tenant-credential-claude", "apiKey")
	text, failed := createModel(t, fixture, map[string]any{"maxTokens": 4096})
	require.False(t, failed, text)
	live := fixture.get(t, mcGVR, orgNS, "claude")
	assert.Equal(t, map[string]any{"maxTokens": int64(4096)}, modelBlock(t, live, "openAI"))
	assert.Nil(t, modelBlock(t, live, "anthropic"))

	for name, extra := range map[string]map[string]any{
		"negative maxTokens":       {"maxTokens": -1},
		"fractional maxTokens":     {"maxTokens": 1.5},
		"promptCaching not a bool": {"promptCaching": "yes"},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newOrgFixture(t)
			seedSecret(t, fixture, "tenant-credential-claude", "apiKey")
			text, failed := createModel(t, fixture, extra)
			require.True(t, failed, text)
			require.True(t, strings.HasPrefix(text, "invalid_request:"), text)
			require.Nil(t, fixture.get(t, mcGVR, orgNS, "claude"))
			require.Zero(t, consumerWrites(fixture))
		})
	}
}

// In commit mode the model's file in git carries the same settings as an
// apply: a new model's file has the default caching, the token limit and
// the display name; an update keeps what the file says.
func TestSetModelSettingsInCommitMode(t *testing.T) {
	fixture, forge := commitFixture(t, nil)
	seedUsableSecret(t, fixture, "tenant-credential-modelconfig-haiku", "apiKey", "provider:Anthropic")
	text, failed := fixture.call(t, ToolSetOrganizationModel, map[string]any{"organization": "payments", "name": "haiku", "provider": "Anthropic", "model": "claude-haiku", "maxTokens": 8000, "displayName": "Claude Haiku", "mode": "commit"})
	require.False(t, failed, text)
	require.Len(t, forge.PullRequests(), 1)
	file := parseFile(t, forge.Files(mcRepo, forge.PullRequests()[0].Head)[paymentsPath+"/modelconfig-haiku.yaml"])
	assert.Equal(t, map[string]any{"promptCaching": true, "cacheTTL": "5m", "maxTokens": int64(8000)}, normalized(t, modelBlock(t, file, "anthropic")))
	assert.Equal(t, "Claude Haiku", file.GetAnnotations()[agents.DisplayNameAnnotation])
	assert.Nil(t, fixture.get(t, mcGVR, orgNS, "haiku"), "nothing live")

	path := paymentsPath + "/modelconfig-claude.yaml"
	live := withSettings()
	live.SetLabels(fromGitLabels("payments"))
	fixture, forge = commitFixture(t, map[string][]byte{path: gitManifest(t, withSettings())}, live)
	seedSecret(t, fixture, "tenant-credential-claude", "apiKey")
	text, failed = fixture.call(t, ToolSetOrganizationModel, map[string]any{"organization": "payments", "name": "claude", "model": "claude-opus-5", "mode": "commit"})
	require.False(t, failed, text)
	require.Len(t, forge.PullRequests(), 1)
	file = parseFile(t, forge.Files(mcRepo, forge.PullRequests()[0].Head)[path])
	model, _, _ := unstructured.NestedString(file.Object, "spec", "model")
	assert.Equal(t, "claude-opus-5", model)
	assert.Equal(t, map[string]any{"promptCaching": true, "cacheTTL": "5m", "maxTokens": int64(32000)}, normalized(t, modelBlock(t, file, "anthropic")))
	assert.Equal(t, "Claude Sonnet", file.GetAnnotations()[agents.DisplayNameAnnotation])
}

// withoutSecret is m without a credential reference: its provider change is
// not refused, and the Secret defaults to tenant-credential-modelconfig-<name>.
func withoutSecret(m *unstructured.Unstructured) *unstructured.Unstructured {
	unstructured.RemoveNestedField(m.Object, "spec", "apiKeySecret")
	unstructured.RemoveNestedField(m.Object, "spec", "apiKeySecretKey")
	return m
}

// A provider change removes the old provider's block, which kagent refuses
// beside another provider; the token limit moves when the new block has one,
// and a new Anthropic block caches by default. In apply and commit mode.
func TestSetModelProviderChangeMovesTheSettings(t *testing.T) {
	fixture := newOrgFixture(t, withoutSecret(withSettings()))
	seedSecret(t, fixture, "tenant-credential-modelconfig-claude", "apiKey")
	text, failed := fixture.call(t, ToolSetOrganizationModel, map[string]any{"organization": "payments", "name": "claude", "provider": "OpenAI", "model": "gpt-5"})
	require.False(t, failed, text)
	live := fixture.get(t, mcGVR, orgNS, "claude")
	assert.Nil(t, modelBlock(t, live, "anthropic"))
	assert.Equal(t, map[string]any{"maxTokens": int64(32000)}, modelBlock(t, live, "openAI"))

	openai := withoutSecret(model("claude", true))
	_ = unstructured.SetNestedField(openai.Object, "OpenAI", "spec", "provider")
	_ = unstructured.SetNestedField(openai.Object, map[string]any{"maxTokens": int64(32000), "baseUrl": "http://llm/v1"}, "spec", "openAI")
	fixture = newOrgFixture(t, openai)
	seedSecret(t, fixture, "tenant-credential-modelconfig-claude", "apiKey")
	text, failed = fixture.call(t, ToolSetOrganizationModel, map[string]any{"organization": "payments", "name": "claude", "provider": "Anthropic", "model": "claude-sonnet-5-5"})
	require.False(t, failed, text)
	live = fixture.get(t, mcGVR, orgNS, "claude")
	assert.Nil(t, modelBlock(t, live, "openAI"))
	assert.Equal(t, map[string]any{"maxTokens": int64(32000), "promptCaching": true, "cacheTTL": "5m"}, modelBlock(t, live, "anthropic"))

	path := paymentsPath + "/modelconfig-claude.yaml"
	inGit := withoutSecret(withSettings())
	livePrevious := withoutSecret(withSettings())
	livePrevious.SetLabels(fromGitLabels("payments"))
	fixture, forge := commitFixture(t, map[string][]byte{path: gitManifest(t, inGit)}, livePrevious)
	seedUsableSecret(t, fixture, "tenant-credential-modelconfig-claude", "apiKey", "provider:Mistral")
	text, failed = fixture.call(t, ToolSetOrganizationModel, map[string]any{"organization": "payments", "name": "claude", "provider": "Mistral", "model": "mistral-large", "mode": "commit"})
	require.False(t, failed, text)
	require.Len(t, forge.PullRequests(), 1)
	file := parseFile(t, forge.Files(mcRepo, forge.PullRequests()[0].Head)[path])
	assert.Nil(t, modelBlock(t, file, "anthropic"))
	assert.Equal(t, map[string]any{"maxTokens": int64(32000)}, normalized(t, modelBlock(t, file, "mistral")))
}

// A model's file in git may leave the provider out: the live object says
// what the API server defaulted it to, and the settings follow that one.
func TestSetModelInCommitModeTakesTheDefaultedProvider(t *testing.T) {
	path := paymentsPath + "/modelconfig-claude.yaml"
	inGit := model("claude", true)
	unstructured.RemoveNestedField(inGit.Object, "spec", "provider")
	live := model("claude", true)
	_ = unstructured.SetNestedField(live.Object, "OpenAI", "spec", "provider")
	live.SetLabels(fromGitLabels("payments"))
	fixture, forge := commitFixture(t, map[string][]byte{path: gitManifest(t, inGit)}, live)
	defaultModelProvider(fixture.dyn, "OpenAI")
	seedSecret(t, fixture, "tenant-credential-claude", "apiKey")
	text, failed := fixture.call(t, ToolSetOrganizationModel, map[string]any{"organization": "payments", "name": "claude", "maxTokens": 4096, "mode": "commit"})
	require.False(t, failed, text)
	require.Len(t, forge.PullRequests(), 1)
	file := parseFile(t, forge.Files(mcRepo, forge.PullRequests()[0].Head)[path])
	assert.Equal(t, map[string]any{"maxTokens": int64(4096)}, normalized(t, modelBlock(t, file, "openAI")))
	provider, _, _ := unstructured.NestedString(file.Object, "spec", "provider")
	assert.Empty(t, provider, "the file keeps leaving it to the default")
}

// A file in git that leaves the provider out has the one the API server
// defaulted live: a change to another provider that keeps the Secret is
// refused as for a stored provider, and opens no pull request.
func TestSetModelInCommitModeRefusesAChangeFromTheDefaultedProvider(t *testing.T) {
	path := paymentsPath + "/modelconfig-claude.yaml"
	inGit := model("claude", true)
	unstructured.RemoveNestedField(inGit.Object, "spec", "provider")
	_ = unstructured.SetNestedField(inGit.Object, map[string]any{"maxTokens": int64(4096)}, "spec", "openAI")
	live := inGit.DeepCopy()
	_ = unstructured.SetNestedField(live.Object, "OpenAI", "spec", "provider")
	live.SetLabels(fromGitLabels("payments"))
	manifest := gitManifest(t, inGit)
	fixture, forge := commitFixture(t, map[string][]byte{path: manifest}, live)
	seedSecret(t, fixture, "tenant-credential-claude", "apiKey")
	text, failed := fixture.call(t, ToolSetOrganizationModel, map[string]any{"organization": "payments", "name": "claude", "provider": "Anthropic", "mode": "commit"})
	require.True(t, failed, text)
	require.True(t, strings.HasPrefix(text, "conflict:"), text)
	require.Empty(t, forge.PullRequests())
	require.Equal(t, manifest, forge.Files(mcRepo, "main")[path])
}

// Caching turned on in an update of a model that stores no cache time gets
// the default one, so the file in git says it.
func TestSetModelCachingTurnedOnGetsTheDefaultCacheTime(t *testing.T) {
	fixture := newOrgFixture(t, model("claude", true))
	seedSecret(t, fixture, "tenant-credential-claude", "apiKey")
	text, failed := fixture.call(t, ToolSetOrganizationModel, map[string]any{"organization": "payments", "name": "claude", "promptCaching": true})
	require.False(t, failed, text)
	assert.Equal(t, map[string]any{"promptCaching": true, "cacheTTL": "5m"}, modelBlock(t, fixture.get(t, mcGVR, orgNS, "claude"), "anthropic"))
}

// normalized is block with its numbers as int64, whatever the YAML decoder
// gave.
func normalized(t *testing.T, block map[string]any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(block)
	require.NoError(t, err)
	out := map[string]any{}
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.UseNumber()
	require.NoError(t, decoder.Decode(&out))
	for key, value := range out {
		if n, ok := value.(json.Number); ok {
			i, err := n.Int64()
			require.NoError(t, err)
			out[key] = i
		}
	}
	return out
}

// list_model_configs and GET /modelconfigs report each model's display
// name, token limit and prompt caching, so an organization's model compares
// with the platform's; a provider without caching reports none. A model with
// a key names its Secret and key; one without names none.
func TestListModelConfigsReportsTheSettings(t *testing.T) {
	svc, dyn := newService(t)
	platform := markedModelConfig("anthropic-sonnet-5-5")
	platform.SetAnnotations(map[string]string{agents.DisplayNameAnnotation: "Claude Sonnet 5.5"})
	_ = unstructured.SetNestedField(platform.Object, map[string]any{"promptCaching": true, "cacheTTL": "5m", "maxTokens": int64(32000)}, "spec", "anthropic")
	_ = unstructured.SetNestedField(platform.Object, "kagent-anthropic", "spec", "apiKeySecret")
	_ = unstructured.SetNestedField(platform.Object, "ANTHROPIC_API_KEY", "spec", "apiKeySecretKey")
	openai := markedModelConfig("gpt")
	openai.SetAnnotations(nil)
	_ = unstructured.SetNestedField(openai.Object, "OpenAI", "spec", "provider")
	_ = unstructured.SetNestedField(openai.Object, map[string]any{"maxTokens": int64(4096)}, "spec", "openAI")
	for _, obj := range []*unstructured.Unstructured{platform, openai} {
		_, err := dyn.Resource(mcGVR).Namespace("kagent").Create(t.Context(), obj, metav1.CreateOptions{})
		require.NoError(t, err)
	}
	byName := func(list any) map[string]map[string]any {
		out := map[string]map[string]any{}
		for _, item := range list.([]any) {
			m := item.(map[string]any)
			out[m["name"].(string)] = m
		}
		return out
	}

	text, isErr := callTool(t, NewMCPServer(svc, "test"), ToolListModelConfigs, nil)
	require.False(t, isErr, text)
	var listed map[string]any
	require.NoError(t, json.Unmarshal([]byte(text), &listed))
	mux := http.NewServeMux()
	NewREST(svc, nil).Register(mux)
	code, body := do(t, mux, http.MethodGet, Prefix+"/modelconfigs", nil)
	require.Equal(t, http.StatusOK, code, body)

	for _, models := range []map[string]map[string]any{byName(listed["modelConfigs"]), byName(body["modelConfigs"])} {
		sonnet := models["anthropic-sonnet-5-5"]
		assert.Equal(t, "Claude Sonnet 5.5", sonnet["displayName"])
		assert.EqualValues(t, 32000, sonnet["maxTokens"])
		assert.Equal(t, true, sonnet["promptCaching"])
		assert.Equal(t, "5m", sonnet["cacheTTL"])
		assert.Equal(t, "kagent-anthropic", sonnet["credentialSecret"])
		assert.Equal(t, "ANTHROPIC_API_KEY", sonnet["credentialKey"])
		gpt := models["gpt"]
		assert.EqualValues(t, 4096, gpt["maxTokens"])
		assert.NotContains(t, gpt, "promptCaching")
		assert.NotContains(t, gpt, "displayName")
		assert.NotContains(t, gpt, "credentialSecret")
		assert.NotContains(t, gpt, "credentialKey")
		uncached := models["default-model-config"]
		assert.Equal(t, false, uncached["promptCaching"])
		assert.NotContains(t, uncached, "cacheTTL")
	}
}

// defaultModelProvider answers a dry-run write of a ModelConfig without a
// provider with provider, as kagent's schema default does.
func defaultModelProvider(dyn *dynamicfake.FakeDynamicClient, provider string) {
	dyn.PrependReactor("*", "modelconfigs", func(action k8stesting.Action) (bool, runtime.Object, error) {
		var object *unstructured.Unstructured
		switch typed := action.(type) {
		case k8stesting.CreateActionImpl:
			if len(typed.CreateOptions.DryRun) == 0 {
				return false, nil, nil
			}
			object = typed.GetObject().(*unstructured.Unstructured).DeepCopy()
		case k8stesting.UpdateActionImpl:
			if len(typed.UpdateOptions.DryRun) == 0 {
				return false, nil, nil
			}
			object = typed.GetObject().(*unstructured.Unstructured).DeepCopy()
		default:
			return false, nil, nil
		}
		if current, _, _ := unstructured.NestedString(object.Object, "spec", "provider"); current == "" {
			_ = unstructured.SetNestedField(object.Object, provider, "spec", "provider")
		}
		return true, object, nil
	})
}
