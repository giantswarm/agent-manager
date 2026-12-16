package sourceevidence

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

const (
	commitA = "1111111111111111111111111111111111111111"
	commitB = "2222222222222222222222222222222222222222"
	grants  = "agent-manager"
)

var update = flag.Bool("update", false, "rewrite the testdata fixtures")

var validatedAt = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

func fixtureEvidence() Evidence {
	return New(
		Organization{Name: "pay", UID: "6f0c1d2e-0000-4000-8000-000000000001", Namespace: "org-pay"},
		Agent{Namespace: "org-pay", Name: "sre"}, "create", "apply", "jane@example.com",
		"sha256:"+strings.Repeat("c", 64),
		[]Source{
			{Kind: KindPlugin, Repository: "https://github.com/example/shared-skills", Path: "bundles/sre", Commit: commitB, Skills: []string{"triage"}, CredentialRef: "agent-platform-shared-skills-token", Access: AccessShared},
			{Kind: KindSkill, Name: "kubectl", OCI: "ghcr.io/example/kubectl@sha256:" + strings.Repeat("b", 64), Path: "skills/kubectl", Access: AccessOCI},
			{Kind: KindPlugin, Bucket: &Bucket{Endpoint: "https://s3.example.com", Bucket: "plugins", Key: "sre.tar.gz", VersionID: "v1"}, Skills: []string{"oncall"}, Access: AccessBucket},
			{Kind: KindSkill, Name: "runbooks", Repository: "https://github.com/Example/Shared-Skills.git", Path: "runbooks", Commit: commitA, CredentialRef: "agent-platform-shared-skills-token", Access: AccessShared},
			{Kind: KindSkill, Repository: "https://github.com/example/public-skills", Commit: commitA, Access: AccessPublic},
			{Kind: KindSkill, Repository: "https://github.com/example/proposed-skills", Commit: commitA, Access: AccessPending},
		}, validatedAt)
}

// The fixtures are the published contract: the platform's admission policy
// consumes admission.json, and evidence.json is the stored schema.
func TestFixturesAreTheEvidenceAndAdmissionContract(t *testing.T) {
	e := fixtureEvidence()
	for file, value := range map[string]any{"evidence.json": e, "admission-projection.json": Projection(e)} {
		t.Run(file, func(t *testing.T) {
			got, err := json.MarshalIndent(value, "", "  ")
			require.NoError(t, err)
			if *update {
				require.NoError(t, os.WriteFile(filepath.Join("testdata", file), append(got, '\n'), 0o600))
			}
			want, err := os.ReadFile(filepath.Join("testdata", file)) //nolint:gosec // fixed fixture names
			require.NoError(t, err)
			assert.JSONEq(t, string(want), string(got))
		})
	}
}

func TestProjectionListsOnlySourcesWithTheConfiguredCredential(t *testing.T) {
	p := Projection(fixtureEvidence())
	assert.Equal(t, []AdmissionSource{{Repository: "https://github.com/example/shared-skills", CredentialRef: "agent-platform-shared-skills-token"}}, p.Sources)
	assert.True(t, fixtureEvidence().Pending())
	data, err := json.Marshal(p)
	require.NoError(t, err)
	assert.NotContains(t, string(data), "proposed-skills", "a pending source adds no admission scope")
	assert.NotContains(t, string(data), "public-skills", "a public source needs no credential")
}

func TestDigestBindsTheFullProposedConfiguration(t *testing.T) {
	base := fixtureEvidence()
	by := func(e *Evidence, access string) *Source {
		for i := range e.Sources {
			if e.Sources[i].Access == access {
				return &e.Sources[i]
			}
		}
		t.Fatalf("no %s source", access)
		return nil
	}
	changes := map[string]func(*Evidence){
		"mount name":    func(e *Evidence) { by(e, AccessShared).Name = "other" },
		"oci path":      func(e *Evidence) { by(e, AccessOCI).Path = "skills/other" },
		"oci reference": func(e *Evidence) { by(e, AccessOCI).OCI = "ghcr.io/example/kubectl@sha256:" + strings.Repeat("c", 64) },
		"bucket version": func(e *Evidence) {
			b := *by(e, AccessBucket).Bucket
			b.VersionID = "v2"
			by(e, AccessBucket).Bucket = &b
		},
		"bucket skills":    func(e *Evidence) { by(e, AccessBucket).Skills = []string{"other"} },
		"organization uid": func(e *Evidence) { e.Organization.UID = "other" },
		"agent":            func(e *Evidence) { e.Agent.Name = "other" },
		"operation":        func(e *Evidence) { e.Operation = "update" },
		"mode":             func(e *Evidence) { e.Mode = "commit" },
		"writer":           func(e *Evidence) { e.Writer = "mallory@example.com" },
		"configuration":    func(e *Evidence) { e.Config = "sha256:" + strings.Repeat("d", 64) },
		"state":            func(e *Evidence) { e.State = "active" },
		"validatedAt":      func(e *Evidence) { e.ValidatedAt = e.ValidatedAt.Add(time.Minute) },
		"expiresAt":        func(e *Evidence) { e.ExpiresAt = e.ExpiresAt.Add(24 * time.Hour) },
		"commit":           func(e *Evidence) { e.Sources[0].Commit = commitA },
		"path":             func(e *Evidence) { e.Sources[0].Path = "other" },
		"credential":       func(e *Evidence) { e.Sources[0].CredentialRef = "other" },
		"repository":       func(e *Evidence) { e.Sources[0].Repository = "https://github.com/example/other" },
		"plugin skills":    func(e *Evidence) { e.Sources[0].Skills = []string{"other"} },
		"oci digest": func(e *Evidence) {
			e.Sources = append(e.Sources, Source{Kind: KindSkill, OCI: "ghcr.io/example/skill@sha256:" + strings.Repeat("a", 64), Access: AccessOCI})
		},
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			e := fixtureEvidence()
			e.Sources = append([]Source(nil), base.Sources...)
			change(&e)
			assert.NotEqual(t, base.Digest, digest(e))
		})
	}
}

func TestStoreRefusesATamperedRecordAndSupersedesProposals(t *testing.T) {
	ctx := t.Context()
	maps := kubefake.NewClientset().CoreV1().ConfigMaps(grants)
	store := NewConfigMapStore(maps)
	e := fixtureEvidence()
	require.NoError(t, store.Put(ctx, e))
	got, ok, err := store.Get(ctx, e.Agent)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, e, got)

	cm, err := maps.Get(ctx, Name(e.Agent), metav1.GetOptions{})
	require.NoError(t, err)
	var admission Admission
	require.NoError(t, json.Unmarshal([]byte(cm.Data[AdmissionKey]), &admission))
	assert.Equal(t, Projection(e), admission)
	assert.NotContains(t, cm.Data[EvidenceKey], "x-access-token", "evidence holds no secret")

	// A newer proposal of the same agent replaces the earlier one.
	newer := New(e.Organization, e.Agent, "update", "commit", e.Writer, e.Config, e.Sources[:1], validatedAt.Add(time.Minute))
	require.NoError(t, store.Put(ctx, newer))
	got, ok, err = store.Get(ctx, e.Agent)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, newer, got)
	list, err := maps.List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	assert.Len(t, list.Items, 1)

	// An older proposal stored late leaves the newer evidence and projection.
	require.ErrorIs(t, store.Put(ctx, e), ErrSuperseded)
	got, ok, err = store.Get(ctx, e.Agent)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, newer, got)
	cm, err = maps.Get(ctx, Name(e.Agent), metav1.GetOptions{})
	require.NoError(t, err)
	var kept Admission
	require.NoError(t, json.Unmarshal([]byte(cm.Data[AdmissionKey]), &kept))
	assert.Equal(t, Projection(newer), kept)

	// A record whose sources were edited past its digest holds nothing.
	cm, err = maps.Get(ctx, Name(e.Agent), metav1.GetOptions{})
	require.NoError(t, err)
	var doc Evidence
	require.NoError(t, json.Unmarshal([]byte(cm.Data[EvidenceKey]), &doc))
	doc.Sources[0].Repository = "https://github.com/example/injected"
	data, err := json.Marshal(doc)
	require.NoError(t, err)
	cm.Data[EvidenceKey] = string(data)
	_, err = maps.Update(ctx, cm, metav1.UpdateOptions{})
	require.NoError(t, err)
	_, ok, err = store.Get(ctx, e.Agent)
	require.NoError(t, err)
	assert.False(t, ok)
}

// Two first writes race: the older proposal creates the record between the
// newer one's read and create. The newer proposal still ends up stored.
func TestStoreKeepsTheNewerProposalWhenFirstWritesRace(t *testing.T) {
	ctx := t.Context()
	client := kubefake.NewClientset()
	maps := client.CoreV1().ConfigMaps(grants)
	store := NewConfigMapStore(maps)
	older := fixtureEvidence()
	newer := New(older.Organization, older.Agent, "update", "apply", older.Writer, older.Config, older.Sources[:1], validatedAt.Add(time.Minute))
	// The competing request's record, as the store writes it.
	other := kubefake.NewClientset().CoreV1().ConfigMaps(grants)
	require.NoError(t, NewConfigMapStore(other).Put(ctx, older))
	competing, err := other.Get(ctx, Name(older.Agent), metav1.GetOptions{})
	require.NoError(t, err)
	competing.ResourceVersion = ""
	raced := false
	client.PrependReactor("create", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		if raced {
			return false, nil, nil
		}
		raced = true
		// The competing request lands first. The tracker is written
		// directly because the fake client is locked during a reactor.
		if err := client.Tracker().Add(competing); err != nil {
			return true, nil, err
		}
		return true, nil, apierrors.NewAlreadyExists(schema.GroupResource{Resource: "configmaps"}, Name(older.Agent))
	})
	require.NoError(t, store.Put(ctx, newer))
	got, ok, err := store.Get(ctx, older.Agent)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, newer, got)
	cm, err := maps.Get(ctx, Name(older.Agent), metav1.GetOptions{})
	require.NoError(t, err)
	var admission Admission
	require.NoError(t, json.Unmarshal([]byte(cm.Data[AdmissionKey]), &admission))
	assert.Equal(t, Projection(newer), admission)
}

// pagingLists makes the fake client's ConfigMap lists honour Limit and
// Continue, sorted by name as the API server's pages are, and records the
// number of items each list returned.
func pagingLists(client *kubefake.Clientset, pages *[]int, expired map[string]bool) {
	client.PrependReactor("list", "configmaps", func(a k8stesting.Action) (bool, runtime.Object, error) {
		list := a.(k8stesting.ListActionImpl)
		if expired[list.ListOptions.Continue] {
			return true, nil, apierrors.NewResourceExpired("continuation expired")
		}
		obj, err := client.Tracker().List(schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}, schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}, list.GetNamespace())
		if err != nil {
			return true, nil, err
		}
		all := obj.(*corev1.ConfigMapList)
		var items []corev1.ConfigMap
		for _, cm := range all.Items {
			if list.GetListRestrictions().Labels.Matches(labels.Set(cm.Labels)) {
				items = append(items, cm)
			}
		}
		slices.SortFunc(items, func(x, y corev1.ConfigMap) int { return strings.Compare(x.Name, y.Name) })
		opts := list.ListOptions
		start := 0
		if opts.Continue != "" {
			start = slices.IndexFunc(items, func(cm corev1.ConfigMap) bool { return cm.Name > opts.Continue })
			if start < 0 {
				start = len(items)
			}
		}
		out := &corev1.ConfigMapList{Items: items[start:]}
		if opts.Limit > 0 && int64(len(out.Items)) > opts.Limit {
			out.Items = out.Items[:opts.Limit]
			out.Continue = out.Items[len(out.Items)-1].Name
		}
		*pages = append(*pages, len(out.Items))
		return true, out, nil
	})
}

// A pass reads pages of at most limit records and makes at most limit delete
// attempts, also when fresh records and delete conflicts fill them; later
// passes continue and eventually remove every expired record.
func TestCleanupWorkIsBoundedAndResumes(t *testing.T) {
	ctx := t.Context()
	client := kubefake.NewClientset()
	maps := client.CoreV1().ConfigMaps(grants)
	store := NewConfigMapStore(maps)
	org := Organization{Name: "pay", Namespace: "org-pay"}
	var expired []string
	for i := range 6 {
		at := validatedAt
		if i < 3 {
			at = validatedAt.Add(2 * ProposalTTL) // fresh at now
		}
		e := New(org, Agent{Namespace: "org-pay", Name: fmt.Sprintf("agent-%d", i)}, "create", "apply", "jane@example.com", "", nil, at)
		require.NoError(t, store.Put(ctx, e))
		if i >= 3 {
			expired = append(expired, Name(e.Agent))
		}
	}
	var pages []int
	pagingLists(client, &pages, nil)
	deletes, conflicts := 0, 1
	client.PrependReactor("delete", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		deletes++
		if conflicts > 0 {
			conflicts--
			return true, nil, apierrors.NewConflict(schema.GroupResource{Resource: "configmaps"}, "x", errors.New("changed"))
		}
		return false, nil, nil
	})
	now := validatedAt.Add(ProposalTTL + time.Second)
	for range 8 {
		before := deletes
		_, err := store.Cleanup(ctx, now, 2)
		require.NoError(t, err)
		assert.LessOrEqual(t, deletes-before, 2, "delete attempts per pass")
	}
	for _, n := range pages {
		assert.LessOrEqual(t, n, 2, "records read per pass")
	}
	for _, name := range expired {
		_, err := maps.Get(ctx, name, metav1.GetOptions{})
		assert.True(t, apierrors.IsNotFound(err), "%s is removed eventually", name)
	}
}

// The API server expires a continuation long before the next pass: a pass
// that starts over still pages past fresh records filling the first page
// and removes the expired ones behind them.
func TestCleanupReachesExpiredRecordsBehindFreshOnes(t *testing.T) {
	ctx := t.Context()
	client := kubefake.NewClientset()
	maps := client.CoreV1().ConfigMaps(grants)
	store := NewConfigMapStore(maps)
	org := Organization{Name: "pay", Namespace: "org-pay"}
	// Records are listed by name, a hash of the agent: the two that sort
	// last are the expired ones, behind two full pages of fresh records.
	agents := make([]Agent, 6)
	for i := range agents {
		agents[i] = Agent{Namespace: "org-pay", Name: fmt.Sprintf("agent-%d", i)}
	}
	slices.SortFunc(agents, func(a, b Agent) int { return strings.Compare(Name(a), Name(b)) })
	var expired []string
	for i, agent := range agents {
		at := validatedAt.Add(2 * ProposalTTL)
		if i >= 4 {
			at = validatedAt
			expired = append(expired, Name(agent))
		}
		require.NoError(t, store.Put(ctx, New(org, agent, "create", "apply", "jane@example.com", "", nil, at)))
	}
	var pages []int
	stale := map[string]bool{}
	pagingLists(client, &pages, stale)
	now := validatedAt.Add(ProposalTTL + time.Second)
	for range 3 {
		// Every continuation of an earlier pass has expired by now.
		store.mu.Lock()
		if store.next != "" {
			stale[store.next] = true
		}
		store.mu.Unlock()
		_, err := store.Cleanup(ctx, now, 2)
		require.NoError(t, err)
	}
	for _, name := range expired {
		_, err := maps.Get(ctx, name, metav1.GetOptions{})
		assert.True(t, apierrors.IsNotFound(err), "%s is removed", name)
	}
	for _, n := range pages {
		assert.LessOrEqual(t, n, 2, "records read per list")
	}
}

// More fresh records precede the expired ones than one pass reads, and each
// continuation has expired by the next pass: the API server's 410 answer
// offers a replacement continuation, and cleanup resumes with it instead of
// starting over, so it reaches the expired records within a few passes.
func TestCleanupResumesWithTheReplacementContinuation(t *testing.T) {
	ctx := t.Context()
	client := kubefake.NewClientset()
	maps := client.CoreV1().ConfigMaps(grants)
	store := NewConfigMapStore(maps)
	org := Organization{Name: "pay", Namespace: "org-pay"}
	const limit, fresh = 2, 2*2*CleanupPages + 1 // more than two passes of fresh pages
	agents := make([]Agent, fresh+2)
	for i := range agents {
		agents[i] = Agent{Namespace: "org-pay", Name: fmt.Sprintf("agent-%d", i)}
	}
	slices.SortFunc(agents, func(a, b Agent) int { return strings.Compare(Name(a), Name(b)) })
	var expired []string
	for i, agent := range agents {
		at := validatedAt.Add(2 * ProposalTTL)
		if i >= fresh {
			at = validatedAt
			expired = append(expired, Name(agent))
		}
		require.NoError(t, store.Put(ctx, New(org, agent, "create", "apply", "jane@example.com", "", nil, at)))
	}
	var pages []int
	pagingLists(client, &pages, nil)
	stale := map[string]bool{}
	replaced := 0
	client.PrependReactor("list", "configmaps", func(a k8stesting.Action) (bool, runtime.Object, error) {
		cont := a.(k8stesting.ListActionImpl).ListOptions.Continue
		if !stale[cont] {
			return false, nil, nil
		}
		replaced++
		// The replacement resumes at the same place in the list.
		return true, nil, &apierrors.StatusError{ErrStatus: metav1.Status{
			Status:   metav1.StatusFailure,
			Code:     410,
			Reason:   metav1.StatusReasonExpired,
			Message:  "The provided continue parameter is too old to display a consistent list result.",
			ListMeta: metav1.ListMeta{Continue: cont + "~"},
		}}
	})
	now := validatedAt.Add(ProposalTTL + time.Second)
	for range 3 {
		store.mu.Lock()
		if store.next != "" {
			stale[store.next] = true
		}
		store.mu.Unlock()
		_, err := store.Cleanup(ctx, now, limit)
		require.NoError(t, err)
	}
	assert.Positive(t, replaced, "continuations expired between passes")
	for _, name := range expired {
		_, err := maps.Get(ctx, name, metav1.GetOptions{})
		assert.True(t, apierrors.IsNotFound(err), "%s is removed", name)
	}
	for _, n := range pages {
		assert.LessOrEqual(t, n, limit, "records read per list")
	}
}

// More than CleanupPages pages of fresh records precede the expired ones: a
// pass stops mid-list, the next one follows within CleanupResumeInterval
// and continues from there, so the expired records behind are removed.
func TestCleanupWalksPastMoreFreshPagesThanOnePassReads(t *testing.T) {
	ctx := t.Context()
	client := kubefake.NewClientset()
	maps := client.CoreV1().ConfigMaps(grants)
	store := NewConfigMapStore(maps)
	org := Organization{Name: "pay", Namespace: "org-pay"}
	const limit, fresh = 2, 2*2*CleanupPages + 1 // more than two passes of fresh pages
	agents := make([]Agent, fresh+2)
	for i := range agents {
		agents[i] = Agent{Namespace: "org-pay", Name: fmt.Sprintf("agent-%d", i)}
	}
	slices.SortFunc(agents, func(a, b Agent) int { return strings.Compare(Name(a), Name(b)) })
	var expired []string
	for i, agent := range agents {
		at := validatedAt.Add(2 * ProposalTTL)
		if i >= fresh {
			at = validatedAt
			expired = append(expired, Name(agent))
		}
		require.NoError(t, store.Put(ctx, New(org, agent, "create", "apply", "jane@example.com", "", nil, at)))
	}
	var pages []int
	pagingLists(client, &pages, nil)
	now := validatedAt.Add(ProposalTTL + time.Second)
	_, err := store.Cleanup(ctx, now, limit)
	require.NoError(t, err)
	assert.Equal(t, CleanupPages, len(pages), "one pass reads at most CleanupPages pages")
	assert.Equal(t, CleanupResumeInterval, store.nextPass(), "a walk under way resumes soon")
	for range 3 {
		_, err := store.Cleanup(ctx, now, limit)
		require.NoError(t, err)
	}
	for _, name := range expired {
		_, err := maps.Get(ctx, name, metav1.GetOptions{})
		assert.True(t, apierrors.IsNotFound(err), "%s is removed", name)
	}
}

func TestCleanupRemovesExpiredAndUnreadableProposalsWithinItsBound(t *testing.T) {
	ctx := t.Context()
	client := kubefake.NewClientset()
	maps := client.CoreV1().ConfigMaps(grants)
	store := NewConfigMapStore(maps)
	for _, name := range []string{"a", "b", "c"} {
		e := New(Organization{Name: "pay", Namespace: "org-pay"}, Agent{Namespace: "org-pay", Name: name}, "create", "apply", "jane@example.com", "", nil, validatedAt)
		require.NoError(t, store.Put(ctx, e))
	}
	fresh := New(Organization{Name: "pay", Namespace: "org-pay"}, Agent{Namespace: "org-pay", Name: "fresh"}, "create", "apply", "jane@example.com", "", nil, validatedAt.Add(ProposalTTL))
	require.NoError(t, store.Put(ctx, fresh))
	_, err := maps.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "source-evidence-garbage", Labels: map[string]string{LabelEvidence: "v1"}}, Data: map[string]string{EvidenceKey: "{"}}, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = maps.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "unrelated"}}, metav1.CreateOptions{})
	require.NoError(t, err)

	now := validatedAt.Add(ProposalTTL + time.Second)
	deleted, err := store.Cleanup(ctx, now, 2)
	require.NoError(t, err)
	assert.Equal(t, 2, deleted, "one pass deletes at most its limit")
	deleted, err = store.Cleanup(ctx, now, 10)
	require.NoError(t, err)
	assert.Equal(t, 2, deleted)

	list, err := maps.List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	var names []string
	for _, cm := range list.Items {
		names = append(names, cm.Name)
	}
	assert.ElementsMatch(t, []string{Name(fresh.Agent), "unrelated"}, names)
}
