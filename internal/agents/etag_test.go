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
	moved := false
	otherWriter := func(k8stesting.Action) (bool, runtime.Object, error) {
		if written != nil && !moved {
			moved = true
			cur, err := a.dyn.Tracker().Get(hrGVR, "kagent", "alert-review")
			require.NoError(t, err)
			other := cur.(*unstructured.Unstructured).DeepCopy()
			require.NoError(t, unstructured.SetNestedSlice(other.Object, []any{map[string]any{"server:github": "Block"}}, "spec", "values", ToolsValuesKey))
			other.SetGeneration(other.GetGeneration() + 1)
			require.NoError(t, a.dyn.Tracker().Update(hrGVR, other, "kagent"))
		}
		return false, nil, nil
	}
	a.dyn.PrependReactor("get", "helmreleases", otherWriter)
	a.dyn.PrependReactor("list", "helmreleases", otherWriter)

	res, err := a.svc.SetApproval(dana(t), SetApproval{Name: "alert-review", Settings: map[string]string{"server:github": "Ask"}})
	require.NoError(t, err)
	require.True(t, moved, "the other writer saved after this write")
	assert.Equal(t, toolkitk8s.ETag(written), res.Agent.ETag, "the etag of the release this save wrote")
	assert.NotEqual(t, toolkitk8s.ETag(a.liveRelease(t)), res.Agent.ETag)
}

// An update in mode commit writes nothing live: the etag it answers is the
// one of the release it checked, even when Flux applies another change
// before its read of the agent.
func TestACommitUpdateReturnsTheETagItChecked(t *testing.T) {
	f, fake, ctx := gitOpsFixture(t, true)
	hr, err := f.dyn.Resource(hrGVR).Namespace("kagent").Get(ctx, "gitops", metav1.GetOptions{})
	require.NoError(t, err)
	hr.SetUID("uid-gitops")
	hr.SetGeneration(3)
	require.NoError(t, f.dyn.Tracker().Update(hrGVR, hr, "kagent"))
	checked := toolkitk8s.ETag(hr)
	moved := false
	f.dyn.PrependReactor("get", "helmreleases", func(k8stesting.Action) (bool, runtime.Object, error) {
		if len(fake.PullRequests()) > 0 && !moved {
			moved = true
			cur, err := f.dyn.Tracker().Get(hrGVR, "kagent", "gitops")
			require.NoError(t, err)
			other := cur.(*unstructured.Unstructured).DeepCopy()
			other.SetGeneration(other.GetGeneration() + 1)
			require.NoError(t, f.dyn.Tracker().Update(hrGVR, other, "kagent"))
		}
		return false, nil, nil
	})

	res, err := f.svc.Update(ctx, Update{Name: "gitops", Description: str("reviews"), ETag: checked, WriteOptions: WriteOptions{Mode: ModeCommit}})
	require.NoError(t, err)
	require.NotEmpty(t, res.Commit.PullRequest)
	require.True(t, moved, "Flux applied another change after the pull request opened")
	assert.Equal(t, checked, res.Agent.ETag)
}

// A dry run answers the etag of the release its preview was computed from,
// even when another writer saves before its read of the agent, so applying
// the preview with it is refused.
func TestADryRunReturnsTheETagItPreviewed(t *testing.T) {
	a := newApprovalFixture(t, nil)
	checked := toolkitk8s.ETag(a.liveRelease(t))
	reads, moved := 0, false
	a.dyn.PrependReactor("get", "helmreleases", func(k8stesting.Action) (bool, runtime.Object, error) {
		reads++
		if reads == 2 && !moved {
			moved = true
			cur, err := a.dyn.Tracker().Get(hrGVR, "kagent", "alert-review")
			require.NoError(t, err)
			other := cur.(*unstructured.Unstructured).DeepCopy()
			other.SetGeneration(other.GetGeneration() + 1)
			require.NoError(t, a.dyn.Tracker().Update(hrGVR, other, "kagent"))
		}
		return false, nil, nil
	})

	res, err := a.svc.UpdateAs(dana(t), "update_agent", Update{Name: "alert-review", Description: new("preview"), ETag: checked, WriteOptions: WriteOptions{DryRun: true}})
	require.NoError(t, err)
	require.True(t, moved, "another writer saved after the preview's read")
	assert.Equal(t, checked, res.Agent.ETag)

	_, err = a.svc.UpdateAs(dana(t), "update_agent", Update{Name: "alert-review", Description: new("preview"), ETag: res.Agent.ETag})
	require.ErrorIs(t, err, ErrConflict)
}

// A save that changes nothing writes nothing: its answer keeps the etag it
// checked, even when another writer saves before its read of the agent.
func TestAnUnchangedSaveReturnsTheETagItChecked(t *testing.T) {
	a := newApprovalFixture(t, nil)
	checked := toolkitk8s.ETag(a.liveRelease(t))
	reads, moved := 0, false
	a.dyn.PrependReactor("get", "helmreleases", func(k8stesting.Action) (bool, runtime.Object, error) {
		reads++
		if reads == 2 && !moved {
			moved = true
			cur, err := a.dyn.Tracker().Get(hrGVR, "kagent", "alert-review")
			require.NoError(t, err)
			other := cur.(*unstructured.Unstructured).DeepCopy()
			other.SetGeneration(other.GetGeneration() + 1)
			require.NoError(t, a.dyn.Tracker().Update(hrGVR, other, "kagent"))
		}
		return false, nil, nil
	})

	res, err := a.svc.UpdateAs(dana(t), "update_agent", Update{Name: "alert-review", ETag: checked})
	require.NoError(t, err)
	require.Empty(t, res.Changed)
	require.True(t, moved, "another writer saved after the save's read")
	assert.Equal(t, checked, res.Agent.ETag)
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
