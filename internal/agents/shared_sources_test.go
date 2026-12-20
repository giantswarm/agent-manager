package agents

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ktesting "k8s.io/client-go/testing"

	"github.com/giantswarm/agent-manager/internal/chart"
	"github.com/giantswarm/agent-manager/internal/skills"
)

const sharedCredentialName = "agent-platform-shared-skills-token"
const unlistedSource = "https://github.com/example/private-skills"
const publicSource = "https://github.com/example/public-skills"

type publicSources map[string]bool

func (p publicSources) RequireReadable(_ context.Context, url string) error {
	if p[url] {
		return nil
	}
	if p["outage"] {
		return errors.New("GitHub API rate limit exceeded")
	}
	return fmt.Errorf("%w: not public", skills.ErrNotReadable)
}

func (p publicSources) RequirePublicSource(ctx context.Context, url, _, _ string) error {
	return p.RequireReadable(ctx, url)
}

// sharedChartFixture supplies the test chart archive as a successful
// registry resolution for requests that need positive chart provenance.
type sharedChartFixture struct{ ChartSource }

func (s sharedChartFixture) Schema(ctx context.Context) chart.Schema {
	schema := s.ChartSource.Schema(ctx)
	schema.Source = chart.SourceRegistry
	return schema
}

func sharedSourcesFixture(t *testing.T, f *fixture) {
	t.Helper()
	f.svc.chart = sharedChartFixture{f.svc.chart}
	f.svc.cfg.Compose.SharedSkillsSecretName = sharedCredentialName
	f.svc.cfg.Compose.SharedSkillsSources = []string{NormalizeSkillSourceURL(skillsRepo)}
	f.svc.cfg.SharedSkillsPublic = publicSources{publicSource: true}
	f.svc.cfg.SharedSkillsSecret = skills.NewSharedSecret(sharedRequestTokens{token: "shared-test-token", repositories: []string{"agent-skills"}}, f.typed, sharedCredentialName, 1,
		func(context.Context) ([]string, error) { return []string{orgNS}, nil }, nil)
	// The issuer has published the credential, as its refresh loop does at
	// startup; a namespace without it yet answers pending.
	require.NoError(t, f.svc.cfg.SharedSkillsSecret.Refresh(context.Background()))
	secret, err := f.typed.CoreV1().Secrets(orgNS).Get(context.Background(), sharedCredentialName, metav1.GetOptions{})
	require.NoError(t, err)
	f.publishedCredential = secret.Data
}

// credentialUnchanged asserts that the shared credential Secret is as
// sharedSourcesFixture published it: nothing was issued or published since.
func credentialUnchanged(t *testing.T, f *fixture) {
	t.Helper()
	secret, err := f.typed.CoreV1().Secrets(orgNS).Get(context.Background(), sharedCredentialName, metav1.GetOptions{})
	if f.publishedCredential == nil {
		assert.True(t, apierrors.IsNotFound(err), "no credential is published")
		return
	}
	require.NoError(t, err)
	assert.Equal(t, f.publishedCredential, secret.Data, "no credential is published")
}

type sharedRequestTokens struct {
	token        string
	repositories []string
}

func (s sharedRequestTokens) TokenValidFor(context.Context, time.Duration) (string, time.Time, error) {
	return s.token, time.Now().Add(time.Hour), nil
}

func (s sharedRequestTokens) Repositories() []string               { return s.repositories }
func (s sharedRequestTokens) Revoke(context.Context, string) error { return nil }

func noPersistentWrites(t *testing.T, actions []ktesting.Action) {
	t.Helper()
	for _, a := range actions {
		switch a.GetVerb() {
		case "create", "update", "patch", "delete":
			if r := a.GetResource().Resource; r == "selfsubjectaccessreviews" || r == "selfsubjectreviews" {
				continue
			}
			if create, ok := a.(interface{ GetCreateOptions() metav1.CreateOptions }); ok && len(create.GetCreateOptions().DryRun) > 0 {
				continue
			}
			if update, ok := a.(interface{ GetUpdateOptions() metav1.UpdateOptions }); ok && len(update.GetUpdateOptions().DryRun) > 0 {
				continue
			}
			if patch, ok := a.(interface{ GetPatchOptions() metav1.PatchOptions }); ok && len(patch.GetPatchOptions().DryRun) > 0 {
				continue
			}
			t.Errorf("unexpected persistent %s on %s", a.GetVerb(), a.GetResource().Resource)
		}
	}
}

func TestSharedCreateRefusesUnsupportedSourceBeforeApplyOrCommit(t *testing.T) {
	for _, mode := range []string{ModeApply, ModeCommit} {
		for _, plugin := range []bool{false, true} {
			name := mode + "-skill"
			if plugin {
				name = mode + "-plugin"
			}
			t.Run(name, func(t *testing.T) {
				f, remote, ctx := organizationFixture(t)
				sharedSourcesFixture(t, f)
				spec := Spec{Location: In(orgNS), Name: "new-agent", ModelConfig: "own", Toolset: []string{"preset:read-only"}, WriteOptions: WriteOptions{Mode: mode}}
				source := &GitSkill{URL: unlistedSource, Commit: tagHead}
				if plugin {
					spec.Plugins = Plugins{{Git: source}}
				} else {
					spec.Skills = Skills{{Name: "private", Git: source}}
				}
				f.dyn.ClearActions()
				f.typed.ClearActions()
				_, err := f.svc.Create(ctx, spec)
				require.ErrorIs(t, err, ErrInvalid)
				require.Contains(t, err.Error(), "outside the configured shared repositories")
				assert.Empty(t, remote.PullRequests())
				noPersistentWrites(t, f.dyn.Actions())
				noPersistentWrites(t, f.typed.Actions())
			})
		}
	}
}

func TestSharedMixedSourcesReceiveOnlyTheirOwnCredentialReferences(t *testing.T) {
	f, _, ctx := organizationFixture(t)
	sharedSourcesFixture(t, f)
	spec := Spec{Location: In(orgNS), Name: "mixed", ModelConfig: "own", Toolset: []string{"preset:read-only"},
		Skills:  Skills{{Name: "private", Git: &GitSkill{URL: skillsRepo, Commit: tagHead}}, {Name: "public", Git: &GitSkill{URL: publicSource, Commit: tagHead}}},
		Plugins: Plugins{{Git: &GitSkill{URL: skillsRepo, Commit: tagHead}}}}
	result, err := f.svc.Create(ctx, spec)
	require.NoError(t, err)
	values := result.Manifests.Values
	assert.NotContains(t, values, SkillsGitAuthValuesKey)
	extra := values["extraAgentSpec"].(map[string]any)
	list := extra["skills"].([]any)
	ref, _, err := unstructured.NestedString(list[0].(map[string]any), "source", "git", "credentialRef", "name")
	require.NoError(t, err)
	assert.Equal(t, sharedCredentialName, ref)
	_, found, err := unstructured.NestedMap(list[1].(map[string]any), "source", "git", "credentialRef")
	require.NoError(t, err)
	assert.False(t, found)
	plugins := extra["plugins"].([]any)
	ref, _, err = unstructured.NestedString(plugins[0].(map[string]any), "source", "git", "credentialRef", "name")
	require.NoError(t, err)
	assert.Equal(t, sharedCredentialName, ref)
	// The closed curated schema must not acquire raw credentialRef fields.
	assert.NotContains(t, values["skills"].([]any)[0].(map[string]any)["git"], "credentialRef")
}

func TestSharedUpdateChecksRetainedAndOverriddenSources(t *testing.T) {
	for _, mode := range []string{ModeApply, ModeCommit} {
		for _, override := range []bool{false, true} {
			name := mode + "-retained"
			if override {
				name = mode + "-override"
			}
			t.Run(name, func(t *testing.T) {
				f, remote, ctx := organizationFixture(t)
				sharedSourcesFixture(t, f)
				values := BuildValues(Spec{Name: "existing", ModelConfig: "own", Toolset: []string{"preset:read-only"},
					Skills: Skills{{Name: "private", Git: &GitSkill{URL: unlistedSource, Commit: tagHead}}}}, f.svc.cfg.Compose)
				if override {
					values["skills"] = skillsValues(Skills{{Name: "listed", Git: &GitSkill{URL: skillsRepo, Commit: tagHead}}})
					values["extraAgentSpec"] = map[string]any{"plugins": []any{map[string]any{"source": map[string]any{"git": map[string]any{"url": unlistedSource, "commit": tagHead}}}}}
				}
				hr := helmRelease(orgNS, "existing", values, false, nil)
				if mode == ModeCommit {
					hr = helmRelease(orgNS, "existing", values, true, map[string]any{KustomizationNameLabel: orgNS, KustomizationNamespaceLabel: "flux-giantswarm"})
					refuse(f, "get", ksGVR)
				}
				mustCreate(t, f, hrGVR, hr)
				mustCreate(t, f, ociGVR, ociRepository(orgNS, DefaultChartSemver))
				// Commit mode reads its effective values from the Git file.
				if mode == ModeCommit {
					remote.AddBranch(orgRepo, "main", map[string][]byte{
						orgContent + "/kustomization.yaml":               []byte("resources:\n- agent-manager\n"),
						orgContent + "/agent-manager/kustomization.yaml": []byte("resources:\n- existing.yaml\n"),
						orgContent + "/agent-manager/existing.yaml":      []byte(ToYAML(hr)),
					})
				}
				f.dyn.ClearActions()
				f.typed.ClearActions()
				_, err := f.svc.Update(ctx, Update{Location: In(orgNS), Name: "existing", Description: str("changed"), WriteOptions: WriteOptions{Mode: mode}})
				require.ErrorIs(t, err, ErrInvalid)
				require.Contains(t, err.Error(), "outside the configured shared repositories")
				assert.Empty(t, remote.PullRequests())
				noPersistentWrites(t, f.dyn.Actions())
				noPersistentWrites(t, f.typed.Actions())
				current, err := f.dyn.Resource(hrGVR).Namespace(orgNS).Get(ctx, "existing", metav1.GetOptions{})
				require.NoError(t, err)
				assert.Equal(t, values, mustValues(current))
			})
		}
	}
}
