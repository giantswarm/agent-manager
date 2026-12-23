package agents

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"

	apov1alpha1 "github.com/giantswarm/agent-platform-operator/api/v1alpha1"
	"github.com/giantswarm/gitops-commit/forge"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/giantswarm/agent-manager/internal/approvalgrants"
	"github.com/giantswarm/agent-manager/internal/idtoken"
	"github.com/giantswarm/agent-manager/internal/kagent"
	apiv1 "github.com/giantswarm/agent-manager/internal/kagent/gen/kagent/api/v1"
)

// An organization's agent moves between its two namespaces, the organization
// namespace and the public namespace, in either direction, as the caller:
// its HelmRelease is written in the target with the same values, then the
// source's is deleted. Kubernetes RBAC decides both writes; today only the
// organization's admins may write both namespaces. The move takes no MCP
// server along and rewrites no tool list: the values move unchanged, so the
// target must hold what they name, except for a model the target lacks,
// which the move switches to the target's default model (moveModel).

// Move is move_agent's request.
type Move struct {
	// Organization is the organization's name, for the answers.
	Organization string
	// Name is the agent's name, in both namespaces.
	Name string
	// From and To are the organization's two namespaces, the source and
	// the target.
	From, To string
	// ToPublic: To is the public namespace, From the organization namespace.
	ToPublic bool
	// Mode and DryRun as the other agent writes take them; the commit target
	// follows from the organization (its content path and public path).
	Mode   string
	DryRun bool
}

// MoveEnd is one side of a move: a namespace of the organization, and
// whether it is its public namespace.
type MoveEnd struct {
	Namespace string `json:"namespace"`
	Public    bool   `json:"public"`
}

// MoveResult is move_agent's answer.
type MoveResult struct {
	Name string  `json:"name"`
	From MoveEnd `json:"from"`
	To   MoveEnd `json:"to"`
	// Moved: the agent's HelmRelease was created in the target and its
	// source deleted (mode apply), or the pull request does both (mode
	// commit, once merged). False on a dry run.
	Moved bool `json:"moved"`
	// ModelChange is the switch of the agent's model to the target's
	// default model, when the target has no ModelConfig of the model that
	// the values name; nil when the model stays.
	ModelChange *ModelChange `json:"modelChange,omitempty"`
	// Sessions are the agent's Sessions that go with its source Agent.
	Sessions MoveSessions `json:"sessions"`
	// PrivateServers are the selectors of the agent's tool list that name an
	// MCP server outside the public namespaces and muster's own namespace,
	// on a move to the public namespace.
	PrivateServers []string `json:"privateServers,omitempty"`
	// Warnings say what works only in part after the move.
	Warnings []string `json:"warnings,omitempty"`
	// Notes say what does not move with the agent, and in mode commit the
	// chart source's file that the pull request keeps (chartSourceFile).
	Notes []string `json:"notes,omitempty"`
	// Dropped are the source's approval grants the move dropped (mode
	// apply); SessionSync whether the source's running Sessions were told.
	Dropped []DroppedGrant `json:"dropped,omitempty"`
	SessionSync
	// Manifests are the target's.
	Manifests Manifests `json:"manifests"`
	// RequestedBy is the authenticated caller the move ran as.
	RequestedBy string `json:"requestedBy,omitempty"`
	WriteOutcome
}

// ModelChange is a move's switch of the agent's model: From, the
// ModelConfig that its values name, does not exist in the target namespace,
// so the moved release names To, the target's default model. Reason says so
// in one sentence, which the answer's notes repeat.
type ModelChange struct {
	From   string `json:"from"`
	To     string `json:"to"`
	Reason string `json:"reason"`
}

// MoveSessions are the Sessions of the agent that the move ends: they end
// when the agent leaves the source namespace, running and stopped ones.
type MoveSessions struct {
	// Yours are the caller's own Sessions of the agent, as kagent lists them
	// to the caller. Null when they could not be listed (Unavailable).
	Yours []MovedSession `json:"yours"`
	// More: the caller has more Sessions of the agent than one listing reads
	// (kagent.MaxListedSessions); Yours holds the first of them.
	More bool `json:"more,omitempty"`
	// Unavailable says why the caller's Sessions could not be listed.
	Unavailable string `json:"unavailable,omitempty"`
	// Others counts the Sessions of every other person who ran the agent,
	// as kagent lists every person's Sessions to a caller it lets do so:
	// counts only, no names and no content. Null when they are not counted,
	// and then OthersUnavailable says why: they go all the same.
	Others            *SessionCount `json:"others"`
	OthersUnavailable string        `json:"othersUnavailable,omitempty"`
	// Note says whose Sessions go.
	Note string `json:"note"`
}

// MovedSession is one Session the move ends.
type MovedSession struct {
	ID    string `json:"id"`
	Name  string `json:"name,omitempty"`
	State string `json:"state"`
}

// SessionCount counts Sessions by their state: Running are CREATING or
// READY, Stopped are SUSPENDED or FAILED.
type SessionCount struct {
	Running int `json:"running"`
	Stopped int `json:"stopped"`
}

// Move moves the agent m.Name from m.From to m.To, two namespaces of one
// organization on the installation, as the caller. Mode apply writes the
// agent's HelmRelease in the target with the source's values, where a model
// the target lacks becomes the target's default model (moveModel), and then
// deletes the source's, after a dry run of both writes: a write the API
// server refuses, or a name the target holds, writes and deletes nothing,
// and a failed write in the target deletes nothing. Mode commit opens one
// pull request that adds the release's file under the target's path, with
// the values of the source's file in git, and removes the source's. Every
// read and write runs as the caller.
func (s *Service) Move(ctx context.Context, m Move) (*MoveResult, error) {
	if err := ValidateName(m.Name); err != nil {
		return nil, err
	}
	mode, err := s.checkMode(WriteOptions{Mode: m.Mode})
	if err != nil {
		return nil, err
	}
	if m.From == "" || m.To == "" || m.From == m.To {
		return nil, invalidf("a move needs two namespaces of the organization (from %q, to %q)", m.From, m.To)
	}
	from, err := s.site(ctx, In(m.From))
	if err != nil {
		return nil, err
	}
	to, err := s.site(ctx, In(m.To))
	if err != nil {
		return nil, err
	}
	// A suspended release is refused below, with its own answer.
	hr, obj, err := s.writableHelmRelease(ctx, from, m.Name, true, mode == ModeCommit)
	if err != nil {
		return nil, err
	}
	if suspended, _, _ := unstructured.NestedBool(hr.Object, "spec", "suspend"); suspended {
		return nil, conflictf("HelmRelease %s/%s is suspended: resume it before you move the agent, so that Flux installs it in %s and uninstalls it here; nothing was written", hr.GetNamespace(), hr.GetName(), to.ns())
	}
	if valuesFrom, _, _ := unstructured.NestedSlice(hr.Object, "spec", "valuesFrom"); len(valuesFrom) > 0 {
		return nil, conflictf("HelmRelease %s/%s takes values from spec.valuesFrom, objects of its namespace that a move does not take along: move those values into the release first; nothing was written", hr.GetNamespace(), hr.GetName())
	}
	values, _, _ := unstructured.NestedMap(hr.Object, "spec", "values")
	// Mode commit moves the values of the source's file in git, the source
	// of an agent's values there: every check below judges those.
	var git *moveInGit
	if mode == ModeCommit {
		if git, err = s.planMoveCommit(ctx, from, to, m.Name, hr); err != nil {
			return nil, err
		}
		values = git.values
	}
	if values == nil {
		values = map[string]any{}
	}
	values = runtime.DeepCopyJSON(values)
	if err := s.requireFreeName(ctx, to, m.Name); err != nil {
		if errorsIs(err, ErrConflict) {
			return nil, fmt.Errorf("%w; the agent moves only into a namespace where its name is free; nothing was written", err)
		}
		return nil, err
	}
	change, err := s.moveModel(ctx, to, values)
	if err != nil {
		return nil, err
	}
	if change != nil {
		previous, err := s.keylessModelOrigin(ctx, from, map[string]any{"modelConfig": map[string]any{"name": change.From}})
		if err != nil {
			return nil, err
		}
		if err := s.referModel(ctx, to, values, previous, nil); err != nil {
			return nil, err
		}
	}
	if err := s.requireTargetFits(ctx, to, m.Name, values, change); err != nil {
		return nil, err
	}
	res := &MoveResult{
		Name: m.Name, From: MoveEnd{Namespace: from.ns(), Public: !m.ToPublic}, To: MoveEnd{Namespace: to.ns(), Public: m.ToPublic},
		ModelChange: change, RequestedBy: RequestedBy(ctx), WriteOutcome: WriteOutcome{Mode: mode, DryRun: m.DryRun},
		Manifests: to.manifests(m.Name, values),
	}
	if change != nil {
		res.Notes = append(res.Notes, change.Reason)
	}
	res.Sessions = s.movedSessions(ctx, from.ns(), m.Name)
	if m.ToPublic {
		if err := s.warnPrivateServers(ctx, values, res); err != nil {
			return nil, err
		}
	}
	s.noteGrants(ctx, from, hr, mode, res)
	if secret, _, _ := unstructured.NestedString(values, SkillsGitAuthValuesKey, "name"); secret != "" {
		res.Notes = append(res.Notes, fmt.Sprintf("the agent fetches its git skills and plugins with the Secret %s of its namespace, which the move does not copy: %s needs a Secret of that name (key token), or its Sessions cannot fetch them", secret, to.ns()))
	}
	if mode == ModeCommit {
		return s.moveCommit(ctx, m, from, to, hr, git, res)
	}
	return s.moveLive(ctx, m, from, to, hr, obj, res)
}

// moveModel makes the model that values name one of the target namespace
// to's: when to has no ModelConfig of that name, the move writes to's
// default model (namespaceModels.defaultModel, as a create without a model
// takes it) into values in its place, and answers the switch. Values that
// name no model, and a model that to holds, stay as they are. A model that
// to lacks while to has no default model, none or several marked, is
// refused: nothing was written. The model that the chart renders decides:
// the escape hatch extraAgentSpec.modelConfig.name when the values set the
// key, which the chart renders over modelConfig.name (an empty one too),
// else modelConfig.name. The move never rewrites the override: one that to
// holds, or an empty one, moves as it is, with modelConfig.name unchanged
// and no switch to answer, as the Agent runs on the override; one that to
// lacks is refused, as no switch of modelConfig.name would reach the Agent.
func (s *Service) moveModel(ctx context.Context, to *site, values map[string]any) (*ModelChange, error) {
	name, _, _ := unstructured.NestedString(values, "modelConfig", "name")
	override, overridden, _ := unstructured.NestedFieldNoCopy(values, "extraAgentSpec", "modelConfig", "name")
	if overridden {
		name, _ = override.(string)
	}
	if name == "" {
		return nil, nil
	}
	models, err := s.readModelConfigs(ctx, to)
	if err != nil {
		return nil, err
	}
	if _, ok := models.find(name); ok {
		return nil, nil
	}
	if overridden {
		return nil, invalidf("extraAgentSpec.modelConfig: the agent's values set extraAgentSpec.modelConfig.name %q, which the chart renders over modelConfig.name, and namespace %s has no ModelConfig %q, so the move cannot switch the agent to a model there; take extraAgentSpec.modelConfig out where the values are managed first; nothing was written", name, to.ns(), name)
	}
	def, ok := models.defaultModel()
	if !ok {
		if len(models.configs) == 0 {
			who, err := s.whoAddsModels(ctx, to)
			if err != nil {
				return nil, err
			}
			return nil, invalidf("modelConfig %q does not exist in namespace %s, which has no ModelConfigs, so no default model for the move to switch the agent to: %s, then call again; nothing was written", name, to.ns(), who)
		}
		several := ""
		if len(models.marked) > 1 {
			several = fmt.Sprintf(" (%s are all marked as the default)", strings.Join(models.marked, ", "))
		}
		return nil, invalidf("modelConfig %q does not exist in namespace %s, and %s has no default model%s for the move to switch the agent to (ModelConfigs there: %s): have an admin mark one as the default (annotation %s=true), or change the agent's model, first; nothing was written",
			name, to.ns(), to.ns(), several, strings.Join(models.names(), ", "), apov1alpha1.DefaultModelConfigAnnotation)
	}
	if err := unstructured.SetNestedField(values, def.Name, "modelConfig", "name"); err != nil {
		return nil, err
	}
	return &ModelChange{From: name, To: def.Name, Reason: fmt.Sprintf("modelConfig %s does not exist in namespace %s: the move switches the agent to %s, the default model of %s", name, to.ns(), def.Name, to.ns())}, nil
}

// requireTargetFits refuses values that name what the target namespace does
// not hold: the values move unchanged but for the model that moveModel
// switched (change), and each of these is local to its namespace: egress
// policies, connectors, Harness and default workspace, then, on a coding
// Harness, the model's protocol and the plugins' format against the target's
// objects, the agent chart source, and the chart's schema and the API
// server's dry run of the rendered objects in the target.
func (s *Service) requireTargetFits(ctx context.Context, to *site, name string, values map[string]any, change *ModelChange) error {
	switched := ""
	if change != nil {
		switched = fmt.Sprintf(" but for the model %s, which it switches to %s, the default model there", change.From, change.To)
	}
	fits := func(err error) error {
		if err == nil {
			return nil
		}
		return fmt.Errorf("%w; move_agent takes the agent's values unchanged%s, so the target namespace %s must hold what they name: change the agent, or add it there, first; nothing was written", err, switched, to.ns())
	}
	if err := fits(s.requireEgressPolicies(ctx, to, egressPolicyRefsFromValues(values))); err != nil {
		return err
	}
	if err := fits(s.requireConnectors(ctx, to, name, connectorsFromValues(values))); err != nil {
		return err
	}
	if workspace := defaultWorkspaceOf(values); workspace != "" {
		if err := fits(ValidateDefaultWorkspace(workspace, to.ns(), Target{})); err != nil {
			return err
		}
	}
	harness, h, err := s.releaseHarness(ctx, to, values)
	if err != nil {
		return fits(err)
	}
	if err := fits(s.checkModelProtocol(ctx, to, harness, harnessRuntime(h), values)); err != nil {
		return err
	}
	if errs := s.checkPlugins(ctx, harness, h, values, nil); len(errs) > 0 {
		return fits(firstRefusal(errs))
	}
	if source, err := s.getObject(ctx, to.flux, s.ociRepositoryGVR(), to.fluxNS, s.cfg.Compose.ChartName, "ocirepository"); err != nil {
		return err
	} else if source == nil {
		return conflictf("namespace %s has no agent chart source (OCIRepository %s) yet: agent-platform-operator creates it in each namespace of an organization; call again once it exists; nothing was written", to.fluxNS, s.cfg.Compose.ChartName)
	}
	return fits(s.requireValidValues(ctx, to, name, values))
}

// moveLive is Move in mode apply.
func (s *Service) moveLive(ctx context.Context, m Move, from, to *site, hr, obj *unstructured.Unstructured, res *MoveResult) (*MoveResult, error) {
	target := to.helmRelease(m.Name, res.Manifests.Values)
	what := fmt.Sprintf("create HelmRelease %s/%s", to.fluxNS, target.GetName())
	// The API server judges both writes before either is made: a caller who
	// may not write both namespaces is refused here, with nothing written.
	if _, err := to.flux.Resource(s.helmReleaseGVR()).Namespace(to.fluxNS).Create(ctx, target, metav1.CreateOptions{FieldManager: FieldManager, DryRun: []string{metav1.DryRunAll}}); err != nil {
		return nil, fmt.Errorf("%w; nothing was written", wrapKube(err, what))
	}
	// The source is deleted only while it is the release whose values were
	// read: one changed since is never deleted for a copy of its old values.
	read := &metav1.Preconditions{}
	if uid := hr.GetUID(); uid != "" {
		read.UID = &uid
	}
	if version := hr.GetResourceVersion(); version != "" {
		read.ResourceVersion = &version
	}
	if err := from.flux.Resource(s.helmReleaseGVR()).Namespace(hr.GetNamespace()).Delete(ctx, hr.GetName(), metav1.DeleteOptions{DryRun: []string{metav1.DryRunAll}, Preconditions: read}); err != nil && !apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("%w; nothing was written", wrapKube(err, fmt.Sprintf("delete HelmRelease %s/%s", hr.GetNamespace(), hr.GetName())))
	}
	if m.DryRun {
		return res, nil
	}
	if _, err := to.flux.Resource(s.helmReleaseGVR()).Namespace(to.fluxNS).Create(ctx, target, metav1.CreateOptions{FieldManager: FieldManager}); err != nil {
		return nil, fmt.Errorf("%w; nothing was deleted", wrapKube(err, what))
	}
	s.logAccessChanges(ctx, "move_agent", to.ns()+"/"+m.Name, nil, res.Manifests.Values)
	var deleted DeleteResult
	if err := s.deleteLive(ctx, from, hr, obj, m.Name, liveDelete{tool: "move_agent", precondition: read}, &deleted); err != nil {
		s.log.Warn("agent moved in part: in both namespaces", UserAttr(ctx), "name", m.Name, "from", from.ns(), "to", to.ns(), "error", err)
		changed := ""
		if errorsIs(err, ErrConflict) {
			changed = " The source changed after the move read it, so it was kept: the target holds its values as they were read. Compare the two with get_agent before you delete one."
		}
		return nil, fmt.Errorf("%w. The agent %s is now in both namespaces of organization %s: its HelmRelease was created in %s, and the delete of its HelmRelease in %s failed.%s Finish the move with delete_agent, organization %s, name %s%s; move_agent refuses the agent while it is in %s",
			err, m.Name, m.Organization, to.ns(), from.ns(), changed, m.Organization, m.Name, publicArgument(!m.ToPublic), to.ns())
	}
	res.Moved = true
	res.Dropped, res.SessionSync = deleted.Dropped, deleted.SessionSync
	// SessionSync's warnings are under MoveResult's own field of that name.
	res.Warnings = append(res.Warnings, deleted.Warnings...)
	s.log.Info("agent moved", UserAttr(ctx), "name", m.Name, "from", from.ns(), "to", to.ns(), "droppedGrants", len(deleted.Dropped))
	return res, nil
}

// publicArgument is how a tool names the public namespace: ", public: true"
// for it, nothing for the organization namespace.
func publicArgument(public bool) string {
	if public {
		return ", public: true"
	}
	return ""
}

// moveInGit is where a move in mode commit lands, and what it moves: the
// commit of the target's directory and of the source's, which share the
// caller's remote, the path of the source's release file and the target's,
// and spec.values of the source's file on the base branch.
type moveInGit struct {
	add, drop          *agentCommit
	sourceFile, target string
	values             map[string]any
}

// planMoveCommit is the part of Move in mode commit that reads git before
// anything is checked: the source's release file in git (releaseTarget, then
// its file), and the target's directory, found as for a create
// (namespaceLocation) before GitHub is reached, each with the rules of every
// write of a public namespace: its public path alone, and a content path
// with a kustomization file; the
// target's file is named after the agent, name. In mode
// commit git is the source of an agent's values: the move writes the values
// of the source's file, also when they differ from the live release's (a
// merged change Flux has not applied yet). Both directories must be in one
// repository and on one branch, and the target's must not hold the agent's
// file yet, on the base and on the branch that the move commits to
// (targetFree).
func (s *Service) planMoveCommit(ctx context.Context, from, to *site, name string, hr *unstructured.Unstructured) (*moveInGit, error) {
	// The target's release is named after the agent, as a create names it,
	// whatever the source's release is named.
	if err := s.requireOwnFile(to.releaseName(name)); err != nil {
		return nil, err
	}
	// Both targets are found from the clusters alone, the source's first,
	// before GitHub is reached for the source's file: a target whose
	// Kustomization substitutes from ConfigMaps or Secrets is refused
	// (substitution). The source's file is removed, which is not refused.
	sourceLoc, fromOrg, _, err := s.releaseTarget(ctx, from, hr, WriteOptions{}, removeFile)
	if err != nil {
		return nil, err
	}
	toOrg, err := s.organizationPath(ctx, to)
	if err != nil {
		return nil, err
	}
	target, _, err := s.namespaceLocation(ctx, to, WriteOptions{}, agentWay)
	if err != nil {
		return nil, err
	}
	drop, err := s.siteCommit(ctx, from, sourceLoc, fromOrg, false)
	if err != nil {
		return nil, err
	}
	sourceFile, values, err := drop.releaseFileValues(ctx, hr)
	if err != nil {
		return nil, err
	}
	source := drop.loc
	if !strings.EqualFold(target.Repository.String(), source.Repository.String()) || target.Branch != source.Branch {
		return nil, conflictf("mode commit moves the agent in one pull request, and its release in %s is in %s on %s while the target %s takes it in %s on %s: create it in the target with create_agent and mode commit, then delete it with delete_agent and mode commit, two pull requests; nothing was written", from.ns(), source.Repository, source.Branch, to.ns(), target.Repository, target.Branch)
	}
	if samePath(target.Location, source.Location) {
		return nil, conflictf("the agents of %s and %s are in one directory, %s of %s: a file there cannot move between them; move the agents of one namespace to a directory of their own first; nothing was written", from.ns(), to.ns(), source.Directory, source.Repository)
	}
	if err := requireOrganizationPath(to, target, toOrg, false); err != nil {
		return nil, err
	}
	add := &agentCommit{loc: target, remote: drop.remote, gh: drop.gh, log: s.log}
	if toOrg != nil && toOrg.Public {
		if err := add.requireContentKustomized(ctx); err != nil {
			return nil, err
		}
	}
	file := add.file("HelmRelease", to.releaseName(name))
	if taken, err := add.exists(ctx, file); err != nil {
		return nil, err
	} else if taken {
		return nil, targetTaken(file, target.Repository.String(), target.Branch, to.ns())
	}
	add.recheck(func(ctx context.Context, b branchRead) error {
		return b.targetFree(ctx, file, to.ns())
	})
	return &moveInGit{add: add, drop: drop, sourceFile: sourceFile, target: file, values: values}, nil
}

// targetTaken refuses a move whose target's file, file in repository on
// branch, is in git already in the namespace ns.
func targetTaken(file, repository, branch, ns string) error {
	return conflictf("%s in %s on %s already holds the agent's file in %s, though no release of that name runs there: a merged pull request Flux has not applied yet, or a file it does not apply. The agent moves only into a namespace where its name is free; nothing was written", file, repository, branch, ns)
}

// targetFree is planMoveCommit's check of the target's file, file of the
// namespace ns, on b, the branch that the move commits to: the branch must
// not carry it (targetTaken), so that the move never overwrites it. On the
// head of the move's open pull request it may carry what the move writes
// there: an earlier commit of that pull request wrote it, and nothing of it
// is lost. Another file there is refused, naming that head: the move would
// overwrite it.
func (b branchRead) targetFree(ctx context.Context, file, ns string) error {
	content, err := b.remote.ReadFile(ctx, b.loc.Repository, b.loc.Branch, file)
	switch {
	case errors.Is(err, forge.ErrFileNotFound):
		return nil
	case err != nil:
		return commitError(b.gh, err)
	case !b.reused:
		return targetTaken(file, b.loc.Repository.String(), b.branchName(), ns)
	case bytes.Equal(content, b.intended[file]):
		return nil
	}
	return conflictf("%s in %s on %s, the head of the open pull request that this move adds to, holds another file than the one the move writes in %s, and the move would overwrite it. Make that file the agent's release as the move writes it, or close the pull request, then call again; nothing was written", file, b.loc.Repository, b.branchName(), ns)
}

// moveCommit is the rest of Move in mode commit: one pull request, as the
// caller, that adds the release's file, with the values of the source's
// file in git (and the model that moveModel switched to, which the pull
// request's body names), under agent-manager's directory of the target's
// path and removes the source's, with the chart source's file there when no other
// release of the source namespace uses it and the file holds the chart
// source alone (chartSourceFile); a note names a file kept. Nothing is
// written live.
func (s *Service) moveCommit(ctx context.Context, m Move, from, to *site, hr *unstructured.Unstructured, git *moveInGit, res *MoveResult) (*MoveResult, error) {
	add, drop := git.add, git.drop
	leaving := map[string]*unstructured.Unstructured{git.sourceFile: hr}
	if name, _ := s.sourceToRemove(ctx, from.flux, hr); name != "" {
		file, kept, err := s.chartSourceFile(ctx, drop, hr, name, git.sourceFile)
		if err != nil {
			return nil, err
		}
		if file != "" {
			leaving[file] = s.chartSourceObject(hr, name)
		} else {
			res.Notes = append(res.Notes, kept)
		}
	}
	planners := []*planner{add.planner(to, map[string][]byte{git.target: []byte(res.Manifests.HelmRelease)}, nil), drop.planner(from, nil, leaving)}
	base, err := add.remote.Head(ctx, add.loc.Repository, add.loc.Branch)
	if err != nil {
		return nil, commitError(add.gh, err)
	}
	added, err := planners[0].plan(ctx, base)
	if err != nil {
		return nil, err
	}
	removed, err := planners[1].plan(ctx, base)
	if err != nil {
		return nil, err
	}
	for p := range added.Change().Files {
		if _, both := removed.Change().Files[p]; both {
			return nil, conflictf("the move would both write and remove %s in %s: use mode apply; nothing was written", p, drop.loc.Repository)
		}
	}
	title := fmt.Sprintf("feat(agents): move agent %s from %s to %s", m.Name, from.ns(), to.ns())
	body := fmt.Sprintf("Moves the agent `%s` of organization `%s` from namespace `%s` to `%s`: its HelmRelease, with the values of its file, from `%s` to `%s`. After the merge Flux installs it in `%s` and uninstalls it from `%s`; the agent's Sessions there end with it.",
		m.Name, m.Organization, from.ns(), to.ns(), drop.loc.directory().Path(), add.loc.directory().Path(), to.ns(), from.ns())
	if change := res.ModelChange; change != nil {
		body += fmt.Sprintf("\n\nNamespace `%s` has no ModelConfig `%s`, the agent's model: the moved release names `%s`, the default model of `%s`.", to.ns(), change.From, change.To, to.ns())
	}
	if res.Commit, err = add.land(ctx, planners, commitBranch("move", from.ns(), m.Name), title, body, m.DryRun, drop); err != nil {
		return nil, err
	}
	if source := drop.loc; !source.prune && source.kustomization != "" {
		res.Commit.LiveSteps = append(res.Commit.LiveSteps, fmt.Sprintf("Kustomization %s does not prune: after the merge, delete HelmRelease %s/%s by hand (kubectl delete helmrelease -n %s %s)", source.kustomization, hr.GetNamespace(), hr.GetName(), hr.GetNamespace(), hr.GetName()))
	}
	res.Moved = !m.DryRun && res.Commit.PullRequest != ""
	s.log.Info("agent move committed", UserAttr(ctx), "name", m.Name, "from", from.ns(), "to", to.ns(), "repository", res.Commit.Repository, "pullRequest", res.Commit.PullRequest, "dryRun", m.DryRun)
	return res, nil
}

// movedSessions are the Sessions of the agent ns/name that the move ends,
// read as the caller: the caller's own by name, and every other person's
// counted where kagent lets the caller list every person's Sessions, as
// delete_organization's preview counts them. kagent reviews that list as a
// cluster-wide list of Sessions, which no role of an organization grants:
// an organization's admin gets the refusal as the reason for no count.
func (s *Service) movedSessions(ctx context.Context, ns, name string) MoveSessions {
	out := MoveSessions{Note: fmt.Sprintf("these conversations end when the agent leaves %s, running and stopped ones: yours, and those of every other person who ran the agent", ns)}
	if !s.SessionsAvailable() {
		out.Unavailable = "agent-manager has no agent runtime target (--kagent-target), so it lists no sessions"
		return out
	}
	token, ok := idtoken.FromContext(ctx)
	if !ok {
		out.Unavailable = "the request carries no identity token, and sessions are listed as the caller"
		return out
	}
	ref := kagent.Ref{Namespace: ns, Name: name}
	page, err := s.cfg.Sessions.ListSessions(ctx, token, ref, false, "")
	if err != nil {
		out.Unavailable = kagentError(err, fmt.Sprintf("sessions of agent %s/%s", ns, name)).Error()
		return out
	}
	out.Yours = []MovedSession{}
	out.More = page.NextPageToken != ""
	yours := make(map[string]bool, len(page.Sessions))
	for _, session := range page.Sessions {
		yours[session.GetId()] = true
		out.Yours = append(out.Yours, MovedSession{ID: session.GetId(), Name: session.GetName(), State: strings.TrimPrefix(session.GetState().String(), "RUNTIME_STATE_")})
	}
	const uncounted = "the Sessions of every other person who ran the agent go too, and are not counted: "
	if out.More {
		out.OthersUnavailable = uncounted + fmt.Sprintf("your own Sessions of the agent number more than %d, the most read for one agent", kagent.MaxListedSessions)
		return out
	}
	all, err := s.cfg.Sessions.ListSessions(ctx, token, ref, true, "")
	switch {
	case err != nil:
		out.OthersUnavailable = uncounted + sessionsRefusal(err)
	case all.NextPageToken != "":
		out.OthersUnavailable = uncounted + fmt.Sprintf("they number more than %d, the most read for one agent", kagent.MaxListedSessions)
	default:
		count := SessionCount{}
		for _, session := range all.Sessions {
			if yours[session.GetId()] {
				continue
			}
			switch session.GetState() {
			case apiv1.RuntimeState_RUNTIME_STATE_CREATING, apiv1.RuntimeState_RUNTIME_STATE_READY:
				count.Running++
			case apiv1.RuntimeState_RUNTIME_STATE_SUSPENDED, apiv1.RuntimeState_RUNTIME_STATE_FAILED:
				count.Stopped++
			}
		}
		out.Others = &count
	}
	return out
}

// sessionsRefusal says why kagent did not list every person's Sessions: its
// own words for a refusal of the caller, the status code alone for anything
// else, whose message may name the runtime's address.
func sessionsRefusal(err error) string {
	st, ok := status.FromError(err)
	if !ok {
		return "the agent runtime could not be asked"
	}
	switch st.Code() {
	case codes.PermissionDenied, codes.Unauthenticated, codes.NotFound:
		return fmt.Sprintf("kagent answered %s: %s", st.Code(), st.Message())
	default:
		return fmt.Sprintf("the agent runtime answered %s", st.Code())
	}
}

// warnPrivateServers names the selectors of the agent's tool list that name
// an MCP server outside the public namespaces and muster's own namespace:
// a server: selector with a namespace (muster keys a server outside its
// namespace <namespace>/<name>) that is no public namespace, and a tool:
// selector whose name starts with a managed namespace that is no public one
// (muster exposes such a server's tools as x_<namespace>_<server>_<tool>).
// A person who is no member of the organization gets no tool of such a
// server, so the public agent works for them in part. Presets and workflows
// are muster's to resolve and are not looked into.
func (s *Service) warnPrivateServers(ctx context.Context, values map[string]any, res *MoveResult) error {
	list, _ := toolListFromValues(values)
	selectors := list.Selectors()
	if len(selectors) == 0 {
		return nil
	}
	public := map[string]string{}
	if s.cfg.Tenants != nil {
		var err error
		if public, err = s.cfg.Tenants.PublicOwners(ctx); err != nil {
			res.Warnings = append(res.Warnings, fmt.Sprintf("the public namespaces could not be listed, so the agent's tool list was not checked for MCP servers outside them: %v", err))
			return nil
		}
	}
	private := map[string]bool{}
	for _, ns := range s.Managed(ctx) {
		if _, ok := public[ns]; !ok {
			private[ns] = true
		}
	}
	for _, sel := range selectors {
		kind, name, _ := strings.Cut(sel, ":")
		switch kind {
		case "server":
			if ns, _, namespaced := strings.Cut(name, "/"); namespaced {
				if _, ok := public[ns]; !ok {
					res.PrivateServers = append(res.PrivateServers, sel)
				}
			}
		case "tool":
			if ns, _, _ := strings.Cut(strings.TrimPrefix(name, "x_"), "_"); private[ns] {
				res.PrivateServers = append(res.PrivateServers, sel)
			}
		}
	}
	if len(res.PrivateServers) > 0 {
		res.Warnings = append(res.Warnings, fmt.Sprintf("the agent's tool list names MCP servers outside the public namespaces and muster's own namespace (%s): a person who is no member of their namespace gets none of their tools, so the agent works for them in part. move_agent moves no MCP server: create the server in the public namespace (the credential is entered again) and change the tool list with update_agent_access", strings.Join(res.PrivateServers, ", ")))
	}
	return nil
}

// noteGrants says when the source release has approval grants: they are
// keyed to that release and do not move. Mode apply drops them with the
// source's delete; mode commit leaves them to the source until it goes.
func (s *Service) noteGrants(ctx context.Context, from *site, hr *unstructured.Unstructured, mode string, res *MoveResult) {
	if s.cfg.Grants == nil {
		return
	}
	rec, err := s.cfg.Grants.Get(ctx, approvalgrants.Agent{UID: string(hr.GetUID()), Namespace: from.ns(), Name: res.Name})
	if err != nil {
		res.Notes = append(res.Notes, fmt.Sprintf("the agent's approval grants could not be read (%v): grants are keyed to the source's release and never move", err))
		return
	}
	live := 0
	for _, g := range rec.Grants {
		if g.Generation == hr.GetGeneration() {
			live++
		}
	}
	if live == 0 {
		return
	}
	how := "the move drops them with the source's release"
	if mode == ModeCommit {
		how = "they go with the source's release after the merge"
	}
	res.Notes = append(res.Notes, fmt.Sprintf("the agent has %d approval grant(s), keyed to its release in %s, which do not move: %s. Its tool settings move with its values; a connector admin grants an Allow over the connector's Ask again with set_agent_approval in %s", live, from.ns(), how, res.To.Namespace))
}
