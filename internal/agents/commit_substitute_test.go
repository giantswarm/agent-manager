package agents

import (
	"context"
	"errors"
	"testing"

	"github.com/giantswarm/gitops-commit/forge/forgetest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// substitutesFromASecret is a spec.postBuild that fills each ${...} from a
// Secret.
var substitutesFromASecret = map[string]any{"substituteFrom": []any{map[string]any{"kind": "Secret", "name": "cluster-values"}}}

// setPostBuild sets spec.postBuild of the Kustomization flux-system/name.
func setPostBuild(t *testing.T, f *fixture, name string, postBuild map[string]any) {
	t.Helper()
	res := f.dyn.Resource(ksGVR).Namespace("flux-system")
	ks, err := res.Get(t.Context(), name, metav1.GetOptions{})
	require.NoError(t, err)
	require.NoError(t, unstructured.SetNestedField(ks.Object, postBuild, "spec", "postBuild"))
	_, err = res.Update(t.Context(), ks, metav1.UpdateOptions{})
	require.NoError(t, err)
}

// withTenant gives listedAgentFixture the namespace tenant, which the
// Kustomization flux-system/tenants applies from ./tenants of giantswarm/fleet
// on main, the repository and branch of alert-review's file, with the model
// alert-review uses and an agent chart source: alert-review can move there in
// mode commit.
func withTenant(t *testing.T, a *approvalFixture, fake *forgetest.Remote) {
	t.Helper()
	mustCreate(t, a.fixture, namespaceGVR, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Namespace",
		"metadata": map[string]any{"name": "tenant", "labels": map[string]any{KustomizationNameLabel: "tenants", KustomizationNamespaceLabel: "flux-system"}},
	}})
	mustCreate(t, a.fixture, ksGVR, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kustomize.toolkit.fluxcd.io/v1", "kind": "Kustomization",
		"metadata": map[string]any{"name": "tenants", "namespace": "flux-system"},
		"spec":     map[string]any{"path": "./tenants", "prune": true, "sourceRef": map[string]any{"kind": "GitRepository", "name": "fleet"}},
		"status":   fluxInventory(namespaceID("tenant")),
	}})
	mustCreate(t, a.fixture, mcGVR, modelConfig("tenant", "default-model-config", "Anthropic", "m"))
	mustCreate(t, a.fixture, ociGVR, ociRepository("tenant", DefaultChartSemver))
	require.NoError(t, fake.Commit(t.Context(), fleetRepo, "main", "tenants", map[string][]byte{"tenants/kustomization.yaml": []byte("resources: []\n")}))
}

// untouched fails the test where a write reaches GitHub: for the person's
// grant, or for a repository.
func untouched(t *testing.T, f *fixture) {
	reached := errors.New("GitHub was reached")
	f.svc.cfg.GitHubUser = func(context.Context) (*GitHubUserAccessToken, error) {
		t.Error(reached)
		return nil, reached
	}
	f.svc.cfg.GitHub = func(string) (GitHubRemote, error) {
		t.Error(reached)
		return nil, reached
	}
}

// Flux fills each ${...} in the files of a Kustomization that sets
// spec.postBuild.substituteFrom with values from ConfigMaps or Secrets that
// the person may not be able to read (giantswarm/connector-manager#22, item
// 3). So mode commit refuses a write of an agent's file into its directory:
// a new agent, an agent's update, its approval settings, and the target of a
// move. The refusal names the Kustomization and the field, and comes before
// GitHub is reached, the same on a dry run, and also where the caller names
// that directory as the target. Only a new agent can use mode apply: it
// refuses a release that Flux applies.
func TestAWriteIntoAKustomizationThatSubstitutesFromConfigMapsOrSecretsIsRefused(t *testing.T) {
	for _, tc := range []struct {
		tool string
		// kustomization substitutes, and named is its directory, where the
		// write takes a target that the caller names.
		kustomization string
		named         *WriteOptions
		modeApply     bool
		write         func(ctx context.Context, svc *Service, w WriteOptions) error
	}{
		{tool: "create_agent", kustomization: "agents", named: &WriteOptions{Repository: fleetRepo.String(), Branch: "main", Path: "agents"}, modeApply: true, write: func(ctx context.Context, svc *Service, w WriteOptions) error {
			_, err := svc.Create(ctx, Spec{Name: "fresh", ModelConfig: "default-model-config", Tools: ToolList{{Selector: "server:github"}}, WriteOptions: w})
			return err
		}},
		{tool: "update_agent", kustomization: "agents", named: &WriteOptions{Repository: fleetRepo.String(), Branch: "main", Path: "agents"}, write: func(ctx context.Context, svc *Service, w WriteOptions) error {
			_, err := svc.UpdateAs(ctx, "update_agent", Update{Name: "alert-review", DisplayName: str("Alert review"), WriteOptions: w})
			return err
		}},
		{tool: "set_agent_approval", kustomization: "agents", named: &WriteOptions{Repository: fleetRepo.String(), Branch: "main", Path: "agents"}, write: func(ctx context.Context, svc *Service, w WriteOptions) error {
			_, err := svc.SetApproval(ctx, SetApproval{Name: "alert-review", Settings: map[string]string{"server:github": "Ask"}, WriteOptions: w})
			return err
		}},
		{tool: "move_agent", kustomization: "tenants", write: func(ctx context.Context, svc *Service, w WriteOptions) error {
			_, err := svc.Move(ctx, Move{Name: "alert-review", From: "kagent", To: "tenant", Mode: w.Mode, DryRun: w.DryRun})
			return err
		}},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			a, fake := listedAgentFixture(t)
			withTenant(t, a, fake)
			setPostBuild(t, a.fixture, tc.kustomization, substitutesFromASecret)
			untouched(t, a.fixture)
			ctx := dana(t)

			calls := []WriteOptions{{Mode: ModeCommit, DryRun: true}, {Mode: ModeCommit}}
			if tc.named != nil {
				for _, dryRun := range []bool{true, false} {
					w := *tc.named
					w.Mode, w.DryRun = ModeCommit, dryRun
					calls = append(calls, w)
				}
			}
			var first error
			for _, w := range calls {
				err := tc.write(ctx, a.svc, w)
				require.ErrorIs(t, err, ErrInvalid, "%+v", w)
				if first == nil {
					first = err
				}
				assert.Equal(t, first.Error(), err.Error(), "%+v: the same refusal on a dry run and with the directory named", w)
			}
			for _, want := range []string{
				"which the Flux Kustomization flux-system/" + tc.kustomization + " applies, and that Kustomization sets spec.postBuild.substituteFrom",
				"values from ConfigMaps or Secrets that you may not be able to read",
				"Remove spec.postBuild.substituteFrom from that Kustomization, or ",
				"nothing was written",
			} {
				assert.Contains(t, first.Error(), want)
			}
			if tc.modeApply {
				assert.Contains(t, first.Error(), "or use mode apply")
			} else {
				assert.NotContains(t, first.Error(), "mode apply", "mode apply refuses a release that Flux applies")
			}
		})
	}
}

// A move in mode commit of a live agent keeps its own answer, use mode apply,
// where the target's Kustomization substitutes from ConfigMaps or Secrets:
// mode apply moves that agent, so the source is checked before the target.
func TestAMoveOfALiveAgentIntoAKustomizationThatSubstitutesNamesModeApply(t *testing.T) {
	a, fake := listedAgentFixture(t)
	withTenant(t, a, fake)
	setPostBuild(t, a.fixture, "tenants", substitutesFromASecret)
	untouched(t, a.fixture)
	_, err := a.svc.Move(dana(t), Move{Name: "verifier", From: "kagent", To: "tenant", Mode: ModeCommit})
	require.ErrorIs(t, err, ErrConflict)
	assert.Contains(t, err.Error(), "HelmRelease kagent/verifier is not applied from git")
	assert.Contains(t, err.Error(), "use mode apply")
}

// Only a spec.postBuild.substituteFrom that reads ConfigMaps or Secrets
// refuses a write. A value there that is no list fails the write, as the
// Kustomization does not decode.
// Inline spec.postBuild.substitute values are the Kustomization's own.
func TestOnlyASubstituteFromThatReadsConfigMapsOrSecretsRefusesAWrite(t *testing.T) {
	for _, tc := range []struct {
		name      string
		postBuild map[string]any
		// wantErr is what the write fails with, empty when it goes through.
		wantErr string
	}{
		{"inline substitute", map[string]any{"substitute": map[string]any{"cluster": "lab"}}, ""},
		{"an empty substituteFrom", map[string]any{"substitute": map[string]any{"cluster": "lab"}, "substituteFrom": []any{}}, ""},
		{"a null substituteFrom", map[string]any{"substituteFrom": nil}, ""},
		{"a substituteFrom that is no list", map[string]any{"substituteFrom": map[string]any{"kind": "Secret", "name": "cluster-values"}}, "decode Kustomization flux-system/agents"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _ := listedAgentFixture(t)
			setPostBuild(t, a.fixture, "agents", tc.postBuild)
			res, err := a.svc.UpdateAs(dana(t), "update_agent", Update{Name: "alert-review", DisplayName: str("Alert review"), WriteOptions: WriteOptions{Mode: ModeCommit, DryRun: true}})
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "flux-system/agents", res.Commit.Kustomization)
		})
	}
}

// A removal writes no text of the person into git, and a refusal would keep
// the agent there: delete_agent, and move_agent out of a Kustomization that
// substitutes from ConfigMaps or Secrets, open their pull request.
func TestARemovalFromAKustomizationThatSubstitutesFromConfigMapsOrSecretsIsAllowed(t *testing.T) {
	for _, tc := range []struct {
		tool   string
		remove func(ctx context.Context, svc *Service) (*CommitResult, error)
	}{
		{"delete_agent", func(ctx context.Context, svc *Service) (*CommitResult, error) {
			res, err := svc.Delete(ctx, In(""), "alert-review", false, "", WriteOptions{Mode: ModeCommit})
			if err != nil {
				return nil, err
			}
			return res.Commit, nil
		}},
		{"move_agent", func(ctx context.Context, svc *Service) (*CommitResult, error) {
			res, err := svc.Move(ctx, Move{Name: "alert-review", From: "kagent", To: "tenant", Mode: ModeCommit})
			if err != nil {
				return nil, err
			}
			return res.Commit, nil
		}},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			a, fake := listedAgentFixture(t)
			withTenant(t, a, fake)
			setPostBuild(t, a.fixture, "agents", substitutesFromASecret)
			res, err := tc.remove(dana(t), a.svc)
			require.NoError(t, err)
			assert.NotEmpty(t, res.PullRequest)
			assert.Len(t, fake.PullRequests(), 1)
		})
	}
}
