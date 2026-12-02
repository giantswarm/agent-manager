package agents

import (
	"context"
	"errors"
	"fmt"

	"github.com/giantswarm/gitops-commit/provenance"
	"github.com/giantswarm/gitops-commit/target"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
)

// FluxRead is what gitops-commit's Flux resolver (target.NewFlux) found of
// an object: whether the Kustomization that the object's Flux labels name
// lists it in its inventory, and where its file lives.
type FluxRead struct {
	// Target is where the object's file lives, set where Resolved.
	Target target.Target
	// Resolved: the resolver found the whole target, the Kustomization's
	// GitRepository included.
	Resolved bool
	// Listed: the Kustomization lists the object in its inventory. A
	// GitRepository that cannot be read or gives no commit target still
	// leaves it listed; a source that is no GitRepository is the error
	// provenance.ErrNotGit, with Source set.
	Listed bool
	// Unread: the API server refused the read of the Kustomization (to the
	// caller, and to agent-manager's ServiceAccount where ResolveFlux asked it
	// too), so its inventory is unknown and Flux may apply the object.
	Unread bool
	// Source describes the source that is no git source, where the error is
	// provenance.ErrNotGit (nonGitSource).
	Source string
}

// classifyFlux sorts the resolver's answer t, err for an object. The error
// stays for the not-applied answer (notApplied), labels that cannot be
// confirmed (target.ErrUnconfirmed), a refused read of the Kustomization
// (Unread), a source that is no git source (provenance.ErrNotGit, Listed) and
// a read that failed otherwise. The other answers of a source that gives no
// commit target (sourceErrors), and a refused read of the GitRepository, come
// after the inventory listed the object: Listed, without an error.
func classifyFlux(t target.Target, err error) (FluxRead, error) {
	switch {
	case err == nil:
		return FluxRead{Target: t, Resolved: true, Listed: true}, nil
	case refusedRead(err, target.KustomizationGVR):
		return FluxRead{Unread: true}, err
	case errors.Is(err, provenance.ErrNotGit):
		return FluxRead{Listed: true}, err
	case noCommitSource(err), refusedRead(err, target.GitRepositoryGVR):
		return FluxRead{Listed: true}, nil
	}
	return FluxRead{}, err
}

// ResolveFlux is whether Flux applies obj from git, by the agent tools' rule
// (gitOpsRefusal, ownKustomization), for the packages that hold their own
// objects to it: gitops-commit's target.NewFlux reads the Kustomization that
// obj's Flux labels name with caller, and obj counts as applied only when its
// inventory lists obj. Where the API server refuses that read, and the
// Kustomization is own, an organization's own Kustomization (named after its
// namespace), which its members may not read, reader (agent-manager's
// ServiceAccount, Config.KustomizationReader) reads it instead. own empty, or
// reader nil, reads with caller alone.
//
// The answer, as classifyFlux sorts it: no error and Listed (or Resolved), the
// Kustomization lists obj; NotApplied(err), no labels, or labels that the
// Kustomization does not list (forged) or that name a Kustomization of
// another cluster; Unread with the refused read; target.ErrUnconfirmed,
// labels that cannot be confirmed (the Kustomization is gone or has recorded
// no inventory yet); provenance.ErrNotGit with Source, a Kustomization that
// lists obj and applies it from a source that is no git source; any other
// error, a read that failed. Only the first two are an answer on whether
// Flux applies obj: for every other one, Flux may apply it.
//
// obj must carry its apiVersion and kind, as an object read from the API
// server does: the inventory names an object by its group and kind, and
// without them the labels count unconfirmed.
func ResolveFlux(ctx context.Context, caller, reader dynamic.Interface, obj *unstructured.Unstructured, own string) (FluxRead, error) {
	labels := obj.GetLabels()
	if labels[KustomizationNameLabel] != "" && labels[KustomizationNamespaceLabel] != "" && (obj.GetKind() == "" || obj.GetAPIVersion() == "") {
		return FluxRead{}, fmt.Errorf("%w: %s carries no apiVersion and kind, so the inventory of the Kustomization %s/%s cannot be read for it", target.ErrUnconfirmed, obj.GetName(), labels[KustomizationNamespaceLabel], labels[KustomizationNameLabel])
	}
	used := caller
	t, err := target.NewFlux(caller).ForObject(ctx, obj)
	if refusedRead(err, target.KustomizationGVR) && own != "" && reader != nil && labels[KustomizationNameLabel] == own {
		used = reader
		t, err = target.NewFlux(reader).ForObject(ctx, obj)
	}
	read, err := classifyFlux(t, err)
	if source, ok := nonGitSource(ctx, used, obj, err); ok {
		read.Source = source
	}
	return read, err
}

// NotApplied reports whether err, ResolveFlux's, is the answer that Flux
// does not apply the object from git (notApplied).
func NotApplied(err error) bool { return notApplied(err) }
