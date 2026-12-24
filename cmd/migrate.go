package cmd

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/openapi"

	"github.com/giantswarm/agent-manager/internal/agents"
	"github.com/giantswarm/agent-manager/internal/chart"
	"github.com/giantswarm/agent-manager/internal/kube"
	"github.com/giantswarm/agent-manager/internal/migrate"
	"github.com/giantswarm/agent-manager/internal/oci"
	"github.com/giantswarm/agent-manager/internal/skills"
)

// migrateOptions shares serve's flags and environment variables for
// everything both need (cluster access, namespaces, the platform Harness, the
// chart, the GitHub API) and adds the migration's own.
type migrateOptions struct {
	kubeconfig  string
	kubeContext string
	inCluster   bool

	kagentNamespace   string
	managedNamespaces string
	gitopsNamespaces  string
	kagentAPIVersion  string
	harnessName       string
	helmReleaseAPI    string
	ociRepositoryAPI  string

	chartOCIURL       string
	chartRegistry     oci.PrivateRegistryFiles
	chartSemver       string
	chartSemverFilter string
	// chartSemverFilterSet is true when the flag or its variable is given,
	// even empty, or the default range brings its filter: only then does
	// migrate change the sources' filters.
	chartSemverFilterSet bool

	skillsGitHubAPI          string
	skillsToken              string
	skillsGitAuth            string
	skillsGitAuthPrev        string
	skillsGitAuthWait        time.Duration
	musterResourceIdentifier string

	reportConfigMap string
	dryRun          bool
	// organizations is "auto" (on the 2.x -> 3.x path, every namespace
	// labelled as an organization's), "none", or a comma-separated list.
	organizations string
	// movedConnectors lists the connectors moved to public-agents
	// (migrate.ParseMovedConnectors); empty renames no selector.
	movedConnectors string
	// platformNamespaces lists muster's platformNamespaces
	// (migrate.ParsePlatformNamespaces): with public-agents among them, a
	// move renames no tool and keeps every tool: selector.
	platformNamespaces string
}

func newMigrateCmd() *cobra.Command {
	o := &migrateOptions{}
	cmd := &cobra.Command{
		Use:   "migrate",
		Short: "Migrate the managed namespaces' agents to a later Generic chart major: 2.x or 3.x to 4.x (the Agent of kagent 2), 2.x to 3.x (muster.requireApproval to default: Ask), 1.x to 2.x (api.kagent.dev Agent), or 0.x to 1.x (kagent.dev AgentTemplate)",
		Long: `Expand–contract migration of an installation's agents, run once per
installation as a Job of the connectivity chart or by hand with a kubeconfig.
Every phase is idempotent and gated on the previous one; re-running is safe.

The target range (--agent-chart-semver) picks the path by its major, because a
cluster serves one kagent line at a time and a namespace's releases share one
chart source:

  4.x       2.x or 3.x to 4.x: the Agent of kagent 2 (spec.template.inline,
            agent.egress as the EgressPolicy <agent>-egress), which the kagent
            2 upgrade converts in the cluster; only values move. A 2.x release
            gets the 3.x move below. toolset becomes tools, default becomes
            toolApproval, context and the kagent block are dropped, and an
            agent without a tool list gets preset:default (it had implicit
            full access). Needs the kagent 2 Agent served, except with --dry-run.
  3.x       2.x to 3.x: the same api.kagent.dev Agent; only values move.
            muster.requireApproval: true becomes default: Ask (muster asks a
            person before every tool call, where kagent's flag paused the
            agent; only where the muster binding renders), the key is
            dropped, and an unset modelConfig.name is written as
            default-model-config, the 2.x default. requireApproval: true
            beside tool approval settings never rendered and is refused.
            Nothing is deleted: the old line leaves no object behind.
  2.x       1.x to 2.x: kagent.dev/v1alpha3 AgentTemplate to api.kagent.dev
            Agent. Sub-agent bindings in extraTools[] and extraAgentSpec.tools[]
            move from agent to subAgent (a Shared isolation is dropped, a
            Dedicated one is refused), the 1.x Harness admission label in labels
            becomes agent.harness. Needs api.kagent.dev agents served, except
            with --dry-run, which validates and diffs before the kagent upgrade.
  1.x       0.x to 1.x: kagent.dev/v1alpha2 Agent to kagent.dev/v1alpha3
            AgentTemplate. The removed keys are dropped, muster.toolNames is
            renamed to muster.tools, every skill is pinned to a commit or a
            digest through the GitHub API and the registry. Needs kagent.dev
            agenttemplates served.

A release deployed from a chart older than the path's source major is reported
as failed and never rewritten.

On either path, a release whose skillsGitAuthSecretRef names an earlier name of
the installation's skills credential (--skills-git-auth-previous-secret-names)
is moved to its current name (--skills-git-auth-secret-name), also when its
values are on the target major already; a GitOps-owned release gets the diff.

With --moved-connectors, the connectors (muster MCPServers) the installation
moves from muster's namespace to public-agents, every release's tools and
toolset selectors server:<name> of one become server:public-agents/<name>.
No tool: selector is renamed. With --platform-namespaces listing
public-agents, as muster's platformNamespaces does, the move renames no tool:
every tool: selector stays as it is, with its setting. Without it, muster's
name after the move of tool:x_<prefix>_<tool> is
x_public-agents_<prefix>_<tool> or x_public-agents_<prefix>_<prefix>_<tool>,
and the old name does not tell which. Then a release with a tool: selector
that starts with x_<prefix>_ of a moved connector fails and is not written,
its server: selectors neither: the report names each such selector for the
move change to fix by hand. A tool of a server that stays and whose prefix
starts with a moved connector's prefix and _ (github_enterprise beside a
moved github) fails its release the same way. A release whose values are on the target major already is renamed
whatever its chart source and its siblings; a GitOps-owned or external
release gets the diff, which holds neither the phase nor an organization's
ready mark. A dry run before the move reports the diffs and the failures; a
writing run after it renames; a second run changes nothing. A renamed
release loses its approval grants (a write raises its generation): a
connector admin sets them again. Without the flag no selector is renamed.
Give it the installation's own target range and namespace flags:
--organization-namespaces auto reads the organization namespaces on the
2.x -> 3.x path only.

  expand    every Generic-chart HelmRelease rendering into a managed namespace
            gets the target major's values, validated against the target
            chart's values.schema.json; the releases of a chart source are
            written only when every one of them validates. A GitOps-owned or
            external release is never written — its rewrite is emitted as a
            diff. The namespace's agent-chart OCIRepository moves to the target
            range last, once every release it serves is on target values and
            the registry has a version in that range.
  wait      the contract runs only when every release is deployed from a chart
            in the target range, every object the target chart renders (the
            Agent on 2.x, the AgentTemplate on 1.x) is Ready, and no object of
            the old line is still rendered by a release Flux has yet to
            upgrade; until then the report names what is pending.
  contract  the leftover agent objects of the old line in the managed
            namespaces are deleted (kagent.dev/v1alpha3 AgentTemplates on 2.x;
            kagent.dev/v1alpha2 Agents on 1.x, then the CRDs agents,
            sandboxagents, agentharnesses, memories and toolservers of
            kagent.dev). On 2.x the kagent.dev CRDs stay: the platform removes
            them.

Every run writes a report ConfigMap per managed namespace (--report-configmap;
keys phase, summary, report.yaml) and prints it; --dry-run prints it and
writes nothing. The exit code is 0 whenever the run did what the cluster's
state admits — pending releases included — and non-zero only for what needs an
operator: no cluster access, a target range with no migration path, the
target line's kagent API not served, a read or write the API server refused,
the report not writable. Every flag can also be set through the environment
variable named next to it; flags win.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			o.chartSemverFilterSet = resolveChartSemverFilter(cmd, &o.chartSemverFilter)
			return runMigrate(cmd.Context(), cmd.OutOrStdout(), o)
		},
	}
	f := cmd.Flags()
	f.StringVar(&o.kubeconfig, "kubeconfig", envOr("KUBECONFIG", ""), "Kubeconfig path; empty uses the default loading rules or in-cluster auth (KUBECONFIG)")
	f.StringVar(&o.kubeContext, "kube-context", envOr("KUBE_CONTEXT", ""), "Kubeconfig context override (KUBE_CONTEXT)")
	f.BoolVar(&o.inCluster, "in-cluster", envBool("KUBERNETES_IN_CLUSTER", false), "Force in-cluster Kubernetes auth (KUBERNETES_IN_CLUSTER)")
	f.StringVar(&o.kagentNamespace, "kagent-namespace", envOr("KAGENT_NAMESPACE", "kagent"), "Default namespace agents are created in and listed from (KAGENT_NAMESPACE)")
	f.StringVar(&o.managedNamespaces, "managed-namespaces", envOr("AGENT_MANAGER_MANAGED_NAMESPACES", ""), "Comma-separated additional namespaces agents may live in; RBAC must exist there (AGENT_MANAGER_MANAGED_NAMESPACES)")
	f.StringVar(&o.gitopsNamespaces, "gitops-namespaces", envOr("AGENT_MANAGER_MIGRATE_GITOPS_NAMESPACES", ""), "Comma-separated namespaces searched for GitOps-owned Generic-chart HelmReleases with a targetNamespace in the managed set, next to the ones the rendered objects' Flux provenance labels name; read only (AGENT_MANAGER_MIGRATE_GITOPS_NAMESPACES)")
	f.StringVar(&o.kagentAPIVersion, "kagent-api-version", envOr("KAGENT_API_VERSION", "auto"), "Version of the kagent API the target chart renders into: api.kagent.dev (Agents) for 2.x, kagent.dev (AgentTemplates) for 1.x; auto discovers the version serving that resource, default "+agents.DefaultKagentAPIVersion+" (KAGENT_API_VERSION)")
	f.StringVar(&o.harnessName, "harness-name", envOr("AGENT_HARNESS_NAME", agents.DefaultHarnessName), "Name of the platform Harness every agent runs on: composed as the chart value agent.harness when it is not the chart default; on 1.x its AgentTemplate.status.harnesses[] entry decides the wait phase (AGENT_HARNESS_NAME)")
	f.StringVar(&o.helmReleaseAPI, "flux-helmrelease-api-version", envOr("FLUX_HELMRELEASE_API_VERSION", "auto"), "helm.toolkit.fluxcd.io API version composed into HelmReleases; auto discovers it (FLUX_HELMRELEASE_API_VERSION)")
	f.StringVar(&o.ociRepositoryAPI, "flux-ocirepository-api-version", envOr("FLUX_OCIREPOSITORY_API_VERSION", "auto"), "source.toolkit.fluxcd.io API version composed into OCIRepositories; auto discovers it (FLUX_OCIREPOSITORY_API_VERSION)")
	f.StringVar(&o.chartOCIURL, "agent-chart-oci-url", envOr("AGENT_CHART_OCI_URL", agents.DefaultChartOCIURL), "OCI URL of the agent chart every agent renders from (AGENT_CHART_OCI_URL)")
	chartRegistryFlags(cmd, &o.chartRegistry)
	f.StringVar(&o.chartSemver, "agent-chart-semver", envOr("AGENT_CHART_SEMVER", agents.DefaultChartSemver), "Semver range the agent-chart OCIRepositories move to; its major picks the path: 4.x migrates 2.x and 3.x releases to the Agent of kagent 2 (after the kagent 2 upgrade; toolset to tools, default to toolApproval, muster.requireApproval to toolApproval: Ask, the kagent and context blocks dropped), 3.x migrates 2.x releases (muster.requireApproval to default: Ask), 2.x migrates 1.x releases (kagent.dev AgentTemplate) to 2.x (api.kagent.dev Agent), 1.x migrates 0.x releases to 1.x. The default follows every 4.x release of the Generic chart, release candidates included (AGENT_CHART_SEMVER)")
	f.StringVar(&o.chartSemverFilter, "agent-chart-semver-filter", envOr("AGENT_CHART_SEMVER_FILTER", ""), "Regular expression the agent chart's tags must match before the range is evaluated, as the OCIRepository's ref.semverFilter; unset, the default range takes releases and release candidates only and another range leaves each source its own; set empty removes it (AGENT_CHART_SEMVER_FILTER)")
	f.StringVar(&o.skillsGitHubAPI, "skills-github-api", envOr("AGENT_MANAGER_SKILLS_GITHUB_API", "https://api.github.com"), "GitHub API base URL for skill discovery and for resolving a skill's branch or tag to its head commit (AGENT_MANAGER_SKILLS_GITHUB_API)")
	f.StringVar(&o.skillsToken, "skills-github-token", envOr("GITHUB_TOKEN", ""), "GitHub token for private skill repositories and a higher rate limit; prefer the environment (GITHUB_TOKEN)")
	f.StringVar(&o.skillsGitAuth, "skills-git-auth-secret-name", envOr("AGENT_MANAGER_SKILLS_GIT_AUTH_SECRET_NAME", ""), "The installation's skills credential Secret, as serve takes it: every release whose skillsGitAuthSecretRef names one of --skills-git-auth-previous-secret-names is moved to it (AGENT_MANAGER_SKILLS_GIT_AUTH_SECRET_NAME)")
	f.StringVar(&o.skillsGitAuthPrev, "skills-git-auth-previous-secret-names", envOr("AGENT_MANAGER_SKILLS_GIT_AUTH_PREVIOUS_SECRET_NAMES", ""), "Comma-separated earlier names of the installation's skills credential Secret; empty moves no release (AGENT_MANAGER_SKILLS_GIT_AUTH_PREVIOUS_SECRET_NAMES)")
	f.DurationVar(&o.skillsGitAuthWait, "skills-git-auth-wait", envDuration("AGENT_MANAGER_SKILLS_GIT_AUTH_WAIT", 10*time.Minute), "How long the run waits, all in all, for the --skills-git-auth-secret-name Secret to appear where a release still names a previous name (agent-manager's rollout may trail the run); then such a release keeps the previous name until a later run (AGENT_MANAGER_SKILLS_GIT_AUTH_WAIT)")
	f.StringVar(&o.musterResourceIdentifier, "muster-resource-identifier", envOr("AGENT_MANAGER_MUSTER_RESOURCE_IDENTIFIER", ""), "muster's OAuth resource identifier (RFC 8707), as serve takes it: every release gets it as muster.actorJwt.audiences, also when its values are on the target major already. Empty changes nothing (AGENT_MANAGER_MUSTER_RESOURCE_IDENTIFIER)")
	f.StringVar(&o.reportConfigMap, "report-configmap", envOr("AGENT_MANAGER_MIGRATE_REPORT_CONFIGMAP", migrate.DefaultReportConfigMap), "Name of the report ConfigMap written in every managed namespace (AGENT_MANAGER_MIGRATE_REPORT_CONFIGMAP)")
	f.StringVar(&o.organizations, "organization-namespaces", envOr("AGENT_MANAGER_MIGRATE_ORGANIZATION_NAMESPACES", "auto"), "Organization namespaces migrated like the managed ones, their chart sources excepted: those are the agent-platform-operator's, which moves one across a major only once the namespace's report carries agent-platform.giantswarm.io/agent-chart-ready-major (every release there on the target major's values). Releases agent-manager owns are rewritten, GitOps-owned ones get their diff; one not on target values keeps the run pending. auto: on the 2.x -> 3.x path every namespace labelled agent-platform.giantswarm.io/organization (an unreadable list fails the run), none on the others; none: skip; or a comma-separated list (AGENT_MANAGER_MIGRATE_ORGANIZATION_NAMESPACES)")
	f.StringVar(&o.movedConnectors, "moved-connectors", envOr("AGENT_MANAGER_MIGRATE_MOVED_CONNECTORS", ""), "Comma-separated connectors (muster MCPServers) moved from muster's namespace to "+migrate.MovedConnectorsNamespace+", each <name>, or <name>=<toolPrefix> where its spec.toolPrefix is not its name: the tools and toolset selectors server:<name> of one become server:"+migrate.MovedConnectorsNamespace+"/<name> in every release, a GitOps-owned or external release gets the diff. Unless --platform-namespaces lists "+migrate.MovedConnectorsNamespace+", a release with a tool:x_<prefix>_<tool> selector of one, whose name after the move cannot be known, fails and is not written; so does one with a tool of a server that stays and whose prefix starts with a moved connector's prefix and _. With it, every tool: selector stays as it is. A renamed release loses its approval grants. Empty renames nothing; an empty or malformed entry fails the run before it reads anything (AGENT_MANAGER_MIGRATE_MOVED_CONNECTORS)")
	f.StringVar(&o.platformNamespaces, "platform-namespaces", envOr("AGENT_MANAGER_MIGRATE_PLATFORM_NAMESPACES", ""), "Comma-separated namespaces whose servers muster exposes without the namespace segment, as x_<prefix>_<tool>: give muster's own platformNamespaces. When they list "+migrate.MovedConnectorsNamespace+", a move renames no tool, and --moved-connectors renames only the server: selectors and keeps every tool: selector with its setting; if muster does not list it, those tool selectors match nothing after the move. Empty: the move renames the tools, and a release with a tool selector of a moved connector fails. An empty entry or a name that is not a DNS-1123 label fails the run before it reads anything (AGENT_MANAGER_MIGRATE_PLATFORM_NAMESPACES)")
	f.BoolVar(&o.dryRun, "dry-run", envBool("AGENT_MANAGER_MIGRATE_DRY_RUN", false), "Print the report and the diffs; write nothing, not even the report (AGENT_MANAGER_MIGRATE_DRY_RUN)")
	return cmd
}

func runMigrate(ctx context.Context, out io.Writer, o *migrateOptions) error {
	log := slog.Default()
	moved, err := migrate.ParseMovedConnectors(o.movedConnectors)
	if err != nil {
		return fmt.Errorf("--moved-connectors: %w — nothing was read or changed", err)
	}
	platformNamespaces, err := migrate.ParsePlatformNamespaces(o.platformNamespaces)
	if err != nil {
		return fmt.Errorf("--platform-namespaces: %w — nothing was read or changed", err)
	}
	clients, err := kube.New(kube.Config{Kubeconfig: o.kubeconfig, Context: o.kubeContext, InCluster: o.inCluster})
	if err != nil {
		return fmt.Errorf("agent-manager migrate needs Kubernetes access: %w", err)
	}
	major, err := migrate.TargetMajor(o.chartSemver)
	if err != nil {
		return err
	}
	kagentVersion, err := migrateKagentVersion(clients, o, major, log)
	if err != nil {
		return err
	}
	if err := migrateKagentLine(ctx, clients, o, major, kagentVersion, log); err != nil {
		return err
	}
	helmReleaseAPI := discoverGroupVersion(o.helmReleaseAPI, clients, "helm.toolkit.fluxcd.io", "helmreleases", agents.DefaultHelmReleaseAPIVersion, log)
	ociRepositoryAPI := discoverGroupVersion(o.ociRepositoryAPI, clients, "source.toolkit.fluxcd.io", "ocirepositories", agents.DefaultOCIRepositoryAPIVersion, log)

	resolver, err := chart.NewResolver(o.chartOCIURL, o.chartSemver, 10*time.Minute, nil, log, chart.WithSemverFilter(o.chartSemverFilter), chart.WithPrivateRegistry(o.chartRegistry))
	if err != nil {
		return err
	}
	pinner := agents.InProcessPinner(skills.NewResolver(o.skillsGitHubAPI, skills.StaticToken(o.skillsToken), nil, nil))
	compose := agents.ComposeConfig{
		ChartOCIURL: o.chartOCIURL, ChartName: resolver.Name(), ChartSemver: o.chartSemver, ChartSemverFilter: o.chartSemverFilter,
		HelmReleaseAPIVersion: helmReleaseAPI, OCIRepositoryAPIVersion: ociRepositoryAPI, HarnessName: o.harnessName,
	}
	svc := agents.New(kube.NewServiceAccountProvider(clients), resolver, nil, pinner, agents.Config{
		DefaultNamespace: o.kagentNamespace, ManagedNamespaces: splitList(o.managedNamespaces), Compose: compose, KagentAPIVersion: kagentVersion, Version: build.Version,
		Tags: chart.EmbeddedSchema().Tags,
	}, log)
	// On 2.x the service is the status reader, so the wait phase and
	// get_agent_status agree on what a Ready Agent is; the service reads no
	// kagent.dev AgentTemplate, which 1.x renders.
	var status migrate.StatusReader = svc
	if major == 1 {
		status = migrate.TemplateStatus{Client: clients.Dynamic(), APIVersion: kagentVersion, Harness: o.harnessName}
	}
	var targetFilter *string
	if o.chartSemverFilterSet {
		targetFilter = &o.chartSemverFilter
	}
	namespaces := svc.Info(ctx).Namespaces.Managed
	orgs, err := migrateOrganizations(ctx, clients, o.organizations, major, namespaces)
	if err != nil {
		return err
	}
	runner, err := migrate.New(clients, resolver, pinner, status, migrate.Options{
		Namespaces:              namespaces,
		GitOpsNamespaces:        splitList(o.gitopsNamespaces),
		OrganizationNamespaces:  orgs,
		HarnessName:             o.harnessName,
		ChartOCIURL:             o.chartOCIURL,
		TargetSemver:            o.chartSemver,
		TargetSemverFilter:      targetFilter,
		ReportConfigMap:         o.reportConfigMap,
		DryRun:                  o.dryRun,
		KagentAPIVersion:        kagentVersion,
		HelmReleaseAPIVersion:   helmReleaseAPI,
		OCIRepositoryAPIVersion: ociRepositoryAPI,
		Version:                 build.Version,

		SkillsGitAuthSecretName:          o.skillsGitAuth,
		SkillsGitAuthPreviousSecretNames: splitList(o.skillsGitAuthPrev),
		SkillsGitAuthWait:                o.skillsGitAuthWait,

		MusterResourceIdentifier: o.musterResourceIdentifier,

		MovedConnectors:    moved,
		PlatformNamespaces: platformNamespaces,
	}, log)
	if err != nil {
		return err
	}
	log.Info("agent-manager migrate starting", "version", build.Version, "commit", build.Commit, "namespaces", namespaces, "organizationNamespaces", orgs, "gitopsNamespaces", splitList(o.gitopsNamespaces),
		"chart", o.chartOCIURL, "targetSemver", o.chartSemver, "targetMajor", major, "targetSemverFilter", o.chartSemverFilter, "targetSemverFilterSet", o.chartSemverFilterSet, "harness", o.harnessName, "kagentAPI", kagentVersion, "dryRun", o.dryRun, "report", o.reportConfigMap, "githubToken", o.skillsToken != "", "skillsGitAuthSecretName", o.skillsGitAuth, "skillsGitAuthPreviousSecretNames", splitList(o.skillsGitAuthPrev), "movedConnectors", moved, "platformNamespaces", platformNamespaces)

	res, runErr := runner.Run(ctx)
	if res != nil {
		for i, rep := range res.Reports {
			if i > 0 {
				_, _ = fmt.Fprintln(out, "---")
			}
			_, _ = fmt.Fprint(out, rep.String())
		}
	}
	return runErr
}

// migrateOrganizations are the organization namespaces the run reads (see
// --organization-namespaces). On the 2.x -> 3.x path an unreadable list is
// an error: a run that cannot see them must not report the installation
// migrated, and their sources stay on the old major until a run marks them.
func migrateOrganizations(ctx context.Context, clients kube.Client, flag string, major uint64, managed []string) ([]string, error) {
	switch strings.TrimSpace(flag) {
	case "none", "":
		return nil, nil
	case "auto":
		if major < 3 {
			return nil, nil
		}
		orgs, err := migrate.OrganizationNamespaces(ctx, clients.Typed(), managed)
		if err != nil {
			return nil, fmt.Errorf("%w; the run needs list on namespaces, read and update on helmreleases, read on ocirepositories and the report ConfigMap there (or --organization-namespaces none, which leaves the organizations' releases unchecked) — nothing was changed", err)
		}
		return orgs, nil
	}
	return splitList(flag), nil
}

// migrateKagentLine refuses a target chart that renders the Agent of
// kagent 2 (Generic chart 4.x) while the cluster serves kagent 1's: kagent 1
// prunes spec.template.inline, so every agent would lose its template. The
// served Agent schema tells the lines apart, both serving the same group and
// version. A dry run goes ahead and says so.
func migrateKagentLine(ctx context.Context, clients kube.Client, o *migrateOptions, major uint64, version string, log *slog.Logger) error {
	if major < agents.Kagent2ChartMajor {
		return nil
	}
	gvk := schema.GroupVersionKind{Group: agents.KagentAPIGroup, Version: version, Kind: "Agent"}
	inline, err := kube.ServedSchemaHas(ctx, openapi.ToClientWithContext(clients.Discovery().OpenAPIV3()), gvk, "spec", "template", "inline")
	if err == nil && inline {
		return nil
	}
	why := "the cluster serves the Agent of kagent 1 (no spec.template.inline)"
	if err != nil {
		why = err.Error()
	}
	if o.dryRun {
		log.Warn("the target chart renders the Agent of kagent 2; the dry run validates and diffs only", "reason", why)
		return nil
	}
	return fmt.Errorf("the target chart %d.x renders the Agent of kagent 2, and %s; run migrate after the kagent 2 upgrade (--dry-run works before it), nothing was changed", major, why)
}

// migrateKagentVersion is the served version of the kagent API the target
// chart renders into; the one precondition that is never guessed. 1.x values
// under a 0.x chart, or 2.x values before the api.kagent.dev line runs, break
// every agent, so without the resource nothing is written. A dry run of the
// 1.x -> 2.x path goes ahead before the kagent upgrade: it validates and
// diffs, and its wait phase says the Agent resource is not served yet.
func migrateKagentVersion(clients kube.Client, o *migrateOptions, major uint64, log *slog.Logger) (string, error) {
	group, resource := "kagent.dev", "agenttemplates"
	if major >= 2 {
		group, resource = agents.KagentAPIGroup, "agents"
	}
	version := strings.TrimPrefix(o.kagentAPIVersion, group+"/")
	if version != "" && version != "auto" {
		return version, nil
	}
	version, err := kube.DiscoverVersion(clients.Discovery(), group, resource)
	if err == nil {
		return version, nil
	}
	if major >= 2 && o.dryRun {
		log.Warn("api.kagent.dev agents not served; the dry run validates and diffs only", "error", err, "assumedVersion", agents.DefaultKagentAPIVersion)
		return agents.DefaultKagentAPIVersion, nil
	}
	return "", fmt.Errorf("the target chart %d.x renders %s of group %s, which the cluster does not serve (%v); run migrate after the kagent upgrade (--dry-run works before it on 2.x) — nothing was changed", major, resource, group, err)
}
