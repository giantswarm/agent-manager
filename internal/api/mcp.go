package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	apov1alpha1 "github.com/giantswarm/agent-platform-operator/api/v1alpha1"
	"github.com/giantswarm/mcp-oauth/handler"
	"github.com/giantswarm/mcp-oauth/providers"
	brandmcpgo "github.com/giantswarm/mcp-toolkit/brand/mcpgo"
	tooldescmcpgo "github.com/giantswarm/mcp-toolkit/tooldesc/mcpgo"
	urlelicitationmcpgo "github.com/giantswarm/mcp-toolkit/urlelicitation/mcpgo"
	"github.com/mark3labs/mcp-go/mcp"
	mcpotel "github.com/mark3labs/mcp-go/otel"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"github.com/giantswarm/agent-manager/internal/agents"
	"github.com/giantswarm/agent-manager/internal/kagent"
	"github.com/giantswarm/agent-manager/internal/organizations"
	"github.com/giantswarm/agent-manager/internal/tags"
)

// MCP tool names. Through muster they appear as x_<server>_<tool>, e.g.
// x_agent-manager_create_agent.
const (
	ToolGetInfo            = "get_info"
	ToolListAgents         = "list_agents"
	ToolGetAgent           = "get_agent"
	ToolCreateAgent        = "create_agent"
	ToolUpdateAgent        = "update_agent"
	ToolUpdateAgentAccess  = "update_agent_access"
	ToolSetAgentApproval   = "set_agent_approval"
	ToolListApprovalGrants = "list_approval_grants"
	ToolDeleteAgent        = "delete_agent"
	ToolGetAgentStatus     = "get_agent_status"
	ToolValidateAgent      = "validate_agent"
	ToolListModelConfigs   = "list_model_configs"
	ToolListEgressPolicies = "list_egress_policies"
	ToolListSkills         = "list_skills"
	ToolListSessions       = "list_sessions"
	ToolGetSession         = "get_session"
	ToolGetSessionTurn     = "get_session_turn"
	ToolStartSession       = "start_session"
	ToolSendMessage        = "send_message"
	ToolDeleteSession      = "delete_session"
	ToolRenameSession      = "rename_session"
	ToolToolchainUsers     = "toolchain_users"
)

// ToolNames lists the agent tools.
func ToolNames() []string {
	return []string{
		ToolGetInfo, ToolListAgents, ToolGetAgent, ToolCreateAgent, ToolUpdateAgent, ToolUpdateAgentAccess, ToolSetAgentApproval, ToolListApprovalGrants,
		ToolDeleteAgent, ToolMoveAgent, ToolGetAgentStatus, ToolValidateAgent, ToolListModelConfigs, ToolListEgressPolicies, ToolListSkills,
		ToolListSessions, ToolGetSession, ToolGetSessionTurn, ToolStartSession, ToolSendMessage, ToolRenameSession, ToolDeleteSession, ToolToolchainUsers,
	}
}

// AllToolNames lists every tool the MCP server registers: the agent tools,
// then the organization tools.
func AllToolNames() []string {
	return append(ToolNames(), OrganizationToolNames()...)
}

const (
	argNamespace      = "namespace"
	argOrganization   = "organization"
	argPublic         = "public"
	argCluster        = "cluster"
	argName           = "name"
	argDisplayName    = "displayName"
	argTags           = "tags"
	argDescription    = "description"
	argSystemMessage  = "systemMessage"
	argModelConfig    = "modelConfig"
	argHarness        = "harness"
	argIconURL        = "iconUrl"
	argSkills         = "skills"
	argPlugins        = "plugins"
	argEgress         = "egress"
	argEgressPolicies = "egressPolicyRefs"
	argConnectors     = "connectors"
	argGitAuthSecret  = "gitAuthSecretName" // #nosec G101 -- an argument name, not a credential
	argRefreshSkills  = "refreshSkills"
	argToolset        = "toolset"
	argTools          = "tools"
	argSettings       = "settings"
	argServer         = "server"
	argLabels         = "labels"
	argAnnotations    = "annotations"
	argForce          = "force"
	argUpdate         = "update"
	argRepository     = "repository"
	argRef            = "ref"
	argRefresh        = "refresh"
	argDetails        = "details"
	argMode           = "mode"
	argDryRun         = "dryRun"
	argBranch         = "branch"
	argPath           = "path"
	argAllCreators    = "allCreators"
	argPageToken      = "pageToken"
	argSessionID      = "sessionId"
	argMessage        = "message"
	argRequestID      = "requestId"
	argDecision       = "decision"
	argSessionName    = "sessionName"
	argWorkspaceGrant = "workspaceGrant"
	argNoWorkspace    = "noWorkspace"
	argDefaultWS      = "defaultWorkspace"
	argToolchains     = "toolchains"
	argVersion        = "version"
	argNoToolchains   = "noToolchains"
	argDefaultTC      = "defaultToolchains"
	argDetail         = "detail"
	argLastTurns      = "lastTurns"
	argMaxBytes       = "maxBytes"
	argTurn           = "turn"
	argToolCall       = "toolCall"
	argFromMessage    = "fromMessage"
	argExpectedGen    = "expectedGeneration"
)

var systemMessageLimit = fmt.Sprintf("At most %d characters; put long reference material in a skill.", agents.MaxSystemMessageLength)

const tracerName = "github.com/giantswarm/agent-manager"

// genAIToolName labels the mcp.tools/call server span with the called tool
// under the GenAI semantic-convention key.
func genAIToolName(next mcpserver.ToolHandlerFunc) mcpserver.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		trace.SpanFromContext(ctx).SetAttributes(attribute.String("gen_ai.tool.name", req.Params.Name))
		return next(ctx, req)
	}
}

// reportProgress lets a tool call whose caller passed a progress token
// report that it is still working (agents.Progress): each report is a
// notifications/progress on that token, its progress counting up. muster
// passes every call a token and restarts its timeout on each notification.
func reportProgress(next mcpserver.ToolHandlerFunc) mcpserver.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		srv := mcpserver.ServerFromContext(ctx)
		if req.Params.Meta == nil || req.Params.Meta.ProgressToken == nil || srv == nil {
			return next(ctx, req)
		}
		token := req.Params.Meta.ProgressToken
		var progress atomic.Int64
		return next(agents.WithProgress(ctx, func(message string) {
			_ = srv.SendNotificationToClient(ctx, string(mcp.MethodNotificationProgress), map[string]any{
				"progressToken": token,
				"progress":      progress.Add(1),
				"message":       message,
			})
		}), req)
	}
}

// URLElicitor asks a tool's caller to open a URL with MCP URL mode
// elicitation, its requestState sealed for the caller mcp-oauth validated.
type URLElicitor = urlelicitationmcpgo.Elicitor[*providers.UserInfo]

// WithURLElicitor asks callers to open credential-api's pages and relays the
// URL interactions muster requests through elicitor. Without one, a
// credential write that waits for a value fails and muster's URL interactions
// are answered as tool errors.
func WithURLElicitor(elicitor *URLElicitor, log *slog.Logger) Option {
	return func(o *serverOptions) { o.urlElicitor, o.log = elicitor, log }
}

// relayURLElicitations passes URL interactions muster requests on to the
// tool's caller, with requestState sealed for the user mcp-oauth validated.
func relayURLElicitations(elicitor *URLElicitor) mcpserver.ToolHandlerMiddleware {
	return urlelicitationmcpgo.RelayMiddleware(elicitor, handler.UserInfoFromContext)
}

// NewMCPServer builds an MCP server exposing the same operations as the REST
// API as tools. Results are JSON text with the same shapes as the REST bodies.
// toolsetSchemaTimeout bounds the chart resolution behind the toolset's
// maxItems at startup.
const toolsetSchemaTimeout = 10 * time.Second

// toolsetMaxItems is the toolset's maxItems in the tool schemas: the
// resolved agent chart's, read once when the server starts. A later chart
// with another limit is published after a restart; validation always uses the
// chart resolved at the write.
func toolsetMaxItems(lifecycle context.Context, svc *agents.Service) int {
	if svc == nil {
		return 0
	}
	if lifecycle == nil {
		lifecycle = context.Background()
	}
	ctx, cancel := context.WithTimeout(lifecycle, toolsetSchemaTimeout)
	defer cancel()
	return svc.ToolsetMaxItems(ctx)
}

func NewMCPServer(svc *agents.Service, version string, opts ...Option) *mcpserver.MCPServer {
	var o serverOptions
	for _, opt := range opts {
		opt(&o)
	}
	log := o.log
	if log == nil {
		log = slog.Default()
	}
	// The principal gate refuses a principal's call before any other
	// middleware works on it; the telemetry around it counts refusals too.
	middleware := []mcpserver.ServerOption{
		mcpserver.WithToolFilter(validationOutputSchemaForProtocol),
		mcpserver.WithToolHandlerMiddleware(genAIToolName),
		mcpserver.WithToolHandlerMiddleware(toolDuration(otel.Meter(tracerName))),
		mcpserver.WithToolHandlerMiddleware(principalGate(o.principalTools, log)),
		mcpserver.WithToolHandlerMiddleware(reportProgress),
	}
	middleware = append(middleware, mcpserver.WithToolHandlerMiddleware(relayURLElicitations(o.urlElicitor)))
	s := mcpserver.NewMCPServer("agent-manager", version, append(middleware,
		// The HTTP server span already joined the inbound traceparent, so the
		// MCP spans nest under it instead of extracting it a second time.
		mcpotel.WithServerTracingPropagator(otel.Tracer(tracerName), propagation.NewCompositeTextMapPropagator()),
		brandmcpgo.WithGiantSwarmIcon(),
		mcpserver.WithToolCapabilities(false),
		mcpserver.WithInstructions("Manage the agents of the Agent Platform. An agent is a Flux HelmRelease of the Generic agent chart, which renders a kagent Agent, its Harness reference and the agent's muster RemoteMCPServer carrying its toolset. Call get_info first, and list_model_configs and list_skills before create_agent. Names are DNS-1123 labels the person chooses and confirms. Every agent needs a tool list (tools). update_agent changes what an agent is, update_agent_access what it can reach, set_agent_approval its approval settings. create_agent, update_agent, update_agent_access, set_agent_approval and delete_agent take dryRun and mode: apply writes live as you, commit opens a pull request as you in the repository that owns the namespace. No tool takes an organization's namespace: organization, the organization's name, addresses an organization's agents, and with cluster an agent on a workload cluster of the organization, in every later call of a tool that takes them; namespace is only for the installation's own platform namespaces and, with cluster, the namespace on the cluster. public: true with organization addresses the organization's public namespace, where it shares agents with every person; list_agents with public: true alone lists the agents of every public namespace. Talk to an agent with start_session, send_message and get_session. Organizations: list_organizations lists the organizations you manage or belong to; the *_organization* tools manage organizations, their members, models, connectors and egress policies as you, and never take a secret value."),
	)...)
	t := &tools{svc: svc, orgs: o.orgs}

	skillShape := "{name, path, git: {url, ref | commit}} or {name, oci} entries, pinned at write time"
	skillDesc := "Skills to mount: " + skillShape + "."
	skillEntry := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"name": schemaProp("string", "Name the skill mounts under; defaults to the last path segment, else the repository or image name"),
			"path": schemaProp("string", "Skill directory (holds SKILL.md), relative without '..'; empty for the repository root (git skills only)"),
			"git": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"url":    schemaProp("string", "Repository URL (http or https)"),
					"ref":    schemaProp("string", "Branch or tag to resolve to its head commit at write time; omit for the default branch"),
					"commit": schemaProp("string", "Full commit id (40 or 64 hex characters) to pin; list_skills reports it"),
				},
				"required": []string{"url"},
			},
			"oci": schemaProp("string", "OCI reference: <registry>/<repository>:<tag> (resolved to its digest) or <registry>/<repository>@sha256:<digest>"),
		},
	}
	gitAuthDesc := "Secret in the agent's namespace whose token key reads private git skills and plugins; omit for the installation's (get_info)"
	gitAuthProp := mcp.WithString(argGitAuthSecret, mcp.Description(gitAuthDesc))
	gitAuthReplaceProp := mcp.WithString(argGitAuthSecret, mcp.Description(gitAuthDesc+"; \"\" goes back to it"))
	skillsProp := mcp.WithArray(argSkills, mcp.Description(skillDesc), mcp.Items(skillEntry))
	skillsReplaceProp := mcp.WithArray(argSkills, mcp.Description("Replaces the whole skill list: "+skillShape+"."), mcp.Items(skillEntry))
	refreshSkillsProp := mcp.WithBoolean(argRefreshSkills, mcp.Description("Re-pin every git skill and git plugin to its default-branch head (with skill-manager: its source's ref); nothing else changes (default false)."))
	selectorShape := "preset:, server:, workflow: or tool:; over the chart's inline limits, use a preset"
	toolsetDesc := "Gateway tools the agent may use: " + selectorShape + "; preset:none means no tools."
	presetsSentence := "Presets: " + strings.Join(agents.PresetSelectors(), ", ") + "."
	toolsetOptions := []mcp.PropertyOption{mcp.Description(toolsetDesc), mcp.WithStringItems()}
	if maximum := toolsetMaxItems(o.lifecycle, svc); maximum > 0 {
		toolsetOptions = append(toolsetOptions, mcp.MaxItems(maximum))
	}
	toolEntry := map[string]any{"oneOf": []any{
		map[string]any{"type": schemaString, argDescription: "A selector without a setting: the connectors' settings apply"},
		map[string]any{"type": schemaObject, "minProperties": 1, "maxProperties": 1, argDescription: "{selector: setting}",
			"additionalProperties": map[string]any{"type": schemaString, "enum": []string{agents.SettingAllow, agents.SettingAsk, agents.SettingBlock}}},
	}}
	toolsShape := fmt.Sprintf("at most %d selectors, each once, or {selector: Allow|Ask|Block}", agents.MaxToolEntries)
	toolsDesc := "Tool list: " + toolsShape + ". Unlisted tools are invisible; strictest setting wins"
	toolsProp := mcp.WithArray(argTools, mcp.Description(toolsDesc), mcp.Items(toolEntry), mcp.MaxItems(agents.MaxToolEntries))
	toolsReplaceProp := mcp.WithArray(argTools, mcp.Description("Replaces the tool list: "+toolsShape+"; [] is refused (preset:none)"), mcp.Items(toolEntry), mcp.MaxItems(agents.MaxToolEntries))
	defaultProp := mcp.WithString(argDefault, mcp.Enum(agents.SettingAsk, agents.SettingBlock, ""), mcp.Description("Setting of every listed tool without its own. An empty string selects no default."))
	deprecatedToolset := "Deprecated, use tools. "
	toolsetProp := mcp.WithArray(argToolset, slices.Concat(toolsetOptions, []mcp.PropertyOption{mcp.Description(deprecatedToolset + "Selectors without settings; preset:none: no tools")})...)
	toolsetReplaceProp := mcp.WithArray(argToolset, slices.Concat(toolsetOptions, []mcp.PropertyOption{mcp.Description(deprecatedToolset + "Replaces the tool list with selectors without settings; [] is refused (preset:none)")})...)
	labelsProp := mcp.WithObject(argLabels, mcp.Description("Extra labels on the Agent object (string values)."), mcp.AdditionalProperties(stringSchema))
	annotationsProp := mcp.WithObject(argAnnotations, mcp.Description("Extra annotations on the Agent object (string values)."), mcp.AdditionalProperties(stringSchema))
	labelsReplaceProp := mcp.WithObject(argLabels, mcp.Description("Replaces all extra labels on the Agent object ({} clears them); pass every label to keep."), mcp.AdditionalProperties(stringSchema))
	annotationsReplaceProp := mcp.WithObject(argAnnotations, mcp.Description("Replaces all extra annotations on the Agent ({} clears them; the creator annotation always stays); pass every one to keep."), mcp.AdditionalProperties(stringSchema))
	defaultWSDesc := "Workspace <namespace>/<name> of the agent's namespace that a start_session naming none starts in, authorized as its starter"
	defaultWSProp := mcp.WithString(argDefaultWS, mcp.Description(defaultWSDesc+"."))
	defaultWSReplaceProp := mcp.WithString(argDefaultWS, mcp.Description(defaultWSDesc+"; \"\" removes it."))
	tagsDesc := "Tags as the agent chart takes them (get_info capabilities.tags); lowercased and deduplicated"
	tagsProp := mcp.WithArray(argTags, mcp.Description(tagsDesc+"."), mcp.Items(stringSchema))
	tagsFilterProp := mcp.WithArray(argTags, mcp.Description("Only those with any of these tags"), mcp.Items(stringSchema))
	tagsReplaceProp := mcp.WithArray(argTags, mcp.Description("Replaces the whole tag list ([] clears it). "+tagsDesc+"."), mcp.Items(stringSchema))
	defaultTCDesc := "Toolchains, name[@version] (default latest), a start_session naming none mounts; none: github"
	defaultTCProp := mcp.WithArray(argDefaultTC, mcp.Description(defaultTCDesc+"."), mcp.Items(stringSchema))
	defaultTCReplaceProp := mcp.WithArray(argDefaultTC, mcp.Description(defaultTCDesc+"; [] removes them."), mcp.Items(stringSchema))
	pluginShape := "{git: {url, ref | commit} or oci: <reference>, path, skills} entries, pinned at write time"
	pluginDesc := "Plugins the agent loads: " + pluginShape + "."
	pluginEntry := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path": schemaProp("string", "Directory of the plugin within the artifact, relative without '..'; empty for the root"),
			"git": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"url":    schemaProp("string", "Repository URL (http or https)"),
					"ref":    schemaProp("string", "Branch or tag to resolve to its head commit at write time; omit for the default branch"),
					"commit": schemaProp("string", "Full commit id (40 or 64 hex characters) to pin"),
				},
				"required": []string{"url"},
			},
			"oci":    schemaProp("string", "OCI reference: <registry>/<repository>:<tag> (resolved to its digest) or <registry>/<repository>@sha256:<digest>"),
			"skills": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, argDescription: "Skills to enable from an Agent Plugins format package, unique, never a name skills or another plugin uses; omit for a Claude Code format plugin"},
		},
	}
	pluginsProp := mcp.WithArray(argPlugins, mcp.Description(pluginDesc), mcp.Items(pluginEntry))
	pluginsReplaceProp := mcp.WithArray(argPlugins, mcp.Description("Replaces the whole plugin list ([] clears it): "+pluginShape+"."), mcp.Items(pluginEntry))
	originShape := "http(s)://<host>[:<port>] or tls://<host>:<port>, at most 64; a wildcard replaces the leftmost label"
	egressDesc := "Extra origins the agent may reach: " + originShape + "."
	egressProp := mcp.WithArray(argEgress, mcp.Description(egressDesc), mcp.Items(stringSchema))
	egressReplaceProp := mcp.WithArray(argEgress, mcp.Description("Replaces the whole egress list ([] clears it): "+originShape+"."), mcp.Items(stringSchema))
	policiesShape := "names in the agent's namespace (list_egress_policies), at most 16; none on a coding Harness"
	policiesProp := mcp.WithArray(argEgressPolicies, mcp.Description("EgressPolicies the agent may also reach: "+policiesShape+"."), mcp.Items(stringSchema))
	policiesReplaceProp := mcp.WithArray(argEgressPolicies, mcp.Description("Replaces the EgressPolicy list ([] clears it): "+policiesShape+"."), mcp.Items(stringSchema))
	connectorsShape := "RemoteMCPServer names in the agent's organization namespace (list_organization_connectors)"
	connectorsProp := mcp.WithArray(argConnectors, mcp.Description("Organization connectors the agent binds: "+connectorsShape+"."), mcp.Items(stringSchema))
	connectorsReplaceProp := mcp.WithArray(argConnectors, mcp.Description("Replaces the connectors ([] removes them): "+connectorsShape+"."), mcp.Items(stringSchema))
	harnessDesc := "Harness that runs the agent; omit for the platform Harness. A coding Harness (claude, codex, …) fixes egress, refuses extra bindings."
	maxBytesProp := mcp.WithNumber(argMaxBytes, mcp.Description(fmt.Sprintf("Max answer size in bytes, %d-%d, default %d", agents.MinSessionMaxBytes, agents.MaxSessionMaxBytes, agents.DefaultSessionMaxBytes)))
	nsProp := mcp.WithString(argNamespace, mcp.Description("Installation platform namespace (default: get_info's namespaces.default); with cluster, on that cluster. Never an organization's: use organization."))
	orgProp := mcp.WithString(argOrganization, mcp.Description("The organization's name (list_organizations): its agents, in the namespace agent-manager finds. With cluster: on that workload cluster of it."))
	clusterProp := mcp.WithString(argCluster, mcp.Description("With organization: the workload cluster the agent runs on; its HelmRelease stays on the installation. namespace is on the cluster."))
	sessionOrgProp := mcp.WithString(argOrganization, mcp.Description("The organization's name (list_organizations) whose agent it is; omit for the installation's own agents."))
	publicProp := mcp.WithBoolean(argPublic, mcp.Description("With organization: its public namespace, shared with every person, in place of its own (default false). Not with namespace or cluster."))
	sessionPublicProp := mcp.WithBoolean(argPublic, mcp.Description("With organization: an agent of its public namespace, which every person may start (default false)."))
	modeProp := mcp.WithString(argMode, mcp.Enum(agents.ModeApply, agents.ModeCommit), mcp.Description("apply (default): write live as you; a release applied from git is refused with gitops_owned. commit: open a pull request as you."))
	dryRunProp := mcp.WithBoolean(argDryRun, mcp.Description("Return what the write would do, the manifests and with mode commit the pull request's files, and write nothing (default false)."))
	repositoryProp := mcp.WithString(argRepository, mcp.Description("mode commit: owner/name, only where no Flux Kustomization lists the agent; in an organization only its content or public path. Needs branch."))
	createRepositoryProp := mcp.WithString(argRepository, mcp.Description("mode commit: owner/name, only where agent-manager finds no target; in an organization only its content or public path. Needs branch."))
	branchProp := mcp.WithString(argBranch, mcp.Description("mode commit with repository: the base branch the pull request goes to."))
	pathProp := mcp.WithString(argPath, mcp.Description("mode commit with repository: the directory a Flux Kustomization builds from; files go into its agent-manager/ subdirectory."))

	// Every tool spells out all four hints: mcp-go pre-fills an unset hint with
	// the spec default, so a hint left out ships as a claim. openWorldHint is true
	// where a caller-named GitHub repository or OCI reference is resolved, false
	// for the tools that only read and write this installation's own resources.
	s.AddTool(mcp.NewTool(ToolGetInfo,
		tooldescmcpgo.Describe("Where you can create agents and what this installation offers: managed namespaces, chart, Harness, capabilities.",
			"Call it first: capabilities says whether this installation offers mode commit, the session tools and workload clusters; defaultAgent (namespace/name) is the agent to preselect when starting a session; a portal agent id is <installation>/<namespace>/<name>. Also the service version, the served API versions, the muster URL and Flux settings composed into every agent, and how writes are authenticated."),
		mcp.WithReadOnlyHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(false),
	), t.getInfo)

	s.AddTool(mcp.NewTool(ToolListAgents,
		tooldescmcpgo.Describe("List the agents of a namespace, one summary each: model, Harness, toolset, readiness and how it is managed.",
			"managed: helmrelease is writable; gitops, and unconfirmed (Flux labels unconfirmed, gitOpsUnconfirmed says why), need mode commit; platform is read-only; none is a bare Agent; unknown: Flux unreadable (releaseWithheld). default: true marks the agent to preselect. implicitFullAccess: true: every gateway tool is visible, a toolset is needed (update_agent). toolsetBound: true binds the toolset at session start, else the runtime declares it. Prompt, skills, plugins and values: get_agent."),
		nsProp,
		orgProp,
		mcp.WithBoolean(argPublic, mcp.Description("With organization: its public namespace. Alone: the agents of every public namespace you may list, each with its organization (default false).")),
		clusterProp,
		mcp.WithBoolean(argDetails, mcp.Description("Report every agent in full, as get_agent does (default false). Large: prefer get_agent for the agents you need.")),
		tagsFilterProp,
		mcp.WithReadOnlyHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(false),
	), t.listAgents)

	s.AddTool(mcp.NewTool(ToolGetAgent,
		tooldescmcpgo.Describe("Get one agent: its HelmRelease values, Harness, pinned skills and plugins, toolset and Agent status.",
			"default: true is the installation's default agent, to preselect when starting a session. connectors are the organization's RemoteMCPServers the agent's values bind (extraTools). If you may not read the agent's HelmRelease, you get the Agent alone with releaseWithheld explaining the denial; managed is unknown unless its platform label establishes ownership."),
		mcp.WithString(argName, mcp.Required(), mcp.Description("Agent name")),
		nsProp,
		orgProp,
		publicProp,
		clusterProp,
		mcp.WithReadOnlyHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(false),
	), t.getAgent)

	s.AddTool(mcp.NewTool(ToolCreateAgent,
		tooldescmcpgo.Describe("Create an agent: a HelmRelease of the Generic agent chart. It needs a tool list; confirm its name with the person.",
			"name is the DNS-1123 name the person chose, never derived from displayName. modelConfig must exist (list_model_configs); omitted, the namespace default is written and reported. Skills and plugins are pinned at write time (list_skills) the values pass the chart schema and the API server's dry-run of the rendered objects; a failure writes nothing. "+presetsSentence+" Poll get_agent_status until ready."),
		mcp.WithString(argName, mcp.Required(), mcp.Description("DNS-1123 technical name (max 63 chars): the HelmRelease and Agent name")),
		mcp.WithString(argModelConfig, mcp.Description("Name of an existing kagent ModelConfig in the namespace (list_model_configs); omit for the namespace default")),
		mcp.WithString(argHarness, mcp.Description(harnessDesc)),
		mcp.WithString(argDisplayName, mcp.Description("Friendly Unicode name (max 63 chars), shown by the portal")),
		tagsProp,
		mcp.WithString(argDescription, mcp.Description("What the agent is for")),
		mcp.WithString(argSystemMessage, mcp.Description("System prompt; omit for the chart's default prompt. "+systemMessageLimit)),
		mcp.WithString(argIconURL, mcp.Description("Avatar URL (chart agent.iconUrl, rendered as the ui.giantswarm.io/icon-url annotation); omit unless the installation serves avatars")),
		toolsProp,
		defaultProp,
		toolsetProp,
		skillsProp,
		pluginsProp,
		egressProp,
		policiesProp,
		connectorsProp,
		gitAuthProp,
		defaultWSProp,
		defaultTCProp,
		labelsProp,
		annotationsProp,
		nsProp,
		orgProp,
		publicProp,
		clusterProp,
		modeProp, dryRunProp, createRepositoryProp, branchProp, pathProp,
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(true),
	), t.createAgent)

	expectedGenProp := mcp.WithInteger(argExpectedGen, mcp.Description("The generation get_agent reported: the write is refused with conflict when the agent changed since (omit to write regardless)"))
	addStrict(s, mcp.NewTool(ToolUpdateAgent,
		tooldescmcpgo.Describe("Change what an agent is: name, description, prompt, model, tags, labels, annotations; only fields passed change.",
			"\"\" clears a text field to the chart default; tags, labels, annotations replace the whole value. Reach changes with update_agent_access, approval settings with set_agent_approval. Returns values before and after. A suspended release needs force; GitOps-owned mode commit; platform is refused. Saving drops approval grants of connectors you are not connector admin of."),
		mcp.WithString(argName, mcp.Required(), mcp.Description("Agent name")),
		expectedGenProp,
		mcp.WithString(argDisplayName, mcp.Description("New friendly name; \"\" clears it")),
		tagsReplaceProp,
		mcp.WithString(argDescription, mcp.Description("New description; \"\" clears it")),
		mcp.WithString(argSystemMessage, mcp.Description("New system prompt; \"\" restores the chart default. "+systemMessageLimit)),
		mcp.WithString(argModelConfig, mcp.Description("Name of an existing ModelConfig in the namespace")),
		mcp.WithString(argIconURL, mcp.Description("New avatar URL; \"\" clears it")),
		labelsReplaceProp,
		annotationsReplaceProp,
		mcp.WithBoolean(argForce, mcp.Description("Write even when the HelmRelease is suspended (default false). A GitOps-owned release is never written live: use mode commit")),
		nsProp,
		orgProp,
		publicProp,
		clusterProp,
		modeProp, dryRunProp, repositoryProp, branchProp, pathProp,
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithDestructiveHintAnnotation(true),
		mcp.WithIdempotentHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(false),
		mcp.WithSchemaAdditionalProperties(false),
	), t.updateAgent)

	addStrict(s, mcp.NewTool(ToolUpdateAgentAccess,
		tooldescmcpgo.Describe("Change what an agent can reach: tool list, skills, plugins, egress, connectors, Harness, workspace, toolchains.",
			"Only fields passed change; a list replaces the whole value. "+presetsSentence+" refreshSkills re-pins git skills and plugins. tools keeps carried-over settings; a new Allow over a connector's Ask is refused (set_agent_approval grants it). Saving drops grants of connectors you are not connector admin of. Returns values before and after, grants kept and dropped."),
		mcp.WithString(argName, mcp.Required(), mcp.Description("Agent name")),
		expectedGenProp,
		toolsReplaceProp,
		toolsetReplaceProp,
		mcp.WithString(argHarness, mcp.Description("Move the agent to another Harness of the namespace; \"\" selects the platform Harness. Existing Sessions keep their runtime")),
		skillsReplaceProp,
		pluginsReplaceProp,
		egressReplaceProp,
		policiesReplaceProp,
		connectorsReplaceProp,
		gitAuthReplaceProp,
		refreshSkillsProp,
		defaultWSReplaceProp,
		defaultTCReplaceProp,
		mcp.WithBoolean(argForce, mcp.Description("Write even when the HelmRelease is suspended (default false). A GitOps-owned release is never written live: use mode commit")),
		nsProp,
		orgProp,
		publicProp,
		clusterProp,
		modeProp, dryRunProp, repositoryProp, branchProp, pathProp,
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithDestructiveHintAnnotation(true),
		mcp.WithIdempotentHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(true),
		mcp.WithSchemaAdditionalProperties(false),
	), t.updateAgentAccess)

	addStrict(s, mcp.NewTool(ToolSetAgentApproval,
		tooldescmcpgo.Describe("Set an agent's approval settings: Allow, Ask or Block per tool list entry, and the default.",
			"settings names entries of the agent's tools ({\"tool:x\": \"Allow\"}; \"\" removes a setting); default the list's default. The only way to let an agent skip a connector's Ask: such an Allow needs you to be its connector admin (update mcpservers in its namespace), is recorded as a grant, mode apply only. Saving drops other grants of connectors you are not admin of. An agent calling it is asked first."),
		mcp.WithString(argName, mcp.Required(), mcp.Description("Agent name")),
		expectedGenProp,
		mcp.WithObject(argSettings, mcp.Description("Setting per entry of the agent's tools: Allow, Ask, Block, or \"\" to remove it"),
			mcp.AdditionalProperties(map[string]any{"type": schemaString, "enum": []string{agents.SettingAllow, agents.SettingAsk, agents.SettingBlock, ""}})),
		mcp.WithString(argDefault, mcp.Enum(agents.SettingAllow, agents.SettingAsk, agents.SettingBlock, ""), mcp.Description("The list's default setting; \"\" removes it; omit to keep it")),
		mcp.WithBoolean(argForce, mcp.Description("Write even when the HelmRelease is suspended (default false)")),
		nsProp,
		orgProp,
		publicProp,
		clusterProp,
		modeProp, dryRunProp, repositoryProp, branchProp, pathProp,
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithDestructiveHintAnnotation(true),
		mcp.WithIdempotentHintAnnotation(true),
		mcp.WithOpenWorldHintAnnotation(false),
		mcp.WithSchemaAdditionalProperties(false),
	), t.setAgentApproval)

	s.AddTool(mcp.NewTool(ToolListApprovalGrants,
		tooldescmcpgo.Describe("List approval grants: which agents may run a connector's asking tools without asking, granted by whom.",
			"Each grant names the agent and its display name, the entry (or default), the connector, the tools it covers, who granted it and when. Read as you: without namespace every managed namespace incl. organizations you may list HelmReleases in (unreadable names configured ones you may not, unreadableCount counts failed organizations); with namespace or organization, those agents."),
		mcp.WithString(argNamespace, mcp.Description("Only this installation platform namespace of agents; omit for every managed namespace you may read. Never an organization's: use organization")),
		mcp.WithString(argOrganization, mcp.Description("Only this organization's agents: its name (list_organizations)")),
		publicProp,
		mcp.WithString(argServer, mcp.Description("Only grants on this connector: its muster server key")),
		mcp.WithReadOnlyHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(false),
	), t.listApprovalGrants)

	s.AddTool(mcp.NewTool(ToolDeleteAgent,
		tooldescmcpgo.Describe("Delete an agent: its HelmRelease, which removes the Agent and its muster RemoteMCPServer.",
			"The chart's shared OCIRepository goes too when nothing else in the namespace uses it; the answer says why it was kept. A bare Agent or a suspended release is refused unless force is true; a GitOps-owned one needs mode commit; a platform one (managed: platform) is refused."),
		mcp.WithString(argName, mcp.Required(), mcp.Description("Agent name")),
		mcp.WithBoolean(argForce, mcp.Description("Also delete bare Agent objects and suspended releases (default false). A GitOps-owned release is never deleted live: use mode commit")),
		nsProp,
		orgProp,
		publicProp,
		clusterProp,
		modeProp, dryRunProp, repositoryProp, branchProp, pathProp,
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithDestructiveHintAnnotation(true),
		mcp.WithIdempotentHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(false),
	), t.deleteAgent)

	addStrict(s, mcp.NewTool(ToolMoveAgent,
		tooldescmcpgo.Describe("Move an organization's agent between its organization namespace and its public namespace, as you.",
			"to: public shares it with every person, private takes it back. Writes its HelmRelease in the target with the same values, then deletes the source, and kagent its Sessions, every person's. A model the target lacks becomes its default (modelChange); no default: refused. Needs writes in both namespaces. Moves no MCP server. dryRun names your Sessions that go, counts others' where kagent lets you, tool-list servers outside public namespaces, grants, which stay. A name the target holds is refused."),
		mcp.WithString(argName, mcp.Required(), mcp.Description("Agent name, in both namespaces")),
		mcp.WithString(argOrganization, mcp.Required(), mcp.Description("The organization's name (list_organizations)")),
		mcp.WithString(argTo, mcp.Required(), mcp.Enum(moveToPublic, moveToPrivate), mcp.Description("public: from the organization namespace to its public namespace; private: back")),
		modeProp, dryRunProp,
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithDestructiveHintAnnotation(true),
		mcp.WithIdempotentHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(false),
		mcp.WithSchemaAdditionalProperties(false),
	), t.moveAgent)

	s.AddTool(mcp.NewTool(ToolGetAgentStatus,
		tooldescmcpgo.Describe("One readiness verdict for an agent: ready, progressing, failed or unknown, with a one-line summary.",
			"From the Agent's conditions and warnings, the HelmRelease's conditions and history, and recent Warning events. Poll it after a create or update until ready. No Deployment or pod is involved: agents run as Substrate actors. If you may not read the agent's HelmRelease, the verdict comes from the Agent alone and releaseWithheld says why."),
		mcp.WithString(argName, mcp.Required(), mcp.Description("Agent name")),
		nsProp,
		orgProp,
		publicProp,
		clusterProp,
		mcp.WithReadOnlyHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(false),
	), t.getAgentStatus)

	addStrict(s, mcp.NewTool(ToolValidateAgent,
		tooldescmcpgo.Describe("Dry run of create_agent, or of update_agent with update: true: the manifests and every violation. Writes nothing.",
			"Checks the name, modelConfig (omitted: the default), egressPolicyRefs, connectors, harness and toolset (required for a create), pins the skills and plugins, validates the values against the chart schema and has the API server dry-run the rendered Agent and RemoteMCPServer (its field errors are the errors; an object the caller may not write is a note). mode answers as the write would. With update: true, lists, labels and annotations replace the whole value, as in update_agent."),
		mcp.WithString(argName, mcp.Required(), mcp.Description("Agent name")),
		mcp.WithString(argModelConfig, mcp.Description("ModelConfig name; omitted on a create, the namespace default. The result names the one a create writes, with a note when it is not ResolvedRefs=True")),
		mcp.WithString(argHarness, mcp.Description(harnessDesc)),
		mcp.WithString(argDisplayName, mcp.Description("Friendly name")),
		tagsProp,
		mcp.WithString(argDescription, mcp.Description("Description")),
		mcp.WithString(argSystemMessage, mcp.Description("System prompt. "+systemMessageLimit)),
		mcp.WithString(argIconURL, mcp.Description("Avatar URL")),
		toolsProp,
		defaultProp,
		toolsetProp,
		skillsProp,
		pluginsProp,
		egressProp,
		policiesProp,
		connectorsProp,
		gitAuthProp,
		refreshSkillsProp,
		defaultWSProp,
		defaultTCProp,
		labelsProp,
		annotationsProp,
		mcp.WithObject("approval", mcp.Description("Settings and default for a subsequent set_agent_approval on the proposed tool list. Require valid and approvalChecked before writing."),
			mcp.Properties(map[string]any{
				argSettings: map[string]any{"type": schemaObject, "additionalProperties": map[string]any{"type": schemaString, "enum": []string{agents.SettingAllow, agents.SettingAsk, agents.SettingBlock, ""}}},
				argDefault:  map[string]any{"type": schemaString, "enum": []string{agents.SettingAllow, agents.SettingAsk, agents.SettingBlock, ""}},
			}), mcp.AdditionalProperties(false)),
		expectedGenProp,
		mcp.WithBoolean(argUpdate, mcp.Description("Validate as an update of the existing agent instead of a create (default false)")),
		mcp.WithBoolean(argForce, mcp.Description("With update: validate a change to a suspended HelmRelease anyway (default false). A GitOps-owned release is never written live: use mode commit")),
		nsProp,
		orgProp,
		publicProp,
		clusterProp,
		modeProp,
		mcp.WithReadOnlyHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(true),
		mcp.WithSchemaAdditionalProperties(false),
		mcp.WithOutputSchema[validateAgentOutput](),
	), t.validateAgent)

	s.AddTool(mcp.NewTool(ToolListModelConfigs,
		tooldescmcpgo.Describe("List the ModelConfigs of a namespace: the values create_agent accepts for modelConfig.",
			"Each with provider, model, its Accepted and ResolvedRefs conditions, who manages it, and default: the one create_agent writes when modelConfig is omitted (the single ModelConfig annotated "+apov1alpha1.DefaultModelConfigAnnotation+"=true; none or several is no default), and its settings: displayName, maxTokens, promptCaching (with cacheTTL while on; omitted for a provider without it), credentialSecret/credentialKey of its key (names only). Organization admins write them with set_organization_model."),
		nsProp,
		orgProp,
		publicProp,
		clusterProp,
		mcp.WithReadOnlyHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(false),
	), t.listModelConfigs)

	s.AddTool(mcp.NewTool(ToolListEgressPolicies,
		tooldescmcpgo.Describe("List the EgressPolicies of a namespace: the names create_agent and update_agent accept for egressPolicyRefs.",
			"Each with its origins and, where the egress gateway adds a credential, credentialHeader, credentialSecret and credentialKey: names only, never a value. Read as you; organization admins write them with set_organization_egress_policy. A change to a policy reaches every agent that picks it from its next Session on."),
		nsProp,
		orgProp,
		publicProp,
		clusterProp,
		mcp.WithReadOnlyHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(false),
	), t.listEgressPolicies)

	s.AddTool(mcp.NewTool(ToolListSkills,
		tooldescmcpgo.Describe("Deprecated, use skill-manager's list_skills: the skills agents can mount, per repository with its head commit.",
			"Per repository: the ref read, the commit it resolved to (what a skills entry pins) and each SKILL.md's name, description, path and tags (metadata.tags). Cached briefly; refresh re-reads GitHub. With skill-manager (get_info skillManager) this is its list_skills, as you."),
		mcp.WithString(argRepository, mcp.Description("Only this repository (https://github.com/<owner>/<repo>); default: every configured one")),
		mcp.WithString(argRef, mcp.Description("Git ref to read; default: the default branch (the ref refreshSkills follows). Refused with skill-manager")),
		mcp.WithBoolean(argRefresh, mcp.Description("Bypass the cache (default false)")),
		tagsFilterProp,
		mcp.WithReadOnlyHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(true),
	), t.listSkills)

	s.AddTool(mcp.NewTool(ToolListSessions,
		tooldescmcpgo.Describe("List your conversations with one agent: id, name, state, failure and timestamps.",
			fmt.Sprintf("Read through agentgateway as you. allCreators includes every person's sessions, when the controller authorizes you for it. At most %d sessions are answered at a time; nextPageToken says more follow: list again with it as pageToken.", kagent.MaxListedSessions)),
		mcp.WithString(argName, mcp.Required(), mcp.Description("Agent name")),
		nsProp,
		sessionOrgProp,
		sessionPublicProp,
		mcp.WithBoolean(argAllCreators, mcp.Description("Include every person's sessions of the agent, when the controller authorizes the caller for it (default false)")),
		mcp.WithString(argPageToken, mcp.MaxLength(agents.MaxPageTokenLength), mcp.Description("nextPageToken of the previous answer, with the same name, namespace and allCreators; empty lists from the start")),
		mcp.WithReadOnlyHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(false),
	), t.listSessions)

	s.AddTool(mcp.NewTool(ToolGetSession,
		tooldescmcpgo.Describe("Read a conversation's turns, oldest first. To poll, use lastTurns: 1 until the last turn's state is final.",
			fmt.Sprintf("Final states: COMPLETED, FAILED, CANCELED, REJECTED, INPUT_REQUIRED, AUTH_REQUIRED (answer: send_message). Oldest turns drop to fit maxBytes (default %d; omittedTurns counts them); summary and transcript answer at most %d turns. One turn or tool call whole: get_session_turn. detail full with a large maxBytes answers all turns, far beyond a context window: write it to a file (muster call <tool> --output json, after muster auth login). It holds all the agent saw: customer data.", agents.DefaultSessionMaxBytes, agents.MaxSummaryTurns)),
		mcp.WithString(argSessionID, mcp.Required(), mcp.Description("Session id (from start_session or list_sessions)")),
		mcp.WithString(argDetail, mcp.Enum(agents.DetailSummary, agents.DetailTranscript, agents.DetailFull), mcp.Description("summary (default): per turn messages, state, a stub per tool call; transcript: every message and artifact, tool results as stubs; full: raw A2A tasks")),
		mcp.WithNumber(argLastTurns, mcp.Description("Only the last n turns")),
		maxBytesProp,
		mcp.WithReadOnlyHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(false),
	), t.getSession)

	s.AddTool(mcp.NewTool(ToolGetSessionTurn,
		tooldescmcpgo.Describe("Read one turn of a conversation, or with toolCall one tool call's arguments and full response.",
			"detail: transcript (default) clips tool arguments and gives tool results as stubs (read one with toolCall); full gives the raw A2A objects. If the answer is cut to fit maxBytes, call again with fromMessage set to nextMessage. A large maxBytes can answer more than a context window holds: write it to a file. It holds all the agent saw: customer data."),
		mcp.WithString(argSessionID, mcp.Required(), mcp.Description("Session id")),
		mcp.WithString(argTurn, mcp.Required(), mcp.Description("taskId, index (from 0) or last")),
		mcp.WithString(argDetail, mcp.Enum(agents.DetailTranscript, agents.DetailFull)),
		mcp.WithString(argToolCall, mcp.Description("Index or id of a tool call in this turn")),
		mcp.WithNumber(argFromMessage, mcp.Description("First message index, default 0")),
		maxBytesProp,
		mcp.WithReadOnlyHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(false),
	), t.getSessionTurn)

	s.AddTool(mcp.NewTool(ToolStartSession,
		tooldescmcpgo.Describe("Start a conversation with an agent as you, optionally sending the first message. Read replies with get_session.",
			"Refused with conflict while the agent has no ready revision (get_agent_status). With message it answers once the agent accepted the turn; the agent keeps working. Without it, send the first message with send_message. The agent runs its tools as you, within toolset (the answer's: bound to the session; update_agent applies to new sessions). Pass a requestId and reuse it on a retry: it never starts a second turn."),
		mcp.WithString(argName, mcp.Required(), mcp.Description("Agent name")),
		nsProp,
		sessionOrgProp,
		sessionPublicProp,
		mcp.WithString(argMessage, mcp.Description(fmt.Sprintf("The first user message, text only, at most %d characters; omit it to send the first message with send_message.", agents.MaxSessionMessageLength))),
		mcp.WithString(argRequestID, mcp.Description("Idempotency key (max 128 chars): reuse it on a retry after a lost answer, else a second session starts; a refused start spends it: use a new one.")),
		mcp.WithString(argSessionName, mcp.Description("Display name of the conversation (at most 200 characters); default: unnamed")),
		mcp.WithString(argWorkspaceGrant, mcp.Description("The grant authorize_workspace returned to you: the session works in that workspace, its sandbox bound to you in muster. Others' are refused.")),
		mcp.WithBoolean(argNoWorkspace, mcp.Description("Start without a workspace. With neither it nor workspaceGrant: the agent's defaultWorkspace, as you; a refusal or auth_required starts nothing.")),
		mcp.WithArray(argToolchains, mcp.Description("Toolchains, name[@version] (default latest), mounted at /opt/kagent/tools/<name>; omitted: defaultToolchains, else github. A misfit starts nothing."), mcp.Items(stringSchema)),
		mcp.WithBoolean(argNoToolchains, mcp.Description("Start without toolchains, the agent's defaultToolchains included.")),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(true),
	), t.startSession)

	s.AddTool(mcp.NewTool(ToolSendMessage,
		tooldescmcpgo.Describe("Send the next message of a conversation as you, or answer a turn that waits for input. Read replies with get_session.",
			"Answers once the agent accepted the turn: poll get_session with lastTurns: 1. Refused with conflict while the last turn runs. A turn in INPUT_REQUIRED or AUTH_REQUIRED waits on its input (get_session): answer it with decision, only as the person decided; text alone declines a sign-in URL, giving the text as reason. Another person's session is not_found. Reuse requestId on a retry: it never sends twice."),
		mcp.WithString(argSessionID, mcp.Required(), mcp.Description("Session id (a UUID, from start_session or list_sessions)")),
		mcp.WithString(argMessage, mcp.Description(fmt.Sprintf("The user message, text only, at most %d characters; required unless decision is given, excluded with it.", agents.MaxSessionMessageLength))),
		mcp.WithString(argRequestID, mcp.Description("Idempotency key (max 128 chars): reuse it on a retry after a lost answer, else the message is sent again.")),
		mcp.WithObject(argDecision, mcp.Description("Answers the input of the turn that waits (ids from its input in get_session): exactly one of approvals, answers, urlElicitation."),
			mcp.Properties(decisionProperties), mcp.AdditionalProperties(false)),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(true),
	), t.sendMessage)

	s.AddTool(mcp.NewTool(ToolRenameSession,
		tooldescmcpgo.Describe("Rename one of your conversations.",
			"Another person's session is refused as not_found."),
		mcp.WithString(argSessionID, mcp.Required(), mcp.Description("Session id (a UUID, from start_session or list_sessions)")),
		mcp.WithString(argSessionName, mcp.Required(), mcp.Description("The conversation's new display name (at most 200 characters)")),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(true),
		mcp.WithOpenWorldHintAnnotation(false),
	), t.renameSession)

	s.AddTool(mcp.NewTool(ToolDeleteSession,
		tooldescmcpgo.Describe("Delete one of your conversations and its state for good; it cannot be read back.",
			"Another person's session is refused as not_found. While another operation on it runs, it is refused with conflict: retry shortly. A session bound in muster is unbound; warning says when that failed."),
		mcp.WithString(argSessionID, mcp.Required(), mcp.Description("Session id (a UUID, from start_session or list_sessions)")),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithDestructiveHintAnnotation(true),
		mcp.WithIdempotentHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(false),
	), t.deleteSession)

	s.AddTool(mcp.NewTool(ToolToolchainUsers,
		tooldescmcpgo.Describe("Name who uses a toolchain: the agents whose defaultToolchains name it and the sessions that mount it.",
			"Read as you in every managed namespace, every person's sessions where the controller lets you; what you cannot read is under unreadable. With version only the agents naming that version and the sessions holding its digest. The toolchain-manager's deprecate_toolchain asks it first."),
		mcp.WithString(argName, mcp.Required(), mcp.Description("Toolchain name")),
		mcp.WithString(argVersion, mcp.Description("One version, vX.Y.Z or its image tag X.Y.Z; default every version")),
		mcp.WithReadOnlyHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(false),
	), t.toolchainUsers)

	addOrganizationTools(s, o.orgs, o.urlElicitor, o.log)
	return s
}

func (t *tools) toolchainUsers(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	name, err := req.RequireString(argName)
	if err != nil {
		return errResult(fmt.Errorf("%w: %v", agents.ErrInvalid, err)), nil
	}
	res, err := t.svc.ToolchainUsers(ctx, name, req.GetString(argVersion, ""))
	if err != nil {
		return errResult(err), nil
	}
	return jsonResult(res)
}

type tools struct {
	svc *agents.Service
	// orgs resolves an organization's name to its namespace; nil without
	// the organization tools.
	orgs *organizations.Service
}

// schemaProp is a JSON-schema leaf with a description.
// stringSchema is the JSON Schema of one string item.
var stringSchema = map[string]any{"type": "string"}

// decisionProperties are the properties of send_message's decision, one per
// kind of HITL request a paused turn waits on (agents.Decision).
var decisionProperties = mustSchema(`{
  "approvals": {"type": "array", "description": "One per tool call of a tool_approval_request",
    "items": {"type": "object", "required": ["id", "approved"], "additionalProperties": false, "properties": {
      "id": {"type": "string", "description": "The tool call's id"},
      "approved": {"type": "boolean"},
      "rejectionReason": {"type": "string", "description": "Why it was rejected, told to the agent"}}}},
  "answers": {"type": "object", "description": "Answers an ask_user_request", "required": ["id", "answers"], "additionalProperties": false, "properties": {
    "id": {"type": "string", "description": "The request's id"},
    "answers": {"type": "array", "description": "Per question, in order, the chosen choices or free text", "items": {"type": "array", "items": {"type": "string"}}}}},
  "urlElicitation": {"type": "object", "description": "Answers a url_elicitation_request", "required": ["id", "action"], "additionalProperties": false, "properties": {
    "id": {"type": "string", "description": "The request's id"},
    "action": {"type": "string", "enum": ["accept", "decline", "cancel"], "description": "accept: the person completed it at the URL"}}}
}`)

// mustSchema parses a JSON Schema object literal of this package.
func mustSchema(literal string) map[string]any {
	var out map[string]any
	if err := json.Unmarshal([]byte(literal), &out); err != nil {
		panic(fmt.Sprintf("schema literal: %v", err))
	}
	return out
}

func schemaProp(typ, desc string) map[string]any {
	return map[string]any{"type": typ, argDescription: desc}
}

func (t *tools) getInfo(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	return jsonResult(t.svc.Info(ctx))
}

func (t *tools) listAgents(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	filter, err := tagsArg(req)
	if err != nil {
		return errResult(err), nil
	}
	public, err := publicArg(req)
	if err != nil {
		return errResult(err), nil
	}
	if public && req.GetString(argOrganization, "") == "" && req.GetString(argNamespace, "") == "" && req.GetString(argCluster, "") == "" {
		return t.listPublicAgents(ctx, filter, req.GetBool(argDetails, false))
	}
	loc, org, err := t.place(ctx, req, true)
	if err != nil {
		return errResult(err), nil
	}
	list, err := t.svc.List(ctx, loc, filter)
	if err != nil {
		return errResult(err), nil
	}
	if req.GetBool(argDetails, false) {
		return jsonResultIn(map[string]any{fieldAgents: list}, org)
	}
	return jsonResultIn(map[string]any{fieldAgents: agents.Summaries(list)}, org)
}

func (t *tools) getAgent(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	name, err := req.RequireString(argName)
	if err != nil {
		return errResult(fmt.Errorf("%w: %v", agents.ErrInvalid, err)), nil
	}
	loc, org, err := t.place(ctx, req, true)
	if err != nil {
		return errResult(err), nil
	}
	a, err := t.svc.Get(ctx, loc, name)
	if err != nil {
		return errResult(err), nil
	}
	return jsonResultIn(a, org)
}

// specFromArgs binds the flat tool arguments to a Spec.
func specFromArgs(req mcp.CallToolRequest) (agents.Spec, error) {
	var s agents.Spec
	if err := req.BindArguments(&s); err != nil {
		return s, fmt.Errorf("%w: %v", agents.ErrInvalid, err)
	}
	return s, nil
}

func (t *tools) createAgent(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	s, err := specFromArgs(req)
	if err != nil {
		return errResult(err), nil
	}
	var org addressed
	if s.Location, org, err = t.place(ctx, req, true); err != nil {
		return errResult(err), nil
	}
	res, err := t.svc.Create(ctx, s)
	if err != nil {
		return errResult(err), nil
	}
	return jsonResultIn(res, org)
}

// The fields each update tool takes: update_agent what the agent is,
// update_agent_access what it can reach, set_agent_approval its approval
// settings. muster's floors and governance
// match the tools by name, so a field belongs to exactly one tool.
var (
	describingArgs = []string{argDisplayName, argTags, argDescription, argSystemMessage, argModelConfig, argIconURL, argLabels, argAnnotations}
	accessArgs     = []string{argTools, argToolset, argHarness, argSkills, argPlugins, argEgress, argEgressPolicies, argConnectors, argGitAuthSecret, argRefreshSkills, argDefaultWS, argDefaultTC}
	approvalArgs   = []string{argDefault, argSettings}
)

// addStrict registers a tool that takes only the arguments it declares: JSON binding matches field names case-insensitively, so an
// argument another tool owns, written in another case ("Toolset", "EGRESS"),
// would otherwise reach the agent through this tool. An argument another
// split tool owns is refused naming that tool; any other undeclared one is
// refused as unknown.
func addStrict(s *mcpserver.MCPServer, tool mcp.Tool, handler mcpserver.ToolHandlerFunc) {
	declared := tool.InputSchema.Properties
	s.AddTool(tool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := req.GetArguments()
		if slices.Contains([]string{ToolUpdateAgent, ToolUpdateAgentAccess, ToolSetAgentApproval}, tool.Name) {
			if err := refuseOtherToolsArgs(tool.Name, args); err != nil {
				return errResult(err), nil
			}
		}
		var unknown []string
		for key := range args {
			// Removed arguments are refused with their own message later.
			if _, ok := declared[key]; !ok && key != "toolNames" && key != "runtime" {
				unknown = append(unknown, key)
			}
		}
		if len(unknown) > 0 {
			slices.Sort(unknown)
			return errResult(fmt.Errorf("%w: %s does not take %s: argument names are exact and case-sensitive (describe the tool for its arguments)", agents.ErrInvalid, tool.Name, strings.Join(unknown, ", "))), nil
		}
		return handler(ctx, req)
	})
}

// refuseOtherToolsArgs refuses the arguments that belong to another of the
// split update tools, naming it.
func refuseOtherToolsArgs(tool string, args map[string]any) error {
	owners := []struct {
		tool string
		args []string
	}{{ToolUpdateAgent, describingArgs}, {ToolUpdateAgentAccess, accessArgs}, {ToolSetAgentApproval, approvalArgs}}
	var refused []string
	for _, owner := range owners {
		if owner.tool == tool {
			continue
		}
		for _, arg := range owner.args {
			if _, ok := args[arg]; ok {
				refused = append(refused, fmt.Sprintf("%s does not take %s: use %s", tool, arg, owner.tool))
			}
		}
	}
	if len(refused) == 0 {
		return nil
	}
	slices.Sort(refused)
	return fmt.Errorf("%w: %s. Since tool approval, update_agent changes what an agent is, update_agent_access what it can reach and set_agent_approval its approval settings", agents.ErrInvalid, strings.Join(refused, "; "))
}

// bindUpdate binds an update tool's arguments after refusing the other
// tools' ones. The raw arguments are bound so an explicit "" (clear)
// survives.
func bindUpdate(tool string, req mcp.CallToolRequest) (agents.Update, error) {
	var upd agents.Update
	if err := refuseOtherToolsArgs(tool, req.GetArguments()); err != nil {
		return upd, err
	}
	if err := req.BindArguments(&upd); err != nil {
		return upd, fmt.Errorf("%w: %v", agents.ErrInvalid, err)
	}
	if upd.Name == "" {
		return upd, fmt.Errorf("%w: name is required", agents.ErrInvalid)
	}
	return upd, nil
}

func (t *tools) updateAgent(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	return t.update(ctx, ToolUpdateAgent, req)
}

func (t *tools) updateAgentAccess(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	return t.update(ctx, ToolUpdateAgentAccess, req)
}

func (t *tools) update(ctx context.Context, tool string, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	upd, err := bindUpdate(tool, req)
	if err != nil {
		return errResult(err), nil
	}
	loc, org, err := t.place(ctx, req, true)
	if err != nil {
		return errResult(err), nil
	}
	upd.Location = loc
	res, err := t.svc.UpdateAs(ctx, tool, upd)
	if err != nil {
		return errResult(err), nil
	}
	return jsonResultIn(res, org)
}

func (t *tools) setAgentApproval(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var in agents.SetApproval
	args := req.GetArguments()
	for key := range args {
		if slices.Contains(describingArgs, key) || slices.Contains(accessArgs, key) {
			if err := refuseOtherToolsArgs(ToolSetAgentApproval, args); err != nil {
				return errResult(err), nil
			}
		}
	}
	if err := req.BindArguments(&in); err != nil {
		return errResult(fmt.Errorf("%w: %v", agents.ErrInvalid, err)), nil
	}
	loc, org, err := t.place(ctx, req, true)
	if err != nil {
		return errResult(err), nil
	}
	in.Location = loc
	res, err := t.svc.SetApproval(ctx, in)
	if err != nil {
		return errResult(err), nil
	}
	return jsonResultIn(res, org)
}

func (t *tools) listApprovalGrants(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var (
		ns  string
		org addressed
		err error
	)
	// public alone is refused by place, never read as every namespace.
	if req.GetString(argNamespace, "") != "" || req.GetString(argOrganization, "") != "" || req.GetArguments()[argPublic] != nil {
		var loc agents.Location
		if loc, org, err = t.place(ctx, req, false); err != nil {
			return errResult(err), nil
		}
		ns = loc.Namespace
	}
	grants, err := t.svc.ListApprovalGrants(ctx, ns, req.GetString(argServer, ""))
	if err != nil {
		return errResult(err), nil
	}
	return jsonResultIn(grants, org)
}

func (t *tools) deleteAgent(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	name, err := req.RequireString(argName)
	if err != nil {
		return errResult(fmt.Errorf("%w: %v", agents.ErrInvalid, err)), nil
	}
	var w agents.WriteOptions
	if err := req.BindArguments(&w); err != nil {
		return errResult(fmt.Errorf("%w: %v", agents.ErrInvalid, err)), nil
	}
	loc, org, err := t.place(ctx, req, true)
	if err != nil {
		return errResult(err), nil
	}
	res, err := t.svc.Delete(ctx, loc, name, req.GetBool(argForce, false), w)
	if err != nil {
		return errResult(err), nil
	}
	return jsonResultIn(res, org)
}

func (t *tools) getAgentStatus(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	name, err := req.RequireString(argName)
	if err != nil {
		return errResult(fmt.Errorf("%w: %v", agents.ErrInvalid, err)), nil
	}
	loc, org, err := t.place(ctx, req, true)
	if err != nil {
		return errResult(err), nil
	}
	st, err := t.svc.Status(ctx, loc, name)
	if err != nil {
		return errResult(err), nil
	}
	return jsonResultIn(st, org)
}

type validateAgentOutput struct {
	agents.ValidateResult
	Organization string `json:"organization,omitempty"`
	Public       bool   `json:"public,omitempty"`
}

func supportsStructuredOutput(ctx context.Context) bool {
	return mcpserver.RequestProtocolVersion(ctx) >= mcp.ProtocolVersion20250618
}

func validationOutputSchemaForProtocol(ctx context.Context, tools []mcp.Tool) []mcp.Tool {
	if !supportsStructuredOutput(ctx) {
		for i := range tools {
			if tools[i].Name == ToolValidateAgent {
				tools[i].OutputSchema = mcp.ToolOutputSchema{}
				break
			}
		}
	}
	return tools
}

func (t *tools) validateAgent(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	loc, org, err := t.place(ctx, req, true)
	if err != nil {
		return errResult(err), nil
	}
	var res *agents.ValidateResult
	if req.GetBool(argUpdate, false) {
		var preview struct {
			agents.Update
			Approval *agents.ApprovalChange `json:"approval"`
		}
		if err := req.BindArguments(&preview); err != nil {
			return errResult(fmt.Errorf("%w: %v", agents.ErrInvalid, err)), nil
		}
		preview.Location = loc
		res, err = t.svc.ValidateUpdateAs(ctx, ToolUpdateAgentAccess, preview.Update, preview.Approval)
	} else {
		var preview struct {
			agents.Spec
			Approval *agents.ApprovalChange `json:"approval"`
		}
		if err := req.BindArguments(&preview); err != nil {
			return errResult(fmt.Errorf("%w: %v", agents.ErrInvalid, err)), nil
		}
		preview.Location = loc
		res, err = t.svc.ValidateCreateWithApproval(ctx, preview.Spec, preview.Approval)
	}
	if err != nil {
		return errResult(err), nil
	}
	output := org.result(res)
	if supportsStructuredOutput(ctx) {
		return mcp.NewToolResultStructuredOnly(output), nil
	}
	return jsonResult(output)
}

func (t *tools) listModelConfigs(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	loc, org, err := t.place(ctx, req, true)
	if err != nil {
		return errResult(err), nil
	}
	list, err := t.svc.ListModelConfigs(ctx, loc)
	if err != nil {
		return errResult(err), nil
	}
	return jsonResultIn(map[string]any{"modelConfigs": list}, org)
}

func (t *tools) listEgressPolicies(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	loc, org, err := t.place(ctx, req, true)
	if err != nil {
		return errResult(err), nil
	}
	list, err := t.svc.ListEgressPolicies(ctx, loc)
	if err != nil {
		return errResult(err), nil
	}
	return jsonResultIn(map[string]any{"egressPolicies": list}, org)
}

func (t *tools) listSkills(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	filter, err := tagsArg(req)
	if err != nil {
		return errResult(err), nil
	}
	res, err := t.svc.ListSkills(ctx, req.GetString(argRepository, ""), req.GetString(argRef, ""), req.GetBool(argRefresh, false), filter)
	if err != nil {
		return errResult(err), nil
	}
	return jsonResult(res)
}

func (t *tools) listSessions(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	name, err := req.RequireString(argName)
	if err != nil {
		return errResult(fmt.Errorf("%w: %v", agents.ErrInvalid, err)), nil
	}
	loc, org, err := t.place(ctx, req, false)
	if err != nil {
		return errResult(err), nil
	}
	res, err := t.svc.ListSessions(ctx, loc.Namespace, name, req.GetBool(argAllCreators, false), req.GetString(argPageToken, ""))
	if err != nil {
		return errResult(err), nil
	}
	return jsonResultIn(res, org)
}

func (t *tools) getSession(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var in agents.SessionQuery
	if err := req.BindArguments(&in); err != nil {
		return errResult(fmt.Errorf("%w: %v", agents.ErrInvalid, err)), nil
	}
	res, err := t.svc.GetSession(ctx, in)
	if err != nil {
		return errResult(err), nil
	}
	return jsonResult(res)
}

func (t *tools) getSessionTurn(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var in agents.TurnQuery
	if err := req.BindArguments(&in); err != nil {
		return errResult(fmt.Errorf("%w: %v", agents.ErrInvalid, err)), nil
	}
	res, err := t.svc.GetSessionTurn(ctx, in)
	if err != nil {
		return errResult(err), nil
	}
	return jsonResult(res)
}

func (t *tools) sendMessage(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var in agents.SendMessage
	if err := req.BindArguments(&in); err != nil {
		return errResult(fmt.Errorf("%w: %v", agents.ErrInvalid, err)), nil
	}
	res, err := t.svc.SendMessage(ctx, in)
	if err != nil {
		return errResult(err), nil
	}
	return jsonResult(res)
}

func (t *tools) renameSession(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	id, err := req.RequireString(argSessionID)
	if err != nil {
		return errResult(fmt.Errorf("%w: %v", agents.ErrInvalid, err)), nil
	}
	name, err := req.RequireString(argSessionName)
	if err != nil {
		return errResult(fmt.Errorf("%w: %v", agents.ErrInvalid, err)), nil
	}
	res, err := t.svc.RenameSession(ctx, id, name)
	if err != nil {
		return errResult(err), nil
	}
	return jsonResult(res)
}

func (t *tools) deleteSession(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	id, err := req.RequireString(argSessionID)
	if err != nil {
		return errResult(fmt.Errorf("%w: %v", agents.ErrInvalid, err)), nil
	}
	res, err := t.svc.DeleteSession(ctx, id)
	if err != nil {
		return errResult(err), nil
	}
	return jsonResult(res)
}

func (t *tools) startSession(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var in agents.StartSession
	if err := req.BindArguments(&in); err != nil {
		return errResult(fmt.Errorf("%w: %v", agents.ErrInvalid, err)), nil
	}
	loc, org, err := t.place(ctx, req, false)
	if err != nil {
		return errResult(err), nil
	}
	in.Namespace = loc.Namespace
	res, err := t.svc.StartSession(ctx, in)
	if err != nil {
		return errResult(err), nil
	}
	return jsonResultIn(res, org)
}

func jsonResult(v any) (*mcp.CallToolResult, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("encode result: %v", err)), nil
	}
	return mcp.NewToolResultText(string(data)), nil
}

// statusGrantRequired is muster's provider App contract: a tool result whose
// structured status it is names, under apps, the Apps the call needs.
const statusGrantRequired = "grant_required"

// errResult answers "<code>: <message>". A domain error's message leads with
// its sentinel ("forbidden: create HelmRelease …"); that lead is dropped so
// the code stands once. A missing provider App grant also carries
// {"status": "grant_required", "apps": [<app>]} as structured content, which
// muster answers with the App's sign-in, and that content serialized in a
// second text block.
func errResult(err error) *mcp.CallToolResult {
	if grant, ok := errors.AsType[*agents.GrantRequiredError](err); ok {
		structured := map[string]any{"status": statusGrantRequired, "apps": []string{grant.App}, "message": grant.Reason}
		res := mcp.NewToolResultError(statusGrantRequired + ": " + grant.Reason)
		res.StructuredContent = structured
		if serialized, marshalErr := json.Marshal(structured); marshalErr == nil {
			res.Content = append(res.Content, mcp.NewTextContent(string(serialized)))
		}
		return res
	}
	_, code, sentinel := classify(err)
	msg := err.Error()
	if sentinel != nil {
		msg = strings.TrimPrefix(msg, sentinel.Error()+": ")
	}
	return mcp.NewToolResultError(code + ": " + msg)
}

// tagsArg reads the tags filter of list_agents and list_skills: a list of
// strings or one string, each value split on commas, as the REST query is.
// Any other type is refused, so a malformed filter never lists everything.
func tagsArg(req mcp.CallToolRequest) (tags.Filter, error) {
	switch v := req.GetArguments()[argTags].(type) {
	case nil:
		return nil, nil
	case string:
		return tags.NewFilter([]string{v}), nil
	case []any:
		values := make([]string, 0, len(v))
		for _, item := range v {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("%w: tags must be strings", agents.ErrInvalid)
			}
			values = append(values, s)
		}
		return tags.NewFilter(values), nil
	default:
		return nil, fmt.Errorf("%w: tags must be a list of strings or a string", agents.ErrInvalid)
	}
}
