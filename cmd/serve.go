package cmd

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	forgegithub "github.com/giantswarm/gitops-commit/forge/github"

	apov1alpha1 "github.com/giantswarm/agent-platform-operator/api/v1alpha1"
	credentialclient "github.com/giantswarm/credential-api/client"
	"github.com/giantswarm/mcp-oauth/oauthconfig"
	"github.com/giantswarm/mcp-toolkit/httpx"
	"github.com/giantswarm/mcp-toolkit/telemetry/metrics"
	"github.com/giantswarm/mcp-toolkit/telemetry/tracing"
	urlelicitationmcpgo "github.com/giantswarm/mcp-toolkit/urlelicitation/mcpgo"
	orgv1alpha1 "github.com/giantswarm/organization-operator/api/v1alpha1"
	"github.com/spf13/cobra"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/propagation"

	"github.com/giantswarm/agent-manager/internal/agents"
	"github.com/giantswarm/agent-manager/internal/api"
	"github.com/giantswarm/agent-manager/internal/approvalgrants"
	"github.com/giantswarm/agent-manager/internal/chart"
	"github.com/giantswarm/agent-manager/internal/kagent"
	"github.com/giantswarm/agent-manager/internal/kube"
	"github.com/giantswarm/agent-manager/internal/migrate"
	"github.com/giantswarm/agent-manager/internal/muster"
	"github.com/giantswarm/agent-manager/internal/musterapproval"
	"github.com/giantswarm/agent-manager/internal/mustermcp"
	"github.com/giantswarm/agent-manager/internal/oci"
	"github.com/giantswarm/agent-manager/internal/organizations"
	"github.com/giantswarm/agent-manager/internal/server"
	"github.com/giantswarm/agent-manager/internal/skillmanager"
	"github.com/giantswarm/agent-manager/internal/skills"
	"github.com/giantswarm/agent-manager/internal/sourceevidence"
	"github.com/giantswarm/agent-manager/internal/toolchainmanager"
	"github.com/giantswarm/agent-manager/internal/workspaces"
)

type serveOptions struct {
	listen string

	kubeconfig  string
	kubeContext string
	inCluster   bool

	kagentNamespace          string
	managedNamespaces        string
	kagentAPIVersion         string
	harnessName              string
	harnessEgress            string
	toolchainRepo            string
	toolchainRegCfg          string
	musterURL                string
	musterResourceIdentifier string
	targetMusterURL          string
	musterBindingsURL        string
	musterActorBearer        bool
	musterMCPURL             string
	// approvalSenderTokenFile is agent-manager's projected ServiceAccount
	// token (audience muster), sent with binds so muster takes approval
	// settings from them.
	approvalSenderTokenFile string
	// musterBindingsCAFile trusts this PEM CA for an https bindings URL.
	musterBindingsCAFile string
	// approvalGrantsNamespace keeps the approval grants (agent-manager's
	// own namespace).
	approvalGrantsNamespace string
	// sourceEvidenceNamespace keeps private source evidence; empty:
	// approvalGrantsNamespace.
	sourceEvidenceNamespace  string
	sourceAdmissionNamespace string
	// approvalPlatformAgents are the agents rendered by a release on
	// another cluster, with that release's approval values (JSON,
	// agents.PlatformAgent).
	approvalPlatformAgents string
	// approvalPlatformReleases are the releases the platform renders agents
	// with on this cluster (JSON, agents.PlatformRelease).
	approvalPlatformReleases string
	// approvalReleaseNamespaces are the namespaces whose HelmReleases may
	// carry the settings of the agents they render (comma-separated).
	approvalReleaseNamespaces string
	workspacesPrefix          string
	toolchainsPrefix          string
	helmReleaseAPI            string
	ociRepositoryAPI          string

	chartOCIURL           string
	chartRegistry         oci.PrivateRegistryFiles
	chartSemver           string
	chartSemverFilter     string
	chartRefresh          time.Duration
	helmReleaseInterval   string
	ociRepositoryInterval string
	helmReleaseSA         string

	skillsRepositories   string
	skillsGitHubAPI      string
	skillsToken          string
	skillsAppID          string
	skillsAppInstall     string
	skillsAppKeyFile     string
	skillsGitAuth        string
	skillsGitAuthPrev    string
	skillsGitAuthMint    bool
	skillsGitHosts       string
	sharedSkillsSecret   string
	sharedSkillsRepos    string
	sharedSkillsRevision int64
	defaultModelAgent    string
	skillsCacheTTL       time.Duration
	skillManagerURL      string

	kagentTarget string

	multiTenant  bool
	installation string
	// orgsRepository, orgsBranch, orgsObjectsPath and orgsContentPrefix
	// are where the organization tools' mode commit writes.
	orgsRepository    string
	orgsBranch        string
	orgsObjectsPath   string
	orgsContentPrefix string
	// orgsFluxNamespace is where agent-platform-operator keeps the
	// organizations' own Kustomizations.
	orgsFluxNamespace string

	mcpEnabled bool
	mcpPath    string

	oauthEnabled                  bool
	oauthBaseURL                  string
	oauthProvider                 string
	dexIssuerURL                  string
	dexClientID                   string
	dexClientSecret               string
	dexCAFile                     string
	dexAllowPrivateIP             bool
	googleClientID                string
	googleClientSecret            string
	oauthTrustedAudiences         string
	ssoAllowPrivateIPs            bool
	ssoAllowPrivateIPJWKSHosts    string
	allowPublicClientRegistration bool
	downstreamOAuth               bool
	githubAPIURL                  string
	githubExchangeEndpoint        string
	githubExchangeClient          string
	githubExchangeClientFile      string
	githubExchangeSecretFile      string
	githubExchangeAudience        string
	githubExchangeCAFile          string
	credentialAPIURL              string
	credentialAPITokenFile        string
	platformModelsPath            string
	principals                    principalOptions
	connectors                    connectorsOptions
}

func newServeCmd() *cobra.Command {
	o := &serveOptions{}
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Run the REST + MCP server",
		Long: `Run the agent-manager server. Every flag can also be set through the
environment variable named next to it; flags win over the environment.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			resolveChartSemverFilter(cmd, &o.chartSemverFilter)
			return runServe(cmd.Context(), o)
		},
	}
	f := cmd.Flags()
	f.StringVar(&o.listen, "listen", envOr("AGENT_MANAGER_LISTEN", ":8080"), "Listen address (AGENT_MANAGER_LISTEN)")
	f.StringVar(&o.kubeconfig, "kubeconfig", envOr("KUBECONFIG", ""), "Kubeconfig path; empty uses the default loading rules or in-cluster auth (KUBECONFIG)")
	f.StringVar(&o.kubeContext, "kube-context", envOr("KUBE_CONTEXT", ""), "Kubeconfig context override (KUBE_CONTEXT)")
	f.BoolVar(&o.inCluster, "in-cluster", envBool("KUBERNETES_IN_CLUSTER", false), "Force in-cluster Kubernetes auth (KUBERNETES_IN_CLUSTER)")
	f.StringVar(&o.kagentNamespace, "kagent-namespace", envOr("KAGENT_NAMESPACE", "kagent"), "Default namespace agents are created in and listed from (KAGENT_NAMESPACE)")
	f.StringVar(&o.managedNamespaces, "managed-namespaces", envOr("AGENT_MANAGER_MANAGED_NAMESPACES", ""), "Comma-separated additional namespaces agents may live in; RBAC must exist there (AGENT_MANAGER_MANAGED_NAMESPACES)")
	f.StringVar(&o.kagentAPIVersion, "kagent-api-version", envOr("KAGENT_API_VERSION", "auto"), "api.kagent.dev API version for Agents, Harnesses, RemoteMCPServers and ModelConfigs; auto discovers the version serving agents, default "+agents.DefaultKagentAPIVersion+" (KAGENT_API_VERSION)")
	f.StringVar(&o.harnessName, "harness-name", envOr("AGENT_HARNESS_NAME", agents.DefaultHarnessName), "Name of the platform Harness an agent runs on unless create_agent names another: composed as the chart value agent.harness, the Agent's spec.harnessRef.name (AGENT_HARNESS_NAME)")
	f.StringVar(&o.toolchainRepo, "toolchain-repository", envOr("AGENT_MANAGER_TOOLCHAIN_REPOSITORY", ""), "The OCI repository the installation's toolchains are published under, <registry>/<path> (gsoci.azurecr.io/giantswarm/agent-toolchains): toolchain <name> is the image <registry>/<path>/<name>, read anonymously unless --toolchain-registry-config has credentials for its host, which start_session mounts into a session. A version the toolchain-manager lists (--toolchains-tools-prefix) is read from the image of the source that offers it. Empty: a start that names toolchains, or on an agent with default toolchains, is refused. Needs --kagent-target (AGENT_MANAGER_TOOLCHAIN_REPOSITORY)")
	f.StringVar(&o.toolchainRegCfg, "toolchain-registry-config", envOr("AGENT_MANAGER_TOOLCHAIN_REGISTRY_CONFIG", ""), "A Docker config file, the .dockerconfigjson of a kubernetes.io/dockerconfigjson Secret: the toolchains of a registry host it has credentials for are read with them, a private source's. Empty, or no file at the path: every registry is read anonymously. Read at start. Needs --toolchain-repository (AGENT_MANAGER_TOOLCHAIN_REGISTRY_CONFIG)")
	f.StringVar(&o.harnessEgress, "harness-egress", envOr("AGENT_MANAGER_HARNESS_EGRESS", ""), "JSON object of the origins a coding agent (on a Harness whose runtime is not kagent) reaches, by Harness name ({\"claude\": [\"https://github.com\"]}): written into the chart's agent.egress (the EgressPolicy <agent>-egress), and the only origins such an agent may name; a coding Harness without an entry is refused, an empty list reaches none (AGENT_MANAGER_HARNESS_EGRESS)")
	f.StringVar(&o.musterURL, "muster-url", envOr("AGENT_MUSTER_URL", ""), "The platform's muster MCP URL, composed into every agent as the chart value muster.url; empty composes nothing and the chart default applies (AGENT_MUSTER_URL)")
	f.StringVar(&o.musterResourceIdentifier, "muster-resource-identifier", envOr("AGENT_MANAGER_MUSTER_RESOURCE_IDENTIFIER", ""), "muster's OAuth resource identifier (RFC 8707), composed into every agent as the chart value muster.actorJwt.audiences: agents ask kagent for their Actor JWT with it as the audience, and the egress gateway adds that JWT to the agent's calls to muster (kagent 2.0). Empty composes nothing (AGENT_MANAGER_MUSTER_RESOURCE_IDENTIFIER)")
	f.BoolVar(&o.musterActorBearer, "muster-actor-bearer", envBool("AGENT_MANAGER_MUSTER_ACTOR_BEARER", false), "muster trusts the actor JWT of a bound session: get_agent, list_agents and get_info report an agent's toolset as bound to each session at its start, which every session start_session binds carries. Needs --muster-bindings-url (AGENT_MANAGER_MUSTER_ACTOR_BEARER)")
	f.StringVar(&o.musterBindingsURL, "muster-bindings-url", envOr("AGENT_MANAGER_MUSTER_BINDINGS_URL", ""), "muster's session bindings endpoint (http(s)://host[:port]/session-bindings), which start_session binds the sandbox actor of every Session with a Substrate actor to the caller at and delete_session unbinds it from, as the caller. Empty: start_session refuses a workspace grant. Needs --kagent-target (AGENT_MANAGER_MUSTER_BINDINGS_URL)")
	f.StringVar(&o.musterMCPURL, "muster-mcp-url", envOr("AGENT_MANAGER_MUSTER_MCP_URL", ""), "muster's MCP endpoint (http(s)://host[:port]/mcp), where start_session calls, as the caller, the workspace-manager's authorize_workspace for an agent's default workspace when the start names no workspace, and the toolchain-manager's list_toolchains (AGENT_MANAGER_MUSTER_MCP_URL)")
	f.StringVar(&o.musterBindingsCAFile, "muster-bindings-ca-file", envOr("AGENT_MANAGER_MUSTER_BINDINGS_CA_FILE", ""), "PEM CA certificate(s) trusted, beside the system's, for an https --muster-bindings-url (muster's own CA). Empty: the system's only (AGENT_MANAGER_MUSTER_BINDINGS_CA_FILE)")
	f.StringVar(&o.approvalSenderTokenFile, "muster-approval-sender-token-file", envOr("AGENT_MANAGER_MUSTER_APPROVAL_SENDER_TOKEN_FILE", ""), "agent-manager's projected ServiceAccount token (audience muster), re-read per call: sent with every bind so muster takes the agent's tool approval settings and grants, and with every grant drop. Empty: sessions are bound without approval settings. Needs --muster-bindings-url, --muster-mcp-url and --approval-grants-namespace (AGENT_MANAGER_MUSTER_APPROVAL_SENDER_TOKEN_FILE)")
	f.StringVar(&o.approvalPlatformAgents, "approval-platform-agents", envOr("AGENT_MANAGER_APPROVAL_PLATFORM_AGENTS", ""), "JSON list of agents rendered by a HelmRelease agent-manager cannot read (on another cluster), each {namespace, name, release: {namespace, name}, values: {tools, toolset, default, muster}} with that release's approval values: a session of one binds these values, refused unless the Agent's Flux labels name the release and its X-Muster-Tool-Approval header, where rendered, matches (AGENT_MANAGER_APPROVAL_PLATFORM_AGENTS)")
	f.StringVar(&o.approvalPlatformReleases, "approval-platform-releases", envOr("AGENT_MANAGER_APPROVAL_PLATFORM_RELEASES", ""), "JSON list of the HelmReleases the platform renders agents with on this cluster, each {namespace, name, agent: {namespace, name}}: the only release other than the one agent-manager creates for an agent (in its namespace, named after it) whose settings a session binds, and an agent listed here is refused unless its Flux labels name that release (AGENT_MANAGER_APPROVAL_PLATFORM_RELEASES)")
	f.StringVar(&o.approvalReleaseNamespaces, "approval-release-namespaces", envOr("AGENT_MANAGER_APPROVAL_RELEASE_NAMESPACES", ""), "Comma-separated namespaces whose HelmReleases may carry the tool approval settings of any agent they render, named by the Agent's Flux labels (an installation's own GitOps namespace): whoever may write a release there is trusted like a release listed in --approval-platform-releases; the release must render that very Agent (AGENT_MANAGER_APPROVAL_RELEASE_NAMESPACES)")
	f.StringVar(&o.approvalGrantsNamespace, "approval-grants-namespace", envOr("AGENT_MANAGER_APPROVAL_GRANTS_NAMESPACE", ""), "agent-manager's own namespace, where it keeps the agents' approval grants (ConfigMaps approval-grants-<agent uid>, written with its ServiceAccount). Empty: no grant is recorded and set_agent_approval refuses one (AGENT_MANAGER_APPROVAL_GRANTS_NAMESPACE)")
	f.StringVar(&o.sourceAdmissionNamespace, "source-admission-namespace", "", "Dedicated protected namespace for proposal parameters. Leave empty until platform admission and RBAC are installed.")
	f.StringVar(&o.sourceEvidenceNamespace, "source-evidence-namespace", envOr("AGENT_MANAGER_SOURCE_EVIDENCE_NAMESPACE", ""), "agent-manager's protected namespace where it keeps private skill source evidence (ConfigMaps source-evidence-<hash>, written with its ServiceAccount); needed with --skills-shared-secret-name. Empty: --approval-grants-namespace (AGENT_MANAGER_SOURCE_EVIDENCE_NAMESPACE)")
	f.StringVar(&o.workspacesPrefix, "workspaces-tools-prefix", envOr("AGENT_MANAGER_WORKSPACES_TOOLS_PREFIX", ""), "The workspace-manager's tool prefix in muster (x_workspace-manager_). Empty: a start_session on an agent with a default workspace that names no workspace is refused. Needs --muster-mcp-url and --muster-bindings-url (AGENT_MANAGER_WORKSPACES_TOOLS_PREFIX)")
	f.StringVar(&o.toolchainsPrefix, "toolchains-tools-prefix", envOr("AGENT_MANAGER_TOOLCHAINS_TOOLS_PREFIX", ""), "The toolchain-manager's tool prefix in muster (x_toolchain-manager_): start_session asks its list_toolchains, as the caller, and starts a toolchain only at a version it lists, the newest listed when none is named. Empty: any version the registry carries starts. Needs --muster-mcp-url and --toolchain-repository (AGENT_MANAGER_TOOLCHAINS_TOOLS_PREFIX)")
	f.StringVar(&o.targetMusterURL, "target-muster-url", envOr("AGENT_TARGET_MUSTER_URL", ""), "The muster MCP URL composed into an agent on a workload cluster: one those clusters reach (the installation's public muster endpoint); empty refuses target clusters (AGENT_TARGET_MUSTER_URL)")
	f.StringVar(&o.helmReleaseAPI, "flux-helmrelease-api-version", envOr("FLUX_HELMRELEASE_API_VERSION", "auto"), "helm.toolkit.fluxcd.io API version composed into HelmReleases; auto discovers it (FLUX_HELMRELEASE_API_VERSION)")
	f.StringVar(&o.ociRepositoryAPI, "flux-ocirepository-api-version", envOr("FLUX_OCIREPOSITORY_API_VERSION", "auto"), "source.toolkit.fluxcd.io API version composed into OCIRepositories; auto discovers it (FLUX_OCIREPOSITORY_API_VERSION)")
	f.StringVar(&o.chartOCIURL, "agent-chart-oci-url", envOr("AGENT_CHART_OCI_URL", agents.DefaultChartOCIURL), "OCI URL of the agent chart every agent renders from (AGENT_CHART_OCI_URL)")
	chartRegistryFlags(cmd, &o.chartRegistry)
	f.StringVar(&o.chartSemver, "agent-chart-semver", envOr("AGENT_CHART_SEMVER", agents.DefaultChartSemver), "Semver range the OCIRepository tracks; the default follows every 4.x release of the Generic chart, release candidates included (AGENT_CHART_SEMVER)")
	f.StringVar(&o.chartSemverFilter, "agent-chart-semver-filter", envOr("AGENT_CHART_SEMVER_FILTER", ""), "Regular expression the agent chart's tags must match before the range is evaluated, as the OCIRepository's ref.semverFilter; unset, the default range takes releases and release candidates only and another range filters nothing (AGENT_CHART_SEMVER_FILTER)")
	f.DurationVar(&o.chartRefresh, "agent-chart-refresh", envDuration("AGENT_CHART_REFRESH", 10*time.Minute), "How often the chart registry is re-read for the latest version and its values schema (AGENT_CHART_REFRESH)")
	f.StringVar(&o.helmReleaseInterval, "helmrelease-interval", envOr("HELMRELEASE_INTERVAL", agents.DefaultHelmReleaseInterval), "HelmRelease.spec.interval of composed agents (HELMRELEASE_INTERVAL)")
	f.StringVar(&o.ociRepositoryInterval, "ocirepository-interval", envOr("OCIREPOSITORY_INTERVAL", agents.DefaultOCIRepositoryInterval), "OCIRepository.spec.interval of the shared chart source (OCIREPOSITORY_INTERVAL)")
	f.StringVar(&o.helmReleaseSA, "helmrelease-service-account", envOr("HELMRELEASE_SERVICE_ACCOUNT", ""), "HelmRelease.spec.serviceAccountName, required by a Flux multi-tenancy admission policy in tenant namespaces; empty omits it (HELMRELEASE_SERVICE_ACCOUNT)")
	f.StringVar(&o.skillsRepositories, "skills-repositories", envOr("AGENT_MANAGER_SKILLS_REPOSITORIES", ""), "Comma-separated GitHub repository URLs whose SKILL.md files are offered by list_skills (AGENT_MANAGER_SKILLS_REPOSITORIES)")
	f.StringVar(&o.skillsGitHubAPI, "skills-github-api", envOr("AGENT_MANAGER_SKILLS_GITHUB_API", "https://api.github.com"), "GitHub API base URL for skill discovery and for resolving a skill's branch or tag to its head commit (AGENT_MANAGER_SKILLS_GITHUB_API)")
	f.StringVar(&o.skillsToken, "skills-github-token", envOr("GITHUB_TOKEN", ""), "GitHub token for private skill repositories and a higher rate limit; prefer the environment (GITHUB_TOKEN)")
	f.StringVar(&o.skillsAppID, "skills-github-app-id", envOr("AGENT_MANAGER_SKILLS_GITHUB_APP_ID", ""), "ID of the read-only GitHub App skills are read with: installation tokens instead of a personal token, at the App's rate limit. Mutually exclusive with --skills-github-token (AGENT_MANAGER_SKILLS_GITHUB_APP_ID)")
	f.StringVar(&o.skillsAppInstall, "skills-github-app-installation-id", envOr("AGENT_MANAGER_SKILLS_GITHUB_APP_INSTALLATION_ID", ""), "Installation ID of the skills GitHub App (AGENT_MANAGER_SKILLS_GITHUB_APP_INSTALLATION_ID)")
	f.StringVar(&o.skillsAppKeyFile, "skills-github-app-private-key-file", envOr("AGENT_MANAGER_SKILLS_GITHUB_APP_PRIVATE_KEY_FILE", ""), "PEM private key file of the skills GitHub App (AGENT_MANAGER_SKILLS_GITHUB_APP_PRIVATE_KEY_FILE)")
	f.StringVar(&o.skillsGitAuth, "skills-git-auth-secret-name", envOr("AGENT_MANAGER_SKILLS_GIT_AUTH_SECRET_NAME", ""), "Secret (key token) in the agent's namespace every agent with a git skill on github.com fetches it with, unless the agent names its own gitAuthSecretName; sent to no other host. Empty: such agents fetch anonymously (AGENT_MANAGER_SKILLS_GIT_AUTH_SECRET_NAME)")
	f.StringVar(&o.skillsGitAuthPrev, "skills-git-auth-previous-secret-names", envOr("AGENT_MANAGER_SKILLS_GIT_AUTH_PREVIOUS_SECRET_NAMES", ""), "Comma-separated earlier names of the --skills-git-auth-secret-name Secret: an agent that names one is composed with the current name on its next update (agent-manager migrate moves the rest), and with --skills-git-auth-mint their Secrets are kept filled too until no agent names them (AGENT_MANAGER_SKILLS_GIT_AUTH_PREVIOUS_SECRET_NAMES)")
	f.BoolVar(&o.skillsGitAuthMint, "skills-git-auth-mint", envBool("AGENT_MANAGER_SKILLS_GIT_AUTH_MINT", false), "Keep the Secret --skills-git-auth-secret-name names filled with the skills GitHub App's installation token in every managed namespace, refreshed before it expires; the Secret must exist (the chart renders it) and the ServiceAccount may update it. Needs the skills GitHub App (AGENT_MANAGER_SKILLS_GIT_AUTH_MINT)")
	f.StringVar(&o.sharedSkillsSecret, "skills-shared-secret-name", envOr("AGENT_MANAGER_SKILLS_SHARED_SECRET_NAME", ""), "The shared skills credential: a Secret (key token) agent-manager creates and keeps filled in every organization namespace with a token of the skills GitHub App that reads only --skills-shared-repositories, read-only; attached only to those git skill and plugin sources through extraAgentSpec; unlisted public sources fetch anonymously and unlisted private sources are refused before writes. Needs the skills GitHub App and --multi-tenant. Empty: off (AGENT_MANAGER_SKILLS_SHARED_SECRET_NAME)")
	f.StringVar(&o.sharedSkillsRepos, "skills-shared-repositories", envOr("AGENT_MANAGER_SKILLS_SHARED_REPOSITORIES", ""), "Comma-separated https://github.com/<owner>/<repository> URLs of the installation's skill sources the shared skills credential reads, all of the skills GitHub App installation's account (AGENT_MANAGER_SKILLS_SHARED_REPOSITORIES)")
	f.Int64Var(&o.sharedSkillsRevision, "skills-shared-revision", 0, "Helm release revision of the shared skills configuration; required while shared credentials are enabled, to refuse an older issuer after a rollout")
	f.StringVar(&o.skillsGitHosts, "skills-git-hosts", envOr("AGENT_MANAGER_SKILLS_GIT_HOSTS", ""), `Self-managed GitLab instances whose private skills agents clone with a Secret of the installation, a JSON list: [{"url": "https://gitlab.example.com", "cloneSecretName": "gitlab-skills", "caFile": "/path/ca.crt"}]. The Secret (key token, base64("oauth2:<token>") of a read-only group access token) is the operator's, in every managed namespace; the ServiceAccount may get it. An agent gets it for its sources on that host only, once skill-manager confirmed its caller reads them. Needs --skill-manager-url (AGENT_MANAGER_SKILLS_GIT_HOSTS)`)
	f.StringVar(&o.defaultModelAgent, "default-model-agent", envOr("AGENT_MANAGER_DEFAULT_MODEL_AGENT", ""), "Agent in --kagent-namespace whose empty modelConfig is filled with the namespace's default model, never changed once set; checked at start and every 30s as the ServiceAccount (get and patch on that Agent, list on ModelConfigs); empty: off (AGENT_MANAGER_DEFAULT_MODEL_AGENT)")
	f.StringVar(&o.skillManagerURL, "skill-manager-url", envOr("AGENT_MANAGER_SKILL_MANAGER_URL", ""), "Base URL of skill-manager (http://skill-manager.agent-platform.svc:8080): skills and plugins are pinned through its POST /v1/resolve and list_skills proxies its GET /v1/skills, as the caller; --skills-repositories is then unused. Empty: skills are discovered and pinned in process, deprecated; an OCI tag is then resolved by dialling the registry directly, never through HTTP(S)_PROXY (AGENT_MANAGER_SKILL_MANAGER_URL)")
	f.DurationVar(&o.skillsCacheTTL, "skills-cache-ttl", envDuration("AGENT_MANAGER_SKILLS_CACHE_TTL", 5*time.Minute), "How long a repository's discovered skills are reused (AGENT_MANAGER_SKILLS_CACHE_TTL)")
	f.StringVar(&o.kagentTarget, "kagent-target", envOr("AGENT_MANAGER_KAGENT_TARGET", ""), "The kagent controller's gRPC target through agentgateway, which list_sessions, get_session, get_session_turn, start_session and delete_session call as the caller: grpc://host:port (h2c, the in-cluster agentgateway Service) or grpcs://host[:port] (TLS). Empty: the session tools answer unsupported. Needs --enable-oauth for a caller token (AGENT_MANAGER_KAGENT_TARGET)")
	f.BoolVar(&o.multiTenant, "multi-tenant", envBool("AGENT_MANAGER_MULTI_TENANT", false), "Manage the organization namespaces beside the configured ones: those labelled "+apov1alpha1.OrganizationLabel+", which agent-platform-operator keeps (never --kagent-namespace), found by label with the ServiceAccount's read of namespaces; and serve the organization tools, which act as the caller. Needs --downstream-oauth (AGENT_MANAGER_MULTI_TENANT)")
	f.StringVar(&o.orgsRepository, "organizations-repository", envOr("AGENT_MANAGER_ORGANIZATIONS_REPOSITORY", ""), "The installation's repository (owner/name) the organization tools' mode commit opens its pull requests in, as the person: each organization's Organization in <objects path>/<name>.yaml, its contents in <content prefix>/<name>. Empty: mode commit is not offered for organizations. Needs --multi-tenant and --github-token-exchange-endpoint (AGENT_MANAGER_ORGANIZATIONS_REPOSITORY)")
	f.StringVar(&o.orgsBranch, "organizations-branch", envOr("AGENT_MANAGER_ORGANIZATIONS_BRANCH", "main"), "The branch of --organizations-repository the pull requests go to (AGENT_MANAGER_ORGANIZATIONS_BRANCH)")
	f.StringVar(&o.orgsObjectsPath, "organizations-objects-path", envOr("AGENT_MANAGER_ORGANIZATIONS_OBJECTS_PATH", ""), "The directory of --organizations-repository the installation's Kustomization applies the organization objects from, one file per organization; its kustomization.yaml lists them (AGENT_MANAGER_ORGANIZATIONS_OBJECTS_PATH)")
	f.StringVar(&o.orgsContentPrefix, "organizations-content-prefix", envOr("AGENT_MANAGER_ORGANIZATIONS_CONTENT_PREFIX", organizations.DefaultContentPrefix), "The directory of --organizations-repository that holds the organizations' content paths, <prefix>/<name>: agent-platform-operator's --organization-path without {name} (AGENT_MANAGER_ORGANIZATIONS_CONTENT_PREFIX)")
	f.StringVar(&o.orgsFluxNamespace, "organizations-flux-namespace", envOr("AGENT_MANAGER_ORGANIZATIONS_FLUX_NAMESPACE", ""), "The namespace where agent-platform-operator keeps each organization's own Flux Kustomizations (agents-<name>, public-agents-<name>; the Agent Platform chart's agentPlatformOrganizations.fluxNamespace). Where the caller may not read such a Kustomization, agent-manager's ServiceAccount reads it only when the object's "+agents.KustomizationNamespaceLabel+" label names this namespace; a label that names another namespace is the caller's refused read. The same holds for the Kustomization that an Organization's labels name (the installation's, which an organizations-admin may not read), whatever its name. Empty: the name label alone decides, and the ServiceAccount reads the Kustomization in the namespace the label names, but none of an Organization (AGENT_MANAGER_ORGANIZATIONS_FLUX_NAMESPACE)")
	f.StringVar(&o.installation, "installation", envOr("AGENT_MANAGER_INSTALLATION", ""), "The installation's name in the Dev Portal, which get_info reports: a portal agent id is <installation>/<namespace>/<name> (AGENT_MANAGER_INSTALLATION)")
	f.BoolVar(&o.mcpEnabled, "mcp-enabled", envBool("AGENT_MANAGER_MCP_ENABLED", true), "Serve the MCP streamable-HTTP endpoint (AGENT_MANAGER_MCP_ENABLED)")
	f.StringVar(&o.mcpPath, "mcp-path", envOr("AGENT_MANAGER_MCP_PATH", "/mcp"), "MCP endpoint path (AGENT_MANAGER_MCP_PATH)")
	f.BoolVar(&o.oauthEnabled, "enable-oauth", envBool("AGENT_MANAGER_OAUTH_ENABLED", false), "Require an OAuth 2.1 bearer token on the MCP endpoint and the REST API (mcp-oauth, configured by the OAUTH_* variables); the caller's identity travels with every request (AGENT_MANAGER_OAUTH_ENABLED)")
	f.StringVar(&o.oauthBaseURL, "oauth-base-url", envOr("AGENT_MANAGER_OAUTH_BASE_URL", ""), "Deprecated: set OAUTH_ISSUER, the public base URL of this server (AGENT_MANAGER_OAUTH_BASE_URL)")
	f.StringVar(&o.oauthProvider, "oauth-provider", envOr("AGENT_MANAGER_OAUTH_PROVIDER", ""), "Deprecated: set OAUTH_PROVIDER (dex, the default, or google) (AGENT_MANAGER_OAUTH_PROVIDER)")
	f.StringVar(&o.dexIssuerURL, "dex-issuer-url", envOr("DEX_ISSUER_URL", ""), "Deprecated: set OAUTH_DEX_ISSUER_URL (DEX_ISSUER_URL)")
	f.StringVar(&o.dexClientID, "dex-client-id", envOr("DEX_CLIENT_ID", ""), "Deprecated: set OAUTH_DEX_CLIENT_ID (DEX_CLIENT_ID)")
	f.StringVar(&o.dexClientSecret, "dex-client-secret", envOr("DEX_CLIENT_SECRET", ""), "Deprecated: set OAUTH_DEX_CLIENT_SECRET or OAUTH_DEX_CLIENT_SECRET_FILE (DEX_CLIENT_SECRET)")
	f.StringVar(&o.dexCAFile, "dex-ca-file", envOr("DEX_CA_FILE", ""), "Deprecated: set OAUTH_DEX_CA_FILE, the PEM CA bundle of a Dex with a private certificate (DEX_CA_FILE)")
	f.BoolVar(&o.dexAllowPrivateIP, "allow-private-oauth-urls", envBool("AGENT_MANAGER_OAUTH_ALLOW_PRIVATE_URLS", false), "Deprecated, no effect: the Dex client reaches private addresses and follows HTTP_PROXY, HTTPS_PROXY and NO_PROXY without it (AGENT_MANAGER_OAUTH_ALLOW_PRIVATE_URLS)")
	f.StringVar(&o.googleClientID, "google-client-id", envOr("GOOGLE_CLIENT_ID", ""), "Deprecated: set OAUTH_GOOGLE_CLIENT_ID (GOOGLE_CLIENT_ID)")
	f.StringVar(&o.googleClientSecret, "google-client-secret", envOr("GOOGLE_CLIENT_SECRET", ""), "Deprecated: set OAUTH_GOOGLE_CLIENT_SECRET or OAUTH_GOOGLE_CLIENT_SECRET_FILE (GOOGLE_CLIENT_SECRET)")
	f.StringVar(&o.oauthTrustedAudiences, "oauth-trusted-audiences", envOr("OAUTH_TRUSTED_AUDIENCES", ""), "Deprecated flag: set OAUTH_TRUSTED_AUDIENCES, the comma-separated OAuth client IDs whose IdP id_tokens are accepted as bearer tokens")
	f.BoolVar(&o.ssoAllowPrivateIPs, "sso-allow-private-ips", envBool("SSO_ALLOW_PRIVATE_IPS", false), "Deprecated, no effect: the issuer host of the configured provider may resolve to a private address for its JWKS without it; list any other JWKS host in --sso-allow-private-ip-jwks-hosts (SSO_ALLOW_PRIVATE_IPS)")
	f.StringVar(&o.ssoAllowPrivateIPJWKSHosts, "sso-allow-private-ip-jwks-hosts", envOr("SSO_ALLOW_PRIVATE_IP_JWKS_HOSTS", ""), "Deprecated: set OAUTH_ALLOW_PRIVATE_IP_JWKS_HOSTS (SSO_ALLOW_PRIVATE_IP_JWKS_HOSTS)")
	f.BoolVar(&o.allowPublicClientRegistration, "allow-public-client-registration", envBool("AGENT_MANAGER_OAUTH_ALLOW_PUBLIC_REGISTRATION", false), "Deprecated: set OAUTH_ALLOW_PUBLIC_CLIENT_REGISTRATION (AGENT_MANAGER_OAUTH_ALLOW_PUBLIC_REGISTRATION)")
	f.BoolVar(&o.downstreamOAuth, "downstream-oauth", envBool("AGENT_MANAGER_DOWNSTREAM_OAUTH", false), "Call the Kubernetes API as the caller, with the caller's IdP token, for everything a request does — the ServiceAccount holds no permissions (the chart renders none) and nothing runs without a caller. Needs --enable-oauth and an apiserver that trusts the IdP (AGENT_MANAGER_DOWNSTREAM_OAUTH)")
	f.StringVar(&o.githubAPIURL, "github-api-url", envOr("AGENT_MANAGER_GITHUB_API_URL", server.DefaultGitHubAPIURL), "GitHub REST API base URL for GET /user and commit mode (AGENT_MANAGER_GITHUB_API_URL)")
	f.StringVar(&o.githubExchangeEndpoint, "github-token-exchange-endpoint", envOr("AGENT_MANAGER_GITHUB_TOKEN_EXCHANGE_ENDPOINT", ""), "RFC 8693 endpoint for obtaining the manager App user grant (AGENT_MANAGER_GITHUB_TOKEN_EXCHANGE_ENDPOINT)")
	f.StringVar(&o.githubExchangeClient, "github-token-exchange-client-id", envOr("AGENT_MANAGER_GITHUB_TOKEN_EXCHANGE_CLIENT_ID", ""), "Confidential token exchange client ID; empty reads --github-token-exchange-client-id-file (AGENT_MANAGER_GITHUB_TOKEN_EXCHANGE_CLIENT_ID)")
	f.StringVar(&o.githubExchangeClientFile, "github-token-exchange-client-id-file", envOr("AGENT_MANAGER_GITHUB_TOKEN_EXCHANGE_CLIENT_ID_FILE", ""), "Mounted confidential client ID file, read at startup when --github-token-exchange-client-id is empty (AGENT_MANAGER_GITHUB_TOKEN_EXCHANGE_CLIENT_ID_FILE)")
	f.StringVar(&o.githubExchangeSecretFile, "github-token-exchange-client-secret-file", envOr("AGENT_MANAGER_GITHUB_TOKEN_EXCHANGE_CLIENT_SECRET_FILE", ""), "Mounted confidential client secret file (AGENT_MANAGER_GITHUB_TOKEN_EXCHANGE_CLIENT_SECRET_FILE)")
	f.StringVar(&o.githubExchangeAudience, "github-token-exchange-audience", envOr("AGENT_MANAGER_GITHUB_TOKEN_EXCHANGE_AUDIENCE", ""), "RFC 8693 audience of the manager App user grant, also the App named in grant_required answers (AGENT_MANAGER_GITHUB_TOKEN_EXCHANGE_AUDIENCE)")
	f.StringVar(&o.githubExchangeCAFile, "github-token-exchange-ca-file", envOr("AGENT_MANAGER_GITHUB_TOKEN_EXCHANGE_CA_FILE", ""), "Additional CA bundle for token exchange (AGENT_MANAGER_GITHUB_TOKEN_EXCHANGE_CA_FILE)")
	f.StringVar(&o.credentialAPIURL, "credential-api-url", envOr("AGENT_MANAGER_CREDENTIAL_API_URL", ""), "Base URL of credential-api's manager API, normally its in-cluster Service, where a person enters the credential of a model, connector or egress policy; empty: such a write is refused. Needs --credential-api-token-file (AGENT_MANAGER_CREDENTIAL_API_URL)")
	f.StringVar(&o.credentialAPITokenFile, "credential-api-token-file", envOr("AGENT_MANAGER_CREDENTIAL_API_TOKEN_FILE", ""), "Projected ServiceAccount token for credential-api's audience, read on every call (AGENT_MANAGER_CREDENTIAL_API_TOKEN_FILE)")
	f.StringVar(&o.platformModelsPath, "platform-models-path", envOr("AGENT_MANAGER_PLATFORM_MODELS_PATH", ""), "Trusted repository-relative directory for installation model commits in the configured organizations repository (AGENT_MANAGER_PLATFORM_MODELS_PATH)")
	o.principals.addFlags(cmd)
	o.connectors.addFlags(cmd)
	return cmd
}

func warnDeprecatedOAuthOptions(o *serveOptions, log *slog.Logger) {
	if o.dexAllowPrivateIP {
		log.Warn("--allow-private-oauth-urls (AGENT_MANAGER_OAUTH_ALLOW_PRIVATE_URLS) has no effect and will be removed: the Dex client reaches private addresses and follows HTTP_PROXY, HTTPS_PROXY and NO_PROXY without it")
	}
	if o.ssoAllowPrivateIPs {
		log.Warn("--sso-allow-private-ips (SSO_ALLOW_PRIVATE_IPS) has no effect and will be removed: the issuer host of the configured provider may resolve to a private address for its JWKS without it; list any other JWKS host in --sso-allow-private-ip-jwks-hosts")
	}
}

func runServe(ctx context.Context, o *serveOptions) error {
	log := slog.Default()
	warnDeprecatedOAuthOptions(o, log)
	var oauthSettings oauthconfig.Settings
	if o.oauthEnabled {
		var err error
		if oauthSettings, err = loadOAuthSettings(o, log); err != nil {
			return fmt.Errorf("oauth: %w", err)
		}
	}
	if err := validateCredentialOptions(o, oauthSettings); err != nil {
		return err
	}
	connectorsReadOnlyMessage, err := o.connectors.refusal()
	if err != nil {
		return err
	}
	principals, err := o.principals.verifier(o.oauthEnabled, oauthSettings, log)
	if err != nil {
		return err
	}
	skillsTokens, err := skillsTokenSource(o)
	if err != nil {
		return err
	}
	app, _ := skillsTokens.(*skills.App)
	if o.skillsGitAuthMint && (app == nil || o.skillsGitAuth == "") {
		return fmt.Errorf("--skills-git-auth-mint needs the skills GitHub App (--skills-github-app-id) and --skills-git-auth-secret-name: the App's installation token is written into that Secret")
	}
	if strings.HasPrefix(o.skillsGitAuth, agents.TenantCredentialPrefix) {
		log.Warn("the installation's skills credential is named "+agents.TenantCredentialPrefix+"*, the prefix of a tenant's own credentials: where it is present in an Organization's namespace, admission lets a tenant name it; rename the Secret and list the old name in --skills-git-auth-previous-secret-names", "secret", o.skillsGitAuth)
	}
	if o.kagentTarget != "" && !o.oauthEnabled {
		return fmt.Errorf("--kagent-target needs --enable-oauth: the session tools call kagent as the caller, with the caller's IdP token, and never as the ServiceAccount")
	}
	if o.musterActorBearer && o.musterBindingsURL == "" {
		return fmt.Errorf("--muster-actor-bearer needs --muster-bindings-url: a session's toolset is bound with its muster binding")
	}
	if o.musterBindingsURL != "" && o.kagentTarget == "" {
		return fmt.Errorf("--muster-bindings-url needs --kagent-target: only a session started through kagent is bound in muster")
	}
	if (o.workspacesPrefix != "" || o.toolchainsPrefix != "") && o.musterMCPURL == "" {
		return fmt.Errorf("--workspaces-tools-prefix and --toolchains-tools-prefix need --muster-mcp-url: the workspace-manager and the toolchain-manager are called through muster under their prefixes")
	}
	if o.approvalSenderTokenFile != "" && (o.musterBindingsURL == "" || o.musterMCPURL == "" || o.approvalGrantsNamespace == "") {
		return fmt.Errorf("--muster-approval-sender-token-file needs --muster-bindings-url, --muster-mcp-url and --approval-grants-namespace: approval settings are bound per session, checked against muster's filter_tools and their grants kept in agent-manager's namespace")
	}
	if o.workspacesPrefix != "" && o.musterBindingsURL == "" {
		return fmt.Errorf("--workspaces-tools-prefix needs --muster-bindings-url: a Session in a default workspace is bound in muster as any workspace Session")
	}
	if o.toolchainsPrefix != "" && o.toolchainRepo == "" {
		return fmt.Errorf("--toolchains-tools-prefix needs --toolchain-repository: it holds the toolchains a Session mounts to the toolchain-manager's list")
	}
	if o.downstreamOAuth && !o.oauthEnabled {
		return fmt.Errorf("--downstream-oauth needs --enable-oauth: without OAuth there is no caller token to present to the Kubernetes API")
	}

	// Exports only when OTEL_EXPORTER_OTLP_ENDPOINT (or OTEL_TRACES_EXPORTER)
	// is set; the W3C propagator is installed either way.
	shutdownTracing, err := tracing.Init(ctx, tracing.WithServiceName("agent-manager"), tracing.WithServiceVersion(build.Version))
	if err != nil {
		return fmt.Errorf("tracing: %w", err)
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := shutdownTracing(shutdownCtx); err != nil {
			log.Warn("flushing traces failed", "error", err)
		}
	}()
	shutdownMetrics, err := metrics.Init(ctx, metrics.WithServiceName("agent-manager"), metrics.WithServiceVersion(build.Version))
	if err != nil {
		return fmt.Errorf("metrics: %w", err)
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := shutdownMetrics(shutdownCtx); err != nil {
			log.Warn("flushing metrics failed", "error", err)
		}
	}()

	// The pod's own client: the in-cluster address and CA, and API discovery
	// at startup (what every authenticated principal may read). With
	// downstream OAuth that is all the ServiceAccount ever does — every
	// request runs with the caller's token through the caller provider.
	clients, err := kube.New(kube.Config{Kubeconfig: o.kubeconfig, Context: o.kubeContext, InCluster: o.inCluster})
	if err != nil {
		return fmt.Errorf("agent-manager needs Kubernetes access: %w", err)
	}
	var provider kube.Provider = kube.NewServiceAccountProvider(clients)
	if o.downstreamOAuth {
		provider = kube.NewCallerProvider(clients, log)
	}
	if principals != nil {
		// A principal's request runs as the ServiceAccount impersonating
		// the principal, never as a person or as the ServiceAccount itself.
		provider = kube.WithPrincipals(provider, clients)
	}

	kagentVersion := strings.TrimPrefix(o.kagentAPIVersion, agents.KagentAPIGroup+"/")
	if kagentVersion == "" || kagentVersion == "auto" {
		kagentVersion, err = kube.DiscoverVersion(clients.Discovery(), agents.KagentAPIGroup, "agents")
		if err != nil {
			log.Warn("kagent API discovery failed, using default", "default", agents.DefaultKagentAPIVersion, "error", err)
			kagentVersion = agents.DefaultKagentAPIVersion
		}
	}
	helmReleaseAPI := discoverGroupVersion(o.helmReleaseAPI, clients, "helm.toolkit.fluxcd.io", "helmreleases", agents.DefaultHelmReleaseAPIVersion, log)
	ociRepositoryAPI := discoverGroupVersion(o.ociRepositoryAPI, clients, "source.toolkit.fluxcd.io", "ocirepositories", agents.DefaultOCIRepositoryAPIVersion, log)

	resolver, err := chart.NewResolver(o.chartOCIURL, o.chartSemver, o.chartRefresh, nil, log, chart.WithSemverFilter(o.chartSemverFilter), chart.WithPrivateRegistry(o.chartRegistry))
	if err != nil {
		return err
	}

	// The tag rule of agents and skills is the embedded chart's: nil when it
	// takes no tags.
	tagRule := chart.EmbeddedSchema().Tags

	// Skills are pinned before they are written: a branch or tag to its head
	// commit, an image tag to its digest — through skill-manager when it is
	// configured, else in process through the GitHub API (deprecated).
	var (
		discoverer   *skills.Discoverer
		pinner       agents.SkillPinner
		skillManager agents.SkillCatalog
	)
	if o.skillManagerURL != "" {
		client, err := skillmanager.New(skillmanager.Config{URL: o.skillManagerURL})
		if err != nil {
			return fmt.Errorf("--skill-manager-url: %w", err)
		}
		pinner, skillManager = client, client
		if !o.oauthEnabled {
			// No caller token to forward, and never the service token: as
			// the service a caller would skip skill-manager's read check.
			log.Warn("--skill-manager-url without --enable-oauth: skill-manager is called with no bearer, which only a skill-manager without OAuth accepts", "skillManager", o.skillManagerURL)
		}
	} else {
		pinner = agents.InProcessPinner(skills.NewResolver(o.skillsGitHubAPI, skillsTokens, nil, nil))
		if repos := splitList(o.skillsRepositories); len(repos) > 0 {
			discoverer = skills.New(skills.Config{Repositories: repos, APIURL: o.skillsGitHubAPI, Tokens: skillsTokens, CacheTTL: o.skillsCacheTTL, Tags: tagRule}, log)
		}
	}

	// What agent-manager does without a caller, each with the
	// ServiceAccount's narrow permission: the boot Secret of private git
	// skills, and the default agent's model (--default-model-agent).
	sharedSources, sharedRepos, err := sharedSkillsRepositories(o.sharedSkillsSecret, o.sharedSkillsRepos)
	if err != nil {
		return err
	}
	if ns := o.sourceAdmissionNamespace; ns != "" && (o.sharedSkillsSecret == "" || ns == o.evidenceNamespace() || ns == o.approvalGrantsNamespace) {
		return fmt.Errorf("--source-admission-namespace needs shared skills and a dedicated protected namespace separate from grants and evidence")
	}
	var sharedTokens *skills.ScopedApp
	if o.sharedSkillsSecret != "" {
		if o.sharedSkillsSecret != skills.SharedSecretName {
			return fmt.Errorf("--skills-shared-secret-name must be %s: the platform reserves this name", skills.SharedSecretName)
		}
		if o.sharedSkillsRevision < 1 {
			return fmt.Errorf("--skills-shared-secret-name needs a positive --skills-shared-revision")
		}
		if app == nil {
			return fmt.Errorf("--skills-shared-secret-name needs the skills GitHub App (--skills-github-app-id): the shared skills credential is one of its installation tokens")
		}
		if !o.multiTenant {
			return fmt.Errorf("--skills-shared-secret-name needs --multi-tenant: the shared skills credential is kept in the organization namespaces")
		}
		if o.evidenceNamespace() == "" {
			return fmt.Errorf("--skills-shared-secret-name needs --source-evidence-namespace (or --approval-grants-namespace): private source evidence is kept in a protected namespace")
		}
		if o.sharedSkillsSecret == o.skillsGitAuth || slices.Contains(splitList(o.skillsGitAuthPrev), o.sharedSkillsSecret) || strings.HasPrefix(o.sharedSkillsSecret, agents.TenantCredentialPrefix) {
			return fmt.Errorf("--skills-shared-secret-name %q must differ from the installation's skills credential and carry no %s prefix", o.sharedSkillsSecret, agents.TenantCredentialPrefix)
		}
		if sharedTokens, err = app.Scoped(sharedRepos); err != nil {
			return err
		}
	}
	var bootSecret *skills.BootSecret
	if o.skillsGitAuthMint {
		bootSecret = skills.NewBootSecret(app, clients.Typed(), o.skillsGitAuth, splitList(o.skillsGitAuthPrev), agents.ManagedNamespaces(o.kagentNamespace, splitList(o.managedNamespaces)), log)
	}

	gitHosts, err := o.gitHosts(clients.Typed(), log)
	if err != nil {
		return fmt.Errorf("--skills-git-hosts: %w", err)
	}

	harnessEgress, err := parseHarnessEgress(o.harnessEgress)
	if err != nil {
		return err
	}
	toolchains, err := toolchainSource(o.toolchainRepo, o.toolchainRegCfg)
	if err != nil {
		return err
	}
	if toolchains != nil && o.kagentTarget == "" {
		return fmt.Errorf("--toolchain-repository needs --kagent-target: toolchains are mounted into sessions started through kagent")
	}

	// The agent chart's source as agent-manager creates it; an existing one
	// follows a changed range on start.
	sourceCompose := agents.ComposeConfig{ChartOCIURL: o.chartOCIURL, ChartName: resolver.Name(), ChartSemver: o.chartSemver, ChartSemverFilter: o.chartSemverFilter,
		OCIRepositoryInterval: o.ociRepositoryInterval, OCIRepositoryAPIVersion: ociRepositoryAPI}
	migrate.ConvergeSources(ctx, clients.Dynamic(), agents.ManagedNamespaces(o.kagentNamespace, splitList(o.managedNamespaces)), sourceCompose, log)

	var sessions agents.SessionClient
	if o.kagentTarget != "" {
		client, err := kagent.Dial(o.kagentTarget)
		if err != nil {
			return fmt.Errorf("--kagent-target: %w", err)
		}
		defer func() { _ = client.Close() }()
		sessions = client
	}

	// The organization namespaces, found by label with the ServiceAccount's
	// read of namespaces: the one thing besides discovery the ServiceAccount
	// reads for a request. What the caller may do there is asked as the
	// caller.
	var orgNamespaces *organizations.Namespaces
	var orgs *organizations.Service
	var resolveGitHub func(context.Context) (*agents.GitHubUserAccessToken, error)
	if o.githubExchangeEndpoint != "" {
		subjectIssuer, err := githubSubjectIssuer(oauthSettings)
		if err != nil {
			return err
		}
		resolveGitHub, err = server.NewGitHubExchange(server.GitHubExchangeConfig{TokenEndpoint: o.githubExchangeEndpoint, ClientID: o.githubExchangeClient, ClientIDFile: o.githubExchangeClientFile, ClientSecretFile: o.githubExchangeSecretFile, Audience: o.githubExchangeAudience, CAFile: o.githubExchangeCAFile, APIURL: o.githubAPIURL, SubjectIssuer: subjectIssuer, Logger: log})
		if err != nil {
			return err
		}
	}
	if organizationToolsEnabled(o) {
		if o.multiTenant && !o.downstreamOAuth {
			return fmt.Errorf("--multi-tenant needs --downstream-oauth: a request in an organization namespace, and every organization tool, runs as the caller")
		}
		var orgsCommit *organizations.CommitConfig
		if o.orgsRepository != "" {
			if orgsCommit, err = organizations.NewCommitConfig(gitHubRemote(resolveGitHub != nil, o.githubAPIURL), o.orgsRepository, o.orgsBranch, o.orgsObjectsPath, o.orgsContentPrefix); err != nil {
				return fmt.Errorf("--organizations-repository: %w", err)
			}
			orgsCommit.User = resolveGitHub
			orgsCommit.PlatformModelsPath = o.platformModelsPath
		}
		var credentialAPI *credentialclient.Client
		if o.credentialAPIURL != "" {
			if credentialAPI, err = credentialclient.New(o.credentialAPIURL, credentialclient.TokenFile(o.credentialAPITokenFile), nil); err != nil {
				return fmt.Errorf("--credential-api-url: %w", err)
			}
		}
		if o.multiTenant {
			orgNamespaces = organizations.NewNamespaces(clients.Typed(), clients.Dynamic(), o.kagentNamespace)
		}
		orgs = organizations.New(provider, organizations.Config{
			PlatformNamespace:     o.kagentNamespace,
			Namespaces:            orgNamespaces,
			KagentAPIVersion:      kagentVersion,
			HelmReleaseAPIVersion: helmReleaseAPI,
			Commit:                orgsCommit,
			CredentialAPI:         credentialAPI,
			Sessions:              sessions,
			// The organization's own Kustomization, which its members may
			// not read, read with the ServiceAccount where the platform
			// grants it, as for the agent tools.
			KustomizationReader: clients.Dynamic(),
			FluxNamespace:       o.orgsFluxNamespace,
		}, log)
	} else if o.orgsRepository != "" {
		return fmt.Errorf("--organizations-repository needs --multi-tenant or --credential-api-url: it is where the organization and installation model tools commit")
	}

	var bindings agents.SessionBinder
	if o.musterBindingsURL != "" {
		client, err := muster.New(o.musterBindingsURL, nil)
		if err != nil {
			return fmt.Errorf("--muster-bindings-url: %w", err)
		}
		if client, err = client.WithCAFile(o.musterBindingsCAFile); err != nil {
			return fmt.Errorf("--muster-bindings-ca-file: %w", err)
		}
		bindings = client.WithSenderTokenFile(o.approvalSenderTokenFile)
	}
	// Tool approval per agent: muster's filter_tools says whether an Allow
	// is over a connector's Ask; grants are kept with the ServiceAccount in
	// agent-manager's own namespace, which also reads first, for a Session
	// binding, the objects that carry an agent's approval settings; the
	// starter reads what it may not.
	var approvals agents.ApprovalReporter
	if o.musterMCPURL != "" {
		client, err := mustermcp.NewMeta(o.musterMCPURL, build.Version)
		if err != nil {
			return fmt.Errorf("--muster-mcp-url: %w", err)
		}
		approvals = musterapproval.New(client)
	}
	var grants approvalgrants.Store
	if o.approvalGrantsNamespace != "" {
		grants = approvalgrants.NewConfigMapStore(clients.Typed().CoreV1().ConfigMaps(o.approvalGrantsNamespace)).WithLogger(log)
	}
	platformAgents, err := agents.ParsePlatformAgents(o.approvalPlatformAgents)
	if err != nil {
		return fmt.Errorf("--approval-platform-agents: %w", err)
	}
	platformReleases, err := agents.ParsePlatformReleases(o.approvalPlatformReleases)
	if err != nil {
		return fmt.Errorf("--approval-platform-releases: %w", err)
	}
	var approvalReader kube.Client
	if o.approvalSenderTokenFile != "" {
		approvalReader = clients
	}
	var workspaceManager agents.WorkspaceAuthorizer
	if o.workspacesPrefix != "" {
		client, err := workspaces.New(o.musterMCPURL, o.workspacesPrefix, build.Version)
		if err != nil {
			return fmt.Errorf("--muster-mcp-url: %w", err)
		}
		workspaceManager = client
	}
	var toolchainCatalog agents.ToolchainCatalog
	if o.toolchainsPrefix != "" {
		client, err := toolchainmanager.New(o.musterMCPURL, o.toolchainsPrefix, build.Version)
		if err != nil {
			return fmt.Errorf("--toolchains-tools-prefix: %w", err)
		}
		toolchainCatalog = client
	}

	var sharedSecret *skills.SharedSecret
	// With the shared credential, every private source is checked with the
	// runtime App too, and a successful preflight's evidence is kept beside
	// the approval grants. Neither widens the credential's scope.
	var (
		sourceRuntime  agents.RuntimeSourceChecker
		sourceEvidence *sourceevidence.ConfigMapStore
		orgIdentity    func(context.Context, string) (sourceevidence.Organization, error)
	)
	if sharedTokens != nil {
		sharedSecret = skills.NewSharedSecret(sharedTokens, clients.Typed(), o.sharedSkillsSecret, o.sharedSkillsRevision, orgNamespaces.Names, log)
		sourceRuntime = skills.NewRuntimeAccess(o.skillsGitHubAPI, app, nil)
		orgIdentity = organizationIdentity(orgNamespaces)
		sourceEvidence = sourceevidence.NewConfigMapStore(clients.Typed().CoreV1().ConfigMaps(o.evidenceNamespace()))
		if o.sourceAdmissionNamespace != "" {
			sourceEvidence.WithParameters(clients.Typed().CoreV1().ConfigMaps(o.sourceAdmissionNamespace))
		}
	}
	svc := agents.New(provider, resolver, discoverer, pinner, agents.Config{
		Tags:              tagRule,
		DefaultNamespace:  o.kagentNamespace,
		ManagedNamespaces: splitList(o.managedNamespaces),
		Compose: agents.ComposeConfig{
			ChartOCIURL:                      o.chartOCIURL,
			ChartName:                        resolver.Name(),
			ChartSemver:                      o.chartSemver,
			ChartSemverFilter:                o.chartSemverFilter,
			HelmReleaseInterval:              o.helmReleaseInterval,
			OCIRepositoryInterval:            o.ociRepositoryInterval,
			ServiceAccountName:               o.helmReleaseSA,
			HelmReleaseAPIVersion:            helmReleaseAPI,
			OCIRepositoryAPIVersion:          ociRepositoryAPI,
			MusterURL:                        o.musterURL,
			MusterResourceIdentifier:         o.musterResourceIdentifier,
			TargetMusterURL:                  o.targetMusterURL,
			HarnessName:                      o.harnessName,
			SkillsGitAuthSecretName:          o.skillsGitAuth,
			SkillsGitAuthPreviousSecretNames: splitList(o.skillsGitAuthPrev),
			SharedSkillsSecretName:           o.sharedSkillsSecret,
			SharedSkillsSources:              sharedSources,
			SkillsGitAuthHostSecrets:         gitHosts.SecretNames(),
		},
		SkillsBootSecret:     bootSecret,
		GitHosts:             gitHosts,
		SharedSkillsSecret:   sharedSecret,
		SharedSkillsPublic:   sharedSkillsPublic(o.skillsGitHubAPI, sharedTokens != nil, app),
		SourceRuntime:        sourceRuntime,
		SourceEvidence:       sourceEvidenceOrNil(sourceEvidence),
		OrganizationIdentity: orgIdentity,
		KagentAPIVersion:     kagentVersion,
		Version:              build.Version,
		GitHub:               gitHubRemote(resolveGitHub != nil, o.githubAPIURL),
		GitHubUser:           resolveGitHub,
		Sessions:             sessions,
		Bindings:             bindings,
		Workspaces:           workspaceManager,
		ToolchainCatalog:     toolchainCatalog,
		ToolsetBound:         o.musterActorBearer,
		HarnessEgress:        harnessEgress,
		Toolchains:           toolchains,
		Tenants:              tenantSetOrNil(orgNamespaces),
		SkillManager:         skillManager,
		Installation:         o.installation,
		Approvals:            approvals,
		Grants:               grants,
		ApprovalReader:       approvalReader,
		PlatformAgents:       platformAgents,
		PlatformReleases:     platformReleases,
		ReleaseNamespaces:    splitList(o.approvalReleaseNamespaces),
		// Every listing reports the default agent: read it once per
		// caller and quarter minute, not per call.
		DefaultAgentTTL: 15 * time.Second,
		// An organization's first agent in commit mode goes where the
		// organization tools commit its contents.
		OrganizationContent: organizationContentOrNil(orgs),
		// The organization's own Kustomization, which its members may not
		// read, read with the ServiceAccount where the platform grants it,
		// and only in the organizations' Flux namespace once it is named.
		KustomizationReader:        clients.Dynamic(),
		OrganizationsFluxNamespace: o.orgsFluxNamespace,
	}, log)

	srvCfg := server.Config{Addr: o.listen, MCPEnabled: o.mcpEnabled, MCPPath: o.mcpPath, Origins: httpx.OriginPolicyFromEnv()}
	if o.oauthEnabled {
		srvCfg.OAuth = &server.OAuthConfig{Settings: oauthSettings, DownstreamOAuth: o.downstreamOAuth}
	}
	srvCfg.Organizations = orgs
	srvCfg.Principals = principals
	mcpOptions := []api.Option{api.WithOrganizations(orgs), api.WithLifecycle(ctx)}
	if principals != nil {
		mcpOptions = append(mcpOptions, api.WithPrincipalTools(principals.Tools()))
	}
	if connectorsReadOnlyMessage != "" {
		mcpOptions = append(mcpOptions, api.WithConnectorsReadOnly(connectorsReadOnlyMessage))
	}
	elicitor, err := urlElicitor(log)
	if err != nil {
		return err
	}
	if elicitor != nil {
		mcpOptions = append(mcpOptions, api.WithURLElicitor(elicitor, log))
	} else {
		log.Warn("OAUTH_ENCRYPTION_KEY is not set: credential writes that wait for a value fail, and URL interactions requested by muster are answered as tool errors")
	}
	mcpSrv := api.NewMCPServer(svc, build.Version, mcpOptions...)
	if principals != nil {
		if err := api.CheckPrincipalTools(mcpSrv, principals.Tools()); err != nil {
			return fmt.Errorf("--principal-tools: %w", err)
		}
	}
	srv, err := server.New(srvCfg, svc, mcpSrv, log)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	info := svc.Info(ctx)
	log.Info("agent-manager starting", "version", build.Version, "commit", build.Commit, "listen", o.listen, "rest", api.Prefix, "mcp", o.mcpPath, "mcpEnabled", o.mcpEnabled,
		"oauth", o.oauthEnabled, "downstreamOAuth", o.downstreamOAuth, "commit", info.Capabilities["commit"], "identity", info.Identity,
		"namespaces", svc.Managed(ctx), "multiTenant", o.multiTenant, "chart", o.chartOCIURL, "chartSemver", o.chartSemver, "chartVersion", info.Chart.LatestVersion, "schemaSource", info.Chart.SchemaSource,
		"kagentAPI", kagentVersion, "harness", info.Harness.Name, "musterURL", info.Muster.URL, "helmReleaseAPI", helmReleaseAPI, "ociRepositoryAPI", ociRepositoryAPI, "skillsRepositories", info.SkillsRepositories, "skillManager", info.SkillManager, "skillsGitHubApp", o.skillsAppID, "skillsGitAuthSecretName", o.skillsGitAuth, "kagentTarget", o.kagentTarget, "defaultModelAgent", o.defaultModelAgent)

	// Grant drops an earlier run could not get to muster: sent once at
	// start, with the sender token alone (session_sync.go).
	svc.Start(ctx)

	if bootSecret != nil {
		go bootSecret.Run(ctx)
	}
	if sharedSecret != nil {
		go sharedSecret.Run(ctx)
	}
	if sourceEvidence != nil {
		go sourceEvidence.Run(ctx, log)
	}
	if o.defaultModelAgent != "" {
		go agents.NewDefaultModelFollower(clients.Dynamic(), kagentVersion, o.kagentNamespace, o.defaultModelAgent, log).Run(ctx)
	}
	return srv.Run(ctx)
}

// discoverGroupVersion resolves "auto" against the API server, else validates
// the given group/version string.
func discoverGroupVersion(flag string, clients kube.Client, group, resource, def string, log *slog.Logger) string {
	if flag != "" && flag != "auto" {
		if !strings.HasPrefix(flag, group+"/") {
			return group + "/" + flag
		}
		return flag
	}
	v, err := kube.DiscoverVersion(clients.Discovery(), group, resource)
	if err != nil {
		log.Warn("Flux API discovery failed, using default", "group", group, "default", def, "error", err)
		return def
	}
	return group + "/" + v
}

// parseHarnessEgress reads --harness-egress: origins by Harness name. The
// lists reach the agents on those Harnesses, whose dry-run judges them.
func parseHarnessEgress(raw string) (map[string][]string, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var out map[string][]string
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, fmt.Errorf("--harness-egress: a JSON object of origin lists by Harness name: %w", err)
	}
	return out, nil
}

// chartRegistryFlags are the CA and the credentials of the agent chart's
// registry, the same for serve and migrate.
func chartRegistryFlags(cmd *cobra.Command, files *oci.PrivateRegistryFiles) {
	f := cmd.Flags()
	f.StringVar(&files.DockerConfig, "agent-chart-registry-config", envOr("AGENT_CHART_REGISTRY_CONFIG", ""), "A Docker config file, the .dockerconfigjson of a kubernetes.io/dockerconfigjson Secret, with the credentials of --agent-chart-oci-url's registry, sent to that host only. Read at every registry read; empty reads anonymously (AGENT_CHART_REGISTRY_CONFIG)")
	f.StringVar(&files.CA, "agent-chart-registry-ca-file", envOr("AGENT_CHART_REGISTRY_CA_FILE", ""), "A PEM bundle the certificate of --agent-chart-oci-url's registry chains to, trusted for that host only, beside the system's CAs. Read at every registry read (AGENT_CHART_REGISTRY_CA_FILE)")
}

// toolchainSource reads --toolchain-repository, <registry>/<path>, and the
// registry credentials of --toolchain-registry-config; nil for none.
func toolchainSource(raw, registryConfig string) (*agents.ToolchainSource, error) {
	if strings.TrimSpace(raw) == "" {
		if registryConfig != "" {
			return nil, fmt.Errorf("--toolchain-registry-config needs --toolchain-repository: it holds the credentials toolchains are read with")
		}
		return nil, nil
	}
	ref, err := oci.ParseImageReference(raw)
	if err != nil {
		return nil, fmt.Errorf("--toolchain-repository: %w", err)
	}
	if ref.Tag != "" || ref.Digest != "" {
		return nil, fmt.Errorf("--toolchain-repository %q: a repository, without a tag or digest: the version is each session's", raw)
	}
	creds, err := toolchainRegistryCredentials(registryConfig)
	if err != nil {
		return nil, err
	}
	registryHTTP := &http.Client{
		Timeout: 60 * time.Second,
		Transport: otelhttp.NewTransport(http.DefaultTransport,
			otelhttp.WithPropagators(propagation.NewCompositeTextMapPropagator())),
	}
	return &agents.ToolchainSource{Repository: ref.Reference, Registry: oci.NewRegistry(registryHTTP).WithCredentials(creds)}, nil
}

// toolchainRegistryCredentials reads --toolchain-registry-config; none when
// it is empty or names no file, an optional Secret not created.
func toolchainRegistryCredentials(path string) (map[string]oci.Basic, error) {
	if path == "" {
		return nil, nil
	}
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	creds, err := oci.LoadDockerConfig(path)
	if err != nil {
		return nil, fmt.Errorf("--toolchain-registry-config: %w", err)
	}
	return creds, nil
}

// tenantSetOrNil keeps a nil finder a nil interface.
func tenantSetOrNil(r *organizations.Namespaces) agents.TenantSet {
	if r == nil {
		return nil
	}
	return r
}

// sharedSkillsPublic checks whether a skill source is public, fresh on every
// write: with the runtime skills App's token where the shared credential is
// on (the App's rate limit, not the anonymous one), anonymously otherwise.
func sharedSkillsPublic(apiURL string, shared bool, app *skills.App) agents.PublicSourceChecker {
	if shared && app != nil {
		return skills.PublicChecker{Resolver: skills.NewResolver(apiURL, app, nil, nil)}
	}
	return skills.PublicChecker{Resolver: skills.NewResolver(apiURL, skills.StaticToken(""), nil, nil)}
}

// evidenceNamespace is where private source evidence is kept.
func (o *serveOptions) evidenceNamespace() string {
	return cmp.Or(o.sourceEvidenceNamespace, o.approvalGrantsNamespace)
}

// sourceEvidenceOrNil keeps a nil store a nil interface.
func sourceEvidenceOrNil(s *sourceevidence.ConfigMapStore) agents.SourceEvidenceStore {
	if s == nil {
		return nil
	}
	return s
}

// organizationIdentity names the Organization of an organization namespace
// and its UID, from the live namespace and the live Organization, read with
// the ServiceAccount. A namespace whose UID label names another incarnation
// of the Organization is refused.
func organizationIdentity(r *organizations.Namespaces) func(context.Context, string) (sourceevidence.Organization, error) {
	if r == nil {
		return nil
	}
	return func(ctx context.Context, ns string) (sourceevidence.Organization, error) {
		return liveOrganization(ctx, r, ns)
	}
}

// organizationReader is what liveOrganization reads.
type organizationReader interface {
	Get(ctx context.Context, name string) (organizations.Namespace, bool, error)
	Organization(ctx context.Context, name string) (*orgv1alpha1.Organization, bool, error)
}

func liveOrganization(ctx context.Context, r organizationReader, ns string) (sourceevidence.Organization, error) {
	live, ok, err := r.Get(ctx, ns)
	if err != nil {
		return sourceevidence.Organization{}, err
	}
	if !ok || live.Organization == "" {
		return sourceevidence.Organization{}, fmt.Errorf("namespace %s names no organization", ns)
	}
	org, ok, err := r.Organization(ctx, live.Organization)
	if err != nil {
		return sourceevidence.Organization{}, err
	}
	if !ok {
		return sourceevidence.Organization{}, fmt.Errorf("organization %s does not exist", live.Organization)
	}
	if live.OrganizationUID != "" && live.OrganizationUID != string(org.UID) {
		return sourceevidence.Organization{}, fmt.Errorf("namespace %s belongs to an earlier organization %s", ns, live.Organization)
	}
	return sourceevidence.Organization{Name: live.Organization, UID: string(org.UID), Namespace: ns}, nil
}

// organizationContentOrNil is the content path finder of the organization
// tools, nil without them.
func organizationContentOrNil(orgs *organizations.Service) func(context.Context, string) (agents.OrganizationNamespace, bool, error) {
	if orgs == nil {
		return nil
	}
	return orgs.ContentLocation
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func envOr(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return def
}

func envBool(key string, def bool) bool {
	v, ok := os.LookupEnv(key)
	if !ok || v == "" {
		return def
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return def
	}
	return b
}

func envDuration(key string, def time.Duration) time.Duration {
	v, ok := os.LookupEnv(key)
	if !ok || v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return def
	}
	return d
}

func gitHubRemote(enabled bool, apiURL string) agents.RemoteFor {
	if !enabled {
		return nil
	}
	return func(token string) (agents.GitHubRemote, error) {
		var opts []forgegithub.Option
		if apiURL != server.DefaultGitHubAPIURL {
			opts = append(opts, forgegithub.WithBaseURL(apiURL))
		}
		remote, err := forgegithub.New(token, opts...)
		if err != nil {
			return nil, err
		}
		return withTestMerge(remote, apiURL, token), nil
	}
}

// organizationToolsEnabled reports whether the organization and model tools
// are served: in organization namespaces with --multi-tenant, in the kagent
// namespace with credential-api.
func organizationToolsEnabled(options *serveOptions) bool {
	return options.multiTenant || options.credentialAPIURL != ""
}

func validateCredentialOptions(options *serveOptions, settings oauthconfig.Settings) error {
	if options.credentialAPIURL != "" {
		if options.credentialAPITokenFile == "" {
			return errors.New("--credential-api-url requires --credential-api-token-file, the projected ServiceAccount token for credential-api's audience")
		}
		if !options.oauthEnabled || !options.downstreamOAuth {
			return errors.New("--credential-api-url requires OAuth and downstream OAuth: the person who enters a credential is the caller")
		}
	}
	if options.githubExchangeEndpoint != "" {
		if !options.oauthEnabled || !options.downstreamOAuth {
			return errors.New("GitHub token exchange requires OAuth and downstream OAuth")
		}
		subjectIssuer, err := githubSubjectIssuer(settings)
		if err != nil {
			return err
		}
		return (server.GitHubExchangeConfig{TokenEndpoint: options.githubExchangeEndpoint, ClientID: options.githubExchangeClient, ClientIDFile: options.githubExchangeClientFile, ClientSecretFile: options.githubExchangeSecretFile, Audience: options.githubExchangeAudience, CAFile: options.githubExchangeCAFile, APIURL: options.githubAPIURL, SubjectIssuer: subjectIssuer}).Validate()
	}
	if options.githubExchangeClient != "" || options.githubExchangeClientFile != "" || options.githubExchangeSecretFile != "" || options.githubExchangeAudience != "" || options.githubExchangeCAFile != "" {
		return errors.New("GitHub token exchange options require --github-token-exchange-endpoint")
	}
	return nil
}

func githubSubjectIssuer(settings oauthconfig.Settings) (string, error) {
	if settings.Dex != nil && settings.Dex.IssuerURL != "" {
		return settings.Dex.IssuerURL, nil
	}
	if settings.Google == nil {
		issuer := ""
		for _, trusted := range settings.TrustedIssuers {
			if !trusted.OpenIDProvider {
				continue
			}
			if issuer != "" {
				return "", errors.New("GitHub token exchange requires exactly one trusted openIDProvider")
			}
			issuer = trusted.Issuer
		}
		if issuer != "" {
			return issuer, nil
		}
	}
	return "", errors.New("GitHub token exchange requires a Dex upstream or exactly one trusted openIDProvider in resource-server-only mode")
}

// skillsTokenSource is what skills are read with: the skills GitHub App's
// installation tokens, a static token, or nothing (anonymous).
func skillsTokenSource(o *serveOptions) (skills.TokenSource, error) {
	if o.skillsAppID == "" && o.skillsAppInstall == "" && o.skillsAppKeyFile == "" {
		return skills.StaticToken(o.skillsToken), nil
	}
	if o.skillsToken != "" {
		return nil, fmt.Errorf("--skills-github-app-id and --skills-github-token (GITHUB_TOKEN) are mutually exclusive: skills are read with one credential")
	}
	key, err := os.ReadFile(o.skillsAppKeyFile)
	if err != nil {
		return nil, fmt.Errorf("--skills-github-app-private-key-file: %w", err)
	}
	return skills.NewApp(o.skillsGitHubAPI, o.skillsAppID, o.skillsAppInstall, key, nil)
}

// urlElicitor asks a tool's caller to open URLs (credential-api's pages and
// the URL interactions muster requests) with requestState sealed by a key
// mcp-oauth derives from OAUTH_ENCRYPTION_KEY, or by the deprecated
// OAUTH_REQUEST_STATE_KEY when that is set (each also as _FILE); nil when
// neither is set.
func urlElicitor(log *slog.Logger) (*api.URLElicitor, error) {
	sealer, err := oauthconfig.NewRequestStateSealerFromEnv()
	if err != nil {
		return nil, fmt.Errorf("request state key: %w", err)
	}
	if sealer == nil {
		return nil, nil
	}
	return urlelicitationmcpgo.New(sealer, urlelicitationmcpgo.WithLogger(log))
}

// sharedSkillsRepositories reads --skills-shared-repositories: the sources
// as composition compares them (agents.NormalizeSkillSourceURL) and the
// repository names the App's scoped token takes, all of one account.
func sharedSkillsRepositories(secret, list string) (sources, names []string, err error) {
	urls := splitList(list)
	if secret == "" {
		if len(urls) > 0 {
			return nil, nil, fmt.Errorf("--skills-shared-repositories needs --skills-shared-secret-name")
		}
		return nil, nil, nil
	}
	if len(urls) == 0 {
		return nil, nil, fmt.Errorf("--skills-shared-secret-name needs --skills-shared-repositories: the shared skills credential reads only listed repositories")
	}
	owner := ""
	for _, raw := range urls {
		u := agents.NormalizeSkillSourceURL(raw)
		rest, ok := strings.CutPrefix(u, "https://github.com/")
		parts := strings.Split(rest, "/")
		if !ok || len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			return nil, nil, fmt.Errorf("--skills-shared-repositories: %q is not https://github.com/<owner>/<repository>", raw)
		}
		if owner != "" && parts[0] != owner {
			return nil, nil, fmt.Errorf("--skills-shared-repositories: %q is not of %s: one installation token reads the repositories of one account", raw, owner)
		}
		owner = parts[0]
		if !slices.Contains(sources, u) {
			sources = append(sources, u)
			names = append(names, parts[1])
		}
	}
	if len(names) > 500 {
		return nil, nil, fmt.Errorf("--skills-shared-repositories accepts at most 500 repositories")
	}
	return sources, names, nil
}
