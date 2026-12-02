package agents

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/giantswarm/gitops-commit/provenance"
	"github.com/giantswarm/gitops-commit/target"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// fluxResolver is gitops-commit's Flux resolver of the site: it reads the
// Namespace, the Kustomization and its GitRepository with the caller's client
// on the installation (site.flux).
func fluxResolver(st *site) target.Resolver {
	return target.NewFlux(st.flux)
}

// notApplied reports whether err is the resolver's answer that Flux does not
// apply the object from git: it carries no Flux labels, or the Kustomization
// they name does not list it in its inventory (forged labels) or applies to
// another cluster. Labels the resolver cannot confirm (target.ErrUnconfirmed:
// the Kustomization is gone or has recorded no inventory yet) are not that
// answer: Flux may still apply the object.
func notApplied(err error) bool {
	return errors.Is(err, target.ErrNotApplied) && !errors.Is(err, target.ErrUnconfirmed)
}

// resolvedLocation is the commit location of t, the target the resolver found
// for an object that carries labels, or the refusal for err, the resolver's
// error. An organization's members may not read the organization's own
// Kustomization, which agent-platform-operator keeps in its Flux namespace and
// names after the organization namespace: when the labels name that
// Kustomization and the caller's read of it is refused, the location is the
// organization's content path, or the public path of its public namespace
// (organizationContent), which that Kustomization builds from.
func (s *Service) resolvedLocation(ctx context.Context, st *site, labels map[string]string, t target.Target, err error) (commitLocation, error) {
	if err == nil {
		return commitLocation{Location: t.Location, kustomization: t.Kustomization.Namespace + "/" + t.Kustomization.Name, prune: t.Kustomization.Prune}, nil
	}
	if kustomizationRefused(err) && labels[KustomizationNameLabel] == st.fluxNS {
		if loc, ok, orgErr := s.organizationContent(ctx, st); orgErr != nil || ok {
			return loc, orgErr
		}
	}
	return commitLocation{}, targetError(err)
}

// withKustomization is loc, the target of an existing release, with what a
// write of the release compares its file with (decodeReleaseValues): the
// spec.targetNamespace and the inventory of the Kustomization that applies
// the target, read as the caller. Only a target that the resolver found has
// a Kustomization: a target the caller names, and an organization's content
// path found when the caller may not read the organization's Kustomization,
// stay as they are, and so does a target whose Kustomization the caller may
// not read. The resolver (gitops-commit v0.12.1) reads the Kustomization but
// returns neither field, so this is a second read; one read needs them in
// target.Target. Another failed read is targetError's.
func (s *Service) withKustomization(ctx context.Context, st *site, loc commitLocation) (commitLocation, error) {
	namespace, name, ok := strings.Cut(loc.kustomization, "/")
	if !ok {
		return loc, nil
	}
	ks, err := st.flux.Resource(target.KustomizationGVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	switch {
	case apierrors.IsForbidden(err):
		return loc, nil
	case err != nil:
		return loc, targetError(fmt.Errorf("get Kustomization %s: %w", loc.kustomization, err))
	}
	loc.targetNamespace, _, _ = unstructured.NestedString(ks.Object, "spec", "targetNamespace")
	entries, _, _ := unstructured.NestedSlice(ks.Object, "status", "inventory", "entries")
	for _, e := range entries {
		entry, _ := e.(map[string]any)
		if id, _ := entry["id"].(string); id != "" {
			loc.applied = append(loc.applied, id)
		}
	}
	return loc, nil
}

// kustomizationRefused reports whether err is the API server refusing the
// caller's read of a Flux Kustomization, not of the Namespace or of the
// Kustomization's GitRepository.
func kustomizationRefused(err error) bool {
	var status apierrors.APIStatus
	if !apierrors.IsForbidden(err) || !errors.As(err, &status) {
		return false
	}
	details := status.Status().Details
	return details != nil && details.Group == target.KustomizationGVR.Group && details.Kind == target.KustomizationGVR.Resource
}

// targetError answers an error of the resolver that gives no target. Labels
// that no Kustomization lists (notApplied) stay as they are, for the caller to
// tell apart. Labels it cannot confirm, and a Kustomization that moves the
// namespace's objects elsewhere, are conflicts that name the way out. A read
// the API server refused, did not authenticate or did not find is
// ErrForbidden, ErrUnauthenticated or ErrNotFound, as wrapKube answers; the
// resolver's message names the read. A Kustomization whose source gives no
// commit target (sourceErrors) is invalid. Any other failure, such as a read
// that timed out, is the backend's.
func targetError(err error) error {
	switch {
	case notApplied(err):
		return err
	case errors.Is(err, target.ErrUnconfirmed):
		return conflictf("%v: name the target with repository, branch and path, or call again once Flux applied the Kustomization", err)
	case errors.Is(err, target.ErrTargetNamespace):
		return conflictf("%v: name the target with repository, branch and path, or use mode apply", err)
	case apierrors.IsForbidden(err):
		return fmt.Errorf("%w: %w", ErrForbidden, err)
	case apierrors.IsUnauthorized(err):
		return fmt.Errorf("%w: %w", ErrUnauthenticated, err)
	case apierrors.IsNotFound(err):
		return fmt.Errorf("%w: %w", ErrNotFound, err)
	case slices.ContainsFunc(sourceErrors, func(sentinel error) bool { return errors.Is(err, sentinel) }):
		return invalidf("no commit target: %v", err)
	default:
		return fmt.Errorf("find the commit target: %w", err)
	}
}

// sourceErrors are provenance's answers for a Kustomization whose source gives
// no commit target: its GitRepository is gone, it is not a GitRepository, it
// follows no branch, it is not on GitHub, or the path leaves the repository.
var sourceErrors = []error{provenance.ErrNotFound, provenance.ErrNotGit, provenance.ErrNoBranch, provenance.ErrNotGitHub, provenance.ErrInvalidPath, provenance.ErrUnknownObject}

// gitOpsRefusal is apply mode's answer for a release that Flux may apply from
// git, nil for one it does not. The release is applied when its Flux labels
// name a Kustomization that lists it in its inventory (gitops-commit's
// target.Flux, read as the caller): the answer names mode commit and the
// target. A release with no labels, or with labels that its Kustomization
// does not list (forged, or left out of the inventory), is written live.
// Labels that cannot be confirmed still refuse: the Kustomization is gone or
// has recorded no inventory yet, the caller may not read it, or the read
// failed. Flux may apply the release then, and would undo a live write.
func (s *Service) gitOpsRefusal(ctx context.Context, st *site, hr *unstructured.Unstructured) error {
	t, err := fluxResolver(st).ForObject(ctx, hr)
	if notApplied(err) {
		return nil
	}
	release, ks := hr.GetNamespace()+"/"+hr.GetName(), hr.GetLabels()[KustomizationNameLabel]
	if err == nil {
		loc := commitLocation{Location: t.Location}
		return gitOpsOwnedf("HelmRelease %s is applied from git by Flux Kustomization %q: a live write would be undone on the next reconciliation. Use mode commit to change it with a pull request in %s", release, ks, loc.describe())
	}
	return gitOpsOwnedf("HelmRelease %s carries the labels of Flux Kustomization %q, which agent-manager cannot confirm or follow to a commit target (%v): Flux may apply it and undo a live write. Use mode commit, and name the target with repository, branch and path where it finds none", release, ks, err)
}
