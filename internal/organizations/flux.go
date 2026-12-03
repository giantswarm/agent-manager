package organizations

import (
	"context"
	"errors"
	"fmt"

	"github.com/giantswarm/gitops-commit/provenance"
	"github.com/giantswarm/gitops-commit/target"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"

	"github.com/giantswarm/agent-manager/internal/agents"
	"github.com/giantswarm/agent-manager/internal/kube"
)

// fluxGate holds an organization tool's write of an existing object to the
// agent tools' rule on whether Flux applies it from git
// (agents.ResolveFlux): the object's Flux labels count only when the
// Kustomization they name lists it in its inventory, read as the caller.
// Where the caller may not read the organization's own Kustomization, which
// agent-platform-operator names after the namespace and an organization's
// members may not read, agent-manager's ServiceAccount reads it
// (Config.KustomizationReader). Where the object's file lives stays the
// organization tools' own rule: the objects path for an Organization, the
// content path or public path for what is in its namespaces.
type fluxGate struct {
	caller, reader dynamic.Interface
	// own is the organization's own Kustomization, named after the
	// namespace in an organization namespace or a public namespace, in the
	// organizations' Flux namespace (Config.FluxNamespace); none for an
	// Organization and for the installation models.
	own agents.OwnKustomization
}

// gateFor is the fluxGate of a write as the caller c into the namespace org.
func (s *Service) gateFor(c kube.Client, org Namespace) fluxGate {
	g := fluxGate{caller: c.Dynamic(), reader: s.cfg.KustomizationReader}
	if org.Scope != scopePlatform && org.Organization != "" {
		g.own = agents.OwnKustomization{Name: org.Name, Namespace: s.cfg.FluxNamespace}
	}
	return g
}

// organizationGate is the gate of a write of an Organization as the caller
// c: the installation's Kustomization applies it, which agent-manager's
// ServiceAccount does not read for the caller.
func organizationGate(c kube.Client) fluxGate {
	return fluxGate{caller: c.Dynamic()}
}

// resolve is agents.ResolveFlux of obj with the gate's readers.
func (g fluxGate) resolve(ctx context.Context, obj *unstructured.Unstructured) (agents.FluxRead, error) {
	return agents.ResolveFlux(ctx, g.caller, g.reader, obj, g.own)
}

// kustomizationOf names the Kustomization that obj's Flux labels name.
func kustomizationOf(obj *unstructured.Unstructured) string {
	labels := obj.GetLabels()
	return labels[agents.KustomizationNamespaceLabel] + "/" + labels[agents.KustomizationNameLabel]
}

// mayApply reports whether Flux applies obj, or may: no answer says that it
// does not (agents.NotApplied). A credential write for such a consumer
// defaults to mode commit (writeMode).
func (g fluxGate) mayApply(ctx context.Context, obj *unstructured.Unstructured) bool {
	_, err := g.resolve(ctx, obj)
	return !agents.NotApplied(err)
}

// liveRefusal is mode apply's answer for obj, what, an existing object:
// nil when Flux does not apply it from git (no Flux labels, or labels that
// the Kustomization does not list: forged, or left out of its inventory).
// An object that the Kustomization lists is refused: Flux would revert a
// live change. So are labels that agent-manager cannot confirm (the
// Kustomization is gone, has recorded no inventory yet, or may not be read,
// or the read failed), naming the cause: Flux may apply the object then.
func (g fluxGate) liveRefusal(ctx context.Context, obj *unstructured.Unstructured, what string) error {
	read, err := g.resolve(ctx, obj)
	switch {
	case agents.NotApplied(err):
		return nil
	case err == nil:
		return fmt.Errorf("%w: %s is applied from git by the Flux Kustomization %s, which would revert a live change: use mode commit to change it with a pull request", agents.ErrGitOpsOwned, what, kustomizationOf(obj))
	case read.Source != "":
		return fmt.Errorf("%w: %s: a live change would be undone on the next reconciliation. Change it in that source", agents.ErrGitOpsOwned, read.Source)
	}
	return fmt.Errorf("%w: %s carries the labels of the Flux Kustomization %s, which agent-manager cannot confirm (%v): Flux may apply it and revert a live change. Use mode commit to change it with a pull request", agents.ErrGitOpsOwned, what, kustomizationOf(obj), err)
}

// commitRefusal is mode commit's answer for obj, what, an existing object:
// nil when the Kustomization that its labels name lists it, and nil, as
// before the inventory rule, where neither the caller nor agent-manager's
// ServiceAccount may read that Kustomization: the file the write changes is
// then held to the path rules of the tool alone. An object that Flux does
// not apply from git (no labels, or labels that the Kustomization does not
// list) is refused: no file in git defines it, so it is changed with mode
// apply. Labels that cannot be confirmed (the Kustomization is gone or has
// recorded no inventory yet) are refused, naming the cause, and so is a
// Kustomization that applies obj from a source that is no git source. A read
// that failed otherwise is an error.
func (g fluxGate) commitRefusal(ctx context.Context, obj *unstructured.Unstructured, what string) error {
	read, err := g.resolve(ctx, obj)
	switch {
	case err == nil, read.Unread:
		return nil
	case agents.NotApplied(err):
		return fmt.Errorf("%w: %s was written live, not applied from git (%v), so no file in git defines it: change it with mode apply", agents.ErrConflict, what, err)
	case read.Source != "":
		return invalidf("%s: Flux applies it from there, so a file in a GitHub repository would not be applied. Change it in that source; nothing was written", read.Source)
	case errors.Is(err, target.ErrUnconfirmed):
		return fmt.Errorf("%w: %v: whether Flux applies %s from git is unknown; call again once Flux applied the Kustomization", agents.ErrConflict, err, what)
	case errors.Is(err, provenance.ErrNotGit):
		return invalidf("%s: the Flux Kustomization %s applies it from a source that is no git source (%v), so a file in a GitHub repository would not be applied; nothing was written", what, kustomizationOf(obj), err)
	case apierrors.IsUnauthorized(err):
		return fmt.Errorf("%w: %w", agents.ErrUnauthenticated, err)
	}
	return fmt.Errorf("find whether Flux applies %s from git: %w", what, err)
}
