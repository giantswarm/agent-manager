package migrate

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"

	"github.com/giantswarm/agent-manager/internal/agents"
)

// ConvergeSources moves the agent chart's shared OCIRepository of each
// namespace to the configured URL, range and tag filter, the ones a new source
// is created with, when agent-manager starts. Only a source agent-manager created
// in the cluster, and that Flux does not apply from git or may (gitOpsOf, read
// with dyn), is written, and only within its major: a move to another
// major rewrites the releases' values first, which is this package's migrate
// command. A URL is replaced only where the API server's managedFields say
// agent-manager wrote it: one that somebody else set, such as a mirror or a
// chart under test, stays. A source already as configured is not written. Each namespace's
// outcome is returned and logged; nothing here fails the start.
func ConvergeSources(ctx context.Context, dyn dynamic.Interface, namespaces []string, cfg agents.ComposeConfig, log *slog.Logger) []SourceReport {
	want := agents.BuildOCIRepository("", cfg)
	semver, _, _ := unstructured.NestedString(want.Object, "spec", "ref", "semver")
	filter, _, _ := unstructured.NestedString(want.Object, "spec", "ref", "semverFilter")
	url, _, _ := unstructured.NestedString(want.Object, "spec", "url")
	res := dyn.Resource(gvrFor(want.GetAPIVersion(), "ocirepositories"))

	var out []SourceReport
	for _, ns := range namespaces {
		obj, err := res.Namespace(ns).Get(ctx, want.GetName(), metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			continue
		}
		rep := SourceReport{Name: want.GetName(), Namespace: ns, Ownership: OwnershipHelmRelease, To: semver, ToSemverFilter: filter}
		if err != nil {
			rep.Action, rep.Reason = SourceNotMoved, fmt.Sprintf("get refused: %v", err)
			out = append(out, logSource(log, rep))
			continue
		}
		rep.From, _, _ = unstructured.NestedString(obj.Object, "spec", "ref", "semver")
		rep.FromSemverFilter, _, _ = unstructured.NestedString(obj.Object, "spec", "ref", "semverFilter")
		if u, _, _ := unstructured.NestedString(obj.Object, "spec", "url"); u != url {
			rep.FromURL, rep.ToURL = u, url
		}
		rep.Action, rep.Reason = convergeAction(obj, rep, gitOpsOf(ctx, dyn, obj))
		if rep.Action == SourceMoved {
			if _, err := updateOnConflict(ctx, res.Namespace(ns), rep.Name, func(o *unstructured.Unstructured) error {
				setRef(o, semver, filter)
				return unstructured.SetNestedField(o.Object, url, "spec", "url")
			}); err != nil {
				rep.Action, rep.Reason = SourceNotMoved, fmt.Sprintf("update refused: %v", err)
			}
		}
		out = append(out, logSource(log, rep))
	}
	return out
}

// convergeAction decides whether a source moves to rep.To, and to rep.ToURL
// where that is set, within its major; g is whether Flux applies it from git
// (gitOpsOf).
func convergeAction(obj *unstructured.Unstructured, rep SourceReport, g gitOps) (string, string) {
	action, reason := convergeOwned(obj, rep, g)
	if action == SourceNotMoved && rep.ToURL != "" {
		reason = fmt.Sprintf("points at %s, not the configured agent chart %s, and stays there, so its agents get no chart from the configured registry: %s", rep.FromURL, rep.ToURL, reason)
	}
	return action, reason
}

func convergeOwned(obj *unstructured.Unstructured, rep SourceReport, g gitOps) (string, string) {
	if g.owned {
		return SourceNotMoved, "its desired state lives in a GitOps repository (" + g.via + "): change it there"
	}
	if agents.PlatformOwned(obj) {
		return SourceNotMoved, "it ships with the Agent Platform and moves with the platform release"
	}
	if obj.GetLabels()[agents.ManagedByLabel] != agents.ManagedByValue {
		return SourceNotMoved, "not created by agent-manager"
	}
	if rep.ToURL != "" {
		if by := urlWriters(obj); !slices.Equal(by, []string{agents.FieldManager}) {
			return SourceNotMoved, fmt.Sprintf("agent-manager did not write its spec.url (metadata.managedFields: %s); set spec.url by hand if it should follow", orDefault(strings.Join(by, ", "), "nobody recorded"))
		}
	} else if rep.From == rep.To && rep.FromSemverFilter == rep.ToSemverFilter {
		return ActionUnchanged, "already as configured"
	}
	if rep.From == "" {
		return SourceNotMoved, "spec.ref carries no semver range (a tag or digest pin); move it by hand"
	}
	to, err := TargetMajor(rep.To)
	if err != nil {
		return SourceNotMoved, err.Error()
	}
	if from, err := TargetMajor(rep.From); err != nil || from != to {
		reason := fmt.Sprintf("%s is not on the %d.x line of %s: the migrate command moves it with its releases", rep.From, to, rep.To)
		if rep.ToURL != "" {
			reason += ", once spec.url is set to the configured chart by hand"
		}
		return SourceNotMoved, reason
	}
	return SourceMoved, ""
}

// urlWriters are the field managers metadata.managedFields records for
// spec.url, sorted; none where nothing is recorded, as after a restore from a
// backup.
func urlWriters(obj *unstructured.Unstructured) []string {
	var out []string
	for _, e := range obj.GetManagedFields() {
		if e.Subresource != "" || e.FieldsV1 == nil {
			continue
		}
		var fields struct {
			Spec map[string]json.RawMessage `json:"f:spec"`
		}
		if json.Unmarshal(e.FieldsV1.GetRawBytes(), &fields) != nil {
			continue
		}
		if _, ok := fields.Spec["f:url"]; ok {
			out = append(out, e.Manager)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func logSource(log *slog.Logger, rep SourceReport) SourceReport {
	attrs := []any{"source", rep.Namespace + "/" + rep.Name, "from", rep.From, "to", rep.To, "fromSemverFilter", rep.FromSemverFilter, "toSemverFilter", rep.ToSemverFilter}
	if rep.ToURL != "" {
		attrs = append(attrs, "fromURL", rep.FromURL, "toURL", rep.ToURL)
	}
	switch rep.Action {
	case SourceMoved:
		log.Info("chart source moved to the configured chart", attrs...)
	case SourceNotMoved:
		log.Warn("chart source not moved to the configured chart", append(attrs, "reason", rep.Reason)...)
	}
	return rep
}
