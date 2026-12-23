package agents

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"slices"
	"sort"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/cache"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/util/retry"

	toolkitk8s "github.com/giantswarm/mcp-toolkit/k8s"

	"github.com/giantswarm/agent-manager/internal/approvalgrants"
	"github.com/giantswarm/agent-manager/internal/chart"
	"github.com/giantswarm/agent-manager/internal/kube"
	"github.com/giantswarm/agent-manager/internal/skills"
	"github.com/giantswarm/agent-manager/internal/sourceevidence"
	"github.com/giantswarm/agent-manager/internal/tags"
)

// ChartSource is what the service needs to know about the agent chart.
type ChartSource interface {
	SchemaSource
	Info(ctx context.Context) chart.Info
	Name() string
	OCIURL() string
	SemverRange() string
}

// Config configures the service.
type Config struct {
	// DefaultNamespace receives agents when a request names none.
	DefaultNamespace string
	// ManagedNamespaces are the namespaces the service may read and write
	// (RBAC exists there); DefaultNamespace is always included.
	ManagedNamespaces []string
	// Compose is the platform side of the manifests.
	Compose ComposeConfig
	// KagentAPIVersion is the served api.kagent.dev version (v1alpha3).
	KagentAPIVersion string
	// Version is the service version reported by GET /info.
	Version string
	// GitHub offers commit mode: the pull request is opened as the person
	// with the grant GitHubUser fetches. Nil: commit mode is refused as
	// unsupported.
	GitHub     RemoteFor
	GitHubUser func(context.Context) (*GitHubUserAccessToken, error)
	// SkillsBootSecret keeps the installation's skills credential Secret
	// filled with the skills GitHub App's token; nil: the Secret is
	// provisioned by someone else.
	SkillsBootSecret *skills.BootSecret
	// SharedSkillsSecret keeps the shared skills credential in every
	// organization namespace; nil: off.
	SharedSkillsSecret *skills.SharedSecret
	// SharedSkillsPublic classifies repositories and checks public contents
	// without a private grant.
	SharedSkillsPublic PublicSourceChecker
	// SourceRuntime checks every private source with the runtime
	// installation App. Nil: configured sources are not checked with it, and
	// an unlisted private source is refused as before rather than pending.
	SourceRuntime RuntimeSourceChecker
	// SourceEvidence keeps the evidence of each successful private source
	// preflight; nil: none is kept.
	SourceEvidence SourceEvidenceStore
	// OrganizationIdentity names the Organization (name and UID) of an
	// organization namespace for the evidence. Nil: Tenants' owner name only.
	OrganizationIdentity func(ctx context.Context, ns string) (sourceevidence.Organization, error)
	// Sessions is the kagent controller the session operations call through
	// agentgateway as the caller. Nil: they are refused as unsupported.
	Sessions SessionClient
	// Bindings is muster's session bindings, which bind a Session's sandbox
	// actor to the person who started it. Nil: no Session is bound in muster
	// and start_session refuses a workspace grant.
	Bindings SessionBinder
	// Workspaces is the workspace-manager behind muster, which start_session
	// asks as the caller for a grant of an agent's default workspace. Nil:
	// a start on an agent with a default that names no workspace is refused.
	Workspaces WorkspaceAuthorizer
	// ProviderApps is muster's record of provider App grants, which
	// start_session asks as the caller whether muster holds the person's
	// grant of each App whose credential the agent's EgressPolicies take from
	// muster's credential provider. Nil: not asked; the egress gateway then
	// attaches nothing for an App the person has not granted.
	ProviderApps ProviderAppGrants
	// MusterCredentialProvider is the name muster's credential provider is
	// registered under with the egress gateway: an EgressPolicy
	// authentication's credentialProvider.name that muster serves. Empty: a
	// Session's binding lists no provider App, so its sandbox gets no
	// credential of the person's from muster.
	MusterCredentialProvider string
	// ToolsetBound says muster trusts the actor JWT of a bound Session:
	// every Session start_session binds carries the agent's toolset, which
	// muster resolves every request of the sandbox within. get_agent,
	// list_agents and get_info then report a toolset as bound to each
	// session at its start. It also has every binding list muster itself
	// among the providers.
	ToolsetBound bool
	// HarnessEgress is the platform's origin list per coding Harness (any
	// runtime but kagent), by Harness name: written into a coding agent's
	// egress, and the only origins it may name. A coding Harness without an
	// entry is refused; an empty list reaches none.
	HarnessEgress map[string][]string
	// Toolchains is where the installation's toolchains are published, which
	// start_session mounts into a Session. Nil: a start that names
	// toolchains, or on an agent with default toolchains, is refused.
	Toolchains *ToolchainSource
	// ToolchainCatalog is the toolchain-manager behind muster, whose list
	// start_session holds a Session's toolchains to, asked as the caller.
	// Nil: any version the registry carries starts.
	ToolchainCatalog ToolchainCatalog
	// Tenants finds the organization namespaces, managed beside
	// ManagedNamespaces. Nil: none.
	Tenants TenantSet
	// OrganizationContent is where the organization tools commit the
	// contents of the organization whose namespace ns is: the organizations
	// repository, its branch and the organization's content path, or for its
	// public namespace the public path in it, with the Flux labels of the
	// Namespace. Commit mode writes an organization's first agent there, when
	// no Flux object of its namespace names a target. Nil, or ok false: no
	// such target (no organizations commit mode, or ns is no organization
	// namespace, or one whose organization label is empty: the answer is
	// then OrganizationNamespace.Unnamed).
	OrganizationContent func(ctx context.Context, ns string) (org OrganizationNamespace, ok bool, err error)
	// KustomizationReader is agent-manager's own ServiceAccount client on the
	// installation. Where the caller may not read an organization's own Flux
	// Kustomization, both write modes read it with this client, so that its
	// inventory decides whether it applies an agent, as it does for a caller
	// who reads it (ownKustomization). A new agent of an organization
	// namespace goes to the directory of the Kustomization of
	// OrganizationsFluxNamespace that applies into it, which this client
	// finds (organizationTarget). It needs get and list on Kustomizations and
	// get on GitRepositories in the organizations' Flux namespace. Nil, or a
	// read refused as well: the labels that name that Kustomization count
	// unconfirmed.
	KustomizationReader dynamic.Interface
	// OrganizationsFluxNamespace is the namespace where agent-platform-operator
	// keeps each organization's own Kustomizations (agents-<name>,
	// public-agents-<name>). KustomizationReader reads such a Kustomization
	// only where the labels name it in this namespace (OwnKustomization);
	// labels that name another namespace are the caller's refused read.
	// Empty: the name label alone decides, as before it was configured.
	OrganizationsFluxNamespace string
	// Tags is the agent chart's tag rule, loaded from the embedded chart
	// (chart.EmbeddedSchema().Tags). Nil: the chart takes no tags; agents
	// are read without them and capabilities.tags is false.
	Tags *tags.Rule
	// SkillManager is skill-manager, whose catalogue list_skills proxies as
	// the caller; the service's pinner is then skill-manager's too. Nil:
	// skills are discovered in process (deprecated).
	SkillManager SkillCatalog
	// Installation is the installation's Dev Portal name, which get_info
	// reports: a portal agent id is <installation>/<namespace>/<name>.
	Installation string
	// Approvals is muster's filter_tools with an agent's tool list, which
	// says whether an Allow is over a connector's Ask. Nil: such an Allow is
	// refused as approval_unavailable.
	Approvals ApprovalReporter
	// Grants keeps the approval grants (internal/approvalgrants). Nil: no
	// grant is recorded, and set_agent_approval refuses one.
	Grants approvalgrants.Store
	// ApprovalReader is the first reader of each object a Session start
	// checks for its agent's approval settings (the Agent, the release, the
	// agent's RemoteMCPServer) and of the EgressPolicies that say which
	// provider Apps it binds: agent-manager's own ServiceAccount client,
	// granted get on helmreleases where it binds approval settings; the
	// caller's client reads what it may not. Nil: the caller's own read.
	ApprovalReader kube.Client
	// PlatformAgents are agents rendered by a release on another cluster,
	// with that release's approval values (PlatformAgent): a Session of one
	// binds them instead of reading the release.
	PlatformAgents []PlatformAgent
	// PlatformReleases are the releases the platform renders agents with
	// on this cluster (the default agent's, in the platform's namespace):
	// the only other release than agent-manager's own that may carry an
	// agent's approval settings (PlatformRelease).
	PlatformReleases []PlatformRelease
	// ReleaseNamespaces are namespaces whose HelmReleases may carry the
	// approval settings of any agent they render (an installation's own
	// GitOps namespace): writing a release there is trusted like listing it
	// in PlatformReleases. The release must still render the very Agent.
	ReleaseNamespaces []string
	// DefaultAgentTTL is how long a caller's default agent is reused
	// (get_info, list_agents and get_agent each report it); zero reads it
	// on every call.
	DefaultAgentTTL time.Duration
}

// SkillCatalog is skill-manager's catalogue (GET /v1/skills).
type SkillCatalog interface {
	// URL is skill-manager's base URL, which get_info reports.
	URL() string
	// Skills lists the skills of every configured source, or of source
	// alone, as the caller; refresh bypasses skill-manager's cache.
	Skills(ctx context.Context, source string, refresh bool) (map[string]any, error)
}

// TenantSet finds the organization namespaces agent-platform-operator keeps,
// by their label: each organization's organization namespace and its public
// namespace, which carries the organization label too.
type TenantSet interface {
	// Names are the organization namespaces, sorted, public ones included.
	Names(ctx context.Context) ([]string, error)
	// Holds reports whether ns is one.
	Holds(ctx context.Context, ns string) (bool, error)
	// Owners names the organization of each organization namespace, by
	// namespace, public ones included.
	Owners(ctx context.Context) (map[string]string, error)
	// PublicOwners names the organization of each public namespace, by
	// namespace: the ones of Names labelled public.
	PublicOwners(ctx context.Context) (map[string]string, error)
	// Public reports whether ns is a public namespace, read by its name now.
	Public(ctx context.Context, ns string) (bool, error)
}

// Service is the agent lifecycle.
type Service struct {
	kube   kube.Provider
	chart  ChartSource
	skills *skills.Discoverer
	pinner SkillPinner
	cfg    Config
	log    *slog.Logger

	// defaults keeps each caller's default agent (Config.DefaultAgentTTL).
	defaults *cache.LRUExpireCache
}

// KagentAPIGroup is the API group of the Agent, Harness, RemoteMCPServer and
// ModelConfig kinds; DefaultKagentAPIVersion is composed when discovery
// cannot answer.
const (
	KagentAPIGroup          = "api.kagent.dev"
	DefaultKagentAPIVersion = "v1alpha3"
)

// New builds the service. skills may be nil (list_skills then reports
// unsupported); pinner may be nil (a git skill then needs its commit, and
// no private repository is readable).
func New(k kube.Provider, c ChartSource, s *skills.Discoverer, p SkillPinner, cfg Config, log *slog.Logger) *Service {
	if log == nil {
		log = slog.Default()
	}
	cfg.DefaultNamespace = orDefault(cfg.DefaultNamespace, "kagent")
	cfg.KagentAPIVersion = orDefault(cfg.KagentAPIVersion, DefaultKagentAPIVersion)
	cfg.Compose.HarnessName = orDefault(cfg.Compose.HarnessName, DefaultHarnessName)
	cfg.Compose.ChartName = orDefault(cfg.Compose.ChartName, c.Name())
	cfg.Compose.ChartOCIURL = orDefault(cfg.Compose.ChartOCIURL, c.OCIURL())
	cfg.Compose.ChartSemver = orDefault(cfg.Compose.ChartSemver, c.SemverRange())
	cfg.Compose.HelmReleaseAPIVersion = orDefault(cfg.Compose.HelmReleaseAPIVersion, DefaultHelmReleaseAPIVersion)
	cfg.Compose.OCIRepositoryAPIVersion = orDefault(cfg.Compose.OCIRepositoryAPIVersion, DefaultOCIRepositoryAPIVersion)
	cfg.ManagedNamespaces = ManagedNamespaces(cfg.DefaultNamespace, cfg.ManagedNamespaces)
	if p == nil {
		p = InProcessPinner(nil)
	}
	return &Service{kube: k, chart: c, skills: s, pinner: p, cfg: cfg, log: log, defaults: cache.NewLRUExpireCache(maxDefaultAgentEntries)}
}

// ManagedNamespaces are the default namespace followed by the additional
// ones, without empty entries or the default repeated.
func ManagedNamespaces(def string, additional []string) []string {
	managed := []string{def}
	for _, ns := range additional {
		if ns != "" && ns != def {
			managed = append(managed, ns)
		}
	}
	return managed
}

// Managed are the namespaces the service manages: the configured ones, then
// the organization namespaces. When those cannot be listed, the configured
// ones alone, logged.
func (s *Service) Managed(ctx context.Context) []string {
	managed := slices.Clone(s.cfg.ManagedNamespaces)
	if s.cfg.Tenants == nil {
		return managed
	}
	found, err := s.cfg.Tenants.Names(ctx)
	if err != nil {
		s.log.Warn("the organization namespaces could not be listed; only the configured namespaces are managed for this request", "error", err)
		return managed
	}
	for _, ns := range found {
		if !slices.Contains(managed, ns) {
			managed = append(managed, ns)
		}
	}
	return managed
}

// isTenant reports whether ns is an organization namespace (a configured
// namespace never is).
func (s *Service) isTenant(ctx context.Context, ns string) (bool, error) {
	if s.cfg.Tenants == nil || slices.Contains(s.cfg.ManagedNamespaces, ns) {
		return false, nil
	}
	ok, err := s.cfg.Tenants.Holds(ctx, ns)
	if err != nil {
		return false, fmt.Errorf("%w: whether %s is an organization namespace: %v", ErrUnsupported, ns, err)
	}
	return ok, nil
}

// InfoResponse is GET /info: what this installation can do, so the portal and
// agents feature-detect instead of guessing.
type InfoResponse struct {
	Version string     `json:"version"`
	Chart   chart.Info `json:"chart"`
	// Namespaces the service manages agents in.
	Namespaces struct {
		Default string `json:"default"`
		// Managed are the managed namespaces in which the caller may create
		// agents (create on helmreleases).
		Managed []string `json:"managed"`
	} `json:"namespaces"`
	// Capabilities are explicit flags; a false flag means the matching
	// operation answers 501 unsupported (or, for commit, that the mode does
	// not exist on this installation).
	Capabilities map[string]bool `json:"capabilities"`
	// Identity says how calls reach the API server: `caller` (every call
	// presents the signed-in user's IdP token; the user's RBAC governs) or
	// `serviceAccount` (the service's own identity behind a trusted proxy).
	Identity string `json:"identity"`
	// APIVersions are the served CRD versions the service composes and reads.
	// Agent is the object a release renders; AgentTemplate is the same group
	// and version (the template is inline in the Agent).
	APIVersions struct {
		Agent           string `json:"agent"`
		AgentTemplate   string `json:"agentTemplate"`
		Harness         string `json:"harness"`
		RemoteMCPServer string `json:"remoteMcpServer"`
		ModelConfig     string `json:"modelConfig"`
		HelmRelease     string `json:"helmRelease"`
		OCIRepository   string `json:"ociRepository"`
	} `json:"apiVersions"`
	// Flux settings the composed HelmReleases carry.
	Flux struct {
		HelmReleaseInterval   string `json:"helmReleaseInterval"`
		OCIRepositoryInterval string `json:"ociRepositoryInterval"`
		ServiceAccountName    string `json:"serviceAccountName,omitempty"`
	} `json:"flux"`
	// Harness is the platform Harness an agent runs on unless it names another.
	Harness struct {
		Name string `json:"name"`
	} `json:"harness"`
	// Muster is the platform's muster MCP gateway as composed into every
	// agent: URL empty means the chart default applies.
	Muster struct {
		URL string `json:"url"`
		// TargetURL is the muster URL composed into agents on workload
		// clusters; empty: target clusters are refused.
		TargetURL string `json:"targetUrl,omitempty"`
	} `json:"muster"`
	// Installation is the installation's Dev Portal name: a portal agent
	// id is <installation>/<namespace>/<name>. Empty when unset.
	Installation string `json:"installation"`
	// DefaultAgent is the installation's default agent, namespace/name,
	// which clients preselect; empty when none is labelled.
	DefaultAgent string `json:"defaultAgent"`
	// SkillsRepositories are the configured skill repositories; empty when
	// skill-manager serves the skills.
	SkillsRepositories []string `json:"skillsRepositories"`
	// SkillManager is skill-manager's URL when it serves the skills: its
	// tools list the sources and skills, and every pin goes through it.
	SkillManager string `json:"skillManager,omitempty"`
	// SkillsGitAuthSecretName is the installation's skills credential Secret
	// (key token) an agent with a git skill fetches with unless it names its
	// own; empty: anonymous fetches.
	SkillsGitAuthSecretName string `json:"skillsGitAuthSecretName,omitempty"`
	// SkillsGitAuthMint is the state of that Secret when agent-manager keeps
	// it filled with the skills GitHub App's token: the last refresh, the
	// token's expiry and a failed refresh's error.
	SkillsGitAuthMint *skills.BootSecretStatus `json:"skillsGitAuthMint,omitempty"`
	// SharedSkills is the shared skills credential kept in every
	// organization namespace: its Secret, the namespaces, the last refresh
	// and a failed refresh's error, and the sources it reads.
	SharedSkills *SharedSkillsInfo `json:"sharedSkills,omitempty"`
}

// SharedSkillsInfo is get_info's report of the shared skills credential.
type SharedSkillsInfo struct {
	skills.BootSecretStatus
	// Sources are the skill sources its token reads.
	Sources []string `json:"sources"`
}

// Info reports the installation's capabilities.
func (s *Service) Info(ctx context.Context) InfoResponse {
	var out InfoResponse
	out.Version = s.cfg.Version
	out.Chart = s.chart.Info(ctx)
	out.Namespaces.Default = s.cfg.DefaultNamespace
	out.Namespaces.Managed = s.creatableNamespaces(ctx)
	out.Capabilities = map[string]bool{
		"list": true, "get": true, "create": true, "update": true, "delete": true,
		"status": true, "validate": true, "modelConfigs": true,
		skillsValuesKey:  s.skills != nil || s.cfg.SkillManager != nil,
		"writesAsCaller": s.kube.Identity() == kube.IdentityCaller,
		// mode commit: the manifests land as a pull request, opened as the
		// person, in the repository that owns the namespace.
		"commit": s.CommitAvailable(),
		// targetCluster: create_agent and the reads take organization and
		// cluster to place an agent on a workload cluster.
		"targetCluster": s.cfg.Compose.TargetMusterURL != "",
		// sessions: list_sessions, get_session, start_session and
		// delete_session reach the kagent controller.
		"sessions": s.SessionsAvailable(),
		// toolsetBound: an agent's toolset is bound to each session at its
		// start, at muster, for every process of the session's sandbox.
		"toolsetBound": s.toolsetBound(),
		// defaultWorkspace: start_session starts a session that names no
		// workspace in the agent's default one, authorized as the caller.
		"defaultWorkspace": s.SessionsAvailable() && s.cfg.Bindings != nil && s.cfg.Workspaces != nil,
		// toolchains: start_session mounts the toolchains it names, else
		// the agent's default ones, into the Session.
		"toolchains": s.SessionsAvailable() && s.cfg.Toolchains != nil,
		// egressPolicies: create_agent, update_agent and validate_agent take
		// egressPolicyRefs, and list_egress_policies lists the names.
		"egressPolicies": true,
		// tags: create_agent, update_agent and the reads carry tags; only
		// a chart whose schema takes agent.tags accepts a write that sets them.
		"tags": s.cfg.Tags != nil && s.chartTakesTags(ctx),
		// organizations: the organization namespaces are managed beside the
		// configured ones, and the organization tools answer.
		"organizations": s.cfg.Tenants != nil,
	}
	out.Identity = s.kube.Identity()
	kagentAPI := KagentAPIGroup + "/" + s.cfg.KagentAPIVersion
	out.APIVersions.Agent = kagentAPI
	out.APIVersions.AgentTemplate = kagentAPI
	out.APIVersions.Harness = kagentAPI
	out.APIVersions.RemoteMCPServer = kagentAPI
	out.APIVersions.ModelConfig = kagentAPI
	out.APIVersions.HelmRelease = s.cfg.Compose.HelmReleaseAPIVersion
	out.APIVersions.OCIRepository = s.cfg.Compose.OCIRepositoryAPIVersion
	out.Flux.HelmReleaseInterval = orDefault(s.cfg.Compose.HelmReleaseInterval, DefaultHelmReleaseInterval)
	out.Flux.OCIRepositoryInterval = orDefault(s.cfg.Compose.OCIRepositoryInterval, DefaultOCIRepositoryInterval)
	out.Flux.ServiceAccountName = s.cfg.Compose.ServiceAccountName
	out.Harness.Name = s.cfg.Compose.HarnessName
	out.Muster.URL = s.cfg.Compose.MusterURL
	out.Muster.TargetURL = s.cfg.Compose.TargetMusterURL
	out.DefaultAgent = s.defaultAgent(ctx)
	out.Installation = s.cfg.Installation
	switch {
	case s.cfg.SkillManager != nil:
		out.SkillsRepositories = []string{}
		out.SkillManager = s.cfg.SkillManager.URL()
	case s.skills != nil:
		out.SkillsRepositories = s.skills.Repositories()
	default:
		out.SkillsRepositories = []string{}
	}
	out.SkillsGitAuthSecretName = s.cfg.Compose.SkillsGitAuthSecretName
	if s.cfg.SkillsBootSecret != nil {
		st := s.cfg.SkillsBootSecret.Status()
		out.SkillsGitAuthMint = &st
	}
	if s.cfg.SharedSkillsSecret != nil {
		out.SharedSkills = &SharedSkillsInfo{BootSecretStatus: s.cfg.SharedSkillsSecret.Status(), Sources: s.cfg.Compose.SharedSkillsSources}
	}
	return out
}

// creatableNamespaces are the managed namespaces in which the caller may
// create a HelmRelease, asked with a SelfSubjectAccessReview per namespace as
// the caller (the ServiceAccount without OAuth). A namespace whose review
// fails is left out: the list never offers what a create would refuse.
func (s *Service) creatableNamespaces(ctx context.Context) []string {
	managed := s.Managed(ctx)
	c, err := s.kube.Client(ctx)
	if err != nil {
		return []string{}
	}
	allowed := make([]bool, len(managed))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(8)
	for i, ns := range managed {
		g.Go(func() error {
			review := &authorizationv1.SelfSubjectAccessReview{Spec: authorizationv1.SelfSubjectAccessReviewSpec{
				ResourceAttributes: s.createAccess(ns),
			}}
			res, err := c.Typed().AuthorizationV1().SelfSubjectAccessReviews().Create(gctx, review, metav1.CreateOptions{})
			if err != nil {
				s.log.Debug("access review failed; leaving the namespace out", UserAttr(ctx), "namespace", ns, "error", err)
				return nil
			}
			allowed[i] = res.Status.Allowed
			return nil
		})
	}
	_ = g.Wait()
	out := []string{}
	for i, ns := range managed {
		if allowed[i] {
			out = append(out, ns)
		}
	}
	return out
}

// ---- GVRs -----------------------------------------------------------------

func gvrFor(apiVersion, resource string) schema.GroupVersionResource {
	gv, err := schema.ParseGroupVersion(apiVersion)
	if err != nil {
		gv = schema.GroupVersion{Version: apiVersion}
	}
	return gv.WithResource(resource)
}

func (s *Service) helmReleaseGVR() schema.GroupVersionResource {
	return gvrFor(s.cfg.Compose.HelmReleaseAPIVersion, "helmreleases")
}

// CreateAccess is the one question "may the caller create agents in ns":
// create on Flux HelmReleases (of helmReleaseAPIVersion) in ns. create_agent
// writes the HelmRelease as the caller, and helm-controller, not the caller,
// writes the Agent. The agent chart's OCIRepository is not part of the
// question: it is shared per namespace and its writer is the namespace's
// keeper (agent-platform-operator in an organization namespace), so
// agent-platform:editor holds no create on it (giantswarm/agent-platform#1267);
// create_agent creates it as the caller only where it is still missing.
// create_agent (requireCreate), get_info namespaces.managed and
// list_organizations permissions.createAgents all ask it, so they answer
// alike for the same caller and namespace.
func CreateAccess(helmReleaseAPIVersion, ns string) authorizationv1.ResourceAttributes {
	gvr := gvrFor(helmReleaseAPIVersion, "helmreleases")
	return authorizationv1.ResourceAttributes{Namespace: ns, Verb: verbCreate, Group: gvr.Group, Resource: gvr.Resource}
}

func (s *Service) createAccess(ns string) *authorizationv1.ResourceAttributes {
	attributes := CreateAccess(s.cfg.Compose.HelmReleaseAPIVersion, ns)
	return &attributes
}

func (s *Service) ociRepositoryGVR() schema.GroupVersionResource {
	return gvrFor(s.cfg.Compose.OCIRepositoryAPIVersion, "ocirepositories")
}

func (s *Service) kagentGVR(resource string) schema.GroupVersionResource {
	return schema.GroupVersionResource{Group: KagentAPIGroup, Version: s.cfg.KagentAPIVersion, Resource: resource}
}

func (s *Service) agentGVR() schema.GroupVersionResource       { return s.kagentGVR("agents") }
func (s *Service) mcpServerGVR() schema.GroupVersionResource   { return s.kagentGVR("remotemcpservers") }
func (s *Service) harnessGVR() schema.GroupVersionResource     { return s.kagentGVR("harnesses") }
func (s *Service) modelConfigGVR() schema.GroupVersionResource { return s.kagentGVR("modelconfigs") }

// ---- namespaces -------------------------------------------------------------

// Namespace resolves an optional namespace argument against the managed set:
// a configured namespace or an organization namespace.
func (s *Service) Namespace(ctx context.Context, ns string) (string, error) {
	if ns == "" {
		return s.cfg.DefaultNamespace, nil
	}
	if slices.Contains(s.cfg.ManagedNamespaces, ns) {
		return ns, nil
	}
	tenant, err := s.isTenant(ctx, ns)
	if err != nil {
		return "", err
	}
	if tenant {
		return ns, nil
	}
	// The organization namespaces are not named: the ServiceAccount found
	// them, and a caller learns only those it belongs to.
	what := "the namespaces of the organizations you belong to (list_organizations), which the tools address by the organization's name"
	if s.cfg.Tenants == nil {
		what = "none other"
	}
	return "", invalidf("namespace %q is not managed by agent-manager (managed: %s, and %s)", ns, strings.Join(s.cfg.ManagedNamespaces, ", "), what)
}

func (s *Service) dyn(ctx context.Context) (dynamic.Interface, kube.Client, error) {
	c, err := s.kube.Client(ctx)
	if err != nil {
		if errorsIs(err, kube.ErrNoCallerToken) {
			return nil, nil, fmt.Errorf("%w: the request carries no identity token to act with: %v", ErrInvalidToken, err)
		}
		return nil, nil, fmt.Errorf("kubernetes client: %w", err)
	}
	return c.Dynamic(), c, nil
}

// wrapKube maps API server errors onto the domain sentinels. The API server's
// error stays in the chain, so apierrors.IsConflict still answers on a wrapped
// write error — what the retry around a read-modify-write looks for.
func wrapKube(err error, what string) error {
	switch {
	case err == nil:
		return nil
	case apierrors.IsNotFound(err):
		return fmt.Errorf("%w: %s", ErrNotFound, what)
	case apierrors.IsUnauthorized(err):
		return fmt.Errorf("%w: %s: the API server refused the caller's token (401): %w", ErrInvalidToken, what, err)
	case apierrors.IsForbidden(err):
		return fmt.Errorf("%w: %s: %w", ErrForbidden, what, err)
	case apierrors.IsAlreadyExists(err), apierrors.IsConflict(err):
		return fmt.Errorf("%w: %s: %w", ErrConflict, what, err)
	case apierrors.IsInvalid(err), apierrors.IsBadRequest(err):
		return fmt.Errorf("%w: %s: %w", ErrInvalid, what, err)
	default:
		return fmt.Errorf("%s: %w", what, err)
	}
}

// ---- reads ------------------------------------------------------------------

// List returns the agents of a namespace: every Agent object (with its
// RemoteMCPServer and its owning HelmRelease when Flux labels name one) plus
// every HelmRelease of the agent chart that has not rendered one yet. With a
// filter, only the agents that carry any of its tags. A caller who may not
// read the Flux objects gets the Agent objects alone, each with
// ReleaseWithheld set.
func (s *Service) List(ctx context.Context, loc Location, filter tags.Filter) ([]Agent, error) {
	return s.list(ctx, loc, filter, true)
}

// ListReadOnly is List without sending a pending session sync of the
// agents' grants again: it only reads, for a preview that must write
// nothing.
func (s *Service) ListReadOnly(ctx context.Context, loc Location, filter tags.Filter) ([]Agent, error) {
	return s.list(ctx, loc, filter, false)
}

func (s *Service) list(ctx context.Context, loc Location, filter tags.Filter, resendPendingSessionSync bool) ([]Agent, error) {
	st, err := s.site(ctx, loc)
	if err != nil {
		return nil, err
	}
	ns := st.ns()
	objects, err := st.agent.Resource(s.agentGVR()).Namespace(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, wrapKube(err, "list agents in "+ns)
	}
	servers, err := st.agent.Resource(s.mcpServerGVR()).Namespace(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, wrapKube(err, "list remotemcpservers in "+ns)
	}
	serverByName := make(map[string]*unstructured.Unstructured, len(servers.Items))
	for i := range servers.Items {
		serverByName[servers.Items[i].GetName()] = &servers.Items[i]
	}
	policyByName, err := s.egressPoliciesByName(ctx, st)
	if err != nil {
		return nil, err
	}
	hrs, err := s.agentHelmReleases(ctx, st)
	fluxReadDenied := errors.Is(err, ErrForbidden)
	if fluxReadDenied {
		hrs, err = nil, nil
	}
	if err != nil {
		return nil, err
	}
	byName := map[string]*Agent{}
	hasReleaseProvenance := make(map[string]bool, len(objects.Items))
	for i := range objects.Items {
		obj := &objects.Items[i]
		a := agentFromObject(obj, serverByName[obj.GetName()], policyByName[ownEgressPolicyName(obj)], s.cfg.Tags)
		a.Target = st.loc.Target
		hrName, releaseNamespace := ownerOf(obj)
		if hrName == "" {
			releaseNamespace = st.fluxNS
		} else {
			releaseNamespace = orDefault(releaseNamespace, st.fluxNS)
		}
		if fluxReadDenied {
			withholdRelease(&a, releaseWithheld(releaseNamespace, releaseNamespace == st.fluxNS))
		} else if hrName != "" {
			hr := hrs[hrName]
			if hr == nil || releaseNamespace != st.fluxNS {
				hr, err = s.getHelmRelease(ctx, st.flux, releaseNamespace, hrName)
				if errors.Is(err, ErrForbidden) {
					withholdRelease(&a, releaseWithheld(releaseNamespace, releaseNamespace == st.fluxNS))
				} else if err != nil {
					return nil, err
				}
			}
			if hr != nil {
				applyHelmRelease(&a, hr, s.ownership(ctx, st, hr), s.cfg.Tags)
				if hr.GetNamespace() == st.fluxNS {
					delete(hrs, hrName)
				}
			}
		}
		byName[a.Name] = &a
		hasReleaseProvenance[a.Name] = hrName != ""
	}
	for _, hr := range hrs {
		a := Agent{Namespace: ns, Target: st.loc.Target, Managed: ManagedHelmRelease}
		own := s.ownership(ctx, st, hr)
		applyHelmRelease(&a, hr, own, s.cfg.Tags)
		if a.Name == "" {
			a.Name = hr.GetName()
		}
		if existing, ok := byName[a.Name]; ok {
			// A HelmRelease whose Agent carries no provenance labels (an
			// older helm-controller): attach by name.
			if existing.HelmRelease == nil && existing.ReleaseWithheld == "" && !hasReleaseProvenance[a.Name] {
				applyHelmRelease(existing, hr, own, s.cfg.Tags)
			}
			continue
		}
		byName[a.Name] = &a
	}
	out := make([]Agent, 0, len(byName))
	for _, a := range byName {
		if filter.Matches(a.Tags) {
			out = append(out, *a)
		}
	}
	def := s.defaultAgentAt(ctx, st)
	s.attachGrants(ctx, st.ns(), out, resendPendingSessionSync)
	for i := range out {
		s.markToolsetBound(&out[i])
		s.effectiveDefaultToolchains(&out[i])
		out[i].Default = def != "" && def == out[i].Namespace+"/"+out[i].Name
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// Get returns one agent by name. A caller who may not read its HelmRelease
// gets the Agent object alone, with ReleaseWithheld set.
func (s *Service) Get(ctx context.Context, loc Location, name string) (*Agent, error) {
	st, err := s.site(ctx, loc)
	if err != nil {
		return nil, err
	}
	obj, hr, withheld, err := s.readAgentObjects(ctx, st, name)
	if err != nil {
		return nil, err
	}
	return s.agentOf(ctx, st, name, obj, hr, withheld, true)
}

func (s *Service) agentOf(ctx context.Context, st *site, name string, obj, hr *unstructured.Unstructured, withheld string, resendPendingSessionSync bool) (*Agent, error) {
	var a Agent
	if obj != nil {
		server, err := s.getMCPServer(ctx, st.agent, st.ns(), name)
		if err != nil {
			return nil, err
		}
		ownEgress, err := s.getOwnEgressPolicy(ctx, st, obj)
		if err != nil {
			return nil, err
		}
		a = agentFromObject(obj, server, ownEgress, s.cfg.Tags)
	} else {
		a = Agent{Name: name, Namespace: st.ns(), Managed: ManagedNone}
	}
	a.Target = st.loc.Target
	if hr != nil {
		applyHelmRelease(&a, hr, s.ownership(ctx, st, hr), s.cfg.Tags)
	}
	if withheld != "" {
		withholdRelease(&a, withheld)
	}
	list := []Agent{a}
	s.attachGrants(ctx, st.ns(), list, resendPendingSessionSync)
	a = list[0]
	s.markToolsetBound(&a)
	s.effectiveDefaultToolchains(&a)
	if def := s.defaultAgentAt(ctx, st); def != "" {
		a.Default = def == a.Namespace+"/"+a.Name
	}
	return &a, nil
}

// toolsetBound reports whether the installation binds an agent's toolset to
// each session at its start: start_session binds sessions in muster and
// muster trusts their actor JWT.
func (s *Service) toolsetBound() bool {
	return s.cfg.ToolsetBound && s.cfg.Bindings != nil && s.SessionsAvailable()
}

// markToolsetBound marks an agent of the installation's own cluster whose
// toolset its sessions are bound to: a declared one or no tools. Implicit
// full access binds none and stays labelled as such, also while the
// release declares a toolset that is not applied yet; a session of a release
// with approval settings takes its toolset from the release.
func (s *Service) markToolsetBound(a *Agent) {
	fromRelease := s.sendsApproval() && (a.ToolSettings.HasSettings() || a.ToolApproval != "")
	a.ToolsetBound = s.toolsetBound() && !a.IsSet() && !a.ImplicitFullAccess && !a.toolsetUnknown &&
		(!a.rendersFullAccess || fromRelease)
}

// agentObjects reads an agent's Agent object and its owning HelmRelease
// (either may be nil, not both): the release its provenance labels name,
// else the one named after the agent at the site. A HelmRelease the caller
// may not read is a *helmReleaseForbiddenError carrying the Agent object.
func (s *Service) agentObjects(ctx context.Context, st *site, name string) (obj, hr *unstructured.Unstructured, err error) {
	if obj, err = s.getAgentObject(ctx, st.agent, st.ns(), name); err != nil {
		return nil, nil, err
	}
	hrName, hrNs := st.releaseName(name), st.fluxNS
	if obj != nil {
		if n, nsFromLabel := ownerOf(obj); n != "" {
			hrName, hrNs = n, orDefault(nsFromLabel, st.fluxNS)
		}
	}
	if hr, err = s.getHelmRelease(ctx, st.flux, hrNs, hrName); err != nil {
		if errorsIs(err, ErrForbidden) {
			return nil, nil, &helmReleaseForbiddenError{err: err, agent: obj, ns: hrNs, editorRoleGrantsRead: hrNs == st.fluxNS}
		}
		return nil, nil, err
	}
	labelled := false
	if obj != nil {
		n, _ := ownerOf(obj)
		labelled = n != ""
	}
	if hr == nil && !labelled {
		// An agent listed from its release alone, before the Agent is
		// rendered, or by an Agent without provenance labels (an older
		// helm-controller), is named by the release's agent.name, which may
		// differ from the release's own name: the listing attaches it so.
		if hr, err = s.releaseOfAgentName(ctx, st, name); err != nil {
			return nil, nil, err
		}
	}
	if obj == nil && hr == nil {
		return nil, nil, notFoundf("agent %s: no Agent and no HelmRelease of that name", st.describe(name))
	}
	return obj, hr, nil
}

// releaseOfAgentName is the one agent release of the site whose
// spec.values.agent.name is name (the listing's name for a release whose
// Agent is not rendered yet); nil when none, or more than one, is.
func (s *Service) releaseOfAgentName(ctx context.Context, st *site, name string) (*unstructured.Unstructured, error) {
	hrs, err := s.agentHelmReleases(ctx, st)
	if errorsIs(err, ErrForbidden) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var found *unstructured.Unstructured
	for _, hr := range hrs {
		if n, _, _ := unstructured.NestedString(hr.Object, "spec", "values", "agent", "name"); n == name {
			if found != nil {
				return nil, nil
			}
			found = hr
		}
	}
	return found, nil
}

// readAgentObjects is agentObjects for a read: when the caller may not read
// the HelmRelease but the Agent object exists, hr is nil and withheld says
// why (Agent.ReleaseWithheld).
func (s *Service) readAgentObjects(ctx context.Context, st *site, name string) (obj, hr *unstructured.Unstructured, withheld string, err error) {
	obj, hr, err = s.agentObjects(ctx, st, name)
	if unreadable, ok := errors.AsType[*helmReleaseForbiddenError](err); ok && unreadable.agent != nil {
		return unreadable.agent, nil, releaseWithheld(unreadable.ns, unreadable.editorRoleGrantsRead), nil
	}
	return obj, hr, "", err
}

// getAgentObject returns nil, nil when the Agent object does not exist.
func (s *Service) getAgentObject(ctx context.Context, dyn dynamic.Interface, ns, name string) (*unstructured.Unstructured, error) {
	return s.getObject(ctx, dyn, s.agentGVR(), ns, name, "agent")
}

// getMCPServer returns the agent's own RemoteMCPServer, nil, nil when absent.
func (s *Service) getMCPServer(ctx context.Context, dyn dynamic.Interface, ns, name string) (*unstructured.Unstructured, error) {
	return s.getObject(ctx, dyn, s.mcpServerGVR(), ns, name, "remotemcpserver")
}

// getHelmRelease returns nil, nil when the HelmRelease does not exist.
func (s *Service) getHelmRelease(ctx context.Context, dyn dynamic.Interface, ns, name string) (*unstructured.Unstructured, error) {
	return s.getObject(ctx, dyn, s.helmReleaseGVR(), ns, name, "helmrelease")
}

func (s *Service) getObject(ctx context.Context, dyn dynamic.Interface, gvr schema.GroupVersionResource, ns, name, what string) (*unstructured.Unstructured, error) {
	obj, err := dyn.Resource(gvr).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, wrapKube(err, fmt.Sprintf("get %s %s/%s", what, ns, name))
	}
	return obj, nil
}

// helmReleaseForbiddenError preserves the Agent object on a denied release
// read. RoleEditor grants access in the site's Flux namespace only.
type helmReleaseForbiddenError struct {
	err                  error
	agent                *unstructured.Unstructured
	ns                   string
	editorRoleGrantsRead bool
}

func (e *helmReleaseForbiddenError) Error() string {
	if !e.editorRoleGrantsRead {
		return e.err.Error()
	}
	return fmt.Sprintf("%v (the %s role grants this read in the release namespace)", e.err, RoleEditor)
}

func (e *helmReleaseForbiddenError) Unwrap() error { return e.err }

// releaseWithheld is Agent.ReleaseWithheld for a caller who may not read the
// Flux objects in ns; it names RoleEditor only when editorRoleGrantsRead.
func releaseWithheld(ns string, editorRoleGrantsRead bool) string {
	msg := fmt.Sprintf("HelmRelease state and values are not shown because a required Flux read was forbidden; the release namespace is %s", ns)
	if editorRoleGrantsRead {
		msg += fmt.Sprintf("; the %s role grants these reads in this namespace", RoleEditor)
	}
	return msg
}

func withholdRelease(a *Agent, withheld string) {
	if a.Managed != ManagedPlatform {
		a.Managed = ManagedUnknown
	}
	a.ReleaseWithheld = withheld
	// The agent may have a release the caller cannot read: neither its etag
	// nor the Agent object's is one a write could check.
	a.ETag = ""
}

// agentChartSources returns the names of the OCIRepositories in ns that point
// at the agent chart (the conventional one named after the chart, plus any
// other with the same URL).
func (s *Service) agentChartSources(ctx context.Context, dyn dynamic.Interface, ns string) (map[string]bool, error) {
	names := map[string]bool{s.cfg.Compose.ChartName: true}
	list, err := dyn.Resource(s.ociRepositoryGVR()).Namespace(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, wrapKube(err, "list ocirepositories in "+ns)
	}
	for _, item := range list.Items {
		url, _, _ := unstructured.NestedString(item.Object, "spec", "url")
		if url == s.cfg.Compose.ChartOCIURL {
			names[item.GetName()] = true
		}
	}
	return names, nil
}

// agentHelmReleases lists the HelmReleases of the site that render the agent
// chart, keyed by name.
func (s *Service) agentHelmReleases(ctx context.Context, st *site) (map[string]*unstructured.Unstructured, error) {
	ns := st.fluxNS
	sources, err := s.agentChartSources(ctx, st.flux, ns)
	if err != nil {
		return nil, err
	}
	list, err := st.flux.Resource(s.helmReleaseGVR()).Namespace(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, wrapKube(err, "list helmreleases in "+ns)
	}
	out := map[string]*unstructured.Unstructured{}
	for i := range list.Items {
		hr := &list.Items[i]
		if ref := chartRefOf(hr); ref != nil {
			if ref.Kind != kindOCIRepository || !sources[ref.Name] {
				continue
			}
			if ref.Namespace != "" && ref.Namespace != ns {
				continue
			}
		} else if !s.selectsAgentChart(hr) {
			continue
		}
		if !st.ownsRelease(hr) {
			continue
		}
		out[hr.GetName()] = hr
	}
	return out, nil
}

// selectsAgentChart reports whether a release without spec.chartRef selects
// the agent chart by name with spec.chart (a chart template of a
// HelmRepository, GitRepository or Bucket): such a release renders an agent
// too, and is listed before helm-controller rendered its Agent.
func (s *Service) selectsAgentChart(hr *unstructured.Unstructured) bool {
	chart, _, _ := unstructured.NestedString(hr.Object, "spec", "chart", "spec", "chart")
	chart = strings.TrimSuffix(strings.TrimSpace(chart), "/")
	if chart == "" || s.cfg.Compose.ChartName == "" {
		return false
	}
	return chart == s.cfg.Compose.ChartName || path.Base(chart) == s.cfg.Compose.ChartName
}

// ---- model configs ----------------------------------------------------------

// ListModelConfigs lists the kagent ModelConfigs of a namespace, on the
// target cluster when one is named, with the namespace default marked.
func (s *Service) ListModelConfigs(ctx context.Context, loc Location) ([]ModelConfig, error) {
	st, err := s.site(ctx, loc)
	if err != nil {
		return nil, err
	}
	models, err := s.readModelConfigs(ctx, st)
	if err != nil {
		return nil, err
	}
	return models.configs, nil
}

func (s *Service) readModelConfigs(ctx context.Context, st *site) (namespaceModels, error) {
	ns := st.ns()
	list, err := st.agent.Resource(s.modelConfigGVR()).Namespace(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return namespaceModels{}, wrapKube(err, "list modelconfigs in "+ns)
	}
	models := namespaceModels{namespace: ns, configs: make([]ModelConfig, 0, len(list.Items)), marked: markedModelConfigs(list.Items)}
	for _, item := range list.Items {
		mc := ModelConfig{Name: item.GetName(), Namespace: item.GetNamespace(), ETag: ModelConfigETag(&item)}
		mc.Provider, _, _ = unstructured.NestedString(item.Object, "spec", "provider")
		mc.Model, _, _ = unstructured.NestedString(item.Object, "spec", "model")
		if mc.CredentialSecret, _, _ = unstructured.NestedString(item.Object, "spec", "apiKeySecret"); mc.CredentialSecret != "" {
			mc.CredentialKey, _, _ = unstructured.NestedString(item.Object, "spec", "apiKeySecretKey")
		}
		conds := conditionsOfObject(&item)
		mc.Accepted = conditionStatus(conds, conditionAccepted)
		mc.ResolvedRefs = conditionStatus(conds, conditionResolvedRefs)
		if c := findCondition(conds, conditionAccepted); c != nil {
			mc.Message = c.Message
		}
		mc.ManagedBy = item.GetLabels()[ManagedByLabel]
		mc.Default = len(models.marked) == 1 && item.GetName() == models.marked[0]
		modelSettings(&item, &mc)
		models.configs = append(models.configs, mc)
	}
	sort.Slice(models.configs, func(i, j int) bool { return models.configs[i].Name < models.configs[j].Name })
	return models, nil
}

// harnessFor resolves the Harness an agent runs on: name, else the platform
// Harness, with its object (nil when the platform Harness is absent). A named
// Harness must exist in ns (the refusal lists the ones that do); the platform
// Harness may be absent (the connectivity chart provisions it, and the Agent
// reports ResolvedRefs False until then).
func (s *Service) harnessFor(ctx context.Context, dyn dynamic.Interface, ns, name string) (string, *unstructured.Unstructured, error) {
	harness := orDefault(name, s.cfg.Compose.HarnessName)
	h, err := s.getObject(ctx, dyn, s.harnessGVR(), ns, harness, "harness")
	if err != nil {
		return harness, nil, err
	}
	if h != nil || name == "" {
		return harness, h, nil
	}
	list, err := dyn.Resource(s.harnessGVR()).Namespace(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return harness, nil, wrapKube(err, "list harnesses in "+ns)
	}
	names := make([]string, 0, len(list.Items))
	for i := range list.Items {
		names = append(names, list.Items[i].GetName())
	}
	if len(names) == 0 {
		return harness, nil, invalidf("harness %q does not exist in namespace %s (no Harness there)", name, ns)
	}
	slices.Sort(names)
	return harness, nil, invalidf("harness %q does not exist in namespace %s; valid: %s", name, ns, strings.Join(names, ", "))
}

// ---- skills -------------------------------------------------------------------

// ListSkills discovers skills in the configured (or the given) repository,
// or lists skill-manager's catalogue as the caller when it serves the skills
// (deprecated: skill-manager's own tools list them). With a filter, every
// repository stays with only the skills that carry any of its tags.
func (s *Service) ListSkills(ctx context.Context, repository, ref string, refresh bool, filter tags.Filter) (any, error) {
	if s.cfg.SkillManager != nil {
		return s.listSkillManagerSkills(ctx, repository, ref, refresh, filter)
	}
	if s.skills == nil {
		return nil, fmt.Errorf("%w: no skill repositories are configured", ErrUnsupported)
	}
	res, err := s.skills.List(ctx, repository, ref, refresh)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	// A private repository is listed only to a caller who can read it.
	out := &skills.Result{Repositories: []skills.Repository{}}
	for _, repo := range res.Repositories {
		if repo.Private {
			err := fmt.Errorf("%w: %s: no check of who can read it", skills.ErrNotReadable, repo.RepoURL)
			if rc, ok := s.pinner.(ReadChecker); ok {
				err = rc.RequireReadable(ctx, repo.RepoURL)
			}
			if err != nil {
				repo = skills.Repository{RepoURL: repo.RepoURL, Private: true, Skills: []skills.Skill{}, Error: err.Error(), FetchedAt: repo.FetchedAt}
			}
		}
		repo.Skills = skillsTagged(repo.Skills, filter)
		out.Repositories = append(out.Repositories, repo)
	}
	return out, nil
}

// listSkillManagerSkills is skill-manager's GET /v1/skills, filtered.
func (s *Service) listSkillManagerSkills(ctx context.Context, repository, ref string, refresh bool, filter tags.Filter) (map[string]any, error) {
	if ref != "" {
		return nil, invalidf("ref is not taken here: skill-manager (%s) reads each source at its configured ref", s.cfg.SkillManager.URL())
	}
	res, err := s.cfg.SkillManager.Skills(ctx, repository, refresh)
	if err != nil {
		return nil, skillManagerError(err)
	}
	if len(filter) == 0 {
		return res, nil
	}
	repos, _ := res["repositories"].([]any)
	for _, raw := range repos {
		repo, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		list, _ := repo[skillsValuesKey].([]any)
		kept := []any{}
		for _, item := range list {
			sk, _ := item.(map[string]any)
			var have []string
			if raw, ok := sk["tags"].([]any); ok {
				for _, t := range raw {
					if t, ok := t.(string); ok {
						have = append(have, t)
					}
				}
			}
			if filter.Matches(tags.Normalize(have)) {
				kept = append(kept, item)
			}
		}
		repo[skillsValuesKey] = kept
	}
	return res, nil
}

// skillsTagged keeps the skills that carry any tag of filter, in a new
// slice (list is the discoverer's cache); nil stays nil, an empty filter
// keeps list.
func skillsTagged(list []skills.Skill, filter tags.Filter) []skills.Skill {
	if len(filter) == 0 || list == nil {
		return list
	}
	kept := []skills.Skill{}
	for _, sk := range list {
		if filter.Matches(sk.Tags) {
			kept = append(kept, sk)
		}
	}
	return kept
}

// ToolsetMaxItems returns the inline count the resolved chart schema accepts.
func (s *Service) ToolsetMaxItems(ctx context.Context) int {
	document, _ := s.chart.Schema(ctx).Document.(map[string]any)
	maximum, _, _ := unstructured.NestedFloat64(document, "properties", ToolsValuesKey, "maxItems")
	return int(maximum)
}

// chartTakesTags reports whether the agent chart that validates the agents
// declares agent.tags (2.5.0 on); an older chart's schema refuses the key.
func (s *Service) chartTakesTags(ctx context.Context) bool {
	doc, _ := s.chart.Schema(ctx).Document.(map[string]any)
	_, found, _ := unstructured.NestedFieldNoCopy(doc, "properties", "agent", "properties", "tags")
	return found
}

// ---- validate ------------------------------------------------------------------

// checkSpec runs the request-level checks of a create that need no cluster.
func checkSpec(spec Spec) []error {
	var errs []error
	if err := ValidateName(spec.Name); err != nil {
		errs = append(errs, err)
	}
	if err := ValidateToolList(spec.Tools, true); err != nil {
		errs = append(errs, err)
	}
	if err := ValidateToolApproval(spec.ToolApproval); err != nil {
		errs = append(errs, err)
	}
	if err := ValidateSkills(spec.Skills); err != nil {
		errs = append(errs, err)
	}
	if err := ValidatePlugins(spec.Plugins); err != nil {
		errs = append(errs, err)
	}
	if err := ValidateSystemMessage(spec.SystemMessage); err != nil {
		errs = append(errs, err)
	}
	for _, k := range creatorAnnotations {
		if _, ok := spec.Annotations[k]; ok {
			errs = append(errs, invalidf("annotation %s is set by agent-manager to the caller who creates the agent", k))
		}
	}
	if err := refuseDefaultWorkspaceAnnotation(spec.Annotations, ""); err != nil {
		errs = append(errs, err)
	}
	if err := refusePlatformLabels(spec.Labels, nil); err != nil {
		errs = append(errs, err)
	}
	if err := ValidateDefaultWorkspace(spec.DefaultWorkspace, spec.Namespace, spec.Target); err != nil {
		errs = append(errs, err)
	}
	if err := refuseDefaultToolchainsAnnotation(spec.Annotations, ""); err != nil {
		errs = append(errs, err)
	}
	if err := ValidateDefaultToolchains(spec.DefaultToolchains, spec.Target); err != nil {
		errs = append(errs, err)
	}
	if err := spec.Validate(); err != nil {
		errs = append(errs, err)
	} else if spec.IsSet() {
		if err := spec.ValidateReleaseName(spec.Name); err != nil {
			errs = append(errs, err)
		}
	}
	return errs
}

// requireHarness checks the Harness a create names and returns it.
func (s *Service) requireHarness(ctx context.Context, dyn dynamic.Interface, ns string, spec Spec) (string, *unstructured.Unstructured, error) {
	return s.harnessFor(ctx, dyn, ns, spec.Harness)
}

// releaseHarness is the Harness an existing release runs on (its
// agent.harness value, else the platform's). A Harness the release names that
// is gone is refused: whether its guards apply cannot be told.
func (s *Service) releaseHarness(ctx context.Context, st *site, values map[string]any) (string, *unstructured.Unstructured, error) {
	return s.harnessFor(ctx, st.agent, st.ns(), s.releaseHarnessName(values))
}

// releaseHarnessName is the Harness a release's values name, empty for the
// platform's.
func (s *Service) releaseHarnessName(values map[string]any) string {
	agentBlock, _ := values["agent"].(map[string]any)
	name, _ := agentBlock["harness"].(string)
	if name == s.cfg.Compose.HarnessName {
		return ""
	}
	return name
}

// guardUpdate applies the coding-agent guards to an update's merged values,
// none for an agent on a kagent Harness, and the plugin check to a Harness
// change or a plugin pin the update adds or changes. An agent on a kagent
// Harness carries no egress note, however its Harness came to be one, and an
// agent that leaves a coding Harness leaves its platform-set egress behind. Its
// model's curated EgressPolicy follows the model as on a coding Harness
// (referModel).
func (s *Service) guardUpdate(ctx context.Context, st *site, upd Update, before, after map[string]any) ([]error, error) {
	harness, h, err := s.releaseHarness(ctx, st, after)
	runtime := harnessRuntime(h)
	if err != nil {
		if isDomainError(err) {
			return []error{err}, nil
		}
		return nil, err
	}
	var errs []error
	if isCodingRuntime(runtime) {
		var requested []string
		if upd.Egress != nil {
			requested = *upd.Egress
		}
		if errs, err = s.guardCoding(ctx, st, harness, runtime, before, after, requested); err != nil {
			return nil, err
		}
	} else {
		dropEgressNote(after)
		if upd.Harness != nil {
			if err := s.leaveCoding(ctx, st, upd, before, after); err != nil {
				return nil, err
			}
		}
		if upd.ModelConfig != nil || upd.EgressPolicyRefs != nil || upd.Harness != nil {
			previous, err := s.keylessModelOrigin(ctx, st, before)
			if err != nil {
				return nil, err
			}
			var named []string
			if upd.EgressPolicyRefs != nil {
				named = *upd.EgressPolicyRefs
			}
			if err := s.referModel(ctx, st, after, previous, named); err != nil {
				return nil, err
			}
		}
	}
	var accepted Plugins
	sameHarness := s.releaseHarnessName(before) == s.releaseHarnessName(after)
	if sameHarness {
		// A private plugin's format is part of its preflight: it is checked
		// again even where the Harness and the pin are unchanged.
		accepted = slices.DeleteFunc(effectivePlugins(before), func(p Plugin) bool {
			return p.Git != nil && st.sources.privatePlugin(p.Git.URL, p.Git.Commit, p.Path)
		})
	}
	errs = append(errs, s.checkPlugins(ctx, harness, h, after, accepted)...)
	if err := s.refuseCuratedOwnEgress(ctx, st, upd.Name, after); err != nil {
		if !isDomainError(err) {
			return nil, err
		}
		errs = append(errs, err)
	}
	if upd.DefaultToolchains != nil || !sameHarness {
		if err := s.checkDefaultToolchains(ctx, harness, runtime, after); err != nil {
			if !isDomainError(err) {
				return nil, err
			}
			errs = append(errs, err)
		}
	}
	return errs, nil
}

// leaveCoding drops what the platform set for the coding Harness from an agent
// that moves to a kagent one: the Harness's origin list, unless the update
// passes egress of its own, and the curated EgressPolicies that carry those
// origins, unless the update passes egressPolicyRefs of its own.
func (s *Service) leaveCoding(ctx context.Context, st *site, upd Update, before, after map[string]any) error {
	harness, fromHarness, err := s.releaseHarness(ctx, st, before)
	from := harnessRuntime(fromHarness)
	if err != nil && !isDomainError(err) {
		return err
	}
	agentBlock, _ := after["agent"].(map[string]any)
	if !isCodingRuntime(from) {
		return nil
	}
	if upd.Egress == nil {
		delete(agentBlock, "egress")
	}
	origins, _ := s.harnessEgress(harness)
	if upd.EgressPolicyRefs != nil || len(origins) == 0 || len(egressPolicyRefsFromValues(after)) == 0 {
		return nil
	}
	policies, err := s.listEgressPolicies(ctx, st)
	if errors.Is(err, ErrForbidden) {
		return fmt.Errorf("%w: which EgressPolicies the Harness %s brought the agent cannot be read, so they cannot be dropped: pass egressPolicyRefs", err, harness)
	}
	if err != nil {
		return err
	}
	curated := CuratedEgressOrigins(policies)
	for _, origin := range origins {
		ReferModelEgress(agentBlock, curated, "", canonicalOrigin(origin), nil)
	}
	return nil
}

// ValidateCreate is create_agent without the write. It takes the write's mode
// and checks it the same way, so a dry run for mode commit answers as the
// commit would.
func (s *Service) ValidateCreate(ctx context.Context, spec Spec) (*ValidateResult, error) {
	return s.ValidateCreateWithApproval(ctx, spec, nil)
}

func (s *Service) ValidateCreateWithApproval(ctx context.Context, spec Spec, approval *ApprovalChange) (*ValidateResult, error) {
	if err := rejectRemoved(spec.removed()...); err != nil {
		return nil, err
	}
	if err := spec.normalizeTools(); err != nil {
		return nil, err
	}
	if err := approval.normalize(); err != nil {
		return nil, err
	}
	mode, err := s.checkMode(spec.WriteOptions)
	if err != nil {
		return nil, err
	}
	st, err := s.site(ctx, spec.Location)
	if err != nil {
		return nil, err
	}
	// A caller who may not create is told so as a violation, with the
	// manifests the review page shows, and nothing about the name.
	var refused error
	if mode == ModeApply {
		if err := s.requireCreate(ctx, st, spec.Name); errorsIs(err, ErrForbidden) {
			refused = err
		} else if err != nil {
			return nil, err
		}
	}
	ns := st.ns()
	spec.Namespace = ns
	res := &ValidateResult{Mode: "create"}
	if refused != nil {
		res.addError(refused)
	}
	for _, e := range checkSpec(spec) {
		res.addError(e)
	}
	if err := s.refuseAllowOverAsk(ctx, "create_agent", nil, spec.Tools, spec.ToolApproval, true); err != nil {
		if !isDomainError(err) {
			return nil, err
		}
		res.addError(err)
	}
	if err := s.requireTargetMuster(st); err != nil {
		res.addError(err)
	}
	if mc, fromDefault, err := s.resolveModelConfig(ctx, st, spec.ModelConfig); err != nil {
		if !isDomainError(err) {
			return nil, err
		}
		res.addError(err)
	} else {
		spec.ModelConfig = mc.Name
		res.ModelConfig, res.ModelConfigFromDefault = mc.Name, fromDefault
		if note := modelConfigNote(mc); note != "" {
			res.Notes = append(res.Notes, note)
		}
	}
	if err := s.requireEgressPolicies(ctx, st, spec.EgressPolicyRefs); err != nil {
		if !isDomainError(err) {
			return nil, err
		}
		res.addError(err)
	}
	if err := s.requireConnectors(ctx, st, spec.Name, spec.Connectors); err != nil {
		if !isDomainError(err) {
			return nil, err
		}
		res.addError(err)
	}
	harness, h, err := s.requireHarness(ctx, st.agent, ns, spec)
	runtime := harnessRuntime(h)
	if err != nil {
		if !isDomainError(err) {
			return nil, err
		}
		res.addError(err)
	}
	// Without create the name stays unchecked: the answer must not tell
	// whether it is taken.
	if refused == nil {
		if err := s.requireFreeName(ctx, st, spec.Name); errorsIs(err, ErrConflict) {
			res.addError(err)
		} else if err != nil {
			// A read the caller may not make, or a transient one, leaves the
			// name unchecked; create_agent still refuses a taken name.
			res.Notes = append(res.Notes, fmt.Sprintf("the name %q could not be checked for a clash: %v", spec.Name, err))
		}
	}
	if err := requireReadableSkills(ctx, s.readPinner(st), spec.Skills); err != nil {
		res.addError(err)
	}
	if err := requireReadablePlugins(ctx, s.readPinner(st), spec.Plugins); err != nil {
		res.addError(err)
	}
	if sk, pl, err := pinSources(ctx, s.pinner, spec.Skills, spec.Plugins, false); err != nil {
		res.addError(err)
	} else {
		spec.Skills, spec.Plugins = sk, pl
	}
	values := BuildValues(spec, st.compose)
	if err := s.prepareSharedSources(ctx, st, values, "create", spec.Name, nil); err != nil {
		res.addError(err)
	}
	olderChart := s.requireSourceToolApproval(ctx, st)
	if err := setToolListValues(values, spec.Tools, spec.ToolApproval, olderChart, s.sendsApproval()); err != nil {
		res.addError(err)
	}
	setCreator(values, RequestedBy(ctx), UserName(ctx))
	if !isCodingRuntime(runtime) {
		dropEgressNote(values)
		if err := s.referModel(ctx, st, values, "", nil); err != nil {
			return nil, err
		}
	}
	if isCodingRuntime(runtime) {
		errs, err := s.guardCoding(ctx, st, harness, runtime, nil, values, spec.Egress)
		if err != nil {
			return nil, err
		}
		for _, e := range errs {
			res.addError(e)
		}
	}
	if err := s.refuseCuratedOwnEgress(ctx, st, spec.Name, values); err != nil {
		if !isDomainError(err) {
			return nil, err
		}
		res.addError(err)
	}
	for _, e := range s.checkPlugins(ctx, harness, h, values, nil) {
		res.addError(e)
	}
	if err := s.checkDefaultToolchains(ctx, harness, runtime, values); err != nil {
		if !isDomainError(err) {
			return nil, err
		}
		res.addError(err)
	}
	check, err := s.checkValues(ctx, st, spec.Name, values)
	if err != nil {
		return nil, err
	}
	res.Errors = append(res.Errors, check.violations...)
	res.Notes = append(res.Notes, check.notes...)
	res.SchemaVersion, res.SchemaSource = check.schema.Version, check.schema.Source
	res.Manifests = st.manifests(spec.Name, values)
	releaseRefused := false
	if st.sources != nil && len(res.Errors) == 0 {
		// The read-only release and Git checks of the write, before a
		// proposal is reported pending.
		err := s.createPreflight(ctx, st, spec, mode, values, res.Manifests)
		if err != nil {
			if !isDomainError(err) && !errorsIs(err, ErrForbidden) {
				return nil, err
			}
			res.addError(err)
			releaseRefused = true
		}
	}
	if !releaseRefused {
		if err := st.sources.pendingError(false); err != nil {
			res.addError(err)
		}
	}
	if approval != nil && len(res.Errors) == 0 {
		err := s.validateApprovalForProposedAgent(ctx, st, spec, *approval, values, mode)
		if err != nil {
			if !isDomainError(err) && !errorsIs(err, ErrForbidden) {
				return nil, err
			}
			res.Refused = []string{err.Error()}
			res.addError(err)
		} else {
			res.ApprovalChecked = true
		}
	}
	res.Valid = len(res.Errors) == 0
	return res, nil
}

func (s *Service) validateApprovalForProposedAgent(ctx context.Context, st *site, spec Spec, change ApprovalChange, values map[string]any, mode string) error {
	hr := st.helmRelease(spec.Name, values)
	input := SetApproval{Location: spec.Location, Name: spec.Name, Settings: change.Settings, ToolApproval: change.ToolApproval, WriteOptions: spec.WriteOptions}
	proposed, err := s.prepareApprovalUpdate(ctx, input, hr, spec.Tools, spec.ToolApproval, mode)
	if err != nil {
		return err
	}
	if mode == ModeApply {
		if err := s.requireHelmReleaseUpdate(ctx, st, hr); err != nil {
			return err
		}
	}
	after := runtime.DeepCopyJSON(values)
	olderChart := s.requireSourceToolApproval(ctx, st)
	if err := setToolListValues(after, *proposed.Tools, *proposed.ToolApproval, olderChart, s.sendsApproval()); err != nil {
		return err
	}
	return s.requireValidValues(ctx, st, spec.Name, after)
}

func (s *Service) requireHelmReleaseUpdate(ctx context.Context, st *site, hr *unstructured.Unstructured) error {
	access := s.createAccess(hr.GetNamespace())
	access.Verb, access.Name = verbUpdate, hr.GetName()
	review := &authorizationv1.SelfSubjectAccessReview{Spec: authorizationv1.SelfSubjectAccessReviewSpec{ResourceAttributes: access}}
	answer, err := st.fluxClient.Typed().AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, review, metav1.CreateOptions{})
	if err != nil {
		return wrapKube(err, "review update access to HelmRelease")
	}
	if !answer.Status.Allowed {
		return forbiddenf("saving approval settings requires update access to HelmRelease %s/%s", hr.GetNamespace(), hr.GetName())
	}
	return nil
}

// requireCreate fails with forbidden unless the caller may create a
// HelmRelease in the site's Flux namespace, asked with a
// SelfSubjectAccessReview. It runs before requireFreeName: a caller who may
// read the namespace but not create in it gets 403 whether or not the name is
// taken, never a 409 that names an existing release.
func (s *Service) requireCreate(ctx context.Context, st *site, name string) error {
	gvr := s.helmReleaseGVR()
	review := &authorizationv1.SelfSubjectAccessReview{Spec: authorizationv1.SelfSubjectAccessReviewSpec{
		ResourceAttributes: s.createAccess(st.fluxNS),
	}}
	res, err := st.fluxClient.Typed().AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, review, metav1.CreateOptions{})
	if err != nil {
		return wrapKube(err, fmt.Sprintf("review create access to HelmReleases in %s", st.fluxNS))
	}
	if res.Status.Allowed {
		return nil
	}
	// The refusal reads as the API server's own, naming the user as the API
	// server authenticated it: what a create without the review would answer.
	cause := fmt.Errorf("%s cannot create resource %q in API group %q in the namespace %q", s.apiserverUser(ctx, st), gvr.Resource, gvr.Group, st.fluxNS)
	what := fmt.Sprintf("create HelmRelease %s/%s", st.fluxNS, st.releaseName(name))
	return wrapKube(apierrors.NewForbidden(gvr.GroupResource(), st.releaseName(name), cause), what)
}

// apiserverUser names the caller as the installation's API server
// authenticates it (a SelfSubjectReview), as its own Forbidden does:
// `User "oidc:jane@example.com"`. Without an answer it is "the caller".
func (s *Service) apiserverUser(ctx context.Context, st *site) string {
	review, err := st.fluxClient.Typed().AuthenticationV1().SelfSubjectReviews().Create(ctx, &authenticationv1.SelfSubjectReview{}, metav1.CreateOptions{})
	if err != nil || review.Status.UserInfo.Username == "" {
		return "the caller"
	}
	return fmt.Sprintf("User %q", review.Status.UserInfo.Username)
}

// requireFreeName fails when a HelmRelease of that name exists, or an Agent
// of that name exists or a HelmRelease renders one, whatever its name: two
// releases rendering one Agent overwrite each other. A name the platform
// ships an agent under (default-agent) is taken in every namespace.
func (s *Service) requireFreeName(ctx context.Context, st *site, name string) error {
	if name == "" {
		return nil
	}
	if hr, err := s.getHelmRelease(ctx, st.flux, st.fluxNS, st.releaseName(name)); err != nil {
		return err
	} else if hr != nil {
		return conflictf("HelmRelease %s/%s already exists; use update_agent to change it", st.fluxNS, st.releaseName(name))
	}
	if obj, err := s.getAgentObject(ctx, st.agent, st.ns(), name); err != nil {
		return err
	} else if obj != nil {
		if owner, ownerNS := ownerOf(obj); owner != "" {
			return conflictf("Agent %s already exists, rendered by HelmRelease %s/%s; pick another name", st.describe(name), ownerNS, owner)
		}
		return conflictf("Agent %s already exists without a HelmRelease (a bare Agent); delete it first (delete_agent with force) or pick another name", st.describe(name))
	}
	// The platform's releases live in its own namespace and target this one:
	// every namespace, else (refused) the site's.
	list, err := st.flux.Resource(s.helmReleaseGVR()).List(ctx, metav1.ListOptions{})
	if err != nil {
		if list, err = st.flux.Resource(s.helmReleaseGVR()).Namespace(st.fluxNS).List(ctx, metav1.ListOptions{}); err != nil {
			return wrapKube(err, "list helmreleases in "+st.fluxNS)
		}
	}
	for i := range list.Items {
		hr := &list.Items[i]
		secret, ns, agent := renderedAgent(hr)
		// On a workload cluster, a release of the site's namespace with its
		// kubeconfig; on this cluster, one without.
		here := secret == "" && !st.loc.IsSet() || st.loc.IsSet() && secret == st.loc.KubeconfigSecret() && hr.GetNamespace() == st.fluxNS
		if here && ns == st.ns() && agent == name {
			return conflictf("Agent %s is rendered by HelmRelease %s/%s; pick another name", st.describe(name), hr.GetNamespace(), hr.GetName())
		}
		if agent == name && PlatformOwnedRelease(hr) {
			return platformNameTaken(name, ns)
		}
	}
	return s.requireNotPlatformName(ctx, st, name)
}

// platformNameTaken refuses a name the platform ships an agent under.
func platformNameTaken(name, ns string) error {
	return conflictf("the name %q is taken by the Agent Platform's agent %s/%s; pick another name", name, ns, name)
}

// requireNotPlatformName fails when an Agent the platform ships has that
// name in any namespace of the installation: the platform's agents come
// first, and a namesake elsewhere reads as theirs. It lists the labelled
// Agents once across all namespaces, else (refused) once per managed one.
func (s *Service) requireNotPlatformName(ctx context.Context, st *site, name string) error {
	selector := metav1.ListOptions{LabelSelector: PlatformManagedByLabel + "=" + PlatformManagedByValue}
	var found []unstructured.Unstructured
	if list, err := st.flux.Resource(s.agentGVR()).List(ctx, selector); err == nil {
		found = list.Items
	} else {
		for _, ns := range s.Managed(ctx) {
			if list, err := st.flux.Resource(s.agentGVR()).Namespace(ns).List(ctx, selector); err == nil {
				found = append(found, list.Items...)
			}
		}
	}
	for _, obj := range found {
		if obj.GetName() == name {
			return platformNameTaken(name, obj.GetNamespace())
		}
	}
	return nil
}

// renderedAgent is the Agent a release of the agent chart renders: the
// kubeconfig Secret of its cluster (empty for this one), its namespace and
// its name (values agent.name, else the Helm release name).
func renderedAgent(hr *unstructured.Unstructured) (secret, ns, name string) {
	secret, ns = placedOn(hr)
	if ns == "" {
		ns = hr.GetNamespace()
	}
	if name, _, _ = unstructured.NestedString(hr.Object, "spec", "values", "agent", "name"); name != "" {
		return secret, ns, name
	}
	if name, _, _ = unstructured.NestedString(hr.Object, "spec", "releaseName"); name != "" {
		return secret, ns, name
	}
	// helm-controller's default release name: [<targetNamespace>-]<name>.
	if target, _, _ := unstructured.NestedString(hr.Object, "spec", "targetNamespace"); target != "" {
		return secret, ns, target + "-" + hr.GetName()
	}
	return secret, ns, hr.GetName()
}

// requireTargetMuster refuses an agent on a workload cluster when the
// installation names no muster URL those clusters reach: the in-cluster one
// resolves on the installation only.
func (s *Service) requireTargetMuster(st *site) error {
	if st.loc.IsSet() && st.compose.MusterURL == "" {
		return invalidf("this installation has no muster URL for agents on workload clusters (agent-manager's targetMusterURL); an agent on cluster %s could not reach muster", st.loc.Cluster)
	}
	return nil
}

// ValidateUpdate is update_agent without the write, under the write's
// ownership rule: a GitOps-owned release is refused in mode apply and
// validated in mode commit, the mode whose pull request writes it. The commit
// target itself (the repository, the release's file) is the write's check,
// and so are the values of that file, which the write starts from in mode
// commit: this validates the change on the live release's values.
func (s *Service) ValidateUpdate(ctx context.Context, upd Update) (*ValidateResult, error) {
	return s.validateUpdate(ctx, upd, nil)
}

func (s *Service) validateUpdate(ctx context.Context, upd Update, approval *ApprovalChange) (*ValidateResult, error) {
	if err := rejectRemoved(upd.removed()...); err != nil {
		return nil, err
	}
	if err := upd.normalizeTools(); err != nil {
		return nil, err
	}
	if err := approval.normalize(); err != nil {
		return nil, err
	}
	if upd.tool == "" {
		upd.tool = "update_agent"
	}
	var err error
	if upd.Mode, err = s.checkMode(upd.WriteOptions); err != nil {
		return nil, err
	}
	st, err := s.site(ctx, upd.Location)
	if err != nil {
		return nil, err
	}
	hr, _, err := s.writableHelmRelease(ctx, st, upd.Name, upd.Force, upd.Mode == ModeCommit)
	if err != nil {
		return nil, err
	}
	res := &ValidateResult{Mode: "update"}
	live, _, _ := unstructured.NestedMap(hr.Object, "spec", "values")
	var (
		gitCommit  *agentCommit
		gitRelease string
	)
	if upd.Mode == ModeCommit && st.compose.SharedSkillsHere && st.compose.SharedSkillsSecretName != "" {
		// The private source preflight checks what the commit would write:
		// the values of the release's file in Git, which may hold sources
		// Flux has not applied yet.
		c, file, inGit, err := s.releaseInGit(ctx, st, hr, upd.Name, upd.WriteOptions)
		gitCommit, gitRelease = c, file
		if err != nil {
			if errors.Is(err, ErrConflict) {
				res.addError(err)
				return res, nil
			}
			return nil, fmt.Errorf("the release's values in Git, which the private source checks need in mode commit, could not be read: %w", err)
		}
		live = inGit
	}
	values, before, err := s.mergedValues(ctx, st, upd, hr, live)
	if err != nil {
		if !isDomainError(err) {
			return nil, err
		}
		res.addError(err)
	}
	if values != nil && (upd.Tools != nil || upd.ToolApproval != nil) {
		beforeList, _ := toolListFromValues(before)
		afterList, afterToolApproval := toolListFromValues(values)
		if err := s.refuseAllowOverAsk(ctx, upd.tool, beforeList, afterList, afterToolApproval, upd.ToolApproval != nil); err != nil {
			if !isDomainError(err) {
				return nil, err
			}
			res.addError(err)
		}
	}
	if values != nil {
		guardErrs, err := s.guardUpdate(ctx, st, upd, before, values)
		if err != nil {
			return nil, err
		}
		for _, e := range guardErrs {
			res.addError(e)
		}
	}
	var updateSave *grantSave
	if approval != nil && len(res.Errors) == 0 {
		if upd.hasValueFields() {
			save := grantSaveForUpdate(st, upd, hr, values, upd.Mode == ModeCommit)
			updateSave = &save
		}
		list, def := toolListFromValues(values)
		change := SetApproval{Location: upd.Location, Name: upd.Name, Settings: approval.Settings, ToolApproval: approval.ToolApproval, WriteOptions: upd.WriteOptions}
		proposed, err := s.prepareApprovalUpdate(ctx, change, hr, list, def, upd.Mode)
		if err == nil && upd.Mode == ModeApply {
			err = s.requireHelmReleaseUpdate(ctx, st, hr)
		}
		if err == nil {
			olderChart := s.requireReleaseToolApproval(ctx, st, hr, values)
			err = setToolListValues(values, *proposed.Tools, *proposed.ToolApproval, olderChart, s.sendsApproval())
		}
		if err != nil {
			if !isDomainError(err) && !errorsIs(err, ErrForbidden) {
				return nil, err
			}
			res.Refused = []string{err.Error()}
			res.addError(err)
		}
		res.ApprovalChecked = err == nil
		upd.granted = proposed.granted
	}
	check, err := s.checkValues(ctx, st, upd.Name, values)
	if err != nil {
		return nil, err
	}
	res.Errors = append(res.Errors, check.violations...)
	res.Notes = append(res.Notes, check.notes...)
	res.SchemaVersion, res.SchemaSource = check.schema.Version, check.schema.Source
	res.Manifests = st.manifests(upd.Name, values)
	releaseRefused := false
	if st.sources != nil && len(res.Errors) == 0 {
		// The release and Git checks of the write, read-only, before a
		// proposal is reported pending.
		if err := s.previewReleaseChecks(ctx, st, upd, hr, values, gitCommit, gitRelease, res); err != nil {
			if !isDomainError(err) && !errorsIs(err, ErrForbidden) {
				return nil, err
			}
			res.addError(err)
			releaseRefused = true
		}
	}
	if !releaseRefused {
		if err := st.sources.pendingError(false); err != nil {
			res.addError(err)
		}
	}
	res.Valid = len(res.Errors) == 0
	if res.Valid {
		save := grantSaveForUpdate(st, upd, hr, values, upd.Mode == ModeCommit)
		_, res.Dropped, err = s.previewGrants(ctx, save, updateSave)
		if err != nil {
			return nil, err
		}
	}
	return res, nil
}

// previewReleaseChecks runs, for validate_agent, the read-only release and
// Git checks update_agent runs before its evidence: the release written must
// be the validated chart without post-renderers (requireValidatedRelease),
// and in mode commit the pull request's plan, its dry run and the file checks
// on the prospective merge of its open one (precheck); in mode apply the API
// server's dry run of the release. c and file are the release's commit and
// file where already read.
func (s *Service) previewReleaseChecks(ctx context.Context, st *site, upd Update, hr *unstructured.Unstructured, values map[string]any, c *agentCommit, file string, res *ValidateResult) error {
	written := withValues(hr, values)
	if upd.Mode == ModeCommit {
		var err error
		if written, err = manifestObject(res.Manifests.HelmRelease); err != nil {
			return err
		}
	}
	if err := s.requireValidatedRelease(ctx, st, written, false); err != nil {
		return err
	}
	if upd.Mode != ModeCommit {
		return s.dryRunReleaseUpdate(ctx, st, hr, values)
	}
	if c == nil {
		var err error
		if c, file, _, err = s.releaseInGit(ctx, st, hr, upd.Name, upd.WriteOptions); err != nil {
			return err
		}
	}
	if err := s.requireChartSourceInGit(ctx, st, c, written); err != nil {
		return err
	}
	return c.precheck(ctx, st, map[string][]byte{file: []byte(res.Manifests.HelmRelease)}, nil, commitBranch("update", st.ns(), upd.Name))
}

func (r *ValidateResult) addError(err error) {
	r.Errors = append(r.Errors, strings.TrimPrefix(strings.TrimPrefix(err.Error(), ErrInvalid.Error()+": "), ErrConflict.Error()+": "))
}

func isDomainError(err error) bool {
	for _, sentinel := range []error{ErrInvalid, ErrNotFound, ErrConflict, ErrGitOpsOwned, ErrUnsupported, ErrApprovalUnavailable} {
		if errorsIs(err, sentinel) {
			return true
		}
	}
	return false
}

// ---- create --------------------------------------------------------------------

// Create composes and applies the OCIRepository (when missing) and the
// HelmRelease of a new agent after pinning its skills and plugins and validating the
// values (checkValues: the chart schema, then the API server's dry-run of the
// rendered objects). Nothing is written when a check fails, or
// on a dry run. In commit mode the two land as files of a pull request in the
// repository that owns the namespace instead. The evidence of a private
// source preflight is stored as the last step before the write
// (recordSourceEvidence).
func (s *Service) Create(ctx context.Context, spec Spec) (*CreateResult, error) {
	ns, err := s.Namespace(ctx, spec.Namespace)
	if err != nil {
		return nil, err
	}
	spec.Namespace = ns
	if err := rejectRemoved(spec.removed()...); err != nil {
		return nil, err
	}
	mode, err := s.checkMode(spec.WriteOptions)
	if err != nil {
		return nil, err
	}
	if err := spec.normalizeTools(); err != nil {
		return nil, err
	}
	if errs := checkSpec(spec); len(errs) > 0 {
		return nil, errs[0]
	}
	if err := s.refuseAllowOverAsk(ctx, "create_agent", nil, spec.Tools, spec.ToolApproval, true); err != nil {
		return nil, err
	}
	st, err := s.site(ctx, spec.Location)
	if err != nil {
		return nil, err
	}
	if err := s.requireTargetMuster(st); err != nil {
		return nil, err
	}
	// Mode commit writes as the caller in git, where the repository decides.
	if mode == ModeApply {
		if err := s.requireCreate(ctx, st, spec.Name); err != nil {
			return nil, err
		}
	}
	if err := s.requireFreeName(ctx, st, spec.Name); err != nil {
		return nil, err
	}
	mc, fromDefault, err := s.resolveModelConfig(ctx, st, spec.ModelConfig)
	if err != nil {
		return nil, err
	}
	spec.ModelConfig = mc.Name
	if err := s.requireEgressPolicies(ctx, st, spec.EgressPolicyRefs); err != nil {
		return nil, err
	}
	if err := s.requireConnectors(ctx, st, spec.Name, spec.Connectors); err != nil {
		return nil, err
	}
	harness, h, err := s.requireHarness(ctx, st.agent, ns, spec)
	runtime := harnessRuntime(h)
	if err != nil {
		return nil, err
	}
	if err := requireReadableSkills(ctx, s.readPinner(st), spec.Skills); err != nil {
		return nil, err
	}
	if err := requireReadablePlugins(ctx, s.readPinner(st), spec.Plugins); err != nil {
		return nil, err
	}
	if spec.Skills, spec.Plugins, err = pinSources(ctx, s.pinner, spec.Skills, spec.Plugins, false); err != nil {
		return nil, err
	}
	values := BuildValues(spec, st.compose)
	if err := s.prepareSharedSources(ctx, st, values, "create", spec.Name, nil); err != nil {
		return nil, err
	}
	olderChart := s.requireSourceToolApproval(ctx, st)
	if err := setToolListValues(values, spec.Tools, spec.ToolApproval, olderChart, s.sendsApproval()); err != nil {
		return nil, err
	}
	setCreator(values, RequestedBy(ctx), UserName(ctx))
	if !isCodingRuntime(runtime) {
		dropEgressNote(values)
		if err := s.referModel(ctx, st, values, "", nil); err != nil {
			return nil, err
		}
	}
	if isCodingRuntime(runtime) {
		errs, err := s.guardCoding(ctx, st, harness, runtime, nil, values, spec.Egress)
		if err != nil {
			return nil, err
		}
		if len(errs) > 0 {
			return nil, errs[0]
		}
	}
	if err := s.refuseCuratedOwnEgress(ctx, st, spec.Name, values); err != nil {
		return nil, err
	}
	if errs := s.checkPlugins(ctx, harness, h, values, nil); len(errs) > 0 {
		return nil, firstRefusal(errs)
	}
	if err := s.checkDefaultToolchains(ctx, harness, runtime, values); err != nil {
		return nil, err
	}
	if err := s.requireValidValues(ctx, st, spec.Name, values); err != nil {
		return nil, err
	}

	res := &CreateResult{RequestedBy: RequestedBy(ctx), ModelConfig: mc.Name, ModelConfigFromDefault: fromDefault, WriteOutcome: WriteOutcome{Mode: mode, DryRun: spec.DryRun}}
	res.Manifests = st.manifests(spec.Name, values)
	// The evidence (and a pending refusal) and the shared credential are the
	// last steps before the write; in mode commit, after the target and the
	// pull request's plan passed (createCommit). A dry run, which stores
	// nothing, runs the same checks first, so a preview answers pending only
	// for a proposal that passes them.
	beforeWrite := func() error {
		var err error
		if res.SourceEvidence, err = s.recordSourceEvidence(ctx, st, mode, values, spec.DryRun); err != nil {
			return err
		}
		return s.requireSharedCredential(ctx, st, values, spec.DryRun)
	}
	if mode == ModeCommit {
		return s.createCommit(ctx, st, spec, values, res, beforeWrite)
	}
	if st.sources != nil {
		if err := s.applyCreatePreflight(ctx, st, spec.Name, values); err != nil {
			return nil, err
		}
	}
	if err := beforeWrite(); err != nil {
		return nil, err
	}

	// The chart source is shared per namespace: create it once, reuse it after.
	fluxNS := st.fluxNS
	ociRepo := BuildOCIRepository(fluxNS, st.compose)
	existing, err := st.flux.Resource(s.ociRepositoryGVR()).Namespace(fluxNS).Get(ctx, ociRepo.GetName(), metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		if !spec.DryRun {
			if _, err := st.flux.Resource(s.ociRepositoryGVR()).Namespace(fluxNS).Create(ctx, ociRepo, metav1.CreateOptions{FieldManager: FieldManager}); err != nil {
				return nil, wrapKube(err, fmt.Sprintf("create OCIRepository %s/%s", fluxNS, ociRepo.GetName()))
			}
		}
		res.Created.OCIRepository = true
	case err != nil:
		return nil, wrapKube(err, fmt.Sprintf("get OCIRepository %s/%s", fluxNS, ociRepo.GetName()))
	default:
		if url, _, _ := unstructured.NestedString(existing.Object, "spec", "url"); url != s.cfg.Compose.ChartOCIURL {
			s.log.Warn("reusing an OCIRepository that points elsewhere", "namespace", fluxNS, "name", ociRepo.GetName(), "url", url, "expected", s.cfg.Compose.ChartOCIURL)
		}
		semver, _, _ := unstructured.NestedString(existing.Object, "spec", "ref", "semver")
		filter, _, _ := unstructured.NestedString(existing.Object, "spec", "ref", "semverFilter")
		if semver != s.cfg.Compose.ChartSemver || filter != s.cfg.Compose.ChartSemverFilter {
			s.log.Warn("reusing an OCIRepository on another range; the migrate command moves it", "namespace", fluxNS, "name", ociRepo.GetName(),
				"semver", semver, "semverFilter", filter, "expected", s.cfg.Compose.ChartSemver, "expectedSemverFilter", s.cfg.Compose.ChartSemverFilter)
		}
	}

	hr := st.helmRelease(spec.Name, values)
	if spec.DryRun {
		res.Created.HelmRelease = true
		res.Agent = Agent{Name: spec.Name, Namespace: ns, Target: spec.Target, Managed: ManagedHelmRelease}
		applyHelmRelease(&res.Agent, hr, s.ownership(ctx, st, hr), s.cfg.Tags)
		return res, nil
	}
	created, err := st.flux.Resource(s.helmReleaseGVR()).Namespace(fluxNS).Create(ctx, hr, metav1.CreateOptions{FieldManager: FieldManager})
	if err != nil {
		return nil, wrapKube(err, fmt.Sprintf("create HelmRelease %s/%s", fluxNS, hr.GetName()))
	}
	res.Created.HelmRelease = true
	agent := Agent{Name: spec.Name, Namespace: ns, Target: spec.Target, Managed: ManagedHelmRelease}
	applyHelmRelease(&agent, created, s.ownership(ctx, st, created), s.cfg.Tags)
	attached := []Agent{agent}
	s.attachGrants(ctx, ns, attached, !spec.DryRun)
	res.Agent = attached[0]
	if status, err := s.status(ctx, st, spec.Name); err == nil {
		res.Status = status
	}
	s.log.Info("agent created", UserAttr(ctx), "namespace", ns, "cluster", spec.Cluster, "name", spec.Name, "modelConfig", spec.ModelConfig, skillsValuesKey, len(spec.Skills), "ociRepositoryCreated", res.Created.OCIRepository)
	s.logAccessChanges(ctx, "create_agent", ns+"/"+spec.Name, nil, values)
	return res, nil
}

// createCommit is Create in commit mode: the HelmRelease as a file of
// agent-manager's directory in the repository that owns the namespace, with
// the shared chart source beside it when the namespace has none yet (or the
// directory carries it already), in one pull request as the caller. A file
// of the chart source that holds more than that chart source stays as it is
// (writeChartSource). An organization's content path never takes the chart
// source: the namespace must have agent-platform-operator's. Nothing is
// written live.
// applyCreatePreflight is the read-only part of an apply-mode create with
// private sources that comes before pending evidence and the shared
// credential: the chart source must be the chart the values were validated
// against, or be created from it (dry run), and the API server must accept
// the release (dry run).
func (s *Service) applyCreatePreflight(ctx context.Context, st *site, name string, values map[string]any) error {
	ociRepo := BuildOCIRepository(st.fluxNS, st.compose)
	if err := s.requireValidatedChartSource(ctx, st, st.fluxNS, ociRepo.GetName(), true); err != nil {
		return err
	}
	ociClient := st.flux.Resource(s.ociRepositoryGVR()).Namespace(st.fluxNS)
	if _, err := ociClient.Get(ctx, ociRepo.GetName(), metav1.GetOptions{}); apierrors.IsNotFound(err) {
		if _, err := ociClient.Create(ctx, ociRepo, metav1.CreateOptions{FieldManager: FieldManager, DryRun: []string{metav1.DryRunAll}}); err != nil {
			return wrapKube(err, fmt.Sprintf("dry-run create OCIRepository %s/%s", st.fluxNS, ociRepo.GetName()))
		}
	} else if err != nil {
		return wrapKube(err, fmt.Sprintf("get OCIRepository %s/%s", st.fluxNS, ociRepo.GetName()))
	}
	hr := st.helmRelease(name, values)
	if _, err := st.flux.Resource(s.helmReleaseGVR()).Namespace(st.fluxNS).Create(ctx, hr, metav1.CreateOptions{FieldManager: FieldManager, DryRun: []string{metav1.DryRunAll}}); err != nil {
		return wrapKube(err, fmt.Sprintf("dry-run create HelmRelease %s/%s", st.fluxNS, hr.GetName()))
	}
	return nil
}

// withValues is a copy of hr with values as its spec.values: the release an
// apply-mode update writes.
func withValues(hr *unstructured.Unstructured, values map[string]any) *unstructured.Unstructured {
	out := hr.DeepCopy()
	if values != nil {
		_ = unstructured.SetNestedField(out.Object, runtime.DeepCopyJSONValue(values), "spec", "values")
	}
	return out
}

// errPreflightDone stops createCommit, run for validate_agent, where the
// write would record its evidence: every read-only check passed.
var errPreflightDone = errors.New("preflight done")

// createPreflight runs, for validate_agent, the read-only release and Git
// checks a create with private sources runs before its evidence, in mode
// apply (applyCreatePreflight) or commit (createCommit up to its evidence).
func (s *Service) createPreflight(ctx context.Context, st *site, spec Spec, mode string, values map[string]any, manifests Manifests) error {
	if mode != ModeCommit {
		return s.applyCreatePreflight(ctx, st, spec.Name, values)
	}
	spec.DryRun = true
	_, err := s.createCommit(ctx, st, spec, values, &CreateResult{Manifests: manifests}, func() error { return errPreflightDone })
	if errors.Is(err, errPreflightDone) {
		return nil
	}
	return err
}

func (s *Service) createCommit(ctx context.Context, st *site, spec Spec, values map[string]any, res *CreateResult, beforeWrite func() error) (*CreateResult, error) {
	ns, dyn := st.fluxNS, st.flux
	if err := s.requireOwnFile(st.releaseName(spec.Name)); err != nil {
		return nil, err
	}
	org, err := s.organizationPath(ctx, st)
	if err != nil {
		return nil, err
	}
	loc, named, err := s.namespaceLocation(ctx, st, spec.WriteOptions, newAgentWay)
	if err != nil {
		return nil, err
	}
	if org != nil && (org.Public || (named && samePath(loc.Location, org.Content))) {
		// agent-platform-operator keeps the public namespace's chart source
		// live too, and its Kustomization applies none, whichever way the
		// public path was found; so it is for the content path where the
		// caller names it, the only target named there
		// (requireOrganizationPath).
		loc.liveChartSource = true
	}
	source, err := s.getObject(ctx, dyn, s.ociRepositoryGVR(), ns, s.cfg.Compose.ChartName, "ocirepository")
	if err != nil {
		return nil, err
	}
	if loc.liveChartSource && source == nil {
		return nil, conflictf("namespace %s has no agent chart source (OCIRepository %s) yet: agent-platform-operator creates it in each organization namespace, and the organization's Kustomization cannot apply one from git; call again once it exists", ns, s.cfg.Compose.ChartName)
	}
	c, err := s.siteCommit(ctx, st, loc, org, named)
	if err != nil {
		return nil, err
	}
	write := map[string][]byte{c.file("HelmRelease", st.releaseName(spec.Name)): []byte(res.Manifests.HelmRelease)}
	if !loc.liveChartSource {
		if res.OCIRepositoryKept, err = s.writeChartSource(ctx, c, ns, source != nil, []byte(res.Manifests.OCIRepository), write); err != nil {
			return nil, err
		}
	}
	res.Created.OCIRepository = source == nil
	res.Created.HelmRelease = true
	title := fmt.Sprintf("feat(agents): add agent %s in %s", spec.Name, ns)
	body := fmt.Sprintf("Adds the agent `%s` to namespace `%s`: a HelmRelease of the agent chart (`%s`, range `%s`) with model config `%s` and toolset `%s`. Flux applies it after the merge, and the agent's Harness compiles it.",
		spec.Name, ns, s.cfg.Compose.ChartOCIURL, s.cfg.Compose.ChartSemver, spec.ModelConfig, strings.Join(spec.Toolset, ", "))
	if st.sources != nil {
		// The live chart source the release will name must be the chart the
		// values were validated against.
		release, err := manifestObject(res.Manifests.HelmRelease)
		if err != nil {
			return nil, err
		}
		if err := s.requireValidatedRelease(ctx, st, release, !loc.liveChartSource); err != nil {
			return nil, err
		}
		// Plan and dry-run the pull request, and check the head of its open
		// one, before evidence or the shared credential change; nothing is
		// written by this.
		if err := s.requireChartSourceInGit(ctx, st, c, release); err != nil {
			return nil, err
		}
		if err := c.precheck(ctx, st, write, nil, commitBranch("create", ns, spec.Name)); err != nil {
			return nil, err
		}
	}
	if beforeWrite != nil {
		if err := beforeWrite(); err != nil {
			return nil, err
		}
	}
	if res.Commit, err = c.open(ctx, st, write, nil, commitBranch("create", ns, spec.Name), title, body, spec.DryRun); err != nil {
		return nil, err
	}
	// The release is not live yet: Flux applies it once the pull request is
	// merged.
	res.Agent = Agent{Name: spec.Name, Namespace: st.ns(), Target: spec.Target}
	applyHelmRelease(&res.Agent, st.helmRelease(spec.Name, values), releaseOwnership{}, s.cfg.Tags)
	res.Agent.Managed = ManagedGitOps
	s.log.Info("agent create committed", UserAttr(ctx), "namespace", ns, "name", spec.Name, "repository", res.Commit.Repository, "pullRequest", res.Commit.PullRequest, "dryRun", spec.DryRun)
	return res, nil
}

// ---- update --------------------------------------------------------------------

// writableHelmRelease fetches the HelmRelease an update or delete targets and
// applies the ownership rules: a bare Agent object has nothing to write to; a
// suspended release is refused unless force; one Flux may apply from git is
// refused with gitops_owned, naming mode commit (gitOpsRefusal), unless
// allowGitOps (commit mode, which changes it in git). A platform-owned one is
// refused in every mode.
func (s *Service) writableHelmRelease(ctx context.Context, st *site, name string, force, allowGitOps bool) (*unstructured.Unstructured, *unstructured.Unstructured, error) {
	obj, hr, err := s.agentObjects(ctx, st, name)
	if errorsIs(err, ErrNotFound) {
		return nil, nil, notFoundf("agent %s", st.describe(name))
	}
	if err != nil {
		return nil, nil, err
	}
	if PlatformOwnedRelease(hr) || PlatformOwned(obj) {
		// The release is returned with the refusal: a forced delete removes
		// a bare Agent only, never one the platform ships.
		return hr, obj, platformRefusal(st, name)
	}
	if hr == nil {
		return nil, obj, conflictf("Agent %s is a bare Agent with no HelmRelease behind it; agent-manager only writes HelmRelease values (recreate it with create_agent, or delete it with force)", st.describe(name))
	}
	if !allowGitOps {
		if err := s.gitOpsRefusal(ctx, st, hr); err != nil {
			return nil, obj, err
		}
	}
	if !force {
		if suspended, _, _ := unstructured.NestedBool(hr.Object, "spec", "suspend"); suspended {
			return nil, obj, conflictf("HelmRelease %s/%s is suspended: Flux will not act on a change. Resume it first, or pass force", hr.GetNamespace(), hr.GetName())
		}
	}
	return hr, obj, nil
}

// mergeSkillsGitAuth keeps the skills credential in step with the merged
// skills and plugins: the caller's Secret when it names one (empty: back to
// the installation's), otherwise the release's own, otherwise the
// installation's, so an update of an agent written before the credential
// existed carries it from then on. Without a git source the value is dropped.
func mergeSkillsGitAuth(values map[string]any, own *string, cfg ComposeConfig) {
	current, _, _ := unstructured.NestedString(values, SkillsGitAuthValuesKey, "name")
	if own != nil {
		current = *own
	}
	if name := skillsGitAuth(current, skillsFromValues(values), pluginsFromValues(values), cfg); name != "" {
		values[SkillsGitAuthValuesKey] = map[string]any{"name": name}
	} else {
		delete(values, SkillsGitAuthValuesKey)
	}
}

// agentOfRelease is the agent a write answers with: its Agent object read
// now, and hr, the release the write checked or wrote, rather than the one
// read again. Its generation, values, uid and etag then all describe that
// one release, not one another writer left, or recreated, since.
func (s *Service) agentOfRelease(ctx context.Context, st *site, name string, hr *unstructured.Unstructured, resendPendingSessionSync bool) (*Agent, error) {
	obj, err := s.getAgentObject(ctx, st.agent, st.ns(), name)
	if err != nil {
		return nil, err
	}
	return s.agentOf(ctx, st, name, obj, hr, "", resendPendingSessionSync)
}

// releaseETag is hr's etag (k8s.ETag), or "" for a release composed for a
// preview or a commit, which has no uid yet: its etag would match no
// release the API server holds.
func releaseETag(hr *unstructured.Unstructured) string {
	if hr == nil || hr.GetUID() == "" {
		return ""
	}
	return toolkitk8s.ETag(hr)
}

// bareAgentETag is the etag of an Agent object without a release, as
// get_agent and list_agents answer it and delete_agent checks it: its uid and
// generation, which track the spec, and the values get_agent serves from its
// annotations, which do not raise its generation: display name, tags, icon,
// default workspace and default toolchains. An Agent with none of them has
// k8s.ETag's etag of its uid and generation alone; one without a uid
// (composed, not read) has none.
func bareAgentETag(obj *unstructured.Unstructured) string {
	if obj == nil || obj.GetUID() == "" {
		return ""
	}
	annotations := obj.GetAnnotations()
	values := []string{
		toolkitk8s.DisplayName(obj),
		strings.Join(toolkitk8s.Tags(obj), ","),
		annotations[IconURLAnnotation],
		annotations[DefaultWorkspaceAnnotation],
		strings.Join(splitList(annotations[DefaultToolchainsAnnotation]), ","),
	}
	if strings.Join(values, "") == "" {
		return toolkitk8s.ETag(obj)
	}
	return toolkitk8s.ETag(obj, values...)
}

// checkAgentETag refuses a write whose etag is not current, the etag of the
// object the write acts on (releaseETag, or bareAgentETag for an Agent
// without a release), as a conflict. An empty etag is no check.
func checkAgentETag(current, ns, name, etag string) error {
	if etag == "" || etag == current {
		return nil
	}
	return conflictf("agent %s/%s changed since it was read (etag %s is stale): read it again with get_agent and apply the change to what it holds now", ns, name, etag)
}

// checkReleaseRead refuses an Update whose caller read the agent's release
// before its last change: an etag other than the live release's (k8s.ETag,
// from its uid and generation, so a status write leaves it), or, without an
// etag, an expectedGeneration other than its generation. The refusal is a
// conflict of the domain, not the API server's, so the retry of Update ends
// at once.
func (s *Service) checkReleaseRead(upd Update, hr *unstructured.Unstructured) error {
	if upd.ETag != "" {
		if err := toolkitk8s.CheckETag(s.helmReleaseGVR().GroupResource(), hr.GetName(), hr, upd.ETag); err != nil {
			return conflictf("agent %s/%s changed since it was read (etag %s is stale): read it again with get_agent and apply the change to what it holds now", hr.GetNamespace(), upd.Name, upd.ETag)
		}
		return nil
	}
	if upd.ExpectedGeneration != nil && *upd.ExpectedGeneration != hr.GetGeneration() {
		return conflictf("agent %s/%s changed since it was read (generation %d now, expectedGeneration %d): read it again with get_agent and apply the change to what it holds now", hr.GetNamespace(), upd.Name, hr.GetGeneration(), *upd.ExpectedGeneration)
	}
	return nil
}

// mergedValues applies an Update to current, the release's current values,
// and returns (after, before): the live release's in mode apply and in
// ValidateUpdate, its file's in git in a write in mode commit
// (releaseInGit). The other reads of the live release
// hr (its generation, its spec.valuesFrom, the chart version it runs) stay
// the live release's. Skills or plugins given replace their list and are
// pinned; refreshSkills re-pins every git skill and git plugin to the head of
// its ref (the default branch unless the request names one).
func (s *Service) mergedValues(ctx context.Context, st *site, upd Update, hr *unstructured.Unstructured, current map[string]any) (map[string]any, map[string]any, error) {
	if err := s.checkReleaseRead(upd, hr); err != nil {
		return nil, nil, err
	}
	if upd.SystemMessage != nil {
		if err := ValidateSystemMessage(*upd.SystemMessage); err != nil {
			return nil, nil, err
		}
	}
	if current == nil {
		current = map[string]any{}
	}
	before := runtime.DeepCopyJSON(current)
	after := runtime.DeepCopyJSON(current)
	agentBlock, _ := after["agent"].(map[string]any)
	if agentBlock == nil {
		agentBlock = map[string]any{}
	}
	if _, ok := agentBlock["name"]; !ok {
		agentBlock["name"] = upd.Name
	}
	setOrDelete(agentBlock, "displayName", upd.DisplayName)
	if upd.Tags != nil {
		setOrDeleteList(agentBlock, "tags", tags.Normalize(*upd.Tags))
	}
	setOrDelete(agentBlock, "description", upd.Description)
	setOrDelete(agentBlock, "systemMessage", upd.SystemMessage)
	setOrDelete(agentBlock, "iconUrl", upd.IconURL)
	if upd.Egress != nil {
		setOrDeleteList(agentBlock, "egress", *upd.Egress)
	}
	if upd.EgressPolicyRefs != nil {
		setOrDeleteList(agentBlock, "egressPolicyRefs", *upd.EgressPolicyRefs)
	}
	after["agent"] = agentBlock

	if upd.Harness != nil {
		agentBlock["harness"] = orDefault(strings.TrimSpace(*upd.Harness), orDefault(st.compose.HarnessName, DefaultHarnessName))
	}

	var firstErr error
	if upd.EgressPolicyRefs != nil {
		if err := s.requireEgressPolicies(ctx, st, *upd.EgressPolicyRefs); err != nil {
			firstErr = err
		}
	}
	if upd.Connectors != nil {
		if err := s.requireConnectors(ctx, st, upd.Name, *upd.Connectors); err != nil {
			firstErr = err
		}
		if err := refuseConnectorsUnderValuesFrom(hr); err != nil {
			firstErr = err
		}
		setConnectors(after, *upd.Connectors)
		if err := refuseConnectorsUnderToolsOverride(after); err != nil {
			firstErr = err
		}
	}
	if upd.ModelConfig != nil {
		if err := s.requireModelConfig(ctx, st, *upd.ModelConfig); err != nil {
			firstErr = err
		}
		after["modelConfig"] = map[string]any{"name": *upd.ModelConfig}
	}
	refreshedSkills, refreshedPlugins, err := s.refreshSharedOverrides(ctx, st, after, upd)
	if err != nil {
		return after, before, err
	}
	repinSkills := upd.Skills != nil || (upd.RefreshSkills && !refreshedSkills)
	repinPlugins := upd.Plugins != nil || (upd.RefreshSkills && !refreshedPlugins)
	var skillList Skills
	var pluginList Plugins
	if repinSkills {
		skillList = skillsFromValues(after)
		if upd.Skills != nil {
			skillList = *upd.Skills
			if err := ValidateSkills(skillList); err != nil {
				return after, before, err
			}
			if err := requireReadableSkills(ctx, s.readPinner(st), skillList); err != nil {
				return after, before, err
			}
		}
	}
	if repinPlugins {
		pluginList = pluginsFromValues(after)
		if upd.Plugins != nil {
			pluginList = *upd.Plugins
			if err := ValidatePlugins(pluginList); err != nil {
				return after, before, err
			}
			if err := requireReadablePlugins(ctx, s.readPinner(st), pluginList); err != nil {
				return after, before, err
			}
		}
	}
	if repinSkills || repinPlugins {
		pinnedSkills, pinnedPlugins, err := pinSources(ctx, s.pinner, skillList, pluginList, upd.RefreshSkills)
		if err != nil {
			return after, before, err
		}
		// An explicit list replaces the override of its kind whether or not
		// shared mode is on: the override is what the chart renders, and a
		// migration in mode commit leaves the sources there alone.
		sharedOn := st.compose.SharedSkillsHere && st.compose.SharedSkillsSecretName != ""
		if repinSkills {
			if extra, ok := after["extraAgentSpec"].(map[string]any); ok && (sharedOn || upd.Skills != nil) {
				delete(extra, skillsValuesKey)
			}
			if sk := skillsValues(pinnedSkills); sk != nil {
				after[skillsValuesKey] = sk
			} else {
				delete(after, skillsValuesKey)
			}
		}
		if repinPlugins {
			if extra, ok := after["extraAgentSpec"].(map[string]any); ok && (sharedOn || upd.Plugins != nil) {
				delete(extra, "plugins")
			}
			if pl := pluginsValues(pinnedPlugins); pl != nil {
				after["plugins"] = pl
			} else {
				delete(after, "plugins")
			}
		}
	}
	mergeSkillsGitAuth(after, upd.GitAuthSecretName, st.compose)
	if st.compose.SharedSkillsHere && st.compose.SharedSkillsSecretName != "" {
		if refs, _, _ := unstructured.NestedSlice(hr.Object, "spec", "valuesFrom"); len(refs) > 0 {
			return after, before, invalidf("shared skill sources cannot be checked under valuesFrom; put the effective sources in the agent values")
		}
		var copied []string
		if upd.OnlySharedReferences && upd.Mode == ModeCommit {
			extra, _ := after["extraAgentSpec"].(map[string]any)
			for _, kind := range []string{skillsValuesKey, pluginsValuesKey} {
				if _, overridden := extra[kind].([]any); !overridden {
					copied = append(copied, kind)
				}
			}
		}
		if err := s.prepareSharedSources(ctx, st, after, "update", upd.Name, hr); err != nil {
			return after, before, err
		}
		moveCopiedCuratedSources(after, copied)
		if upd.KeepCredentials {
			if err := refuseDroppedCredentials(st, upd.Name, before, after); err != nil {
				return after, before, err
			}
		}
	}
	if upd.Tools != nil || upd.ToolApproval != nil {
		// Tools replaces the whole list; an empty list is refused (preset:none
		// is the way to say "no tools"), so a tool list can never be cleared
		// back to implicit full access.
		list, def := toolListFromValues(before)
		if upd.expectTools != nil && (!slices.Equal(list, *upd.expectTools) || def != upd.expectToolApproval) {
			// set_agent_approval read the list before its checks; another
			// save changed it since.
			return after, before, conflictf("agent %s's tool list changed while set_agent_approval checked it; read it again and repeat the call", st.describe(upd.Name))
		}
		if upd.Tools != nil {
			list = *upd.Tools
			if err := ValidateToolList(list, false); err != nil {
				return after, before, err
			}
		}
		if upd.ToolApproval != nil {
			def = *upd.ToolApproval
			if err := ValidateToolApproval(def); err != nil {
				return after, before, err
			}
		}
		olderChart := s.requireReleaseToolApproval(ctx, st, hr, before)
		if err := setToolListValues(after, list, def, olderChart, s.sendsApproval()); err != nil {
			return after, before, err
		}
	}
	if upd.Labels != nil {
		currentLabels, _ := before["labels"].(map[string]any)
		if err := refusePlatformLabels(*upd.Labels, currentLabels); err != nil {
			return after, before, err
		}
		if len(*upd.Labels) > 0 {
			after["labels"] = toAnyMap(*upd.Labels)
		} else {
			delete(after, "labels")
		}
	}
	if upd.Annotations != nil {
		if len(*upd.Annotations) > 0 {
			after["annotations"] = toAnyMap(*upd.Annotations)
		} else {
			delete(after, "annotations")
		}
		if err := keepCreator(before, after, *upd.Annotations); err != nil {
			return after, before, err
		}
	}
	if err := mergeDefaultWorkspace(before, after, upd, st.ns()); err != nil {
		return after, before, err
	}
	if err := mergeDefaultToolchains(before, after, upd); err != nil {
		return after, before, err
	}
	return after, before, firstErr
}

// setOrDeleteList is setOrDelete for a list: an empty one removes the key.
func setOrDeleteList(m map[string]any, key string, list []string) {
	if len(list) == 0 {
		delete(m, key)
		return
	}
	m[key] = toAnySlice(list)
}

func setOrDelete(m map[string]any, key string, v *string) {
	if v == nil {
		return
	}
	if strings.TrimSpace(*v) == "" {
		delete(m, key)
		return
	}
	m[key] = *v
}

// Update merges the change into the HelmRelease values, validates the result
// (checkValues) and writes it. The rendered objects are only dry-run:
// helm-controller renders the change.
//
// The write is a read-modify-write, retried when the API server answers
// Conflict: helm-controller writes the release's status while it reconciles
// the previous change, so an update that follows another closely reads a
// resourceVersion that is stale by the time it writes — nothing the caller
// asked for is in conflict. Every attempt reads the release again and merges
// into its latest values; a Conflict that outlasts the attempts is reported.
// The refusals of writableHelmRelease are conflicts of the domain, not of the
// API server, and end the attempts at once.
func (s *Service) Update(ctx context.Context, upd Update) (*UpdateResult, error) {
	if err := ValidateName(upd.Name); err != nil {
		return nil, err
	}
	if err := rejectRemoved(upd.removed()...); err != nil {
		return nil, err
	}
	if err := upd.normalizeTools(); err != nil {
		return nil, err
	}
	if upd.tool == "" {
		upd.tool = "update_agent"
	}
	var err error
	if upd.Mode, err = s.checkMode(upd.WriteOptions); err != nil {
		return nil, err
	}
	st, err := s.site(ctx, upd.Location)
	if err != nil {
		return nil, err
	}
	var res *UpdateResult
	if err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		var err error
		res, err = s.update(ctx, st, upd)
		return err
	}); err != nil {
		return nil, err
	}
	return res, nil
}

// update is one attempt of Update: read the release, merge, validate, write.
func (s *Service) update(ctx context.Context, st *site, upd Update) (*UpdateResult, error) {
	ns := st.ns()
	if upd.FileRevision != "" && (upd.Mode != ModeCommit || !upd.DryRun || !isCommitSHA(upd.FileRevision)) {
		return nil, invalidf("fileRevision takes a full commit SHA, in a dry run of mode commit only")
	}
	hr, _, err := s.writableHelmRelease(ctx, st, upd.Name, upd.Force, upd.Mode == ModeCommit)
	if err != nil {
		return nil, err
	}
	// A stale etag is refused before git is read, so it is the answer even
	// when the release's file is out of reach. expectedGeneration keeps its
	// place in mergedValues.
	if upd.ETag != "" {
		if err := s.checkReleaseRead(upd, hr); err != nil {
			return nil, err
		}
	}
	// Mode apply changes the live release's values. Mode commit changes the
	// values of its file in git, the source: a change merged that Flux has
	// not applied yet is in git only, and stays.
	current, _, _ := unstructured.NestedMap(hr.Object, "spec", "values")
	var c *agentCommit
	var file string
	if upd.Mode == ModeCommit {
		read := releaseRead{at: upd.FileRevision, onBase: upd.NewPullRequest}
		if c, file, current, err = s.releaseInGit(ctx, st, hr, upd.Name, upd.WriteOptions, read); err != nil {
			return nil, err
		}
		// The checks before a write (precheck) refuse an open pull request
		// too, before they read its head. A preview is not refused: it names
		// the open pull request (CommitResult.OpenPullRequest).
		c.newPullRequest = upd.NewPullRequest && !upd.DryRun
		if st.compose.SharedSkillsHere && st.compose.SharedSkillsSecretName != "" && c.release != nil {
			// The live release's valuesFrom is checked below; the file in
			// git, which the write rewrites, may carry one Flux has not
			// applied yet.
			if refs, _, _ := unstructured.NestedSlice(c.release.Object, "spec", "valuesFrom"); len(refs) > 0 {
				return nil, invalidf("shared skill sources cannot be checked under valuesFrom (%s in git sets it); put the effective sources in the agent values", file)
			}
		}
	}
	after, before, err := s.mergedValues(ctx, st, upd, hr, current)
	if err != nil {
		return nil, err
	}
	if !upd.approval && (upd.Tools != nil || upd.ToolApproval != nil) {
		beforeList, _ := toolListFromValues(before)
		afterList, afterToolApproval := toolListFromValues(after)
		if err := s.refuseAllowOverAsk(ctx, upd.tool, beforeList, afterList, afterToolApproval, upd.ToolApproval != nil); err != nil {
			return nil, err
		}
	}
	guardErrs, err := s.guardUpdate(ctx, st, upd, before, after)
	if err != nil {
		return nil, err
	}
	if len(guardErrs) > 0 {
		return nil, firstRefusal(guardErrs)
	}
	if err := s.requireValidValues(ctx, st, upd.Name, after); err != nil {
		return nil, err
	}
	if upd.OnlySharedReferences {
		// The chart defaults agent.name to the release name: a save of the
		// references alone keeps it omitted where it was, once the values
		// with it were validated.
		keepOmittedAgentName(before, after)
	}
	changed := changedPaths("", before, after)
	if changed == nil {
		changed = []string{}
	}
	res := &UpdateResult{Before: before, After: after, Changed: changed, RequestedBy: RequestedBy(ctx), WriteOutcome: WriteOutcome{Mode: upd.Mode, DryRun: upd.DryRun}}
	// nothingToWrite: with onlySharedReferences, the values the save starts
	// from already hold every shared reference, so the write writes nothing
	// and drops no grant: the preview reports none, and keepGrants refuses
	// nothing.
	nothingToWrite := upd.OnlySharedReferences && !addsSharedReference(st, before, after)
	res.Manifests = st.manifests(upd.Name, after)
	if c != nil && c.release != nil {
		// Mode apply changes the live release's spec.values alone: keep the
		// file's other spec fields, labels and annotations in git too. The
		// checks below run on the manifest the commit writes.
		res.Manifests.HelmRelease = ToYAML(keepReleaseFile(st.helmRelease(upd.Name, after), c.release))
	}
	if upd.OnlySharedReferences && !nothingToWrite {
		if other := beyondSharedReferences(changed); len(other) > 0 {
			return nil, invalidf("this save of agent %s would change %s besides the shared skills references (a check of the current configuration rewrites them); nothing was written. Save the agent with update_agent first, then migrate it", st.describe(upd.Name), strings.Join(other, ", "))
		}
	}
	// The evidence (and a pending refusal) and the shared credential are the
	// last steps before the write: in mode commit, after the pull request's
	// planning, its dry-run of the release and the checks on the head of its
	// open one passed (precheck); in mode apply, after the API server
	// accepted the release's dry run. A dry run runs the same checks first.
	// A save that writes nothing (nothingToWrite) records nothing and
	// republishes no credential.
	if st.sources != nil && !nothingToWrite {
		// The release installs the chart its chartRef names: in mode apply
		// the live release's, which the update keeps, in mode commit the one
		// of the manifest committed. It must be the one the values were
		// validated against, rendered as the chart renders it.
		written := withValues(hr, after)
		if upd.Mode == ModeCommit {
			if written, err = manifestObject(res.Manifests.HelmRelease); err != nil {
				return nil, err
			}
		}
		if err := s.requireValidatedRelease(ctx, st, written, false); err != nil {
			return nil, err
		}
		if upd.Mode == ModeCommit {
			if err := s.requireChartSourceInGit(ctx, st, c, written); err != nil {
				return nil, err
			}
			if err := c.precheck(ctx, st, map[string][]byte{file: []byte(res.Manifests.HelmRelease)}, nil, commitBranch("update", ns, upd.Name)); err != nil {
				return nil, err
			}
		} else {
			if len(changed) > 0 {
				if err := s.dryRunReleaseUpdate(ctx, st, hr, after); err != nil {
					return nil, err
				}
			}
		}
	}
	if !nothingToWrite {
		if res.SourceEvidence, err = s.recordSourceEvidence(ctx, st, upd.Mode, after, upd.DryRun); err != nil {
			return nil, err
		}
		if err := s.requireSharedCredential(ctx, st, after, upd.DryRun); err != nil {
			return nil, err
		}
	}
	if (upd.DryRun || upd.KeepGrants) && !nothingToWrite {
		grants, dropped, err := s.previewGrants(ctx, grantSaveForUpdate(st, upd, hr, after, upd.Mode == ModeCommit), nil)
		if err != nil {
			return nil, err
		}
		if upd.KeepGrants && len(dropped) > 0 && !migrationCommit(upd) {
			return nil, keptGrantsRefusal(st, upd.Name, upd.Mode == ModeCommit, dropped)
		}
		if upd.DryRun {
			res.Grants, res.Dropped = grants, dropped
		}
	}
	if nothingToWrite && !upd.DryRun {
		// The values the write starts from (the file in git in mode commit)
		// already hold every shared reference: whatever else the save would
		// normalize, or reformat in the file, is not written.
		if upd.Mode != ModeCommit {
			if err := s.resettleUnwrittenSave(ctx, st, upd, hr, after, res); err != nil {
				return nil, err
			}
		}
		agent, err := s.agentOfRelease(ctx, st, upd.Name, hr, true)
		if err != nil {
			return nil, err
		}
		res.Changed, res.Agent = []string{}, *agent
		return res, nil
	}
	if upd.Mode == ModeCommit {
		return s.updateCommit(ctx, st, upd, hr, c, file, res)
	}
	if upd.DryRun {
		// The preview is of the release this attempt checked.
		agent, err := s.agentOfRelease(ctx, st, upd.Name, hr, !upd.DryRun)
		if err != nil {
			return nil, err
		}
		res.Agent = *agent
		return res, nil
	}
	if len(changed) == 0 {
		if s.cfg.Grants != nil {
			if err := s.requireHelmReleaseUpdate(ctx, st, hr); err != nil {
				return nil, err
			}
		}
		if err := s.settleSave(ctx, st, upd, hr, after, res, false); err != nil {
			return nil, err
		}
		agent, err := s.agentOfRelease(ctx, st, upd.Name, hr, !upd.DryRun)
		if err != nil {
			return nil, err
		}
		res.Agent = *agent
		return res, nil
	}
	if upd.OnlySharedReferences && upd.KeepGrants {
		if err := s.recordMigration(ctx, st, upd, hr, after); err != nil {
			return nil, err
		}
	}
	if err := unstructured.SetNestedMap(hr.Object, after, "spec", "values"); err != nil {
		return nil, fmt.Errorf("set values: %w", err)
	}
	updated, err := st.flux.Resource(s.helmReleaseGVR()).Namespace(hr.GetNamespace()).Update(ctx, hr, metav1.UpdateOptions{FieldManager: FieldManager})
	if err != nil {
		if apierrors.IsConflict(err) {
			s.log.Debug("HelmRelease moved between read and write", UserAttr(ctx), "namespace", hr.GetNamespace(), "name", hr.GetName(), "resourceVersion", hr.GetResourceVersion())
		}
		return nil, wrapKube(err, fmt.Sprintf("update HelmRelease %s/%s", hr.GetNamespace(), hr.GetName()))
	}
	s.log.Info("agent updated", UserAttr(ctx), "namespace", ns, "name", upd.Name, "changed", changed, "refreshSkills", upd.RefreshSkills)
	s.logAccessChanges(ctx, upd.tool, ns+"/"+upd.Name, before, after)
	if err := s.settleSave(ctx, st, upd, updated, after, res, false); err != nil {
		return nil, err
	}
	// The answer is the release this save wrote, not one a later writer left
	// since: a next write with its etag is checked against exactly what this
	// answer reports as written.
	agent, err := s.agentOfRelease(ctx, st, upd.Name, updated, !upd.DryRun)
	if err != nil {
		agent = &Agent{Name: upd.Name, Namespace: ns, Target: st.loc.Target, Managed: ManagedHelmRelease}
		applyHelmRelease(agent, updated, s.ownership(ctx, st, updated), s.cfg.Tags)
		s.effectiveDefaultToolchains(agent)
	}
	res.Agent = *agent
	return res, nil
}

// resettleUnwrittenSave settles the grants of a live save that writes
// nothing (onlySharedReferences on values already migrated) when the agent
// has grants recorded at a generation below the release's: an earlier save
// wrote the release and was interrupted before its settlement, so the grants
// it was checked to keep would stay unusable on every rerun. They are settled
// as a save without changes settles them (the saver must be able to update
// the release and keep each grant, with no keepGrants exception), and only
// when the settlement drops none: otherwise they are left as they are.
func (s *Service) resettleUnwrittenSave(ctx context.Context, st *site, upd Update, hr *unstructured.Unstructured, after map[string]any, res *UpdateResult) error {
	if s.cfg.Grants == nil {
		return nil
	}
	save := grantSaveForUpdate(st, upd, hr, after, false)
	rec, err := s.cfg.Grants.Get(ctx, save.agent)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(rec.Grants, func(g approvalgrants.Grant) bool { return g.Generation < save.generation }) {
		return nil
	}
	// Only a migration recorded before its write (recordMigration), whose
	// write is the release's one generation since, and only grants of the
	// generation it started from: a grant made stale by any other change of
	// the release stays stale.
	if rec.MigrationFrom == 0 || rec.MigrationFrom+1 != save.generation ||
		slices.ContainsFunc(rec.Grants, func(g approvalgrants.Grant) bool { return g.Generation < rec.MigrationFrom }) {
		return nil
	}
	// And only where that generation holds exactly the values the migration
	// wrote: another writer's change that landed at it instead (the
	// migration's write never did) leaves the grants stale.
	live, _, _ := unstructured.NestedMap(hr.Object, "spec", "values")
	if written, err := sourceevidence.ConfigDigest(live); err != nil || rec.MigrationValues == "" || written != rec.MigrationValues {
		return nil
	}
	if _, _, dropped, err := s.nextGrants(ctx, save, rec.Grants); err != nil {
		return err
	} else if len(dropped) > 0 {
		reasons := make([]string, 0, len(dropped))
		for _, d := range dropped {
			reasons = append(reasons, d.Entry+" on "+d.Server+": "+d.Reason)
		}
		s.log.WarnContext(ctx, "approval grants of an earlier generation left unsettled: the saver cannot keep them", append(s.approvalLogAttrs(ctx, upd.tool, save.agent.Key()), "generation", save.generation, "dropped", reasons)...)
		return nil
	}
	if err := s.requireHelmReleaseUpdate(ctx, st, hr); err != nil {
		return err
	}
	settle := upd
	settle.KeepGrants = false
	return s.settleSave(ctx, st, settle, hr, after, res, false)
}

// migrationCommit reports whether upd is a shared-skills migration's save to
// git (mode commit, onlySharedReferences and keepGrants). It changes no tool
// setting and nothing live, so it leaves the agent's grants as they are while
// its pull request is in review: they hold for the live release's generation
// only, and once Flux applies the merge the release's new generation makes
// them stale, dropped as any change of the release past agent-manager is.
// A person grants them again for the applied generation (set_agent_approval).
func migrationCommit(upd Update) bool {
	return upd.Mode == ModeCommit && upd.OnlySharedReferences && upd.KeepGrants
}

// recordMigration records, before a migration's live write of hr, the
// generation the write starts from and the digest of the values it writes,
// after (approvalgrants.Record.MigrationFrom, MigrationValues), where the
// agent has grants: the settlement after the write clears them, and a rerun
// after an interrupted settlement recovers the grants from them alone.
func (s *Service) recordMigration(ctx context.Context, st *site, upd Update, hr *unstructured.Unstructured, after map[string]any) error {
	if s.cfg.Grants == nil {
		return nil
	}
	written, err := sourceevidence.ConfigDigest(after)
	if err != nil {
		return err
	}
	agent := approvalgrants.Agent{UID: string(hr.GetUID()), Namespace: st.ns(), Name: upd.Name}
	for attempt := 0; ; attempt++ {
		rec, err := s.cfg.Grants.Get(ctx, agent)
		if err != nil {
			return err
		}
		if len(rec.Grants) == 0 {
			return nil
		}
		rec.MigrationFrom, rec.MigrationValues = hr.GetGeneration(), written
		err = s.cfg.Grants.Replace(ctx, rec)
		if errors.Is(err, approvalgrants.ErrConflict) && attempt < 3 {
			continue
		}
		return err
	}
}

// keptGrantsRefusal refuses a save with Update.KeepGrants that would drop
// approval grants of the agent, naming them.
func keptGrantsRefusal(st *site, name string, commit bool, dropped []DroppedGrant) error {
	names := make([]string, 0, len(dropped))
	for _, d := range dropped {
		names = append(names, fmt.Sprintf("%s on %s (%s)", d.Entry, d.Server, d.Reason))
	}
	if commit {
		return invalidf("this save would drop approval grants of agent %s: %s; nothing was written. A save to git drops every grant of the agent, whoever saves it: save it without keepGrants, then grant them again (set_agent_approval) once Flux applied the merge", st.describe(name), strings.Join(names, "; "))
	}
	return invalidf("this save would drop approval grants of agent %s: %s; nothing was written. A connector admin of their connectors can save the agent, or grant them again afterwards", st.describe(name), strings.Join(names, "; "))
}

// dryRunReleaseUpdate asks the API server, as the caller, whether it takes
// hr with values: the release's own admission answer, before anything the
// write depends on is written.
func (s *Service) dryRunReleaseUpdate(ctx context.Context, st *site, hr *unstructured.Unstructured, values map[string]any) error {
	proposed := hr.DeepCopy()
	if err := unstructured.SetNestedMap(proposed.Object, values, "spec", "values"); err != nil {
		return fmt.Errorf("set values: %w", err)
	}
	if _, err := st.flux.Resource(s.helmReleaseGVR()).Namespace(proposed.GetNamespace()).Update(ctx, proposed, metav1.UpdateOptions{FieldManager: FieldManager, DryRun: []string{metav1.DryRunAll}}); err != nil {
		return wrapKube(err, fmt.Sprintf("dry-run update HelmRelease %s/%s", proposed.GetNamespace(), proposed.GetName()))
	}
	return nil
}

// updateCommit is Update in commit mode: the release's file p in
// agent-manager's directory of c's target (releaseInGit), rewritten with the
// merged values, in one pull request as the caller. Nothing is written live.
func (s *Service) updateCommit(ctx context.Context, st *site, upd Update, hr *unstructured.Unstructured, c *agentCommit, p string, res *UpdateResult) (*UpdateResult, error) {
	ns := st.ns()
	title := fmt.Sprintf("chore(agents): update agent %s in %s", upd.Name, ns)
	body := fmt.Sprintf("Updates the agent `%s` in namespace `%s`: %s.", upd.Name, ns, strings.Join(res.Changed, ", "))
	c.newPullRequest = upd.NewPullRequest
	var err error
	if res.Commit, err = c.open(ctx, st, map[string][]byte{p: []byte(res.Manifests.HelmRelease)}, nil, commitBranch("update", ns, upd.Name), title, body, upd.DryRun); err != nil {
		return nil, err
	}
	if !upd.DryRun {
		s.logAccessChanges(ctx, upd.tool, ns+"/"+upd.Name, res.Before, res.After)
		if !migrationCommit(upd) {
			if err := s.settleSave(ctx, st, upd, hr, res.After, res, true); err != nil {
				return nil, err
			}
		}
	}
	// Nothing is written live: the answer is the release this save checked,
	// not one another writer left since.
	agent, err := s.agentOfRelease(ctx, st, upd.Name, hr, !upd.DryRun)
	if err != nil {
		return nil, err
	}
	res.Agent = *agent
	s.log.Info("agent update committed", UserAttr(ctx), "namespace", ns, "name", upd.Name, "changed", res.Changed, "repository", res.Commit.Repository, "pullRequest", res.Commit.PullRequest, "dryRun", upd.DryRun)
	return res, nil
}

// changedPaths lists the dotted value paths whose leaves differ.
func changedPaths(prefix string, before, after map[string]any) []string {
	keys := map[string]bool{}
	for k := range before {
		keys[k] = true
	}
	for k := range after {
		keys[k] = true
	}
	var out []string
	for k := range keys {
		path := k
		if prefix != "" {
			path = prefix + "." + k
		}
		b, bOK := before[k]
		a, aOK := after[k]
		bm, bIsMap := b.(map[string]any)
		am, aIsMap := a.(map[string]any)
		switch {
		case bIsMap && aIsMap:
			out = append(out, changedPaths(path, bm, am)...)
		case aIsMap && !bOK:
			// A whole block appeared: report its leaves.
			out = append(out, changedPaths(path, map[string]any{}, am)...)
		case bIsMap && !aOK:
			out = append(out, changedPaths(path, bm, map[string]any{})...)
		case bOK != aOK || fmt.Sprint(b) != fmt.Sprint(a):
			out = append(out, path)
		}
	}
	sort.Strings(out)
	return out
}

// ---- delete --------------------------------------------------------------------

// Delete removes the agent's HelmRelease (helm-controller uninstalls the
// rendered Agent and RemoteMCPServer) and the shared OCIRepository when no
// other release references it. A bare Agent object is only deleted with
// force. A dry run reports what would go and deletes nothing; in commit
// mode the files are removed with a pull request instead.
// A nonempty etag that is not the etag of what it deletes (releaseETag, or
// bareAgentETag for a bare Agent) refuses the delete as a conflict, and the
// live delete of a release then also requires the release's uid and
// resourceVersion of that read.
func (s *Service) Delete(ctx context.Context, loc Location, name string, force bool, etag string, w WriteOptions) (*DeleteResult, error) {
	if err := ValidateName(name); err != nil {
		return nil, err
	}
	mode, err := s.checkMode(w)
	if err != nil {
		return nil, err
	}
	st, err := s.site(ctx, loc)
	if err != nil {
		return nil, err
	}
	ns := st.ns()
	res := &DeleteResult{Name: name, Namespace: ns, Target: st.loc.Target, RequestedBy: RequestedBy(ctx), WriteOutcome: WriteOutcome{Mode: mode, DryRun: w.DryRun}}
	hr, obj, err := s.writableHelmRelease(ctx, st, name, force, mode == ModeCommit)
	if err != nil {
		if mode == ModeApply && hr == nil && obj != nil && force && errorsIs(err, ErrConflict) && !PlatformOwned(obj) {
			if err := checkAgentETag(bareAgentETag(obj), ns, name, etag); err != nil {
				return nil, err
			}
			// A bare Agent, forced: delete the object itself (also the
			// leftover of a deleted release). One the platform ships —
			// labelled on the Agent too — never goes this way.
			if err := s.deleteRendered(ctx, st.agent, ns, name, res, false, w.DryRun); err != nil {
				return nil, err
			}
			s.log.Info("bare agent deleted", UserAttr(ctx), "namespace", ns, "name", name, "dryRun", w.DryRun)
			return res, nil
		}
		return nil, err
	}
	if err := checkAgentETag(releaseETag(hr), ns, name, etag); err != nil {
		return nil, err
	}
	if mode == ModeCommit {
		return s.deleteCommit(ctx, st, hr, w, res)
	}
	uid := hr.GetUID()
	precondition := &metav1.Preconditions{UID: &uid}
	if etag != "" {
		version := hr.GetResourceVersion()
		precondition.ResourceVersion = &version
	}
	if err := s.deleteLive(ctx, st, hr, obj, name, liveDelete{tool: "delete_agent", force: force, dryRun: w.DryRun, precondition: precondition}, res); err != nil {
		return nil, err
	}
	return res, nil
}

// liveDelete is how deleteLive deletes: tool names the call in the
// approval log; force removes the rendered objects of a suspended release;
// dryRun deletes nothing; precondition deletes hr only while it is the
// object that was read (move_agent), nil whatever it is now.
type liveDelete struct {
	tool          string
	force, dryRun bool
	precondition  *metav1.Preconditions
}

// deleteLive is Delete in mode apply, once writableHelmRelease admitted hr,
// the release of the agent name at st (obj its Agent, nil when absent): it
// deletes hr as the caller, then drops the agent's approval grants, removes
// the rendered objects of a suspended release with force, and the shared
// chart source when nothing else uses it. A failed delete of hr changes
// nothing.
func (s *Service) deleteLive(ctx context.Context, st *site, hr, obj *unstructured.Unstructured, name string, how liveDelete, res *DeleteResult) error {
	ns, dyn := st.ns(), st.flux
	force, dryRun := how.force, how.dryRun
	suspended, _, _ := unstructured.NestedBool(hr.Object, "spec", "suspend")
	if !dryRun {
		if err := dyn.Resource(s.helmReleaseGVR()).Namespace(hr.GetNamespace()).Delete(ctx, hr.GetName(), metav1.DeleteOptions{Preconditions: how.precondition}); err != nil && !apierrors.IsNotFound(err) {
			return wrapKube(err, fmt.Sprintf("delete HelmRelease %s/%s", hr.GetNamespace(), hr.GetName()))
		}
	}
	res.HelmReleaseDeleted = true
	if !dryRun {
		res.SessionSync, res.Dropped = s.deleteGrants(ctx, how.tool, approvalgrants.Agent{UID: string(hr.GetUID()), Namespace: ns, Name: name})
	}
	if suspended && force && obj != nil {
		// Flux drops the finalizer of a suspended release without uninstalling:
		// the rendered objects would stay behind, so remove them directly.
		if err := s.deleteRendered(ctx, st.agent, ns, name, res, true, dryRun); err != nil {
			return err
		}
	}

	// Best-effort cleanup of the shared chart source: every uncertainty keeps
	// it (an orphan is inert; a wrongly deleted one breaks every other agent).
	source, kept := s.sourceToRemove(ctx, dyn, hr)
	if source == "" {
		res.OCIRepositoryKept = kept
		return nil
	}
	if dryRun {
		res.OCIRepositoryDeleted = true
		return nil
	}
	sourceNs := orDefault(chartRefOf(hr).Namespace, hr.GetNamespace())
	if err := dyn.Resource(s.ociRepositoryGVR()).Namespace(sourceNs).Delete(ctx, source, metav1.DeleteOptions{}); err != nil {
		if apierrors.IsNotFound(err) {
			res.OCIRepositoryKept = "no OCIRepository to delete"
		} else {
			res.OCIRepositoryKept = "delete refused: " + err.Error()
		}
		return nil
	}
	res.OCIRepositoryDeleted = true
	s.log.Info("agent deleted", UserAttr(ctx), "namespace", ns, "name", name, "ociRepositoryDeleted", true)
	return nil
}

// sourceToRemove is the shared chart source a delete of hr takes with it —
// the OCIRepository it renders from when no other release of its namespace
// references it and agent-platform-operator does not keep it — or, empty,
// why it stays.
func (s *Service) sourceToRemove(ctx context.Context, dyn dynamic.Interface, hr *unstructured.Unstructured) (name, kept string) {
	ref := chartRefOf(hr)
	if ref == nil || ref.Kind != kindOCIRepository {
		return "", "the HelmRelease does not render from an OCIRepository"
	}
	sourceNs := orDefault(ref.Namespace, hr.GetNamespace())
	source, err := dyn.Resource(s.ociRepositoryGVR()).Namespace(sourceNs).Get(ctx, ref.Name, metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return "", "could not read the OCIRepository: " + err.Error()
	}
	if source != nil {
		if _, ok := source.GetLabels()[OperatorObjectLabel]; ok {
			return "", "agent-platform-operator keeps it while the namespace is an organization's"
		}
	}
	others, err := s.otherReferences(ctx, dyn, sourceNs, ref.Name, hr.GetName())
	if err != nil {
		return "", "could not list the other HelmReleases of the namespace: " + err.Error()
	}
	if len(others) > 0 {
		return "", fmt.Sprintf("still referenced by %d other HelmRelease(s): %s", len(others), strings.Join(others, ", "))
	}
	return ref.Name, ""
}

// deleteCommit is Delete in commit mode: the release's file removed from
// agent-manager's directory, with the chart source's file when no other
// release references it and the file holds the chart source alone
// (chartSourceFile), in one pull request as the caller. The target is found
// as for the other writes of the release (releaseCommit), and the file must
// hold the release (requireReleaseFile). Nothing is deleted live; a
// Kustomization that does not prune leaves the release after the merge,
// which the answer names.
func (s *Service) deleteCommit(ctx context.Context, st *site, hr *unstructured.Unstructured, w WriteOptions, res *DeleteResult) (*DeleteResult, error) {
	c, err := s.releaseCommit(ctx, st, hr, w)
	if err != nil {
		return nil, err
	}
	p, err := c.requireReleaseFile(ctx, hr)
	if err != nil {
		return nil, err
	}
	removed := map[string]*unstructured.Unstructured{p: hr}
	source, kept := s.sourceToRemove(ctx, st.flux, hr)
	file := ""
	if source != "" {
		if file, kept, err = s.chartSourceFile(ctx, c, hr, source, p); err != nil {
			return nil, err
		}
	}
	if file != "" {
		removed[file] = s.chartSourceObject(hr, source)
	} else {
		res.OCIRepositoryKept = kept
	}
	ns, name := hr.GetNamespace(), hr.GetName()
	title := fmt.Sprintf("feat(agents): remove agent %s in %s", name, ns)
	body := fmt.Sprintf("Removes the agent `%s` from namespace `%s`: its HelmRelease, and with it the Agent and the RemoteMCPServer it renders.", name, ns)
	if res.Commit, err = c.open(ctx, st, nil, removed, commitBranch("delete", ns, name), title, body, w.DryRun); err != nil {
		return nil, err
	}
	if loc := c.loc; !loc.prune && loc.kustomization != "" {
		res.Commit.LiveSteps = append(res.Commit.LiveSteps, fmt.Sprintf("Kustomization %s does not prune: after the merge, delete HelmRelease %s/%s by hand (kubectl delete helmrelease -n %s %s)", loc.kustomization, ns, name, ns, name))
	}
	s.log.Info("agent delete committed", UserAttr(ctx), "namespace", ns, "name", name, "repository", res.Commit.Repository, "pullRequest", res.Commit.PullRequest, "dryRun", w.DryRun)
	return res, nil
}

// deleteRendered deletes the Agent object named after the agent and, when
// withServer, the RemoteMCPServer of the same name that the same release
// rendered (its provenance labels name the release).
func (s *Service) deleteRendered(ctx context.Context, dyn dynamic.Interface, ns, name string, res *DeleteResult, withServer, dryRun bool) error {
	if !dryRun {
		if err := dyn.Resource(s.agentGVR()).Namespace(ns).Delete(ctx, name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			return wrapKube(err, fmt.Sprintf("delete Agent %s/%s", ns, name))
		}
	}
	res.AgentDeleted = true
	if !withServer {
		return nil
	}
	server, err := s.getMCPServer(ctx, dyn, ns, name)
	if err != nil || server == nil {
		return err
	}
	if owner, _ := ownerOf(server); owner == "" {
		// Not rendered by a release: somebody else's server of that name.
		return nil
	}
	if !dryRun {
		if err := dyn.Resource(s.mcpServerGVR()).Namespace(ns).Delete(ctx, name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			return wrapKube(err, fmt.Sprintf("delete RemoteMCPServer %s/%s", ns, name))
		}
	}
	res.RemoteMCPServerDeleted = true
	return nil
}

// otherReferences lists the HelmReleases of ns, other than self, whose chartRef
// is the OCIRepository source.
func (s *Service) otherReferences(ctx context.Context, dyn dynamic.Interface, ns, source, self string) ([]string, error) {
	list, err := dyn.Resource(s.helmReleaseGVR()).Namespace(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	var out []string
	for i := range list.Items {
		hr := &list.Items[i]
		if hr.GetName() == self {
			continue
		}
		ref := chartRefOf(hr)
		if ref != nil && ref.Kind == kindOCIRepository && ref.Name == source && orDefault(ref.Namespace, ns) == ns {
			out = append(out, hr.GetName())
		}
	}
	sort.Strings(out)
	return out, nil
}

// ---- read helpers --------------------------------------------------------------

// ownerOf reads the Flux provenance labels of an object rendered by a release.
func ownerOf(obj *unstructured.Unstructured) (name, namespace string) {
	labels := obj.GetLabels()
	return labels[HelmReleaseNameLabel], labels[HelmReleaseNamespaceLabel]
}

// platformRefusal answers a write to an agent the platform ships.
func platformRefusal(st *site, name string) error {
	return conflictf("agent %s ships with the Agent Platform and is read-only here: change it through the platform's configuration", st.describe(name))
}

// refusePlatformLabels refuses requested labels that set or change the
// platform's marks (PlatformManagedByLabel, DefaultAgentLabel) against
// current: only the platform ships its agents and names the default.
func refusePlatformLabels(requested map[string]string, current map[string]any) error {
	for _, key := range []string{PlatformManagedByLabel, DefaultAgentLabel} {
		v, ok := requested[key]
		if !ok {
			continue
		}
		if have, _ := current[key].(string); have != v {
			return invalidf("label %s is set by the Agent Platform only", key)
		}
	}
	return nil
}

// PlatformOwned reports an object the Agent Platform ships (a HelmRelease,
// its Agent or its chart source): agent-manager reports it and never
// writes it; it changes through the platform's configuration.
func PlatformOwned(obj *unstructured.Unstructured) bool {
	return obj != nil && obj.GetLabels()[PlatformManagedByLabel] == PlatformManagedByValue
}

// PlatformOwnedRelease is PlatformOwned for a HelmRelease, which also holds
// when the release renders the label onto its Agent (values.labels).
func PlatformOwnedRelease(hr *unstructured.Unstructured) bool {
	if hr == nil {
		return false
	}
	if PlatformOwned(hr) {
		return true
	}
	v, _, _ := unstructured.NestedString(hr.Object, "spec", "values", "labels", PlatformManagedByLabel)
	return v == PlatformManagedByValue
}

func chartRefOf(hr *unstructured.Unstructured) *ChartRef {
	ref, found, _ := unstructured.NestedMap(hr.Object, "spec", "chartRef")
	if !found {
		return nil
	}
	out := &ChartRef{}
	out.Kind, _ = ref["kind"].(string)
	out.Name, _ = ref["name"].(string)
	out.Namespace, _ = ref["namespace"].(string)
	return out
}

// agentTemplate is an Agent object's template: spec.template.inline on
// kagent 2, spec.template on kagent 1. Nil for a kagent 2 Agent that names an
// AgentTemplate in spec.template.ref.
func agentTemplate(obj *unstructured.Unstructured) map[string]any {
	template, _, _ := unstructured.NestedMap(obj.Object, "spec", "template")
	if !kagent2Template(template) {
		return template
	}
	inline, _ := template["inline"].(map[string]any)
	return inline
}

// kagent2Template reports whether an Agent's spec.template has the kagent 2
// shape: exactly one of inline and ref.
func kagent2Template(template map[string]any) bool {
	_, inline := template["inline"]
	_, ref := template["ref"]
	return inline || ref
}

// agentFromObject reads the Agent object (its inline template, its Harness
// reference and its status), the agent's RemoteMCPServer and, on kagent 2,
// the EgressPolicy of its own origins (ownEgressPolicyName) into the view;
// server and ownEgress are nil when absent.
func agentFromObject(obj, server, ownEgress *unstructured.Unstructured, rule *tags.Rule) Agent {
	a := Agent{Name: obj.GetName(), Namespace: obj.GetNamespace(), Exists: true, Managed: ManagedNone}
	if PlatformOwned(obj) {
		a.Managed = ManagedPlatform
	}
	a.DisplayName = toolkitk8s.DisplayName(obj)
	a.Tags = rule.Parse(obj.GetAnnotations()[toolkitk8s.TagsAnnotation])
	a.IconURL = obj.GetAnnotations()[IconURLAnnotation]
	a.CreatedBy = obj.GetAnnotations()[CreatedByAnnotation]
	a.CreatedByName = obj.GetAnnotations()[CreatedByNameAnnotation]
	a.ETag = bareAgentETag(obj)
	a.DefaultWorkspace = obj.GetAnnotations()[DefaultWorkspaceAnnotation]
	a.DefaultToolchains = splitList(obj.GetAnnotations()[DefaultToolchainsAnnotation])
	a.Harness, _, _ = unstructured.NestedString(obj.Object, "spec", "harnessRef", "name")
	template := agentTemplate(obj)
	a.Description, _, _ = unstructured.NestedString(template, "description")
	a.ModelConfig, _, _ = unstructured.NestedString(template, "modelConfig", "name")
	a.SystemMessage, _, _ = unstructured.NestedString(template, "systemPrompt")
	a.Skills = skillsFromObject(obj)
	a.Plugins = pluginsFromObject(obj)
	a.Egress = egressFromObject(obj, ownEgress)
	a.EgressPolicyRefs = egressPolicyRefsFromObject(obj)
	a.Tools = toolBindingsOf(obj)
	a.Toolset, a.ImplicitFullAccess = toolsetOf(obj, server)
	if a.ImplicitFullAccess && server == nil {
		// The server it binds is not there: the toolset is unknown, never
		// full access.
		a.ImplicitFullAccess, a.toolsetUnknown = false, true
	}
	a.Status = objectStatusOf(obj)
	a.Ready = objectReady(a.Status)
	return a
}

// toolBindingsOf reads tools[].mcp of the Agent object's template
// (agentTemplate).
func toolBindingsOf(obj *unstructured.Unstructured) []ToolBinding {
	tools, _ := agentTemplate(obj)["tools"].([]any)
	var out []ToolBinding
	for _, t := range tools {
		m, _ := t.(map[string]any)
		mcp, ok := m["mcp"].(map[string]any)
		if !ok {
			continue
		}
		server, _ := mcp["server"].(map[string]any)
		b := ToolBinding{Tools: stringSlice(mcp["tools"])}
		b.Server, _ = server["name"].(string)
		out = append(out, b)
	}
	return out
}

// toolsetOf reads the toolset an Agent carries through its own
// RemoteMCPServer: the X-Muster-Toolset header (spec.headersFrom[]). A bound
// server without the header means implicit full access; no binding to the
// agent's own server means neither (a preset:none agent binds nothing).
func toolsetOf(obj, server *unstructured.Unstructured) (toolset []string, implicitFullAccess bool) {
	bound := false
	for _, b := range toolBindingsOf(obj) {
		if b.Server == obj.GetName() {
			bound = true
		}
	}
	if !bound {
		return nil, false
	}
	if server != nil {
		if value := headerOf(server, ToolsetHeader); value != "" {
			return ParseToolsetHeader(value), false
		}
	}
	return nil, true
}

// headerOf reads a static header value from a RemoteMCPServer's headersFrom.
func headerOf(server *unstructured.Unstructured, name string) string {
	headers, _, _ := unstructured.NestedSlice(server.Object, "spec", "headersFrom")
	for _, h := range headers {
		hm, ok := h.(map[string]any)
		if !ok {
			continue
		}
		if n, _ := hm["name"].(string); n == name {
			value, _ := hm["value"].(string)
			return value
		}
	}
	return ""
}

// releaseRan reports whether a release ran its current generation: it has an
// install in its history and, where Flux reports one, its observed
// generation caught up with its spec.
func releaseRan(hr *unstructured.Unstructured) bool {
	history, _, _ := unstructured.NestedSlice(hr.Object, "status", "history")
	if len(history) == 0 {
		return false
	}
	if observed, found, _ := unstructured.NestedInt64(hr.Object, "status", "observedGeneration"); found && observed < hr.GetGeneration() {
		return false
	}
	return true
}

// applyHelmRelease folds the owning release hr, whose ownership is own
// (Service.ownership), into the view and, when the Agent object is absent,
// reads the identity fields from the values.
func applyHelmRelease(a *Agent, hr *unstructured.Unstructured, own releaseOwnership, rule *tags.Rule) {
	ref := &HelmReleaseRef{Name: hr.GetName(), Namespace: hr.GetNamespace()}
	conds := conditionsOfObject(hr)
	ref.Ready = conditionStatus(conds, conditionReady)
	if c := findCondition(conds, conditionReady); c != nil {
		ref.Reason, ref.Message = c.Reason, c.Message
	}
	ref.Suspended, _, _ = unstructured.NestedBool(hr.Object, "spec", "suspend")
	ref.GitOpsOwned, ref.GitOpsUnconfirmed = own.gitOps, own.unconfirmed
	ref.Deleting = hr.GetDeletionTimestamp() != nil
	ref.ChartRef = chartRefOf(hr)
	ref.LastAttemptedRevision, _, _ = unstructured.NestedString(hr.Object, "status", "lastAttemptedRevision")
	if history, found, _ := unstructured.NestedSlice(hr.Object, "status", "history"); found && len(history) > 0 {
		if entry, ok := history[0].(map[string]any); ok {
			ref.ChartVersion, _ = entry["chartVersion"].(string)
		}
	}
	if ref.ChartVersion == "" {
		ref.ChartVersion = ref.LastAttemptedRevision
	}
	a.HelmRelease = ref
	a.releaseUID, a.releaseGeneration = string(hr.GetUID()), hr.GetGeneration()
	a.Generation = hr.GetGeneration()
	a.ETag = releaseETag(hr)
	if from, _, _ := unstructured.NestedSlice(hr.Object, "spec", "valuesFrom"); len(from) > 0 {
		a.releaseValuesFrom = true
	}
	_, a.releaseHasTools, _ = unstructured.NestedFieldNoCopy(hr.Object, "spec", "values", ToolsValuesKey)
	a.releaseChart = ref.ChartVersion
	a.releaseFound = true
	a.releaseRan = releaseRan(hr)
	if a.CreatedBy == "" {
		a.CreatedBy = hr.GetAnnotations()[CreatedByAnnotation]
		a.CreatedByName = hr.GetAnnotations()[CreatedByNameAnnotation]
	}
	switch {
	case PlatformOwnedRelease(hr) || a.Managed == ManagedPlatform:
		// The label on the HelmRelease or on its Agent: both are refused
		// alike (writableHelmRelease).
		a.Managed = ManagedPlatform
	case own.gitOps:
		a.Managed = ManagedGitOps
	case own.unconfirmed != "":
		a.Managed = ManagedUnconfirmed
	default:
		a.Managed = ManagedHelmRelease
	}
	values, _, _ := unstructured.NestedMap(hr.Object, "spec", "values")
	a.Values = values
	a.DefaultWorkspace = defaultWorkspaceOf(values)
	a.DefaultToolchains = defaultToolchainsOf(values)
	a.Connectors = connectorsFromValues(values)
	// The HelmRelease values are the declaration: a declared tool list is
	// reported as such, even while the Agent has not been rendered yet. A
	// release without one has its chart's default: the preset default from
	// Kagent2ChartMajor on, implicit full access before.
	a.rendersFullAccess = a.Exists && a.ImplicitFullAccess
	if values != nil || versionTakesToolApproval(ref.ChartVersion) {
		a.ToolSettings, a.ToolApproval = toolListFromValues(values)
		a.DeprecatedDefaultApproval = a.ToolApproval
		if a.ToolSettings != nil {
			a.Toolset, a.ImplicitFullAccess = a.ToolSettings.Selectors(), false
		} else if versionTakesToolApproval(ref.ChartVersion) {
			// A rendered Agent says itself what its sessions are bound to.
			if !a.Exists {
				a.Toolset, a.ImplicitFullAccess = []string{PresetDefault}, false
				_, nullList := values[ToolsValuesKey] // refused by the chart
				on, set, _ := unstructured.NestedFieldNoCopy(values, "muster", "enabled")
				if nullList || a.releaseValuesFrom || (set && on != true) {
					a.Toolset = nil
				}
				a.toolsetUnknown = nullList || a.releaseValuesFrom
			}
		} else if ref.ChartVersion == "" && !a.Exists {
			// Flux has not tried a chart yet, and the default is the chart's.
			a.Toolset, a.ImplicitFullAccess, a.toolsetUnknown = nil, false, true
		} else {
			a.Toolset, a.ImplicitFullAccess = nil, true
		}
	}
	// The values hold the person's prompt. The Agent's rendered prompt adds
	// the chart's egress note, and is the chart default when the values set
	// none.
	agentBlock, _ := values["agent"].(map[string]any)
	// The values hold the tags agent-manager wrote, which the Agent's
	// annotation shows only once Flux has rendered them: values without
	// agent.tags have none. Values without an agent block, or a release with
	// valuesFrom (which can carry agent.tags beneath spec.values), leave the
	// annotation's unless spec.values sets agent.tags itself.
	valuesFrom, _, _ := unstructured.NestedSlice(hr.Object, "spec", "valuesFrom")
	if _, set := agentBlock["tags"]; set || (agentBlock != nil && len(valuesFrom) == 0) {
		a.Tags = rule.ParseList(stringSlice(agentBlock["tags"]))
	}
	if prompt, ok := agentBlock["systemMessage"].(string); ok {
		a.SystemMessage = withoutEgressNote(prompt)
	} else {
		a.SystemMessage = withoutEgressNote(a.SystemMessage)
	}
	if a.Exists || values == nil {
		return
	}
	// No Agent yet: the values are what the agent will be.
	if agentBlock != nil {
		if name, _ := agentBlock["name"].(string); name != "" {
			a.Name = name
		}
		a.DisplayName, _ = agentBlock["displayName"].(string)
		a.Description, _ = agentBlock["description"].(string)
		a.IconURL, _ = agentBlock["iconUrl"].(string)
		a.Harness, _ = agentBlock["harness"].(string)
	}
	if a.Name == "" {
		a.Name = hr.GetName()
	}
	if mc, _ := values["modelConfig"].(map[string]any); mc != nil {
		a.ModelConfig, _ = mc["name"].(string)
	}
	a.Skills = skillsFromValues(values)
	a.Plugins = pluginsFromValues(values)
	a.Egress = egressFromValues(values)
	a.EgressPolicyRefs = egressPolicyRefsFromValues(values)
}
