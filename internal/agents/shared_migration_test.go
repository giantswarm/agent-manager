package agents

import (
	"context"
	"testing"

	"github.com/giantswarm/gitops-commit/forge"
	"github.com/giantswarm/gitops-commit/forge/forgetest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/yaml"

	"github.com/giantswarm/agent-manager/internal/approvalgrants"
	"github.com/giantswarm/agent-manager/internal/sourceevidence"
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

// migratedValues are migrationValues with the reference the save adds.
func migratedValues(values map[string]any) map[string]any {
	want := runtime.DeepCopyJSON(values)
	want["extraAgentSpec"] = map[string]any{skillsValuesKey: []any{
		map[string]any{"name": "runbooks", "source": map[string]any{"path": "runbooks", "git": map[string]any{
			"url": skillsRepo, "commit": tagHead, "credentialRef": map[string]any{"name": sharedCredentialName, "key": "token"},
		}}},
		map[string]any{"name": "kubectl", "source": map[string]any{"oci": kubectlRef + "@" + kubectlSum}},
	}}
	return want
}

// The bulk migration's write is update_agent without fields: the existing
// admitted path adds only the reference, keeps pins and every other value,
// writes live in mode apply and opens a pull request in mode commit, writing
// nothing live there. A preview of an agent whose pull request is open names
// it, and a second proposal does not open another one.
func TestSharedMigrationUpdateAddsOnlyTheReference(t *testing.T) {
	for _, mode := range []string{ModeApply, ModeCommit} {
		t.Run(mode, func(t *testing.T) {
			f, remote, ctx := organizationFixture(t)
			sharedSourcesFixture(t, f)
			mustCreate(t, f, ociGVR, ociRepository(orgNS, DefaultChartSemver))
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
				head, err := remote.Head(ctx, orgRepo, "main")
				require.NoError(t, err)
				assert.Equal(t, head, preview.Commit.BaseRevision, "the commit the preview read the file at")
			}

			f.dyn.ClearActions()
			res, err := f.svc.Update(ctx, Update{Location: In(orgNS), Name: "existing", ExpectedGeneration: &generation, NewPullRequest: mode == ModeCommit,
				KeepCredentials: true, KeepGrants: true, OnlySharedReferences: true, WriteOptions: WriteOptions{Mode: mode}})
			require.NoError(t, err)
			want := migratedValues(values)
			if mode == ModeCommit {
				// The pull request moves the curated entries into the
				// override, so it changes their lines: a person's repin of
				// one merged during the review conflicts in git instead of
				// being shadowed by the override's older pin.
				delete(want, skillsValuesKey)
			}
			assert.Equal(t, want, res.After, "only the reference is added; pins and settings stay")
			for _, path := range res.Changed {
				assert.Regexp(t, `^(extraAgentSpec\.|skills$)`, path)
			}

			live, err = f.dyn.Resource(hrGVR).Namespace(orgNS).Get(ctx, "existing", metav1.GetOptions{})
			require.NoError(t, err)
			if mode == ModeApply {
				assert.Equal(t, want, mustValues(live))
				return
			}
			noPersistentWrites(t, f.dyn.Actions())
			assert.Equal(t, values, mustValues(live), "mode commit writes nothing live: Flux applies the merge")
			require.Len(t, remote.PullRequests(), 1)
			pr := remote.PullRequests()[0]
			file := orgContent + "/agent-manager/existing.yaml"
			written := map[string]any{}
			require.NoError(t, yaml.Unmarshal(remote.Files(orgRepo, pr.Head)[file], &written))
			writtenValues, _, _ := unstructured.NestedMap(written, "spec", "values")
			assert.NotContains(t, writtenValues, skillsValuesKey, "the curated lines the override copies are rewritten in the pull request")
			assert.Equal(t, want["extraAgentSpec"], writtenValues["extraAgentSpec"], "the override carries their pins")
			again, err := f.svc.Update(ctx, Update{Location: In(orgNS), Name: "existing", WriteOptions: WriteOptions{Mode: mode, DryRun: true}})
			require.NoError(t, err)
			assert.Equal(t, pr.URL, again.Commit.OpenPullRequest, "a preview names the pending pull request")
			assert.Len(t, remote.PullRequests(), 1, "a preview opens nothing")

			// The migration's own preview (newPullRequest) is not refused by
			// its pending pull request: it names it, read from the base, with
			// a forge that computes test merges as with one that does not.
			head := remote.Files(orgRepo, pr.Head)
			merges := &testMergeForge{Remote: remote}
			for name, forge := range map[string]GitHubRemote{"base": remote, "test merge": merges} {
				f.svc.cfg.GitHub = func(string) (GitHubRemote, error) { return forge, nil }
				rerun, err := f.svc.Update(ctx, Update{Location: In(orgNS), Name: "existing", NewPullRequest: true,
					KeepCredentials: true, KeepGrants: true, OnlySharedReferences: true, WriteOptions: WriteOptions{Mode: mode, DryRun: true}})
				require.NoError(t, err, name)
				assert.Equal(t, pr.URL, rerun.Commit.OpenPullRequest, "%s: the migration's preview names its pending pull request", name)
				assert.Equal(t, values, rerun.Before, "%s: read from the base", name)
				assert.Len(t, remote.PullRequests(), 1, name)
				assert.Equal(t, head, remote.Files(orgRepo, pr.Head), "%s: its branch is not written to", name)
			}
		})
	}
}

// A migration save that the current checks would make change a setting
// besides the shared references (here an egress note a non-coding agent no
// longer takes) is refused and writes nothing, in either mode, so a person's
// saved configuration is not rewritten by the bulk migration.
func TestSharedMigrationRefusesChangesBeyondTheReference(t *testing.T) {
	for _, mode := range []string{ModeApply, ModeCommit} {
		t.Run(mode, func(t *testing.T) {
			f, remote, ctx := organizationFixture(t)
			sharedSourcesFixture(t, f)
			mustCreate(t, f, ociGVR, ociRepository(orgNS, DefaultChartSemver))
			values := migrationValues(f)
			values["agent"].(map[string]any)["platformPrompt"] = map[string]any{"egressNote": true}
			seedSharedAgent(t, f, remote, mode, values)
			f.dyn.ClearActions()

			_, err := f.svc.Update(ctx, Update{Location: In(orgNS), Name: "existing", OnlySharedReferences: true, NewPullRequest: mode == ModeCommit, WriteOptions: WriteOptions{Mode: mode}})
			require.ErrorIs(t, err, ErrInvalid)
			assert.Contains(t, err.Error(), "agent.platformPrompt")
			noPersistentWrites(t, f.dyn.Actions())
			assert.Empty(t, remote.PullRequests())
		})
	}
}

// An agent whose values omit agent.name (the chart names it after the
// release) is migrated, at the preview and the write, without the name being
// inserted: only the reference is added.
func TestSharedMigrationKeepsAnOmittedAgentName(t *testing.T) {
	for _, mode := range []string{ModeApply, ModeCommit} {
		t.Run(mode, func(t *testing.T) {
			f, remote, ctx := organizationFixture(t)
			sharedSourcesFixture(t, f)
			mustCreate(t, f, ociGVR, ociRepository(orgNS, DefaultChartSemver))
			values := migrationValues(f)
			delete(values["agent"].(map[string]any), "name")
			seedSharedAgent(t, f, remote, mode, values)
			for _, dryRun := range []bool{true, false} {
				res, err := f.svc.Update(ctx, Update{Location: In(orgNS), Name: "existing", OnlySharedReferences: true, KeepCredentials: true, NewPullRequest: mode == ModeCommit,
					WriteOptions: WriteOptions{Mode: mode, DryRun: dryRun}})
				require.NoError(t, err, "dryRun=%v", dryRun)
				_, has, _ := unstructured.NestedFieldNoCopy(res.After, "agent", "name")
				assert.False(t, has, "no agent.name is inserted")
				assert.Empty(t, beyondSharedReferences(res.Changed), "only the references change: %v", res.Changed)
				assert.NotEmpty(t, res.Changed)
			}
		})
	}
}

// After a migration in mode commit moved the sources into the override and
// shared mode was turned off, an explicit skills edit replaces the override,
// so the chart renders the new pin rather than the override's old one.
func TestSharedMigrationThenSharedModeOffEditTakesEffect(t *testing.T) {
	f, remote, ctx := organizationFixture(t)
	mustCreate(t, f, ociGVR, ociRepository(orgNS, DefaultChartSemver))
	values := migratedValues(migrationValues(f))
	delete(values, skillsValuesKey)
	seedSharedAgent(t, f, remote, ModeApply, values)

	res, err := f.svc.Update(ctx, Update{Location: In(orgNS), Name: "existing", Skills: &Skills{{Name: "runbooks", Path: "runbooks", Git: &GitSkill{URL: skillsRepo, Commit: featureHead}}}})
	require.NoError(t, err)
	extra, _ := res.After["extraAgentSpec"].(map[string]any)
	assert.NotContains(t, extra, skillsValuesKey, "the override no longer shadows the edit")
	assert.Equal(t, Skills{{Name: "runbooks", Path: "runbooks", Git: &GitSkill{URL: skillsRepo, Commit: featureHead}}}, skillsFromValues(res.After))
}

// A person's save between the migration's read and its write is not
// overwritten: the generation read refuses the write before any change.
func TestSharedMigrationRefusesAConcurrentEdit(t *testing.T) {
	f, remote, ctx := organizationFixture(t)
	sharedSourcesFixture(t, f)
	mustCreate(t, f, ociGVR, ociRepository(orgNS, DefaultChartSemver))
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

// A write in mode commit keeps what the release's file sets besides
// spec.values, as mode apply keeps the live release's.
func TestSharedMigrationKeepsTheReleaseFile(t *testing.T) {
	f, remote, ctx := organizationFixture(t)
	sharedSourcesFixture(t, f)
	mustCreate(t, f, ociGVR, ociRepository(orgNS, DefaultChartSemver))
	values := migrationValues(f)
	seedSharedAgent(t, f, remote, ModeCommit, values)
	file := orgContent + "/agent-manager/existing.yaml"
	obj := &unstructured.Unstructured{}
	require.NoError(t, yaml.Unmarshal(remote.Files(orgRepo, "main")[file], &obj.Object))
	require.NoError(t, unstructured.SetNestedField(obj.Object, "30m", "spec", "interval"))
	require.NoError(t, unstructured.SetNestedField(obj.Object, int64(5), "spec", "install", "remediation", "retries"))
	require.NoError(t, unstructured.SetNestedField(obj.Object, "on-call", "metadata", "labels", "team"))
	require.NoError(t, remote.Commit(ctx, orgRepo, "main", "a person's settings", map[string][]byte{file: []byte(ToYAML(obj))}))

	_, err := f.svc.Update(ctx, Update{Location: In(orgNS), Name: "existing", NewPullRequest: true, WriteOptions: WriteOptions{Mode: ModeCommit}})
	require.NoError(t, err)
	require.Len(t, remote.PullRequests(), 1)
	written := &unstructured.Unstructured{}
	require.NoError(t, yaml.Unmarshal(remote.Files(orgRepo, remote.PullRequests()[0].Head)[file], &written.Object))
	want := obj.DeepCopy()
	require.NoError(t, unstructured.SetNestedMap(want.Object, migratedValues(values), "spec", "values"))
	// The file of an agent-manager release carries no status; its label
	// is agent-manager's.
	delete(want.Object, "status")
	require.NoError(t, unstructured.SetNestedField(want.Object, ManagedByValue, "metadata", "labels", ManagedByLabel))
	wantFile := map[string]any{}
	require.NoError(t, yaml.Unmarshal([]byte(ToYAML(want)), &wantFile))
	assert.Equal(t, wantFile, written.Object, "only spec.values changes")
}

// With newPullRequest, a write never adds to the agent's open pull request,
// which may hold a change it would undo: it is refused and writes nothing.
func TestSharedMigrationRefusesAnOpenPullRequest(t *testing.T) {
	f, remote, ctx := organizationFixture(t)
	sharedSourcesFixture(t, f)
	mustCreate(t, f, ociGVR, ociRepository(orgNS, DefaultChartSemver))
	seedSharedAgent(t, f, remote, ModeCommit, migrationValues(f))
	desc := "a person's pending change"
	_, err := f.svc.Update(ctx, Update{Location: In(orgNS), Name: "existing", Description: &desc, WriteOptions: WriteOptions{Mode: ModeCommit}})
	require.NoError(t, err)
	require.Len(t, remote.PullRequests(), 1)
	pr := remote.PullRequests()[0]
	before := remote.Files(orgRepo, pr.Head)

	_, err = f.svc.Update(ctx, Update{Location: In(orgNS), Name: "existing", NewPullRequest: true, WriteOptions: WriteOptions{Mode: ModeCommit}})
	require.ErrorIs(t, err, ErrConflict)
	assert.Contains(t, err.Error(), pr.URL)
	assert.Len(t, remote.PullRequests(), 1)
	assert.Equal(t, before, remote.Files(orgRepo, pr.Head), "the open pull request is not written to")
}

// A change merged to the base after the write read the release's file and
// before it commits is not overwritten, in its values or in another field
// the write keeps: the write is refused.
func TestSharedMigrationRefusesAChangeMergedMeanwhile(t *testing.T) {
	for name, edit := range map[string]func(obj *unstructured.Unstructured){
		"values": func(obj *unstructured.Unstructured) {
			require.NoError(t, unstructured.SetNestedField(obj.Object, "merged meanwhile", "spec", "values", "agent", "description"))
		},
		"spec.interval": func(obj *unstructured.Unstructured) {
			require.NoError(t, unstructured.SetNestedField(obj.Object, "30m", "spec", "interval"))
		},
		"a label": func(obj *unstructured.Unstructured) {
			require.NoError(t, unstructured.SetNestedField(obj.Object, "on-call", "metadata", "labels", "team"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, remote, ctx := organizationFixture(t)
			sharedSourcesFixture(t, f)
			mustCreate(t, f, ociGVR, ociRepository(orgNS, DefaultChartSemver))
			seedSharedAgent(t, f, remote, ModeCommit, migrationValues(f))
			file := orgContent + "/agent-manager/existing.yaml"
			moving := &baseMovingForge{Remote: remote, object: commitBranch("update", orgNS, "existing"), change: func(base map[string][]byte) map[string][]byte {
				obj := &unstructured.Unstructured{}
				require.NoError(t, yaml.Unmarshal(base[file], &obj.Object))
				edit(obj)
				return map[string][]byte{file: []byte(ToYAML(obj))}
			}}
			f.svc.cfg.GitHub = func(string) (GitHubRemote, error) { return moving, nil }

			_, err := f.svc.Update(ctx, Update{Location: In(orgNS), Name: "existing", NewPullRequest: true, WriteOptions: WriteOptions{Mode: ModeCommit}})
			require.ErrorIs(t, err, ErrConflict)
			assert.Contains(t, err.Error(), "changed on main")
			assert.Empty(t, remote.PullRequests())
			require.NotEmpty(t, moving.cut)
			assert.Equal(t, remote.Files(orgRepo, "main"), remote.Files(orgRepo, moving.cut), "the cut head stays without a commit of the write; the merged change stays")
		})
	}
}

// A release file without spec.serviceAccountName stays without one, even
// where agent-manager composes new releases with one: the write changes
// spec.values alone, so Flux reconciles the release as the same identity.
func TestSharedMigrationKeepsTheServiceAccountUnset(t *testing.T) {
	f, remote, ctx := organizationFixture(t)
	sharedSourcesFixture(t, f)
	mustCreate(t, f, ociGVR, ociRepository(orgNS, DefaultChartSemver))
	seedSharedAgent(t, f, remote, ModeCommit, migrationValues(f))
	file := orgContent + "/agent-manager/existing.yaml"
	obj := &unstructured.Unstructured{}
	require.NoError(t, yaml.Unmarshal(remote.Files(orgRepo, "main")[file], &obj.Object))
	unstructured.RemoveNestedField(obj.Object, "spec", "serviceAccountName")
	require.NoError(t, remote.Commit(ctx, orgRepo, "main", "no service account", map[string][]byte{file: []byte(ToYAML(obj))}))
	f.svc.cfg.Compose.ServiceAccountName = "flux-agents"

	_, err := f.svc.Update(ctx, Update{Location: In(orgNS), Name: "existing", NewPullRequest: true, KeepCredentials: true, WriteOptions: WriteOptions{Mode: ModeCommit}})
	require.NoError(t, err)
	require.Len(t, remote.PullRequests(), 1)
	written := &unstructured.Unstructured{}
	require.NoError(t, yaml.Unmarshal(remote.Files(orgRepo, remote.PullRequests()[0].Head)[file], &written.Object))
	_, has, _ := unstructured.NestedFieldNoCopy(written.Object, "spec", "serviceAccountName")
	assert.False(t, has, "no service account is added")
}

// A release file that selects its chart with spec.chart is not migrated:
// private skill sources are validated against the configured chart source
// only, so the save is refused, writes nothing, and adds no spec.chartRef.
func TestSharedMigrationRefusesAChartSelector(t *testing.T) {
	f, remote, ctx := organizationFixture(t)
	sharedSourcesFixture(t, f)
	mustCreate(t, f, ociGVR, ociRepository(orgNS, DefaultChartSemver))
	seedSharedAgent(t, f, remote, ModeCommit, migrationValues(f))
	file := orgContent + "/agent-manager/existing.yaml"
	obj := &unstructured.Unstructured{}
	require.NoError(t, yaml.Unmarshal(remote.Files(orgRepo, "main")[file], &obj.Object))
	unstructured.RemoveNestedField(obj.Object, "spec", "chartRef")
	chart := map[string]any{"spec": map[string]any{"chart": "agent", "version": "2.x", "sourceRef": map[string]any{"kind": "HelmRepository", "name": "agents"}}}
	require.NoError(t, unstructured.SetNestedMap(obj.Object, chart, "spec", "chart"))
	require.NoError(t, remote.Commit(ctx, orgRepo, "main", "a chart selector", map[string][]byte{file: []byte(ToYAML(obj))}))

	before := remote.Files(orgRepo, "main")
	for _, dryRun := range []bool{true, false} {
		_, err := f.svc.Update(ctx, Update{Location: In(orgNS), Name: "existing", NewPullRequest: true, WriteOptions: WriteOptions{Mode: ModeCommit, DryRun: dryRun}})
		require.ErrorIs(t, err, ErrConflict)
		assert.Contains(t, err.Error(), "names no OCIRepository chart source")
		assert.Empty(t, remote.PullRequests())
		assert.Equal(t, before, remote.Files(orgRepo, "main"))
	}
}

// With keepCredentials, a save that would take a read credential of the
// agent's own away from a source is refused and writes nothing, in either
// mode; the agent's skillsGitAuthSecretRef may go when every git source gets
// the shared reference instead.
func TestSharedMigrationKeepsOwnCredentials(t *testing.T) {
	ownSource := func(f *fixture) map[string]any {
		values := migrationValues(f)
		values["extraAgentSpec"] = map[string]any{skillsValuesKey: []any{
			map[string]any{"name": "public", "source": map[string]any{"git": map[string]any{
				"url": publicSource, "commit": tagHead, "credentialRef": map[string]any{"name": "own-token", "key": "token"},
			}}},
		}}
		return values
	}
	agentRef := func(f *fixture) map[string]any {
		values := BuildValues(Spec{Name: "existing", ModelConfig: "own", Toolset: []string{"preset:read-only"}, Skills: Skills{
			{Name: "runbooks", Path: "runbooks", Git: &GitSkill{URL: skillsRepo, Commit: tagHead}},
			{Name: "public", Git: &GitSkill{URL: publicSource, Commit: tagHead}},
		}}, f.svc.cfg.Compose)
		values[SkillsGitAuthValuesKey] = map[string]any{"name": "own-token"}
		return values
	}
	for name, seed := range map[string]func(*fixture) map[string]any{"a source's own credentialRef": ownSource, "an agent reference reaching a public source": agentRef} {
		for _, mode := range []string{ModeApply, ModeCommit} {
			t.Run(name+"/"+mode, func(t *testing.T) {
				f, remote, ctx := organizationFixture(t)
				sharedSourcesFixture(t, f)
				mustCreate(t, f, ociGVR, ociRepository(orgNS, DefaultChartSemver))
				values := seed(f)
				seedSharedAgent(t, f, remote, mode, values)
				base := remote.Files(orgRepo, "main")
				f.dyn.ClearActions()

				_, err := f.svc.Update(ctx, Update{Location: In(orgNS), Name: "existing", KeepCredentials: true, NewPullRequest: mode == ModeCommit, WriteOptions: WriteOptions{Mode: mode}})
				require.ErrorIs(t, err, ErrInvalid)
				assert.Contains(t, err.Error(), "own-token")
				noPersistentWrites(t, f.dyn.Actions())
				assert.Empty(t, remote.PullRequests())
				assert.Equal(t, base, remote.Files(orgRepo, "main"))
				live, err := f.dyn.Resource(hrGVR).Namespace(orgNS).Get(ctx, "existing", metav1.GetOptions{})
				require.NoError(t, err)
				assert.Equal(t, values, mustValues(live))
			})
		}
	}

	t.Run("an agent reference reaching only shared sources", func(t *testing.T) {
		f, remote, ctx := organizationFixture(t)
		sharedSourcesFixture(t, f)
		mustCreate(t, f, ociGVR, ociRepository(orgNS, DefaultChartSemver))
		values := migrationValues(f)
		values[SkillsGitAuthValuesKey] = map[string]any{"name": "own-token"}
		seedSharedAgent(t, f, remote, ModeApply, values)

		res, err := f.svc.Update(ctx, Update{Location: In(orgNS), Name: "existing", KeepCredentials: true})
		require.NoError(t, err)
		want := migratedValues(values)
		delete(want, SkillsGitAuthValuesKey)
		assert.Equal(t, want, res.After, "the shared reference replaces the agent's own")
	})
}

// With keepGrants, the migration's save by a person who is no connector admin
// of a granted connector is refused, at the preview and at the write: the
// stored grant, the running sessions' marks and the release stay.
func TestSharedMigrationKeepsApprovalGrants(t *testing.T) {
	a := newApprovalFixture(t, nil)
	a.grantMerge()
	ctx := asPerson(t.Context(), "bob@example.com")
	before := a.values(t)
	stored := a.stored(t)
	for _, dryRun := range []bool{true, false} {
		_, err := a.svc.UpdateAs(ctx, "update_agent", Update{Name: "alert-review", KeepGrants: true, WriteOptions: WriteOptions{DryRun: dryRun}})
		require.ErrorIs(t, err, ErrInvalid)
		assert.Contains(t, err.Error(), "tool:x_github_merge_pull_request on github")
		assert.Contains(t, err.Error(), "not a connector admin of github")
	}
	assert.Equal(t, stored, a.stored(t))
	assert.Empty(t, a.bindings.drops, "running sessions keep the mark")
	assert.Equal(t, before, a.values(t))

	a.admins["muster"] = true
	res, err := a.svc.UpdateAs(ctx, "update_agent", Update{Name: "alert-review", KeepGrants: true})
	require.NoError(t, err, "a connector admin's save keeps the grant")
	assert.Empty(t, res.Dropped)
}

// An agent whose values already hold the shared reference is not refused for
// a grant its saver cannot keep: with onlySharedReferences the save writes
// nothing and drops nothing, at the preview and at the write, so the
// migration reports it from its status rather than as refused.
func TestSharedMigrationOfAMigratedAgentIgnoresGrants(t *testing.T) {
	values := map[string]any{
		"agent":       map[string]any{"name": "alert-review"},
		"modelConfig": map[string]any{"name": "default-model-config"},
		"tools":       []any{"server:github", map[string]any{"tool:x_github_merge_pull_request": "Allow"}},
		"extraAgentSpec": map[string]any{skillsValuesKey: []any{map[string]any{"name": "runbooks", "source": map[string]any{"git": map[string]any{
			"url": skillsRepo, "commit": tagHead, "credentialRef": map[string]any{"name": sharedCredentialName, "key": "token"},
		}}}}},
	}
	a := newApprovalFixture(t, values)
	a.svc.cfg.Compose.SharedSkillsSecretName = sharedCredentialName
	a.grantMerge()
	ctx := asPerson(t.Context(), "bob@example.com")
	stored := a.stored(t)
	before := a.values(t)
	for _, dryRun := range []bool{true, false} {
		res, err := a.svc.UpdateAs(ctx, "update_agent", Update{Name: "alert-review", KeepGrants: true, OnlySharedReferences: true, WriteOptions: WriteOptions{DryRun: dryRun}})
		require.NoError(t, err, "dryRun=%v", dryRun)
		assert.Empty(t, res.Dropped)
	}
	assert.Equal(t, stored, a.stored(t))
	assert.Empty(t, a.bindings.drops)
	assert.Equal(t, before, a.values(t))
}

// A migration rerun after a live write whose settlement was interrupted
// (the release is at generation 7, the grant still at 6) settles the grant at
// the release's generation, so it is usable again, without writing the
// release; a saver who could not keep it leaves it as it is.
func TestSharedMigrationRerunSettlesGrantsOfAnInterruptedWrite(t *testing.T) {
	values := map[string]any{
		"agent":       map[string]any{"name": "alert-review"},
		"modelConfig": map[string]any{"name": "default-model-config"},
		"tools":       []any{"server:github", map[string]any{"tool:x_github_merge_pull_request": "Allow"}},
		"extraAgentSpec": map[string]any{skillsValuesKey: []any{map[string]any{"name": "runbooks", "source": map[string]any{"git": map[string]any{
			"url": skillsRepo, "commit": tagHead, "credentialRef": map[string]any{"name": sharedCredentialName, "key": "token"},
		}}}}},
	}
	for _, tc := range []struct {
		name          string
		admin         bool
		migrationFrom int64
		// otherValues: the migration recorded values other than the
		// release's: it never wrote, and another writer's change (here one
		// that adds the reference and changes another setting) landed at
		// the generation instead.
		otherValues bool
		settles     bool
	}{
		{"connector admin, migration recorded from generation 6", true, 6, false, true},
		{"no connector admin", false, 6, false, false},
		{"no migration recorded: an unrelated change made the grant stale", true, 0, false, false},
		{"a migration from generation 5, then another change", true, 5, false, false},
		{"interrupted before its write, then another writer's change", true, 6, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			admin := tc.settles
			a := newApprovalFixture(t, values)
			a.svc.cfg.Compose.SharedSkillsSecretName = sharedCredentialName
			a.grants.Put(alertAgent, approvalgrants.Grant{Entry: "tool:x_github_merge_pull_request", Server: "github", ConnectorNamespace: "muster", ConnectorUID: "uid-github", GrantedBy: "dana@example.com", Generation: 6})
			if tc.migrationFrom != 0 {
				intended := a.values(t)
				if tc.otherValues {
					intended = runtime.DeepCopyJSON(intended)
					intended["agent"].(map[string]any)["description"] = "the migration's own values"
				}
				written, err := sourceevidence.ConfigDigest(intended)
				require.NoError(t, err)
				rec, err := a.grants.Get(t.Context(), alertAgent)
				require.NoError(t, err)
				rec.MigrationFrom, rec.MigrationValues = tc.migrationFrom, written
				require.NoError(t, a.grants.Replace(t.Context(), rec))
			}
			a.admins["muster"] = tc.admin
			ctx := asPerson(t.Context(), "bob@example.com")
			before := a.values(t)
			a.dyn.ClearActions()

			res, err := a.svc.UpdateAs(ctx, "update_agent", Update{Name: "alert-review", KeepGrants: true, OnlySharedReferences: true})
			require.NoError(t, err)
			assert.Empty(t, res.Changed)
			assert.Empty(t, res.Dropped)
			for _, act := range a.dyn.Actions() {
				assert.False(t, act.GetVerb() == "update" && act.GetResource().Resource == "helmreleases", "the release is not written: %v", act)
			}
			assert.Equal(t, before, a.values(t))
			stored := a.stored(t)
			require.Len(t, stored, 1)
			if admin {
				assert.Equal(t, int64(7), stored[0].Generation, "the grant holds for the release again")
				require.Len(t, res.Grants, 1)
			} else {
				assert.Equal(t, int64(6), stored[0].Generation, "the grant stays stale")
			}
		})
	}
}

// A Git-owned agent with an approval grant is migrated by the bulk script:
// the preview and the pull request leave the grant as it is (the live
// release is unchanged while the pull request is in review). Once Flux
// applies the merge, the release's new generation makes the grant stale: it
// is not reported for the applied generation, so it holds only once granted
// again, as after any save to git.
func TestSharedMigrationInGitKeepsGrantsUntilTheMergeApplies(t *testing.T) {
	f, remote, ctx := organizationFixture(t)
	sharedSourcesFixture(t, f)
	mustCreate(t, f, ociGVR, ociRepository(orgNS, DefaultChartSemver))
	values := migrationValues(f)
	seedSharedAgent(t, f, remote, ModeCommit, values)
	live, err := f.dyn.Resource(hrGVR).Namespace(orgNS).Get(ctx, "existing", metav1.GetOptions{})
	require.NoError(t, err)
	live.SetUID("uid-existing")
	live.SetGeneration(4)
	live, err = f.dyn.Resource(hrGVR).Namespace(orgNS).Update(ctx, live, metav1.UpdateOptions{})
	require.NoError(t, err)
	grants := approvalgrants.NewMemoryStore()
	f.svc.cfg.Grants = grants
	agent := approvalgrants.Agent{UID: "uid-existing", Namespace: orgNS, Name: "existing"}
	grants.Put(agent, approvalgrants.Grant{Entry: "tool:x_github_merge_pull_request", Server: "github", ConnectorNamespace: "muster", ConnectorUID: "uid-github", GrantedBy: "dana@example.com", Generation: 4})
	stored, err := grants.Get(ctx, agent)
	require.NoError(t, err)

	for _, dryRun := range []bool{true, false} {
		_, err := f.svc.Update(ctx, Update{Location: In(orgNS), Name: "existing", NewPullRequest: true, KeepCredentials: true, KeepGrants: true, OnlySharedReferences: true,
			WriteOptions: WriteOptions{Mode: ModeCommit, DryRun: dryRun}})
		require.NoError(t, err, "dryRun=%v: the grant does not refuse the migration", dryRun)
		now, err := grants.Get(ctx, agent)
		require.NoError(t, err)
		assert.Equal(t, stored, now, "dryRun=%v: the grant stays while the pull request is in review", dryRun)
	}
	require.Len(t, remote.PullRequests(), 1)

	// Flux applies the merge: the release moves to generation 5.
	live.SetGeneration(5)
	require.NoError(t, unstructured.SetNestedMap(live.Object, migratedValues(values), "spec", "values"))
	_, err = f.dyn.Resource(hrGVR).Namespace(orgNS).Update(ctx, live, metav1.UpdateOptions{})
	require.NoError(t, err)
	got, err := f.svc.Get(ctx, In(orgNS), "existing")
	require.NoError(t, err)
	assert.Empty(t, got.Grants, "the grant of generation 4 does not hold for the applied generation")
}

// In mode commit every grant goes with the save, whoever saves: the
// keepGrants refusal says so instead of sending the caller to a connector
// admin.
func TestKeptGrantsRefusalInModeCommit(t *testing.T) {
	st := &site{}
	dropped := []DroppedGrant{{Entry: "tool:x", Server: "github", Reason: "release managed in git (mode commit)"}}
	assert.Contains(t, keptGrantsRefusal(st, "a", true, dropped).Error(), "drops every grant of the agent, whoever saves it")
	assert.Contains(t, keptGrantsRefusal(st, "a", false, dropped).Error(), "A connector admin")
}

// A connector admin's access that goes between the write's check and the
// grants' settlement after the release write does not drop the grant: the
// write was checked to keep it, and it stays at the written generation.
func TestSharedMigrationKeepsGrantsWhenAccessChangesDuringTheWrite(t *testing.T) {
	a := newApprovalFixture(t, nil)
	a.grantMerge()
	a.admins["muster"] = true
	ctx := asPerson(t.Context(), "bob@example.com")
	a.dyn.PrependReactor("update", "helmreleases", func(k8stesting.Action) (bool, runtime.Object, error) {
		a.admins["muster"] = false
		return false, nil, nil
	})
	res, err := a.svc.UpdateAs(ctx, "update_agent", Update{Name: "alert-review", Description: new("migrated"), KeepGrants: true})
	require.NoError(t, err)
	assert.False(t, a.admins["muster"], "the access went before the settlement")
	assert.Empty(t, res.Dropped)
	stored := a.stored(t)
	require.Len(t, stored, 1)
	assert.Equal(t, res.Agent.Generation, stored[0].Generation, "the grant follows the written generation")
	assert.Equal(t, "dana@example.com", stored[0].GrantedBy, "as it was granted")
	for _, d := range a.bindings.drops {
		assert.Len(t, d.Keep, 1, "muster is told to keep the grant: running sessions keep the mark")
	}
}

// A migration merged to git between the preview and the write, in a file
// formatted otherwise (a comment) and with a curated plugin that a save
// would copy into an override, leaves the write nothing to do: it adds no
// shared reference, so it opens no branch or pull request for formatting or
// normalization alone. The same holds in mode apply for the live values.
func TestSharedMigrationMergedMeanwhileCommitsNothing(t *testing.T) {
	plugin := pluginsValues(Plugins{{OCI: kubectlRef + "@" + kubectlSum}})
	t.Run(ModeCommit, func(t *testing.T) {
		f, remote, ctx := organizationFixture(t)
		sharedSourcesFixture(t, f)
		mustCreate(t, f, ociGVR, ociRepository(orgNS, DefaultChartSemver))
		values := migrationValues(f)
		seedSharedAgent(t, f, remote, ModeCommit, values)
		file := orgContent + "/agent-manager/existing.yaml"
		obj := &unstructured.Unstructured{}
		require.NoError(t, yaml.Unmarshal(remote.Files(orgRepo, "main")[file], &obj.Object))
		merged := migratedValues(values)
		merged["plugins"] = plugin
		require.NoError(t, unstructured.SetNestedMap(obj.Object, merged, "spec", "values"))
		content := []byte("# migrated by a person's pull request\n" + ToYAML(obj))
		require.NoError(t, remote.Commit(ctx, orgRepo, "main", "the migration, merged", map[string][]byte{file: content}))
		commits := len(remote.Commits(orgRepo, "main"))

		preview, err := f.svc.Update(ctx, Update{Location: In(orgNS), Name: "existing", WriteOptions: WriteOptions{Mode: ModeCommit, DryRun: true}})
		require.NoError(t, err)
		require.NotEmpty(t, preview.Changed, "a save would normalize the plugin into an override")

		res, err := f.svc.Update(ctx, Update{Location: In(orgNS), Name: "existing", OnlySharedReferences: true, KeepCredentials: true, NewPullRequest: true, WriteOptions: WriteOptions{Mode: ModeCommit}})
		require.NoError(t, err)
		assert.Empty(t, res.Changed)
		assert.Nil(t, res.Commit, "nothing is committed")
		assert.Empty(t, remote.PullRequests())
		assert.Len(t, remote.Commits(orgRepo, "main"), commits)
		assert.Empty(t, remote.Files(orgRepo, Head(commitBranch("update", orgNS, "existing"))), "no branch")
		assert.Equal(t, content, remote.Files(orgRepo, "main")[file])
	})
	t.Run(ModeApply, func(t *testing.T) {
		f, remote, ctx := organizationFixture(t)
		sharedSourcesFixture(t, f)
		mustCreate(t, f, ociGVR, ociRepository(orgNS, DefaultChartSemver))
		values := migratedValues(migrationValues(f))
		values["plugins"] = plugin
		seedSharedAgent(t, f, remote, ModeApply, values)
		f.dyn.ClearActions()
		res, err := f.svc.Update(ctx, Update{Location: In(orgNS), Name: "existing", OnlySharedReferences: true})
		require.NoError(t, err)
		assert.Empty(t, res.Changed)
		noPersistentWrites(t, f.dyn.Actions())
	})
}

// readMovingForge commits change to the base once the release file was read
// on it: another writer's merge between the read and the planning.
type readMovingForge struct {
	*forgetest.Remote
	file   string
	change func(base map[string][]byte) map[string][]byte
	moved  bool
}

func (r *readMovingForge) ReadFile(ctx context.Context, repo forge.Repository, ref, path string) ([]byte, error) {
	content, err := r.Remote.ReadFile(ctx, repo, ref, path)
	if err == nil && path == r.file && !r.moved {
		r.moved = true
		if err := r.Commit(ctx, repo, "main", "another writer", r.change(r.Files(repo, "main"))); err != nil {
			return nil, err
		}
	}
	return content, err
}

// A preview never reports values of one commit as those of another: where the
// base moves while the preview reads the release file, it is refused as a
// conflict; called again, it reports, as its base revision, the commit whose
// release file it read.
func TestSharedMigrationPreviewNamesTheRevisionItRead(t *testing.T) {
	f, remote, ctx := organizationFixture(t)
	sharedSourcesFixture(t, f)
	mustCreate(t, f, ociGVR, ociRepository(orgNS, DefaultChartSemver))
	values := migrationValues(f)
	seedSharedAgent(t, f, remote, ModeCommit, values)
	file := orgContent + "/agent-manager/existing.yaml"
	read, err := remote.Head(ctx, orgRepo, "main")
	require.NoError(t, err)
	moving := &readMovingForge{Remote: remote, file: file, change: func(base map[string][]byte) map[string][]byte {
		obj := &unstructured.Unstructured{}
		require.NoError(t, yaml.Unmarshal(base[file], &obj.Object))
		require.NoError(t, unstructured.SetNestedField(obj.Object, "changed meanwhile", "spec", "values", "agent", "description"))
		return map[string][]byte{file: []byte(ToYAML(obj))}
	}}
	f.svc.cfg.GitHub = func(string) (GitHubRemote, error) { return moving, nil }

	preview := Update{Location: In(orgNS), Name: "existing", WriteOptions: WriteOptions{Mode: ModeCommit, DryRun: true}}
	_, err = f.svc.Update(ctx, preview)
	require.ErrorIs(t, err, ErrConflict)
	assert.Contains(t, err.Error(), "changed on main while this write read it")
	require.True(t, moving.moved)
	moved, err := remote.Head(ctx, orgRepo, "main")
	require.NoError(t, err)
	require.NotEqual(t, read, moved)
	assert.Empty(t, remote.PullRequests())

	again, err := f.svc.Update(ctx, preview)
	require.NoError(t, err)
	assert.Equal(t, moved, again.Commit.BaseRevision, "the commit the previewed values come from")
	assert.Equal(t, "changed meanwhile", again.Before["agent"].(map[string]any)["description"])
}

// A preview with fileRevision reads the release's file at that commit of the
// base, not at its head: the migration asks what the commit a Flux
// Kustomization attempted held, after unrelated commits moved the branch.
// fileRevision is refused outside a dry run of mode commit.
func TestSharedMigrationPreviewAtAFileRevision(t *testing.T) {
	f, remote, ctx := organizationFixture(t)
	sharedSourcesFixture(t, f)
	mustCreate(t, f, ociGVR, ociRepository(orgNS, DefaultChartSemver))
	values := migrationValues(f)
	seedSharedAgent(t, f, remote, ModeCommit, values)
	file := orgContent + "/agent-manager/existing.yaml"
	obj := &unstructured.Unstructured{}
	require.NoError(t, yaml.Unmarshal(remote.Files(orgRepo, "main")[file], &obj.Object))
	require.NoError(t, unstructured.SetNestedMap(obj.Object, migratedValues(values), "spec", "values"))
	require.NoError(t, remote.Commit(ctx, orgRepo, "main", "migration merged", map[string][]byte{file: []byte(ToYAML(obj))}))
	migratedAt, err := remote.Head(ctx, orgRepo, "main")
	require.NoError(t, err)
	require.NoError(t, remote.Commit(ctx, orgRepo, "main", "unrelated", map[string][]byte{orgContent + "/other.yaml": []byte("a: b\n")}))

	preview, err := f.svc.Update(ctx, Update{Location: In(orgNS), Name: "existing", FileRevision: migratedAt, OnlySharedReferences: true, WriteOptions: WriteOptions{Mode: ModeCommit, DryRun: true}})
	require.NoError(t, err)
	assert.Equal(t, migratedAt, preview.Commit.BaseRevision)
	assert.Equal(t, migratedValues(values), preview.Before, "the file as that commit held it")

	for name, upd := range map[string]Update{
		"a write":        {FileRevision: migratedAt, WriteOptions: WriteOptions{Mode: ModeCommit}},
		"mode apply":     {FileRevision: migratedAt, WriteOptions: WriteOptions{DryRun: true}},
		"not a full SHA": {FileRevision: "main", WriteOptions: WriteOptions{Mode: ModeCommit, DryRun: true}},
	} {
		upd.Location, upd.Name = In(orgNS), "existing"
		_, err := f.svc.Update(ctx, upd)
		require.ErrorIs(t, err, ErrInvalid, name)
	}
	assert.Empty(t, remote.PullRequests())
}

// A valuesFrom in the release's file, which Flux has not applied to the
// live release yet, refuses the write before any pull request: its sources
// cannot be checked.
func TestSharedMigrationRefusesValuesFromInGit(t *testing.T) {
	f, remote, ctx := organizationFixture(t)
	sharedSourcesFixture(t, f)
	mustCreate(t, f, ociGVR, ociRepository(orgNS, DefaultChartSemver))
	seedSharedAgent(t, f, remote, ModeCommit, migrationValues(f))
	file := orgContent + "/agent-manager/existing.yaml"
	obj := &unstructured.Unstructured{}
	require.NoError(t, yaml.Unmarshal(remote.Files(orgRepo, "main")[file], &obj.Object))
	require.NoError(t, unstructured.SetNestedSlice(obj.Object, []any{map[string]any{"kind": "ConfigMap", "name": "plugins"}}, "spec", "valuesFrom"))
	require.NoError(t, remote.Commit(ctx, orgRepo, "main", "values from a ConfigMap", map[string][]byte{file: []byte(ToYAML(obj))}))
	before := remote.Files(orgRepo, "main")

	_, err := f.svc.Update(ctx, Update{Location: In(orgNS), Name: "existing", NewPullRequest: true, WriteOptions: WriteOptions{Mode: ModeCommit}})
	require.ErrorIs(t, err, ErrInvalid)
	assert.Contains(t, err.Error(), "valuesFrom")
	assert.Empty(t, remote.PullRequests())
	assert.Equal(t, before, remote.Files(orgRepo, "main"))
}
