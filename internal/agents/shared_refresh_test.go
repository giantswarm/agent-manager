package agents

import (
	"context"
	"encoding/base64"
	"errors"
	"testing"

	"github.com/giantswarm/gitops-commit/forge"
	"github.com/giantswarm/gitops-commit/forge/forgetest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	ktesting "k8s.io/client-go/testing"

	"github.com/giantswarm/agent-manager/internal/skills"
)

func seedSharedAgent(t *testing.T, f *fixture, remote *forgetest.Remote, mode string, values map[string]any) {
	t.Helper()
	hr := helmRelease(orgNS, "existing", values, false, nil)
	if mode == ModeCommit {
		hr = helmRelease(orgNS, "existing", values, true, map[string]any{KustomizationNameLabel: orgNS, KustomizationNamespaceLabel: "flux-giantswarm"})
		refuse(f, "get", ksGVR)
		remote.AddBranch(orgRepo, "main", map[string][]byte{
			orgContent + "/kustomization.yaml":               []byte("resources:\n- agent-manager\n"),
			orgContent + "/agent-manager/kustomization.yaml": []byte("resources:\n- existing.yaml\n"),
			orgContent + "/agent-manager/existing.yaml":      []byte(ToYAML(hr)),
		})
	}
	mustCreate(t, f, hrGVR, hr)
}

func TestSharedRefreshPreservesEffectiveOverrides(t *testing.T) {
	for _, mode := range []string{ModeApply, ModeCommit} {
		for _, shape := range []string{"override-only", "different-curated", "empty-overrides"} {
			t.Run(mode+"/"+shape, func(t *testing.T) {
				f, remote, ctx := organizationFixture(t)
				sharedSourcesFixture(t, f)
				values := BuildValues(Spec{Name: "existing", ModelConfig: "own", Toolset: []string{"preset:read-only"}}, f.svc.cfg.Compose)
				extra := map[string]any{
					"systemPrompt": "Keep the retained prompt.",
					"skills": []any{
						map[string]any{"name": "retained", "source": map[string]any{"path": "runbooks", "git": map[string]any{"url": skillsRepo, "commit": tagHead, "credentialRef": map[string]any{"name": sharedCredentialName, "key": "token"}}}},
						map[string]any{"name": "kubectl", "source": map[string]any{"oci": kubectlRef + "@" + kubectlSum}},
					},
					"plugins": []any{map[string]any{"skills": []any{"triage", "postmortem"}, "source": map[string]any{"path": "bundles/sre", "git": map[string]any{"url": skillsRepo, "commit": tagHead, "credentialRef": map[string]any{"name": sharedCredentialName, "key": "token"}}}}},
				}
				if shape != "override-only" {
					values["skills"] = skillsValues(Skills{{Name: "shadowed", Path: "other", Git: &GitSkill{URL: skillsRepo, Commit: featureHead}}})
					values["plugins"] = pluginsValues(Plugins{{Path: "other", Git: &GitSkill{URL: skillsRepo, Commit: featureHead}, Skills: []string{"unused"}}})
				}
				if shape == "empty-overrides" {
					extra["skills"], extra["plugins"] = []any{}, []any{}
				}
				values["extraAgentSpec"] = extra
				expected := runtime.DeepCopyJSON(extra)
				if shape != "empty-overrides" {
					for _, kind := range []string{"skills", "plugins"} {
						item := expected[kind].([]any)[0].(map[string]any)
						require.NoError(t, unstructured.SetNestedField(item, mainHead, "source", "git", "commit"))
					}
				}
				seedSharedAgent(t, f, remote, mode, values)
				mustCreate(t, f, ociGVR, ociRepository(orgNS, "2.x"))
				result, err := f.svc.Update(ctx, Update{Location: In(orgNS), Name: "existing", Description: str("updated"), RefreshSkills: true, WriteOptions: WriteOptions{Mode: mode}})
				require.NoError(t, err)
				assert.Equal(t, expected, result.After["extraAgentSpec"], "only effective git pins may change")
				assert.Equal(t, values["skills"], result.After["skills"], "shadowed values must not replace the effective sources")
				assert.Equal(t, values["plugins"], result.After["plugins"])
				if mode == ModeCommit {
					require.Len(t, remote.PullRequests(), 1)
					files := remote.Files(orgRepo, remote.PullRequests()[0].Head)
					assert.Equal(t, result.Manifests.HelmRelease, string(files[orgContent+"/agent-manager/existing.yaml"]))
				} else {
					live, err := f.dyn.Resource(hrGVR).Namespace(orgNS).Get(ctx, "existing", metav1.GetOptions{})
					require.NoError(t, err)
					assert.Equal(t, expected, mustValues(live)["extraAgentSpec"])
				}
			})
		}
	}
}

func TestSharedRefreshRefusesUnsupportedOverridesBeforeWrites(t *testing.T) {
	for _, mode := range []string{ModeApply, ModeCommit} {
		t.Run(mode, func(t *testing.T) {
			f, remote, ctx := organizationFixture(t)
			sharedSourcesFixture(t, f)
			f.svc.cfg.Compose.SharedSkillsSources = []string{NormalizeSkillSourceURL(unlistedSource)}
			values := BuildValues(Spec{Name: "existing", ModelConfig: "own", Toolset: []string{"preset:read-only"}}, f.svc.cfg.Compose)
			values["extraAgentSpec"] = map[string]any{"plugins": []any{map[string]any{
				"source": map[string]any{"git": map[string]any{"url": skillsRepo, "commit": tagHead}},
			}}}
			seedSharedAgent(t, f, remote, mode, values)
			mustCreate(t, f, ociGVR, ociRepository(orgNS, "2.x"))
			beforeGit := remote.Files(orgRepo, "main")
			f.dyn.ClearActions()
			f.typed.ClearActions()
			_, err := f.svc.Update(ctx, Update{Location: In(orgNS), Name: "existing", RefreshSkills: true, WriteOptions: WriteOptions{Mode: mode}})
			require.ErrorIs(t, err, ErrInvalid)
			require.Contains(t, err.Error(), "outside the configured shared repositories")
			noPersistentWrites(t, f.dyn.Actions())
			noPersistentWrites(t, f.typed.Actions())
			assert.Empty(t, remote.PullRequests())
			assert.Equal(t, beforeGit, remote.Files(orgRepo, "main"))
			live, err := f.dyn.Resource(hrGVR).Namespace(orgNS).Get(ctx, "existing", metav1.GetOptions{})
			require.NoError(t, err)
			assert.Equal(t, values, mustValues(live))
		})
	}
}

func TestSharedRequestWaitsForReplacementPublication(t *testing.T) {
	for _, mode := range []string{ModeApply, ModeCommit} {
		for _, operation := range []string{"create", "update"} {
			t.Run(mode+"/"+operation, func(t *testing.T) {
				f, remote, ctx := organizationFixture(t)
				sharedSourcesFixture(t, f)
				mustCreate(t, f, ociGVR, ociRepository(orgNS, "2.x"))
				values := BuildValues(Spec{Name: "existing", ModelConfig: "own", Toolset: []string{"preset:read-only"}}, f.svc.cfg.Compose)
				if operation == "update" {
					seedSharedAgent(t, f, remote, mode, values)
				} else {
					remote.AddBranch(orgRepo, "main", map[string][]byte{orgContent + "/kustomization.yaml": []byte("resources: []\n")})
				}
				namespaces := func(context.Context) ([]string, error) { return []string{orgNS}, nil }
				// The credential the previous configuration published.
				require.NoError(t, f.typed.CoreV1().Secrets(orgNS).Delete(ctx, sharedCredentialName, metav1.DeleteOptions{}))
				old := skills.NewSharedSecret(sharedRequestTokens{token: "old-test-token", repositories: []string{"prior"}}, f.typed, sharedCredentialName, 1, namespaces, nil)
				require.NoError(t, old.Refresh(ctx))
				f.svc.cfg.SharedSkillsSecret = skills.NewSharedSecret(sharedRequestTokens{token: "new-test-token", repositories: []string{"prior", "agent-skills"}}, f.typed, sharedCredentialName, 2, namespaces, nil)
				beforeGit := remote.Files(orgRepo, "main")
				publicationErr := errors.New("replacement publication refused")
				failPublication := true
				publications := 0
				// Git writes stay forbidden until the real issuer publishes the
				// replacement. This also detects writes before a late readiness call.
				remote.Fail[forge.OpCreateBranch] = errors.New("git write before credential publication")
				f.typed.PrependReactor("update", "secrets", func(action ktesting.Action) (bool, runtime.Object, error) {
					secret := action.(ktesting.UpdateAction).GetObject().(*corev1.Secret)
					if secret.Name != sharedCredentialName {
						return false, nil, nil
					}
					publications++
					noPersistentWrites(t, f.dyn.Actions())
					assert.Empty(t, remote.PullRequests())
					assert.Equal(t, beforeGit, remote.Files(orgRepo, "main"))
					if failPublication {
						return true, nil, publicationErr
					}
					delete(remote.Fail, forge.OpCreateBranch)
					return false, nil, nil
				})
				var manifests Manifests
				write := func() error {
					wanted := Skills{{Name: "private", Git: &GitSkill{URL: skillsRepo, Commit: tagHead}}}
					if operation == "create" {
						result, err := f.svc.Create(ctx, Spec{Location: In(orgNS), Name: "existing", ModelConfig: "own", Toolset: []string{"preset:read-only"}, Skills: wanted, WriteOptions: WriteOptions{Mode: mode}})
						if err == nil {
							manifests = result.Manifests
						}
						return err
					}
					result, err := f.svc.Update(ctx, Update{Location: In(orgNS), Name: "existing", Skills: &wanted, WriteOptions: WriteOptions{Mode: mode}})
					if err == nil {
						manifests = result.Manifests
					}
					return err
				}
				f.dyn.ClearActions()
				f.typed.ClearActions()
				require.ErrorIs(t, write(), publicationErr)
				require.Positive(t, publications, "the request must call the actual issuer")
				noPersistentWrites(t, f.dyn.Actions())
				for _, action := range f.typed.Actions() {
					// The issuer may retain protected history while a request waits.
					if write, ok := action.(interface{ GetObject() runtime.Object }); ok {
						if secret, ok := write.GetObject().(*corev1.Secret); ok && secret.Name == sharedCredentialName && secret.Namespace == orgNS {
							continue
						}
					}
					noPersistentWrites(t, []ktesting.Action{action})
				}
				assert.Empty(t, remote.PullRequests())
				live, err := f.dyn.Resource(hrGVR).Namespace(orgNS).Get(ctx, "existing", metav1.GetOptions{})
				if operation == "create" {
					require.True(t, apierrors.IsNotFound(err))
				} else {
					require.NoError(t, err)
					assert.Equal(t, values, mustValues(live))
				}
				failPublication = false
				require.NoError(t, write())
				published, err := f.typed.CoreV1().Secrets(orgNS).Get(ctx, sharedCredentialName, metav1.GetOptions{})
				require.NoError(t, err)
				assert.Equal(t, []byte(base64.StdEncoding.EncodeToString([]byte("x-access-token:new-test-token"))), published.Data[skills.BootSecretKey])
				if mode == ModeCommit {
					require.Len(t, remote.PullRequests(), 1)
					files := remote.Files(orgRepo, remote.PullRequests()[0].Head)
					assert.Equal(t, manifests.HelmRelease, string(files[orgContent+"/agent-manager/existing.yaml"]))
				} else {
					live, err = f.dyn.Resource(hrGVR).Namespace(orgNS).Get(ctx, "existing", metav1.GetOptions{})
					require.NoError(t, err)
					assert.Equal(t, manifests.Values, mustValues(live))
				}
			})
		}
	}
}
