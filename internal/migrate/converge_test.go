package migrate

import (
	"context"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	"github.com/giantswarm/agent-manager/internal/agents"
)

// managedSource is a chart source agent-manager created on semver.
func managedSource(ns, semver string, labels map[string]string) *unstructured.Unstructured {
	src := ociRepository(ns, semver)
	all := map[string]string{agents.ManagedByLabel: agents.ManagedByValue}
	for k, v := range labels {
		all[k] = v
	}
	src.SetLabels(all)
	return src
}

func converge(t *testing.T, c *cluster, semver, filter string, namespaces ...string) map[string]SourceReport {
	t.Helper()
	cfg := agents.ComposeConfig{ChartName: "agent", ChartOCIURL: agents.DefaultChartOCIURL, ChartSemver: semver, ChartSemverFilter: filter, OCIRepositoryAPIVersion: "source.toolkit.fluxcd.io/v1"}
	out := map[string]SourceReport{}
	for _, rep := range ConvergeSources(context.Background(), c.dyn, namespaces, cfg, slog.New(slog.DiscardHandler)) {
		out[rep.Namespace] = rep
	}
	return out
}

// A changed --agent-chart-semver moves the shared source on start, within its
// major, and its tag filter with it.
func TestConvergeSourcesMovesWithinTheMajor(t *testing.T) {
	c := newCluster(managedSource(kagentNS, ">=2.0.0 <3.0.0", nil))

	reps := converge(t, c, "2.3.0", releaseTagFilter, kagentNS, "absent")

	require.Len(t, reps, 1, "a namespace without a source is skipped")
	assert.Equal(t, SourceMoved, reps[kagentNS].Action)
	assert.Equal(t, ">=2.0.0 <3.0.0", reps[kagentNS].From)
	assert.Equal(t, "2.3.0", c.semver(t, kagentNS, "agent"))
	filter, _ := c.semverFilter(t, kagentNS, "agent")
	assert.Equal(t, releaseTagFilter, filter)

	// Back to the range, the filter removed.
	reps = converge(t, c, "2.x", "", kagentNS)
	assert.Equal(t, SourceMoved, reps[kagentNS].Action)
	assert.Equal(t, "2.x", c.semver(t, kagentNS, "agent"))
	_, found := c.semverFilter(t, kagentNS, "agent")
	assert.False(t, found)
}

// An unchanged value writes nothing.
func TestConvergeSourcesLeavesAnUnchangedSource(t *testing.T) {
	c := newCluster(managedSource(kagentNS, "2.x", nil))
	updates := 0
	c.dyn.PrependReactor("update", "ocirepositories", func(k8stesting.Action) (bool, runtime.Object, error) {
		updates++
		return false, nil, nil
	})

	reps := converge(t, c, "2.x", "", kagentNS)

	assert.Equal(t, ActionUnchanged, reps[kagentNS].Action)
	assert.Zero(t, updates)
}

// A source on another major, one in GitOps or one agent-manager did not
// create is never written.
func TestConvergeSourcesRefusesWhatItDoesNotOwn(t *testing.T) {
	external := ociRepository("other", "2.x")
	pinned := managedSource("pinned", "", nil)
	gitops := gitOpsLabeled(managedSource("gitops", "2.0.0", nil))
	c := newCluster(
		managedSource(kagentNS, "1.x", nil),
		gitops, listedByFlux(gitops),
		external, pinned,
	)

	reps := converge(t, c, "2.3.0", "", kagentNS, "gitops", "other", "pinned")

	for ns, want := range map[string]string{kagentNS: "1.x", "gitops": "2.0.0", "other": "2.x", "pinned": ""} {
		assert.Equal(t, SourceNotMoved, reps[ns].Action, ns)
		assert.NotEmpty(t, reps[ns].Reason, ns)
		assert.Equal(t, want, c.semver(t, ns, "agent"), ns)
	}
	assert.Contains(t, reps[kagentNS].Reason, "migrate command")
}

// A source the Agent Platform ships moves with the platform, never here.
func TestConvergeSourcesLeavesAPlatformOwnedSource(t *testing.T) {
	c := newCluster(managedSource("kagent", ">=2.0.0 <3.0.0", map[string]string{agents.PlatformManagedByLabel: agents.PlatformManagedByValue}))

	reps := converge(t, c, "2.3.0", "", "kagent")

	assert.Equal(t, SourceNotMoved, reps["kagent"].Action)
	assert.Contains(t, reps["kagent"].Reason, "Agent Platform")
	assert.Equal(t, ">=2.0.0 <3.0.0", c.semver(t, "kagent", "agent"))
}

// A source's Flux labels keep it where it is only when the Kustomization
// they name lists it in its inventory: forged labels leave it to
// agent-manager, which moves it; labels it cannot confirm keep it, naming
// the cause.
func TestConvergeSourcesCountsFluxLabelsOnlyWhereTheInventoryListsThem(t *testing.T) {
	forged := gitOpsLabeled(managedSource("forged", "2.0.0", nil))
	unconfirmed := gitOpsLabeled(managedSource("unconfirmed", "2.0.0", nil))
	listed := gitOpsLabeled(managedSource("listed", "2.0.0", nil))
	// The Kustomization lists the source of listed alone; it does not exist
	// for unconfirmed, whose labels name another one.
	unconfirmed.SetLabels(map[string]string{agents.ManagedByLabel: agents.ManagedByValue, agents.KustomizationNameLabel: "gone", agents.KustomizationNamespaceLabel: "flux-giantswarm"})
	c := newCluster(forged, unconfirmed, listed, listedByFlux(listed))

	reps := converge(t, c, "2.3.0", "", "forged", "unconfirmed", "listed")

	assert.Equal(t, SourceMoved, reps["forged"].Action, reps["forged"].Reason)
	assert.Equal(t, "2.3.0", c.semver(t, "forged", "agent"))
	assert.Equal(t, SourceNotMoved, reps["unconfirmed"].Action)
	assert.Contains(t, reps["unconfirmed"].Reason, "which does not exist")
	assert.Equal(t, "2.0.0", c.semver(t, "unconfirmed", "agent"))
	assert.Equal(t, SourceNotMoved, reps["listed"].Action)
	assert.Contains(t, reps["listed"].Reason, "applied by Flux Kustomization flux-giantswarm/flux")
	assert.Equal(t, "2.0.0", c.semver(t, "listed", "agent"))
}

const mirrorURL = "oci://registry.example.com/charts/agent"

// writtenBy records manager in managedFields as the writer of the source's
// spec.url.
func writtenBy(src *unstructured.Unstructured, managers ...string) *unstructured.Unstructured {
	fields := []metav1.ManagedFieldsEntry{
		{Manager: "source-controller", Operation: metav1.ManagedFieldsOperationUpdate, Subresource: "status", FieldsV1: metav1.NewFieldsV1(`{"f:status":{}}`)},
		{Manager: "someone", Operation: metav1.ManagedFieldsOperationUpdate, FieldsV1: metav1.NewFieldsV1(`{"f:spec":{"f:secretRef":{}}}`)},
	}
	for _, m := range managers {
		fields = append(fields, metav1.ManagedFieldsEntry{Manager: m, Operation: metav1.ManagedFieldsOperationUpdate, FieldsV1: metav1.NewFieldsV1(`{"f:spec":{"f:url":{},"f:interval":{}}}`)})
	}
	src.SetManagedFields(fields)
	return src
}

func at(src *unstructured.Unstructured, url string) *unstructured.Unstructured {
	_ = unstructured.SetNestedField(src.Object, url, "spec", "url")
	return src
}

// A changed --agent-chart-oci-url moves a source whose URL agent-manager
// wrote, the range with it, and leaves its other fields.
func TestConvergeSourcesMovesItsOwnURL(t *testing.T) {
	src := writtenBy(at(managedSource(kagentNS, "2.x", nil), mirrorURL), agents.FieldManager)
	_ = unstructured.SetNestedField(src.Object, "pull", "spec", "secretRef", "name")
	c := newCluster(src)

	rep := converge(t, c, ">=2.0.0 <3.0.0", "", kagentNS)[kagentNS]

	assert.Equal(t, SourceMoved, rep.Action, rep.Reason)
	assert.Equal(t, mirrorURL, rep.FromURL)
	assert.Equal(t, agents.DefaultChartOCIURL, rep.ToURL)
	assert.Equal(t, ">=2.0.0 <3.0.0", c.semver(t, kagentNS, "agent"))
	got := c.get(t, ociGVR, kagentNS, "agent")
	url, _, _ := unstructured.NestedString(got.Object, "spec", "url")
	assert.Equal(t, agents.DefaultChartOCIURL, url)
	secret, _, _ := unstructured.NestedString(got.Object, "spec", "secretRef", "name")
	assert.Equal(t, "pull", secret)

	assert.Equal(t, ActionUnchanged, converge(t, c, ">=2.0.0 <3.0.0", "", kagentNS)[kagentNS].Action)
}

// A source on another URL that agent-manager does not own, or whose URL
// somebody else set, stays, and the reason names both URLs and why.
func TestConvergeSourcesLeavesAURLItDidNotWrite(t *testing.T) {
	mine := func(ns, semver string, labels map[string]string) *unstructured.Unstructured {
		return writtenBy(at(managedSource(ns, semver, labels), mirrorURL), agents.FieldManager)
	}
	gitops := gitOpsLabeled(mine("gitops", "2.x", nil))
	c := newCluster(
		writtenBy(at(ociRepository("external", "2.x"), mirrorURL), "kubectl-create"),
		mine("platform", "2.x", map[string]string{agents.PlatformManagedByLabel: agents.PlatformManagedByValue}),
		gitops, listedByFlux(gitops),
		writtenBy(at(managedSource("patched", "2.x", nil), mirrorURL), "kubectl-patch"),
		writtenBy(at(managedSource("shared", "2.x", nil), mirrorURL), agents.FieldManager, "helm"),
		at(managedSource("restored", "2.x", nil), mirrorURL),
		mine("pinned", "", nil),
		mine("major", "1.x", nil),
	)
	want := map[string]string{
		"external": "not created by agent-manager", "platform": "Agent Platform", "gitops": "GitOps repository",
		"patched": "kubectl-patch", "shared": "agent-manager, helm", "restored": "nobody recorded",
		"pinned": "tag or digest pin", "major": "once spec.url is set",
	}

	reps := converge(t, c, "2.x", "", "external", "platform", "gitops", "patched", "shared", "restored", "pinned", "major")

	for ns, reason := range want {
		assert.Equal(t, SourceNotMoved, reps[ns].Action, ns)
		for _, part := range []string{reason, mirrorURL, agents.DefaultChartOCIURL} {
			assert.Contains(t, reps[ns].Reason, part, ns)
		}
		url, _, _ := unstructured.NestedString(c.get(t, ociGVR, ns, "agent").Object, "spec", "url")
		assert.Equal(t, mirrorURL, url, ns)
	}
}
