package agents

import (
	"encoding/json"
	"testing"

	toolkitk8s "github.com/giantswarm/mcp-toolkit/k8s"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	apitypes "k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

// liveRelease is the alert-review HelmRelease as the API server holds it.
func (a *approvalFixture) liveRelease(t *testing.T) *unstructured.Unstructured {
	t.Helper()
	hr, err := a.dyn.Resource(hrGVR).Namespace("kagent").Get(t.Context(), "alert-review", metav1.GetOptions{})
	require.NoError(t, err)
	return hr
}

// bumpGenerationOnSpecWrites makes the fake API server bump
// metadata.generation on a write of a HelmRelease's spec, as the real one does.
func (a *approvalFixture) bumpGenerationOnSpecWrites() {
	a.dyn.PrependReactor("update", "helmreleases", func(act k8stesting.Action) (bool, runtime.Object, error) {
		if act.GetSubresource() == "" {
			obj := act.(k8stesting.UpdateAction).GetObject().(*unstructured.Unstructured)
			obj.SetGeneration(obj.GetGeneration() + 1)
		}
		return false, nil, nil
	})
}

// anotherWriterSaves is another writer's save of the release name: a new
// description, and the generation the API server gives it.
func anotherWriterSaves(t *testing.T, dyn *dynamicfake.FakeDynamicClient, name string) {
	t.Helper()
	cur, err := dyn.Tracker().Get(hrGVR, "kagent", name)
	require.NoError(t, err)
	other := cur.(*unstructured.Unstructured).DeepCopy()
	require.NoError(t, unstructured.SetNestedField(other.Object, "another writer's", "spec", "values", "agent", "description"))
	other.SetGeneration(other.GetGeneration() + 1)
	require.NoError(t, dyn.Tracker().Update(hrGVR, other, "kagent"))
}

// assertAnswersRelease asserts that the agent a write answers describes hr
// alone: its generation, its values and its etag.
func assertAnswersRelease(t *testing.T, hr *unstructured.Unstructured, got Agent) {
	t.Helper()
	want, _, _ := unstructured.NestedString(hr.Object, "spec", "values", "agent", "description")
	gotDesc, _, _ := unstructured.NestedString(got.Values, "agent", "description")
	assert.Equal(t, hr.GetGeneration(), got.Generation, "generation")
	assert.Equal(t, want, gotDesc, "values")
	assert.Equal(t, toolkitk8s.ETag(hr), got.ETag, "etag")
}

// staleETag is the etag the release had one generation ago.
func staleETag(hr *unstructured.Unstructured) string {
	old := hr.DeepCopy()
	old.SetGeneration(hr.GetGeneration() - 1)
	return toolkitk8s.ETag(old)
}

// get_agent and list_agents report the owning release's etag, the same
// value; a bare Agent has none.
func TestAgentsReportTheirReleaseETag(t *testing.T) {
	a := newApprovalFixture(t, nil)
	mustCreate(t, a.fixture, agentGVR, agentObject("kagent", "bare", "", "", true, true))
	want := toolkitk8s.ETag(a.liveRelease(t))

	agent, err := a.svc.Get(dana(t), Location{}, "alert-review")
	require.NoError(t, err)
	assert.Equal(t, want, agent.ETag)
	bare, err := a.svc.Get(dana(t), Location{}, "bare")
	require.NoError(t, err)
	assert.Empty(t, bare.ETag)

	list, err := a.svc.List(dana(t), Location{}, nil)
	require.NoError(t, err)
	listed := map[string]string{}
	for _, l := range list {
		listed[l.Name] = l.Summary().ETag
	}
	assert.Equal(t, want, listed["alert-review"])
	assert.Contains(t, listed, "bare")
	assert.Empty(t, listed["bare"])

	// The bare Agent's answers carry no etag property at all.
	for name, v := range map[string]any{"get_agent": bare, "list_agents": bare.Summary()} {
		raw, err := json.Marshal(v)
		require.NoError(t, err)
		var doc map[string]any
		require.NoError(t, json.Unmarshal(raw, &doc))
		assert.NotContains(t, doc, "etag", name)
	}
}

// An update with the current etag writes, and the agent it returns carries
// the etag of the release it wrote.
func TestUpdateWithTheCurrentETagWritesAndReturnsTheNewOne(t *testing.T) {
	a := newApprovalFixture(t, nil)
	a.bumpGenerationOnSpecWrites()
	read, err := a.svc.Get(dana(t), Location{}, "alert-review")
	require.NoError(t, err)

	res, err := a.svc.UpdateAs(dana(t), "update_agent", Update{Name: "alert-review", Description: new("fresh"), ETag: read.ETag})
	require.NoError(t, err)
	assert.Equal(t, "fresh", a.values(t)["agent"].(map[string]any)["description"])
	written := toolkitk8s.ETag(a.liveRelease(t))
	assert.NotEqual(t, read.ETag, written)
	assert.Equal(t, written, res.Agent.ETag)
}

// A stale etag refuses update_agent, update_agent_access and
// set_agent_approval as a conflict that sends the caller back to get_agent,
// and nothing is written.
func TestAStaleETagRefusesTheWrite(t *testing.T) {
	a := newApprovalFixture(t, nil)
	stale := staleETag(a.liveRelease(t))
	before := a.liveRelease(t)

	for name, write := range map[string]func() error{
		"update_agent": func() error {
			_, err := a.svc.UpdateAs(dana(t), "update_agent", Update{Name: "alert-review", Description: new("x"), ETag: stale})
			return err
		},
		"update_agent_access": func() error {
			_, err := a.svc.UpdateAs(dana(t), "update_agent_access", Update{Name: "alert-review", Egress: &[]string{"https://example.com"}, ETag: stale})
			return err
		},
		"set_agent_approval": func() error {
			_, err := a.svc.SetApproval(dana(t), SetApproval{Name: "alert-review", Settings: map[string]string{"server:github": "Ask"}, ETag: stale})
			return err
		},
	} {
		err := write()
		require.ErrorIs(t, err, ErrConflict, name)
		assert.Contains(t, err.Error(), "agent kagent/alert-review changed since it was read", name)
		assert.Contains(t, err.Error(), "read it again with get_agent and apply the change to what it holds now", name)
	}
	assert.Equal(t, before.GetResourceVersion(), a.liveRelease(t).GetResourceVersion(), "nothing written")
	assert.Equal(t, before.Object["spec"], a.liveRelease(t).Object["spec"])
}

// validate_agent reports a stale etag as it reports a stale
// expectedGeneration: an error of an invalid result.
func TestValidateReportsAStaleETagAsAStaleGeneration(t *testing.T) {
	a := newApprovalFixture(t, nil)
	hr := a.liveRelease(t)
	staleGen := hr.GetGeneration() - 1

	byGen, err := a.svc.ValidateUpdate(dana(t), Update{Name: "alert-review", Description: new("x"), ExpectedGeneration: &staleGen})
	require.NoError(t, err)
	byETag, err := a.svc.ValidateUpdate(dana(t), Update{Name: "alert-review", Description: new("x"), ETag: staleETag(hr)})
	require.NoError(t, err)

	for name, res := range map[string]*ValidateResult{"expectedGeneration": byGen, "etag": byETag} {
		assert.False(t, res.Valid, name)
		require.Len(t, res.Errors, 1, name)
		assert.Contains(t, res.Errors[0], "agent kagent/alert-review changed since it was read", name)
		assert.Contains(t, res.Errors[0], "read it again with get_agent", name)
	}

	current, err := a.svc.ValidateUpdate(dana(t), Update{Name: "alert-review", Description: new("x"), ETag: toolkitk8s.ETag(hr)})
	require.NoError(t, err)
	assert.True(t, current.Valid, current.Errors)
}

// helm-controller writing the release's status after the read leaves the
// etag as it was: the write goes through.
func TestAStatusChangeAfterTheReadKeepsTheETag(t *testing.T) {
	a := newApprovalFixture(t, nil)
	read, err := a.svc.Get(dana(t), Location{}, "alert-review")
	require.NoError(t, err)

	hr := a.liveRelease(t)
	readVersion := hr.GetResourceVersion()
	require.NoError(t, unstructured.SetNestedField(hr.Object, "rev-2", "status", "lastAttemptedRevision"))
	// The API server gives a status write a new resourceVersion; the fake
	// tracker keeps the one it is given.
	hr.SetResourceVersion(readVersion + "-status")
	moved, err := a.dyn.Resource(hrGVR).Namespace("kagent").UpdateStatus(t.Context(), hr, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.Equal(t, read.Generation, moved.GetGeneration(), "a status write leaves the generation")
	require.NotEqual(t, readVersion, a.liveRelease(t).GetResourceVersion(), "and moves the resourceVersion")

	_, err = a.svc.UpdateAs(dana(t), "update_agent", Update{Name: "alert-review", Description: new("after status"), ETag: read.ETag})
	require.NoError(t, err)
	assert.Equal(t, "after status", a.values(t)["agent"].(map[string]any)["description"])
}

// set_agent_approval returns the etag of the release its save left, for the
// caller's next write.
func TestSetApprovalReturnsTheNewETag(t *testing.T) {
	a := newApprovalFixture(t, nil)
	a.bumpGenerationOnSpecWrites()
	read := toolkitk8s.ETag(a.liveRelease(t))

	res, err := a.svc.SetApproval(dana(t), SetApproval{Name: "alert-review", Settings: map[string]string{"server:github": "Ask"}, ETag: read})
	require.NoError(t, err)
	written := toolkitk8s.ETag(a.liveRelease(t))
	assert.NotEqual(t, read, written)
	assert.Equal(t, written, res.Agent.ETag)
	assert.Equal(t, "alert-review", res.Agent.Name)
	assert.Equal(t, alertUID, res.Agent.UID)
}

// Another writer's save between set_agent_approval's write and its read of
// the agent leaves the answer's etag the one of the release it wrote, so the
// caller's next write with it is refused rather than overwriting a change
// the caller never saw.
func TestSetApprovalReturnsTheETagOfItsOwnWrite(t *testing.T) {
	a := newApprovalFixture(t, nil)
	var written *unstructured.Unstructured
	a.dyn.PrependReactor("update", "helmreleases", func(act k8stesting.Action) (bool, runtime.Object, error) {
		if act.GetSubresource() == "" && written == nil {
			obj := act.(k8stesting.UpdateAction).GetObject().(*unstructured.Unstructured)
			obj.SetGeneration(obj.GetGeneration() + 1)
			written = obj.DeepCopy()
		}
		return false, nil, nil
	})
	moved := moveAfterRead(t, a.dyn, "alert-review", func() bool { return written != nil })

	res, err := a.svc.SetApproval(dana(t), SetApproval{Name: "alert-review", Settings: map[string]string{"server:github": "Ask"}})
	require.NoError(t, err)
	require.True(t, *moved, "the other writer saved after this write")
	assert.Equal(t, toolkitk8s.ETag(written), res.Agent.ETag, "the etag of the release this save wrote")
	assert.NotEqual(t, toolkitk8s.ETag(a.liveRelease(t)), res.Agent.ETag)
}

// moveAfterRead makes another writer save the release name once, at the
// first read of the Agent object after the release was read and ready()
// holds: after the write checked the release, before its answer is built.
func moveAfterRead(t *testing.T, dyn *dynamicfake.FakeDynamicClient, name string, ready func() bool) *bool {
	t.Helper()
	releaseRead, moved := false, false
	dyn.PrependReactor("get", "helmreleases", func(k8stesting.Action) (bool, runtime.Object, error) {
		releaseRead = true
		return false, nil, nil
	})
	dyn.PrependReactor("get", "agents", func(k8stesting.Action) (bool, runtime.Object, error) {
		if releaseRead && !moved && ready() {
			moved = true
			anotherWriterSaves(t, dyn, name)
		}
		return false, nil, nil
	})
	return &moved
}

// Another writer's save after update_agent's write leaves the answer the
// release this save wrote: its generation, its values and its etag.
func TestAnUpdateAnswersTheReleaseItWrote(t *testing.T) {
	a := newApprovalFixture(t, nil)
	var written *unstructured.Unstructured
	a.dyn.PrependReactor("update", "helmreleases", func(act k8stesting.Action) (bool, runtime.Object, error) {
		if act.GetSubresource() == "" && written == nil {
			obj := act.(k8stesting.UpdateAction).GetObject().(*unstructured.Unstructured)
			obj.SetGeneration(obj.GetGeneration() + 1)
			written = obj.DeepCopy()
		}
		return false, nil, nil
	})
	moved := moveAfterRead(t, a.dyn, "alert-review", func() bool { return written != nil })

	res, err := a.svc.UpdateAs(dana(t), "update_agent", Update{Name: "alert-review", Description: new("fresh"), ETag: toolkitk8s.ETag(a.liveRelease(t))})
	require.NoError(t, err)
	require.True(t, *moved, "another writer saved after this write")
	assertAnswersRelease(t, written, res.Agent)
	assert.NotEqual(t, toolkitk8s.ETag(a.liveRelease(t)), res.Agent.ETag)
}

// An update in mode commit writes nothing live: the agent it answers is the
// release it checked, even when Flux applies another change before its read
// of the agent.
func TestACommitUpdateReturnsTheETagItChecked(t *testing.T) {
	f, fake, ctx := gitOpsFixture(t, true)
	hr, err := f.dyn.Resource(hrGVR).Namespace("kagent").Get(ctx, "gitops", metav1.GetOptions{})
	require.NoError(t, err)
	hr.SetUID("uid-gitops")
	hr.SetGeneration(3)
	require.NoError(t, f.dyn.Tracker().Update(hrGVR, hr, "kagent"))
	checked := hr.DeepCopy()
	moved := moveAfterRead(t, f.dyn, "gitops", func() bool { return len(fake.PullRequests()) > 0 })

	res, err := f.svc.Update(ctx, Update{Name: "gitops", Description: str("reviews"), ETag: toolkitk8s.ETag(checked), WriteOptions: WriteOptions{Mode: ModeCommit}})
	require.NoError(t, err)
	require.NotEmpty(t, res.Commit.PullRequest)
	require.True(t, *moved, "Flux applied another change after the pull request opened")
	assertAnswersRelease(t, checked, res.Agent)
}

// A dry run answers the release its preview was computed from, even when
// another writer saves before its read of the agent, so applying the preview
// with its etag is refused.
func TestADryRunReturnsTheETagItPreviewed(t *testing.T) {
	a := newApprovalFixture(t, nil)
	checked := a.liveRelease(t)
	moved := moveAfterRead(t, a.dyn, "alert-review", func() bool { return true })

	res, err := a.svc.UpdateAs(dana(t), "update_agent", Update{Name: "alert-review", Description: new("preview"), ETag: toolkitk8s.ETag(checked), WriteOptions: WriteOptions{DryRun: true}})
	require.NoError(t, err)
	require.True(t, *moved, "another writer saved after the preview's read")
	assertAnswersRelease(t, checked, res.Agent)

	_, err = a.svc.UpdateAs(dana(t), "update_agent", Update{Name: "alert-review", Description: new("preview"), ETag: res.Agent.ETag})
	require.ErrorIs(t, err, ErrConflict)
}

// A save that changes nothing writes nothing: its answer is the release it
// checked, even when another writer saves before its read of the agent.
func TestAnUnchangedSaveReturnsTheETagItChecked(t *testing.T) {
	a := newApprovalFixture(t, nil)
	checked := a.liveRelease(t)
	moved := moveAfterRead(t, a.dyn, "alert-review", func() bool { return true })

	res, err := a.svc.UpdateAs(dana(t), "update_agent", Update{Name: "alert-review", ETag: toolkitk8s.ETag(checked)})
	require.NoError(t, err)
	require.Empty(t, res.Changed)
	require.True(t, *moved, "another writer saved after the save's read")
	assertAnswersRelease(t, checked, res.Agent)
}

// A stale etag in mode commit is the conflict that sends the caller back to
// get_agent, even when the release's file in git is out of reach, and no
// pull request is opened.
func TestAStaleETagInCommitModeIsAConflictBeforeGitIsRead(t *testing.T) {
	f, fake, ctx := gitOpsFixture(t, true)
	// A GitOps release defined outside agent-manager's directory: its file
	// is not one a commit can rewrite (TestCommitUpdateRewritesTheReleaseFile).
	flux := map[string]any{KustomizationNameLabel: "agents", KustomizationNamespaceLabel: "flux-system"}
	hr := helmRelease("kagent", "handmade", map[string]any{"agent": map[string]any{"name": "handmade"}}, true, flux)
	hr.SetUID("uid-handmade")
	hr.SetGeneration(3)
	mustCreate(t, f, hrGVR, hr)
	listIn(t, f, "flux-system", "agents", releaseID("kagent", "handmade"))

	_, err := f.svc.Update(ctx, Update{Name: "handmade", Description: str("x"), WriteOptions: WriteOptions{Mode: ModeCommit}})
	require.ErrorIs(t, err, ErrConflict)
	require.Contains(t, err.Error(), "not in agent-manager's directory", "without an etag the file is the refusal")

	_, err = f.svc.Update(ctx, Update{Name: "handmade", Description: str("x"), ETag: staleETag(hr), WriteOptions: WriteOptions{Mode: ModeCommit}})
	require.ErrorIs(t, err, ErrConflict)
	assert.Contains(t, err.Error(), "read it again with get_agent")
	assert.Empty(t, fake.PullRequests())
}

// A setting for an entry another writer removed after the read is a
// conflict that sends the caller back to get_agent, not a complaint about
// the entry, and nothing is written.
func TestSetApprovalWithAStaleETagIsAConflictBeforeItsEntriesAreChecked(t *testing.T) {
	a := newApprovalFixture(t, nil)
	read := toolkitk8s.ETag(a.liveRelease(t))
	hr := a.liveRelease(t)
	require.NoError(t, unstructured.SetNestedSlice(hr.Object, []any{map[string]any{"tool:x_github_merge_pull_request": "Allow"}}, "spec", "values", ToolsValuesKey))
	hr.SetGeneration(hr.GetGeneration() + 1)
	_, err := a.dyn.Resource(hrGVR).Namespace("kagent").Update(t.Context(), hr, metav1.UpdateOptions{})
	require.NoError(t, err)
	before := a.liveRelease(t)

	_, err = a.svc.SetApproval(dana(t), SetApproval{Name: "alert-review", Settings: map[string]string{"server:github": "Ask"}, ETag: read})
	require.ErrorIs(t, err, ErrConflict)
	assert.Contains(t, err.Error(), "read it again with get_agent")
	assert.Equal(t, before.GetResourceVersion(), a.liveRelease(t).GetResourceVersion(), "nothing written")

	// expectedGeneration alone keeps its old answer: the entry is refused.
	staleGen := before.GetGeneration() - 1
	_, err = a.svc.SetApproval(dana(t), SetApproval{Name: "alert-review", Settings: map[string]string{"server:github": "Ask"}, ExpectedGeneration: &staleGen})
	require.ErrorIs(t, err, ErrInvalid)
	assert.Contains(t, err.Error(), `"server:github" is not one of them`)
	assert.Equal(t, before.GetResourceVersion(), a.liveRelease(t).GetResourceVersion(), "nothing written")
}

// A create returns the etag of the release the API server persisted; a
// preview, whose release does not exist yet, returns none.
func TestOnlyAPersistedCreateCarriesAnETag(t *testing.T) {
	a := newApprovalFixture(t, nil)
	a.dyn.PrependReactor("create", "helmreleases", func(act k8stesting.Action) (bool, runtime.Object, error) {
		if obj, ok := act.(k8stesting.CreateAction).GetObject().(*unstructured.Unstructured); ok && obj.GetUID() == "" {
			obj.SetUID(apitypes.UID("uid-" + obj.GetName()))
			obj.SetGeneration(1)
		}
		return false, nil, nil
	})

	preview, err := a.svc.Create(dana(t), Spec{Name: "fresh", ModelConfig: "default-model-config", Toolset: []string{"preset:read-only"}, WriteOptions: WriteOptions{DryRun: true}})
	require.NoError(t, err)
	assert.Empty(t, preview.Agent.ETag)

	created, err := a.svc.Create(dana(t), Spec{Name: "fresh", ModelConfig: "default-model-config", Toolset: []string{"preset:read-only"}})
	require.NoError(t, err)
	hr, err := a.dyn.Resource(hrGVR).Namespace("kagent").Get(t.Context(), "fresh", metav1.GetOptions{})
	require.NoError(t, err)
	require.NotEmpty(t, hr.GetUID())
	assert.Equal(t, toolkitk8s.ETag(hr), created.Agent.ETag)
}

// expectedGeneration still refuses a stale write without an etag; with an
// etag it is ignored, so the current etag writes over a stale generation.
func TestTheETagWinsOverExpectedGeneration(t *testing.T) {
	a := newApprovalFixture(t, nil)
	hr := a.liveRelease(t)
	staleGen := hr.GetGeneration() - 1

	_, err := a.svc.UpdateAs(dana(t), "update_agent", Update{Name: "alert-review", Description: new("x"), ExpectedGeneration: &staleGen})
	require.ErrorIs(t, err, ErrConflict)

	_, err = a.svc.UpdateAs(dana(t), "update_agent", Update{Name: "alert-review", Description: new("by etag"), ETag: toolkitk8s.ETag(hr), ExpectedGeneration: &staleGen})
	require.NoError(t, err)
	assert.Equal(t, "by etag", a.values(t)["agent"].(map[string]any)["description"])

	_, err = a.svc.SetApproval(dana(t), SetApproval{Name: "alert-review", Settings: map[string]string{"server:github": "Ask"}, ETag: toolkitk8s.ETag(a.liveRelease(t)), ExpectedGeneration: &staleGen})
	require.NoError(t, err)
	assert.Equal(t, []any{map[string]any{"server:github": "Ask"}, map[string]any{"tool:x_github_merge_pull_request": "Allow"}}, a.values(t)[ToolsValuesKey])
}

func TestBareAgentETagFollowsWhatGetAgentServes(t *testing.T) {
	obj := &unstructured.Unstructured{Object: map[string]any{}}
	obj.SetUID(apitypes.UID("uid-1"))
	obj.SetGeneration(1)
	require.Equal(t, toolkitk8s.ETag(obj), bareAgentETag(obj), "an Agent without served annotations has the plain etag")

	obj.SetAnnotations(map[string]string{toolkitk8s.DisplayNameAnnotation: "Triage", toolkitk8s.TagsAnnotation: "ops,triage"})
	named := bareAgentETag(obj)
	require.NotEqual(t, toolkitk8s.ETag(obj), named)

	obj.SetAnnotations(map[string]string{toolkitk8s.DisplayNameAnnotation: " Triage ", toolkitk8s.TagsAnnotation: "ops, Triage", "unrelated": "x"})
	require.Equal(t, named, bareAgentETag(obj), "spelling get_agent does not serve and other annotations leave the etag")

	obj.SetAnnotations(map[string]string{toolkitk8s.DisplayNameAnnotation: "Triage", toolkitk8s.TagsAnnotation: "ops,triage", IconURLAnnotation: "https://example.com/i.png"})
	require.NotEqual(t, named, bareAgentETag(obj), "a served annotation changes the etag")

	obj.SetUID("")
	require.Empty(t, bareAgentETag(obj), "a composed Agent has no etag")
}
