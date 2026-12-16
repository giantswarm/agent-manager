package agents

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// migrationValues are an agent saved before shared credentials: a pinned git
// skill of a shared source without a reference, an OCI skill and settings a
// person chose.
func migrationValues(f *fixture) map[string]any {
	values := BuildValues(Spec{
		Name: "existing", ModelConfig: "own", Toolset: []string{"preset:read-only"},
		Description: "kept", SystemMessage: "Keep this prompt.",
		Skills: Skills{
			{Name: "runbooks", Path: "runbooks", Git: &GitSkill{URL: skillsRepo, Commit: tagHead}},
			{Name: "kubectl", OCI: kubectlRef + "@" + kubectlSum},
		},
	}, f.svc.cfg.Compose)
	values["annotations"] = map[string]any{"team": "sre"}
	return values
}

// The bulk migration's write is update_agent without fields: the existing
// admitted path adds only the reserved reference, keeps pins and every other
// value, writes live in mode apply and opens a pull request in mode commit.
// A preview of an agent whose pull request is open names it, and a second
// proposal does not open another one.
func TestSharedMigrationUpdateAddsOnlyTheReference(t *testing.T) {
	for _, mode := range []string{ModeApply, ModeCommit} {
		t.Run(mode, func(t *testing.T) {
			f, remote, ctx := organizationFixture(t)
			sharedSourcesFixture(t, f)
			mustCreate(t, f, ociGVR, ociRepository(orgNS, "2.x"))
			values := migrationValues(f)
			seedSharedAgent(t, f, remote, mode, values)
			live, err := f.dyn.Resource(hrGVR).Namespace(orgNS).Get(ctx, "existing", metav1.GetOptions{})
			require.NoError(t, err)
			generation := live.GetGeneration()

			preview, err := f.svc.Update(ctx, Update{Location: In(orgNS), Name: "existing", ExpectedGeneration: &generation, WriteOptions: WriteOptions{Mode: mode, DryRun: true}})
			require.NoError(t, err)
			require.NotEmpty(t, preview.Changed, "the preview proposes the reference")
			if mode == ModeCommit {
				assert.Empty(t, preview.Commit.OpenPullRequest)
				assert.Empty(t, remote.PullRequests())
			}

			res, err := f.svc.Update(ctx, Update{Location: In(orgNS), Name: "existing", ExpectedGeneration: &generation, WriteOptions: WriteOptions{Mode: mode}})
			require.NoError(t, err)
			want := runtime.DeepCopyJSON(values)
			want["extraAgentSpec"] = map[string]any{skillsValuesKey: []any{
				map[string]any{"name": "runbooks", "source": map[string]any{"path": "runbooks", "git": map[string]any{
					"url": skillsRepo, "commit": tagHead, "credentialRef": map[string]any{"name": sharedCredentialName, "key": "token"},
				}}},
				map[string]any{"name": "kubectl", "source": map[string]any{"oci": kubectlRef + "@" + kubectlSum}},
			}}
			assert.Equal(t, want, res.After, "only the reference is added; pins and settings stay")
			for _, path := range res.Changed {
				assert.Regexp(t, `^extraAgentSpec\.`, path)
			}

			if mode == ModeApply {
				live, err = f.dyn.Resource(hrGVR).Namespace(orgNS).Get(ctx, "existing", metav1.GetOptions{})
				require.NoError(t, err)
				assert.Equal(t, want, mustValues(live))
				return
			}
			require.Len(t, remote.PullRequests(), 1)
			pr := remote.PullRequests()[0]
			assert.Equal(t, values, mustValues(live), "mode commit writes nothing live: Flux applies the merge")
			again, err := f.svc.Update(ctx, Update{Location: In(orgNS), Name: "existing", WriteOptions: WriteOptions{Mode: mode, DryRun: true}})
			require.NoError(t, err)
			assert.Equal(t, pr.URL, again.Commit.OpenPullRequest, "a preview names the pending pull request")
			assert.Len(t, remote.PullRequests(), 1, "a preview opens nothing")
		})
	}
}

// A person's save between the migration's read and its write is not
// overwritten: the generation read refuses the write before any change.
func TestSharedMigrationRefusesAConcurrentEdit(t *testing.T) {
	f, remote, ctx := organizationFixture(t)
	sharedSourcesFixture(t, f)
	mustCreate(t, f, ociGVR, ociRepository(orgNS, "2.x"))
	values := migrationValues(f)
	seedSharedAgent(t, f, remote, ModeApply, values)
	stale := int64(41)
	f.dyn.ClearActions()
	_, err := f.svc.Update(ctx, Update{Location: In(orgNS), Name: "existing", ExpectedGeneration: &stale})
	require.ErrorIs(t, err, ErrConflict)
	noPersistentWrites(t, f.dyn.Actions())
	live, err := f.dyn.Resource(hrGVR).Namespace(orgNS).Get(ctx, "existing", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, values, mustValues(live))
}
