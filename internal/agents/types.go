// Package agents is the domain of agent-manager: an agent on the platform is a
// Flux HelmRelease of the Generic agent chart (2.x). One release renders one
// api.kagent.dev/v1alpha3 Agent (the template inline under spec.template, the
// Harness by name in spec.harnessRef) plus the agent's own muster
// RemoteMCPServer, the toolset carrier, sharing a per-namespace OCIRepository
// that tracks the chart. The package composes those two Flux objects exactly
// like the portal's create flow, pins every skill to an immutable source,
// validates the values against the chart's schema before anything is applied,
// and reads the agent back from the Agent object, its RemoteMCPServer and its
// owning HelmRelease. Readiness is the Agent object's own status.conditions;
// there is no per-agent Deployment or pod.
package agents

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/giantswarm/gitops-commit/target/flux"
)

// Sentinel errors the API layers map to HTTP statuses and MCP error codes.
var (
	// ErrNotFound: the agent, HelmRelease or ModelConfig does not exist.
	ErrNotFound = errors.New("not found")
	// ErrInvalid: the request is malformed, fails the chart's values schema,
	// or names a skill reference that cannot be pinned.
	ErrInvalid = errors.New("invalid request")
	// ErrConflict: the object exists, is owned by GitOps, is suspended, or is
	// a bare Agent object with no HelmRelease behind it; force overrides
	// where documented.
	ErrConflict = errors.New("conflict")
	// ErrForbidden: the Kubernetes API refused the write for the identity
	// agent-manager runs with.
	ErrForbidden = errors.New("forbidden")
	// ErrUnsupported: the operation is not available on this installation.
	ErrUnsupported = errors.New("unsupported")
	// ErrApprovalUnavailable: a write needs muster's word on what an entry
	// of the agent's tool list selects (an Allow over a connector's Ask), and
	// muster cannot give it: not configured, unreachable, or approval
	// reported as unavailable. 503.
	ErrApprovalUnavailable = errors.New("approval_unavailable")
	// ErrCloneCredential: the installation's credential for a Git host cannot
	// clone the agent's skills (expired, revoked, missing or too narrow); an
	// operator fixes it. 503.
	ErrCloneCredential = errors.New("clone_credential_unusable")
	// ErrInvalidToken: the caller's own token is missing or was refused, so
	// a new one fixes it. No other missing or refused credential is one: a
	// 401 makes the client renew its token. 401.
	ErrInvalidToken = errors.New("invalid_token")
	// ErrGitOpsOwned: an apply-mode write targets a HelmRelease a Flux
	// Kustomization applies from git; the refusal names mode commit and the
	// repository and directory it would write. 409.
	ErrGitOpsOwned = errors.New("gitops_owned")
	// ErrAuthRequired: the person must sign in to another server first; the
	// refusal names it. A missing provider App grant is a
	// GrantRequiredError. 403.
	ErrAuthRequired = errors.New("auth_required")
)

// Write modes.
const (
	// ModeApply writes the objects live, as the caller.
	ModeApply = "apply"
	// ModeCommit writes them as files into the git repository that owns the
	// target and opens a pull request as the caller.
	ModeCommit = "commit"
)

// WriteOptions say how a write lands. Every write tool takes them.
type WriteOptions struct {
	// Mode is apply (default) or commit.
	Mode string `json:"mode,omitempty"`
	// DryRun returns the manifests and, in commit mode, the files and the
	// pull request that would be opened, and writes nothing.
	DryRun bool `json:"dryRun,omitempty"`
	// Repository (owner/name), Branch and Path name the commit target where
	// no Flux Kustomization owns the namespace yet; given, they override the
	// target derived from Flux. Commit mode only.
	Repository string `json:"repository,omitempty"`
	Branch     string `json:"branch,omitempty"`
	Path       string `json:"path,omitempty"`
}

// Labels and annotations the platform agrees on.
const (
	// IconURLAnnotation is the agent chart's contract for the avatar (the
	// template has no icon field), rendered on the Agent object by the
	// Generic chart beside mcp-toolkit's k8s.DisplayNameAnnotation and
	// k8s.TagsAnnotation, and read by the Dev Portal, Swarmgeist and
	// agent-manager.
	IconURLAnnotation = "ui.giantswarm.io/icon-url"
	// CreatedByAnnotation records who created an agent: on the HelmRelease
	// and, through the chart's annotations value, on the Agent object. Set
	// on create, never changed, and read for display and filtering only,
	// never for authorization.
	CreatedByAnnotation = "agent-platform.giantswarm.io/created-by"
	// CreatedByNameAnnotation is the creator's display name from the IdP,
	// under the same rules as CreatedByAnnotation, which stays the
	// identifier; absent when the IdP gave no name. Display only, never
	// for authorization.
	CreatedByNameAnnotation = "agent-platform.giantswarm.io/created-by-name"
	// HelmReleaseNameLabel / HelmReleaseNamespaceLabel are the Flux provenance
	// labels helm-controller stamps on every object a release renders.
	HelmReleaseNameLabel      = "helm.toolkit.fluxcd.io/name"
	HelmReleaseNamespaceLabel = "helm.toolkit.fluxcd.io/namespace"
	// KustomizationNameLabel names the Flux Kustomization that applies an
	// object from git, beside KustomizationNamespaceLabel. Whoever may write an
	// object may set it, so the writes count it only when that Kustomization
	// lists the object in its inventory (gitOpsRefusal, ownerLocation), and
	// the views report a release as the writes decide it (ownership).
	KustomizationNameLabel = flux.LabelName
	// PlatformManagedByLabel / PlatformManagedByValue mark a HelmRelease or
	// an Agent the Agent Platform ships: no write of agent-manager reaches it.
	PlatformManagedByLabel = "agent-platform.giantswarm.io/managed-by"
	PlatformManagedByValue = "agent-platform"
	// DefaultAgentLabel ("true") on an Agent marks the installation's
	// default agent, which clients preselect, reported as the Agent's
	// namespace/name. One is reported: a platform-owned one first, then the
	// first by namespace/name.
	DefaultAgentLabel = "agent-platform.giantswarm.io/default"
	// ManagedByLabel / ManagedByValue mark the HelmReleases and
	// OCIRepositories agent-manager created.
	ManagedByLabel = "app.kubernetes.io/managed-by"
	ManagedByValue = "agent-manager"
	// PortalManagedByValue is the ManagedByLabel value on models the
	// Backstage portal wrote: agent-manager may change them.
	PortalManagedByValue = "giantswarm-backstage"
	// OperatorObjectLabel marks what agent-platform-operator keeps in an
	// organization namespace (the agent chart's OCIRepository and the curated
	// copies among them): agent-manager never deletes or rewrites such an
	// object. The operator declares it in its internal controller package,
	// which is not importable.
	OperatorObjectLabel = "agent-platform.giantswarm.io/organization-object"
	// CuratedLabel ("true") marks an object of the platform namespace the
	// platform curates, such as the platform chart's EgressPolicies, which
	// agent-platform-operator copies into the organizations' namespaces:
	// agent-manager never rewrites or deletes such an object.
	CuratedLabel = "agent-platform.giantswarm.io/curated"
)

// The kinds an agent renders to.
const (
	kindOCIRepository   = "OCIRepository"
	kindRemoteMCPServer = "RemoteMCPServer"
)

// How an agent is managed.
const (
	// ManagedHelmRelease: a HelmRelease owns the agent and can be written live.
	ManagedHelmRelease = "helmrelease"
	// ManagedGitOps: the Flux Kustomization that the owning HelmRelease's
	// labels name lists it in its inventory; changes belong in git (mode
	// commit), and mode apply refuses it. A release whose labels that
	// Kustomization does not list (forged or left over) is ManagedHelmRelease:
	// mode apply writes it.
	ManagedGitOps = "gitops"
	// ManagedUnconfirmed: the owning HelmRelease's labels name a Flux
	// Kustomization that cannot confirm them: it is gone, has recorded no
	// inventory yet, or no reader may read it (HelmReleaseRef.GitOpsUnconfirmed
	// says why). Flux may apply the release, so mode apply refuses it
	// (gitops_owned): mode commit is the way to change it.
	ManagedUnconfirmed = "unconfirmed"
	// ManagedNone: a bare Agent object with no HelmRelease behind it.
	ManagedNone = "none"
	// ManagedUnknown: the caller may not read the HelmReleases, so whether
	// one owns the agent is not known (Agent.ReleaseWithheld says why).
	ManagedUnknown = "unknown"
	// ManagedPlatform: the agent ships with the Agent Platform (its
	// HelmRelease or Agent carries PlatformManagedByLabel); it is read-only here and
	// changes go through the platform's configuration.
	ManagedPlatform = "platform"
)

// RoleEditor is the agent-platform role that may read and write a
// namespace's agent HelmReleases and OCIRepositories.
const RoleEditor = "agent-platform:editor"

// GitSkill is a skill in a git repository. A write takes the repository and,
// optionally, a Ref to resolve or a Commit to pin; what is written and read
// back is always the Commit.
type GitSkill struct {
	// URL of the git repository (http or https).
	URL string `json:"url"`
	// Ref is a branch, tag or commit a write resolves to its head commit at
	// write time; empty (and no Commit) means the repository's default
	// branch. Never written: the pin is Commit.
	Ref string `json:"ref,omitempty"`
	// Commit is the full commit id (40 or 64 hex characters) the skill is
	// pinned to. Given by a caller who has one (list_skills reports it),
	// resolved from Ref otherwise.
	Commit string `json:"commit,omitempty"`
}

// Skill is one skills[] entry of the Generic chart values: a name, a
// subdirectory and exactly one source, git or OCI.
type Skill struct {
	// Name is the skill's name under the template (spec.skills[].name), the
	// directory it mounts under; defaults to the last path segment, else the
	// repository name. Unique per agent.
	Name string `json:"name,omitempty"`
	// Path is the subdirectory holding SKILL.md (git skills); empty for the
	// repository root. Relative, without "..".
	Path string `json:"path,omitempty"`
	// Git is the git source.
	Git *GitSkill `json:"git,omitempty"`
	// OCI is the OCI source: <registry>/<repository>@sha256:<digest> once
	// written; a write also takes <registry>/<repository>:<tag> and resolves
	// the digest.
	OCI string `json:"oci,omitempty"`
}

// Skills is an agent's skill list.
type Skills []Skill

// UnmarshalJSON accepts the list and explains the 0.x object shape
// ({refs, gitRefs, gitAuthSecretName}) to a caller still sending it.
func (s *Skills) UnmarshalJSON(b []byte) error {
	trimmed := bytes.TrimSpace(b)
	if len(trimmed) > 0 && trimmed[0] == '{' {
		var legacy struct {
			GitAuthSecretName json.RawMessage `json:"gitAuthSecretName"`
		}
		_ = json.Unmarshal(trimmed, &legacy)
		if len(legacy.GitAuthSecretName) > 0 && string(legacy.GitAuthSecretName) != "null" {
			return errors.New(gitAuthRefRemoved)
		}
		return errors.New(skillsShapeChanged)
	}
	var list []Skill
	if err := json.Unmarshal(b, &list); err != nil {
		return err
	}
	*s = list
	return nil
}

// Plugin is one plugins[] entry of the Generic chart values: a plugin at an
// immutable source plus, for an Agent Plugins format package, the names of
// its skills to enable. Its source is pinned at write time as a skill's is.
type Plugin struct {
	// Path is the plugin's directory within the artifact; empty for the root.
	Path string `json:"path,omitempty"`
	// Git is the git source: URL plus Ref (resolved at write time) or Commit.
	Git *GitSkill `json:"git,omitempty"`
	// OCI is the image reference; a tag is resolved to its digest.
	OCI string `json:"oci,omitempty"`
	// Skills names the skills an Agent Plugins format package enables;
	// optional, unique. A Claude Code format plugin loads whole and needs none.
	Skills []string `json:"skills,omitempty"`
}

// Plugins is an agent's plugin list.
type Plugins []Plugin

// Spec is what a caller provides to create an agent. Everything but Name and
// Toolset is optional; omitted fields keep the chart's defaults, and an
// omitted ModelConfig is the namespace default.
type Spec struct {
	// Location is the agent's namespace (empty selects the default managed
	// namespace) and, to run it on a workload cluster, the target cluster.
	// Fixed at create.
	Location
	// Name is the DNS-1123 technical name: the HelmRelease name and the
	// Agent object's name. The caller confirms it; agent-manager never
	// derives it.
	Name string `json:"name"`
	// DisplayName is the friendly Unicode name (max 63 chars).
	DisplayName string `json:"displayName,omitempty"`
	// Tags are free-form keywords (chart agent.tags, rendered as the
	// ui.giantswarm.io/tags annotation), normalized by tags.Normalize; the
	// chart schema judges their form.
	Tags []string `json:"tags,omitempty"`
	// Description goes to spec.template.description.
	Description string `json:"description,omitempty"`
	// SystemMessage is the system prompt (spec.template.systemPrompt); empty
	// keeps the chart default. At most MaxSystemMessageLength characters.
	SystemMessage string `json:"systemMessage,omitempty"`
	// ModelConfig names an existing kagent ModelConfig in the namespace;
	// empty selects the namespace default (the ModelConfig annotated
	// apov1alpha1.DefaultModelConfigAnnotation).
	ModelConfig string `json:"modelConfig,omitempty"`
	// Harness names the Harness of the namespace that runs the agent (chart
	// agent.harness, the Agent object's spec.harnessRef.name); empty selects
	// the platform Harness.
	Harness string `json:"harness,omitempty"`
	// IconURL is the avatar URL (chart agent.iconUrl, rendered as the
	// ui.giantswarm.io/icon-url annotation).
	IconURL string `json:"iconUrl,omitempty"`
	// Skills the agent mounts; every entry is pinned before it is written.
	Skills Skills `json:"skills,omitempty"`
	// Plugins the agent loads; every entry is pinned before it is written.
	Plugins Plugins `json:"plugins,omitempty"`
	// Egress lists the origins the agent may reach besides what its revision
	// compiles (chart value agent.egress, the EgressPolicy <agent>-egress): HTTP(S)
	// origins such as https://github.com:443 or https://*.githubusercontent.com,
	// and TLS passthrough destinations such as tls://db.example.com:5432.
	Egress []string `json:"egress,omitempty"`
	// EgressPolicyRefs names EgressPolicies of the agent's namespace whose
	// origins the agent may also reach (chart value agent.egressPolicyRefs,
	// the Agent's spec.egressPolicyRefs). Each must exist, read as the
	// caller (list_egress_policies); an agent on a coding Harness takes
	// curated ones only (EgressPolicy.Curated).
	EgressPolicyRefs []string `json:"egressPolicyRefs,omitempty"`
	// Connectors names RemoteMCPServers of the agent's organization namespace
	// the agent binds beside muster (chart value extraTools, one
	// {mcp: {server: {kind: RemoteMCPServer, name}}} entry each). Each must
	// exist, read as the caller (list_organization_connectors); an agent on a
	// coding Harness, outside an organization namespace or on a workload
	// cluster takes none.
	Connectors []string `json:"connectors,omitempty"`
	// GitAuthSecretName names the Secret in the agent's namespace whose key
	// `token` reads the agent's private git skills and plugins on one host
	// (chart value skillsGitAuthSecretRef.name, or an entry of
	// skillsGitAuthSecretRefs with sources on several hosts). Empty selects,
	// for github.com, the installation's
	// (ComposeConfig.SkillsGitAuthSecretName).
	GitAuthSecretName string `json:"gitAuthSecretName,omitempty"`
	// GitAuthHost is the host GitAuthSecretName's token is for, with its port
	// unless that is 443. Needed when the git sources are on several hosts.
	GitAuthHost string `json:"gitAuthHost,omitempty"`
	// Toolset is the list of selectors that bounds which of the gateway's
	// tools the agent can use (written as the chart value `tools`). Deprecated: Tools
	// with entries without settings; one of the two is required on create.
	Toolset []string `json:"toolset,omitempty"`
	// Tools is the agent's tool list (chart value `tools`): selectors, each
	// optionally with an approval setting.
	Tools ToolList `json:"tools,omitempty"`
	// ToolApproval is the setting of the entries without their own (chart
	// value `toolApproval`): Ask or Block on a create; an allowing default is granted
	// only through set_agent_approval.
	ToolApproval string `json:"toolApproval,omitempty"`
	// DeprecatedDefault is ToolApproval under its former name.
	DeprecatedDefault string `json:"default,omitempty"`
	// DefaultWorkspace is the workspace, <namespace>/<name> in the agent's
	// namespace, a start_session that names none starts in
	// (DefaultWorkspaceAnnotation). Empty: no default.
	DefaultWorkspace string `json:"defaultWorkspace,omitempty"`
	// DefaultToolchains are the toolchains, name[@version] (latest without
	// one), a start_session that names none starts with
	// (DefaultToolchainsAnnotation). Empty: none.
	DefaultToolchains []string `json:"defaultToolchains,omitempty"`
	// Labels / Annotations are merged onto the Agent object by the chart.
	Labels      map[string]string `json:"labels,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`

	// Removed arguments: they only exist so that a caller still passing them
	// is told why they are gone (see rejectRemoved) instead of getting an
	// "unknown field" error.
	RemovedToolNames json.RawMessage `json:"toolNames,omitempty"`
	RemovedRuntime   json.RawMessage `json:"runtime,omitempty"`

	WriteOptions
}

// Update is a partial change to an existing agent: nil pointers leave the
// current value; a pointer to an empty value clears it (falls back to the
// chart default). Skills, Plugins, Egress and Toolset replace the whole list (an
// empty toolset is refused: use preset:none).
type Update struct {
	Location
	Name string `json:"name"`
	// ETag, when set, is the release etag the caller read (get_agent's
	// etag): a release with another one refuses the write as a conflict,
	// checked against the live release on every attempt of the write. It
	// replaces ExpectedGeneration, which is ignored when ETag is set.
	ETag string `json:"etag,omitempty"`
	// ExpectedGeneration, when set, is the release generation the caller
	// read (get_agent's generation): a release at another one refuses the
	// write as a conflict, checked against the live release on every
	// attempt of the write. Replaced by ETag; it will be removed.
	ExpectedGeneration *int64  `json:"expectedGeneration,omitempty"`
	DisplayName        *string `json:"displayName,omitempty"`
	Description        *string `json:"description,omitempty"`
	SystemMessage      *string `json:"systemMessage,omitempty"`
	ModelConfig        *string `json:"modelConfig,omitempty"`
	// Tags replaces the agent's whole tag list; empty clears it.
	Tags *[]string `json:"tags,omitempty"`
	// Harness moves the agent to another Harness of its namespace after the
	// checks a create on it runs; "" selects the platform Harness. Sessions
	// that exist keep the revision they started on.
	Harness *string  `json:"harness,omitempty"`
	IconURL *string  `json:"iconUrl,omitempty"`
	Skills  *Skills  `json:"skills,omitempty"`
	Plugins *Plugins `json:"plugins,omitempty"`
	// Egress replaces the agent's whole egress list; empty clears it.
	Egress *[]string `json:"egress,omitempty"`
	// EgressPolicyRefs replaces the agent's whole list of EgressPolicy names;
	// empty clears it.
	EgressPolicyRefs *[]string `json:"egressPolicyRefs,omitempty"`
	// Connectors replaces the agent's connector bindings; empty removes them.
	// Its other extraTools entries stay.
	Connectors *[]string `json:"connectors,omitempty"`
	// GitAuthSecretName replaces the skills credential Secret; empty clears it
	// back to the installation's.
	GitAuthSecretName *string `json:"gitAuthSecretName,omitempty"`
	// GitAuthHost is the host GitAuthSecretName is for, as in Spec: with it
	// only that host's Secret is replaced or cleared.
	GitAuthHost string `json:"gitAuthHost,omitempty"`
	// Toolset replaces the tool list with entries without settings
	// (deprecated: Tools).
	Toolset *[]string `json:"toolset,omitempty"`
	// Tools replaces the whole tool list.
	Tools *ToolList `json:"tools,omitempty"`
	// ToolApproval replaces the setting of the entries without their own; "" removes it.
	ToolApproval *string `json:"toolApproval,omitempty"`
	// DeprecatedDefault is ToolApproval under its former name.
	DeprecatedDefault *string `json:"default,omitempty"`
	// DefaultWorkspace replaces the agent's default workspace; empty
	// removes it.
	DefaultWorkspace *string `json:"defaultWorkspace,omitempty"`
	// DefaultToolchains replaces the agent's default toolchains; an empty
	// list removes them.
	DefaultToolchains *[]string          `json:"defaultToolchains,omitempty"`
	Labels            *map[string]string `json:"labels,omitempty"`
	Annotations       *map[string]string `json:"annotations,omitempty"`
	// RefreshSkills re-resolves every git skill and git plugin of the agent
	// to the head of its repository's default branch — an entry passed in
	// Skills or Plugins with a Ref goes to that ref's head — and changes
	// nothing else on the release.
	RefreshSkills bool `json:"refreshSkills,omitempty"`
	// NewPullRequest, in mode commit, refuses the write as a conflict when a
	// pull request of the agent is open, instead of adding to it: that pull
	// request may hold a change the write, planned on the base, would undo.
	NewPullRequest bool `json:"newPullRequest,omitempty"`
	// OnlySharedReferences writes nothing, live or in git, unless the save
	// adds the shared skills credential's reference to a git source that the
	// values it starts from lack: the answer then has no changes and no
	// commit. A dry run still reports the whole save.
	OnlySharedReferences bool `json:"onlySharedReferences,omitempty"`
	// FileRevision, in a dry run of mode commit, reads the release's file at
	// this commit of the base (a full commit SHA, such as the revision a Flux
	// Kustomization last attempted) instead of at the base's head.
	FileRevision string `json:"fileRevision,omitempty"`
	// KeepCredentials, while shared credentials are enabled, refuses the save
	// when it would replace a source's own credentialRef, or remove the
	// agent's skillsGitAuthSecretRef while a git source would not get the
	// shared reference in its place.
	KeepCredentials bool `json:"keepCredentials,omitempty"`
	// KeepGrants refuses the save, at a dry run and at the write, when it
	// would drop an approval grant of the agent (one the caller may not keep,
	// such as a connector's grant without connector-admin rights).
	KeepGrants bool `json:"keepGrants,omitempty"`
	// Removed arguments: see Spec.
	RemovedToolNames json.RawMessage `json:"toolNames,omitempty"`
	RemovedRuntime   json.RawMessage `json:"runtime,omitempty"`
	// Force writes to a suspended HelmRelease anyway. A GitOps-owned one is
	// never written live: mode commit changes it in git.
	Force bool `json:"force,omitempty"`

	WriteOptions

	// tool names the MCP tool (or REST route) the save came through, for
	// messages and logs.
	tool string
	// granted is set_agent_approval's checked grants, per entry: such a
	// save may write an Allow over a connector's Ask.
	granted map[string][]Connector
	// approval marks set_agent_approval's save.
	approval bool
	// expectTools and expectToolApproval are the list and toolApproval
	// set_agent_approval checked: the save is refused as a conflict when the
	// release holds another list by the time it is written.
	expectTools        *ToolList
	expectToolApproval string
}

// An explicit assignment still counts as a save when its value is unchanged.
func (u Update) hasValueFields() bool {
	return u.DisplayName != nil || u.Description != nil || u.SystemMessage != nil || u.ModelConfig != nil ||
		u.Tags != nil || u.Harness != nil || u.IconURL != nil || u.Skills != nil || u.Plugins != nil ||
		u.Egress != nil || u.EgressPolicyRefs != nil || u.Connectors != nil || u.GitAuthSecretName != nil || u.GitAuthHost != "" ||
		u.Toolset != nil || u.Tools != nil || u.ToolApproval != nil || u.DefaultWorkspace != nil ||
		u.DefaultToolchains != nil || u.Labels != nil || u.Annotations != nil || u.RefreshSkills
}

// Condition is a Kubernetes-style status condition, flattened.
type Condition struct {
	Type               string `json:"type"`
	Status             string `json:"status"`
	Reason             string `json:"reason,omitempty"`
	Message            string `json:"message,omitempty"`
	LastTransitionTime string `json:"lastTransitionTime,omitempty"`
	ObservedGeneration int64  `json:"observedGeneration,omitempty"`
}

// ChartRef is a HelmRelease's spec.chartRef.
type ChartRef struct {
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	Namespace string `json:"namespace,omitempty"`
}

// HelmReleaseRef is what an agent view says about its owning release.
type HelmReleaseRef struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	// Ready mirrors the Ready condition; nil while unreported.
	Ready   *bool  `json:"ready"`
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
	// ChartVersion is the deployed chart version (last history entry), else
	// the last attempted revision.
	ChartVersion          string `json:"chartVersion,omitempty"`
	LastAttemptedRevision string `json:"lastAttemptedRevision,omitempty"`
	Suspended             bool   `json:"suspended"`
	// GitOpsOwned: the Flux Kustomization that the release's labels name
	// lists it in its inventory (Agent.Managed is gitops unless platform).
	GitOpsOwned bool `json:"gitOpsOwned"`
	// GitOpsUnconfirmed says why the release's Flux labels cannot be
	// confirmed (Agent.Managed is unconfirmed unless platform); absent when
	// they can, or when it carries none.
	GitOpsUnconfirmed string `json:"gitOpsUnconfirmed,omitempty"`
	// Deleting is true while helm-controller uninstalls the release (the
	// HelmRelease carries a deletionTimestamp); the template disappears with
	// it.
	Deleting bool      `json:"deleting"`
	ChartRef *ChartRef `json:"chartRef,omitempty"`
}

// ObjectStatus is the Agent object's own status: what its Harness reports on
// it (Accepted, ResolvedRefs, Compatible, then Ready once the golden snapshot
// exists) and the generations that say whether kagent has caught up.
type ObjectStatus struct {
	// Exists is false while the HelmRelease has not rendered the Agent yet.
	Exists             bool  `json:"exists"`
	Generation         int64 `json:"generation,omitempty"`
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// Harness is spec.harnessRef.name, the Harness that runs the agent.
	Harness string `json:"harness,omitempty"`
	// Ready / Accepted / ResolvedRefs / Compatible mirror the conditions; nil
	// while unreported.
	Ready        *bool `json:"ready"`
	Accepted     *bool `json:"accepted"`
	ResolvedRefs *bool `json:"resolvedRefs"`
	Compatible   *bool `json:"compatible"`
	// DesiredRevision is the revision compiled from the current generation;
	// LatestSuccessfulRevision the last one that became ready.
	DesiredRevision          string      `json:"desiredRevision,omitempty"`
	LatestSuccessfulRevision string      `json:"latestSuccessfulRevision,omitempty"`
	Conditions               []Condition `json:"conditions,omitempty"`
	// Warnings are the Harness's non-blocking compatibility decisions.
	Warnings []string `json:"warnings,omitempty"`
	// GitSources are the git sources of the rendered skills and plugins
	// (spec.template.skills and spec.template.plugins): what the values
	// became once the chart rendered them.
	GitSources []RenderedGitSource `json:"gitSources,omitempty"`
}

// RenderedGitSource is one git source of a rendered Agent's skill or plugin.
type RenderedGitSource struct {
	// Kind is skill or plugin.
	Kind   string `json:"kind"`
	Name   string `json:"name,omitempty"`
	URL    string `json:"url"`
	Commit string `json:"commit,omitempty"`
	// Path is the source's path in the repository.
	Path string `json:"path,omitempty"`
	// CredentialRef and CredentialKey are the Secret and key the source
	// reads with; empty for a public source.
	CredentialRef string `json:"credentialRef,omitempty"`
	CredentialKey string `json:"credentialKey,omitempty"`
}

// ToolBinding is one MCP tool binding of the template (spec.template.tools[].mcp).
type ToolBinding struct {
	// Server is the RemoteMCPServer bound (same namespace).
	Server string `json:"server"`
	// Tools narrows the binding to these tools; empty is every tool.
	Tools []string `json:"tools,omitempty"`
}

// Agent is the read model of one agent.
type Agent struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	// Target is the workload cluster the agent runs on; absent on the
	// installation's own cluster.
	Target
	// Exists is false while the HelmRelease has not rendered the Agent
	// object yet (or failed to).
	Exists      bool   `json:"exists"`
	DisplayName string `json:"displayName,omitempty"`
	// Tags are the agent's tags: the release's agent.tags, which an update
	// writes, else the Agent's k8s.TagsAnnotation; empty when the embedded
	// chart has no tag rule.
	Tags        []string `json:"tags,omitempty"`
	Description string   `json:"description,omitempty"`
	// CreatedBy is the caller who created the agent (CreatedByAnnotation);
	// empty for an agent created before it was recorded.
	CreatedBy string `json:"createdBy,omitempty"`
	// CreatedByName is the creator's display name
	// (CreatedByNameAnnotation); display only, never for authorization.
	CreatedByName string `json:"createdByName,omitempty"`
	// DefaultWorkspace is the workspace a start_session that names none
	// starts in (DefaultWorkspaceAnnotation); the owning HelmRelease's value,
	// else the Agent object's.
	DefaultWorkspace string `json:"defaultWorkspace,omitempty"`
	// DefaultToolchains are the toolchains a start_session that names none
	// starts with (DefaultToolchainsAnnotation), as DefaultWorkspace is read;
	// ImplicitDefaultToolchain for an agent without them.
	DefaultToolchains []string `json:"defaultToolchains,omitempty"`
	// DefaultToolchainsImplicit is true when DefaultToolchains is the
	// installation's default, the agent naming none.
	DefaultToolchainsImplicit bool   `json:"defaultToolchainsImplicit,omitempty"`
	ModelConfig               string `json:"modelConfig,omitempty"`
	IconURL                   string `json:"iconUrl,omitempty"`
	SystemMessage             string `json:"systemMessage,omitempty"`
	// Harness is the Harness that runs the agent (spec.harnessRef.name, else
	// the chart value agent.harness while nothing is rendered).
	Harness string `json:"harness,omitempty"`
	// Skills as pinned: git skills by commit, OCI skills by digest.
	Skills Skills `json:"skills,omitempty"`
	// Plugins as pinned.
	Plugins Plugins `json:"plugins,omitempty"`
	// Egress is the origins of the EgressPolicy <agent>-egress, spec.egress on
	// kagent 1 (the chart value agent.egress while nothing is rendered).
	Egress []string `json:"egress,omitempty"`
	// EgressPolicyRefs are the names of the Agent's spec.egressPolicyRefs (the
	// chart value agent.egressPolicyRefs while nothing is rendered).
	EgressPolicyRefs []string `json:"egressPolicyRefs,omitempty"`
	// Connectors are the RemoteMCPServers of the agent's namespace that its
	// release binds beside muster: the extraTools entries of the mcp shape on
	// a RemoteMCPServer, read from the HelmRelease values.
	Connectors []string `json:"connectors,omitempty"`
	// Toolset is the toolset the agent declares: the owning HelmRelease's
	// `toolset` value, or, for a bare Agent object, the X-Muster-Toolset
	// header of the agent's RemoteMCPServer. Absent when none is declared.
	Toolset []string `json:"toolset,omitempty"`
	// ImplicitFullAccess is true when the agent declares no toolset but binds
	// muster: its meta-tools see every tool the gateway exposes to the
	// caller. Such agents predate toolsets and still need one assigned.
	ImplicitFullAccess bool `json:"implicitFullAccess,omitempty"`
	// ToolsetBound is true where the installation binds the toolset to each
	// session at its start: muster resolves every request of the session's
	// sandbox within it, header or not, and a change applies to new
	// sessions. False: the toolset is declared by the agent's runtime.
	ToolsetBound bool `json:"toolsetBound,omitempty"`
	// Tools are the template's MCP bindings (unchanged since before tool
	// approval: the field keeps its meaning for existing clients).
	Tools []ToolBinding `json:"tools,omitempty"`
	// ToolSettings is the agent's tool list as its release stores it
	// (`tools`, else `toolset` without settings), each entry optionally with
	// its approval setting; absent without a release.
	ToolSettings ToolList `json:"toolSettings,omitempty"`
	// ToolApproval is the approval setting of the entries without their own.
	ToolApproval string `json:"toolApproval,omitempty"`
	// DeprecatedDefaultApproval repeats ToolApproval under its former name.
	DeprecatedDefaultApproval string `json:"defaultApproval,omitempty"`
	// Grants are the agent's approval grants that hold: a connector admin's
	// Allow over that connector's Ask, per entry.
	Grants []GrantView `json:"grants,omitempty"`
	// ApprovalSettings is true when the release's chart takes toolApproval and
	// the installation binds settings to sessions; Managed says whether
	// agent-manager may write the release. Settings of an older release may still be enforced
	// (ApprovalEnforcement).
	ApprovalSettings bool `json:"approvalSettings,omitempty"`
	// ApprovalEnforcement says whether the agent's settings are bound to its
	// sessions: enforced (this agent-manager binds approval settings and the
	// agent's release takes them and runs a chart that does), not-enforced
	// (no binding, no release, spec.valuesFrom, or a chart without `tools`: a
	// session start of an agent with settings is refused), or pending (the
	// release has not run its current generation yet, so its chart is not
	// confirmed).
	ApprovalEnforcement string `json:"approvalEnforcement,omitempty"`
	// ApprovalEnforced is ApprovalEnforcement as a boolean: true when
	// enforced, false when not, left out while pending.
	ApprovalEnforced *bool `json:"approvalEnforced,omitempty"`
	// Generation is the owning HelmRelease's metadata.generation, which
	// update_agent, update_agent_access and set_agent_approval take as
	// expectedGeneration; absent for a bare Agent.
	Generation int64 `json:"generation,omitempty"`
	// ETag is the owning HelmRelease's opaque etag (releaseETag), which
	// update_agent, update_agent_access, set_agent_approval and delete_agent
	// take back as etag to refuse a stale write; for a bare Agent, the Agent
	// object's (bareAgentETag), which delete_agent takes.
	ETag string `json:"etag,omitempty"`
	// release is the owning HelmRelease's uid and generation, which the
	// grants are keyed and checked by, and whether it takes valuesFrom.
	releaseUID        string
	releaseGeneration int64
	releaseValuesFrom bool
	// releaseHasTools: the release values carry `tools`; releaseChart is the
	// chart version it last ran; releaseRan: it ran its current generation.
	releaseFound    bool
	releaseHasTools bool
	// toolsetUnknown: the Agent binds its RemoteMCPServer, which is not there,
	// or is not rendered and its values do not say.
	toolsetUnknown bool
	// rendersFullAccess: the rendered server has no toolset header, whatever
	// the values declare.
	rendersFullAccess bool
	releaseChart      string
	releaseRan        bool
	// Ready is the Agent object's verdict (Ready and the desired revision is
	// the latest successful one); nil while the object is absent or its
	// Harness has not reported.
	Ready *bool `json:"ready"`
	// Status is the Agent object's status, when it exists.
	Status *ObjectStatus `json:"status,omitempty"`
	// Managed is helmrelease, gitops, unconfirmed, platform, none or
	// unknown.
	Managed string `json:"managed"`
	// Default: the installation's default agent, which clients preselect.
	Default     bool            `json:"default,omitempty"`
	HelmRelease *HelmReleaseRef `json:"helmRelease,omitempty"`
	// Values are the HelmRelease's inline values (the chart contract), when a
	// HelmRelease owns the agent.
	Values map[string]any `json:"values,omitempty"`
	// ReleaseWithheld explains a denied Flux read. HelmRelease and Values
	// are absent; Managed is unknown unless the Agent is platform-owned.
	ReleaseWithheld string `json:"releaseWithheld,omitempty"`
}

// AgentSummary is an agent as list_agents reports it unless asked for
// details: what tells the agents apart, without the system prompt, the
// skills, the status details and the values get_agent reports.
type AgentSummary struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	Target
	Exists                    bool        `json:"exists"`
	DisplayName               string      `json:"displayName,omitempty"`
	Tags                      []string    `json:"tags,omitempty"`
	Description               string      `json:"description,omitempty"`
	CreatedBy                 string      `json:"createdBy,omitempty"`
	CreatedByName             string      `json:"createdByName,omitempty"`
	DefaultWorkspace          string      `json:"defaultWorkspace,omitempty"`
	DefaultToolchains         []string    `json:"defaultToolchains,omitempty"`
	DefaultToolchainsImplicit bool        `json:"defaultToolchainsImplicit,omitempty"`
	ModelConfig               string      `json:"modelConfig,omitempty"`
	Harness                   string      `json:"harness,omitempty"`
	Toolset                   []string    `json:"toolset,omitempty"`
	ToolSettings              ToolList    `json:"toolSettings,omitempty"`
	ToolApproval              string      `json:"toolApproval,omitempty"`
	DeprecatedDefaultApproval string      `json:"defaultApproval,omitempty"`
	Grants                    []GrantView `json:"grants,omitempty"`
	ApprovalSettings          bool        `json:"approvalSettings,omitempty"`
	ApprovalEnforcement       string      `json:"approvalEnforcement,omitempty"`
	ApprovalEnforced          *bool       `json:"approvalEnforced,omitempty"`
	Generation                int64       `json:"generation,omitempty"`
	ETag                      string      `json:"etag,omitempty"`
	Connectors                []string    `json:"connectors,omitempty"`
	ImplicitFullAccess        bool        `json:"implicitFullAccess,omitempty"`
	ToolsetBound              bool        `json:"toolsetBound,omitempty"`
	Ready                     *bool       `json:"ready"`
	Managed                   string      `json:"managed"`
	Default                   bool        `json:"default,omitempty"`
	// The owning HelmRelease's state, when it needs attention: suspended,
	// being uninstalled, or not Ready (its reason and message).
	Suspended       bool   `json:"suspended,omitempty"`
	Deleting        bool   `json:"deleting,omitempty"`
	ReleaseReason   string `json:"releaseReason,omitempty"`
	ReleaseMessage  string `json:"releaseMessage,omitempty"`
	ReleaseWithheld string `json:"releaseWithheld,omitempty"`
	// GitOpsUnconfirmed is HelmReleaseRef.GitOpsUnconfirmed.
	GitOpsUnconfirmed string `json:"gitOpsUnconfirmed,omitempty"`
}

// Summary is the agent as an AgentSummary.
func (a Agent) Summary() AgentSummary {
	s := AgentSummary{
		Name:                      a.Name,
		Namespace:                 a.Namespace,
		Target:                    a.Target,
		Exists:                    a.Exists,
		DisplayName:               a.DisplayName,
		Tags:                      a.Tags,
		Description:               a.Description,
		CreatedBy:                 a.CreatedBy,
		CreatedByName:             a.CreatedByName,
		DefaultWorkspace:          a.DefaultWorkspace,
		DefaultToolchains:         a.DefaultToolchains,
		DefaultToolchainsImplicit: a.DefaultToolchainsImplicit,
		ModelConfig:               a.ModelConfig,
		Harness:                   a.Harness,
		Toolset:                   a.Toolset,
		ToolSettings:              a.ToolSettings,
		ToolApproval:              a.ToolApproval,
		DeprecatedDefaultApproval: a.DeprecatedDefaultApproval,
		Grants:                    a.Grants,
		ApprovalSettings:          a.ApprovalSettings,
		ApprovalEnforcement:       a.ApprovalEnforcement,
		ApprovalEnforced:          a.ApprovalEnforced,
		Generation:                a.Generation,
		ETag:                      a.ETag,
		Connectors:                a.Connectors,
		ImplicitFullAccess:        a.ImplicitFullAccess,
		ToolsetBound:              a.ToolsetBound,
		Ready:                     a.Ready,
		Managed:                   a.Managed,
		ReleaseWithheld:           a.ReleaseWithheld,
		Default:                   a.Default,
	}
	if hr := a.HelmRelease; hr != nil {
		s.Suspended = hr.Suspended
		s.Deleting = hr.Deleting
		s.GitOpsUnconfirmed = hr.GitOpsUnconfirmed
		if hr.Ready != nil && !*hr.Ready {
			s.ReleaseReason = hr.Reason
			s.ReleaseMessage = hr.Message
		}
	}
	return s
}

// Summaries maps Summary over a list.
func Summaries(list []Agent) []AgentSummary {
	out := make([]AgentSummary, 0, len(list))
	for _, a := range list {
		out = append(out, a.Summary())
	}
	return out
}

// ModelConfig is a kagent ModelConfig an agent can reference.
type ModelConfig struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	Provider  string `json:"provider,omitempty"`
	Model     string `json:"model,omitempty"`
	// Accepted and ResolvedRefs mirror the kagent conditions; nil while
	// unreported. Message is the Accepted condition's.
	Accepted     *bool  `json:"accepted"`
	ResolvedRefs *bool  `json:"resolvedRefs"`
	Message      string `json:"message,omitempty"`
	ManagedBy    string `json:"managedBy,omitempty"`
	// Default: the namespace default a create without a modelConfig takes,
	// the one ModelConfig marked apov1alpha1.DefaultModelConfigAnnotation.
	Default bool `json:"default"`
	// DisplayName is the name people see, annotation k8s.DisplayNameAnnotation.
	DisplayName string `json:"displayName,omitempty"`
	// MaxTokens is the token limit of an answer, the provider block's
	// maxTokens; 0 when unset (the provider's default).
	MaxTokens int64 `json:"maxTokens,omitempty"`
	// PromptCaching is the provider block's promptCaching (Anthropic and
	// Bedrock), false when unset; nil for a provider without the setting.
	// CacheTTL is its cache time, given while caching is on.
	PromptCaching *bool  `json:"promptCaching,omitempty"`
	CacheTTL      string `json:"cacheTTL,omitempty"`
	// CredentialSecret and CredentialKey name the Secret and its key that hold
	// the model's API key (spec.apiKeySecret, spec.apiKeySecretKey); empty for
	// a model without one; the key only with the Secret's name. The names
	// only: the Secret is never read.
	CredentialSecret string `json:"credentialSecret,omitempty"`
	CredentialKey    string `json:"credentialKey,omitempty"`
	// ETag is the ModelConfig's etag (ModelConfigETag), for the etag of
	// delete_organization_object.
	ETag string `json:"etag,omitempty"`
}

// EgressPolicy is a kagent EgressPolicy as list_egress_policies reports it:
// the origins an agent that picks it may reach.
type EgressPolicy struct {
	Name         string              `json:"name"`
	Namespace    string              `json:"namespace"`
	Destinations []EgressDestination `json:"destinations"`
	ManagedBy    string              `json:"managedBy,omitempty"`
	// Curated marks a policy the platform curates (CuratedLabel "true") or
	// agent-platform-operator's copy of one (OperatorObjectLabel): read-only
	// to every agent-manager write, and the only kind an agent on a coding
	// Harness may pick.
	Curated bool `json:"curated,omitempty"`
	// ETag is the EgressPolicy's etag (k8s.ETag), for the etag of
	// delete_organization_object.
	ETag string `json:"etag,omitempty"`
}

// EgressDestination is one origin of an EgressPolicy. CredentialHeader names
// the request header the egress gateway fills with a credential, when the
// origin carries one; the value comes from the Secret and key
// CredentialSecret and CredentialKey name (the key only with the Secret's
// name, as on a ModelConfig), or from CredentialProvider. The names only:
// the Secret is never read. Overrides replace that credential on the
// requests under their path prefix.
type EgressDestination struct {
	Origin             string                    `json:"origin"`
	CredentialHeader   string                    `json:"credentialHeader,omitempty"`
	CredentialSecret   string                    `json:"credentialSecret,omitempty"`
	CredentialKey      string                    `json:"credentialKey,omitempty"`
	CredentialProvider *EgressCredentialProvider `json:"credentialProvider,omitempty"`
	Overrides          []EgressOverride          `json:"overrides,omitempty"`
}

// EgressCredentialProvider is an authentication's credentialProvider: the
// external credential provider registered with the egress gateway by Name,
// which serves the credential Path names for the Session's actor.
type EgressCredentialProvider struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

// EgressOverride is one of a destination's overrides: the credential of the
// requests whose path starts with PathPrefix, named as on the destination.
type EgressOverride struct {
	PathPrefix         string                    `json:"pathPrefix"`
	CredentialHeader   string                    `json:"credentialHeader,omitempty"`
	CredentialSecret   string                    `json:"credentialSecret,omitempty"`
	CredentialKey      string                    `json:"credentialKey,omitempty"`
	CredentialProvider *EgressCredentialProvider `json:"credentialProvider,omitempty"`
}

// Manifests are the objects a create/update applies, as YAML, plus the values.
type Manifests struct {
	OCIRepository string         `json:"ociRepository"`
	HelmRelease   string         `json:"helmRelease"`
	Values        map[string]any `json:"values"`
}

// ValidateResult is a dry run: nothing was written.
type ValidateResult struct {
	ApprovalChecked bool           `json:"approvalChecked,omitempty"`
	Refused         []string       `json:"refused,omitempty"`
	Dropped         []DroppedGrant `json:"dropped,omitempty"`
	Valid           bool           `json:"valid"`
	// Mode is create or update.
	Mode string `json:"mode"`
	// Errors lists every schema violation and precondition failure.
	Errors []string `json:"errors,omitempty"`
	// Notes lists the checks the dry run could not make, such as the name
	// check for a caller who may not read the namespace's releases, and a
	// ModelConfig that is not ResolvedRefs=True.
	Notes []string `json:"notes,omitempty"`
	// ModelConfig is the ModelConfig a create would write;
	// ModelConfigFromDefault: the namespace default, the request naming none.
	ModelConfig            string `json:"modelConfig,omitempty"`
	ModelConfigFromDefault bool   `json:"modelConfigFromDefault,omitempty"`
	// SchemaVersion / SchemaSource say which chart schema judged the values.
	SchemaVersion string    `json:"schemaVersion"`
	SchemaSource  string    `json:"schemaSource"`
	Manifests     Manifests `json:"manifests"`
}

// CreateResult reports what a create applied.
type CreateResult struct {
	Agent     Agent     `json:"agent"`
	Manifests Manifests `json:"manifests"`
	// Created says which objects were new; the OCIRepository is shared per
	// namespace and reused when it exists.
	Created struct {
		OCIRepository bool `json:"ociRepository"`
		HelmRelease   bool `json:"helmRelease"`
	} `json:"created"`
	Status *Status `json:"status,omitempty"`
	// ModelConfig is the ModelConfig written into the agent;
	// ModelConfigFromDefault: the namespace default, the request naming none.
	ModelConfig            string `json:"modelConfig"`
	ModelConfigFromDefault bool   `json:"modelConfigFromDefault,omitempty"`
	// OCIRepositoryKept, in mode commit, names the file of the chart source
	// in agent-manager's directory that the create leaves as it is, and why:
	// it holds more than that chart source alone (DeleteResult's field of the
	// same name).
	OCIRepositoryKept string `json:"ociRepositoryKept,omitempty"`
	// RequestedBy is the authenticated caller the write ran as (email, else
	// subject); empty when the server runs without OAuth.
	RequestedBy string `json:"requestedBy,omitempty"`
	WriteOutcome
}

// WriteOutcome is how a write landed: its mode, whether it was a dry run
// (Created, the deleted flags and the agent then say what would happen) and,
// in commit mode, the pull request.
type WriteOutcome struct {
	Mode   string        `json:"mode"`
	DryRun bool          `json:"dryRun"`
	Commit *CommitResult `json:"commit,omitempty"`
	// SourceEvidence is "recorded" when the private source preflight's
	// evidence was stored before the write; empty when none applies.
	SourceEvidence string `json:"sourceEvidence,omitempty"`
}

// UpdateResult reports before/after values of an update.
type UpdateResult struct {
	Agent     Agent          `json:"agent"`
	Before    map[string]any `json:"before"`
	After     map[string]any `json:"after"`
	Changed   []string       `json:"changed"`
	Manifests Manifests      `json:"manifests"`
	// Grants are the agent's grants after the save; Dropped the grants the
	// save removed.
	Grants  []GrantView    `json:"grants,omitempty"`
	Dropped []DroppedGrant `json:"dropped,omitempty"`
	// SessionSync says whether the agent's running Sessions were told the
	// grants left (sessionsUpdated, warnings).
	SessionSync
	// RequestedBy is the authenticated caller the write ran as.
	RequestedBy string `json:"requestedBy,omitempty"`
	WriteOutcome
}

// DeleteResult reports what a delete removed.
type DeleteResult struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	Target
	HelmReleaseDeleted bool `json:"helmReleaseDeleted"`
	// AgentDeleted: the Agent object was deleted directly (a bare one, or the
	// rendered objects of a suspended release, both with force).
	AgentDeleted           bool `json:"agentDeleted"`
	RemoteMCPServerDeleted bool `json:"remoteMcpServerDeleted"`
	OCIRepositoryDeleted   bool `json:"ociRepositoryDeleted"`
	// OCIRepositoryKept explains why the chart source stays (other agents
	// reference it, or it could not be checked; in mode commit also a file
	// of it in git that holds more than the chart source, or none).
	OCIRepositoryKept string `json:"ociRepositoryKept,omitempty"`
	// Dropped are the grants the delete removed.
	Dropped []DroppedGrant `json:"dropped,omitempty"`
	// SessionSync says whether the agent's running Sessions were told to drop
	// its grants.
	SessionSync
	// RequestedBy is the authenticated caller the delete ran as.
	RequestedBy string `json:"requestedBy,omitempty"`
	WriteOutcome
}

// Verdicts of a status check.
const (
	VerdictReady       = "ready"
	VerdictProgressing = "progressing"
	VerdictFailed      = "failed"
	VerdictUnknown     = "unknown"
)

// Status is the compact verdict of get_agent_status.
type Status struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	Target
	// Verdict is ready, progressing, failed or unknown.
	Verdict string `json:"verdict"`
	// Summary is one sentence a human or an agent can act on.
	Summary     string             `json:"summary"`
	Agent       *ObjectStatus      `json:"agent,omitempty"`
	HelmRelease *HelmReleaseStatus `json:"helmRelease,omitempty"`
	Events      []Event            `json:"events,omitempty"`
	// ReleaseWithheld is Agent.ReleaseWithheld: set when HelmRelease is not
	// reported because the caller may not read it.
	ReleaseWithheld string `json:"releaseWithheld,omitempty"`

	// sourceFailure is the Ready condition of a chart source that reports a
	// failure while the HelmRelease waits for it.
	sourceFailure *Condition
}

// HelmReleaseStatus is the release's conditions and recent history.
type HelmReleaseStatus struct {
	Exists bool `json:"exists"`
	// Generation is the release's metadata.generation as read: a Ready
	// condition observed at an earlier one describes an earlier spec.
	Generation int64 `json:"generation,omitempty"`
	// ETag is the release's etag, as get_agent and list_agents report it
	// (its UID and generation): a release replaced under the same name has
	// another one, whatever its generation.
	ETag                  string               `json:"etag,omitempty"`
	Ready                 *bool                `json:"ready"`
	Suspended             bool                 `json:"suspended"`
	GitOpsOwned           bool                 `json:"gitOpsOwned"`
	GitOpsUnconfirmed     string               `json:"gitOpsUnconfirmed,omitempty"`
	Deleting              bool                 `json:"deleting"`
	Conditions            []Condition          `json:"conditions,omitempty"`
	History               []HelmReleaseHistory `json:"history,omitempty"`
	LastAttemptedRevision string               `json:"lastAttemptedRevision,omitempty"`
	// Kustomization is the Flux Kustomization the release's Flux labels name,
	// where it can be read: whether Flux applies the release's file.
	Kustomization *KustomizationStatus `json:"kustomization,omitempty"`
}

// KustomizationStatus is the Ready state of the Flux Kustomization that
// applies a release from git. Where agent-manager read an organization's own
// Kustomization for a caller who may not, Message is left out: it may concern
// every object the Kustomization applies.
type KustomizationStatus struct {
	Name                  string `json:"name"`
	Namespace             string `json:"namespace"`
	Ready                 *bool  `json:"ready"`
	Reason                string `json:"reason,omitempty"`
	Message               string `json:"message,omitempty"`
	LastAppliedRevision   string `json:"lastAppliedRevision,omitempty"`
	LastAttemptedRevision string `json:"lastAttemptedRevision,omitempty"`
}

// HelmReleaseHistory is one Helm release revision from status.history.
type HelmReleaseHistory struct {
	Version      int64  `json:"version"`
	ChartVersion string `json:"chartVersion,omitempty"`
	Status       string `json:"status,omitempty"`
	LastDeployed string `json:"lastDeployed,omitempty"`
}

// Event is a recent Warning event on the agent's objects.
type Event struct {
	Type    string `json:"type"`
	Reason  string `json:"reason"`
	Message string `json:"message"`
	Object  string `json:"object"`
	Count   int32  `json:"count,omitempty"`
	Last    string `json:"lastTimestamp,omitempty"`
}

func invalidf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

func conflictf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrConflict, fmt.Sprintf(format, args...))
}

func forbiddenf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrForbidden, fmt.Sprintf(format, args...))
}

func gitOpsOwnedf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrGitOpsOwned, fmt.Sprintf(format, args...))
}

// GrantRequiredError is a missing provider App grant, 403 grant_required:
// the call needs the person's grant of Apps, which muster keeps, and they have
// not given it. The MCP answer names Apps so muster turns it into their
// sign-in.
type GrantRequiredError struct {
	// Apps are the provider Apps, by muster's name for them; never empty.
	Apps []string
	// Reason says what the grant is for.
	Reason string
	// ConnectURL, when set, is where the person connects GitHub to the
	// service that keeps the grant itself (skill-manager), bound to them. It
	// is for the person's browser only: an MCP URL elicitation or the REST
	// error, never Reason, a log or a tool result's text.
	ConnectURL string
}

func (e *GrantRequiredError) Error() string { return "grant_required: " + e.Reason }

func authRequiredf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrAuthRequired, fmt.Sprintf(format, args...))
}

func notFoundf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrNotFound, fmt.Sprintf(format, args...))
}
