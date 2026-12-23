package agents

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"path"
	"slices"
	"strings"

	"github.com/giantswarm/gitops-commit/target"
	"github.com/giantswarm/gitops-commit/target/flux"

	"github.com/giantswarm/gitops-commit/forge"
	"github.com/giantswarm/gitops-commit/layout"
	"github.com/giantswarm/gitops-commit/provenance"
	goyaml "go.yaml.in/yaml/v4"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/yaml"
)

// namespaceGVR is the Namespace, which commit mode reads to find the target
// of a new agent when no agent object of the namespace names one.
var namespaceGVR = schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}

// KustomizationNamespaceLabel is the namespace of the Kustomization named by
// KustomizationNameLabel.
const KustomizationNamespaceLabel = flux.LabelNamespace

// CommitDirectory is the directory agent-manager writes an agent's files to,
// under the directory the owning Kustomization builds from (gitops-commit's
// layout, the one cluster-manager and model-manager write theirs to).
const CommitDirectory = "agent-manager"

// KeepFile keeps a path that a Flux Kustomization builds, and that has no
// kustomization.yaml in git, when a write in mode commit removes its last
// file: Flux generates the path's kustomization, git keeps no empty
// directory, and the Kustomization would fail on a path that does not exist
// and prune nothing. Flux's generator lists YAML files only, so the marker
// changes nothing of what it builds. The organization tools write it in an
// organization's content path, the agent tools above agent-manager's
// directory of any target.
const KeepFile = ".gitkeep"

// KeepContent is KeepFile's content: why it is there.
const KeepContent = "# Keeps this path in git when it has no other file: Flux generates its kustomization and prunes what left it.\n"

// GitHubRemote is what commit mode needs of GitHub: the pull request seams,
// the reads of the base (at a branch, or at one commit its head resolves to)
// and the files a merged pull request changed, acting as the person.
type GitHubRemote interface {
	forge.Remote
	forge.Reader
	forge.Lister
	forge.HeadReader
	forge.MergedFilesLister
	forge.PrefixFinder
}

// RemoteFor builds the GitHub remote from the person's App user token.
type RemoteFor func(token string) (GitHubRemote, error)

// CommitAvailable reports whether this server offers commit mode.
func (s *Service) CommitAvailable() bool { return s.cfg.GitHub != nil }

// CommitResult is the pull request a write in commit mode opened — or, dry
// run, would open — in the repository that owns the agent. The shape is
// cluster-manager's and model-manager's.
type CommitResult struct {
	// Repository is owner/name, Base the branch the change goes to.
	Repository string `json:"repository"`
	Base       string `json:"base"`
	// BaseRevision is the commit of Base whose release file the write
	// started from (an update), else the commit it was planned on.
	BaseRevision string `json:"baseRevision,omitempty"`
	// Directory is where the files go: CommitDirectory under the
	// Kustomization's path (or the path the caller named).
	Directory string `json:"directory"`
	// Kustomization is the Flux Kustomization (namespace/name) that lands
	// the files after the merge, and Prune its spec.prune. Empty for a target
	// the caller named, and for an organization's content path.
	Kustomization string `json:"kustomization,omitempty"`
	Prune         bool   `json:"prune"`
	// Branch is the pull request's head branch.
	Branch string       `json:"branch"`
	Files  []CommitFile `json:"files"`
	// PullRequest is the URL of the pull request opened as the caller, empty
	// on a dry run and when nothing changes.
	PullRequest string `json:"pullRequest,omitempty"`
	Number      int    `json:"number,omitempty"`
	// OpenPullRequest, on a dry run that changes files, is the URL of the
	// object's open pull request the write would add its commit to.
	OpenPullRequest string `json:"openPullRequest,omitempty"`
	// Author is the GitHub login the pull request is opened as.
	Author string `json:"author,omitempty"`
	// LiveSteps are what the merge alone does not do on the installation.
	LiveSteps []string `json:"liveSteps,omitempty"`
}

// CommitFile is one file of the commit; Content is shown on a dry run.
type CommitFile struct {
	Path    string `json:"path"`
	Action  string `json:"action"`
	Content string `json:"content,omitempty"`
}

// commitLocation is where an agent's files go in git and how Flux lands them.
type commitLocation struct {
	provenance.Location
	kustomization string
	prune         bool
	// liveChartSource marks an organization's content path: the
	// organization's Kustomization applies no chart source (its
	// ServiceAccount has no right on OCIRepositories), and
	// agent-platform-operator keeps the namespace's chart source live.
	liveChartSource bool
	// targetNamespace and applied are what a write of an existing release
	// read of the Kustomization that applies the target (withKustomization):
	// its spec.targetNamespace, empty when it sets none, and the ids of its
	// inventory (namespace_name_group_kind). Both are empty where the caller
	// read no Kustomization. The write compares the release's file with them
	// (decodeRelease).
	targetNamespace string
	applied         []string
	// substitutesFrom: the Kustomization of the target sets
	// spec.postBuild.substituteFrom (substitutesFrom), as the resolver read it
	// where it found the target (targetLocation). A write that adds or
	// rewrites an agent's file here is refused (substitution).
	substitutesFrom bool
	// transforms: the Kustomization of the target, where the caller read it
	// (withKustomization), sets spec.patches or spec.components, which can
	// change an agent's release after its file (untransformedRelease).
	transforms bool
	images     bool
}

func (l commitLocation) directory() layout.Directory {
	return layout.Directory{Location: l.Location, Name: CommitDirectory}
}

// fromFlux reports whether l is the target of a Kustomization that the
// resolver found (targetLocation), which names its Kustomization; not an
// organization's content path or public path (contentLocation), which stands
// in place of a Kustomization's target, also in the organization fallback
// (ownKustomization), and not a target that the caller named.
func (l commitLocation) fromFlux() bool { return l.kustomization != "" }

// describe names the target in a refusal.
func (l commitLocation) describe() string {
	return fmt.Sprintf("%s, directory %s on %s", l.Repository, l.directory().Path(), l.Branch)
}

// checkMode validates the write options against what this server offers.
func (s *Service) checkMode(w WriteOptions) (string, error) {
	switch w.Mode {
	case "", ModeApply:
		if w.Repository != "" || w.Branch != "" || w.Path != "" {
			return "", invalidf("repository, branch and path name a commit target: pass them with mode commit")
		}
		return ModeApply, nil
	case ModeCommit:
		if !s.CommitAvailable() {
			return "", fmt.Errorf("%w: mode commit is not configured on this installation (get_info capabilities.commit is false): use mode apply", ErrUnsupported)
		}
		if w.Repository == "" && (w.Branch != "" || w.Path != "") {
			return "", invalidf("branch and path need repository (owner/name)")
		}
		return ModeCommit, nil
	default:
		return "", invalidf("mode %q: want %s or %s", w.Mode, ModeApply, ModeCommit)
	}
}

// explicitLocation is the target the caller named.
func explicitLocation(w WriteOptions) (commitLocation, error) {
	loc, err := provenance.Explicit(w.Repository, w.Branch, w.Path)
	if err != nil {
		return commitLocation{}, invalidf("commit target: %v", err)
	}
	return commitLocation{Location: loc}, nil
}

// commitTarget is the target of a write in mode commit: the one find answers,
// agent-manager's own (a Flux Kustomization's target, or an organization's
// content path or public path). A target that the caller names in w takes
// its place only where find answers that agent-manager finds none
// (foundNone); named is then true. Where it finds one, the caller's target
// must be that same directory of that repository and branch, and the answer
// is the found target, with what it carries (its Kustomization, its prune);
// another is refused with a conflict that names the found target
// (namedConflict), so a caller never moves the files of what a Kustomization
// applies to another target. A read that failed is an error whether the
// caller names a target or not. The caller's target is checked before
// anything is read. In an organization's namespaces a named target that is
// taken must still be the organization's path (requireOrganizationPath, which
// siteCommit runs).
func commitTarget(w WriteOptions, find func() (commitLocation, error)) (commitLocation, bool, error) {
	if w.Repository == "" {
		loc, err := find()
		return loc, false, err
	}
	own, err := explicitLocation(w)
	if err != nil {
		return commitLocation{}, false, err
	}
	found, err := find()
	switch {
	case foundNone(err):
		return own, true, nil
	case err != nil:
		return commitLocation{}, false, err
	case !samePath(found.Location, own.Location):
		return commitLocation{}, false, namedConflict(found, own)
	}
	return found, false, nil
}

// namedConflict refuses named, the target the caller names, where
// agent-manager finds found, another one (commitTarget). It names the found
// target as repository, branch and path, the arguments that name it.
func namedConflict(found, named commitLocation) error {
	by := ""
	if found.kustomization != "" {
		by = fmt.Sprintf(", which the Flux Kustomization %s applies", found.kustomization)
	}
	return conflictf("agent-manager finds the commit target of this write itself: repository %s, branch %s, path %q%s. It takes a target that you name only where it finds none, and yours (repository %s, branch %s, path %q) is another: leave repository, branch and path out, or name that target; nothing was written", found.Repository.String(), found.Branch, found.Directory, by, named.Repository.String(), named.Branch, named.Directory)
}

// ownerLocation is where obj, an object of the site, lives in git: the target
// of the Flux Kustomization its labels name when that Kustomization lists obj
// in its inventory (gitops-commit's flux.Resolver, read as the caller), with
// the organization's fallback of resolvedLocation. Labels it does not list
// give notApplied.
func (s *Service) ownerLocation(ctx context.Context, st *site, obj *unstructured.Unstructured) (commitLocation, error) {
	t, err := fluxResolver(st).ForObject(ctx, obj)
	return s.resolvedLocation(ctx, st, obj, t, err)
}

// namespaceLocation is where a new agent of the site goes (commitTarget,
// which takes the caller's target only where none is found): the repository
// that owns the namespace's agents — the shared chart source, then any agent
// release applied from git, each followed by ownerLocation — else the
// Namespace's (namespaceTarget). An object whose Kustomization does not list
// it names no target. Neither does one that its Kustomization applies from a
// source that gives no commit target (sourceRefusalError): the new agent is
// not that object, so the search goes on (namespaceOwner), and where nothing
// else gives a target the caller's target is taken, and without one the
// answer refuses, naming that source. A target whose Kustomization
// substitutes from ConfigMaps or Secrets is refused, with way as the way out
// besides removing that field (substitution), also where the caller names
// it: commitTarget answers the found target then.
func (s *Service) namespaceLocation(ctx context.Context, st *site, w WriteOptions, way string) (commitLocation, bool, error) {
	loc, named, err := commitTarget(w, func() (commitLocation, error) {
		loc, err := s.namespaceOwner(ctx, st)
		var source sourceRefusalError
		if errors.As(err, &source) {
			return loc, noTargetError{err}
		}
		return loc, err
	})
	if err == nil {
		err = substitution(loc, way)
	}
	if err != nil {
		return commitLocation{}, false, err
	}
	return loc, named, nil
}

// namespaceOwner is the target that agent-manager finds for a new agent of
// the site (namespaceLocation). A candidate that its Kustomization applies
// from a source that gives no commit target (sourceRefusalError) does not end
// the search: the first such refusal is kept, the other candidates and the
// Namespace are read, and the refusal is the answer only where none of them
// gives a target that a Kustomization's resolver found (fromFlux). The
// organization's content path or public path is not such a target, whether
// namespaceTarget answers it where no Kustomization lists the Namespace or
// the organization fallback answers it for a later candidate or the
// Namespace: the organization's own Kustomization may be the one that
// applies the candidate from that source, or follow no branch, and the new
// agent's file would not be applied there either. A read that fails is an
// error, as before.
func (s *Service) namespaceOwner(ctx context.Context, st *site) (commitLocation, error) {
	var candidates []*unstructured.Unstructured
	if src, err := s.getObject(ctx, st.flux, s.ociRepositoryGVR(), st.fluxNS, s.cfg.Compose.ChartName, "ocirepository"); err != nil {
		return commitLocation{}, err
	} else if src != nil {
		candidates = append(candidates, src)
	}
	hrs, err := s.agentHelmReleases(ctx, st)
	if err != nil {
		return commitLocation{}, err
	}
	for _, name := range sortedKeys(hrs) {
		candidates = append(candidates, hrs[name])
	}
	var refusal error
	for _, obj := range candidates {
		loc, err := s.ownerLocation(ctx, st, obj)
		var source sourceRefusalError
		switch {
		case notApplied(err):
			continue
		case errors.As(err, &source):
			if refusal == nil {
				refusal = err
			}
			continue
		case refusal != nil && err == nil && !loc.fromFlux():
			continue
		}
		return loc, err
	}
	loc, err := s.namespaceTarget(ctx, st)
	if refusal != nil && (foundNone(err) || (err == nil && !loc.fromFlux())) {
		return commitLocation{}, refusal
	}
	return loc, err
}

// namespaceTarget is where a new agent of the site goes when no agent object
// of the namespace names a target: the directory of the Kustomization that
// lists the Namespace in its inventory (gitops-commit's ForNamespace), else,
// in an organization namespace, the organization's content path, and in its
// public namespace the public path.
//
// The Namespace is read as the caller. It is cluster-scoped, and an
// organization's members may not get it. In an organization namespace a
// forbidden read then follows the Flux labels that agent-manager's own
// ServiceAccount reads on it (OrganizationNamespace), so the content path never
// takes the place of the target those labels name; the Kustomization and its
// source are still read as the caller (the organization's own Kustomization
// by agent-manager's ServiceAccount where the caller may not,
// ownKustomization), and its inventory must list the Namespace. A read that
// fails there for another reason is an error.
//
// Elsewhere a refused read (Forbidden), or one that finds no Namespace,
// leaves the Namespace out: where no other object of the namespace names a
// target, the answer is the no-target refusal, and a target that the caller
// names takes its place. This is a trade-off (giantswarm/agent-manager#543):
// a refused read as an error would refuse every caller who may not read
// Namespaces, a common and healthy case, a target named in a namespace that
// no Kustomization owns; in exchange such a caller may name a target where a
// Kustomization that lists the Namespace would give another one. A read that
// fails for any other reason, such as a timeout, is an error: it is no proof
// that no Kustomization lists the Namespace. In a namespace of an
// organization whose path agent-manager does not know, the no-target refusal
// asks for no target, which requireOrganizationPath would refuse there, and
// says why; where agent-manager could not read whether the namespace belongs
// to an organization, it asks for none either, and says to call again later
// (nameTarget).
func (s *Service) namespaceTarget(ctx context.Context, st *site) (commitLocation, error) {
	nsObj, readErr := st.flux.Resource(namespaceGVR).Get(ctx, st.fluxNS, metav1.GetOptions{})
	if readErr == nil {
		t, resolveErr := fluxResolver(st).ForNamespace(ctx, st.fluxNS)
		if loc, err := s.resolvedLocation(ctx, st, nsObj, t, resolveErr); !notApplied(err) {
			return loc, err
		}
	}
	org, ok, err := s.organizationNamespace(ctx, st)
	if err != nil {
		return commitLocation{}, err
	}
	if !ok {
		if readErr != nil && !apierrors.IsForbidden(readErr) && !apierrors.IsNotFound(readErr) {
			return commitLocation{}, wrapKube(readErr, "get Namespace "+st.fluxNS)
		}
		return commitLocation{}, noTargetError{invalidf("no Flux Kustomization owns the agents of namespace %s (none lists its agent chart source, an agent release or the Namespace in its inventory): %s", st.fluxNS, s.nameTarget(ctx, st).or("use mode apply"))}
	}
	switch {
	case readErr == nil, apierrors.IsNotFound(readErr):
	case apierrors.IsForbidden(readErr):
		labelled := &unstructured.Unstructured{}
		labelled.SetAPIVersion("v1")
		labelled.SetKind("Namespace")
		labelled.SetName(st.fluxNS)
		labelled.SetLabels(org.NamespaceLabels)
		if loc, err := s.ownerLocation(ctx, st, labelled); !notApplied(err) {
			return loc, err
		}
	default:
		return commitLocation{}, wrapKube(readErr, "get Namespace "+st.fluxNS)
	}
	if loc, found, err := s.organizationTarget(ctx, st, org); found || err != nil {
		return loc, err
	}
	return contentLocation(org), nil
}

// organizationTarget is where a new agent of the organization namespace of st
// goes: the directory of the organization's own Kustomization, the one of
// Config.OrganizationsFluxNamespace that applies into the namespace
// (spec.targetNamespace), read with agent-manager's ServiceAccount, so that
// members need no right on Kustomizations. found is false where there is no
// such reader or namespace, where the Namespace is not found, or where no
// such Kustomization is (the content path then stays the answer). It is the organization's content path: the
// organization's Kustomization applies no chart source (liveChartSource), and
// a directory other than Config.OrganizationContent's is a conflict between
// the two configurations, never a second target. Several such Kustomizations
// are a conflict too.
func (s *Service) organizationTarget(ctx context.Context, st *site, org OrganizationNamespace) (commitLocation, bool, error) {
	if st.kustomizationReader == nil || s.cfg.OrganizationsFluxNamespace == "" {
		return commitLocation{}, false, nil
	}
	t, err := flux.NewResolver(st.kustomizationReader, flux.WithKustomizationNamespaces(s.cfg.OrganizationsFluxNamespace)).ForNamespace(ctx, st.fluxNS)
	switch {
	case notApplied(err), apierrors.IsNotFound(err):
		return commitLocation{}, false, nil
	case errors.Is(err, target.ErrAmbiguous):
		return commitLocation{}, true, noTargetError{conflictf("%v: mode commit has no single directory for namespace %s: use mode apply", err, st.fluxNS)}
	case err != nil:
		return commitLocation{}, true, targetError(err, func() targetWay { return s.nameTarget(ctx, st) })
	}
	loc := targetLocation(t)
	if !samePath(loc.Location, org.Content) {
		return commitLocation{}, true, conflictf("Kustomization %s applies %s@%s:%s into namespace %s, not the organization's content path %s@%s:%s: align agent-manager's tenants.commit with agent-platform-operator's commitMode", loc.kustomization, loc.Repository, loc.Branch, loc.Directory, st.fluxNS, org.Content.Repository, org.Content.Branch, org.Content.Directory)
	}
	loc.liveChartSource = true
	return loc, true, nil
}

// OrganizationNamespace is an organization namespace as agent-manager's own
// ServiceAccount reads it (Config.OrganizationContent).
type OrganizationNamespace struct {
	// Content is where the organization tools commit the namespace's
	// contents: the organizations repository, its branch and the
	// organization's content path, or for its public namespace the public
	// path, <content path>/public.
	Content provenance.Location
	// Public: the namespace is the organization's public namespace, and
	// Content its public path.
	Public bool
	// NamespaceLabels are the Flux Kustomization labels of the Namespace
	// (KustomizationNameLabel and KustomizationNamespaceLabel), nil when it
	// carries none. Commit mode follows them when the caller may not read the
	// Namespace; it reads no other label of it this way.
	NamespaceLabels map[string]string
	// Unnamed is set on an answer that names no Content (ok false, and
	// organizationPath's pathless answer) where the namespace does not name
	// its organization: its organization label (apov1alpha1.OrganizationLabel)
	// is empty, on an installation with the organizations commit mode. Unset,
	// such an answer means that the installation has no organizations commit
	// mode, or that the namespace is no organization's (noOrganizationPath).
	Unnamed bool
}

// pathless reports whether o names no Content: organizationPath's answer for
// an organization namespace without the organizations commit mode, or one
// that does not name its organization (Unnamed).
func (o OrganizationNamespace) pathless() bool { return o.Content == (provenance.Location{}) }

// pathName names Content in an answer: the content path, or the public path.
func (o OrganizationNamespace) pathName() string {
	if o.Public {
		return "public path"
	}
	return "content path"
}

// organizationNamespace is the organization namespace the site is, as
// agent-manager's ServiceAccount reads it, once in the request: the
// organization fallback (ownKustomization) asks it for every agent of an
// answer. None on a workload cluster: the site's namespace there holds the
// organization's clusters, not its contents.
func (s *Service) organizationNamespace(ctx context.Context, st *site) (OrganizationNamespace, bool, error) {
	if st.loc.IsSet() || s.cfg.OrganizationContent == nil {
		return OrganizationNamespace{}, false, nil
	}
	st.organizationOnce.Do(func() {
		st.organization.ns, st.organization.ok, st.organization.err = s.cfg.OrganizationContent(ctx, st.fluxNS)
	})
	return st.organization.ns, st.organization.ok, st.organization.err
}

// organizationContent is the content path of the organization whose
// namespace the site is, or the public path of its public namespace, where
// the organization tools commit the namespace's contents: the target of its
// first agent, which no Flux object of the namespace names yet. The
// Kustomization named after the namespace applies that path into it, and
// the agent's directory beside its other files.
func (s *Service) organizationContent(ctx context.Context, st *site) (commitLocation, bool, error) {
	org, ok, err := s.organizationNamespace(ctx, st)
	if err != nil || !ok {
		return commitLocation{}, false, err
	}
	return contentLocation(org), true, nil
}

// contentLocation is the commit target of org's content path, or its public
// path: agent-platform-operator keeps the agent chart source live in both
// namespaces, and neither Kustomization applies one.
func contentLocation(org OrganizationNamespace) commitLocation {
	return commitLocation{Location: org.Content, liveChartSource: true}
}

// releaseLocation is where an existing agent's release of the site lives in
// git (ownerLocation), and named: the caller's target takes its place, where
// none is found (commitTarget). A release that no Kustomization lists,
// whatever its labels say, is refused without one: it is written live.
func (s *Service) releaseLocation(ctx context.Context, st *site, hr *unstructured.Unstructured, w WriteOptions) (commitLocation, bool, error) {
	return commitTarget(w, func() (commitLocation, error) {
		loc, err := s.ownerLocation(ctx, st, hr)
		if notApplied(err) {
			return loc, noTargetError{conflictf("HelmRelease %s/%s is not applied from git (%v): use mode apply", hr.GetNamespace(), hr.GetName(), err)}
		}
		return loc, err
	})
}

// releaseCommit is the commit of a write in mode commit of hr, an existing
// release of the site: its target (releaseLocation, with the rules of
// siteCommit), with what withKustomization reads of its Kustomization, which
// the check of hr's file needs (decodeRelease). The writes that start from
// hr's file (releaseInGit), the move that takes it from its source
// (planMoveCommit) and the delete that removes it (deleteCommit) find their
// target this one way (releaseTarget).
func (s *Service) releaseCommit(ctx context.Context, st *site, hr *unstructured.Unstructured, w WriteOptions) (*agentCommit, error) {
	loc, org, named, err := s.releaseTarget(ctx, st, hr, w, removeFile)
	if err != nil {
		return nil, err
	}
	return s.siteCommit(ctx, st, loc, org, named)
}

// fileChange is what a write in mode commit does to the file of an existing
// release in git.
type fileChange bool

const (
	// rewriteFile: update_agent, update_agent_access and set_agent_approval
	// write the file anew.
	rewriteFile fileChange = true
	// removeFile: delete_agent, and move_agent at its source, remove it.
	removeFile fileChange = false
)

// releaseTarget is the part of releaseCommit that reads the clusters alone,
// before siteCommit reaches GitHub: the organization's path of the site
// (organizationPath), the target of hr (releaseLocation) and what
// withKustomization reads of its Kustomization. change is what the write
// does to hr's file there. A write that rewrites it is refused where the
// Kustomization of its target substitutes from ConfigMaps or Secrets
// (substitution), also where the caller names that target (commitTarget
// answers the found target then). A removal is not: it writes no text of the
// person into git, and a refusal would keep the agent there.
func (s *Service) releaseTarget(ctx context.Context, st *site, hr *unstructured.Unstructured, w WriteOptions, change fileChange) (commitLocation, *OrganizationNamespace, bool, error) {
	org, err := s.organizationPath(ctx, st)
	if err != nil {
		return commitLocation{}, nil, false, err
	}
	loc, named, err := s.releaseLocation(ctx, st, hr, w)
	if err != nil {
		return commitLocation{}, nil, false, err
	}
	if change == rewriteFile {
		if err := substitution(loc, agentWay); err != nil {
			return commitLocation{}, nil, false, err
		}
	}
	if loc, err = s.withKustomization(ctx, st, loc); err != nil {
		return commitLocation{}, nil, false, err
	}
	return loc, org, named, nil
}

// releaseInGit is where a write in mode commit that rewrites the file of hr,
// an existing release of the site, lands (releaseTarget), and what it starts
// from: the commit, the path of hr's file, and spec.values from the
// prospective merge of its open pull request or the base branch. read, when
// given, reads the base instead (releaseRead).
func (s *Service) releaseInGit(ctx context.Context, st *site, hr *unstructured.Unstructured, name string, w WriteOptions, read ...releaseRead) (*agentCommit, string, map[string]any, error) {
	var r releaseRead
	if len(read) > 0 {
		r = read[0]
	}
	loc, org, named, err := s.releaseTarget(ctx, st, hr, w, rewriteFile)
	if err != nil {
		return nil, "", nil, err
	}
	c, err := s.siteCommit(ctx, st, loc, org, named)
	if err != nil {
		return nil, "", nil, err
	}
	switch reader, ok := c.remote.(TestMergeReader); {
	case r.at != "":
		// A preview of the file as one commit of the base held it
		// (Update.FileRevision).
		c.readAt = r.at
	case r.onBase:
		// The write refuses an open pull request of the agent
		// (Update.NewPullRequest): it is planned on the base alone.
	case ok && st.compose.SharedSkillsHere && st.compose.SharedSkillsSecretName != "":
		object := commitBranch("update", st.ns(), name)
		open, err := PullRequestsOf(ctx, c.remote, c.loc.Repository, object)
		if err != nil {
			return nil, "", nil, commitError(c.gh, err)
		}
		if len(open) > 0 {
			if c.merge, err = c.prospectiveMerge(ctx, reader, open[0]); err != nil {
				return nil, "", nil, err
			}
		}
		c.readReleaseRevision = true
	}
	p, values, err := c.releaseFileValues(ctx, hr)
	if err != nil {
		return nil, "", nil, err
	}
	return c, p, values, nil
}

// releaseRead says where releaseInGit reads the release's file instead of
// the prospective merge of the agent's open pull request: at, a commit of
// the base (Update.FileRevision, a preview); onBase, the base's head
// (Update.NewPullRequest, whose write refuses an open pull request, so the
// values a preview reports are the base's, not those of a merge it never
// writes on).
type releaseRead struct {
	at     string
	onBase bool
}

// gitHubFor is the caller's GitHub remote, or the refusal naming the consent
// that gives one.
func (s *Service) gitHubFor(ctx context.Context) (GitHubRemote, *GitHubUserAccessToken, error) {
	if s.cfg.GitHubUser == nil {
		return nil, nil, fmt.Errorf("%w: commit mode needs the GitHub grant exchange (github.tokenExchange), which this server is not configured with", ErrUnsupported)
	}
	gh, err := s.cfg.GitHubUser(ctx)
	if err != nil {
		return nil, nil, err
	}
	if gh == nil || gh.Token == "" {
		return nil, nil, errors.New("the GitHub grant exchange returned no grant")
	}
	remote, err := s.cfg.GitHub(gh.Token)
	if err != nil {
		return nil, nil, commitError(gh, err)
	}
	return remote, gh, nil
}

// readOps are the remote operations that only read: GitHub refusing one with
// 403 is the App's permissions or installation, never the person's push
// access, and no new sign-in or grant changes it.
var readOps = []string{forge.OpStatus, forge.OpHead, forge.OpReadFile, forge.OpListFiles, forge.OpFindPullRequest, forge.OpFindByPrefix, forge.OpMergedFiles}

// GitHubRefusal answers GitHub refusing gh's grant of its provider App
// (gh.App) on an operation of commit mode with what renews it: a 401 asks for
// that grant again, and a 403 names what the App and the person lack, which
// no new grant gives. A 403 on a read names the step and the App's
// permissions.
func GitHubRefusal(gh *GitHubUserAccessToken, auth *forge.AuthError) error {
	switch {
	case auth.Status == http.StatusForbidden && slices.Contains(readOps, auth.Op):
		return fmt.Errorf("%w: GitHub refused the step %q (status %d) for the permissions of the GitHub App %s: the App lacks the permission for this read or is not installed on the repository, which a new sign-in does not change", ErrForbidden, auth.Op, auth.Status, gh.App)
	case auth.Status == http.StatusUnauthorized:
		return &GrantRequiredError{Apps: []string{gh.App}, Reason: fmt.Sprintf("GitHub refused your grant of the GitHub App %s on %s: grant it again in muster (core_auth_login app=%s), then call again", gh.App, auth.Op, gh.App)}
	}
	return fmt.Errorf("%w: GitHub refused %s (status %d) with your grant of the GitHub App %s: the App must be installed on the repository and your account allowed to push to it", ErrForbidden, auth.Op, auth.Status, gh.App)
}

// commitError answers a token GitHub refused with what renews it, a secret
// file the repository cannot encrypt with what it lacks, and an object
// other than a Secret at a secret file's path with how to avoid it.
func commitError(gh *GitHubUserAccessToken, err error) error {
	var auth *forge.AuthError
	if errors.As(err, &auth) {
		return GitHubRefusal(gh, auth)
	}
	var secret *layout.SecretError
	if errors.As(err, &secret) {
		return invalidf("%s: the repository encrypts these paths and %s", strings.Join(secret.Paths, ", "), secret.Reason)
	}
	if errors.Is(err, layout.ErrMultipleKustomizationFiles) {
		return conflictf("%v: Kustomize refuses a directory with more than one kustomization file, so Flux would apply nothing of it. Keep one, then call again; nothing was written", err)
	}
	if errors.Is(err, layout.ErrNotSecret) {
		return invalidf("%v: gitops-commit would encrypt the file once and never update it: pick another name, or narrow the creation rule to the -secret.enc.yaml files", err)
	}
	return fmt.Errorf("commit: %w", err)
}

// agentCommit is one write in commit mode: where it goes and as whom.
type agentCommit struct {
	loc    commitLocation
	remote GitHubRemote
	gh     *GitHubUserAccessToken
	log    *slog.Logger
	// named is the branch that the answers of c's checks name, when c reads
	// one commit of the branch a write commits to (at): loc.Branch is then
	// that commit. Empty for loc.Branch, the base.
	named string
	// rechecks are the file checks that c ran on the base. Each one runs
	// again on the branch that the write commits to, before the commit
	// (commitOn): the base read is the early answer, and the branch decides.
	rechecks []branchCheck
	// newPullRequest refuses a write while a pull request of the object is
	// open, instead of adding to it (Update.NewPullRequest).
	newPullRequest bool
	// release is the release's object in its file on the base
	// (releaseFileValues): a write keeps everything of it but spec.values.
	release *unstructured.Unstructured
	// fileRevision is the commit of the base that release was read at.
	fileRevision string
	// readAt, where set, is the commit of the base to read the release
	// file at instead of the base's head (Update.FileRevision, a preview).
	readAt string
	// A chart source carried through unchanged on the base stays as the
	// prospective merge has it, including when the pull request removed it.
	keptChartSource     string
	readReleaseRevision bool
	merge               *prospectiveAgentMerge
}

type prospectiveAgentMerge struct {
	pr              forge.PullRequest
	base, head, sha string
	planner         *planner
	plan            *layout.Plan
}

// isCommitSHA reports whether ref is a full git commit SHA (40 or 64 hex
// digits) rather than a branch name.
func isCommitSHA(ref string) bool {
	if len(ref) != 40 && len(ref) != 64 {
		return false
	}
	for _, r := range ref {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// branchCheck is a file check of a write in mode commit, run again on b,
// one commit of the branch that the write commits to.
type branchCheck func(ctx context.Context, b branchRead) error

// branchRead is an agentCommit that reads one commit of the branch that a
// write commits to, with what the write commits there.
type branchRead struct {
	*agentCommit
	// base is the base branch, which the write was planned against.
	base string
	// files are the files that the commit writes, by path; nil removes one.
	files map[string][]byte
	// intended is what the write leaves, by path, also where the branch holds it
	// so already: the content of a file that it writes, nil for one that it
	// removes.
	intended map[string][]byte
	// reused: the branch is the head of the object's open pull request,
	// which carries the earlier commits of the same verb on the object.
	// Otherwise the write cut it from the base.
	reused bool
}

// recheck keeps check, a check that c passed on the base, to run again on
// the branch that the write commits to.
func (c *agentCommit) recheck(check branchCheck) { c.rechecks = append(c.rechecks, check) }

// at is c reading the commit sha of the branch that a write commits to,
// whose answers name branch.
func (c *agentCommit) at(sha, branch string) *agentCommit {
	b := *c
	b.loc.Branch, b.named, b.rechecks = sha, branch, nil
	return &b
}

// branchName is the branch that c reads, as an answer names it.
func (c *agentCommit) branchName() string { return cmp.Or(c.named, c.loc.Branch) }

func (s *Service) newCommit(ctx context.Context, loc commitLocation) (*agentCommit, error) {
	remote, gh, err := s.gitHubFor(ctx)
	if err != nil {
		return nil, err
	}
	return &agentCommit{loc: loc, remote: remote, gh: gh, log: s.log}, nil
}

// siteCommit is newCommit for a write of the site to loc, the target found
// for it, or named by the caller where none is found (named). org is the
// organization's path of the site (organizationPath), which the write reads
// before it finds its target, nil outside an organization's namespaces: the
// target must be that path where requireOrganizationPath says so; and a
// write of an organization's public namespace lands in its public path only
// while the content path has a kustomization file, which lists what the
// organization's own Kustomization applies (ContentKustomized).
func (s *Service) siteCommit(ctx context.Context, st *site, loc commitLocation, org *OrganizationNamespace, named bool) (*agentCommit, error) {
	if err := requireOrganizationPath(st, loc, org, named); err != nil {
		return nil, err
	}
	c, err := s.newCommit(ctx, loc)
	if err != nil {
		return nil, err
	}
	if org != nil && org.Public {
		if err := c.requireContentKustomized(ctx); err != nil {
			return nil, err
		}
	}
	return c, nil
}

// requireOrganizationPath refuses loc, the target of a write of the site,
// where the site is a namespace of an organization and loc is another
// directory than the organization's path, org.Content (organizationPath, nil
// outside an organization's namespaces). named: the caller named loc.
//
//   - In the organization's public namespace the public path is the only
//     target, whichever way loc was found, so that public objects never land
//     in the organization's content path.
//   - In the organization namespace a target that agent-manager finds stays,
//     such as the target of a Kustomization that lists the release. A target
//     that the caller names, which commitTarget takes only where
//     agent-manager finds none, must be the content path (the owner's
//     decision of 2026-12-03): so a caller does not open the pull request of
//     an organization's agent in a repository or directory that the
//     organization's own Kustomization does not apply. Without the
//     organizations commit mode, which names the content path, or where the
//     namespace does not name its organization (pathless), no target that the
//     caller names is taken there (giantswarm/agent-manager#555), and the
//     refusal says which of the two holds (noOrganizationsCommit).
func requireOrganizationPath(st *site, loc commitLocation, org *OrganizationNamespace, named bool) error {
	if org == nil || (!org.pathless() && samePath(loc.Location, org.Content)) {
		return nil
	}
	own := org.Content
	if !org.Public {
		switch {
		case !named:
			return nil
		case org.pathless():
			return noOrganizationsCommit(*org, st.fluxNS, namedTargetNeeds(st.fluxNS))
		}
		return invalidf("in the organization namespace %s, mode commit takes a target that you name only where agent-manager finds none, and then only the organization's content path %s of %s on %s, which the Kustomization %s applies. The target you named, %s of %s on %s, is another: name the content path, or leave repository, branch and path out; nothing was written", st.fluxNS, own.Directory, own.Repository, own.Branch, st.fluxNS, loc.Directory, loc.Repository, loc.Branch)
	}
	msg := fmt.Sprintf("mode commit writes the agents of the public namespace %s only into its public path %s of %s on %s, which the Kustomization %s applies, so that public objects never land in the organization's content path", st.fluxNS, own.Directory, own.Repository, own.Branch, st.fluxNS)
	if named {
		return invalidf("%s. The target you named, %s of %s on %s, is another: name the public path, or leave repository, branch and path out; nothing was written", msg, loc.Directory, loc.Repository, loc.Branch)
	}
	return conflictf("%s. The Flux labels of its objects lead to %s of %s on %s, another target: nothing was written", msg, loc.Directory, loc.Repository, loc.Branch)
}

// requireContentKustomized refuses a write into the public path of c while
// its content path has no kustomization file (ContentKustomized), on the
// base and again on the branch that the write commits to.
func (c *agentCommit) requireContentKustomized(ctx context.Context) error {
	if err := c.contentKustomized(ctx); err != nil {
		return err
	}
	c.recheck(func(ctx context.Context, b branchRead) error { return b.contentKustomized(ctx) })
	return nil
}

// contentKustomized is requireContentKustomized's check on the branch that
// c reads.
func (c *agentCommit) contentKustomized(ctx context.Context) error {
	listed, err := ContentKustomized(ctx, c.remote, c.loc.Location)
	if err != nil {
		return commitError(c.gh, err)
	}
	if !listed {
		return ContentNotKustomized(c.loc.Location)
	}
	return nil
}

// kustomizeTransforms are the kustomization fields with which Kustomize
// changes the objects it builds beyond their names and labels: a patch, a
// transformer or a component can rewrite an agent's release, its values and
// skill sources among them, after the file the checks read.
var kustomizeTransforms = []string{"patches", "patchesStrategicMerge", "patchesJson6902", "transformers", "replacements", "components", "helmCharts", "helmChartInflationGenerator", "generators", "vars", "images"}

// untransformedRelease refuses, for a write with private sources, a target
// whose Flux build may change the release after its file: a Kustomization
// with patches or components (transforms), and a kustomization file of the
// target or of agent-manager's directory in it with any of
// kustomizeTransforms, or a namespace other than ns. The private source checks
// and the evidence describe the release's file as written; Flux would apply
// another. It reads c's branch, or the commit c reads (a recheck).
func (c *agentCommit) untransformedRelease(ctx context.Context, ns string, private bool) error {
	refuse := func(where, what string) error {
		return conflictf("%s %s, with which Flux's build can change the agent's release after its file: skill sources are validated against the release's file only, so nothing was written; move the agent to a target without it and call again", where, what)
	}
	if c.loc.transforms {
		return refuse("the Kustomization "+c.loc.kustomization, "sets spec.patches, spec.components or spec.postBuild.substitute")
	}
	if private && c.loc.images {
		return refuse("the Kustomization "+c.loc.kustomization, "sets spec.images")
	}
	for _, dir := range []string{c.loc.Directory, c.loc.directory().Path()} {
		loc := c.loc.Location
		loc.Directory = dir
		found, err := ReadKustomizations(ctx, c.remote, loc)
		if err != nil {
			return commitError(c.gh, err)
		}
		for _, k := range found {
			var raw map[string]any
			if err := yaml.Unmarshal(k.Content, &raw); err != nil {
				return refuse("the kustomization file "+k.Path, "cannot be read")
			}
			// Kustomize reads a kustomization's keys in any case.
			doc := map[string]any{}
			for key, v := range raw {
				doc[strings.ToLower(key)] = v
			}
			for _, field := range kustomizeTransforms {
				if field == "images" && !private {
					continue
				}
				if v, ok := doc[strings.ToLower(field)]; ok && v != nil {
					return refuse("the kustomization file "+k.Path, "sets "+field)
				}
			}
			if v, ok := doc["namespace"]; ok && v != nil {
				if set, isString := v.(string); !isString || (set != "" && set != ns) {
					return refuse("the kustomization file "+k.Path, fmt.Sprintf("sets namespace %v", v))
				}
			}
		}
	}
	return nil
}

// samePath reports whether a and b are the same directory of the same
// repository and branch. GitHub's owner and repository names ignore case.
func samePath(a, b provenance.Location) bool {
	return strings.EqualFold(a.Repository.String(), b.Repository.String()) && a.Branch == b.Branch && a.Directory == b.Directory
}

// KustomizationFiles are the names Kustomize reads a directory's
// kustomization from.
var KustomizationFiles = []string{"kustomization.yaml", "kustomization.yml", "Kustomization"}

// DirectoryKustomization is a kustomization file of a directory on a branch,
// or at a commit: its repository-relative path and its content.
type DirectoryKustomization struct {
	Path    string
	Content []byte
}

// ReadKustomizations reads the kustomization files that the directory of loc
// has on its branch, or at the commit loc.Branch names, in the order of
// KustomizationFiles. A read that fails otherwise is returned as it is.
func ReadKustomizations(ctx context.Context, r forge.Reader, loc provenance.Location) ([]DirectoryKustomization, error) {
	var found []DirectoryKustomization
	for _, name := range KustomizationFiles {
		p := path.Join(loc.Directory, name)
		raw, err := r.ReadFile(ctx, loc.Repository, loc.Branch, p)
		if errors.Is(err, forge.ErrFileNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		found = append(found, DirectoryKustomization{Path: p, Content: raw})
	}
	return found, nil
}

// OtherKustomization is the one kustomization file of found, the
// kustomization files of the directory of loc (ReadKustomizations), when it
// is not a kustomization.yaml: gitops-commit's layout.Build reads and writes
// a kustomization.yaml only. It is nil for a directory with a
// kustomization.yaml alone, or with no kustomization file, whose
// kustomization Flux generates. A directory with more than one kustomization
// file is refused: Kustomize refuses it, so Flux applies nothing of it. what
// names the directory in the refusal ("the content path").
func OtherKustomization(found []DirectoryKustomization, what string, loc provenance.Location) (*DirectoryKustomization, error) {
	switch {
	case len(found) > 1:
		paths := make([]string, len(found))
		for i, k := range found {
			paths[i] = k.Path
		}
		return nil, conflictf("%s has more than one kustomization file (%s): Kustomize refuses such a directory, so Flux applies nothing of it. Keep one, named %s, then call again; nothing was written", KustomizedDirectory(what, loc), strings.Join(paths, ", "), layout.KustomizationFile)
	case len(found) == 1 && path.Base(found[0].Path) != layout.KustomizationFile:
		return &found[0], nil
	}
	return nil, nil
}

// KustomizedDirectory names the directory of loc in a refusal: what and the
// directory, or the repository's root.
func KustomizedDirectory(what string, loc provenance.Location) string {
	if loc.Directory == "" {
		return "the root of " + loc.Repository.String()
	}
	return fmt.Sprintf("%s %s in %s", what, loc.Directory, loc.Repository)
}

// ContentKustomized reports whether the content path above public, an
// organization's public path, has a kustomization file of any of
// KustomizationFiles on public's branch, or at the commit public.Branch
// names. A write into the public path is refused without one
// (ContentNotKustomized). A read that fails otherwise is returned as it is.
func ContentKustomized(ctx context.Context, r forge.Reader, public provenance.Location) (bool, error) {
	content := public
	content.Directory = path.Dir(public.Directory)
	found, err := ReadKustomizations(ctx, r, content)
	return len(found) > 0, err
}

// ContentNotKustomized refuses a write into public, an organization's public
// path, whose content path has no kustomization file: Flux then generates
// the content path's kustomization from every file and subdirectory there,
// so the organization's own Kustomization would apply the public path into
// the organization namespace too. A kustomization file lists what Kustomize
// builds, and agent-manager never lists the public path in it.
func ContentNotKustomized(public provenance.Location) error {
	content := path.Dir(public.Directory)
	return conflictf("the content path %s in %s has no kustomization file (%s): Flux then generates its kustomization from every file and subdirectory, so the organization's own Kustomization would apply the public path %s into the organization namespace too. Add a kustomization.yaml to %s that lists its files and directories and not %s, then call again; nothing was written", content, public.Repository, strings.Join(KustomizationFiles, ", "), public.Directory, content, path.Base(public.Directory)+"/")
}

func (c *agentCommit) file(kind, name string) string {
	return c.loc.directory().ObjectFile(kind, name)
}

// exists reports whether the base branch carries p.
func (c *agentCommit) exists(ctx context.Context, p string) (bool, error) {
	_, err := c.remote.ReadFile(ctx, c.loc.Repository, c.loc.Branch, p)
	if errors.Is(err, forge.ErrFileNotFound) {
		return false, nil
	}
	if err != nil {
		return false, commitError(c.gh, err)
	}
	return true, nil
}

// readReleaseFile reads hr's file in agent-manager's directory on the base
// branch: its path and its content. A release the directory does not carry
// is refused (releaseFileMissing).
func (c *agentCommit) readReleaseFile(ctx context.Context, hr *unstructured.Unstructured) (string, []byte, error) {
	return c.readReleaseFileAt(ctx, hr, c.loc.Branch)
}

// readReleaseFileAt is readReleaseFile at ref, a branch or a commit of the
// base.
func (c *agentCommit) readReleaseFileAt(ctx context.Context, hr *unstructured.Unstructured, ref string) (string, []byte, error) {
	p := c.file("HelmRelease", hr.GetName())
	content, err := c.remote.ReadFile(ctx, c.loc.Repository, ref, p)
	if errors.Is(err, forge.ErrFileNotFound) {
		return "", nil, c.releaseFileMissing(hr, p)
	}
	if err != nil {
		return "", nil, commitError(c.gh, err)
	}
	return p, content, nil
}

// releaseFileMissing is readReleaseFile's refusal of hr, whose file p
// agent-manager's directory does not carry: it is defined elsewhere in the
// repository, where a second file of the same object would break the
// Kustomization's build.
func (c *agentCommit) releaseFileMissing(hr *unstructured.Unstructured, p string) error {
	return conflictf("HelmRelease %s/%s is not in agent-manager's directory %s of %s (no %s there): change it in the file that defines it", hr.GetNamespace(), hr.GetName(), c.loc.directory().Path(), c.loc.Repository, p)
}

// requireReleaseFile is the path of hr's file on the base branch
// (readReleaseFile), which a delete in mode commit removes. The file must
// hold hr (decodeRelease): a file at hr's path whose object is another one,
// such as a second release of another namespace, is refused with a conflict
// that names the file, so that the delete does not remove that object and
// leave hr in place; so is a file of more than one YAML document, whose
// other objects the delete would remove with it (releaseFileRefused). Its
// spec.values do not count: a delete removes the release whatever they are.
// The check runs again on the branch that the delete commits to
// (recheckRelease).
func (c *agentCommit) requireReleaseFile(ctx context.Context, hr *unstructured.Unstructured) (string, error) {
	const why = "a delete in mode commit removes that file: correct the file in git and call again, or remove the release from the file that defines it"
	p, content, err := c.readReleaseFile(ctx, hr)
	if err != nil {
		return "", err
	}
	if _, err := decodeRelease(content, hr, c.loc); err != nil {
		return "", c.releaseFileRefused(p, hr, err, why)
	}
	c.recheckRelease(p, hr, why)
	return p, nil
}

// releaseFileValues is the path of hr's file in the prospective merge or
// on the base branch, and spec.values of the agent's HelmRelease in it, {}
// when it has none. In mode commit git is the source of an agent's values: a
// write that rewrites the release's file starts from these, not from the
// live release's, which lack a merged change until Flux applies it. A file
// that does not hold hr (decodeReleaseValues) is refused with a conflict
// that names the file (releaseFileRefused). The check runs again on the
// branch that the write commits to (recheckRelease).
func (c *agentCommit) releaseFileValues(ctx context.Context, hr *unstructured.Unstructured) (string, map[string]any, error) {
	const why = "a write in mode commit starts from the values of that file: correct the file in git, then call again"
	// Read the file at one commit, which the answer names
	// (CommitResult.BaseRevision): that commit holds exactly the values the
	// write starts from, whatever lands on the base meanwhile. It is the
	// prospective merge of the agent's open pull request where there is one
	// (releaseInGit), else a commit of the base.
	reader := c
	var revision string
	switch {
	case c.merge != nil:
		reader, revision = c.at(c.merge.sha, c.merge.pr.Head), c.merge.sha
	case c.readAt != "":
		revision = c.readAt
	case isCommitSHA(c.loc.Branch):
		revision = c.loc.Branch
	default:
		head, err := c.remote.Head(ctx, c.loc.Repository, c.loc.Branch)
		if err != nil {
			return "", nil, commitError(c.gh, err)
		}
		revision = head
	}
	p, content, err := reader.readReleaseFileAt(ctx, hr, revision)
	if err != nil {
		return "", nil, err
	}
	c.fileRevision = revision
	values, err := decodeReleaseValues(content, hr, c.loc)
	if err != nil {
		return "", nil, reader.releaseFileRefused(p, hr, err, why)
	}
	c.release, _ = decodeRelease(content, hr, c.loc)
	c.recheckRelease(p, hr, why)
	read := c.release.DeepCopy()
	c.recheck(func(ctx context.Context, b branchRead) error {
		// A head cut from the base must still hold the release the write
		// started from, values and every other field it keeps: a change
		// merged since then would be overwritten. The head of an open pull
		// request carries that pull request's commits.
		if b.reused {
			return nil
		}
		content, err := b.remote.ReadFile(ctx, b.loc.Repository, b.loc.Branch, p)
		if err != nil {
			return nil // recheckRelease answers a missing or unreadable file.
		}
		now, err := decodeRelease(content, hr, b.loc)
		if err != nil || equality.Semantic.DeepEqual(now.Object, read.Object) {
			return nil
		}
		return conflictf("%s in %s changed on %s while this write read it: a change merged meanwhile would be overwritten. Call again: agent-manager then starts from the file as it is now; nothing was written", p, b.loc.Repository, b.base)
	})
	return p, values, nil
}

// recheckRelease checks p, hr's file, again on the branch that the write
// commits to, as requireReleaseFile and releaseFileValues checked it on the
// base: it must hold hr (decodeRelease), or the write is refused with the
// same conflict (releaseFileRefused). A branch without the file is refused
// as the base would be (releaseFileMissing), except where the write removes
// the file on the head of the object's open pull request: an earlier commit
// of that pull request removed it, and nothing of it is lost.
func (c *agentCommit) recheckRelease(p string, hr *unstructured.Unstructured, why string) {
	c.recheck(func(ctx context.Context, b branchRead) error {
		content, err := b.remote.ReadFile(ctx, b.loc.Repository, b.loc.Branch, p)
		switch {
		case errors.Is(err, forge.ErrFileNotFound):
			if removed, planned := b.intended[p]; b.reused && planned && removed == nil {
				return nil
			}
			return b.releaseFileMissing(hr, p)
		case err != nil:
			return commitError(b.gh, err)
		}
		if _, err := decodeRelease(content, hr, b.loc); err != nil {
			return b.releaseFileRefused(p, hr, err, why)
		}
		return nil
	})
}

// keepReleaseFile is composed, the release rewritten with new values, with
// what file, the release's file in git, sets besides spec.values: its other
// spec fields and its labels and annotations, where composed has another
// value or none. An update in mode apply changes the live release's
// spec.values alone; in mode commit it leaves the rest of the file so too.
func keepReleaseFile(composed, file *unstructured.Unstructured) *unstructured.Unstructured {
	// Start from the file and replace its spec.values alone, as mode apply
	// changes the live release: no spec field the file omits is added (an
	// omitted serviceAccountName stays omitted, a spec.chart gets no
	// spec.chartRef), so Flux reconciles the release as before.
	out := file.DeepCopy()
	delete(out.Object, "status")
	spec, _, _ := unstructured.NestedMap(out.Object, "spec")
	if spec == nil {
		spec = map[string]any{}
	}
	if values, ok, _ := unstructured.NestedFieldNoCopy(composed.Object, "spec", "values"); ok {
		spec["values"] = runtime.DeepCopyJSONValue(values)
	} else {
		delete(spec, "values")
	}
	out.Object["spec"] = spec
	if out.GetNamespace() == "" {
		out.SetNamespace(composed.GetNamespace())
	}
	for _, field := range []string{"labels", "annotations"} {
		added, _, _ := unstructured.NestedStringMap(composed.Object, "metadata", field)
		if len(added) == 0 {
			continue
		}
		merged, _, _ := unstructured.NestedStringMap(out.Object, "metadata", field)
		if merged == nil {
			merged = map[string]string{}
		}
		for k, v := range added {
			if _, set := merged[k]; !set {
				merged[k] = v
			}
		}
		_ = unstructured.SetNestedStringMap(out.Object, merged, "metadata", field)
	}
	return out
}

// releaseFileRefused is the conflict that refuses p, hr's file on the branch
// that c reads, which decodeRelease refused with err; why says what the
// write does with the file and what the caller can do. A file of more than
// one YAML document (documentsError) may hold hr and more, and its refusal
// says so: agent-manager keeps a release alone in its file, so a write would
// rewrite the file as the release alone and a delete or a move would remove
// it, and the other objects would leave git.
func (c *agentCommit) releaseFileRefused(p string, hr *unstructured.Unstructured, err error, why string) error {
	if n, ok := errors.AsType[documentsError](err); ok {
		return conflictf("%s in %s on %s holds %d YAML documents, and agent-manager keeps HelmRelease %s/%s alone in its file: a write in mode commit rewrites that file as the release alone, and a delete or a move removes it, so the other objects would leave git and Flux would prune them. Move them into a file of their own, then call again; nothing was written", p, c.loc.Repository, c.branchName(), int(n), hr.GetNamespace(), hr.GetName())
	}
	return conflictf("%s in %s on %s does not hold HelmRelease %s/%s (%v), and %s; nothing was written", p, c.loc.Repository, c.branchName(), hr.GetNamespace(), hr.GetName(), err, why)
}

// documentsError is decodeRelease's refusal of a release file of this many
// YAML documents that are not empty, more than one.
type documentsError int

func (n documentsError) Error() string {
	return fmt.Sprintf("it holds %d YAML documents", int(n))
}

// decodeRelease decodes content, the release's file of the target loc, as
// the HelmRelease hr. The file holds hr when it has one YAML document that is
// not empty (yamlDocuments), its first, and that document is an object of
// hr's API group, of kind HelmRelease and of hr's name, and not a second
// release of another namespace. A file of more than one such document is
// refused (documentsError), whatever they hold: agent-manager writes the
// release alone in its file (gitops-commit's layout), and a write or a
// delete of the file would take the other objects out of git. A second
// release names a namespace other than hr's, loc's Kustomization sets no
// spec.targetNamespace that overrides it, and the Kustomization's inventory
// lists it: a write that rewrote that file as hr would define hr twice in
// the Kustomization's build, and a delete that removed it would prune that
// release and leave hr. Flux's record decides, not the file alone: a
// kustomization.yaml, a postBuild variable or a missing namespace can put
// the file into hr's namespace, and agent-manager does not build the path.
// So a file of another namespace that Flux has not applied yet is accepted,
// as is every file where the caller read no Kustomization. The version may
// be any the group serves.
func decodeRelease(content []byte, hr *unstructured.Unstructured, loc commitLocation) (*unstructured.Unstructured, error) {
	obj, err := decodeObject(content)
	if err != nil {
		return nil, err
	}
	gvk := obj.GroupVersionKind()
	if gvk.Group != hr.GroupVersionKind().Group || gvk.Kind != "HelmRelease" || obj.GetName() != hr.GetName() {
		return nil, fmt.Errorf("it holds %s %s", path.Join(obj.GetAPIVersion(), obj.GetKind()), obj.GetName())
	}
	if ns := obj.GetNamespace(); loc.targetNamespace == "" && ns != hr.GetNamespace() && slices.Contains(loc.applied, strings.Join([]string{ns, obj.GetName(), gvk.Group, gvk.Kind}, "_")) {
		return nil, fmt.Errorf("it holds HelmRelease %s/%s, a second release that the Kustomization %s applies: its inventory lists it, and it sets no spec.targetNamespace", ns, obj.GetName(), loc.kustomization)
	}
	return obj, nil
}

// decodeObject decodes content, a file that agent-manager keeps one object
// in, as that object: the file must have one YAML document that is not empty
// (yamlDocuments), its first, decoded from the file's own bytes. A file of
// more than one such document is refused (documentsError), whatever they
// hold: a write or a delete of the file would take the other objects out of
// git.
func decodeObject(content []byte) (*unstructured.Unstructured, error) {
	n, err := yamlDocuments(content)
	if err != nil {
		return nil, err
	}
	if n > 1 {
		return nil, documentsError(n)
	}
	// The file's first document, from the file's own bytes.
	doc, err := yaml.YAMLToJSON(content)
	if err != nil {
		return nil, err
	}
	obj := &unstructured.Unstructured{}
	if err := obj.UnmarshalJSON(doc); err != nil {
		// The decoder's message quotes the whole file.
		return nil, errors.New("it holds no Kubernetes object")
	}
	return obj, nil
}

// decodeChartSource checks content, the file of the chart source ns/name in
// agent-manager's directory, with the rule of decodeRelease: the file holds
// the chart source when it has one YAML document that is not empty
// (decodeObject), and that document is an object of group, of kind
// OCIRepository and of name, in ns or of no namespace. ns is the chart
// source's namespace, the release's own unless its chartRef names another.
// Unlike decodeRelease it does not ask Flux's inventory about another
// namespace: a file it refuses is kept, and an orphan chart source is inert.
func decodeChartSource(content []byte, group, ns, name string) error {
	obj, err := decodeObject(content)
	if err != nil {
		return err
	}
	if gvk := obj.GroupVersionKind(); gvk.Group != group || gvk.Kind != kindOCIRepository || obj.GetName() != name {
		return fmt.Errorf("it holds %s %s", path.Join(obj.GetAPIVersion(), obj.GetKind()), obj.GetName())
	}
	if other := obj.GetNamespace(); other != "" && other != ns {
		return fmt.Errorf("it holds OCIRepository %s/%s, of another namespace", other, name)
	}
	return nil
}

// writeChartSource adds to write, the files of a create in mode commit at
// the target of c, the chart source's file of agent-manager's directory,
// composed, where the create writes it, and returns why a file of the chart
// source that the directory carries stays as it is, for the answer. ns is
// the namespace of the new release and of its chart source; live: the
// namespace has that chart source.
//
// The create writes the file where the namespace has no chart source yet, or
// where the directory carries the file already, while the file holds that
// chart source alone (decodeChartSource), the rule of chartSourceFile: a
// rewrite would take any other object out of git, and Flux would prune it
// (giantswarm/agent-manager#561). A file that does not stays as it is:
//
//   - Where the namespace has the chart source, the new release renders from
//     it after the merge, as where the directory has no file of it. The file
//     goes into write with its own content, so the plan leaves it unchanged
//     (keptAsItIs) and lists it in agent-manager's kustomization.yaml, as it
//     lists a file that the create rewrites. Where the directory has no
//     kustomization.yaml, Flux generates its kustomization from every file
//     there, and layout.Build lists in the one that it adds only the files
//     of the write: without the entry Flux would prune the file's objects.
//     Where the directory's kustomization.yaml leaves the file out, the
//     entry is new, as it is where the create rewrites the file.
//   - Where it has none, the new release needs a chart source from git, and
//     agent-manager cannot write one into the file, nor tell what Flux builds
//     of the file as it is. The create is refused with a conflict that names
//     the file and how to go on.
//
// The file is read on the base branch, as layout.Build reads the files it
// plans; a read that fails otherwise is an error. A file to write is checked
// again on the branch that the write commits to (chartSourceAlone).
func (s *Service) writeChartSource(ctx context.Context, c *agentCommit, ns string, live bool, composed []byte, write map[string][]byte) (string, error) {
	name, group := s.cfg.Compose.ChartName, s.ociRepositoryGVR().Group
	p := c.file(kindOCIRepository, name)
	content, err := c.remote.ReadFile(ctx, c.loc.Repository, c.loc.Branch, p)
	switch {
	case errors.Is(err, forge.ErrFileNotFound):
		if live {
			return "", nil
		}
	case err != nil:
		return "", commitError(c.gh, err)
	default:
		refused := decodeChartSource(content, group, ns, name)
		switch {
		case refused == nil:
		case live:
			write[p] = content
			c.keptChartSource = p
			c.recheck(func(_ context.Context, b branchRead) error { return b.keptAsItIs(p) })
			return fmt.Sprintf("the file of the chart source OCIRepository %s/%s, %s in %s on %s, stays as it is: %v, and agent-manager writes it only while it holds that chart source alone, so that no other object leaves git. The new release renders from the chart source that the namespace has", ns, name, p, c.loc.Repository, c.loc.Branch, refused), nil
		default:
			return "", conflictf("namespace %s has no agent chart source (OCIRepository %s) yet, and its file in agent-manager's directory, %s in %s on %s, does not hold it alone: %v. The new release needs that chart source from git, and agent-manager writes it only into a file that holds it alone, so that no other object leaves git and Flux does not prune it. Move the other objects of the file into a file of their own, then call again; if the file holds the chart source and Flux has not applied it yet, call again once Flux has applied it. Nothing was written", ns, name, p, c.loc.Repository, c.loc.Branch, refused)
		}
		if bytes.Equal(content, composed) {
			c.keptChartSource = p
		}
	}
	write[p] = composed
	c.recheck(func(ctx context.Context, b branchRead) error {
		return b.chartSourceAlone(ctx, p, group, ns, name)
	})
	return "", nil
}

// keptAsItIs refuses a write whose commit changes p, a file of the chart
// source that writeChartSource keeps and puts into the write with its
// content on the base, so that layout.Build lists it: the plan changes it
// only where the base changed between that read and layout.Build's, and the
// commit would then write the older content over the newer one. A file that
// the plan leaves unchanged is listed whatever happens to the directory's
// kustomization.yaml meanwhile: layout.Build reads that once.
func (b branchRead) keptAsItIs(p string) error {
	if _, planned := b.files[p]; !planned {
		return nil
	}
	return conflictf("%s in %s on %s changed while agent-manager planned this write, which leaves that file as it is. Call again; nothing was written", p, b.loc.Repository, b.base)
}

// chartSourceFile is the file of the chart source name that a write in mode
// commit of hr, a release of the target of c, removes with hr's file: the
// delete of hr, or its move, takes the chart source with it (name is
// sourceToRemove's). The file is read on the base branch, as hr's file is
// (readReleaseFile), and it is removed only while it holds that chart source
// alone (decodeChartSource): another object in it would leave git with it,
// and Flux would prune it. A file that does not, or a chart source of which
// agent-manager's directory has no file, is kept: the path returned is empty,
// and the reason names the file and why, for the answer. The release's own
// file, releaseFile, goes all the same. A release named like the chart source
// has the chart source's path as its file (requireOwnFile refuses such a
// name for a new agent): that file is the release's, and the chart source
// has no file of its own. A read that fails otherwise is an error, as
// layout.Build's of the same file would be. A file to remove is checked
// again on the branch that the write commits to (chartSourceAlone).
func (s *Service) chartSourceFile(ctx context.Context, c *agentCommit, hr *unstructured.Unstructured, name, releaseFile string) (string, string, error) {
	ns := orDefault(chartRefOf(hr).Namespace, hr.GetNamespace())
	p := c.file(kindOCIRepository, name)
	if p == releaseFile {
		return "", fmt.Sprintf("the chart source OCIRepository %s/%s stays: agent-manager's directory has no file of its own for it, since the release has its name", ns, name), nil
	}
	content, err := c.remote.ReadFile(ctx, c.loc.Repository, c.loc.Branch, p)
	if errors.Is(err, forge.ErrFileNotFound) {
		return "", fmt.Sprintf("the chart source OCIRepository %s/%s stays: agent-manager's directory has no file of it (%s in %s on %s)", ns, name, p, c.loc.Repository, c.loc.Branch), nil
	}
	if err != nil {
		return "", "", commitError(c.gh, err)
	}
	group := s.ociRepositoryGVR().Group
	if refused := decodeChartSource(content, group, ns, name); refused != nil {
		return "", fmt.Sprintf("the file of the chart source OCIRepository %s/%s, %s in %s on %s, stays: %v, and agent-manager removes it only while it holds that chart source alone, so that no other object leaves git", ns, name, p, c.loc.Repository, c.loc.Branch, refused), nil
	}
	c.recheck(func(ctx context.Context, b branchRead) error {
		return b.chartSourceAlone(ctx, p, group, ns, name)
	})
	return p, "", nil
}

// chartSourceAlone checks p, the file of the chart source ns/name of group
// that a write removes (chartSourceFile) or rewrites (writeChartSource),
// on b, the branch that the write commits to, as those checked it on the
// base: it must hold that chart source alone (decodeChartSource). The write
// was planned against the base, which keeps a file that holds more, so here
// it is refused: removing or rewriting the file would take its other objects
// out of git. A branch without the file loses nothing by the write, and
// neither does a commit that does not change the file: layout.Build leaves
// out a file that the write gives the base's content.
func (b branchRead) chartSourceAlone(ctx context.Context, p, group, ns, name string) error {
	written, planned := b.files[p]
	if !planned {
		return nil
	}
	does := "removes"
	if written != nil {
		does = "rewrites"
	}
	content, err := b.remote.ReadFile(ctx, b.loc.Repository, b.loc.Branch, p)
	switch {
	case errors.Is(err, forge.ErrFileNotFound):
		return nil
	case err != nil:
		return commitError(b.gh, err)
	}
	refused := decodeChartSource(content, group, ns, name)
	if refused == nil {
		return nil
	}
	if b.reused {
		return conflictf("%s in %s on %s, the head of the open pull request that this write adds to, does not hold the chart source OCIRepository %s/%s alone (%v), and the write, planned against the base branch %s, %s it: the other objects would leave git, and Flux would prune them. Move them into a file of their own, then call again; nothing was written", p, b.loc.Repository, b.branchName(), ns, name, refused, b.base, does)
	}
	return conflictf("%s in %s on %s does not hold the chart source OCIRepository %s/%s alone now (%v), and this write, planned before that, %s it: the other objects would leave git, and Flux would prune them. Call again: agent-manager then plans the write against the file as it is now; nothing was written", p, b.loc.Repository, b.base, ns, name, refused, does)
}

// yamlDocuments counts non-null YAML documents. Duplicate keys are allowed
// because sigs.k8s.io/yaml accepts them when decoding the objects.
func yamlDocuments(content []byte) (int, error) {
	loader, err := goyaml.NewLoader(bytes.NewReader(content), goyaml.WithUniqueKeys(false))
	if err != nil {
		return 0, err
	}
	n := 0
	for {
		var doc any
		err := loader.Load(&doc)
		if errors.Is(err, io.EOF) {
			return n, nil
		}
		if err != nil {
			return 0, err
		}
		if doc != nil {
			n++
		}
	}
}

// decodeReleaseValues decodes content, the release's file of the target loc,
// as the HelmRelease hr (decodeRelease) and returns its spec.values: a map,
// or {} when it is absent or null. Numbers decode as the API server gives
// them (int64 or float64), as the live release's do.
func decodeReleaseValues(content []byte, hr *unstructured.Unstructured, loc commitLocation) (map[string]any, error) {
	obj, err := decodeRelease(content, hr, loc)
	if err != nil {
		return nil, err
	}
	raw, _, err := unstructured.NestedFieldNoCopy(obj.Object, "spec", "values")
	if err != nil {
		return nil, err
	}
	if raw == nil {
		return map[string]any{}, nil
	}
	values, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("its spec.values is a %T, not a map", raw)
	}
	return values, nil
}

// open decides the files (layout.Build) and lands them as one pull request
// as the caller, or reports them on a dry run (land). Nothing to change
// opens none. object is the agent's branch name (commitBranch). While a pull
// request of it is open, the write adds its commit to that pull request, as
// when every write of the object shared one head; otherwise the write cuts a
// head branch of its own (Head) from the base, so no file of an earlier,
// closed or merged, pull request of the agent rides along.
func (c *agentCommit) open(ctx context.Context, st *site, write map[string][]byte, removed map[string]*unstructured.Unstructured, object, title, body string, dryRun bool) (*CommitResult, error) {
	return c.land(ctx, []*planner{c.planner(st, write, removed)}, object, title, body, dryRun)
}

// planner plans one directory's change of a write at a commit of the branch
// that it reads: the base for the answer, and the branch that the write
// commits to for the commit (commitOn).
type planner struct {
	c *agentCommit
	// st is the site of c's target: dryRun asks its cluster as the caller.
	st     *site
	write  map[string][]byte
	remove []string
	// removed are the objects of the files of remove, by path, which the
	// merge deletes where the Kustomization prunes.
	removed map[string]*unstructured.Unstructured
	// asIs are the files of write that the write leaves unchanged on the
	// base (land): the write puts them in only so that the directory's
	// kustomization file lists them, so on another commit they keep the
	// content that commit has, and one that commit lacks is left out.
	asIs map[string]bool
}

// planner decides the files of a write in agent-manager's directory with
// layout.Build, which reads every kustomization file of the directory and of
// the target path as Kustomize does: the directory's file lists every file
// it keeps and goes with the last one, the target path's file lists the
// directory while it has files, and an emptied target path without a
// kustomization file keeps a .gitkeep.
func (c *agentCommit) planner(st *site, write map[string][]byte, removed map[string]*unstructured.Unstructured) *planner {
	return &planner{c: c, st: st, write: write, remove: slices.Sorted(maps.Keys(removed)), removed: removed}
}

// dryRun asks the cluster of p's target whether it accepts from the caller
// what plan, p's plan at the base, changes there (dryRunAsCaller): the
// objects of the files of write that it adds or updates, and the objects of
// the files of remove that it removes. A file that the plan leaves as it is,
// or that git does not have, changes nothing that Flux applies or prunes.
func (p *planner) dryRun(ctx context.Context, plan *layout.Plan) error {
	var apply, remove []*unstructured.Unstructured
	for _, f := range plan.Files {
		switch f.Action {
		case layout.Add, layout.Update:
			if _, written := p.write[f.Path]; !written {
				continue
			}
			objs, err := fileObjects(f.Content)
			if err != nil {
				return fmt.Errorf("read %s as the write leaves it: %w", f.Path, err)
			}
			apply = append(apply, objs...)
		case layout.Remove:
			if obj, ok := p.removed[f.Path]; ok {
				remove = append(remove, obj)
			}
		}
	}
	if len(apply) == 0 && len(remove) == 0 {
		return nil
	}
	return dryRunAsCaller(ctx, p.st, p.c.loc, apply, remove)
}

// plan is the write's plan at rev.
func (p *planner) plan(ctx context.Context, rev string) (*layout.Plan, error) {
	plan, _, err := p.planWrite(ctx, rev)
	return plan, err
}

// planWrite is plan with the files that the write writes at rev.
func (p *planner) planWrite(ctx context.Context, rev string) (*layout.Plan, map[string][]byte, error) {
	write := maps.Clone(p.write)
	for f := range p.asIs {
		content, err := p.c.remote.ReadFile(ctx, p.c.loc.Repository, rev, f)
		switch {
		case errors.Is(err, forge.ErrFileNotFound):
			delete(write, f)
		case err != nil:
			return nil, nil, commitError(p.c.gh, err)
		default:
			write[f] = content
		}
	}
	plan, err := layout.Build(ctx, p.c.remote, p.c.loc.directory(), write, p.remove, layout.AtRevision(rev))
	if err != nil {
		return nil, nil, commitError(p.c.gh, err)
	}
	return plan, write, nil
}

// unchanged records the files of the write that plan, its plan at the base,
// leaves unchanged (asIs).
func (p *planner) unchanged(plan *layout.Plan) {
	p.asIs = map[string]bool{}
	for _, f := range plan.Files {
		if _, written := p.write[f.Path]; written && f.Action == layout.Unchanged {
			p.asIs[f.Path] = true
		}
	}
}

// planAll plans every planner at rev, and returns their changes that change
// a file, all their files sorted by path, and what the write does there: the
// files that it writes, and nil for the files that it removes, also where
// rev holds them so already.
func planAll(ctx context.Context, planners []*planner, rev string) ([]forge.Change, []layout.File, map[string][]byte, error) {
	var changes []forge.Change
	var files []layout.File
	intended := map[string][]byte{}
	for _, p := range planners {
		plan, write, err := p.planWrite(ctx, rev)
		if err != nil {
			return nil, nil, nil, err
		}
		if plan.Changed() {
			changes = append(changes, plan.Change())
		}
		files = append(files, plan.Files...)
		maps.Copy(intended, write)
		for _, r := range p.remove {
			intended[r] = nil
		}
	}
	slices.SortFunc(files, func(a, b layout.File) int { return strings.Compare(a.Path, b.Path) })
	return changes, files, intended, nil
}

// land plans the write at the head of the base branch, asks the cluster
// whether it accepts from the caller what that plan changes (planner.dryRun),
// and lands it as one pull request as the caller, or reports the files on a
// dry run. A write
// commits to the head of the object's open pull request, or to a head of its
// own cut from the base, planned again at the commit that it goes on, after
// the file checks of c and of others, the other commits whose changes land
// with c's, run again there (commitOn).
func (c *agentCommit) land(ctx context.Context, planners []*planner, object, title, body string, dryRun bool, others ...*agentCommit) (*CommitResult, error) {
	var changed bool
	var files []layout.File
	var base string
	if checked := c.merge; checked != nil {
		planners = []*planner{checked.planner}
		changed, files = checked.plan.Changed(), slices.Clone(checked.plan.Files)
		base = checked.base
	} else {
		var err error
		base, err = c.remote.Head(ctx, c.loc.Repository, c.loc.Branch)
		if err != nil {
			return nil, commitError(c.gh, err)
		}
		for _, p := range planners {
			plan, err := p.plan(ctx, base)
			if err != nil {
				return nil, err
			}
			p.unchanged(plan)
			if err := p.dryRun(ctx, plan); err != nil {
				return nil, err
			}
			changed = changed || plan.Changed()
			files = append(files, plan.Files...)
		}
	}
	slices.SortFunc(files, func(a, b layout.File) int { return strings.Compare(a.Path, b.Path) })
	out := &CommitResult{
		Repository: c.loc.Repository.String(), Base: c.loc.Branch, Directory: c.loc.directory().Path(),
		Kustomization: c.loc.kustomization, Prune: c.loc.prune, Branch: Head(object), Author: c.gh.Login,
		BaseRevision: orDefault(c.fileRevision, base),
	}
	out.Files = commitFiles(files, dryRun)
	if c.merge != nil {
		out.Branch = c.merge.pr.Head
	}
	if dryRun && c.merge != nil {
		// The preview was planned on the open pull request's prospective
		// merge: name it, also where it already holds the change.
		out.OpenPullRequest = c.merge.pr.URL
		return out, nil
	}
	if !changed {
		return out, nil
	}
	if dryRun {
		// Name the pull request the write would add its commit to, so a
		// preview tells a change awaiting review from one not proposed yet.
		// The write reads the same list and fails without it.
		open, err := PullRequestsOf(ctx, c.remote, c.loc.Repository, object)
		if err != nil {
			return nil, commitError(c.gh, err)
		}
		if len(open) > 0 {
			out.OpenPullRequest, out.Branch = open[0].URL, open[0].Head
		}
		return out, nil
	}
	open, err := PullRequestsOf(ctx, c.remote, c.loc.Repository, object)
	if err != nil {
		return nil, commitError(c.gh, err)
	}
	if checked := c.merge; checked != nil {
		if err := c.requireCheckedMerge(ctx, checked, open); err != nil {
			return nil, err
		}
	}
	if len(open) > 0 {
		if c.newPullRequest {
			return nil, ownPullRequestRefusal(open[0])
		}
		out.Branch = open[0].Head
	}
	pr, landed, err := c.commitOn(ctx, out.Branch, len(open) > 0, planners, title, body+"\n\nOpened by agent-manager as @"+c.gh.Login+".", others)
	if err != nil {
		return nil, err
	}
	out.Files = commitFiles(landed, false)
	if len(open) > 0 && pr.Number != open[0].Number {
		// The pull request found open was closed or merged after the lookup,
		// and the commit landed on its branch in another pull request: one
		// this call opened, or one another writer opened there meanwhile. It
		// can carry the closed one's files. Nothing proves this call opened
		// it, so the write closes nothing and names both to the caller.
		return nil, fmt.Errorf("%w: the pull request %s of this agent was closed or merged while this call added to it, and the change is now in %s on the same branch, which can carry the files of %s: review %s, or close it and call again for a pull request of its own", ErrConflict, open[0].URL, pr.URL, open[0].URL, pr.URL)
	}
	if len(open) == 0 {
		// Another write of the agent may have opened its pull request since
		// the lookup: the one with the lower number stays.
		if first, lost, err := KeepFirst(ctx, c.log, c.remote, c.loc.Repository, object, pr); lost {
			return nil, RaceConflict("agent", first, pr, err, "call again to add this change to it")
		}
	}
	out.PullRequest, out.Number = pr.URL, pr.Number
	return out, nil
}

// ownPullRequestRefusal refuses a write that asks for a pull request of its
// own (Update.NewPullRequest) while pr of the object is open.
func ownPullRequestRefusal(pr forge.PullRequest) error {
	return conflictf("the pull request %s of this agent is open, and this write asks for a pull request of its own: merge or close %s, then call again; nothing was written", pr.URL, pr.URL)
}

// requireCheckedMerge confirms that the prospective merge still describes
// the open pull request before bringing its branch up to date.
func (c *agentCommit) requireCheckedMerge(ctx context.Context, checked *prospectiveAgentMerge, open []forge.PullRequest) error {
	stale := func() error {
		return conflictf("the open pull request or its base changed after preflight; call again to validate the current revision")
	}
	if len(open) == 0 || open[0].Number != checked.pr.Number || open[0].Head != checked.pr.Head {
		return stale()
	}
	for branch, want := range map[string]string{c.loc.Branch: checked.base, checked.pr.Head: checked.head} {
		head, err := c.remote.Head(ctx, c.loc.Repository, branch)
		if err != nil {
			return commitError(c.gh, err)
		}
		if head != want {
			return stale()
		}
	}
	return nil
}

// precheck runs the checks the write of object would run before its commit:
// the plan and its dry run at the base (land), and the file checks of c on
// the commit the write would go on (commitOn). A write that must not leave
// anything behind on a refusal, such as the shared credential, runs this
// first.
//
// It writes nothing, the open pull request's branch included. Where the
// object has an open pull request, the write goes on its head with the base
// merged in (commitOn's CreateBranch). The checks run on that prospective
// merge, read without writing: the merge commit GitHub computes for the open
// pull request (testMerge, through a TestMergeReader), whole-repository with
// Git's semantics. A file the base gained after the pull request branched is
// there, one the pull request removed is not, and a conflict anywhere is
// refused before the merge could fail after the evidence. The write's plan
// there is dry-run too. A remote that cannot answer the merge checks the head
// and the base as they are: where the head refuses but the base passes,
// which the merge decides cannot be told, so the write is refused as a
// conflict until the pull request is brought up to date with the base or
// closed.
func (c *agentCommit) precheck(ctx context.Context, st *site, write map[string][]byte, removed map[string]*unstructured.Unstructured, object string) error {
	// The overlay check reads the revision the write goes on: the base where
	// no pull request is open, the prospective merge otherwise (a recheck),
	// so an open pull request that removes a base overlay passes.
	ns := st.ns()
	private := st.sources.needsAdmission()
	c.recheck(func(ctx context.Context, b branchRead) error { return b.untransformedRelease(ctx, ns, private) })
	open, err := PullRequestsOf(ctx, c.remote, c.loc.Repository, object)
	if err != nil {
		return commitError(c.gh, err)
	}
	if c.newPullRequest && len(open) > 0 {
		return ownPullRequestRefusal(open[0])
	}
	reader, merges := c.remote.(TestMergeReader)
	if c.readReleaseRevision {
		switch {
		case c.merge != nil:
			if err := c.requireCheckedMerge(ctx, c.merge, open); err != nil {
				return err
			}
		case len(open) > 0:
			return conflictf("the agent's pull request opened during preflight; call again to validate its current revision")
		}
	}
	if len(open) == 0 || !merges {
		// The write is planned at the base, which it cuts a branch from
		// where no pull request is open. Where one is open and GitHub's
		// merge can be read, the plan runs on that merge instead, so a base
		// the pull request repairs does not refuse it.
		if _, err := c.open(ctx, st, write, removed, object, "", "", true); err != nil {
			return err
		}
	}
	if len(open) == 0 {
		// The write cuts a branch from the base: the checks run there with
		// the write planned.
		return c.recheckAt(ctx, st, write, removed, c.loc.Branch, false)
	}
	pr := open[0]
	behind := func() string {
		return fmt.Sprintf("bring the pull request %s up to date with %s, or close it, and call again", pr.URL, c.loc.Branch)
	}
	if merges {
		if c.merge == nil {
			c.merge, err = c.prospectiveMerge(ctx, reader, pr)
			if err != nil {
				return err
			}
		}
		p := c.planner(st, write, removed)
		if c.keptChartSource != "" {
			p.asIs = map[string]bool{c.keptChartSource: true}
		}
		plan, err := c.recheckSHA(ctx, p, c.merge.sha, pr.Head, true, true)
		if err != nil {
			return err
		}
		if c.readReleaseRevision && len(removed) == 0 && len(write) == 1 {
			for _, file := range plan.Files {
				if _, isRelease := write[file.Path]; isRelease && file.Action == layout.Unchanged {
					// When the release already matches the proposal, keep
					// the entire open pull request as it is.
					plan = &layout.Plan{Directory: plan.Directory, Files: []layout.File{file}}
					break
				}
			}
		}
		c.merge.planner, c.merge.plan = p, plan
		return nil
	}
	if len(c.rechecks) == 0 {
		return nil
	}
	err = c.recheckAt(ctx, st, write, removed, pr.Head, true)
	if err == nil || c.recheckAt(ctx, st, write, removed, c.loc.Branch, false) != nil {
		return err
	}
	return fmt.Errorf("%w: the open pull request of this agent lacks what %s has (%v): it is behind %s, or it removed it; nothing was written: %s", ErrConflict, c.loc.Branch, err, c.loc.Branch, behind())
}

// recheckAt runs the file checks of c on the head of branch with the write
// planned there: the head of the object's open pull request (reused), or the
// base, as commitOn runs them.
func (c *agentCommit) recheckAt(ctx context.Context, st *site, write map[string][]byte, removed map[string]*unstructured.Unstructured, branch string, reused bool) error {
	sha, err := c.remote.Head(ctx, c.loc.Repository, branch)
	if err != nil {
		return commitError(c.gh, err)
	}
	_, err = c.recheckSHA(ctx, c.planner(st, write, removed), sha, branch, reused, false)
	return err
}

// recheckSHA is recheckAt at the commit sha of branch, with the write's plan
// there dry-run first when dryRun is set.
func (c *agentCommit) recheckSHA(ctx context.Context, p *planner, sha, branch string, reused, dryRun bool) (*layout.Plan, error) {
	plan, intended, err := p.planWrite(ctx, sha)
	if err != nil {
		return nil, err
	}
	if dryRun {
		if err := p.dryRun(ctx, plan); err != nil {
			return nil, err
		}
	}
	files := map[string][]byte{}
	if plan.Changed() {
		maps.Copy(files, plan.Change().Files)
	}
	for _, r := range p.remove {
		intended[r] = nil
	}
	b := branchRead{agentCommit: c.at(sha, branch), base: c.loc.Branch, files: files, intended: intended, reused: reused}
	for _, check := range c.rechecks {
		if err := check(ctx, b); err != nil {
			return nil, err
		}
	}
	return plan, nil
}

// commitFiles are files as the answer names them, with their content on a
// dry run.
func commitFiles(files []layout.File, dryRun bool) []CommitFile {
	out := make([]CommitFile, len(files))
	for i, f := range files {
		out[i] = CommitFile{Path: f.Path, Action: string(f.Action)}
		if dryRun {
			out[i].Content = string(f.Content)
		}
	}
	return out
}

// commitOn lands the write on branch as one commit, and opens its pull
// request against the base, or finds the one open there. CreateBranch cuts
// branch from the base, or, for reused, the head of the object's open pull
// request, brings it up to date with the base. Head then names one commit of
// it: planners plan the write again at that commit, so the kustomization
// files edited are the ones the commit goes on (a head that differs from the
// base, giantswarm/agent-manager#541, and a base that changed after the
// answer's plan), and the file checks of c and of others run there
// (rechecks). A check that refuses commits nothing of the write; a head that
// already holds every file of the write gets no commit. A head that is behind
// the base has the base merged into it first, by CreateBranch, also when a
// check then refuses the write. A branch cut stays without a commit, as when
// a later step fails: the remote deletes no branch, and no later write uses
// it. It returns the files planned at that commit.
func (c *agentCommit) commitOn(ctx context.Context, branch string, reused bool, planners []*planner, title, body string, others []*agentCommit) (forge.PullRequest, []layout.File, error) {
	repo, base := c.loc.Repository, c.loc.Branch
	revision := base
	if c.merge != nil {
		revision = c.merge.base
	}
	if err := c.remote.CreateBranch(ctx, repo, branch, revision); err != nil {
		return forge.PullRequest{}, nil, commitError(c.gh, err)
	}
	sha, err := c.remote.Head(ctx, repo, branch)
	if err != nil {
		return forge.PullRequest{}, nil, commitError(c.gh, err)
	}
	changes, planned, intended, err := planAll(ctx, planners, sha)
	if err != nil {
		return forge.PullRequest{}, nil, err
	}
	files := map[string][]byte{}
	for _, ch := range changes {
		if !strings.EqualFold(ch.Location.Repository.String(), repo.String()) || ch.Location.Branch != base {
			return forge.PullRequest{}, nil, commitError(c.gh, fmt.Errorf("%w: %s on %s and %s on %s", forge.ErrConflictingBase, repo, base, ch.Location.Repository, ch.Location.Branch))
		}
		for p, content := range ch.Files {
			if _, dup := files[p]; dup {
				return forge.PullRequest{}, nil, commitError(c.gh, fmt.Errorf("%w: %s %s", forge.ErrDuplicatePath, repo, p))
			}
			files[p] = content
		}
	}
	// A cut branch is the base at the cut: answers name the base.
	named := base
	if reused {
		named = branch
	}
	for _, own := range append([]*agentCommit{c}, others...) {
		b := branchRead{agentCommit: own.at(sha, named), base: base, files: files, intended: intended, reused: reused}
		for _, check := range own.rechecks {
			if err := check(ctx, b); err != nil {
				return forge.PullRequest{}, nil, err
			}
		}
	}
	if len(files) > 0 {
		if err := c.remote.Commit(ctx, repo, branch, title, files); err != nil {
			return forge.PullRequest{}, nil, commitError(c.gh, err)
		}
	}
	pr, err := c.remote.OpenPullRequest(ctx, repo, branch, base, title, body)
	if err != nil {
		return forge.PullRequest{}, nil, commitError(c.gh, err)
	}
	return pr, planned, nil
}

// commitBranch is the branch name of a verb on an agent, which every write
// of it shares: each pull request's head is this name, HeadSeparator and a
// suffix (Head); an older agent-manager used the name itself as the head.
func commitBranch(verb, ns, name string) string {
	return fmt.Sprintf("%s/%s-%s-%s", CommitDirectory, verb, ns, name)
}

// HeadSeparator ends an object's branch name before a write's suffix. No
// part of the name carries it (Kubernetes names, verbs and slugs have no
// underscore), so the prefix of one object never matches a head of another
// whose name starts with the same characters (sre, sre-eu). It is not "/":
// the branch of an older agent-manager, named like the object, would block
// every ref below it.
const HeadSeparator = "_"

// Head is a write's own head branch: the object's branch name, the separator
// and a random suffix. A new name is cut from the base, never from the
// branch of an earlier pull request.
func Head(object string) string {
	// The suffix is for uniqueness, not secrecy; crypto/rand never fails.
	suffix := make([]byte, 6)
	_, _ = rand.Read(suffix)
	return object + HeadSeparator + hex.EncodeToString(suffix)
}

// PullRequestsOf returns the open pull requests of an object's branch name,
// sorted by number: those on a head of a write (the name, HeadSeparator and
// a suffix), and the one on the name itself, the head an older agent-manager
// opened. The lookup of the name can go once no pull request of an
// agent-manager older than per-write heads is open on an installation
// (giantswarm/agent-manager#385, giantswarm/agent-manager#433).
func PullRequestsOf(ctx context.Context, remote GitHubRemote, repo forge.Repository, object string) ([]forge.PullRequest, error) {
	prs, err := remote.FindPullRequestsByPrefix(ctx, repo, object+HeadSeparator)
	if err != nil {
		return nil, err
	}
	old, has, err := remote.FindPullRequest(ctx, repo, object)
	if err != nil {
		return nil, err
	}
	if has {
		prs = append(prs, old)
		slices.SortFunc(prs, func(a, b forge.PullRequest) int { return cmp.Compare(a.Number, b.Number) })
	}
	return prs, nil
}

// KeepFirst runs after a write opened own, a new pull request of object,
// when its lookup found none open: two writes of the object at almost the
// same time can each open one. The one with the lower number stays. When an
// open pull request of the object has a lower number than own, the write
// closes own (its branch stays, as a refused write's does) and KeepFirst
// returns that one with lost true, and the error of the close, if any. A
// pull request the write did not open is never closed. A failed lookup
// keeps own and logs it on log (slog's default when nil): the write is
// done, and a rare second pull request is the reviewer's to close.
func KeepFirst(ctx context.Context, log *slog.Logger, remote GitHubRemote, repo forge.Repository, object string, own forge.PullRequest) (forge.PullRequest, bool, error) {
	open, err := PullRequestsOf(ctx, remote, repo, object)
	if err != nil {
		if log == nil {
			log = slog.Default()
		}
		log.WarnContext(ctx, "commit mode: the check for a second open pull request of the object failed; this write's pull request stays", "repository", repo.String(), "object", object, "pullRequest", own.URL, "error", err)
		return forge.PullRequest{}, false, nil
	}
	for _, pr := range open {
		if pr.Number < own.Number {
			return pr, true, remote.Close(ctx, own, false)
		}
	}
	return forge.PullRequest{}, false, nil
}

// RaceConflict answers a write that lost KeepFirst to first: what the
// caller does while first is open (next), and that this call opened own at
// the same time and closed it; when the close failed, it names both pull
// requests and asks the caller to close own.
func RaceConflict(what string, first, own forge.PullRequest, closeErr error, next string) error {
	if closeErr != nil {
		return fmt.Errorf("%w: the pull request %s for this %s is open, and this call opened %s for it at the same time; closing %s failed (%v): close %s yourself, then %s", ErrConflict, first.URL, what, own.URL, own.URL, closeErr, own.URL, next)
	}
	return fmt.Errorf("%w: the pull request %s for this %s is open: %s (this call opened %s at the same time and closed it)", ErrConflict, first.URL, what, next, own.URL)
}

// requireOwnFile refuses an agent named like the chart source in commit
// mode: both would be the same file of the directory.
func (s *Service) requireOwnFile(name string) error {
	if name == s.cfg.Compose.ChartName {
		return invalidf("an agent named %q shares its file with the namespace's agent chart source (OCIRepository %s) in commit mode: pick another name", name, name)
	}
	return nil
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
