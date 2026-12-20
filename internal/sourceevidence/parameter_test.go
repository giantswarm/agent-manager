package sourceevidence

import (
	"encoding/json"
	"maps"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func parameterEvidence(at time.Time) Evidence {
	e := fixtureEvidence()
	sources := []Source{e.Sources[5], e.Sources[4], e.Sources[2], e.Sources[1], e.Sources[0]}
	sources[2].Name = "pending"
	return New(e.Organization, e.Agent, e.Operation, e.Mode, e.Writer, e.Config, sources, at).ForRelease(Agent{Namespace: e.Agent.Namespace, Name: "sre-release"}, sources)
}

func TestAdmissionParameterFixtures(t *testing.T) {
	e := parameterEvidence(validatedAt)
	data, err := Proposal(e)
	require.NoError(t, err)
	cm := corev1.ConfigMap{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"}, ObjectMeta: metav1.ObjectMeta{Name: ParameterName(e.Agent), Namespace: "source-parameters"}, Data: data}
	check := func(file string) {
		if *update {
			b, err := json.MarshalIndent(cm, "", "  ")
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(file, append(b, '\n'), 0600))
		}
		b, err := os.ReadFile(file) //nolint:gosec // fixed fixture paths
		require.NoError(t, err)
		var want corev1.ConfigMap
		require.NoError(t, json.Unmarshal(b, &want))
		require.Equal(t, want, cm)
	}
	check("testdata/parameter-proposed.json")

	// A different, previously accepted Git configuration, supplied only as
	// contract test data. It has no pending source.
	cm.Data = map[string]string{}
	for k, v := range data {
		if strings.HasPrefix(k, "proposed.skill.2.") || k == "proposed.expiresAt" || k == "proposed.operation" {
			continue
		}
		cm.Data[strings.Replace(k, "proposed.", "active.", 1)] = v
	}
	maps.Copy(cm.Data, map[string]string{
		"active.id": "sha256:" + strings.Repeat("a", 64), "active.mode": "commit", "active.skills": "2",
		"active.state": "active", "active.releaseUID": "release-uid", "active.releaseGeneration": "4",
		"active.agentUID": "agent-uid", "active.agentGeneration": "2",
		"active.contentRepository": "https://github.com/example/content", "active.contentPath": "org-pay/agent-manager/sre-release.yaml", "active.appliedRevision": commitB,
		"active.publication": "published", "active.credentialRef": "agent-platform-shared-skills-token",
		"active.credentialUID": "secret-uid", "active.credentialVersion": "987",
	})
	check("testdata/parameter-active.json")
}

func TestParameterIsolationReplacementAndExpiry(t *testing.T) {
	ctx := t.Context()
	client := kubefake.NewClientset().CoreV1()
	private := client.ConfigMaps(grants)
	params := client.ConfigMaps("source-parameters")
	restart := func() *ConfigMapStore { return NewConfigMapStore(private).WithParameters(params) }
	store := restart()
	now := time.Now().UTC().Add(-time.Minute)
	e := parameterEvidence(now)
	other := New(Organization{Name: "other", UID: "other-uid", Namespace: "org-other"}, Agent{Namespace: "org-other", Name: "other"}, "create", "apply", "other-writer", e.Config, nil, now).ForRelease(Agent{Namespace: "org-other", Name: "other"}, nil)
	require.NoError(t, store.Put(ctx, other))
	require.NoError(t, store.Put(ctx, e))
	read := func() *corev1.ConfigMap {
		cm, err := params.Get(ctx, ParameterName(e.Agent), metav1.GetOptions{})
		require.NoError(t, err)
		return cm
	}
	cm := read()
	b, err := os.ReadFile("testdata/parameter-proposed.json")
	require.NoError(t, err)
	var expected corev1.ConfigMap
	require.NoError(t, json.Unmarshal(b, &expected))
	expected.Data["proposed.id"] = e.Digest
	expected.Data["proposed.validatedAt"] = now.Format(time.RFC3339Nano)
	expected.Data["proposed.expiresAt"] = e.ExpiresAt.Format(time.RFC3339Nano)
	require.Equal(t, expected.Data, cm.Data)
	require.Empty(t, cm.BinaryData)
	require.Empty(t, cm.Annotations)
	require.Empty(t, cm.Labels)

	b, err = os.ReadFile("testdata/parameter-active.json")
	require.NoError(t, err)
	var active corev1.ConfigMap
	require.NoError(t, json.Unmarshal(b, &active))
	maps.Copy(cm.Data, active.Data)
	_, err = params.Update(ctx, cm, metav1.UpdateOptions{})
	require.NoError(t, err)
	newer := New(e.Organization, e.Agent, "update", "commit", e.Writer, e.Config, nil, now.Add(time.Second)).ForRelease(e.Target.Release, nil)
	require.NoError(t, restart().Put(ctx, newer))
	require.ErrorIs(t, store.Put(ctx, e), ErrSuperseded)
	merged := maps.Clone(active.Data)
	proposal, err := Proposal(newer)
	require.NoError(t, err)
	maps.Copy(merged, proposal)
	require.Equal(t, merged, read().Data)
	_, err = NewConfigMapStore(private).Cleanup(ctx, newer.ExpiresAt, 2)
	require.NoError(t, err)
	_, ok, err := restart().Get(ctx, newer.Agent)
	require.NoError(t, err)
	require.False(t, ok)
	require.Equal(t, merged, read().Data)
	n, err := restart().Cleanup(ctx, newer.ExpiresAt, 1)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	n, err = restart().Cleanup(ctx, newer.ExpiresAt, 1)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	require.Equal(t, active.Data, read().Data)
	list, err := params.List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, list.Items, 1)
}

// A newer preflight commits its private evidence while the previous manager
// is still trying to publish. Even if the newer publisher is interrupted,
// the delayed one must not fill the empty parameter with its stale view.
func TestDelayedProposalCannotPublishAfterSupersession(t *testing.T) {
	ctx := t.Context()
	private := kubefake.NewClientset().CoreV1().ConfigMaps(grants)
	client := kubefake.NewClientset()
	params := client.CoreV1().ConfigMaps("source-parameters")
	older := parameterEvidence(time.Now().Add(-time.Minute))
	newer := parameterEvidence(older.ValidatedAt.Add(time.Second))
	client.PrependReactor("get", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		return false, nil, NewConfigMapStore(private).Put(ctx, newer)
	})
	require.ErrorIs(t, NewConfigMapStore(private).WithParameters(params).Put(ctx, older), ErrSuperseded)
	list, err := params.List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	require.Empty(t, list.Items)
}

func TestCleanupContinuesPastUnknownParameter(t *testing.T) {
	ctx := t.Context()
	client := kubefake.NewClientset()
	pagingLists(client, &[]int{}, nil)
	private := client.CoreV1().ConfigMaps(grants)
	params := client.CoreV1().ConfigMaps("source-parameters")
	store := NewConfigMapStore(private).WithParameters(params)
	e := parameterEvidence(time.Now().Add(-time.Minute))
	other := New(e.Organization, Agent{Namespace: e.Agent.Namespace, Name: "another"}, "create", "apply", e.Writer, e.Config, nil, e.ValidatedAt).ForRelease(e.Target.Release, nil)
	require.NoError(t, store.Put(ctx, e))
	require.NoError(t, store.Put(ctx, other))
	if Name(e.Agent) > Name(other.Agent) {
		e, other = other, e
	}
	bad, err := params.Get(ctx, ParameterName(e.Agent), metav1.GetOptions{})
	require.NoError(t, err)
	bad.Data["version"] = "unknown"
	_, err = params.Update(ctx, bad, metav1.UpdateOptions{})
	require.NoError(t, err)
	n, err := store.Cleanup(ctx, e.ExpiresAt, 2)
	require.ErrorContains(t, err, "unknown admission parameter version")
	require.Equal(t, 1, n)
	_, ok, err := store.Get(ctx, other.Agent)
	require.NoError(t, err)
	require.False(t, ok)
}

func TestExpiredProposalNeverPublished(t *testing.T) {
	client := kubefake.NewClientset().CoreV1()
	store := NewConfigMapStore(client.ConfigMaps(grants)).WithParameters(client.ConfigMaps("source-parameters"))
	err := store.Put(t.Context(), parameterEvidence(time.Now().Add(-2*ProposalTTL)))
	require.ErrorIs(t, err, ErrExpired)
}
