package agents

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/giantswarm/gitops-commit/target/flux"

	"github.com/giantswarm/gitops-commit/provenance"
	"github.com/giantswarm/gitops-commit/target"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

// fluxResolver is gitops-commit's Flux resolver of the site: it reads the
// Namespace, the Kustomization and its GitRepository with the caller's client
// on the installation (site.flux), each Kustomization and GitRepository once
// in the request.
func fluxResolver(st *site) target.Resolver {
	return flux.NewResolver(st.flux)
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
// for obj, an object that carries labels, or the refusal for err, the
// resolver's error. An organization's members may not read the organization's
// own Kustomization: where the caller's read of it is refused, the location
// is the organization's content path, or the public path of its public
// namespace, once agent-manager's ServiceAccount found that the Kustomization
// lists obj, or could not read it either (ownKustomization). An object that a
// Kustomization lists and applies from a source that gives no commit target
// is refused (sourceRefusal).
func (s *Service) resolvedLocation(ctx context.Context, st *site, obj *unstructured.Unstructured, t target.Target, err error) (commitLocation, error) {
	if err == nil {
		return targetLocation(t), nil
	}
	way := func() targetWay { return s.nameTarget(ctx, st) }
	own, ok, ownErr := s.ownKustomization(ctx, st, obj, err)
	switch {
	case ok && noCommitSource(ownErr):
		return commitLocation{}, sourceRefusal(ctx, st.kustomizationReader, obj, ownErr)
	case ok && ownErr != nil:
		return commitLocation{}, targetError(ownErr, way)
	case ok, ownErr != nil:
		return own.loc, ownErr
	}
	if noCommitSource(err) {
		return commitLocation{}, sourceRefusal(ctx, st.flux, obj, err)
	}
	return commitLocation{}, targetError(err, way)
}

// nameAnyTarget is how a no-target answer tells the caller to name a target
// outside an organization's namespaces (nameTarget).
const nameAnyTarget = "name the target with repository, branch and path"

// targetWay is how an answer in which agent-manager finds no target of the
// site goes on (nameTarget). name tells the caller to name a target in its
// place. none, where set, is why the answer asks for no target: mode commit
// takes no target that the caller names in the site, or, where unread is
// set, agent-manager could not read whether it takes one there, and none
// then ends with its own way out, to call again later (unreadNamespace).
type targetWay struct {
	name   string
	none   string
	unread bool
}

// anyTarget is the way of an answer outside an organization's namespaces:
// name any target (nameAnyTarget).
func anyTarget() targetWay { return targetWay{name: nameAnyTarget} }

// unreadNamespace is the way of an answer where agent-manager could not read
// whether ns, the site's namespace, belongs to an organization (err, the
// failed read of its ServiceAccount): that read decides whether mode commit
// takes a target that the caller names there (organizationPath), so the
// answer asks for none, and says to call again later, when the read may
// answer.
func unreadNamespace(ns string, err error) targetWay {
	return targetWay{none: fmt.Sprintf("agent-manager could not read whether namespace %s belongs to an organization (%v), which decides the target that mode commit takes there: call again later", ns, err), unread: true}
}

// or ends an answer that goes on by w with other, its other way out: name
// the target, or other; where no target that the caller names is taken,
// why, then other; where agent-manager could not read whether one is taken,
// why and to call again later, or other.
func (w targetWay) or(other string) string {
	switch {
	case w.unread:
		return w.none + ", or " + other
	case w.none != "":
		return w.none + ": " + other
	}
	return w.name + ", or " + other
}

// nameTarget is how an answer in which agent-manager finds no target of the
// site goes on: in an organization namespace, or its public namespace, it
// names the organization's content path or public path, the only target
// taken there (requireOrganizationPath). In a namespace of an organization
// whose path agent-manager does not know, it asks for no target, which would
// be refused there, and says why (noNamedTarget). Elsewhere it names any
// target, nameAnyTarget. Where agent-manager's read of the namespace fails,
// Config.OrganizationContent's or Config.Tenants', it cannot tell which of
// these holds, and asks for no target either (unreadNamespace): a target
// named after that answer may be one that the namespace refuses. The writes
// in mode commit read the namespace before they look for a target
// (organizationPath), and fail where that read fails; this reads it again,
// and mode apply's refusal (gitOpsRefusal) reads it here alone.
func (s *Service) nameTarget(ctx context.Context, st *site) targetWay {
	org, ok, err := s.organizationNamespace(ctx, st)
	switch {
	case err != nil:
		return unreadNamespace(st.fluxNS, err)
	case ok:
		return targetWay{name: fmt.Sprintf("name the organization's %s (repository %s, branch %s, path %q)", org.pathName(), org.Content.Repository, org.Content.Branch, org.Content.Directory)}
	}
	none, err := s.noNamedTarget(ctx, st, org)
	if err != nil {
		return unreadNamespace(st.fluxNS, err)
	}
	return targetWay{name: nameAnyTarget, none: none}
}

// noNamedTarget is why mode commit takes no target that the caller names in
// the site, where agent-manager knows no organization's path for it (org,
// organizationNamespace's answer, names none) and Config.Tenants, read by
// the namespace's name as organizationPath reads it, finds it as a namespace
// of an organization: in its public namespace organizationPath's refusal, in
// its organization namespace requireOrganizationPath's refusal of a named
// target, each without its way out (noOrganizationPath). Empty for any other
// site. err is Config.Tenants' read that failed now: whether the site is a
// public namespace (Public) or an organization namespace (Holds). A write in
// mode commit that names a target reads the namespace again
// (organizationPath), and is refused where that read fails or finds a
// namespace of an organization, so no named target is taken there. It is
// read only for an answer that asks for a target: targetError takes it as a
// function.
func (s *Service) noNamedTarget(ctx context.Context, st *site, org OrganizationNamespace) (string, error) {
	if st.loc.IsSet() || s.cfg.Tenants == nil {
		return "", nil
	}
	public, err := s.cfg.Tenants.Public(ctx, st.fluxNS)
	switch {
	case err != nil:
		return "", err
	case public:
		return noOrganizationPath(org, st.fluxNS, publicPathNeeds(st.fluxNS)), nil
	}
	held, err := s.cfg.Tenants.Holds(ctx, st.fluxNS)
	if err != nil || !held {
		return "", err
	}
	return noOrganizationPath(org, st.fluxNS, namedTargetNeeds(st.fluxNS)), nil
}

// targetLocation is the commit location of t, a target the resolver found,
// with what its Kustomization, as the resolver read it (Controller.Object),
// does to the files there: whether it prunes, and whether it substitutes from
// ConfigMaps or Secrets (substitutesFrom).
func targetLocation(t target.Target) commitLocation {
	ks := t.Controller.Object
	return commitLocation{Location: t.Location, kustomization: ks.GetNamespace() + "/" + ks.GetName(), prune: t.Controller.Prunes, substitutesFrom: substitutesFrom(ks), transforms: kustomizationTransforms(ks), images: kustomizationImages(ks)}
}

func kustomizationImages(ks *unstructured.Unstructured) bool {
	if ks == nil {
		return false
	}
	images, _, err := unstructured.NestedSlice(ks.Object, "spec", "images")
	return err != nil || len(images) > 0
}

// kustomizationTransforms reports whether the Flux Kustomization ks changes
// the objects it builds after their files: spec.patches, spec.components or
// spec.images set to anything but nothing, null or an empty list. A spec
// that is no map counts.
func kustomizationTransforms(ks *unstructured.Unstructured) bool {
	if ks == nil {
		return false
	}
	spec, found, err := unstructured.NestedFieldNoCopy(ks.Object, "spec")
	if err != nil || !found {
		return err != nil
	}
	fields, ok := spec.(map[string]any)
	if !ok {
		return true
	}
	for _, field := range []string{"patches", "components"} {
		value := fields[field]
		if value == nil {
			continue
		}
		if list, ok := value.([]any); !ok || len(list) > 0 {
			return true
		}
	}
	// Inline substitutions fill ${...} in the files after the checks, as
	// substituteFrom does (substitutesFrom, refused for every write).
	switch postBuild := fields["postBuild"].(type) {
	case nil:
	case map[string]any:
		switch substitute := postBuild["substitute"].(type) {
		case nil:
		case map[string]any:
			if len(substitute) > 0 {
				return true
			}
		default:
			return true
		}
	default:
		return true
	}
	return false
}

// substitutesFrom reports whether the Flux Kustomization ks fills ${...} in
// the files it applies from ConfigMaps or Secrets: whether it sets
// spec.postBuild.substituteFrom. It fails closed: anything there but nothing,
// null or an empty list counts, and so does a spec or postBuild that is no
// map. Inline spec.postBuild.substitute values are the Kustomization's own
// and do not count.
func substitutesFrom(ks *unstructured.Unstructured) bool {
	value, found, err := unstructured.NestedFieldNoCopy(ks.Object, "spec", "postBuild", "substituteFrom")
	switch {
	case err != nil:
		return true
	case !found || value == nil:
		return false
	}
	list, ok := value.([]any)
	return !ok || len(list) > 0
}

// The ways out of a substitution refusal besides removing the field: for a
// new agent, and for an agent that exists (update_agent, update_agent_access,
// set_agent_approval, and the target of move_agent). Mode apply writes a new
// agent live; it refuses a release that Flux applies (gitOpsRefusal), and so
// the move of one.
const (
	newAgentWay = "create the agent in a namespace whose agents another Kustomization applies, or use mode apply"
	agentWay    = "move the agent to a namespace whose agents another Kustomization applies"
)

// substitution refuses a write in mode commit that adds or rewrites an
// agent's file in loc, its target, where the Kustomization of loc substitutes
// from ConfigMaps or Secrets (substitutesFrom): Flux fills each ${...} in the
// files it applies from them, and the person may not be able to read them
// (giantswarm/connector-manager#22). way is the way out besides removing the
// field. The refusal is no answer in which agent-manager finds no target
// (noTargetError): the writes run it on the target that commitTarget
// answers, so a target that the caller names does not take its place. A
// target that the caller names where agent-manager finds none, and an
// organization's content path or public path found without its
// Kustomization (contentLocation), carry no Kustomization and are not
// refused.
func substitution(loc commitLocation, way string) error {
	if !loc.substitutesFrom {
		return nil
	}
	return invalidf("the agent's file goes to %s, which the Flux Kustomization %s applies, and that Kustomization sets spec.postBuild.substituteFrom: Flux fills each ${...} in the files it applies with values from ConfigMaps or Secrets that you may not be able to read. Remove spec.postBuild.substituteFrom from that Kustomization, or %s; nothing was written", loc.describe(), loc.kustomization, way)
}

// sourceRefusalError refuses an object that a Kustomization lists and applies
// from a source that gives no commit target (sourceErrors): the release of a
// write in mode commit then has no file in a GitHub repository that Flux
// applies, and a target that the caller names does not take its place (the
// owner's decision of 2026-12-02). A new agent is no such object: where its
// namespace's objects come from such a source, agent-manager finds no target
// for it (namespaceLocation).
type sourceRefusalError struct{ error }

func (e sourceRefusalError) Unwrap() error { return e.error }

// sourceRefusal is the refusal of obj for err, a source error of the
// resolver: one that names the source that is no git source
// (nonGitSource, read with reader), else targetError's.
func sourceRefusal(ctx context.Context, reader dynamic.Interface, obj *unstructured.Unstructured, err error) error {
	if source, ok := nonGitSource(ctx, reader, obj, err); ok {
		return sourceRefusalError{invalidf("%s: Flux applies it from there, so a file in a GitHub repository would not be applied. Change it in that source; nothing was written", source)}
	}
	return sourceRefusalError{targetError(err, anyTarget)}
}

// nonGitSource describes where Flux applies obj from, when err, the
// resolver's answer for obj, says that the Kustomization its labels name,
// which lists it, builds from a source that is no GitRepository
// (flux.ErrNotGit), such as an OCIRepository or a Bucket: that
// Kustomization and the source's kind, namespace and name, read again with
// reader, the client that read it for the resolver. ok is false for another
// err, and where the Kustomization cannot be read again.
func nonGitSource(ctx context.Context, reader dynamic.Interface, obj *unstructured.Unstructured, err error) (string, bool) {
	if reader == nil || !errors.Is(err, flux.ErrNotGit) {
		return "", false
	}
	labels := obj.GetLabels()
	namespace, name := labels[KustomizationNamespaceLabel], labels[KustomizationNameLabel]
	ks, getErr := reader.Resource(flux.KustomizationGVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if getErr != nil {
		return "", false
	}
	var flux flux.Objects
	if flux.Add(ks.Object) != nil {
		return "", false
	}
	source := flux.Kustomizations[0].SourceRef
	what := obj.GetKind() + " " + obj.GetName()
	if obj.GetNamespace() != "" {
		what = obj.GetKind() + " " + obj.GetNamespace() + "/" + obj.GetName()
	}
	return fmt.Sprintf("%s is applied by the Flux Kustomization %s/%s from the %s %s/%s, which is not a git source", what, namespace, name, source.Kind, orDefault(source.Namespace, namespace), source.Name), true
}

// ownKustomizationRead is what the organization fallback (ownKustomization)
// finds for an object whose labels name the organization's own Kustomization.
type ownKustomizationRead struct {
	// loc is the organization's content path, or the public path of its
	// public namespace (organizationContent): what that Kustomization builds.
	// It is the Kustomization's own target where the ServiceAccount resolved
	// it, its GitRepository included.
	loc commitLocation
	// confirmed: agent-manager's ServiceAccount read the Kustomization, and
	// its inventory lists the object.
	confirmed bool
}

// ownKustomization is the organization fallback for err, the resolver's
// answer for obj read as the caller. It holds (ok) where the API server
// refused the caller's read of the Kustomization that obj's labels name, and
// that Kustomization is the organization's own: agent-platform-operator keeps
// it in its Flux namespace, named after the organization namespace, the site,
// and obj's labels must name it there where that namespace is configured
// (OwnKustomization.names, Config.OrganizationsFluxNamespace). Labels that
// name it in another namespace are the caller's refused read, and the
// ServiceAccount reads nothing for them.
// An organization's members may not read it. agent-manager's own
// ServiceAccount (Config.KustomizationReader, once in the request as
// site.kustomizationReader) then reads it, after the
// caller's refused read (readFirst's two readers, in the other order: the
// caller's read is the resolver's own), and holds the labels to its
// inventory as the resolver holds them for a caller who reads it. Its error is then the resolver's: an
// inventory that does not list obj is the not-applied answer, labels it
// cannot confirm (the Kustomization is gone or has recorded no inventory yet)
// are target.ErrUnconfirmed, and a read that fails otherwise is returned as
// it is. Where the ServiceAccount may not read it either, or none is
// configured, loc stays the answer, unconfirmed, as before. The resolver
// reads the Kustomization's GitRepository only once the inventory listed obj,
// and loc needs none of it: a refused read of the GitRepository (the
// ServiceAccount holds no right on it), or a GitRepository that gives no
// commit target, still lists obj. Where the ServiceAccount resolves the
// Kustomization's target, GitRepository included, loc is that target, as for
// a caller who reads it. A Kustomization that builds from a source that is no
// GitRepository is the resolver's flux.ErrNotGit: Flux applies obj from
// that source. Where the fallback does not hold, the error is the one of
// reading the organization namespace, if any.
func (s *Service) ownKustomization(ctx context.Context, st *site, obj *unstructured.Unstructured, err error) (ownKustomizationRead, bool, error) {
	var own ownKustomizationRead
	if !refusedRead(err, flux.KustomizationGVR) || !(OwnKustomization{Name: st.fluxNS, Namespace: s.cfg.OrganizationsFluxNamespace}).names(obj) {
		return own, false, nil
	}
	loc, ok, orgErr := s.organizationContent(ctx, st)
	if orgErr != nil || !ok {
		return own, false, orgErr
	}
	own.loc = loc
	if st.kustomizationReader == nil {
		return own, true, nil
	}
	read, readErr := classifyFlux(flux.NewResolver(st.kustomizationReader).ForObject(ctx, obj))
	switch {
	case read.Unread:
		return own, true, nil
	case read.Resolved:
		own.loc, own.confirmed = targetLocation(read.Target), true
		return own, true, nil
	case read.Listed && readErr == nil:
		own.confirmed = true
		return own, true, nil
	}
	return own, true, readErr
}

// withKustomization is loc, the target of an existing release, with what a
// write or a delete of the release compares its file with (decodeRelease): the
// spec.targetNamespace and the inventory of the Kustomization that applies
// the target, read as the caller. Only a target that the resolver found has
// a Kustomization: a target the caller names, and an organization's content
// path found when the caller may not read the organization's Kustomization,
// stay as they are, and so does a target whose Kustomization the caller may
// not read. commitLocation keeps only the Kustomization's name, so this
// reads it again, from the request's first read (fluxReads) and with no
// second GET. Another failed read is targetError's.
func (s *Service) withKustomization(ctx context.Context, st *site, loc commitLocation) (commitLocation, error) {
	namespace, name, ok := strings.Cut(loc.kustomization, "/")
	if !ok {
		return loc, nil
	}
	ks, err := st.flux.Resource(flux.KustomizationGVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	switch {
	case apierrors.IsForbidden(err):
		return loc, nil
	case err != nil:
		return loc, targetError(fmt.Errorf("get Kustomization %s: %w", loc.kustomization, err), anyTarget)
	}
	loc.targetNamespace, _, _ = unstructured.NestedString(ks.Object, "spec", "targetNamespace")
	loc.transforms = loc.transforms || kustomizationTransforms(ks)
	loc.images = loc.images || kustomizationImages(ks)
	entries, _, _ := unstructured.NestedSlice(ks.Object, "status", "inventory", "entries")
	for _, e := range entries {
		entry, _ := e.(map[string]any)
		if id, _ := entry["id"].(string); id != "" {
			loc.applied = append(loc.applied, id)
		}
	}
	return loc, nil
}

// refusedRead reports whether err is the API server refusing a read of a gvr
// object: a Flux Kustomization, not the Namespace or the Kustomization's
// GitRepository, for flux.KustomizationGVR.
func refusedRead(err error, gvr schema.GroupVersionResource) bool {
	var status apierrors.APIStatus
	if !apierrors.IsForbidden(err) || !errors.As(err, &status) {
		return false
	}
	details := status.Status().Details
	return details != nil && details.Group == gvr.Group && details.Kind == gvr.Resource
}

// noTargetError is an answer in which agent-manager finds no commit target of
// its own, so that a target the caller names takes its place (commitTarget):
// labels that the Kustomization cannot confirm, a Kustomization that moves the
// namespace's objects elsewhere, a release that no Kustomization lists, and a
// namespace whose agents no Kustomization owns. The answer is the wrapped
// error's.
type noTargetError struct{ error }

func (e noTargetError) Unwrap() error { return e.error }

// foundNone reports whether err is an answer in which agent-manager finds no
// commit target of its own: the resolver's not-applied answer (no labels, or
// labels that the Kustomization they name does not list), or a
// noTargetError.
func foundNone(err error) bool {
	var none noTargetError
	return notApplied(err) || errors.As(err, &none)
}

// targetError answers an error of the resolver that gives no target. Labels
// that no Kustomization lists (notApplied) stay as they are, for the caller to
// tell apart. Labels it cannot confirm, and a Kustomization that moves the
// namespace's objects elsewhere, are conflicts that name the way out, the
// target to name among them, or why none that the caller names is taken, or
// why agent-manager cannot tell (way, read only for them: nameTarget or
// anyTarget), and leave a target
// that the caller names in their place (noTargetError). A read
// the API server refused, did not authenticate or did not find is
// ErrForbidden, ErrUnauthenticated or ErrNotFound, as wrapKube answers; the
// resolver's message names the read. A Kustomization whose source gives no
// commit target (sourceErrors) is invalid: it lists the object, so a target
// that the caller names does not take its place. Any other failure, such as a
// read that timed out, is the backend's.
func targetError(err error, way func() targetWay) error {
	switch {
	case notApplied(err):
		return err
	case errors.Is(err, target.ErrUnconfirmed):
		return noTargetError{conflictf("%v: %s", err, way().or("call again once Flux applied the Kustomization"))}
	case errors.Is(err, target.ErrTargetNamespace):
		return noTargetError{conflictf("%v: %s", err, way().or("use mode apply"))}
	case apierrors.IsForbidden(err):
		return fmt.Errorf("%w: %w", ErrForbidden, err)
	case apierrors.IsUnauthorized(err):
		return fmt.Errorf("%w: %w", ErrUnauthenticated, err)
	case apierrors.IsNotFound(err):
		return fmt.Errorf("%w: %w", ErrNotFound, err)
	case noCommitSource(err):
		return invalidf("no commit target: %v", err)
	default:
		return fmt.Errorf("find the commit target: %w", err)
	}
}

// sourceErrors are provenance's answers for a Kustomization whose source gives
// no commit target: its GitRepository is gone, it is not a GitRepository, it
// follows no branch, it is not on GitHub, or the path leaves the repository.
var sourceErrors = []error{flux.ErrNotFound, flux.ErrNotGit, provenance.ErrNoBranch, provenance.ErrNotGitHub, provenance.ErrInvalidPath, flux.ErrUnknownObject}

// noCommitSource reports whether err is one of sourceErrors.
func noCommitSource(err error) bool {
	return slices.ContainsFunc(sourceErrors, func(sentinel error) bool { return errors.Is(err, sentinel) })
}

// fluxOwner is what agent-manager finds about the Flux Kustomization that a
// release's labels name (fluxOwnerOf): mode apply's rule (gitOpsRefusal) and
// the ownership that the views report (ownership).
type fluxOwner struct {
	// err is the resolver's answer for the release, read as the caller, or
	// agent-manager's ServiceAccount's in the organization fallback
	// (ownKustomization). nil: a Kustomization lists the release, and loc is
	// its target.
	err error
	loc commitLocation
	// reader is the client that read the Kustomization.
	reader dynamic.Interface
}

// fluxOwnerOf finds the Kustomization that applies hr: gitops-commit's
// flux.Resolver read as the caller, then, where the caller may not read the
// organization's own Kustomization, agent-manager's ServiceAccount
// (ownKustomization), so that the rule is the same as for a caller who reads
// it.
func (s *Service) fluxOwnerOf(ctx context.Context, st *site, hr *unstructured.Unstructured) fluxOwner {
	t, err := fluxResolver(st).ForObject(ctx, hr)
	owner := fluxOwner{err: err, loc: commitLocation{Location: t.Location}, reader: st.flux}
	own, ok, ownErr := s.ownKustomization(ctx, st, hr, err)
	switch {
	case ownErr != nil:
		owner.err = ownErr
		if ok {
			owner.reader = st.kustomizationReader
		}
	case ok && own.confirmed:
		owner.err, owner.loc = nil, own.loc
	}
	return owner
}

// live reports whether Flux does not apply the release: it has no labels, or
// labels that its Kustomization does not list (forged, or left out of the
// inventory) or that name a Kustomization of another cluster. Mode apply
// writes it.
func (o fluxOwner) live() bool { return notApplied(o.err) }

// listed reports whether the Kustomization lists the release in its
// inventory: the resolver found the target, or failed only after the
// inventory listed the release, on a source that gives no commit target
// (sourceErrors) or on a read of its GitRepository that failed, refused or
// not (sourceReadError).
func (o fluxOwner) listed() bool {
	var source sourceReadError
	return o.err == nil || noCommitSource(o.err) || errors.As(o.err, &source)
}

// gitOpsRefusal is apply mode's answer for a release that Flux may apply from
// git, nil for one it does not. The release is applied when its Flux labels
// name a Kustomization that lists it in its inventory (fluxOwnerOf): the
// answer names mode commit and the target. A live release (fluxOwner.live) is
// written live. Labels that cannot be confirmed still refuse: the
// Kustomization is gone or has recorded no inventory yet, the caller may not
// read it, or the read failed. Flux may apply the release then, and would undo
// a live write: the answer names mode commit, and the target to name where it
// finds none. In a namespace of an organization whose path agent-manager does
// not know, where mode commit takes no target that the caller names, it says
// why (nameTarget), and, only for labels that the resolver cannot confirm
// (target.ErrUnconfirmed), to call again once Flux applied the Kustomization:
// a read that the API server refused, or a source that gives no commit
// target, stays as it is however often Flux applies it. Where agent-manager
// could not read whether the namespace belongs to an organization, it asks
// for no target either, and says to call again later (unreadNamespace). A
// release that its Kustomization applies from a source that is no
// GitRepository is refused naming that source (nonGitSource).
func (s *Service) gitOpsRefusal(ctx context.Context, st *site, hr *unstructured.Unstructured) error {
	owner := s.fluxOwnerOf(ctx, st, hr)
	release, ks := hr.GetNamespace()+"/"+hr.GetName(), hr.GetLabels()[KustomizationNameLabel]
	if owner.live() {
		return nil
	}
	if owner.err == nil {
		return gitOpsOwnedf("HelmRelease %s is applied from git by Flux Kustomization %q: a live write would be undone on the next reconciliation. Use mode commit to change it with a pull request in %s", release, ks, owner.loc.describe())
	}
	if source, ok := nonGitSource(ctx, owner.reader, hr, owner.err); ok {
		return gitOpsOwnedf("%s: a live write would be undone on the next reconciliation. Change it in that source", source)
	}
	unconfirmed := fmt.Sprintf("HelmRelease %s carries the labels of Flux Kustomization %q, which agent-manager cannot confirm or follow to a commit target (%v): Flux may apply it and undo a live write", release, ks, owner.err)
	way := s.nameTarget(ctx, st)
	switch {
	case way.none == "":
		return gitOpsOwnedf("%s. Use mode commit, and %s where it finds none", unconfirmed, way.name)
	case errors.Is(owner.err, target.ErrUnconfirmed):
		return gitOpsOwnedf("%s, and %s", unconfirmed, way.or("call again once Flux applied the Kustomization"))
	}
	return gitOpsOwnedf("%s, and %s", unconfirmed, way.none)
}

// releaseOwnership is who applies an agent's release, as the views report it
// (Agent.Managed, HelmReleaseRef.GitOpsOwned and
// HelmReleaseStatus.GitOpsOwned): as the writes decide it (fluxOwnerOf).
type releaseOwnership struct {
	// gitOps: a Flux Kustomization lists the release in its inventory. Mode
	// apply refuses it, mode commit changes it.
	gitOps bool
	// unconfirmed says why agent-manager can confirm neither: the release's
	// labels name a Kustomization that is gone, that has recorded no
	// inventory yet, or that no reader may read, or the read failed. Flux may
	// apply the release, so mode apply refuses it.
	unconfirmed string
}

// ownership is who applies hr, a release of the site, as the writes decide it
// (fluxOwnerOf): a release that a Kustomization lists is GitOps-owned; a
// release that mode apply writes (fluxOwner.live) is not; any other is
// unconfirmed, never reported as either. Its reads are the request's
// (fluxReads): one read of each Kustomization serves every agent of the
// answer. A release without labels costs no read.
func (s *Service) ownership(ctx context.Context, st *site, hr *unstructured.Unstructured) releaseOwnership {
	if hr == nil {
		return releaseOwnership{}
	}
	owner := s.fluxOwnerOf(ctx, st, hr)
	switch {
	case owner.live():
		return releaseOwnership{}
	case owner.listed():
		return releaseOwnership{gitOps: true}
	}
	labels := hr.GetLabels()
	return releaseOwnership{unconfirmed: fmt.Sprintf("agent-manager cannot confirm that the Flux Kustomization %s/%s, which the release's labels name, applies it (%v): Flux may apply it, so mode apply refuses it", labels[KustomizationNamespaceLabel], labels[KustomizationNameLabel], owner.err)}
}
