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
	"net/http"
	"path"
	"slices"
	"strings"

	"github.com/giantswarm/gitops-commit/commit"
	"github.com/giantswarm/gitops-commit/layout"
	"github.com/giantswarm/gitops-commit/provenance"
	"github.com/giantswarm/gitops-commit/target"
	goyaml "go.yaml.in/yaml/v2"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/yaml"
)

// namespaceGVR is the Namespace, which commit mode reads to find the target
// of a new agent when no agent object of the namespace names one.
var namespaceGVR = schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}

// KustomizationNamespaceLabel is the namespace of the Kustomization named by
// KustomizationNameLabel.
const KustomizationNamespaceLabel = target.LabelKustomizeNamespace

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
	commit.Remote
	commit.Reader
	commit.Lister
	commit.HeadReader
	commit.MergedFilesLister
	commit.PrefixFinder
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
// in its inventory (gitops-commit's target.Flux, read as the caller), with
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
// answer refuses, naming that source.
func (s *Service) namespaceLocation(ctx context.Context, st *site, w WriteOptions) (commitLocation, bool, error) {
	return commitTarget(w, func() (commitLocation, error) {
		loc, err := s.namespaceOwner(ctx, st)
		var source sourceRefusalError
		if errors.As(err, &source) {
			return loc, noTargetError{err}
		}
		return loc, err
	})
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
	return contentLocation(org), nil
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
// hr's file (releaseInGit) and the delete that removes it (deleteCommit) find
// their target this one way.
func (s *Service) releaseCommit(ctx context.Context, st *site, hr *unstructured.Unstructured, w WriteOptions) (*agentCommit, error) {
	org, err := s.organizationPath(ctx, st)
	if err != nil {
		return nil, err
	}
	loc, named, err := s.releaseLocation(ctx, st, hr, w)
	if err != nil {
		return nil, err
	}
	if loc, err = s.withKustomization(ctx, st, loc); err != nil {
		return nil, err
	}
	return s.siteCommit(ctx, st, loc, org, named)
}

// releaseInGit is where a write in mode commit of hr, an existing release of
// the site, lands (releaseCommit), and what it starts from: the commit, the
// path of hr's file, and spec.values of that file on the base branch
// (releaseFileValues).
func (s *Service) releaseInGit(ctx context.Context, st *site, hr *unstructured.Unstructured, w WriteOptions) (*agentCommit, string, map[string]any, error) {
	c, err := s.releaseCommit(ctx, st, hr, w)
	if err != nil {
		return nil, "", nil, err
	}
	p, values, err := c.releaseFileValues(ctx, hr)
	if err != nil {
		return nil, "", nil, err
	}
	return c, p, values, nil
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
var readOps = []string{commit.OpStatus, commit.OpHead, commit.OpReadFile, commit.OpListFiles, commit.OpFindPullRequest, commit.OpFindByPrefix, commit.OpMergedFiles}

// GitHubRefusal answers GitHub refusing gh's grant of its provider App
// (gh.App) on an operation of commit mode with what renews it: a 401 asks for
// that grant again, and a 403 names what the App and the person lack, which
// no new grant gives. A 403 on a read names the step and the App's
// permissions.
func GitHubRefusal(gh *GitHubUserAccessToken, auth *commit.AuthError) error {
	switch {
	case auth.Status == http.StatusForbidden && slices.Contains(readOps, auth.Op):
		return fmt.Errorf("%w: GitHub refused the step %q (status %d) for the permissions of the GitHub App %s: the App lacks the permission for this read or is not installed on the repository, which a new sign-in does not change", ErrForbidden, auth.Op, auth.Status, gh.App)
	case auth.Status == http.StatusUnauthorized:
		return &GrantRequiredError{App: gh.App, Reason: fmt.Sprintf("GitHub refused your grant of the GitHub App %s on %s: grant it again in muster (core_auth_login app=%s), then call again", gh.App, auth.Op, gh.App)}
	}
	return fmt.Errorf("%w: GitHub refused %s (status %d) with your grant of the GitHub App %s: the App must be installed on the repository and your account allowed to push to it", ErrForbidden, auth.Op, auth.Status, gh.App)
}

// commitError answers a token GitHub refused with what renews it, a secret
// file the repository cannot encrypt with what it lacks, and an object
// other than a Secret at a secret file's path with how to avoid it.
func commitError(gh *GitHubUserAccessToken, err error) error {
	var auth *commit.AuthError
	if errors.As(err, &auth) {
		return GitHubRefusal(gh, auth)
	}
	var secret *layout.SecretError
	if errors.As(err, &secret) {
		return invalidf("%s: the repository encrypts these paths and %s", strings.Join(secret.Paths, ", "), secret.Reason)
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
func ReadKustomizations(ctx context.Context, r commit.Reader, loc provenance.Location) ([]DirectoryKustomization, error) {
	var found []DirectoryKustomization
	for _, name := range KustomizationFiles {
		p := path.Join(loc.Directory, name)
		raw, err := r.ReadFile(ctx, loc.Repository, loc.Branch, p)
		if errors.Is(err, commit.ErrFileNotFound) {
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
func ContentKustomized(ctx context.Context, r commit.Reader, public provenance.Location) (bool, error) {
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
	if errors.Is(err, commit.ErrFileNotFound) {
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
	p := c.file("HelmRelease", hr.GetName())
	content, err := c.remote.ReadFile(ctx, c.loc.Repository, c.loc.Branch, p)
	if errors.Is(err, commit.ErrFileNotFound) {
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

// releaseFileValues is the path of hr's file on the base branch
// (readReleaseFile) and spec.values of the agent's HelmRelease in it, {}
// when it has none. In mode commit git is the source of an agent's values: a
// write that rewrites the release's file starts from these, not from the
// live release's, which lack a merged change until Flux applies it. A file
// that does not hold hr (decodeReleaseValues) is refused with a conflict
// that names the file (releaseFileRefused). The check runs again on the
// branch that the write commits to (recheckRelease).
func (c *agentCommit) releaseFileValues(ctx context.Context, hr *unstructured.Unstructured) (string, map[string]any, error) {
	const why = "a write in mode commit starts from the values of that file: correct the file in git, then call again"
	p, content, err := c.readReleaseFile(ctx, hr)
	if err != nil {
		return "", nil, err
	}
	values, err := decodeReleaseValues(content, hr, c.loc)
	if err != nil {
		return "", nil, c.releaseFileRefused(p, hr, err, why)
	}
	c.recheckRelease(p, hr, why)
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
		case errors.Is(err, commit.ErrFileNotFound):
			if removed, planned := b.files[p]; b.reused && planned && removed == nil {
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
	case errors.Is(err, commit.ErrFileNotFound):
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
			c.recheck(func(_ context.Context, b branchRead) error { return b.keptAsItIs(p) })
			return fmt.Sprintf("the file of the chart source OCIRepository %s/%s, %s in %s on %s, stays as it is: %v, and agent-manager writes it only while it holds that chart source alone, so that no other object leaves git. The new release renders from the chart source that the namespace has", ns, name, p, c.loc.Repository, c.loc.Branch, refused), nil
		default:
			return "", conflictf("namespace %s has no agent chart source (OCIRepository %s) yet, and its file in agent-manager's directory, %s in %s on %s, does not hold it alone: %v. The new release needs that chart source from git, and agent-manager writes it only into a file that holds it alone, so that no other object leaves git and Flux does not prune it. Move the other objects of the file into a file of their own, then call again; if the file holds the chart source and Flux has not applied it yet, call again once Flux has applied it. Nothing was written", ns, name, p, c.loc.Repository, c.loc.Branch, refused)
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
	if errors.Is(err, commit.ErrFileNotFound) {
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
	case errors.Is(err, commit.ErrFileNotFound):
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

// yamlDocuments counts the YAML documents of content that are not empty. It
// reads them with the YAML parser of sigs.k8s.io/yaml, which decodeObject
// decodes the file's first document with, and it does not change the file's
// bytes. A document that is null, or of comments alone, such as one after a
// trailing "---", is empty, as Kustomize leaves it out.
func yamlDocuments(content []byte) (int, error) {
	dec := goyaml.NewDecoder(bytes.NewReader(content))
	n := 0
	for {
		var doc any
		err := dec.Decode(&doc)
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

// open decides the files against the base (layout.Build) and lands them as
// one pull request as the caller, or reports them on a dry run. Nothing to
// change opens none. object is the agent's branch name (commitBranch). While
// a pull request of it is open, the write adds its commit to that pull
// request, as when every write of the object shared one head; otherwise the
// write cuts a head branch of its own (Head) from the base, so no file of an
// earlier, closed or merged, pull request of the agent rides along.
func (c *agentCommit) open(ctx context.Context, write map[string][]byte, remove []string, object, title, body string, dryRun bool) (*CommitResult, error) {
	change, files, err := c.plan(ctx, write, remove)
	if err != nil {
		return nil, err
	}
	return c.land(ctx, []commit.Change{change}, files, object, title, body, dryRun)
}

// plan decides the files of a write in agent-manager's directory against the
// base (layout.Build). A target path whose kustomization file has another
// name than kustomization.yaml must list agent-manager's directory
// (listedAbove), and agent-manager's directory itself must have no
// kustomization file but a kustomization.yaml (ownKustomization). A write
// that empties the directory keeps the target's path (keepTargetPath), or,
// where that other file lists the directory, the directory itself
// (keepDirectory); where agent-manager's directory has no kustomization.yaml
// to keep, such a write is refused. Both checks run again on the branch
// that the write commits to, and there a target path that lists the
// directory in a kustomization file of another name, where the base does
// not, must fit the plan (listedNow): the plan's change of the target path's
// kustomization.yaml and of agent-manager's own one is made for the base.
// A target path that has a kustomization.yaml there, which the commit does
// not write, must fit what the commit leaves of the directory, whatever
// kustomization file the base has (stillListed): the plan leaves that file
// as it is. It must list the directory while the directory keeps a file,
// and must not list it where the commit removes the directory. A write
// whose plan empties the directory and keeps it with an empty list
// (keepDirectory) fits either. On the base, the target path's
// kustomization.yaml that the commit leaves, the base's or the one that
// the plan writes, must fit the directory as Kustomize reads it, and list a
// directory that keeps a file once (kustomizeAgrees), also on a dry run: an
// unchanged base never gets stillListed's "call again".
func (c *agentCommit) plan(ctx context.Context, write map[string][]byte, remove []string) (commit.Change, []layout.File, error) {
	above, err := c.listedAbove(ctx)
	if err != nil {
		return commit.Change{}, nil, err
	}
	listed := above != ""
	if err := c.ownKustomization(ctx); err != nil {
		return commit.Change{}, nil, err
	}
	plan, err := layout.Build(ctx, c.remote, c.loc.directory(), write, remove)
	if err != nil {
		return commit.Change{}, nil, commitError(c.gh, err)
	}
	emptied := emptiesDirectory(plan, c.loc.directory())
	change := plan.Change()
	// A target path that lists the directory in a file of another name has
	// no kustomization.yaml (OtherKustomization).
	if !listed {
		if err := c.kustomizeAgrees(ctx, change, emptied); err != nil {
			return commit.Change{}, nil, err
		}
	}
	c.recheck(func(ctx context.Context, b branchRead) error {
		again, err := b.listedAbove(ctx)
		if err != nil {
			return err
		}
		switch {
		case again != "" && !listed:
			err = b.listedNow()
		case again == "":
			err = b.stillListed(ctx, listed, emptied)
		}
		if err != nil {
			return err
		}
		return b.ownKustomization(ctx)
	})
	files := plan.Files
	if listed {
		if files, err = c.keepDirectory(ctx, &change, files, above, emptied); err != nil {
			return commit.Change{}, nil, err
		}
	}
	files, err = c.keepTargetPath(ctx, &change, files)
	if err != nil {
		return commit.Change{}, nil, err
	}
	return change, files, nil
}

// land lands changes, the planned changes of one repository and branch, the
// location of c, as one pull request as the caller, or reports files on a
// dry run (open). A dry run reads the base alone. A write commits to the
// head of the object's open pull request, or to a head of its own cut from
// the base, after the file checks of c and of others, the other commits
// whose changes land with c's, run again there (commitOn).
func (c *agentCommit) land(ctx context.Context, changes []commit.Change, files []layout.File, object, title, body string, dryRun bool, others ...*agentCommit) (*CommitResult, error) {
	out := &CommitResult{
		Repository: c.loc.Repository.String(), Base: c.loc.Branch, Directory: c.loc.directory().Path(),
		Kustomization: c.loc.kustomization, Prune: c.loc.prune, Branch: Head(object), Author: c.gh.Login,
		Files: make([]CommitFile, len(files)),
	}
	for i, f := range files {
		out.Files[i] = CommitFile{Path: f.Path, Action: string(f.Action)}
		if dryRun {
			out.Files[i].Content = string(f.Content)
		}
	}
	changes = slices.DeleteFunc(slices.Clone(changes), func(ch commit.Change) bool { return len(ch.Files) == 0 })
	if dryRun || len(changes) == 0 {
		return out, nil
	}
	open, err := PullRequestsOf(ctx, c.remote, c.loc.Repository, object)
	if err != nil {
		return nil, commitError(c.gh, err)
	}
	if len(open) > 0 {
		out.Branch = open[0].Head
	}
	pr, err := c.commitOn(ctx, out.Branch, len(open) > 0, changes, title, body+"\n\nOpened by agent-manager as @"+c.gh.Login+".", others)
	if err != nil {
		return nil, err
	}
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

// commitOn lands changes on branch as one commit, and opens its pull request
// against the base, or finds the one open there: commit.Open for the one
// repository and base of c, with the file checks of c and of others run
// again in between (rechecks). CreateBranch cuts branch from the base, or,
// for reused, the head of the object's open pull request, brings it up to
// date with the base. Head then names one commit of it, which every check
// reads, so the files checked are the ones the commit goes on: a head that
// differs from the base (giantswarm/agent-manager#541), and a base that
// changed after the plan read it and before the cut, are checked as they
// are. A check that refuses commits nothing of the write. A head that is
// behind the base has the base merged into it first, by CreateBranch, also
// when a check then refuses the write: the checks read the commit that the
// write would go on. A branch cut stays without a commit, as when a later
// step fails: the remote deletes no branch, and no later write uses it.
func (c *agentCommit) commitOn(ctx context.Context, branch string, reused bool, changes []commit.Change, title, body string, others []*agentCommit) (commit.PullRequest, error) {
	repo, base := c.loc.Repository, c.loc.Branch
	files := map[string][]byte{}
	for _, ch := range changes {
		if !strings.EqualFold(ch.Location.Repository.String(), repo.String()) || ch.Location.Branch != base {
			return commit.PullRequest{}, commitError(c.gh, fmt.Errorf("%w: %s on %s and %s on %s", commit.ErrConflictingBase, repo, base, ch.Location.Repository, ch.Location.Branch))
		}
		for p, content := range ch.Files {
			if _, dup := files[p]; dup {
				return commit.PullRequest{}, commitError(c.gh, fmt.Errorf("%w: %s %s", commit.ErrDuplicatePath, repo, p))
			}
			files[p] = content
		}
	}
	if err := c.remote.CreateBranch(ctx, repo, branch, base); err != nil {
		return commit.PullRequest{}, commitError(c.gh, err)
	}
	sha, err := c.remote.Head(ctx, repo, branch)
	if err != nil {
		return commit.PullRequest{}, commitError(c.gh, err)
	}
	// A cut branch is the base at the cut: answers name the base.
	named := base
	if reused {
		named = branch
	}
	for _, own := range append([]*agentCommit{c}, others...) {
		b := branchRead{agentCommit: own.at(sha, named), base: base, files: files, reused: reused}
		for _, check := range own.rechecks {
			if err := check(ctx, b); err != nil {
				return commit.PullRequest{}, err
			}
		}
	}
	if err := c.remote.Commit(ctx, repo, branch, title, files); err != nil {
		return commit.PullRequest{}, commitError(c.gh, err)
	}
	pr, err := c.remote.OpenPullRequest(ctx, repo, branch, base, title, body)
	if err != nil {
		return commit.PullRequest{}, commitError(c.gh, err)
	}
	return pr, nil
}

// listedAbove checks the kustomization files of the target's path, the
// directory above agent-manager's, on the branch that c reads: the base, or
// the branch that the write commits to (plan). layout.Build's parent
// step lists agent-manager's directory only in a kustomization.yaml, and
// Flux builds only what a directory's kustomization file lists. So a target
// path whose one kustomization file is a kustomization.yml or a
// Kustomization is refused while that file does not list the directory
// (listsCommitDirectory): Flux would never apply it. When it lists the
// directory, listedAbove returns that file's path and the write goes on:
// Flux applies the directory, and the file stays as it is. The repository's
// root is checked too. A path with a kustomization.yaml alone, or with no
// kustomization file, whose kustomization Flux generates, is not refused,
// and the path returned is empty; one with more than one kustomization file
// is refused (OtherKustomization).
func (c *agentCommit) listedAbove(ctx context.Context) (string, error) {
	found, err := ReadKustomizations(ctx, c.remote, c.loc.Location)
	if err != nil {
		return "", commitError(c.gh, err)
	}
	other, err := OtherKustomization(found, "the target path", c.loc.Location)
	if err != nil || other == nil {
		return "", err
	}
	listed, err := listsCommitDirectory(other.Content)
	if err != nil {
		return "", conflictf("%s in %s does not parse as a kustomization (%v): fix it, or rename it to %s, then call again; nothing was written", other.Path, c.loc.Repository, err, layout.KustomizationFile)
	}
	if listed {
		return other.Path, nil
	}
	return "", conflictf("%s has %s and no %s, and %s does not list agent-manager's directory %s: Flux builds only what it lists, so it would not apply that directory, and agent-manager lists the directory only in a %s. Rename %s to %s, or add %s to its resources, then call again; nothing was written", KustomizedDirectory("the target path", c.loc.Location), other.Path, layout.KustomizationFile, path.Base(other.Path), c.loc.directory().Path(), layout.KustomizationFile, other.Path, layout.KustomizationFile, CommitDirectory)
}

// listedNow refuses a write whose target path lists agent-manager's
// directory in a kustomization file of another name on b, the branch that
// the write commits to, and not on the base (listedAbove), where the plan,
// made against the base, does not fit that file. A plan that writes the
// target path's kustomization.yaml would add a second kustomization file
// beside it, which Kustomize refuses. A plan that removes agent-manager's
// kustomization.yaml with the directory's last file would remove the
// directory that the file lists, and Flux would fail on a path that does
// not exist: keepDirectory keeps it only where the base lists it so. Any
// other plan changes no kustomization of the target path and fits. A target
// path with no kustomization file of another name on b is stillListed's,
// whatever the base has there.
func (b branchRead) listedNow() error {
	var would string
	if content, planned := b.files[path.Join(b.loc.Directory, layout.KustomizationFile)]; planned && content != nil {
		would = "add a " + layout.KustomizationFile + " beside it, which Kustomize refuses"
	} else if content, planned := b.files[path.Join(b.loc.directory().Path(), layout.KustomizationFile)]; planned && content == nil {
		would = "remove " + listedGone
	} else {
		return nil
	}
	what := KustomizedDirectory("the target path", b.loc.Location)
	if b.reused {
		return conflictf("%s has a kustomization file of another name that lists agent-manager's directory on %s, the head of the open pull request that this write adds to, and none on the base branch %s, which agent-manager plans the write against: on that head the write would %s. Make the two branches agree, then call again; nothing was written", what, b.branchName(), b.base, would)
	}
	return conflictf("%s has a kustomization file of another name that lists agent-manager's directory on %s now, and had none when agent-manager planned this write: the write would %s. Call again; nothing was written", what, b.base, would)
}

// listedGone is what a write that removes agent-manager's directory does
// where a kustomization file of the target path still lists it.
const listedGone = "agent-manager's directory, which it lists, so Flux would fail on a path that does not exist"

// stillListed refuses a write whose target path has a kustomization.yaml on
// b, the branch that the write commits to, that does not fit what the
// commit leaves of agent-manager's directory (fitsDirectory), where the
// commit does not write that file, whatever kustomization file the base has
// there; listedAbove found none of another name on b. layout.Build's parent
// step changes the target path's kustomization.yaml only where the base's must
// gain or lose the directory's entry, so a plan that leaves it was made for
// a base that fits. Where the directory keeps a file, that base lists the
// directory there, or in a file of another name (otherName), or has no
// kustomization file there, and a branch whose kustomization.yaml does not
// list it is refused: after the merge Flux would not apply the directory.
// Where the plan empties the directory (emptied, emptiesDirectory) and the
// commit removes it, that base does not list it there, and a branch whose
// kustomization.yaml lists it is refused: after the merge Flux would fail on
// a directory that does not exist and prune nothing, the agent's release
// included (listedNow's refusal, for a kustomization.yaml). Where the
// emptied directory stays with a kustomization.yaml, Flux builds it whether
// the file lists it or not: the commit keeps it with an empty list
// (keepDirectory), or b has one there where the base has none, and the
// commit, planned against the base, leaves it as it is, while that one lists
// no file that the commit removes (keepsOwnKustomization). A person can
// change the head of an open pull request so; a cut branch has a base that changed
// after the plan read it, for example by the merge of the delete of the
// directory's last agent, and a call again plans the write against the file
// as it is now, where layout.Build adds or takes out the directory's entry.
// A branch with no kustomization file there fits every plan: Flux generates
// the path's kustomization from every file and directory in it.
func (b branchRead) stillListed(ctx context.Context, otherName, emptied bool) error {
	p := path.Join(b.loc.Directory, layout.KustomizationFile)
	if _, planned := b.files[p]; planned {
		return nil
	}
	if emptied {
		own := path.Join(b.loc.directory().Path(), layout.KustomizationFile)
		kept, planned := b.files[own]
		if planned && kept != nil {
			return nil
		}
		if !planned {
			if stays, err := b.keepsOwnKustomization(ctx, own); err != nil || stays {
				return err
			}
		}
	}
	content, err := b.remote.ReadFile(ctx, b.loc.Repository, b.loc.Branch, p)
	switch {
	case errors.Is(err, commit.ErrFileNotFound):
		return nil
	case err != nil:
		return commitError(b.gh, err)
	}
	if fitsDirectory(content, emptied) {
		return nil
	}
	what := KustomizedDirectory("the target path", b.loc.Location)
	dir := b.loc.directory().Path()
	lists := "does not list"
	if emptied {
		lists = "lists"
	}
	if b.reused {
		planned := fmt.Sprintf("the write, planned against the base branch %s, leaves that %s as it is", b.base, layout.KustomizationFile)
		if otherName {
			planned = fmt.Sprintf("lists the directory in a kustomization file of another name on the base branch %s, which agent-manager plans the write against: the write leaves that %s as it is", b.base, layout.KustomizationFile)
		}
		then, fix := ", so Flux would not apply the directory", "Add "+CommitDirectory+" to its resources"
		if emptied {
			then, fix = " and removes "+listedGone, "Take "+CommitDirectory+" out of it"
		}
		return conflictf("%s has a %s that %s agent-manager's directory %s on %s, the head of the open pull request that this write adds to, and %s%s. %s, or make the two branches agree, then call again; nothing was written", what, layout.KustomizationFile, lists, dir, b.branchName(), planned, then, fix)
	}
	planned := fmt.Sprintf("this write, planned before that, would leave that %s as it is", layout.KustomizationFile)
	if otherName {
		planned = fmt.Sprintf("listed the directory in a kustomization file of another name when agent-manager planned this write: the write would leave that %s as it is", layout.KustomizationFile)
	}
	then := ", so Flux would not apply the directory"
	if emptied {
		then = " and remove " + listedGone
	}
	return conflictf("%s has a %s that %s agent-manager's directory %s on %s now, and %s%s. Call again; nothing was written", what, layout.KustomizationFile, lists, dir, b.base, planned, then)
}

// keepsOwnKustomization reports whether b, the branch that a write whose
// plan empties agent-manager's directory commits to, has own, the
// directory's kustomization.yaml, which the commit, planned against a base
// without it, leaves as it is: the directory then stays. own must list no
// file that the commit removes, as Kustomize reads it (kustomizeResources),
// or the write is refused: after the merge Kustomize would fail on a file
// that does not exist when it builds the directory, and Flux would then
// apply and prune nothing of the target path. The refusal holds whatever
// the target path's kustomization.yaml lists: one that does not list the
// directory leaves the stale entries unbuilt, but that state is rare and
// its way out is one edit, so no second rule tells it apart. A file that
// does not parse lists nothing: Flux cannot build it either. On the head of
// an open pull request the conflict names the head; a cut branch has a base
// that gained own after the plan read it, and a call again plans the write
// against it, where layout.Build removes own with the files it lists.
func (b branchRead) keepsOwnKustomization(ctx context.Context, own string) (bool, error) {
	content, err := b.remote.ReadFile(ctx, b.loc.Repository, b.loc.Branch, own)
	switch {
	case errors.Is(err, commit.ErrFileNotFound):
		return false, nil
	case err != nil:
		return false, commitError(b.gh, err)
	}
	entries, err := kustomizeResources(content)
	if err != nil {
		return true, nil
	}
	dir := b.loc.directory().Path()
	var gone []string
	for _, e := range entries {
		if kept, planned := b.files[path.Join(dir, e)]; planned && kept == nil {
			gone = append(gone, e)
		}
	}
	if len(gone) == 0 {
		return true, nil
	}
	loc := b.loc.Location
	loc.Directory = dir
	what, lists := KustomizedDirectory("agent-manager's directory", loc), strings.Join(gone, ", ")
	if b.reused {
		return false, conflictf("%s has a %s that lists %s on %s, the head of the open pull request that this write adds to, and the write, planned against the base branch %s, removes them and leaves that %s as it is, so Flux would fail on files that do not exist when it builds the directory. Take them out of it, or make the two branches agree, then call again; nothing was written", what, layout.KustomizationFile, lists, b.branchName(), b.base, layout.KustomizationFile)
	}
	return false, conflictf("%s has a %s that lists %s on %s now, and this write, planned before that, would remove them and leave that %s as it is, so Flux would fail on files that do not exist when it builds the directory. Call again; nothing was written", what, layout.KustomizationFile, lists, b.base, layout.KustomizationFile)
}

// kustomizeAgrees refuses a write whose plan leaves the target path's
// kustomization.yaml on the base, the branch that c reads, so that it does
// not fit what the commit leaves of agent-manager's directory as Kustomize
// reads it (fitsDirectory): the base's file where the plan leaves it as it
// is, and the file that the plan writes where it writes one.
// layout.Build's parent step reads and edits the file's first resources key
// and an entry agent-manager or ./agent-manager/; Kustomize reads the last
// resources key, the bases and every form of the entry. So where the
// directory keeps a file, the parent step can find an entry that Kustomize
// does not read, and leave the file, or add the entry to a key that
// Kustomize does not read; and where the plan empties the directory
// (emptied), Kustomize can read an entry that the parent step does not take
// out. After the merge Flux would not apply the directory, or fail on a
// path that does not exist. A branch cut from an unchanged base holds the
// same file, and stillListed would refuse it with "call again", which plans
// the same write; stillListed does not check a file that the commit writes.
// So the base is refused here, also on a dry run, with what to change in
// the file. Where the directory keeps a file, a file that fits must list it
// once (commitDirectoryEntries): Kustomize refuses to add the directory's
// objects twice, so Flux would apply nothing of the target path. The parent
// step adds the entry to the first resources key also where the bases or
// another form list it (giantswarm/agent-manager#584 item 4), and a base can
// list it twice already; neither changes by a call again, so the answer asks
// to list agent-manager once, under resources. A base without the file, where
// the plan writes none, is not refused. plan calls it only where the target
// path lists no directory in a file of another name, so the plan removes the
// directory whenever it empties it.
func (c *agentCommit) kustomizeAgrees(ctx context.Context, change commit.Change, emptied bool) error {
	p := path.Join(c.loc.Directory, layout.KustomizationFile)
	content, written := change.Files[p]
	switch {
	case written && content == nil:
		// The plan removes the file: Flux then generates the path's
		// kustomization, as for a base without one.
		return nil
	case !written:
		var err error
		content, err = c.remote.ReadFile(ctx, c.loc.Repository, c.loc.Branch, p)
		switch {
		case errors.Is(err, commit.ErrFileNotFound):
			return nil
		case err != nil:
			return commitError(c.gh, err)
		}
	}
	dir := c.loc.directory().Path()
	if fitsDirectory(content, emptied) {
		// Where the plan removes the directory, a file that fits lists none.
		if n, _ := commitDirectoryEntries(content); n > 1 {
			how := fmt.Sprintf("lists agent-manager's directory %s more than once as Kustomize reads it, and this write would leave that file as it is", dir)
			if written {
				how = fmt.Sprintf("lists agent-manager's directory %s in a key or a form that agent-manager does not read, and this write would add %s to that file's first resources key: agent-manager reads only that key and an entry %s or ./%s/, and Kustomize also reads a later resources key, the bases and other forms of the entry", dir, CommitDirectory, CommitDirectory, CommitDirectory)
			}
			return conflictf("%s in %s on %s %s. Kustomize refuses to add the directory's objects twice and builds nothing of the target path, so Flux would apply nothing of it. List %s once in %s, under resources as %s or ./%s/, and take out every other entry of it, in the bases too, then call again; nothing was written", p, c.loc.Repository, c.loc.Branch, how, CommitDirectory, p, CommitDirectory, CommitDirectory)
		}
		return nil
	}
	// A plan that writes the file adds the entry to its first resources key
	// where the directory keeps a file: one key is enough, and the directory
	// may not exist on the base yet, as for the first create of the path.
	leaves, keep := "leave that file as it is", "Keep one resources key that lists "+CommitDirectory+", then call again"
	if written {
		leaves, keep = "change only that file's first resources key", "Keep one resources key, then call again: agent-manager then lists its directory there"
	}
	if emptied {
		return conflictf("%s in %s on %s lists agent-manager's directory %s as Kustomize reads it, and this write would %s and remove %s: agent-manager takes the directory out only of the first resources key, as %s or ./%s/, and Kustomize also reads a later resources key, the bases and other forms of the entry. Take %s out of %s, then call again; nothing was written", p, c.loc.Repository, c.loc.Branch, dir, leaves, listedGone, CommitDirectory, CommitDirectory, CommitDirectory, p)
	}
	return conflictf("%s in %s on %s does not list agent-manager's directory %s as Kustomize reads it, and this write would %s, so Flux would not apply the directory: agent-manager reads only the first resources key, and Kustomize reads the last. %s; nothing was written", p, c.loc.Repository, c.loc.Branch, dir, leaves, keep)
}

// fitsDirectory reports whether content, the target path's
// kustomization.yaml that a commit leaves (as it is, or as the plan writes
// it), fits what the commit leaves of agent-manager's directory, as
// Kustomize reads the file (listsCommitDirectory): it lists the directory
// while the directory keeps a file, and does not list it
// where the commit removes the directory (removed). A file that does not
// parse lists nothing: Flux cannot build it either.
func fitsDirectory(content []byte, removed bool) bool {
	listed, err := listsCommitDirectory(content)
	return (err == nil && listed) != removed
}

// emptiesDirectory reports whether plan, layout.Build's plan for dir, leaves
// dir without a file to list: layout.Build plans dir's kustomization.yaml
// (added, updated or unchanged) while dir keeps a file, and otherwise removes
// it, or plans none where the base has none. Read it before keepDirectory,
// which keeps that kustomization.yaml with an empty list.
func emptiesDirectory(plan *layout.Plan, dir layout.Directory) bool {
	own := path.Join(dir.Path(), layout.KustomizationFile)
	return !slices.ContainsFunc(plan.Files, func(f layout.File) bool { return f.Path == own && f.Action != layout.Remove })
}

// listsCommitDirectory reports whether content, a kustomization file, lists
// agent-manager's directory (commitDirectoryEntries).
func listsCommitDirectory(content []byte) (bool, error) {
	n, err := commitDirectoryEntries(content)
	return n > 0, err
}

// commitDirectoryEntries counts the entries of content, a kustomization file,
// that Kustomize builds (kustomizeResources) and that name agent-manager's
// directory, in any form: agent-manager, ./agent-manager and agent-manager/
// are one directory.
func commitDirectoryEntries(content []byte) (int, error) {
	entries, err := kustomizeResources(content)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, r := range entries {
		if path.Clean(r) == CommitDirectory {
			n++
		}
	}
	return n, nil
}

// kustomizeResources are the entries of content, a kustomization file, that
// Kustomize builds: its resources, and its bases, which Kustomize adds to
// the resources (FixKustomization). It reads the file as Kustomize reads it
// (sigs.k8s.io/yaml): aliases resolve, and of two keys of one name the last
// counts.
func kustomizeResources(content []byte) ([]string, error) {
	var kustomization struct {
		Resources []string `json:"resources"`
		Bases     []string `json:"bases"`
	}
	if err := yaml.Unmarshal(content, &kustomization); err != nil {
		return nil, err
	}
	return slices.Concat(kustomization.Resources, kustomization.Bases), nil
}

// ownKustomization refuses a write while agent-manager's directory has a
// kustomization file other than a kustomization.yaml, or more than one
// (OtherKustomization): layout.Build reads and writes the directory's
// kustomization.yaml only, so it would add one beside the other file, and
// Kustomize refuses a directory with two.
func (c *agentCommit) ownKustomization(ctx context.Context) error {
	own := c.loc.Location
	own.Directory = c.loc.directory().Path()
	found, err := ReadKustomizations(ctx, c.remote, own)
	if err != nil {
		return commitError(c.gh, err)
	}
	other, err := OtherKustomization(found, "agent-manager's directory", own)
	if err != nil || other == nil {
		return err
	}
	return conflictf("%s has %s and no %s: agent-manager lists its files only in a %s, and would add one beside %s, which Kustomize refuses. Rename %s to %s, then call again; nothing was written", KustomizedDirectory("agent-manager's directory", own), other.Path, layout.KustomizationFile, layout.KustomizationFile, path.Base(other.Path), other.Path, layout.KustomizationFile)
}

// keepDirectory keeps agent-manager's kustomization.yaml in change, the plan
// layout.Build made for agent-manager's directory, with an empty list when
// the plan removes it with the directory's last file, and returns files, the
// plan's files, with it as updated. listedAbove calls for it: the target
// path's kustomization file of another name, listedIn, lists the directory,
// and no write changes that file, so Flux would fail on a directory that
// does not exist before it prunes the agent's release. Kustomize builds an
// empty list as nothing. Where the plan empties the directory (emptied) and
// the base has no kustomization.yaml there for it to keep, the write is
// refused, also on a dry run, naming listedIn: Kustomize builds a directory
// that a kustomization file lists only from the directory's own
// kustomization file, so Flux cannot build that path now either, and
// agent-manager creates no kustomization.yaml that the person did not
// write. layout.Build counts the directory as emptied wherever it has no
// kustomization.yaml and the write writes nothing there, whatever other
// files it holds. The way out is to add the directory's kustomization.yaml,
// which lets Kustomize build the path again. Taking agent-manager out of
// listedIn is not one: listedAbove then refuses every write, and Flux
// prunes the directory's other agents.
func (c *agentCommit) keepDirectory(ctx context.Context, change *commit.Change, files []layout.File, listedIn string, emptied bool) ([]layout.File, error) {
	own := path.Join(c.loc.directory().Path(), layout.KustomizationFile)
	content, present := change.Files[own]
	switch {
	case emptied && !present:
		dir := c.loc.directory().Path()
		return nil, conflictf("%s in %s on %s lists agent-manager's directory %s, which has no %s, and this write removes files of that directory: agent-manager keeps the directory after its last file only with an empty %s, and Kustomize builds a directory that a kustomization file lists only from the directory's own kustomization file. Add a %s to %s that lists its files, then call again; nothing was written", listedIn, c.loc.Repository, c.loc.Branch, dir, layout.KustomizationFile, layout.KustomizationFile, layout.KustomizationFile, dir)
	case !present || content != nil:
		return files, nil
	}
	old, err := c.remote.ReadFile(ctx, c.loc.Repository, c.loc.Branch, own)
	if err != nil {
		return nil, commitError(c.gh, err)
	}
	empty, err := layout.WithResources(old, []string{})
	if err != nil {
		return nil, commitError(c.gh, err)
	}
	change.Files[own] = empty
	files = slices.Clone(files)
	for i := range files {
		if files[i].Path == own {
			files[i] = layout.File{Path: own, Action: layout.Update, Content: empty}
		}
	}
	return files, nil
}

// keepTargetPath adds KeepFile to change, the plan layout.Build made for
// agent-manager's directory, and returns files, the plan's files, with it.
// It does so when the plan empties the directory (it removes the directory's
// kustomization.yaml with its last file) and the base branch carries neither
// a kustomization.yaml nor KeepFile in the target's path, the directory
// above: Flux generates that path's kustomization, and the merge could
// otherwise remove the path, so the Kustomization that builds it would fail
// before it prunes the agent's release. This holds for every target: an
// organization's content path or its public path, the path of the
// Kustomization that applies the agent, and a path the caller names. A path with a kustomization.yaml
// stays: layout.Build takes agent-manager out of its list. So does the
// repository's root, a target with no directory, which no merge removes. A
// path whose kustomization file of another name lists the directory keeps
// the directory instead (keepDirectory), so the plan does not empty it. The
// organization tools keep a content path the same way (organizations'
// leaveToFlux).
func (c *agentCommit) keepTargetPath(ctx context.Context, change *commit.Change, files []layout.File) ([]layout.File, error) {
	own := path.Join(c.loc.directory().Path(), layout.KustomizationFile)
	if c.loc.Directory == "" || !slices.ContainsFunc(files, func(f layout.File) bool { return f.Path == own && f.Action == layout.Remove }) {
		return files, nil
	}
	marker := path.Join(c.loc.Directory, KeepFile)
	for _, p := range []string{path.Join(c.loc.Directory, layout.KustomizationFile), marker} {
		if has, err := c.exists(ctx, p); err != nil || has {
			return files, err
		}
	}
	content := []byte(KeepContent)
	change.Files[marker] = content
	return append(files, layout.File{Path: marker, Action: layout.Add, Content: content}), nil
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
func PullRequestsOf(ctx context.Context, remote GitHubRemote, repo commit.Repository, object string) ([]commit.PullRequest, error) {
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
		slices.SortFunc(prs, func(a, b commit.PullRequest) int { return cmp.Compare(a.Number, b.Number) })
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
func KeepFirst(ctx context.Context, log *slog.Logger, remote GitHubRemote, repo commit.Repository, object string, own commit.PullRequest) (commit.PullRequest, bool, error) {
	open, err := PullRequestsOf(ctx, remote, repo, object)
	if err != nil {
		if log == nil {
			log = slog.Default()
		}
		log.WarnContext(ctx, "commit mode: the check for a second open pull request of the object failed; this write's pull request stays", "repository", repo.String(), "object", object, "pullRequest", own.URL, "error", err)
		return commit.PullRequest{}, false, nil
	}
	for _, pr := range open {
		if pr.Number < own.Number {
			return pr, true, remote.Close(ctx, own, false)
		}
	}
	return commit.PullRequest{}, false, nil
}

// RaceConflict answers a write that lost KeepFirst to first: what the
// caller does while first is open (next), and that this call opened own at
// the same time and closed it; when the close failed, it names both pull
// requests and asks the caller to close own.
func RaceConflict(what string, first, own commit.PullRequest, closeErr error, next string) error {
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
