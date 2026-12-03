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

// fluxGate holds an organization tool's write of an existing object, and
// what its answers report of one (state), to the agent tools' rule on
// whether Flux applies it from git (agents.ResolveFlux): the object's Flux
// labels count only when the Kustomization they name lists it in its
// inventory, read as the caller. Where the caller may not read the
// organization's own Kustomization, which agent-platform-operator names
// after the namespace and an organization's members may not read, or, for an
// Organization, the installation's Kustomization, which an
// organizations-admin may not read, agent-manager's ServiceAccount reads it
// (Config.KustomizationReader). Where the object's file lives stays the
// organization tools' own rule: the objects path for an Organization, the
// content path or public path for what is in its namespaces. A gate is of one
// request: its readers read each Kustomization and GitRepository once
// (agents.NewFluxReads), so every object of an answer, and a write with its
// answer, share one read.
type fluxGate struct {
	caller, reader dynamic.Interface
	// own is the organization's own Kustomization, named after the
	// namespace in an organization namespace or a public namespace, in the
	// organizations' Flux namespace (Config.FluxNamespace); none for an
	// Organization and for the installation models.
	own agents.OwnKustomization
	// installation is the organizations' Flux namespace for the gate of an
	// Organization (organizationGate): the ServiceAccount reads the
	// Kustomization that an Organization's labels name, whatever its name,
	// only where its namespace label names this namespace. Empty: it reads
	// none for an Organization.
	installation string
}

// gateFor is the fluxGate of a request as the caller c in the namespace org.
func (s *Service) gateFor(c kube.Client, org Namespace) fluxGate {
	g := fluxGate{caller: agents.NewFluxReads(c.Dynamic()), reader: agents.NewFluxReads(s.cfg.KustomizationReader)}
	if org.Scope != scopePlatform && org.Organization != "" {
		g.own = agents.OwnKustomization{Name: org.Name, Namespace: s.cfg.FluxNamespace}
	}
	return g
}

// organizationGate is the fluxGate of a request on Organizations as the
// caller c. The installation's Kustomization applies an Organization, and an
// organizations-admin may not read it: agent-manager's ServiceAccount reads it
// for the caller only in the organizations' Flux namespace
// (Config.FluxNamespace), where the agent-platform chart gives it get on
// Kustomizations, and only while that namespace is configured. Labels that
// name another namespace, or no namespace configured, are the caller's
// refused read: the ServiceAccount makes no read for them.
func (s *Service) organizationGate(c kube.Client) fluxGate {
	return fluxGate{caller: agents.NewFluxReads(c.Dynamic()), reader: agents.NewFluxReads(s.cfg.KustomizationReader), installation: s.cfg.FluxNamespace}
}

// resolve is agents.ResolveFlux of obj with the gate's readers.
func (g fluxGate) resolve(ctx context.Context, obj *unstructured.Unstructured) (agents.FluxRead, error) {
	own := g.own
	if g.installation != "" {
		// The Kustomization that an Organization's labels name has no name
		// of its own to check: its namespace alone decides
		// (agents.OwnKustomization.names).
		own = agents.OwnKustomization{Name: obj.GetLabels()[agents.KustomizationNameLabel], Namespace: g.installation}
	}
	return agents.ResolveFlux(ctx, g.caller, g.reader, obj, own)
}

// fluxState is whether Flux applies an object from git, as an answer reports
// it: as the writes decide it (fluxGate.resolve), never the labels alone.
type fluxState struct {
	// listed: the Kustomization that the object's labels name lists it in its
	// inventory, also from a source that is not git. Mode apply refuses a
	// change of it, mode commit changes it.
	listed bool
	// unconfirmed says why agent-manager can confirm neither: the
	// Kustomization that the labels name is gone, has recorded no inventory
	// yet, or no reader may read it, or the read failed. Flux may apply the
	// object, so mode apply refuses a change of it.
	unconfirmed string
}

// state is how an answer reports obj, an existing object (fluxState): not
// applied from git where it carries no labels or the Kustomization they name
// does not list it (forged). A read that fails is unconfirmed, never a failed
// answer.
func (g fluxGate) state(ctx context.Context, obj *unstructured.Unstructured) fluxState {
	read, err := g.resolve(ctx, obj)
	switch {
	case agents.NotApplied(err):
		return fluxState{}
	case err == nil, read.Listed:
		return fluxState{listed: true}
	}
	return fluxState{unconfirmed: fmt.Sprintf("agent-manager cannot confirm that the Flux Kustomization %s, which its labels name, applies it (%v): Flux may apply it, so mode apply refuses a change of it; use mode commit", kustomizationOf(obj), err)}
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
// ServiceAccount may read that Kustomization, or the ServiceAccount does not
// read it (labels that name another namespace): the file the write changes is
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
