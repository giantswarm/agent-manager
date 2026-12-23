package organizations

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"path"
	"slices"
	"strings"

	apov1alpha1 "github.com/giantswarm/agent-platform-operator/api/v1alpha1"
	"github.com/giantswarm/gitops-commit/forge"
	"github.com/giantswarm/gitops-commit/layout"
	"github.com/giantswarm/gitops-commit/provenance"
	orgv1alpha1 "github.com/giantswarm/organization-operator/api/v1alpha1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/giantswarm/agent-manager/internal/agents"
)

// Commit mode writes an organization into the installation's repository
// instead of live (epic giantswarm/giantswarm#38891, slice
// giantswarm/agent-manager#292). The layout:
//
//   - the Organization object is one file in the objects path,
//     <objects>/<name>.yaml, which the installation's Kustomization applies
//     (deletionPolicy: Orphan); the
//     file carries kustomize.toolkit.fluxcd.io/prune: disabled, so a file
//     that leaves git never erases the organization;
//   - its contents (members, models, connectors, egress policies and their
//     credential Secrets) are one file per object in its content path,
//     <content prefix>/<name>, which the organization's own Flux
//     Kustomization applies into the organization namespace
//     (agent-platform-operator's --organization-path);
//   - its public path, <content prefix>/<name>/public, holds the objects of
//     its public namespace as the content path holds those of the
//     organization namespace, and is applied by the Kustomization of its
//     public namespace, public-agents-<name>; the content path's
//     kustomization.yaml never lists public, so the organization's own
//     Kustomization never applies the public files;
//   - a Secret is one file of its own named by gitops-commit's secret-file
//     convention (<name>-secret.enc.yaml), encrypted for the recipients of
//     the repository's .sops.yaml and refused when no creation rule covers
//     its path; no other path ever carries a Secret.
//
// Every commit is dry-run live as the caller first, so a change the caller
// could not apply is refused before a pull request exists.
const (
	// DeletePullRequestAnnotation is set on the live object, as the caller,
	// when commit mode opens the pull request that removes the object's
	// file: agent-platform-operator reports the organization
	// AgentPlatformOrphaned with reason DeleteMerged instead of MissingFromGit
	// once it merged.
	DeletePullRequestAnnotation = apov1alpha1.DeletePullRequestAnnotation
	// PruneDisabled is the value of PruneAnnotation on the object's file:
	// Flux never prunes it.
	PruneDisabled = "disabled"
	// DefaultContentPrefix is agent-platform-operator's default
	// --organization-path without its {name}.
	DefaultContentPrefix = "agent-platform/organizations"
	// commitBranchPrefix starts every head branch agent-manager opens.
	commitBranchPrefix = "agent-manager"

	kindSecret      = "Secret"
	kindRoleBinding = "RoleBinding"
)

// GitHubRemote is what commit mode needs of GitHub, acting as the person:
// the agent tools' remote, whose listing removes a content path.
type GitHubRemote = agents.GitHubRemote

// RemoteFor builds the GitHub remote from the person's App user token.
type RemoteFor = agents.RemoteFor

// CommitConfig is where commit mode writes an installation's organizations.
type CommitConfig struct {
	PlatformModelsPath string
	User               func(context.Context) (*agents.GitHubUserAccessToken, error)
	// GitHub builds the caller's remote.
	GitHub RemoteFor
	// Objects is the installation's repository, its branch, and the
	// directory that holds the organization objects' files.
	Objects provenance.Location
	// ContentPrefix is the repository-relative directory of the content
	// paths, <ContentPrefix>/<name>.
	ContentPrefix string
}

// NewCommitConfig checks commit mode's configuration: repository as
// owner/name, the branch, the objects path and the content prefix, both
// repository-relative directories, neither inside the other, so the
// installation's Kustomization never applies an organization's contents.
func NewCommitConfig(gh RemoteFor, repository, branch, objectsPath, contentPrefix string) (*CommitConfig, error) {
	if gh == nil {
		return nil, errors.New("commit mode for organizations needs GitHub App user authorization through a pinned registration or token exchange")
	}
	objects, err := provenance.Explicit(repository, branch, objectsPath)
	if err != nil {
		return nil, fmt.Errorf("organizations repository: %w", err)
	}
	content, err := provenance.Explicit(repository, branch, orDefault(contentPrefix, DefaultContentPrefix))
	if err != nil {
		return nil, fmt.Errorf("organizations content prefix: %w", err)
	}
	if objects.Directory == "" || content.Directory == "" {
		return nil, errors.New("the organizations objects path and content prefix are directories below the repository root")
	}
	if within(objects.Directory, content.Directory) || within(content.Directory, objects.Directory) {
		return nil, fmt.Errorf("the organizations objects path %s and content prefix %s must not contain each other: the installation's Kustomization would apply an organization's contents", objects.Directory, content.Directory)
	}
	return &CommitConfig{GitHub: gh, Objects: objects, ContentPrefix: content.Directory}, nil
}

func within(dir, p string) bool { return p == dir || strings.HasPrefix(p, dir+"/") }

// CommitResult is the pull request a write in commit mode opened, or, dry
// run, would open, in the installation's repository.
type CommitResult struct {
	// Repository is owner/name, Base the branch the change goes to.
	Repository string `json:"repository"`
	Base       string `json:"base"`
	// Branch is the pull request's head branch.
	Branch string              `json:"branch"`
	Files  []agents.CommitFile `json:"files"`
	// PullRequest is the URL of the pull request opened as the caller,
	// empty on a dry run and when nothing changes.
	PullRequest string `json:"pullRequest,omitempty"`
	Number      int    `json:"number,omitempty"`
	// Author is the GitHub login the pull request is opened as.
	Author string `json:"author,omitempty"`
	// Review says who reviews the pull request: the platform team, by the
	// repository's CODEOWNERS for the organization paths.
	Review string `json:"review,omitempty"`
	// LiveSteps are what the merge alone does not do.
	LiveSteps []string `json:"liveSteps,omitempty"`
	// Unchanged: git carries the change already, so no pull request was
	// opened.
	Unchanged bool `json:"unchanged,omitempty"`
}

// reviewNote is what every organization pull request says about its review.
const reviewNote = "the platform team reviews it: the repository's CODEOWNERS names them for the organization paths, and an organization's admin cannot approve it alone"

// mode checks a write's mode against what this installation offers.
func (s *Service) mode(m string) (string, error) {
	switch m {
	case "", agents.ModeApply:
		return agents.ModeApply, nil
	case agents.ModeCommit:
		if s.cfg.Commit == nil {
			return "", fmt.Errorf("%w: mode commit is not configured for organizations on this installation (no organizations repository): use mode apply", agents.ErrUnsupported)
		}
		return agents.ModeCommit, nil
	}
	return "", invalidf("mode %q: want %s or %s", m, agents.ModeApply, agents.ModeCommit)
}

// orgCommit is one write in commit mode: where it goes and as whom.
type orgCommit struct {
	cfg    *CommitConfig
	remote GitHubRemote
	gh     *agents.GitHubUserAccessToken
	log    *slog.Logger
}

func (s *Service) newCommit(ctx context.Context) (*orgCommit, error) {
	if s.cfg.Commit.User == nil {
		return nil, fmt.Errorf("%w: commit mode needs the GitHub grant exchange (github.tokenExchange), which this server is not configured with", agents.ErrUnsupported)
	}
	gh, err := s.cfg.Commit.User(ctx)
	if err != nil {
		return nil, err
	}
	if gh == nil || gh.Token == "" {
		return nil, errors.New("the GitHub grant exchange returned no grant")
	}
	remote, err := s.cfg.Commit.GitHub(gh.Token)
	if err != nil {
		return nil, commitError(gh, err)
	}
	return &orgCommit{cfg: s.cfg.Commit, remote: remote, gh: gh, log: s.log}, nil
}

// commitError answers a token GitHub refused with what renews it, a
// secret file the repository cannot encrypt with what it lacks, and an
// object other than a Secret at a secret file's path with how to avoid it.
func commitError(gh *agents.GitHubUserAccessToken, err error) error {
	var auth *forge.AuthError
	if errors.As(err, &auth) {
		return agents.GitHubRefusal(gh, auth)
	}
	var secret *layout.SecretError
	if errors.As(err, &secret) {
		return invalidf("%s: the repository encrypts these paths and %s; a Secret is never committed in plaintext: add a creation rule for the organization paths to its .sops.yaml (docs/organizations-commit-mode.md)", strings.Join(secret.Paths, ", "), secret.Reason)
	}
	if errors.Is(err, layout.ErrNotSecret) {
		return invalidf("%v: gitops-commit would encrypt the file once and never update it: pick another name, or narrow the creation rule to the -secret.enc.yaml files", err)
	}
	return fmt.Errorf("commit: %w", err)
}

// objectDir is the directory of the organization objects.
func (c *orgCommit) objectDir() layout.Directory { return c.cfg.objectDir() }

// objectFile is the file of the organization name.
func (c *orgCommit) objectFile(name string) string { return c.cfg.objectFile(name) }

// objectDir is the objects path as a layout directory: its own
// kustomization.yaml lists the organizations' files.
func (c *CommitConfig) objectDir() layout.Directory {
	loc := c.Objects
	loc.Directory = path.Dir(c.Objects.Directory)
	return layout.Directory{Location: loc, Name: path.Base(c.Objects.Directory)}
}

func (c *CommitConfig) objectFile(name string) string {
	return path.Join(c.Objects.Directory, name+".yaml")
}

// contentDir is the content path of the organization name.
func (c *orgCommit) contentDir(name string) layout.Directory { return c.cfg.contentDir(name) }

// contentDir is the content path of the organization name,
// <ContentPrefix>/<name> in the installation's repository and branch.
func (c *CommitConfig) contentDir(name string) layout.Directory {
	loc := c.Objects
	loc.Directory = c.ContentPrefix
	return layout.Directory{Location: loc, Name: name}
}

// publicPath is the public path of the organization name,
// <ContentPrefix>/<name>/public: the directory of its public namespace's
// objects, which agent-platform-operator's Kustomization public-agents-<name>
// applies into that namespace.
func (c *CommitConfig) publicPath(name string) layout.Directory {
	content := c.contentDir(name)
	loc := content.Location
	loc.Directory = content.Path()
	return layout.Directory{Location: loc, Name: publicDir}
}

// ContentLocation is where commit mode writes the contents of the namespace
// ns of an organization: the installation's repository, its branch and the
// organization's content path, or for its public namespace the public path,
// as the organization tools write them, with the Flux labels of the
// Namespace, read with agent-manager's ServiceAccount. ok is false without
// the organizations commit mode, and for a namespace that is no organization
// namespace or does not name its organization; the answer is then Unnamed
// for an organization namespace whose organization label is empty, with the
// organizations commit mode, so that a refusal names the label and not a
// missing mode. The agent tools write the namespace's first agent there
// (agents.Config.OrganizationContent).
func (s *Service) ContentLocation(ctx context.Context, ns string) (agents.OrganizationNamespace, bool, error) {
	if s.cfg.Commit == nil || s.cfg.Namespaces == nil {
		return agents.OrganizationNamespace{}, false, nil
	}
	org, ok, err := s.cfg.Namespaces.Get(ctx, ns)
	if err != nil || !ok {
		return agents.OrganizationNamespace{}, false, err
	}
	if org.Organization == "" {
		return agents.OrganizationNamespace{Unnamed: true}, false, nil
	}
	dir := s.cfg.Commit.contentDir(org.Organization)
	if org.Public {
		dir = s.cfg.Commit.publicPath(org.Organization)
	}
	loc := dir.Location
	loc.Directory = dir.Path()
	return agents.OrganizationNamespace{Content: loc, Public: org.Public, NamespaceLabels: org.fluxLabels}, true, nil
}

// contentFile is an object's file in a content path: a Secret in a secret
// file of its own (<name>-secret.enc.yaml), every other kind
// <kind>-<name>.yaml, so two kinds never share a file.
func contentFile(dir layout.Directory, kind, name string) string {
	if kind == kindSecret {
		return dir.ObjectFile(kindSecret, name)
	}
	return path.Join(dir.Path(), strings.ToLower(kind)+"-"+name+".yaml")
}

// segment refuses a name that is not one path segment; the API server's dry
// run refuses it too, this keeps it out of a path before.
func segment(what, name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\") {
		return invalidf("%s %q is not a valid name", what, name)
	}
	return nil
}

// read reads and parses a file of the base branch; nil when it does not
// carry it.
func (c *orgCommit) read(ctx context.Context, p string) (*unstructured.Unstructured, error) {
	return c.readAt(ctx, c.cfg.Objects.Branch, p)
}

func (c *orgCommit) readAt(ctx context.Context, ref, p string) (*unstructured.Unstructured, error) {
	raw, err := c.remote.ReadFile(ctx, c.cfg.Objects.Repository, ref, p)
	if errors.Is(err, forge.ErrFileNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, commitError(c.gh, err)
	}
	return c.parseObject(p, raw)
}

func (c *orgCommit) parseObject(p string, raw []byte) (*unstructured.Unstructured, error) {
	obj := map[string]any{}
	if err := yaml.Unmarshal(raw, &obj); err != nil {
		return nil, fmt.Errorf("%w: %s in %s does not parse as one object: %v", agents.ErrConflict, p, c.cfg.Objects.Repository, err)
	}
	return &unstructured.Unstructured{Object: obj}, nil
}

// exists reports whether the base branch carries p.
func (c *orgCommit) exists(ctx context.Context, p string) (bool, error) {
	return c.existsAt(ctx, c.cfg.Objects.Branch, p)
}

// existsAt reports whether ref, a branch or a commit, carries p.
func (c *orgCommit) existsAt(ctx context.Context, ref, p string) (bool, error) {
	_, err := c.remote.ReadFile(ctx, c.cfg.Objects.Repository, ref, p)
	if errors.Is(err, forge.ErrFileNotFound) {
		return false, nil
	}
	if err != nil {
		return false, commitError(c.gh, err)
	}
	return true, nil
}

// list lists every file under dir on the base branch.
func (c *orgCommit) list(ctx context.Context, dir string) ([]string, error) {
	return c.listAt(ctx, c.cfg.Objects.Branch, dir)
}

func (c *orgCommit) listAt(ctx context.Context, ref, dir string) ([]string, error) {
	files, err := c.remote.ListFiles(ctx, c.cfg.Objects.Repository, ref, dir)
	if err != nil {
		return nil, commitError(c.gh, err)
	}
	return files, nil
}

// fileChange is what one pull request changes in one directory.
type fileChange struct {
	dir     layout.Directory
	write   map[string][]byte
	remove  []string
	replace []string
	// encrypted are Secret files of write that arrive encrypted and replace
	// the base's (layout.Encrypted).
	encrypted []string
	// drop are files removed beside layout.Build: the kustomization.yaml
	// files of the directory's subdirectories, which Build does not take.
	drop []string
	// create are files the change creates: each must still be absent on the
	// pull request's branch once it is cut from the base.
	create []string
	// update are the files the change updates, which the write read on the
	// base (contentWriter.source, gitObject), each with the object it holds,
	// as the refusal names it (notFromFile): each must still be on the pull
	// request's branch once it is cut from the base.
	update map[string]string
	// add are files added beside layout.Build, which takes object files
	// only: the empty kustomization.yaml of a new content path and of its
	// public path. Build's parent step does not run for them, so the
	// kustomization.yaml above an added one does not list its directory.
	add map[string][]byte
	// content marks an organization's content path, or its public path. Its
	// own kustomization.yaml stays, with an empty list, when its last object
	// goes: a Flux Kustomization builds the directory, and would fail on a
	// path that does not exist. A path without one is left to Flux's
	// generated kustomization (leaveToFlux).
	content bool
	// public marks an organization's public path: the kustomization.yaml
	// above it, the content path's own, never lists it (keepAbove), so the
	// organization's own Kustomization never applies the public files.
	public bool
	// objects marks the objects path: it is kept, and the kustomization
	// above it, outside the objects path, is never changed.
	objects bool
	// check runs the file checks of the write again at ref, one commit of
	// the branch that the write commits to, before the commit (land); nil
	// for a change that has none.
	check func(ctx context.Context, ref string) error
}

// open decides every change against the base (layout.Build) and lands them
// as one pull request as the caller, or reports them on a dry run. Nothing
// to change opens none. object is the object's branch name (branch); the
// pull request's head is a branch of this write's own (head).
func (c *orgCommit) open(ctx context.Context, changes []fileChange, object, title, body string, dryRun bool) (*CommitResult, error) {
	branch := head(object)
	out := &CommitResult{Repository: c.cfg.Objects.Repository.String(), Base: c.cfg.Objects.Branch, Branch: branch, Author: c.gh.Login, Files: []agents.CommitFile{}, Review: reviewNote}
	var landed []forge.Change
	for _, ch := range changes {
		var opts []layout.Option
		if replace := slices.Concat(ch.replace, ch.encrypted); len(replace) > 0 {
			opts = append(opts, layout.ReplaceSecrets(replace...))
		}
		if len(ch.encrypted) > 0 {
			opts = append(opts, layout.Encrypted(ch.encrypted...))
		}
		change := forge.Change{Location: ch.dir.Location, Files: map[string][]byte{}}
		// A change of added files alone takes no plan: layout.Build of a
		// directory without object files would remove its kustomization.yaml.
		if len(ch.write) > 0 || len(ch.remove) > 0 {
			plan, err := layout.Build(ctx, c.remote, ch.dir, ch.write, ch.remove, opts...)
			if err != nil {
				return nil, commitError(c.gh, err)
			}
			change = plan.Change()
			files := plan.Files
			if ch.content {
				if files, err = c.leaveToFlux(ctx, ch.dir, &change, files); err != nil {
					return nil, err
				}
			}
			if ch.objects || ch.public {
				files = keepAbove(ch.dir, &change, files)
			}
			for _, f := range files {
				file := agents.CommitFile{Path: f.Path, Action: string(f.Action)}
				if dryRun {
					file.Content = string(f.Content)
				}
				out.Files = append(out.Files, file)
			}
		}
		if ch.content || ch.objects {
			if err := c.keepKustomization(ctx, ch.dir, &change, out, dryRun); err != nil {
				return nil, err
			}
		}
		// By path, so commit.files keeps one order.
		for _, p := range slices.Sorted(maps.Keys(ch.add)) {
			content := ch.add[p]
			old, err := c.remote.ReadFile(ctx, c.cfg.Objects.Repository, c.cfg.Objects.Branch, p)
			switch {
			case err == nil && bytes.Equal(old, content):
				// Git carries it already, as layout.Build leaves an
				// unchanged file.
				out.Files = append(out.Files, agents.CommitFile{Path: p, Action: string(layout.Unchanged)})
				continue
			case err != nil && !errors.Is(err, forge.ErrFileNotFound):
				return nil, commitError(c.gh, err)
			}
			change.Files[p] = content
			file := agents.CommitFile{Path: p, Action: string(layout.Add)}
			if dryRun {
				file.Content = string(content)
			}
			out.Files = append(out.Files, file)
		}
		for _, p := range ch.drop {
			change.Files[p] = nil
			i := slices.IndexFunc(out.Files, func(f agents.CommitFile) bool { return f.Path == p })
			if i < 0 {
				out.Files = append(out.Files, agents.CommitFile{Path: p})
				i = len(out.Files) - 1
			}
			out.Files[i] = agents.CommitFile{Path: p, Action: string(layout.Remove)}
		}
		if len(change.Files) > 0 {
			landed = append(landed, change)
		}
	}
	if dryRun {
		return out, nil
	}
	var creates []string
	updates := map[string]string{}
	var checks []func(context.Context, string) error
	for _, ch := range changes {
		creates = append(creates, ch.create...)
		maps.Copy(updates, ch.update)
		if ch.check != nil {
			checks = append(checks, ch.check)
		}
	}
	if len(landed) == 0 {
		// Git carries every file already. A file this write creates was
		// absent at its first check: another writer added it since, and the
		// create is refused as on the cut branch.
		if err := c.absent(ctx, c.cfg.Objects.Branch, creates); err != nil {
			return nil, err
		}
		out.Unchanged = true
		return out, nil
	}
	// The files are decided against the base: a second pull request of the
	// same object would undo the first once both merge.
	if open, has, err := c.openPullRequest(ctx, object); err != nil || has {
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%w: the pull request %s for this object is open: merge or close it first, then call again", agents.ErrConflict, open.URL)
	}
	pr, err := c.land(ctx, landed, creates, updates, checks, branch, title, body+"\n\nThe platform team reviews this pull request (CODEOWNERS of the organization paths).\n\nOpened by agent-manager as @"+c.gh.Login+".")
	if err != nil {
		return nil, err
	}
	// The guard and land are not one step: another write of the object may
	// have opened its pull request since. The one with the lower number
	// stays; this write closes its own and answers as the guard would.
	if first, lost, err := agents.KeepFirst(ctx, c.log, c.remote, c.cfg.Objects.Repository, object, pr); lost {
		return nil, agents.RaceConflict("object", first, pr, err, "merge or close it first, then call again")
	}
	out.PullRequest, out.Number = pr.URL, pr.Number
	return out, nil
}

// keepAbove takes out of change, the plan layout.Build made for dir, and out
// of files, the plan's files, the kustomization.yaml above dir, which
// Build's parent step lists dir in, or takes it out of: the objects path
// and an organization's public path are each applied by a Kustomization of
// their own, and the kustomization above them never changes.
func keepAbove(dir layout.Directory, change *forge.Change, files []layout.File) []layout.File {
	above := path.Join(dir.Directory, layout.KustomizationFile)
	delete(change.Files, above)
	return slices.DeleteFunc(slices.Clone(files), func(f layout.File) bool { return f.Path == above })
}

// keepKustomization keeps the directory's kustomization.yaml in change, the
// plan layout.Build made for it, with an empty list when the plan removes it
// with the directory's last object: a Flux Kustomization builds the
// directory (the installation's the objects path, the organization's its
// content path), and the merge would otherwise leave it a path that does
// not exist.
func (c *orgCommit) keepKustomization(ctx context.Context, dir layout.Directory, change *forge.Change, out *CommitResult, dryRun bool) error {
	own := path.Join(dir.Path(), layout.KustomizationFile)
	if content, present := change.Files[own]; !present || content != nil {
		return nil
	}
	old, err := c.remote.ReadFile(ctx, c.cfg.Objects.Repository, c.cfg.Objects.Branch, own)
	if err != nil {
		return commitError(c.gh, err)
	}
	empty, err := layout.WithResources(old, []string{})
	if err != nil {
		return commitError(c.gh, err)
	}
	change.Files[own] = empty
	for i := range out.Files {
		if out.Files[i].Path == own {
			out.Files[i].Action = string(layout.Update)
			if dryRun {
				out.Files[i].Content = string(empty)
			}
		}
	}
	return nil
}

// leaveToFlux takes out of change, the plan layout.Build made for dir, an
// organization's content path, the content path's kustomization.yaml that
// the plan creates, and returns files, the plan's files, without it. Without
// a kustomization.yaml on the base branch, Flux generates the content path's
// kustomization from its files: agent-manager's directory of the agent tools
// and every other file (giantswarm/agent-manager#498). A kustomization.yaml
// of the write's own files would leave them out, and the organization's
// Kustomization would prune them. A content path with a kustomization.yml
// or Kustomization does not reach here: contentWriter refuses the write
// (requireKustomizationYAML). Build decides the directory's
// kustomization.yaml on every write, so a plan that does not create it
// either changes the one the base carries,
// which stays as planned, or finds none and writes none. With no
// kustomization.yaml in the content path, the kustomization above it does
// not list the directory either. A write that removes a file adds the
// content path's agents.KeepFile when the base has none: git keeps no empty
// directory, and the organization's Kustomization, which builds the path,
// would fail on a path that does not exist and prune nothing. Flux's
// generator lists YAML files only, so the marker changes nothing of what it
// builds.
func (c *orgCommit) leaveToFlux(ctx context.Context, dir layout.Directory, change *forge.Change, files []layout.File) ([]layout.File, error) {
	own := path.Join(dir.Path(), layout.KustomizationFile)
	if i := slices.IndexFunc(files, func(f layout.File) bool { return f.Path == own }); i >= 0 && files[i].Action != layout.Add {
		return files, nil
	}
	above := path.Join(dir.Directory, layout.KustomizationFile)
	delete(change.Files, own)
	delete(change.Files, above)
	files = slices.DeleteFunc(slices.Clone(files), func(f layout.File) bool { return f.Path == own || f.Path == above })
	if !slices.ContainsFunc(files, func(f layout.File) bool { return f.Action == layout.Remove }) {
		return files, nil
	}
	marker := path.Join(dir.Path(), agents.KeepFile)
	if has, err := c.exists(ctx, marker); err != nil || has {
		return files, err
	}
	content := []byte(agents.KeepContent)
	change.Files[marker] = content
	return append(files, layout.File{Path: marker, Action: layout.Add, Content: content}), nil
}

// land is forge.Open for the one repository and base of c, with the file
// checks of the write run again on the cut branch before the commit: checks,
// the checks of the changes (fileChange.check), that the files creates are
// still absent, and that the files updates are still there (present). Head
// names one commit of the branch, which every check reads, so a file another
// commit added to the base or removed from it after the plan was decided,
// and so before the cut, is seen and refused (nameTaken, present's conflict,
// or the check's conflict) before anything is committed. branch is this
// write's own (head), so CreateBranch cuts it new from the base and no file
// of an earlier pull request of the object rides along. A refused branch
// stays as cut, without a commit: the remote deletes no branch, and no later
// write uses it.
func (c *orgCommit) land(ctx context.Context, changes []forge.Change, creates []string, updates map[string]string, checks []func(context.Context, string) error, branch, title, body string) (forge.PullRequest, error) {
	repo, base := c.cfg.Objects.Repository, c.cfg.Objects.Branch
	files := map[string][]byte{}
	for _, ch := range changes {
		if ch.Location.Repository != repo || ch.Location.Branch != base {
			return forge.PullRequest{}, commitError(c.gh, fmt.Errorf("%w: %s", forge.ErrConflictingBase, ch.Location.Repository))
		}
		for p, content := range ch.Files {
			if _, dup := files[p]; dup {
				return forge.PullRequest{}, commitError(c.gh, fmt.Errorf("%w: %s %s", forge.ErrDuplicatePath, repo, p))
			}
			files[p] = content
		}
	}
	if err := c.remote.CreateBranch(ctx, repo, branch, base); err != nil {
		return forge.PullRequest{}, commitError(c.gh, err)
	}
	sha, err := c.remote.Head(ctx, repo, branch)
	if err != nil {
		return forge.PullRequest{}, commitError(c.gh, err)
	}
	for _, check := range checks {
		if err := check(ctx, sha); err != nil {
			return forge.PullRequest{}, err
		}
	}
	if err := c.absent(ctx, sha, creates); err != nil {
		return forge.PullRequest{}, err
	}
	if err := c.present(ctx, sha, updates); err != nil {
		return forge.PullRequest{}, err
	}
	if err := c.remote.Commit(ctx, repo, branch, title, files); err != nil {
		return forge.PullRequest{}, commitError(c.gh, err)
	}
	pr, err := c.remote.OpenPullRequest(ctx, repo, branch, base, title, body)
	if err != nil {
		return forge.PullRequest{}, commitError(c.gh, err)
	}
	return pr, nil
}

// absent refuses (nameTaken) when ref, the base branch or one commit of the
// branch a write commits to, carries any of creates, files the write
// creates.
func (c *orgCommit) absent(ctx context.Context, ref string, creates []string) error {
	for _, p := range creates {
		taken, err := c.existsAt(ctx, ref, p)
		if err != nil {
			return err
		}
		if taken {
			return nameTaken{fmt.Errorf("%w: %s is in %s already and not applied yet: wait for Flux to apply it, then change it", agents.ErrConflict, p, c.cfg.Objects.Repository)}
		}
	}
	return nil
}

// present refuses when ref, one commit of the branch a write commits to,
// does not carry a file of updates, the files the write updates by path,
// each with the object it holds: another commit removed it from the base
// after the write read it there, such as the merge of the object's delete,
// and the commit would bring the file back. The refusal is the one of the
// base read (notFromFile).
func (c *orgCommit) present(ctx context.Context, ref string, updates map[string]string) error {
	for _, p := range slices.Sorted(maps.Keys(updates)) {
		has, err := c.existsAt(ctx, ref, p)
		if err != nil {
			return err
		}
		if !has {
			return c.notFromFile(updates[p], p)
		}
	}
	return nil
}

// notFromFile refuses a write of what, an object that Flux applies from git,
// whose file p the repository does not carry: on the base, where the write
// reads the file (contentWriter.source, updateCommit), and on the branch
// that the write commits to (present).
func (c *orgCommit) notFromFile(what, p string) error {
	return fmt.Errorf("%w: %s is applied from git, but not from %s in %s: change it in the file that defines it", agents.ErrConflict, what, p, c.cfg.Objects.Repository)
}

// branch is the branch name of a verb on an organization: the name of the
// object a write changes, which every write of it shares. Each write's pull
// request has a head branch of its own (head); an older agent-manager used
// this name itself as the head.
func branch(verb, name string) string {
	return fmt.Sprintf("%s/%s-%s", commitBranchPrefix, verb, name)
}

// head is a write's own head branch (agents.Head): the object's branch
// name, agents.HeadSeparator and a random suffix.
func head(object string) string { return agents.Head(object) }

// openPullRequest finds the open pull request of the object's branch name
// with the lowest number (agents.PullRequestsOf): on a head of a write, or
// on the name itself, the head an older agent-manager opened.
func (c *orgCommit) openPullRequest(ctx context.Context, object string) (forge.PullRequest, bool, error) {
	prs, err := agents.PullRequestsOf(ctx, c.remote, c.cfg.Objects.Repository, object)
	if err != nil {
		return forge.PullRequest{}, false, commitError(c.gh, err)
	}
	if len(prs) == 0 {
		return forge.PullRequest{}, false, nil
	}
	return prs[0], true, nil
}

// manifest renders obj as the file Flux applies: no status, no
// server-written metadata, none of Flux's own labels, and no namespace when
// the file lands in a content path, whose Kustomization sets it.
func manifest(obj *unstructured.Unstructured, keepNamespace bool) []byte {
	out := map[string]any{}
	for k, v := range obj.Object {
		if k != "status" && k != fieldMetadata {
			out[k] = v
		}
	}
	meta := map[string]any{"name": obj.GetName()}
	if keepNamespace && obj.GetNamespace() != "" {
		meta["namespace"] = obj.GetNamespace()
	}
	labels := map[string]any{}
	for k, v := range obj.GetLabels() {
		if !strings.HasPrefix(k, fluxLabelPrefix) {
			labels[k] = v
		}
	}
	if len(labels) > 0 {
		meta["labels"] = labels
	}
	annotations := map[string]any{}
	for k, v := range obj.GetAnnotations() {
		if k != lastAppliedAnnotation && k != DeletePullRequestAnnotation {
			annotations[k] = v
		}
	}
	if len(annotations) > 0 {
		meta["annotations"] = annotations
	}
	out[fieldMetadata] = meta
	raw, err := yaml.Marshal(out)
	if err != nil {
		// A map of what the API server or a YAML file gave always marshals.
		panic(fmt.Sprintf("marshal %s %s: %v", obj.GetKind(), obj.GetName(), err))
	}
	return raw
}

const (
	fluxLabelPrefix       = "kustomize.toolkit.fluxcd.io/"
	lastAppliedAnnotation = "kubectl.kubernetes.io/last-applied-configuration"
)

// setAnnotation sets one annotation on obj.
func setAnnotation(obj *unstructured.Unstructured, key, value string) {
	annotations := obj.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[key] = value
	obj.SetAnnotations(annotations)
}

// fromGit reports whether obj carries the label of a Flux Kustomization,
// without asking whether its inventory lists obj. Only the delete of an
// Organization reads it: the delete's Erase now follows the merge that takes
// the Organization out of the installation Kustomization's inventory, so the
// inventory no longer says that git applied it. A write, and what an answer
// reports of an object (Organization.GitOps),
// decide with fluxGate.
func fromGit(obj *unstructured.Unstructured) bool {
	return obj.GetLabels()[agents.KustomizationNameLabel] != ""
}

// ---- contents in commit mode ----------------------------------------------------

// contentWriter lands the writes of a tool in an organization namespace:
// live in apply mode; in commit mode as files of the organization's content
// path, after the same dry run as the caller.
type contentWriter struct {
	checkSource                func(context.Context, string) error
	credentialConsumerRevision string
	mode                       string
	org                        Namespace
	commit                     *orgCommit
	dir                        layout.Directory
	// flux decides whether Flux applies an existing object (owned).
	flux fluxGate
}

// writable refuses a write into the organization of org while it is being
// deleted, or is in Pending erase: its delete pull request merged
// (AgentPlatformOrphaned, reason DeleteMerged) and Erase now removes what is
// in it. Every write tool of an organization's contents builds a
// contentWriter, so this is their one check; reads and delete_organization build none. It also
// refuses a write for an organization UID (org.OrganizationUID, a credential
// operation's recorded one) that is not the Organization's now: one deleted
// and created again under the same name has the same namespace name, and a
// write prepared for the first must not reach the second. A namespace that
// does not name its organization, or whose organization is gone, is not
// refused here. In a public namespace, which every person reaches, the
// erasure's details are told only to a caller admitted to the organization
// namespace (Resolve's rule); any other caller learns that the organization
// takes no writes, and nothing of its state.
func (s *Service) writable(ctx context.Context, org Namespace) error {
	if org.Organization == "" {
		return nil
	}
	o, ok, err := s.cfg.Namespaces.Organization(ctx, org.Organization)
	if err != nil {
		return fmt.Errorf("%w: %v", agents.ErrUnsupported, err)
	}
	if !ok {
		if org.prepared && org.OrganizationUID != "" {
			return fmt.Errorf("%w: organization %s was deleted since this write was prepared: nothing is written into namespace %s", agents.ErrConflict, org.Organization, org.Name)
		}
		return nil
	}
	if org.OrganizationUID != "" && string(o.UID) != org.OrganizationUID {
		return fmt.Errorf("%w: organization %s was deleted and created again since this write was prepared: nothing is written into namespace %s; prepare it again", agents.ErrConflict, o.Name, org.Name)
	}
	refused := s.erasing(o, org.Name)
	if refused == nil || !org.Public {
		return refused
	}
	member, err := s.member(ctx, o.Name)
	if err != nil {
		return err
	}
	if !member {
		return fmt.Errorf("%w: organization %s takes no writes now: nothing was written into namespace %s", agents.ErrConflict, o.Name, org.Name)
	}
	return refused
}

// erasing refuses a write to the organization o, or into its namespace ns,
// while o is being deleted or is in Pending erase. writable reads o with
// agent-manager's ServiceAccount; update_organization passes the object the
// caller read.
func (s *Service) erasing(o *orgv1alpha1.Organization, ns string) error {
	what := "organization " + o.Name
	if o.DeletionTimestamp != nil {
		return fmt.Errorf("%w: %s is being erased (%s): nothing is written into namespace %s; get_organization reports its erasure step until it is gone", agents.ErrConflict, what, orDefault(erasureStepOf(o), "starting"), ns)
	}
	c := meta.FindStatusCondition(o.Status.Conditions, orgv1alpha1.AgentPlatformOrphaned)
	if c == nil || c.Status != metav1.ConditionTrue || c.Reason != orgv1alpha1.AgentPlatformOrphanedDeleteMerged {
		return nil
	}
	file := "its file"
	if s.cfg.Commit != nil {
		file += " " + s.cfg.Commit.objectFile(o.Name)
	}
	return fmt.Errorf("%w: %s is in Pending erase: its delete pull request merged (%s, reason %s), so nothing is written into namespace %s. Erase it with delete_organization, mode commit and confirm %q (Erase now), or restore %s in git to keep it", agents.ErrConflict, what, orgv1alpha1.AgentPlatformOrphaned, orgv1alpha1.AgentPlatformOrphanedDeleteMerged, ns, o.Name, file)
}

// contentWriter is the writer of a tool's writes into the namespace org in
// mode. In commit mode the files go to the organization's content path, or
// for its public namespace to the public path, with the kustomization-file
// checks of that path on the base (kustomized).
func (s *Service) contentWriter(ctx context.Context, org Namespace, mode string) (*contentWriter, error) {
	mode, err := s.mode(mode)
	if err != nil {
		return nil, err
	}
	if err := s.writable(ctx, org); err != nil {
		return nil, err
	}
	c, err := s.caller(ctx)
	if err != nil {
		return nil, err
	}
	w := &contentWriter{mode: mode, org: org, flux: s.gateFor(c, org)}
	if mode != agents.ModeCommit {
		return w, nil
	}
	if org.Scope != scopePlatform && org.Organization == "" {
		return nil, fmt.Errorf("%w: namespace %s does not name its organization (label %s): its content path is unknown", agents.ErrConflict, org.Name, apov1alpha1.OrganizationLabel)
	}
	if w.commit, err = s.newCommit(ctx); err != nil {
		return nil, err
	}
	w.dir, err = w.commit.credentialDirectory(org)
	if err != nil {
		return nil, err
	}
	if err := w.kustomized(ctx, w.dir.Branch); err != nil {
		return nil, err
	}
	return w, nil
}

// kustomized runs the kustomization-file checks of a write into w.dir at
// ref: the base branch when contentWriter builds the writer, and one commit
// of the branch that the write commits to, before the commit (land). A
// credential save cuts its own branch and compares that branch's files with
// its preparation instead (writeCredentialCommit). A public path is refused
// while its content path
// has no kustomization file (agents.ContentKustomized). An organization's
// content path or public path is refused while its own kustomization file
// is not a kustomization.yaml (requireKustomizationYAML).
func (w *contentWriter) kustomized(ctx context.Context, ref string) error {
	if w.checkSource != nil {
		if err := w.checkSource(ctx, ref); err != nil {
			return err
		}
	}
	dir := w.dir
	dir.Branch = ref
	if w.org.Public {
		public := dir.Location
		public.Directory = dir.Path()
		listed, err := agents.ContentKustomized(ctx, w.commit.remote, public)
		if err != nil {
			return commitError(w.commit.gh, err)
		}
		if !listed {
			return agents.ContentNotKustomized(public)
		}
	}
	if w.org.Scope == scopePlatform {
		return nil
	}
	return w.commit.requireKustomizationYAML(ctx, dir, w.org.Public)
}

// requireKustomizationYAML refuses a write into dir, an organization's
// content path or, when public, its public path, whose one kustomization file
// is a kustomization.yml or a Kustomization: layout.Build lists and unlists
// the write's files only in a kustomization.yaml, and Flux builds only what
// the other file lists. Flux would then not apply an added object, and a
// removed one would stay listed there, which fails the build. A path with
// more than one kustomization file is refused too
// (agents.OtherKustomization). A path with a kustomization.yaml alone, or
// with no kustomization file (leaveToFlux), is not refused.
func (c *orgCommit) requireKustomizationYAML(ctx context.Context, dir layout.Directory, public bool) error {
	loc := dir.Location
	loc.Directory = dir.Path()
	what := "the content path"
	if public {
		what = "the public path"
	}
	found, err := agents.ReadKustomizations(ctx, c.remote, loc)
	if err != nil {
		return commitError(c.gh, err)
	}
	other, err := agents.OtherKustomization(found, what, loc)
	if err != nil || other == nil {
		return err
	}
	return fmt.Errorf("%w: %s has %s and no %s: agent-manager lists the organization's objects only in a %s, and Flux builds only what %s lists, so it would not apply an object this write adds, and a file it removes would stay listed there and fail the build. Rename %s to %s, then call again; nothing was written", agents.ErrConflict, agents.KustomizedDirectory(what, loc), other.Path, layout.KustomizationFile, layout.KustomizationFile, path.Base(other.Path), other.Path, layout.KustomizationFile)
}

// owned protects operator copies and enforces where an object's content lives.
// Apply mode cannot change objects Flux applies from git, or may (labels it
// cannot confirm); commit mode requires one the Kustomization lists
// (fluxGate).
func (w *contentWriter) owned(ctx context.Context, obj *unstructured.Unstructured, kind string) error {
	if obj == nil {
		return nil
	}
	if scope, ok := obj.GetLabels()[agents.OperatorObjectLabel]; ok {
		return fmt.Errorf("%w: %s %s/%s is agent-platform-operator's (%s: %s), a copy of what the platform curates: it is changed where the platform curates it, not here", agents.ErrConflict, kind, obj.GetNamespace(), obj.GetName(), agents.OperatorObjectLabel, scope)
	}
	if agents.IsCurated(obj) {
		return fmt.Errorf("%w: %s %s/%s is curated by the platform (%s: true): it is changed where the platform curates it, not here", agents.ErrConflict, kind, obj.GetNamespace(), obj.GetName(), agents.CuratedLabel)
	}
	what := kind + " " + obj.GetNamespace() + "/" + obj.GetName()
	if w.mode == agents.ModeCommit {
		return w.flux.commitRefusal(ctx, obj, what)
	}
	return w.flux.liveRefusal(ctx, obj, what)
}

// source is the object a write of an existing obj changes: obj itself in
// apply mode; in commit mode its file in the content path, carrying the live
// namespace, resourceVersion and Flux labels for the dry run, so the commit
// keeps what the file says and never copies what the API server defaulted.
// The file is read on the base; the update of it is refused the same way
// where the branch that the write commits to no longer has it
// (fileChange.update).
func (w *contentWriter) source(ctx context.Context, obj *unstructured.Unstructured, kind string) (*unstructured.Unstructured, error) {
	if obj == nil {
		return nil, nil
	}
	if err := w.owned(ctx, obj, kind); err != nil {
		return nil, err
	}
	if kind == kubeKindModelConfig {
		owner := obj.GetLabels()[agents.ManagedByLabel]
		for _, key := range []string{"meta.helm.sh/release-name", "meta.helm.sh/release-namespace"} {
			if obj.GetAnnotations()[key] != "" {
				owner = "Helm"
			}
		}
		if obj.GetLabels()["helm.toolkit.fluxcd.io/name"] != "" || obj.GetLabels()["helm.toolkit.fluxcd.io/namespace"] != "" {
			owner = "Helm"
		}
		if owner != "" && owner != agents.ManagedByValue && owner != agents.PortalManagedByValue {
			return nil, fmt.Errorf("%w: %s %s/%s is managed by %s: change it through that owner", agents.ErrGitOpsOwned, kind, obj.GetNamespace(), obj.GetName(), owner)
		}
	}
	if w.mode != agents.ModeCommit {
		return obj, nil
	}
	p := contentFile(w.dir, kind, obj.GetName())
	file, err := w.commit.read(ctx, p)
	if err != nil {
		return nil, err
	}
	if file == nil {
		return nil, w.commit.notFromFile(objectName(kind, obj.GetNamespace(), obj.GetName()), p)
	}
	withLive(file, obj)
	return file, nil
}

// objectName names the object kind ns/name in a refusal.
func objectName(kind, ns, name string) string { return kind + " " + ns + "/" + name }

// withLive gives a file's object the live object's namespace,
// resourceVersion and Flux labels, so a dry run updates the live object to
// what the file says; manifest drops them again.
func withLive(file, live *unstructured.Unstructured) {
	file.SetNamespace(live.GetNamespace())
	file.SetResourceVersion(live.GetResourceVersion())
	// What no file carries stays as it is live: an apply from git does
	// not touch it either.
	file.SetFinalizers(live.GetFinalizers())
	for _, k := range []string{DeletePullRequestAnnotation, lastAppliedAnnotation} {
		if v, ok := live.GetAnnotations()[k]; ok {
			setAnnotation(file, k, v)
		}
	}
	labels := file.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	for k, v := range live.GetLabels() {
		if strings.HasPrefix(k, fluxLabelPrefix) {
			labels[k] = v
		}
	}
	file.SetLabels(labels)
}

// land dry-runs every write as the caller, then applies them in apply mode,
// or commits them as files of the content path in commit mode, with files,
// more files of the content path, beside them: those of encrypted are Secret
// files encrypted by credential-api, which replace the base's. Nothing lands
// when any dry run is refused.
func (w *contentWriter) land(ctx context.Context, s *Service, writes []write, dryRun bool, verb, title string, files map[string][]byte, encrypted []string) (*CommitResult, error) {
	c, err := s.caller(ctx)
	if err != nil {
		return nil, err
	}
	if w.mode != agents.ModeCommit {
		return nil, apply(ctx, c.Dynamic(), writes, dryRun)
	}
	if err := apply(ctx, c.Dynamic(), writes, true); err != nil {
		return nil, err
	}
	return w.commitWrites(ctx, writes, dryRun, verb, title, files, encrypted)
}

func (w *contentWriter) commitWrites(ctx context.Context, writes []write, dryRun bool, verb, title string, files map[string][]byte, encrypted []string) (*CommitResult, error) {
	ch := fileChange{dir: w.dir, write: map[string][]byte{}, update: map[string]string{}, content: w.org.Scope != scopePlatform, public: w.org.Public, check: w.kustomized}
	for _, wr := range writes {
		if err := segment(wr.kind+" name", wr.name); err != nil {
			return nil, err
		}
		p := contentFile(w.dir, wr.kind, wr.name)
		switch wr.op {
		case opDelete:
			ch.remove = append(ch.remove, p)
		case opCreate:
			ok, err := w.commit.exists(ctx, p)
			if err != nil {
				return nil, err
			}
			if ok {
				return nil, nameTaken{fmt.Errorf("%w: %s is in %s already and not applied yet: wait for the organization's Kustomization to apply it, then change it", agents.ErrConflict, p, w.commit.cfg.Objects.Repository)}
			}
			ch.write[p] = manifest(unstructuredOf(wr.obj), false)
			ch.create = append(ch.create, p)
		default:
			// An update starts from the file that source read on the base.
			ch.write[p] = manifest(unstructuredOf(wr.obj), false)
			ch.update[p] = objectName(wr.kind, wr.ns, wr.name)
		}
	}
	maps.Copy(ch.write, files)
	ch.encrypted = encrypted
	body := fmt.Sprintf("%s in organization %s (namespace %s), in its content path %s.", title, w.org.Organization, w.org.Name, w.dir.Path())
	if w.org.Public {
		// A public object is another object than the organization
		// namespace's of the same name: its pull requests have a branch
		// name of their own.
		verb = publicDir + "-" + verb
		body = fmt.Sprintf("%s in organization %s (public namespace %s), in its public path %s, which the Flux Kustomization %s applies. The content path's kustomization.yaml does not list %s, so the organization namespace never gets these files.", title, w.org.Organization, w.org.Name, w.dir.Path(), w.org.Name, publicDir)
	}
	return w.commit.open(ctx, []fileChange{ch}, branch(verb, w.org.Organization), title, body, dryRun)
}

// commitURL is the GitHub page of the commit a Flux GitRepository revision
// names (<branch>@sha1:<hash>, or sha1:<hash> without a branch), or empty for
// any other revision.
func commitURL(repository provenance.Repository, revision string) string {
	hash, ok := revisionCommit(revision)
	if !ok {
		return ""
	}
	return "https://github.com/" + repository.String() + "/commit/" + hash
}

// fileURL is the GitHub page of file, a repository-relative path, as it was
// at the commit revision names, or empty when revision names no commit.
func fileURL(repository provenance.Repository, revision, file string) string {
	hash, ok := revisionCommit(revision)
	if !ok {
		return ""
	}
	return "https://github.com/" + repository.String() + "/blob/" + hash + "/" + file
}

// revisionCommit is the commit hash of a Flux GitRepository revision.
func revisionCommit(revision string) (string, bool) {
	digest := revision[strings.LastIndex(revision, "@")+1:]
	hash, ok := strings.CutPrefix(digest, "sha1:")
	if !ok || len(hash) != 40 || strings.Trim(hash, "0123456789abcdef") != "" {
		return "", false
	}
	return hash, true
}
