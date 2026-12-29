# agent-manager

OAuth client registration: CIMD is enabled by default. DCR is deprecated by MCP
2026-07-28 and remains a compatibility fallback. See
[registration, consent, egress and TLS configuration](docs/oauth-client-registration.md).


[![CircleCI](https://dl.circleci.com/status-badge/img/gh/giantswarm/agent-manager/tree/main.svg?style=shield)](https://dl.circleci.com/status-badge/redirect/gh/giantswarm/agent-manager/tree/main)

Agent lifecycle service for the Giant Swarm Agent Platform: the write surface
for **agents themselves**, the sibling of [model-manager](https://github.com/giantswarm/model-manager)
(models) next to muster's own management tools (MCP servers, workflows).

On the platform an agent is a Flux `HelmRelease` of the Generic
[`agent` chart](https://github.com/giantswarm/agent) (4.x). One release
renders one `api.kagent.dev/v1alpha3` `Agent` of kagent 2 (the template under
`spec.template.inline`, the Harness by name in `spec.harnessRef`) plus the
agent's own muster `RemoteMCPServer`, from the shared per-namespace
`OCIRepository` of that chart, tracking it at `>=4.0.0-0 <5.0.0-0`. That is exactly what the portal's create
flow composes; agent-manager composes the same two objects from a small,
curated argument set, pins every skill to an immutable source, validates the
values against the chart's `values.schema.json` and has the API server dry-run
the objects the chart renders from them **before** anything is applied, and
reads an agent back from its Agent object, its RemoteMCPServer and its
owning HelmRelease (Flux provenance labels). Readiness is the Agent's own
`status.conditions`; there is no per-agent Deployment or pod, agents run as
Substrate actors.

The same operations are exposed twice from one process:

- **REST/JSON** under `/api/v1` for the portal backend — contract in
  [`api/openapi.yaml`](api/openapi.yaml), also served at `/api/v1/openapi.yaml`.
- **MCP** (streamable HTTP, `/mcp`) for muster — tools `get_info`,
  `list_agents`, `get_agent`, `create_agent`, `update_agent`, `delete_agent`,
  `get_agent_status`, `validate_agent`, `list_model_configs`, `list_egress_policies`, `list_skills`,
  `list_sessions`, `get_session`, `get_session_turn`, `start_session`, `send_session_message`
  (through muster: `x_agent-manager_<tool>`). Every tool sets all four
  annotations: read-only, destructive, idempotent and open-world (true for the
  tools that resolve a caller-named GitHub repository or OCI reference).
  Every description starts with a summary line of at most 120 runes, all
  muster's discovery shows, then the details; [`docs/tools.md`](docs/tools.md)
  has every description and input schema, kept current by a test.

Part of the [Agent Control Plane epic](https://github.com/giantswarm/giantswarm/issues/36796)
("create and manage versioned agents"): the reconciler half is the `agent`
chart plus Flux helm-controller and the kagent controller, this is the
MCP-server-writer half.

## API at a glance

| Operation | REST | MCP tool | Writes |
|---|---|---|---|
| Version, chart (OCI URL, `>=4.0.0-0 <5.0.0-0` range, latest version, schema in use), managed namespaces, capabilities, API versions, platform Harness, muster URL, identity | `GET /api/v1/info` | `get_info` | no |
| Agents of a namespace (Agent objects + HelmReleases of the chart not rendered yet), one summary each: display name, description, model config, Harness, toolset, readiness, management mode, and a suspended, deleting or failing release; `details` reports each in full; `tags` keeps those with any of them | `GET /api/v1/agents?namespace=[&details=true&tags=]` | `list_agents` | no |
| One agent with its HelmRelease values, Harness, pinned skills and plugins, toolset and the Agent's status | `GET /api/v1/agents/{ns}/{name}` | `get_agent` | no |
| Create: OCIRepository (when missing) + HelmRelease, after skill pinning, schema, ModelConfig and Harness validation | `POST /api/v1/agents` | `create_agent` | HelmRelease, OCIRepository |
| Update: merge into the HelmRelease values (`refreshSkills` re-pins git skills), validate, update. Over MCP split in three: `update_agent` (what it is), `update_agent_access` (what it reaches), `set_agent_approval`; see [tool approval](docs/tool-approval.md) | `PATCH /api/v1/agents/{ns}/{name}[?force=true]` | `update_agent`, `update_agent_access`, `set_agent_approval` | HelmRelease, approval grants |
| The approval grants of a namespace's agents (a connector admin's Allow over that connector's Ask), optionally of one connector | — | `list_approval_grants` | no |
| Delete: the HelmRelease; the OCIRepository only when nothing else references it | `DELETE /api/v1/agents/{ns}/{name}[?force=true&mode=&dryRun=]` | `delete_agent` | HelmRelease, OCIRepository, (bare Agent with force) |
| Move an organization's agent between its organization namespace and its public namespace: its HelmRelease written in the target with the same values (a model the target lacks becomes the target's default model, named in `modelChange`), then the source's deleted; see [public namespaces](docs/public-namespaces.md#moving-an-agent-between-the-two-namespaces) | — | `move_agent` | HelmRelease (both namespaces) |
| Status verdict: the Agent's conditions, HelmRelease conditions/history, Warning events | `GET /api/v1/agents/{ns}/{name}/status` | `get_agent_status` | no |
| Dry run of create/update: pinned skills, composed manifests + every violation | `POST /api/v1/agents/validate` | `validate_agent` | no |
| kagent ModelConfigs of a namespace, with the namespace default (`default`), their `accepted` and `resolvedRefs` conditions and their `displayName`, `maxTokens`, `promptCaching` and `cacheTTL`, and the `credentialSecret` and `credentialKey` of their API key (names only) | `GET /api/v1/modelconfigs?namespace=` | `list_model_configs` | no |
| kagent EgressPolicies of a namespace, read as the caller: each origin and, with a credential, its `credentialHeader` with `credentialSecret` and `credentialKey` or `credentialProvider` (`name`, `path`; names only, never a value), its `overrides` (`pathPrefix` with a credential named the same way), and `curated` for a policy the platform curates (label `agent-platform.giantswarm.io/curated: "true"`) or agent-platform-operator's copy of one (label `agent-platform.giantswarm.io/organization-object`): read-only, no agent-manager write changes or deletes it, and an agent whose own origins would render as one is refused | `GET /api/v1/egresspolicies?namespace=` | `list_egress_policies` | no |
| Skills (`SKILL.md`) of the configured GitHub repositories, grouped by repository with its head commit, tags from `metadata.tags`; `tags` keeps those with any of them | `GET /api/v1/skills[?repository=&ref=&refresh=&tags=]` | `list_skills` | no |
| Sessions of an agent, as the caller (`SessionService/ListSessions`; `allCreators` when the controller grants it) | `GET /api/v1/agents/{ns}/{name}/sessions[?allCreators=true][&pageToken=…]` | `list_sessions` | no |
| Start a session: create it (in a workspace with `workspaceGrant`), send the first message when one is given and answer once the turn is accepted; without `message` only create it | `POST /api/v1/agents/{ns}/{name}/sessions` | `start_session` | a kagent Session |
| Send the next message of one of the caller's sessions and answer once the turn is accepted, or ask the person to answer a turn that waits for input | — | `send_session_message` | the session's conversation |
| One session and its conversation, one turn per A2A task of its context, oldest first, within `maxBytes`: a summary per turn by default, a transcript or the raw tasks on request | `GET /api/v1/sessions/{id}[?detail=&lastTurns=&maxBytes=]` | `get_session` | no |
| One turn of a session: its messages, paged within `maxBytes`, or one tool call whole | `GET /api/v1/sessions/{id}/turns/{turn}[?detail=&toolCall=&fromMessage=&maxBytes=]` | `get_session_turn` | no |
| Rename one of the caller's sessions (`SessionService/UpdateSessionName`) | `PATCH /api/v1/sessions/{id}` | `rename_session` | the kagent Session |
| Delete one of the caller's sessions and its runtime state | `DELETE /api/v1/sessions/{id}` | `delete_session` | the kagent Session |
| Health | `GET /healthz`, `GET /readyz` | — | no |

The MCP tools take an organization by its name, `organization`, and never an
organization's namespace: agent-manager finds the namespace in the
`agentPlatform` entry of the `Organization`'s `status.namespaces`, and every
answer about an organization's object names the organization. An agent tool's `namespace` is a
platform namespace of the installation, or with `cluster` the namespace on the
workload cluster. The REST paths above still take a namespace.

The three writes take `dryRun` and `mode` (`apply` | `commit`, see
[Write modes](#write-modes-apply-and-commit)); in commit mode the "Writes"
column is files of a pull request, nothing live. `validate_agent` takes
`mode` too and answers as the write would.

Errors are RFC 9457 problems with a stable `code`: `not_found`, `invalid_request`,
`conflict`, `gitops_owned`, `forbidden`, `invalid_token`, `grant_required`,
`auth_required`, `unsupported`, `already_exists`, `approval_unavailable` or
`backend_error` (see [Errors](docs/errors.md));
`unsupported` (501) is something this installation is not configured for,
`backend_error` (502) a failure of the API server, Git or a store behind it;
`already_exists` (409) a create of an organization model, connector or egress
policy whose name is taken (`set_organization_model`,
`set_organization_connector` or `set_organization_egress_policy` with
`create`), also when the call is repeated after the person entered its
credential;
`conflict` (409) covers an agent that "exists already", "suspended" and "bare
Agent", the cases `force` overrides where documented;
`gitops_owned` (409) is an apply-mode write to a release, or an
organization's object, applied from git,
`grant_required` (403) a call without the caller's grant of the provider App in
`apps`, such as a commit;
`auth_required` (403) one that needs their sign-in to another server; `invalid_token` (401) the caller's own token, and no other
credential.

## What an agent is made of

`create_agent` takes the technical **name** (a DNS-1123 label the caller
chose and confirmed — the service never derives one from a display name, per
the creating-agents PRD), the **toolset** (required, see below), and
optionally `modelConfig` (see [The default model](#the-default-model)),
`harness`, `displayName`, `tags`, `description`, `systemMessage`,
`iconUrl`, `skills` and `plugins` (see below), `egress` (the origins the
agent may reach besides what its revision compiles: HTTP(S) origins such as
`https://github.com:443` or `https://*.githubusercontent.com`, and
`tls://<host>:<port>` with a required port, such as `tls://db.example.com:5432`,
TLS the egress gateway forwards without decrypting it; a host pattern and port
take one protocol; chart `agent.egress`, the EgressPolicy `<agent>-egress`
the Agent references), `egressPolicyRefs` (names of the namespace's
EgressPolicies whose origins, and credential headers, the agent may also
reach; each must exist, read as the caller, and `list_egress_policies` lists
them; anyone who may write the agent may pick a curated platform policy; chart `agent.egressPolicyRefs` from 2.3.0, the Agent's
`spec.egressPolicyRefs`; a change to a policy reaches the agent's sessions, running
ones too, without an update; see [The person's
credentials in a session](#the-persons-credentials-in-a-session) for a policy
that takes one from a credential provider), `connectors` (names of the organization's own
connectors, the RemoteMCPServers of the agent's organization namespace that
`list_organization_connectors` lists; each must exist, read as the caller,
and becomes one `extraTools` entry `{mcp: {server: {kind: RemoteMCPServer,
name}}}` that the chart binds after the muster binding; kagent's binding has
no namespace field, so a name with a namespace or a kind part is refused, and
kagent adds the connector's origin to the agent's egress itself; an agent on a
coding Harness, in a namespace that is no organization namespace or on a
workload cluster takes none, and neither does one whose values set
`extraAgentSpec.tools`, which replaces the rendered tool list; an agent's own
muster RemoteMCPServer, or another agent's (one rendered with an Agent of its
name by the same HelmRelease, as Flux's `helm.toolkit.fluxcd.io/name` and
`helm.toolkit.fluxcd.io/namespace` labels say, whatever labels or muster URL
the agent's values set; `list_organization_connectors` marks it
`musterBindingOf`), is no connector; `update_agent` replaces the connector entries,
keeps every other `extraTools` entry, and `[]` removes them (an empty
`extraTools` list stays); `update_agent` refuses `connectors` on a HelmRelease
with `spec.valuesFrom`, whose values can bind tools that agent-manager neither
reads nor keeps; `get_agent` and
`list_agents` report them as `connectors`), `labels`, `annotations`,
`namespace`. It emits only what was set so the chart's defaults apply to
everything else (the portal's rule) plus the platform's own two values, the
Harness (`agent.harness`) and, when configured, the muster URL (`muster.url`),
and composes:

```yaml
apiVersion: source.toolkit.fluxcd.io/v1
kind: OCIRepository
metadata: {name: agent, namespace: kagent}
spec: {interval: 30m, url: oci://gsoci.azurecr.io/charts/giantswarm/agent, ref: {semver: '>=4.0.0-0 <5.0.0-0'}}
---
apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata: {name: coder, namespace: kagent}
spec:
  interval: 10m
  chartRef: {kind: OCIRepository, name: agent, namespace: kagent}
  values:
    agent:
      name: coder
      displayName: Coder
      systemMessage: …
      harness: claude
      egress: [https://github.com:443, "https://*.githubusercontent.com"]
      egressPolicyRefs: [go-modules]
    modelConfig: {name: anthropic-sonnet}
    skills:
      - {name: runbooks, path: runbooks, git: {url: https://github.com/giantswarm/agent-skills, commit: 0123456789abcdef0123456789abcdef01234567}}
      - {name: kubectl, oci: ghcr.io/giantswarm/skills/kubectl@sha256:5b0b…1270}
    plugins:
      - {git: {url: https://github.com/giantswarm/agent-skills, commit: fedcba9876543210fedcba9876543210fedcba98}, path: bundles/sre, skills: [triage, postmortem]}
    tools: [preset:read-only, workflow:incident-triage]
    muster: {url: http://muster.agent-platform.svc.cluster.local:8090/mcp}
```

The chart renders the `Agent` (`spec.harnessRef.name: <agent.harness>`, `spec.egressPolicyRefs:
[{name: …}]` from `agent.egressPolicyRefs`, then `<agent>-egress`, the
EgressPolicy it renders from `agent.egress`; under `spec.template.inline` the
`description`, `systemPrompt`, `modelConfig`,
`skills[]`, `plugins[]` and the muster binding; the annotations
`ui.giantswarm.io/display-name`, `ui.giantswarm.io/icon-url` and
`ui.giantswarm.io/tags`) and the
agent's own `RemoteMCPServer` (named after the agent, pointing at muster,
carrying the toolset header). No admission label is involved: the Agent
selects its Harness by name. ModelConfigs, their Secrets and the Harnesses are
platform-admin owned (an organization's admins own its ModelConfigs):
agent-manager only reads them, apart from `set_organization_model`.

## The default model

A namespace's default model is the one ModelConfig there annotated
`agent-platform.giantswarm.io/is-default-model-config: "true"`, as with the
default IngressClass: none annotated, or more than one, is no default.
`list_model_configs` and `GET /api/v1/modelconfigs` report it as
`default: true`, next to each ModelConfig's `accepted` and `resolvedRefs`
conditions.

- `create_agent` and `POST /api/v1/agents` take `modelConfig` optionally. A
  named one must exist in the namespace (the refusal lists the valid ones).
  Omitted, the default's name is written into the agent, so the agent stays
  on that model when the default moves, and the result reports it as
  `modelConfig` with `modelConfigFromDefault: true`. Without a default the
  create is refused, naming the namespace's ModelConfigs (and the marked
  ones when there are several); a namespace without any says who adds one.
- `update_agent` never resolves the default: it keeps the agent's model
  unless `modelConfig` names another.
- `validate_agent` reports in `modelConfig` the model a create would write,
  and adds a `notes` entry when that ModelConfig is not `ResolvedRefs=True`
  (its key Secret missing, say). The create is not refused for it.
- `--default-model-agent` (chart: `defaultAgentModel.agent`) names one Agent
  of `--kagent-namespace` whose empty `modelConfig` is filled with the default,
  checked every 30s, like a default StorageClass fills a PVC. Once set, by
  anyone, it is never changed. Several marked: a warning, nothing.

## The Harness and plugins

An agent runs on the platform Harness (`kagent`, the Go ADK) unless
`create_agent` names another Harness of the namespace in `harness`; the name
must be a Harness that exists there (the refusal lists the ones that do).
`update_agent` with `harness` moves an existing agent to another Harness of
its namespace after the checks a create on that Harness runs (model protocol,
plugins, egress, bindings); nothing is written when one fails, and
`validate_agent` with `update: true` lists them. Moving from a coding Harness
to a `kagent` one drops the coding Harness's egress list, the curated
EgressPolicies that carry its origins and the prompt note.
Sessions that exist keep the revision they started on; new Sessions start on
the new Harness once its revision is Ready. A Harness's runtime is the one key of its spec:
`kagent` (the Go ADK), `claude` (Claude Code), `codex` (Codex) or `byo` (an
image of its own, such as omp). On every runtime but `kagent` the agent is a
coding agent: it runs a coding CLI as a session, and its skills and plugins
are that CLI's.

### Guards on a coding Harness

A coding agent runs a coding CLI with a shell in its sandbox, so
`validate_agent`, `create_agent` and `update_agent` hold an agent on a
Harness whose runtime is not `kagent` to these rules, so a Harness added later
inherits them (an agent on a kagent Harness is not touched). Its toolset is
the person's choice, as on any other agent: any muster tool, preset, server or
workflow, write tools included, and muster authorizes every call as the
person.

- **No `requireApproval` and no bindings beside muster's**
  (`muster.requireApproval`, `extraTools`, `extraAgentSpec.tools`): it
  reaches its tools through muster only, and approval is no boundary
  against a coding CLI, which can answer it from its own sandbox. So it
  takes no `connectors` either: a connector needs an agent on a kagent
  Harness.
- **The platform's egress.** `--harness-egress` (chart `harness.egress`)
  lists the origins per coding Harness, the installation's forge and git hosts
  and the toolchain's registries. agent-manager writes that list into
  `agent.egress` (the EgressPolicy `<agent>-egress`) on every write and refuses any
  other origin. A coding Harness without an entry is refused with a message
  naming the missing entry; an empty list is how it reaches no origin. A
  coding agent picks only EgressPolicies the platform curates (`curated` in
  `list_egress_policies`), such as a forge or ChatGPT reached with the
  Session person's own credential; any other `egressPolicyRefs` entry is
  refused. A Harness origin a curated EgressPolicy carries is reached through
  that policy: agent-manager writes it into `egressPolicyRefs` instead of
  `agent.egress`, and `agent-manager migrate` (to 3.x or 4.x) moves an existing
  agent's such origins the same way.
- **The egress note.** agent-manager sets `agent.platformPrompt.egressNote`,
  and the agent chart appends a short section to the system prompt, headed
  `## Network access (set by the platform)`, naming those origins and saying
  that a denied request is policy, not an outage. The chart owns its wording,
  so a chart release updates it on every agent, and replaces a note it finds
  in `agent.systemMessage`. `agent.systemMessage` stays the person's prompt:
  a note found in it is taken out on write, and `get_agent` reports the
  values' prompt without the note. An installation held on a chart below
  2.4.0, which has no `agent.platformPrompt`, gets no flag and no note.
- **A model the runtime reaches**, by the rules kagent's compiler for it
  enforces: on `claude` an Anthropic, Bedrock or AnthropicVertexAI
  ModelConfig; on `codex` an OpenAI ModelConfig with `openAI.apiFormat:
  responses` or a Bedrock `gpt-*` one. A `byo` runtime's model is its image's
  to check (omp takes the Anthropic-protocol ModelConfig claude uses).
- **No Claude-format plugin on `codex` or omp**, as on `kagent` (see
  `plugins` below). MCP servers on `codex` speak Streamable HTTP only; a coding agent
  binds none but muster's.

The guards are write-time: a HelmRelease applied directly bypasses them.

### A model without a key of its own

A ModelConfig that carries no credential (a ChatGPT subscription) is reached
through the curated EgressPolicy that holds its origin, with the Session
person's credential. On every Harness, `create_agent`, `update_agent` and a
move to a public agent that switches the model write that policy into
`egressPolicyRefs`, and take it out when the agent changes to a model with a
key, unless the update names it. `agent-manager migrate` to 4.x adds it to
existing agents. A caller who may not list the namespace's EgressPolicies
changes no reference.

### The person's credentials in a session

An EgressPolicy names where a credential comes from
(`credentialProvider`, registered with the egress gateway) and which origin
receives it. `start_session` binds the session's sandbox to the person in
muster, with the agent's toolset and approval settings, and names no provider:
the policies alone select them, and a changed policy reaches running sessions.
agent-manager does not check whether the person has granted a provider App: the
credential provider refuses the sandbox's request while they have not. The
sandbox sees the egress gateway's 403 (`actor egress policy denied`); the
reason, with the sign-in to call, is in the gateway's and muster's logs only.

- `plugins` is a list of plugins, `{git: {url, ref | commit}, path, skills}`
  or `{oci: <reference>, path, skills}` (chart `plugins[]`,
  `spec.template.plugins[]`), pinned at write time the way skills are (see
  below): a `ref` or the default branch resolves to its head commit, an image
  tag to its digest, and `refreshSkills` re-pins every git plugin too. A
  Claude Code format plugin (`.claude-plugin/plugin.json`) loads whole on the
  `claude` Harness, its hooks, commands and subagents included, and needs no
  `skills`. An Agent Plugins format package (`plugin.json` at its root)
  enables only the skills `skills` names (optional, unique); its `mcp.json`
  servers load either way. A skill name appears once across `skills` and
  every plugin's selection. A private git plugin reads with the same
  credential as a private git skill, and is refused when the caller cannot
  read its repository. On the `kagent`, `codex` and omp Harnesses, which read
  the Agent Plugins format only, a git plugin with a `.claude-plugin/plugin.json`
  manifest and no root `plugin.json` is refused, never converted; the fix is a
  root `plugin.json`. A `byo` Harness is omp when its workload image is the
  kagent line's `omp-harness` (`spec.byo` does not say what runs); a `byo`
  Harness on another image keeps a Claude-format plugin. It is checked at its pinned commit on create, on a
  Harness change and on an update that adds or changes a plugin pin; a lookup
  that fails refuses. An update that keeps the Harness and the pins is not
  checked again. An OCI plugin's format is reported by the runtime at boot.

There is no `runtime` argument: a request still carrying `runtime` is refused
with the reason, and the 0.x `skills.gitAuthSecretName` is refused naming its
replacement, the top-level `gitAuthSecretName`.

## Skills are pinned

kagent API v2 reads skills from immutable sources only: a git repository at a
full commit id, or an OCI image by digest. `skills` is a list of

- `{name, path, git: {url, ref | commit}}` — a git skill. `commit` (40 or 64
  hex characters; `list_skills` reports it per repository) is the pin. `ref` — a branch or a
  tag — is resolved to its head commit at write time through the GitHub API
  (`--skills-github-api`, `GITHUB_TOKEN`); neither means the head of the
  repository's default branch. Give one, not both.
- `{name, oci: <registry>/<repository>:<tag> | @sha256:<digest>}` — an OCI
  skill; a tag is resolved to its digest against the registry.

What is written is always the pin, and `get_agent` reports it. A reference
that cannot be resolved — a private repository without a token, an unknown
tag — is a `400` naming the repository or image; nothing is written.
`update_agent` with `refreshSkills: true` re-resolves every git skill and git
plugin of the agent to the head of its repository's default branch (an entry
passed in `skills` or `plugins` with a `ref` in the same call goes to that
ref's head) and changes nothing else on the release — the way to pick up new
skill and plugin commits. `name`
defaults to the last path segment (else the repository or image name) and
must be unique per agent; `path` is relative without `..`.

### Through skill-manager

With `--skill-manager-url` (chart `skillManager.url`) every pin goes through
skill-manager: see [docs/skill-manager.md](docs/skill-manager.md).

## Private skills

Two credentials are involved, neither of them a person's token:

- **Discovery and pinning** (`list_skills`, resolving a `ref`) read GitHub
  with the read-only skills GitHub App's short-lived installation tokens
  (`--skills-github-app-id`, `--skills-github-app-installation-id`,
  `--skills-github-app-private-key-file`; chart `skills.github.app.secretName`,
  a Secret with `app-id`, `installation-id` and `private-key`), at the App's
  rate limit. A static `GITHUB_TOKEN` (chart `skills.github.tokenSecret`) is
  the alternative; the two are mutually exclusive.
- **Boot**: the platform fetches an agent's git skills and git plugins with
  the Secret named by the chart value `skillsGitAuthSecretRef.name` (key
  `token`, in the agent's namespace). `create_agent`, `update_agent` and
  `validate_agent` take `gitAuthSecretName`; omitted, every agent with a git
  skill or plugin on github.com gets the
  installation's (`--skills-git-auth-secret-name`, chart
  `skills.gitAuthSecretName`, reported by `get_info` as
  `skillsGitAuthSecretName`). An update keeps the credential in step with the
  skills and plugins (an agent written before the credential existed gets it
  on its next update) and drops it when no git source is left.
  A credential is sent only to the host its token is for: the installation's
  is a GitHub token and never leaves github.com. An agent with git sources on
  several hosts names the host of its own Secret in `gitAuthHost`
  (`gitlab.example.com`, or `git.example.com:9443` with a port) and is refused
  without it; its credentials are then composed per host
  (`skillsGitAuthSecretRefs`), and a source on a host without one is fetched
  anonymously. On GitLab the key `token` holds `base64("oauth2:<token>")` of a
  project, group or personal access token with `read_repository`.
  For a self-managed GitLab instance the operator can provide one Secret for
  all agents (`--skills-git-hosts`, chart `skills.gitHosts`): an agent gets it
  for its sources on that host once skill-manager confirmed that the caller
  reads them, always as an entry of `skillsGitAuthSecretRefs`, and `get_info` reports as `skillsGitHosts` when its token expires
  or GitLab rejects it. See
  [One clone Secret per GitLab instance](docs/skill-manager.md#one-clone-secret-per-gitlab-instance).
  With `--skills-git-auth-mint` (chart `skills.mintGitAuthSecret`) that
  Secret carries the skills GitHub App's installation token too: the chart
  renders `<fullname>-skills-token` without data in every
  managed namespace with a Role that may only get and update it, and
  agent-manager writes the token (the Basic form of `x-access-token:<token>`)
  and replaces it well before its one-hour expiry. The egress gateway reads
  the Secret on every fetch, so a replaced token needs no restart. `get_info`
  reports the last refresh and a failed one as `skillsGitAuthMint`.
- **Credential names**: the installation's skills credential is the
  installation's own, never named under the `tenant-credential-` prefix that
  marks a tenant's own credentials: admission lets an agent in an
  Organization's namespace name only those, so no tenant names the
  installation's. agent-manager warns at start when it carries the prefix.
  After a rename, `--skills-git-auth-previous-secret-names` (chart
  `skills.previousGitAuthSecretNames`; the minted Secret's earlier name
  `tenant-credential-<fullname>-skills-token` is always one) lists the old names: an agent
  naming one is composed with the current name on its next update,
  `agent-manager migrate` moves every other one once the Secret of the current
  name holds its token, waiting up to `--skills-git-auth-wait` for agent-manager's
  rollout to create and fill it (a GitOps-owned release gets the diff), and while minting the old Secrets are rendered and filled too,
  so an agent not yet moved keeps booting.
- **Shared skills credential** (Organization namespaces): an opt-in runtime
  credential for explicitly shared repositories. See [shared private skills](docs/shared-private-skills.md)
  for the audience, preflight checks, renewal and durable withdrawal.


A private repository is only for the people who can read it themselves:
`list_skills` shows it only to a caller whose GitHub login has read access
(`GET /repos/{owner}/{repo}/collaborators/{login}/permission`), and
`create_agent`, `update_agent` and `validate_agent` refuse a skill from it
otherwise (`403 forbidden`, naming the repository). The login is the one the
GitHub App pin verifies (see "Write modes"); a caller without one can use
public repositories only.

## The toolset

The toolset is now the agent's **tool list** (`tools`, per-entry settings,
`toolApproval`): see
[docs/tool-approval.md](docs/tool-approval.md). The `toolset` argument stays
accepted without settings and is written as the chart's `tools`; only a release
still on a chart below 4.x keeps the `toolset` value.

Muster owns the runtime limits. The resolved chart supplies the declaration's
count through `values.schema.json` and checks aggregate UTF-8 bytes during render.
The MCP input schema publishes that count for Backstage's existing `describe_tool`
reader; agent-manager keeps no independent count or header-byte definition. Session
bindings also check their complete serialized JSON against Muster's 16 KiB budget.

Every agent declares a **toolset**: the list of selectors that bounds which of
the gateway's tools its meta-tools can see and call. It is the agent chart's
top-level `tools` value, which the chart renders as the `X-Muster-Toolset`
header on the agent's own `RemoteMCPServer`; muster resolves it per request
and per caller. agent-manager validates the inline grammar and composes the
list exactly as given — it never resolves a toolset, and it never writes
`muster.tools` (that key narrows the MCP binding, not the toolset; the former
`toolNames` argument narrowed nothing and a caller still passing it is told
so).

- Selectors: `preset:<name>`, `server:<name>`, `workflow:<name>`,
  `tool:<name>` — exact, case-sensitive names; at most 128 inline and 8192 UTF-8 bytes joined by commas (define a
  preset for more). `toolset:<name>` is reserved; `label:` selectors exist
  inside presets only.
- Presets every installation has: `read-only`, `none`, `infrastructure`,
  `agent-platform`, `default`, `full`. `create_agent` refuses a request without a
  toolset and names them: `preset:none` for a chat-only agent without tools,
  `preset:full` for the deliberate choice of every tool the gateway exposes.
  An empty list is refused too, so "no tools" is never confused with implicit
  full access.
- `update_agent_access` replaces the whole list — the edit path, and the way agents
  that predate toolsets get one. `get_agent` / `list_agents` report the
  declared `toolset`. A release without one that binds muster reports `preset:default` on agent
  chart 4.x, and `implicitFullAccess: true` on an older chart
  (a bare Agent's toolset is read from its RemoteMCPServer's header).

It is composition, not authorization: the invoking human's identity and the
backends' own authorization remain the boundary.

## Agents on a workload cluster

An agent can run on a workload cluster of the installation, managed from the
installation: `create_agent` (and `POST /api/v1/agents`) take `organization`
and `cluster`, and every read and write tool takes the same pair (REST: the
query parameters `organization` and `cluster`). `namespace` is then the
namespace on the workload cluster. `get_info` reports `capabilities.targetCluster`.
The organization's namespace on the installation is the one its `Organization`
reports in `status.namespace` (`org-<organization>` today), read as the caller;
an `Organization` that does not exist or that the caller may not read answers
`not_found`, one that reports no namespace yet `conflict`.

- **The HelmRelease stays on the installation**, in the organization's
  namespace (`org-<organization>`), named `<cluster>-<agent>` and labelled
  `agent-platform.giantswarm.io/cluster: <cluster>`, beside the shared
  OCIRepository of the agent chart there. It carries
  `spec.kubeConfig.secretRef` (`<cluster>-kubeconfig`, key `value`),
  `releaseName: <agent>` and `targetNamespace`/`storageNamespace: <namespace>`,
  so the installation's helm-controller installs the chart on the workload
  cluster. It carries no `serviceAccountName`: Flux would impersonate it on
  the workload cluster, where it does not exist. A helm-controller with the
  multi-tenancy lockdown (`--default-service-account`) impersonates that
  default account of `org-<organization>` on the workload cluster instead: it
  must exist there with the rights to install the agent chart.
- **The kubeconfig Secret contract** is Cluster API's: the Secret
  `<cluster>-kubeconfig` in `org-<organization>` with the kubeconfig under the
  key `value`. agent-manager reads it as the caller and keeps only its server
  address and CA; the credentials in it are never used when the server acts
  as the caller (`oauth.downstream`). Running as the ServiceAccount, the
  kubeconfig is used as it is.
- **The agent, its ModelConfig and its Harness are on the workload cluster**:
  the Agent, its RemoteMCPServer, the ModelConfigs `modelConfig` must
  name, the Harnesses and the agent's events are read there. The cluster runs
  the agent runtime slice of the `agent-platform` chart (kagent and its CRDs,
  Substrate, agentgateway, the platform Harness).
- **Identity precondition**: the reads on the workload cluster present the
  caller's token, so the workload cluster's apiserver must trust the
  installation's identity provider (OIDC issuer and client id set when the
  cluster is created) and grant the caller read access to the kagent
  resources and events of the namespace. Otherwise the call answers 502
  `backend_error` and names that precondition.
- **Egress**: the agent reaches muster at `--target-muster-url`
  (`AGENT_TARGET_MUSTER_URL`, chart `muster.targetUrl`), the installation's
  public muster endpoint; unset, a target is refused. The installation's
  skills credential exists on the installation only and is not composed: an
  agent on a workload cluster with private git skills names its own Secret
  there (`gitAuthSecretName`).

Without `organization` and `cluster` nothing changes: the objects are the
ones composed for the installation's own cluster.

## Status

`get_agent_status` folds three sources into `ready | progressing | failed |
unknown` and one sentence:

- the Agent's `status.conditions`, reported by the Harness it references
  (`spec.harnessRef.name`): `ready` when `Ready` is True and
  `desiredRevision` equals `latestSuccessfulRevision`; `progressing` while a
  revision compiles (`desiredRevision` ahead, or `Ready` False with reason
  `ActorTemplatePending`); `failed` with the condition's message when
  `Accepted`, `ResolvedRefs` or `Compatible` is False (a Harness that does not
  exist is `ResolvedRefs` False) or when `Ready` is False for another reason.
  The Agent's `status.warnings` ride along.
- the owning HelmRelease's conditions and recent history (a failed render is
  `failed`; not yet reconciled is `progressing`);
- the namespace's recent Warning events on the agent's objects.

## Ownership and the meta agent's rule

`list_agents` says how each agent is managed (`managed`), and so do
`get_agent` and the answers of the writes; `get_agent_status` says it in
`helmRelease.gitOpsOwned` and `helmRelease.gitOpsUnconfirmed`. They report
the ownership as the writes decide it: the release's Flux labels
(`kustomize.toolkit.fluxcd.io/name` and `/namespace`) count only when the
Kustomization that they name lists the release in its `status.inventory` and
has no `spec.kubeConfig` (see [Write modes](#write-modes-apply-and-commit)).
Where the caller may not read the organization's own Kustomization, agent-manager's ServiceAccount
reads it, as for the writes. One request reads each Kustomization, and its
GitRepository, once, whatever the number of agents in the answer.

- `helmrelease` — a HelmRelease agent-manager (or the portal, or a hand-applied
  manifest) owns: writable here. This includes a release whose Flux labels
  name a Kustomization that does not list it (forged or left-over labels), or
  one that has a `spec.kubeConfig` (a `secretRef` or a `configMapRef`): that
  Kustomization applies to another cluster, whatever its inventory lists, also
  before it has recorded one. Mode `apply` writes it, and mode `commit`
  refuses it (`conflict`).
- `gitops` — the Kustomization that the release's labels name lists it and
  has no `spec.kubeConfig`: its
  desired state lives in git and a live write would be undone on the next
  reconciliation. `helmRelease.gitOpsOwned` is `true`. `update_agent` and
  `delete_agent` refuse it in mode `apply` with `gitops_owned`, `force` or
  not; mode `commit` changes it with a pull request in the repository that
  owns it, and `validate_agent` (`update: true`) follows the same rule, so the
  dry run of such a change names mode `commit`. The release may live in
  another namespace (the fleet's `sre-agent` releases sit in
  `flux-giantswarm` with `targetNamespace: kagent`); the Agent's provenance
  labels lead to it.
- `unconfirmed` — the release's labels name a Kustomization that cannot
  confirm them: it is gone, it has recorded no inventory yet, no reader may
  read it, or the read failed. `helmRelease.gitOpsUnconfirmed` (and
  `gitOpsUnconfirmed` in the summary) says why, and `helmRelease.gitOpsOwned`
  is `false`. Flux may apply the release, so mode `apply` refuses it with
  `gitops_owned`. Use mode `commit`: where agent-manager finds no target, it
  takes one that you name with `repository`, `branch` and `path` (in an
  organization's namespace, only its content path or public path), and its
  answer says what else it needs.
- `none` — a bare Agent with no HelmRelease behind it: nothing to write to;
  `delete_agent` removes it only with `force`.
- `unknown`: a required Flux read was forbidden. `list_agents`, `get_agent`
  and `get_agent_status` answer from the readable Agent data, and
  `releaseWithheld` names the owning release's namespace. The editor role
  grants Flux reads in the site's Flux namespace; no role is recommended for
  a release elsewhere, such as `flux-giantswarm`. The status summary states
  when HelmRelease state was not read. A platform label on the Agent keeps
  `managed: platform` even when
  `releaseWithheld` is set. Agents whose HelmRelease has not rendered an Agent
  yet are not listed.

A suspended HelmRelease is refused the same way: Flux drops its finalizer
without uninstalling, so deleting it would leave the rendered objects behind
(with `force` the Agent and the agent's RemoteMCPServer are deleted too).

## Validation

Every create and update is validated before it is applied, in two steps.
First against the `agent` chart's `values.schema.json`. Then the chart is
rendered in-process, as helm-controller renders it, and every rendered object
(the Agent, the agent's RemoteMCPServer) is written with `dryRun=All` as the
caller: a create where none exists, else an update over the live object. The
API server's answer is the validation — the CRD schema, its CEL rules
(`x-kubernetes-validations`), ValidatingAdmissionPolicies and admission
webhooks — and a refusal is returned with its field errors, for example
`EgressPolicy kagent/dba-egress is invalid: spec.destinations[0].origin: Too
long: may not be more than 270 bytes`. agent-manager copies none of these rules. An object the caller may
not write, or a kind the cluster does not serve, is not dry-run: it is left to
Flux's install and named in `validate_agent`'s `notes`. The chart comes from the
registry (`agentChart.ociUrl`, the newest version in `agentChart.semver`,
`>=4.0.0-0 <5.0.0-0`, the same resolution Flux's OCIRepository performs; of the pre-releases only release
candidates count, `agentChart.semverFilter`) and is re-read every `agentChart.refresh`; when the
registry cannot be reached the copy compiled into the binary (chart 4.0.0-rc.3) validates and renders, and `get_info` reports `chart.schemaSource: embedded` with
the error. A registry with a private CA or credentials takes them from Secrets in the release namespace,
`agentChart.registryConfig.caSecretName` (key `ca.crt`) and `agentChart.registryConfig.secretName`
(`kubernetes.io/dockerconfigjson`). Both are for that registry's host alone: a redirect to another host is
followed without them, and to public addresses only. Flux pulls the chart itself, so the `OCIRepository` needs its own
`secretRef` and `certSecretRef`. The schema refuses every 0.x key the contract removed
(`agent.runtime`, `replicas`, `resources`, `nodeSelector`, `tolerations`,
`muster.serverRef`, `muster.allowedHeaders`, `muster.stsWellKnownUri`,
`skills.gitAuthSecretRef`; `muster.toolNames` became `muster.tools`), and
agent-manager never composes one. `validate_agent` returns the composed
manifests — skills pinned — and every violation without writing, a name that
is already taken among them. A check it cannot make, such as the name check
for a caller who may not read the namespace's HelmReleases, is listed in
`notes` instead of failing the dry run.

## Write modes: apply and commit

Every write tool (`create_agent`, `update_agent`, `delete_agent`) renders the
standard manifests a kubectl or GitOps user would apply, returns them on
`dryRun: true` and writes nothing then, and takes `mode`:

- `apply` (default) writes live as the caller. It never writes a release
  applied from git: that answer is `gitops_owned`, naming `mode: commit` and
  the repository and directory it would write. A release is applied from git
  when its `kustomize.toolkit.fluxcd.io/name|namespace` labels name a
  Kustomization that lists it in its `status.inventory`. Whoever may write a
  release may set its labels, so labels that the Kustomization does not list
  do not count, and the release is written live. So is a release whose
  Kustomization has a `spec.kubeConfig` (a `secretRef` or a `configMapRef`):
  that Kustomization applies to another cluster, not to this one, whatever its
  inventory lists. Labels that cannot be confirmed still refuse: the
  Kustomization is gone, has recorded no inventory yet, or the caller may not
  read it. An organization's own Kustomization,
  which its members may not read, is read with agent-manager's ServiceAccount
  for them, so its inventory decides for them too (see
  [Organizations in commit mode](docs/organizations-commit-mode.md)).
- `commit` writes the manifests as files and opens a pull request **as the
  caller**; nothing is written live. The target is derived from Flux by
  [gitops-commit](https://github.com/giantswarm/gitops-commit)'s `target`
  package: the Kustomization that the labels of the release name (update,
  delete) or, for a new agent, of the namespace's chart source, one of its
  agent releases or the Namespace, when its inventory lists that object and it
  has no `spec.kubeConfig` → the Kustomization's `spec.path` → its
  GitRepository's URL and branch. A release that no Kustomization lists, or
  whose Kustomization has a `spec.kubeConfig`, is refused (`conflict`: use
  mode apply), and so is a Namespace whose Kustomization moves objects to
  another namespace (`spec.targetNamespace`). A target that the caller names,
  with `repository` (owner/name), `branch` and `path`, is taken only where
  agent-manager finds no target of its own: no Kustomization lists the release
  (or, for a new agent, the namespace's chart source, an agent release or the
  Namespace), or its Kustomization has a `spec.kubeConfig`, its labels cannot
  be confirmed, or the Namespace's Kustomization
  moves objects elsewhere. Where agent-manager finds a target, the caller's must be the
  same repository, branch and path, and another is refused (`conflict`) with
  the found target named; so a caller cannot move the files of a release that
  a Kustomization lists. A write of an agent's file (`create_agent`,
  `update_agent`, `update_agent_access`, `set_agent_approval`, and the target
  of `move_agent`) into the directory of a Kustomization that agent-manager
  finds and that sets `spec.postBuild.substituteFrom` is refused
  (`invalid_request`, also where the caller names that directory), before
  agent-manager uses the caller's GitHub grant or reads the target
  repository: Flux would fill each `${...}` in the file with values from
  ConfigMaps or Secrets that the caller may not be able to read. The answer
  names the Kustomization. Inline `spec.postBuild.substitute` values are
  allowed, and `delete_agent` and the source of `move_agent`, which remove a
  file, are not refused. A target that the caller names where agent-manager
  finds none, and an organization's content path found without its
  Kustomization, are not checked. In an organization's namespace a target that the
  caller names, where agent-manager finds none, must be the organization's
  content path (in its public namespace, its public path), and another is
  refused (`invalid_request`); the answers that ask for a target name that
  path (see [Organizations in commit mode](docs/organizations-commit-mode.md)).
  Without the organizations commit mode (`tenants.commit.repository`), which
  names that path, an organization namespace takes no target that the caller
  names (`unsupported`), and mode commit refuses a public namespace. So it is
  in a namespace whose organization label
  (`agent-platform.giantswarm.io/organization`) is empty, and the refusal names
  that label. There the answers in which agent-manager finds no target ask for
  none: they keep their code and name the cause, with the way out that holds
  (call again once Flux applied the Kustomization, or use mode apply). Where
  agent-manager's own read of the Namespace fails (a timeout, say), so that it
  cannot tell whether the namespace belongs to an organization, these answers
  ask for no target either: they name that read with its error and say to call
  again later.
  A Flux read that fails, a refused one included, is
  answered as without a named target, and so is a release whose Kustomization's
  source gives no GitHub target. For a new agent outside an organization, the
  Namespace, which is cluster-scoped, is read as the caller: a refused read
  leaves it out, so a caller who may not read Namespaces can still name a
  target in a namespace that no Kustomization owns, and a read that fails for
  another reason, such as a timeout, is an error. A release that its
  Kustomization applies from a
  source that is not a GitRepository (an OCIRepository, a Bucket) is refused in
  both modes, naming that source: Flux applies it from there, so a file in a
  GitHub repository would not be applied. A new agent is no such release:
  agent-manager looks on past such an object, at the namespace's other agent
  releases and its Namespace, and takes the target of a Kustomization that
  applies one of them from git. Where none does, the caller's target is taken,
  and without one the answer names that source; an organization's content path
  or public path does not count as a target here, since the organization's own
  Kustomization may be the one that applies from that source. This
  holds for every write tool; `move_agent` takes no target. The files follow
  [gitops-commit](https://github.com/giantswarm/gitops-commit)'s `layout`, the
  one cluster-manager and model-manager write: an `agent-manager/` directory
  under that path, one file per object (`<agent>.yaml` for the HelmRelease,
  `agent.yaml` for the chart source when the namespace has none yet), its
  `kustomization.yaml` and the parent's entry. An update rewrites the
  release's file and a delete removes it (and the chart source's when no
  other release uses it); a release defined elsewhere in the repository is
  refused. The chart source's file goes only while it holds that
  OCIRepository alone, in its namespace or with none: a file of more than one
  YAML document or of another object stays, the release's file goes all the
  same, and `ociRepositoryKept` (`notes` for `move_agent`) names the file and
  why. `create_agent` writes the chart source's file, where the directory
  carries one, by the same rule. A file that holds more stays as it is where
  the namespace has the chart source, and `ociRepositoryKept` names it and
  why; the new release renders from the namespace's chart source. The
  create lists that file in the directory's `kustomization.yaml`, as it
  lists a file that it writes, so Flux goes on applying it also where the
  directory had no `kustomization.yaml`. Where the
  namespace has none, the new release would need that file's chart source, and
  the create is refused with `conflict`, naming the file. Git is the source
  of the values: `update_agent`,
  `update_agent_access` and `set_agent_approval` start from `spec.values` of
  the release's file on the base branch, not from the live release, so a
  change that is merged and that Flux has not applied yet stays, and the
  write's own change goes on top of it; the answer's `before` is the file's.
  A file there that does not hold the agent's HelmRelease is refused with
  `conflict`, naming the file, by these writes, by `delete_agent`, which
  would remove that file, and by `move_agent`, which removes its source's.
  This includes a second release of another
  namespace: the file names a namespace other than the agent's, the
  Kustomization sets no `spec.targetNamespace`, and its inventory lists that
  release. A delete of that file would prune that release and leave the
  agent's. agent-manager reads the Kustomization as the caller for this check.
  `delete_agent` does not read the file's `spec.values`: it removes a file that
  holds the agent's HelmRelease whatever its values are. A file of more than
  one YAML document is refused the same way: agent-manager keeps the release
  alone in its file, and these writes would take the other objects out of git.
  An empty document, such as one after a trailing `---`, or one of comments
  alone does not count.
  A target that the caller names where agent-manager finds none, and an
  organization's content path for a caller who may not read the
  organization's Kustomization, get no namespace check, and neither does a
  file of another namespace that Flux has not applied yet. agent-manager does not resolve Flux's `postBuild` variables: a
  value that holds one is checked as it is written.
  `validate_agent` for an update checks the change against the live values
  and needs no GitHub grant; `dryRun: true` on the write shows the file that
  it commits. Before the pull request, and on a dry run, a write in mode
  commit asks the cluster whether it accepts the change from you: a
  server-side dry run (`dryRun=All`) with your Kubernetes identity, through
  gitops-commit's `dryrun.Checker`. It covers the objects of the files that
  the pull request adds, updates or removes, and no other: every object of
  a file it adds or changes is applied (the release; the chart source where
  its file changes), and every object of a file it removes is deleted where
  the Kustomization prunes, or where you may not read it. `move_agent`
  applies in the target namespace and deletes in the source. Flux
  applies the merge with its own identity, so the check keeps it from doing
  for you what Kubernetes would refuse you. A refusal is `forbidden`, names
  each refused object, and opens no pull request.
  agent-manager plans the files with gitops-commit's `layout`, which reads
  every kustomization file as Kustomize does: `kustomization.yaml`,
  `kustomization.yml` or `Kustomization`, the last of two `resources` keys,
  and the `bases`. `agent-manager/`'s own kustomization file lists every file
  it keeps and goes with the last one. The path above it lists `agent-manager`
  while the directory has a file, in whichever kustomization file it has
  (the entry goes into the last `resources` key), and loses the entry, in the
  `resources` and the `bases`, with the directory's last file. A path above
  that then has no kustomization file, and is not the repository's root, gets
  a `.gitkeep`: git keeps no empty directory, and the Kustomization would fail
  on a path that does not exist before it prunes the release. A directory
  with more than one kustomization file, which Kustomize refuses, is answered
  `conflict`, also on a dry run. A Kustomization that does not prune leaves a
  removed release in place, which the answer's `liveSteps` names. Each pull
  request has a head branch of its own, cut from the base: the agent's branch
  name (`agent-manager/<verb>-<namespace>-<name>`, verb `create`, `update` or
  `delete`), an underscore and a random suffix, so no file of an earlier,
  closed or merged, pull request of the agent rides along. While a pull
  request of the same verb on the agent is open, also one on the name without
  a suffix that an older agent-manager opened, a write adds its commit to
  that pull request. A dry run plans against the base. A write plans again at
  the commit that it goes on, the open pull request's head or the head cut
  from the base, so the kustomization files that it edits are the ones that
  commit has; a file that the write leaves unchanged on the base keeps the
  content that commit has. The file checks (the release's file, the chart
  source's file that a delete or a move removes or that a create writes, the
  target of a move, and the content path of a public write) read the base
  first, and then that commit, before the commit: a branch that fails one is
  answered with the same `conflict`, and nothing of the write is committed (a
  head that was cut stays without a commit; an open pull request's head that
  is behind the base has the base merged into it first, also when a check
  then refuses the write). On an open pull request's head, a file that the
  write removes may be missing, and the target of a move may hold the file
  that the move writes: an earlier commit of that pull request did that. A
  chart source's file that holds more than the chart source on that branch,
  where the write removes or rewrites it, is answered `conflict`.
  When two writes arrive at almost the same
  time and each opens one, the lower number stays and the other write closes
  its own and answers `conflict`: call again to add the change. agent-manager
  deletes no branch: turn on "Automatically delete head branches" in the
  repository's settings, or the branch of each merged pull request stays. The result carries
  `commit: {repository, base, directory, kustomization, prune, branch, files:
  [{path, action, content (dry run)}], pullRequest, number, author}`.

Commit mode needs `github.enabled` with `github.tokenExchange`
([GitHub authorization](docs/organization-credentials.md#github-authorization)),
and reports itself in `get_info` as `capabilities.commit`; without it
`mode: commit` answers `unsupported`. Only the commit asks for GitHub: without
the person's grant, or when GitHub refuses it (401), it answers `grant_required` naming the
App (`github.tokenExchange.audience`), and muster answers with the App's
sign-in (`core_auth_login app=<audience>`). GitHub refusing the commit with
the grant (403) answers `forbidden`: the App must be installed on the
repository and the person allowed to push to it. An agent acting for the
person (a token with `act`) is refused with `forbidden`.

## Identity

The caller, not the ServiceAccount. With `--enable-oauth` agent-manager is an
OAuth 2.1 resource server ([mcp-oauth](https://github.com/giantswarm/mcp-oauth))
in front of **both** the MCP endpoint and the REST API; providers `dex`
(`OAUTH_PROVIDER=dex`, the default, with `OAUTH_DEX_CA_FILE` for a Dex with a
private certificate; the Dex client follows `HTTP_PROXY`, `HTTPS_PROXY` and
`NO_PROXY`) and `google` (`OAUTH_PROVIDER=google`). mcp-oauth's `OAUTH_*`
variables configure it (`OAUTH_ISSUER`,
`OAUTH_DEX_ISSUER_URL`, `OAUTH_DEX_CLIENT_ID`, `OAUTH_DEX_CLIENT_SECRET_FILE`,
`OAUTH_DEX_CA_FILE`, `OAUTH_TRUSTED_ISSUERS`, …); agent-manager turns on
client ID metadata documents unless `OAUTH_ENABLE_CLIENT_ID_METADATA_DOCUMENTS`
says otherwise. The earlier flags and variables (`--oauth-base-url`,
`--oauth-provider`, `--dex-*`, `--google-*`, `--oauth-trusted-audiences`,
`--sso-allow-private-ip-jwks-hosts`, `--allow-public-client-registration` and
their `AGENT_MANAGER_OAUTH_*`, `DEX_*`, `GOOGLE_*` and `SSO_*` variables) still
work for one more release and log a deprecation warning naming the
replacement; an `OAUTH_*` variable wins over them. Nobody logs in to agent-manager itself: muster forwards the session's
IdP id_token byte-identical (MCPServer `auth: {type: oauth, forwardToken: true,
requiredAudiences}`, rendered by the chart under `muster.mcpServer.auth`) and
the portal sends the signed-in user's id_token through the gateway. The chart
lists the IdP in `OAUTH_TRUSTED_ISSUERS` as the OpenID Provider people sign in
with (`openIDProvider`), so agent-manager validates those id_tokens against the
IdP's JWKS and presents them to agentgateway and, with `--downstream-oauth`, the
Kubernetes API. Which
audience a token carries depends on the session: muster's own sessions and MCP
clients sign in through the platform OAuth client, a portal session forwards
the id_token of the portal's own client — and every forwarded token carries
the audiences the MCPServer requires, the ones the kube-apiserver trusts. So
the entry's audiences are the platform client (`global.identity.clientId`)
plus `muster.mcpServer.auth.requiredAudiences`, always. A token for none of
them is refused with `401`. The chart's values follow mcp-oauth's layout for
MCP servers (`oauth.resourceServer`, `oauth.authorizationServer`); the earlier
`oauth.*` keys still work for one more release and the release notes name
each one that is set. The user is mcp-oauth's `providers.UserInfo`: every
write's log line names them as `user.issuer` and `user.subject`, plus
`user.actor.issuer` and `user.actor.subject` for a call an agent makes for
them, never profile data; every create/update/delete result records the
`email`, else the `sub`, as `requestedBy`.

`--downstream-oauth` presents the caller's token to the kube-apiserver for
everything a request does (the HelmRelease and OCIRepository writes, the
Agent, RemoteMCPServer, Harness, ModelConfig and event reads) through
per-caller clients (`internal/kube.CallerProvider`, built from
`rest.AnonymousClientConfig` + the caller's bearer, cached until the token's
`exp`). The user's RBAC governs; the ServiceAccount holds **no** permissions
(the chart renders no Role or RoleBinding with `oauth.downstream.enabled`) and
there is no fallback: a request without an IdP token is refused with `401`, a
token that expires mid-request keeps being presented and the apiserver's `401`
fails the request, attributed to the caller. Only background work runs as the
ServiceAccount, with RBAC of its own: the read of namespaces that finds the
organization namespaces (below) and the skills boot Secret; API version
discovery at startup is what every
authenticated principal may read. The apiserver must trust the token: with Dex the
audience it trusts (`dex-k8s-authenticator` on Giant Swarm clusters,
`kubernetes` in agentlab) is requested as a cross-client scope through
`requiredAudiences`; a Google IdP has no cross-client scopes and the platform
client id *is* the apiserver's `--oidc-client-id` (`requiredAudiences: []`).
`get_info` reports `identity: caller` and `capabilities.writesAsCaller: true`.

`github.tokenExchange` (chart `github.enabled` with
`github.tokenExchange.tokenEndpoint`) configures a confidential RFC 8693
client that retrieves the person's App user grant per call that needs it.
MCP keeps its platform identity registration (`forwardToken`) and lists the
App under `auth.providerApps`. The trust policy and prerequisites are in
[organization credentials](docs/organization-credentials.md#github-authorization).

Without `--enable-oauth` the service checks no identity and acts as its
ServiceAccount (the Role per managed namespace: HelmReleases and
OCIRepositories read/write; Agents, RemoteMCPServers, Harnesses,
ModelConfigs and events read; Agents and RemoteMCPServers delete for
the forced cases) — only for a server nothing but a trusted proxy (the
agentgateway JWT policy, muster) can reach.

## Organizations

With `--multi-tenant` (chart `tenants.enabled`) agent-manager manages the
organization namespaces beside `--kagent-namespace` and
`--managed-namespaces`, and serves the organization tools. An organization is
an `Organization` (`security.giantswarm.io/v1alpha1`, cluster-scoped, from
[organization-operator](https://github.com/giantswarm/organization-operator))
with the Agent Platform enabled (`spec.capabilities.agentPlatform.enabled`);
[agent-platform-operator](https://github.com/giantswarm/agent-platform-operator)
creates its organization namespace, labelled
`agent-platform.giantswarm.io/organization` and reported in the
`agentPlatform` entry of `status.namespaces`, binds the organization's admins
(`spec.admins`) to `agent-platform:admin` there, and keeps in it what an
agent needs there (the agent chart's OCIRepository, the Helm ServiceAccount
bound to `agent-platform-tenant-flux`, the network policies, the curated
copies, the WorkerPool, the object quota). A Giant Swarm Organization's
`org-<name>`, labelled `giantswarm.io/organization`, is not an organization
namespace and is not managed. `--kagent-namespace` is never one.

Each organization also has a public namespace, `public-agents-<name>`, where
it shares agents and MCP servers with every person on the installation. The
tools reach it with `public: true` beside `organization`; see
[docs/public-namespaces.md](docs/public-namespaces.md).

agent-manager keeps nothing in an organization namespace. Its ServiceAccount
only finds the organization namespaces: RBAC cannot narrow a list by label, so it
may get and list namespaces, read-only, and keeps the labelled ones. The
list is kept for 10 seconds, so a burst of tool calls lists them once; a
namespace is always read by its name (or by its organization's labels) when
the list does not hold it, so a new organization is found at once, and a
deleted one leaves the list within those 10 seconds.
Everything else runs as the caller, which needs `--downstream-oauth`.

The organization tools (every name holds `organization`):

- for an `agent-platform:organizations-admin` (bound cluster-wide: an
  `Organization` is cluster-scoped): `get_organization` (with what a delete
  erases), `create_organization`, `update_organization` and
  `delete_organization`. Each takes the organization's name. A create asks
  first, with a SelfSubjectAccessReview as the caller, whether the caller may
  create Organizations, dry-runs the object and writes one `Organization`
  with the Agent Platform enabled and the admins it is given in
  `spec.admins` (a group offered before a person); it writes no RoleBinding.
  An `Organization` of that name that exists is refused. An update changes
  the display name, `spec.capabilities.agentPlatform` (harnesses, worker replicas) and
  `spec.admins` (`adminGroups` and `adminUsers` each replace their kind). A
  delete answers what it erases (where organization-operator runs, also its
  namespace of the Organization, which it deletes with it) until the caller
  passes `confirm: <name>`,
  then marks the object `kustomize.toolkit.fluxcd.io/prune: enabled` (the
  delete intent the admission policy requires) and deletes it; the operator
  erases it. An organization Flux applies from git is refused live: commit
  mode changes it ([docs/organizations-commit-mode.md](docs/organizations-commit-mode.md)).
- for an organization's members: `list_organization_members`, which needs
  `list` on RoleBindings in the organization namespace; every member role
  (`agent-platform:user`, `editor` or `admin`) holds it from agent-platform
  chart 4.179.0 on, `agent-platform:admin` alone before. The admins come
  from the operator's RoleBinding `organization-admins`, and each says that
  it comes from the Organization's `spec.admins`.
- for an organization's admins (`agent-platform:admin` in its namespace):
  `add_organization_member` and
  `remove_organization_member` for the roles `editor` and `user` (a group
  offered before a person; members of a role go into the RoleBinding
  `organization-<role>s`); the admin role is refused, since the admins are
  the Organization's `spec.admins`, which `update_organization` changes;
  `set_organization_model`
  (a ModelConfig; the first model of an organization without a default
  carries `agent-platform.giantswarm.io/is-default-model-config: "true"`,
  `default: true` moves the mark, and a namespace with two marks takes no
  new model until one is chosen; when two first models are created at the
  same time and both take the mark, the answer names the two marks and the
  fix; its display name, token limit and prompt
  caching, on by default for a new Anthropic model, are in
  [docs/organization-models.md](docs/organization-models.md));
  `list_organization_connectors` and
  `set_organization_connector` (RemoteMCPServers; the list gives each
  credential's `state`, `present`, `missing` or, when the caller may not
  create the Secret, `unknown`, from a dry-run create of the Secret as the
  caller, never a read of it, so it says whether the Secret exists and not
  whether it holds the key; and each connector's kagent `Accepted` condition
  of its current generation as `accepted`, `reason` and `message`, where a
  tool discovery that failed, on a missing key say, shows; a connector whose
  discovery is off is accepted without it; and `musterBindingOf`, the name of
  the agent whose muster binding a RemoteMCPServer is, which `create_agent`
  and `update_agent` refuse as a connector, absent on every other one, a
  connector that another Helm chart renders included, and absent on all for a
  caller who may not list the namespace's Agents);
  `set_organization_egress_policy`; `delete_organization_object`; and
  `replace_organization_credential` (a new value for one key of a credential
  Secret, for every object that reads it, writing the Secret only).
- for everyone: `list_organizations`, the organizations the caller can
  access. agent-manager's ServiceAccount lists the Organizations and keeps
  those with the Agent Platform enabled; SelfSubjectAccessReviews as the
  caller decide each one's `permissions`, each named after what it allows: `updateOrganization` (update the Organization), `listAgents` (list
  the Agents of its namespace, which every organization role grants) and
  `createAgents` (create on Flux HelmReleases in its namespace, the review
  `create_agent` and `get_info` `namespaces.managed` ask, because
  `create_agent` writes the HelmRelease as the caller and helm-controller
  writes the Agent; `agent-platform:editor` and `agent-platform:admin` grant
  it and `agent-platform:user` does not; false while it has no namespace). An
  organization with neither `updateOrganization` nor `listAgents` is not
  listed; one the caller may only list the agents of carries its status
  alone (namespace, `orphaned`, `deleting`), and one the caller may update
  also its summary (`organization`). A New agent can be created where
  `createAgents` is true. When the review for `createAgents` fails (an error,
  not a denial), the field is left out: a missing `createAgents` means not
  known. A failed review for `updateOrganization` or `listAgents` answers
  false, because those two decide whether the organization is listed at all,
  and a missing one could not say whether to list it.
  `member` says whether the organization is one of the caller's own, which
  matters for a caller with cluster-wide rights whose `permissions` are the
  same everywhere: true when a RoleBinding in its namespace names the
  caller's user, one of their groups or their ServiceAccount, as RBAC matches
  subjects, whatever role it binds: wider than the roles
  `list_organization_members` lists. It is read as
  the caller: a SelfSubjectReview (`authentication.k8s.io/v1`) says who the
  API server authenticates them as, and the namespace's RoleBindings where
  they are bound. When either read fails or is refused, or the organization
  has no namespace yet, `member` is left out: not known. It grants and
  refuses nothing.

Every write is dry-run as the caller first, all of a call's writes before any
of them, so RBAC, schemas and admission refuse before anything changes; a
refusal names the role that is missing and who can grant it. No tool takes or
returns a secret value: a model's key, a connector's and an egress policy's
credential are Secrets named by reference (`tenant-credential-…`). When
`credentials.apiURL` is set, `set_organization_model` and
`set_organization_egress_policy` open a credential-api operation if the person
must enter a value. `replace_organization_credential` uses the same flow to
replace a Secret value. Clients declaring `elicitation.url` receive the page
through MCP URL mode elicitation. Other clients receive a tool error without
the URL. After the person signs in and saves the credential, repeating the
call writes the objects. In commit mode it opens one pull request containing
the objects and encrypted Secret. A dry run opens no operation.

Without `credentials.apiURL`, writes that require entering a value are refused. Credential
values enter no MCP argument, result, log or trace. See
[organization credentials](docs/organization-credentials.md).

`start_session` reads workspace and toolchain information through Muster. See
[URL elicitation](docs/url-elicitation.md) for caller consent, sealed retries
and the `oauth.encryptionKey` configuration.

An organization's principal, the Dex client muster acts as for an
organization, is served `list_organization_members` of its own organization
and nothing else: see [Organization principals](docs/organization-principals.md).

A muster toolset preset excludes them all with the rule
`pattern: x_agent-manager_*organization*`: the curated
`agent-manager-assistant` carries the agent tools and not these.

An agent in an organization namespace gets no installation skills credential
(`--skills-git-auth-secret-name`): that Secret exists in the configured
namespaces only and admission refuses it there, so it names its own.
`update_agent` drops a reference to the installation's credential, under its
current or a previous name, from such an agent.

The agents' Flux identity can read and write every Secret of the organization
namespace. helm-controller keeps an agent's Helm release Secrets
(`sh.helm.release.v1.<release>.v<N>`) in the HelmRelease's namespace, and
Helm's Secret storage driver calls `get`, `list`, `create`, `update` and
`delete` on them (`agent-platform-tenant-flux`, which the Agent Platform chart
renders, grants these and no more). RBAC cannot narrow a `list`, so that identity can read
every Secret of the namespace, and a chart rendered through it can copy such
a Secret with Helm `lookup` into an object it renders, overwrite or delete any
Secret there, and get the token of any ServiceAccount there. Whoever may
create or change a HelmRelease in the namespace can trigger that: the members
bound to `agent-platform:editor` or `agent-platform:admin`. The HelmRelease
field lock of agent-platform's connectivity chart holds such a release to the
operator's chart source.

Every create records the caller as `agent-platform.giantswarm.io/created-by`
on the HelmRelease and, through the chart's `annotations` value, on the
Agent, and the caller's display name, when the IdP gives one, as
`agent-platform.giantswarm.io/created-by-name`; an update keeps both and
nobody can set or change them. `createdBy` and `createdByName` on
`get_agent` and `list_agents` are for display and filtering only, never for
authorization. `get_info` lists in `namespaces.managed` only the managed
namespaces in which the caller may create a HelmRelease.

## Sessions

`list_sessions`, `get_session`, `get_session_turn`, `start_session`,
`send_session_message` and `delete_session` let a caller, a meta agent working through muster for
instance, talk to an agent, read what it did and remove the conversation. A
conversation is a kagent `Session` of the `Agent` (kagent 2.0, `kagent.api.v1.SessionService`),
held in the controller's database. agent-manager calls the controller's gRPC
API through agentgateway at `--kagent-target` (`AGENT_MANAGER_KAGENT_TARGET`,
chart `kagent.controllerTarget`, default the in-cluster
`grpc://agentgateway.agent-platform.svc.cluster.local:8080`) with the caller's
IdP token as the bearer and no other identity: agentgateway validates the token
on the controller route and sets the identity the controller reads from it. The
calls never run as the ServiceAccount, so the target needs `--enable-oauth`,
and without the caller's token a session operation is `401 invalid_token`.

- `start_session` is `SessionService/CreateSession` for the Agent (`409
  conflict` while the Agent has no ready revision), then the first message
  over `A2AService/SendStreamingMessage` with the Agent as `tenant`
  (`<namespace>/<name>`) and the session as `message.contextId`. It answers
  once the agent has accepted the turn; the turn keeps running when the stream
  closes, and `get_session` shows it finish. `requestId` makes a retry
  idempotent: the same `requestId` answers the session the first attempt
  created, and when its first turn already carries the first message (the
  message id is derived from the `requestId`) it answers that turn's latest
  state and sends nothing, so a retry after a lost answer starts no second turn.
  The first-message A2A call requests kagent's HITL extension, so an approval
  or URL interaction can pause that turn for the person. The portal resumes
  the same task after the person's answer; activating HITL grants no approval.
  A start refused after kagent created its session deletes it again, which
  spends the `requestId`: a retry with it is refused `conflict`; use a new one
  (reuse one only when no answer came back).
- `message` is optional: without it `start_session` only creates the session
  and answers `{session, workspace}` with no `turn`. The caller then sends the
  first message with `send_session_message`, or itself over A2A, with the Agent as
  `tenant` and the session's `contextId` as `message.contextId`, for instance
  one that carries file parts or that the caller streams. A whitespace-only
  `message` is refused.
- `send_session_message` with `message` sends the next message of a session
  as the caller, over the same A2A call, and answers once the turn is
  accepted: poll `get_session` with `lastTurns: 1`. While the last turn is
  `SUBMITTED` or `WORKING` it is refused `conflict`. `requestId` makes a retry
  idempotent, as on `start_session`: the message id is derived from the
  session and the `requestId`, and a newest turn that already carries it is
  answered and nothing is sent.
- A turn in `INPUT_REQUIRED` or `AUTH_REQUIRED` waits on a request of kagent's
  HITL extension, which `get_session` and `get_session_turn` show as the
  turn's `input` (questions, tool calls to approve, a URL to open). The
  person answers it, never the caller: `send_session_message` without
  `message` asks them with an MCP form elicitation (an input request of
  protocol 2026-07-28, a server-initiated `elicitation/create` before), one
  field per question or one yes/no per tool call with an optional rejection
  reason, and sends the accepted answer to the paused task, the decision in
  the message's metadata under the extension's URI and, since A2A refuses a
  message without parts, a text part that says it in words. A tool call runs
  only when the person approved it. Declined or cancelled, nothing is sent and
  the turn keeps waiting. A client without form elicitation is refused
  `501`, and so is a sign-in (`url_elicitation_request`), which
  `send_session_message` does not answer yet. With `message` a paused turn is
  refused `400`. kagent checks that an answer answers the request and refuses
  it otherwise (`400`); an answer to an input the turn no longer waits on is
  refused `conflict`. The answer's message id is derived from the session,
  the turn and the request, so a retry sends it once.
- `workspaceGrant` on `start_session` starts the session in a workspace: the
  grant is the signed, short-lived token a workspace manager's
  `authorize_workspace` returned to the caller once they may read every
  repository of the workspace, naming the person (`sub`, their email), the
  workspace, its volume and the directories of it a session may mount.
  agent-manager holds no key: it decodes the grant without trusting it, refuses
  one that names another person, has expired or cannot be read (`403` or `400`
  with the reason, nothing created), and composes the request's
  `volume_source` from it, the session's own directory `sessions/${SESSION_ID}`
  read-write at `/workspace` and the workspace's git mirrors read-only at
  `/mirrors`, kagent's fixed layout, with the grant as the request's
  `admission_token`. kagent's admission verifies the grant against the
  workspace manager's published keys and refuses with its reason (`403`).
  The session shows its `volumeSource`, and the answer names the `workspace`.
  Without a grant the request is exactly the one the surfaces send today. The
  grant appears in no log line, error or response.
- `get_session` is `SessionService/GetSession` plus `A2AService/ListTasks`
  addressed to the session's Agent and filtered by its context. A turn is one
  task, indexed from 0 oldest first. The tasks are listed without their
  history, and only the turns answered are read whole (`A2AService/GetTask`),
  newest first. A session's tasks carry every tool call and response, so the
  answer is shaped to fit a caller's context:
  - `detail`: `summary` (default) is per turn the task id, state, timestamp,
    the user's message, the agent's reply (the task's status message, else
    its artifacts' text), one stub per tool call (`index`, `id`, `name`,
    `error`, `pending`) and the number of artifacts, never tool arguments or
    responses. `transcript` is per turn every message and, after them, every
    artifact (`role: artifact`), with tool call arguments clipped and tool
    results as stubs carrying their size. `full` answers the raw tasks
    (`tasks`, with history and artifacts).
  - `lastTurns` answers only the last n turns; `lastTurns: 1` is how to poll a
    running turn, and reads only that turn.
  - `maxBytes` (4096 to 33554432, default 100000) bounds the answer. The
    newest turns that fit are kept, in `summary` and `transcript` at most 200,
    and the older ones are counted in `omittedTurns` with `truncated: true`. A
    newest turn too big on its own is clipped (`clipped: true`), or in `full`
    left out. `full` with a large `maxBytes` answers the whole session as far
    as it fits, each turn read with its own `A2AService/GetTask`: far more than
    a context window holds, so it belongs in a file (`muster call <tool>
    --output json`, after a one-time `muster auth login`). It holds everything
    the agent saw and is customer data. A session whose tasks exceed 33554432
    bytes is still cut (`omittedTurns`). `get_session_turn` shares the ceiling.

  Tool calls are read from the A2A data parts the ADK writes, typed
  `function_call` and `function_response` under the metadata key `adk_type`
  or `kagent_type`. A response's `error` is an `isError: true`, or an `error`
  holding something (`true`, a message, an object with fields), in it or in
  any envelope it is wrapped in.
- `get_session_turn` reads one turn, named by its task id, its index or
  `last`, with `A2AService/GetTask`; a task of another session is `404`.
  `detail` `transcript` (default) answers its messages and then its artifacts
  from `fromMessage` on, `full` the same as A2A messages and
  `{artifact: …}` objects (`history`). What does not fit `maxBytes` is left
  for the next call: `nextMessage` is the `fromMessage` to continue with, and
  a single message or artifact too big on its own is clipped (`transcript`) or
  replaced by a note of its size (`full`). `toolCall`, an index or id of a
  tool call, answers that call instead: its arguments and its response
  unwrapped from the envelopes it travelled in (a runtime's
  `{result, isError}`, an MCP result's single text content, JSON in a string,
  as muster nests them). When they do not fit `maxBytes`, the smaller stays
  whole and the larger is clipped (`argsText`, `responseText`).
- Both read conversations of up to 10000 turns; a longer one is `409
  conflict`, as its newest turns could not be named.
- `list_sessions` is `SessionService/ListSessions` for one Agent, at most
  2000 sessions per answer. `nextPageToken` in the answer says more follow:
  list again with it as `pageToken`.
- `delete_session` is `SessionService/DeleteSession`: the controller ends the
  session's runtime, removes its state and answers it in
  `RUNTIME_STATE_DELETED`; it is gone from `list_sessions` and `get_session`
  after. The tool is annotated destructive. kagent scopes the delete to the
  session's creator, so a session of another person is `404 not_found`, as one
  that does not exist; while another operation on the session runs the delete
  is `409 conflict`, worth a retry.

Session and task bodies are kagent's proto3 JSON, passed through: session
`state` is `RUNTIME_STATE_*`, task `status.state` is `TASK_STATE_*`. The
`x-kagent-agent-instance-id` header is the gateway's to the runtime and is
never sent. The stubs are generated from `giantswarm/kagent-upstream`
(`hack/kagent-proto/`, `make generate-kagent`); the A2A stubs are the ones
`github.com/a2aproject/a2a-go/v2` ships, as in kagent. Every `A2AService`
call carries the `A2A-Version` header with the protocol version of that a2a-go
(`1.0`): kagent from 1.33.2 refuses an A2A call without it as an A2A 0.3 call
(`FailedPrecondition`, "this version is not supported"), and an older kagent
ignores it. `get_info` reports `capabilities.sessions`.

## Running

```sh
agent-manager serve \
  --kubeconfig ~/.kube/config --kube-context kind-agentlab \
  --kagent-namespace kagent --harness-name kagent \
  --agent-chart-oci-url oci://gsoci.azurecr.io/charts/giantswarm/agent \
  --skills-repositories https://github.com/giantswarm/agent-skills
```

Every flag has an environment variable (`agent-manager serve --help`).
Kubernetes access is required; the api.kagent.dev API version is discovered
from the server on `agents` (`--kagent-api-version auto`, fallback
`v1alpha3`), the Flux API versions on their resources. `--muster-url`
(`AGENT_MUSTER_URL`) composes the platform's muster MCP URL into every agent as
`muster.url`; unset, nothing is composed and the chart default applies.
`--target-muster-url` (`AGENT_TARGET_MUSTER_URL`) is the one agents on
workload clusters reach (see "Agents on a workload cluster").
`--muster-resource-identifier` (`AGENT_MANAGER_MUSTER_RESOURCE_IDENTIFIER`)
composes muster's OAuth resource identifier (RFC 8707) as
`muster.actorJwt.audiences`: on kagent 2.0 agents ask kagent for their Actor
JWT with it as the audience, and the egress gateway adds that JWT to the
agent's calls to muster. The agent
chart takes the key from 2.7.0 on the 2.x line and 3.1.0 on 3.x; an earlier
release refuses it. `migrate` takes the same flag and writes it into every
existing release, and reports a release whose chart refuses it as failed.

### Tracing

With `OTEL_EXPORTER_OTLP_ENDPOINT` set (chart: `observability.otel.endpoint`)
the server exports traces over OTLP, configured by the standard `OTEL_*`
variables (`OTEL_EXPORTER_OTLP_PROTOCOL`, `OTEL_EXPORTER_OTLP_HEADERS`,
`OTEL_TRACES_SAMPLER`, `OTEL_RESOURCE_ATTRIBUTES`). Every request but the
probes is a server span named after its route (`POST /mcp`, `GET /api/v1/`),
joined to an inbound `traceparent`. Under it an MCP request is an
`mcp.<method>` server span; a tool call's `mcp.tools/call` span carries
`gen_ai.tool.name` and `mcp.tool.name`, with a `tool.<name>` span around the
handler. The chart samples parent-based (`parentbased_traceidratio`, `0.1` of
the traces that start here). Unset, nothing is exported and `traceparent`
still propagates.

## Migrating an installation: `agent-manager migrate`

`agent-manager migrate` moves an installation's agents to the next Generic
chart major. Helm upgrades a release to the new chart, but nothing else moves
existing agents: the namespace's shared `OCIRepository` keeps tracking the old
range, and values the new chart or kagent API refuses are never rewritten.
`create_agent` reuses a namespace's `OCIRepository`: it warns when the range
differs and refuses when the source serves a chart below 4.x, so migrate first. The connectivity chart of the
[`agent-platform`](https://github.com/giantswarm/agent-platform) meta chart
runs `migrate` once per installation as a Job under a ServiceAccount of its
own, and it runs by hand with a kubeconfig the same way. Every phase is
idempotent and gated on the previous one; re-running is always safe, and a
second run on a migrated installation changes nothing and says so.

The target range (`--agent-chart-semver`, default `>=4.0.0-0 <5.0.0-0`) picks the path by its
major. A cluster serves one kagent line at a time and a namespace's releases
share one chart source, so the path belongs to the installation, not to a
release. Each release's deployed chart is checked against it: a release on a
chart older than the path's source major is reported as failed and never
rewritten. A range that admits two majors (`>=1.0.0`) is refused.

| Target | Path | Old line → new line | Precondition |
|---|---|---|---|
| `>=4.0.0-0 <5.0.0-0` | 2.x or 3.x → 4.x | the same `api.kagent.dev/v1alpha3` `Agent`, in kagent 2's shape (the kagent 2 upgrade converts the live Agents); the 2.x → 3.x values move; `toolset` becomes `tools` (duplicates, and `preset:none` beside others, dropped), `default` becomes `toolApproval`, `context` and the `kagent` block (`kagent.version` of chart 2.8) are dropped, and an agent without a tool list gets `tools: ["preset:default"]`, reported in `changes.set` (it had implicit full access: `preset:full` keeps it) | the served `Agent` schema has `spec.template.inline` (kagent 2), read from the apiserver's OpenAPI v3 document; `--dry-run` runs before it |
| `>=3.0.0 <4.0.0` | 2.x → 3.x | the same `api.kagent.dev/v1alpha3` `Agent`; values only (below) | `agents.api.kagent.dev` served |
| `2.x` | 1.x → 2.x | `kagent.dev/v1alpha3` `AgentTemplate` → `api.kagent.dev/v1alpha3` `Agent` | `agents.api.kagent.dev` served (kagent 1.3 line); `--dry-run` runs before it |
| `1.x` | 0.x → 1.x | `kagent.dev/v1alpha2` `Agent` → `kagent.dev/v1alpha3` `AgentTemplate` | `agenttemplates.kagent.dev` served (kagent 1.0 to 1.2 line) |

On the 2.x → 3.x path nothing of the old line is left to delete; the expand
phase rewrites what chart 3.0 changed and reports each change per release
(`changes.removed`, `changes.set`, log line `release rewritten`):

- `muster.requireApproval: true` becomes `default: Ask`, only where the muster
  binding renders (not with `muster.enabled: false` or a tool list of exactly
  `["preset:none"]`); there and for `requireApproval: false` the key is just
  dropped. `true` beside `default` or a `tools` setting fails the release and
  holds the other releases of its chart source.
- an unset `modelConfig.name` is written as `default-model-config`, what 2.x
  rendered.

A release is written only once a 3.x chart exists in the registry and the
namespace's source moves with it. Otherwise it is held `pending` with the diff:
GitOps-owned, source pinned by tag or digest or owned by git or the platform,
or source held by a sibling that is held or failed. A release with
`spec.valuesFrom` is never written: it is `failed` with what to change, holding
its source (one already on a 3.x chart is done).

Organization namespaces (`--organization-namespaces`, default `auto`: those
labelled `agent-platform.giantswarm.io/organization`) follow the same rules
except their chart sources, which are the agent-platform-operator's: a release
agent-manager owns is rewritten, a git-applied one gets its diff and holds its
siblings. The run writes its report in every organization namespace and, when
every release there is on 3.x values, annotates it
`agent-platform.giantswarm.io/agent-chart-ready-major: "3"` with
`.../agent-chart-ready-releases` naming them and
`.../agent-chart-ready-release-versions` recording each one's UID and
`metadata.generation` as the run left it (all removed again while one is
pending). The operator moves a source across a major only while that
annotation names the new major and every HelmRelease on the source matches
its recorded UID and generation (or no HelmRelease uses the source), so a
namespace with a release still on 2.x values stays on its 2.x chart, asking
as before, until the release is fixed and migrate runs again
(`kubectl create job --from=cronjob/<release>-agent-manager-migrate`). A
release created on the 2.x source after the run read the namespace, one
recreated under the same name or whose spec changed after the run, or a
failed write, holds the source the same way. Between the run's write and the
operator's move (within a minute of its next reconcile) a rewritten release's
2.x upgrade fails and it keeps its deployed revision, which still asks. The
operator recognises an agent-chart source by chart name too; a release on a
source of another chart is named in the warnings. A run that may not list,
read or write these namespaces fails before writing anything. Repair a held
organization release by applying the diff through its owner, replacing
`requireApproval: true` with `default: Ask`, never just deleting it.

A range admitting a pre-release of the next major (`<=3.0.0-rc.1`) or spanning
two majors (`3.0.1 || 2.6.0`) is refused.

Sessions: agent-manager already binds a Session on `requireApproval: true` as
`default: Ask` on 2.x, so running Sessions keep asking across the upgrade
(muster ignores `X-Muster-Tool-Approval` for a binding that carries settings).

```sh
agent-manager migrate --dry-run \
  --kubeconfig ~/.kube/config --kagent-namespace kagent --harness-name kagent \
  --agent-chart-oci-url oci://gsoci.azurecr.io/charts/giantswarm/agent --agent-chart-semver 2.x \
  --gitops-namespaces flux-giantswarm
agent-manager migrate --kubeconfig ~/.kube/config     # writes
```

It works on every Generic-chart release that renders into a managed namespace
(`--kagent-namespace`, `--managed-namespaces` — the same flags and variables
`serve` takes): the HelmReleases of the namespace whose `chartRef` is an
`OCIRepository` of the agent chart (`--agent-chart-oci-url`), plus the releases
elsewhere that the rendered objects' Flux provenance labels
(`helm.toolkit.fluxcd.io/name`, `helm.toolkit.fluxcd.io/namespace`) point at —
the fleet's GitOps-owned `sre-agent` releases live in `flux-giantswarm` with
`targetNamespace: kagent` — and any Generic-chart release in
`--gitops-namespaces` with a `targetNamespace` in the managed set. Releases
outside the managed namespaces, and releases and chart sources applied by a
Flux Kustomization, are read and never written. A release or source is
applied by one when its `kustomize.toolkit.fluxcd.io/name|namespace` labels
name a Kustomization that lists it in its `status.inventory` and has no
`spec.kubeConfig`, the rule of the agent tools (see "Write modes"): labels
that the inventory does not list do not count, nor does a Kustomization that
applies to another cluster, and the release is rewritten, or the source
moved, as one without them. Labels that the run cannot confirm (the Kustomization is gone, has
recorded no inventory yet, or the Job may not read it) keep the release or
source unwritten, and its reason names the cause. The reason of a listed one
names the Kustomization and, where the Job may read its `GitRepository`, the
repository, branch and path its file lives in. `serve`, which moves the agent
chart source it created to the configured URL and range on start, holds that
source to the same rule. It replaces a URL only while `metadata.managedFields`
name agent-manager as its one writer: a source that somebody else pointed at a
mirror or at a chart under test stays, and the log says so (`chart source not
moved to the configured chart`).

### 1.x → 2.x values

The 2.x values schema adds `agent.egress` and `plugins` and changes nothing
else, so 1.x values pass it. The change is under keys the schema leaves open,
where only the `api.kagent.dev` CRD would refuse them:

- A sub-agent binding `{agent: {name, description, templateRef, isolation}}`
  becomes `{subAgent: {name, description, templateRef}}`, in `extraTools[]`
  and in `extraAgentSpec.tools[]` (the escape hatch replaces the curated
  tools). `isolation: Shared` is dropped, since every sub-agent is Shared on
  `api.kagent.dev`. `isolation: Dedicated` has no 2.x form: the release fails
  and is left as it is.
- `labels["agent-platform.giantswarm.io/harness"]` is dropped. On 1.x it
  chose the Harness (the Harness admitted templates by it, and extra labels
  won over the chart's); on 2.x the Agent names its Harness in
  `spec.harnessRef` from `agent.harness`. A label naming another Harness than
  `agent.harness` becomes `agent.harness`.
- `agent.harness` is set when `--harness-name` is not the chart default and
  the values leave it unset.

A `subAgent.templateRef` resolves to an `api.kagent.dev` `AgentTemplate` in the
agent's namespace. Chart 2.x renders an `Agent` with its template inline and
never an `AgentTemplate`, so a binding to another Generic-chart agent finds
nothing after the move. The rewrite is still written, and the release's
`warnings` name the missing template; the parent `Agent` reports
`ResolvedRefs` False, and the wait phase lists it, until an `AgentTemplate` of
that name exists.

### 0.x → 1.x values

An installation that moves from the 0.10 platform to kagent API v2 has agents
as Generic chart 0.x releases rendering `kagent.dev/v1alpha2` `Agent` objects.
Chart 1.x refuses their values, upstream ships no migration, and the old CRD
and its objects survive the kagent upgrade untouched (`helm.sh/resource-policy:
keep`). The removed keys are dropped (`agent.runtime`, `replicas`,
`resources`, `nodeSelector`, `tolerations`, the whole `muster.serverRef`,
`muster.allowedHeaders`, `muster.stsWellKnownUri`, `skills.gitAuthSecretRef`:
the composer's own list), `muster.toolNames` becomes `muster.tools`, the 0.x
`skills` object (`refs[]`, `gitRefs[]`) becomes the 1.x list with every git ref
resolved to that ref's head commit and every tagged image to its digest (the
same path `create_agent` pins with, through `--skills-github-api` and
`GITHUB_TOKEN`), `agent.harness` is set when `--harness-name` is not the chart
default, the `driftDetection.ignore` paths under `/spec/declarative` (v1alpha2
fields) are dropped from the HelmRelease, and everything else (`agent.*`,
`modelConfig`, `toolset`, `muster.enabled`, `extraTools`, `extraAgentSpec`,
`labels`, `annotations`) is kept. A skill reference that cannot be resolved
(a private repository without a token) leaves the release pending.

### Moved connectors

When an installation moves connectors (muster `MCPServer`s) from muster's
namespace to `public-agents`, muster keys each one `public-agents/<name>`.
Unless muster lists `public-agents` in its `platformNamespaces`, it also
exposes the connector's tools as `x_public-agents_<prefix>_<tool>` in place of
`x_<prefix>_<tool>`, with no alias for the old names. `--moved-connectors`
(`AGENT_MANAGER_MIGRATE_MOVED_CONNECTORS`) names them, comma-separated: each
`<name>`, or `<name>=<toolPrefix>` for a connector whose `spec.toolPrefix` is
not its name (`github,pagerduty=pd`). An empty or malformed entry fails the
run before it reads anything. With it, the `server:` selectors of a moved
connector in the `tools` and `toolset` of every release the run reads, the
organization namespaces' included, are renamed; every other selector and
value stays:

| Before | After |
|---|---|
| `server:<name>` | `server:public-agents/<name>` |

No `tool:` selector is renamed. What happens to a release with one depends on
`--platform-namespaces` (`AGENT_MANAGER_MIGRATE_PLATFORM_NAMESPACES`,
comma-separated namespace names, empty by default), which gives the run
muster's own `platformNamespaces`. An empty entry or a name that is not a
DNS-1123 label fails the run before it reads anything.

When it lists `public-agents`, muster exposes the moved connectors' tools as
`x_<prefix>_<tool>`, as before the move, so the move renames no tool: every
`tool:` selector stays as it is, with its setting (`Block`, `Ask`, ...), and
only the `server:` selectors are renamed. Give it only where muster lists
`public-agents`: elsewhere the kept tool selectors match nothing after the
move.

When it does not list `public-agents`, muster does not repeat a server's
prefix in front of a tool whose own name starts with it, so before the move
`x_github_delete_repo` names the connector's tool `delete_repo` or its tool
`github_delete_repo`. After the move these are
`x_public-agents_github_delete_repo` and
`x_public-agents_github_github_delete_repo`, and the old name does not tell
which one it meant; a guess could drop a `Block` or add an `Allow`. A release
with a `tool:` selector whose name starts with `x_<prefix>_` of a moved
connector therefore fails and is not written, its `server:` selectors
neither: after the move its old names match nothing. Its report names each
such selector. The move change renames them by hand to the tool's name after
the move, or replaces them with `server:` or `preset:` selectors, and the run
is repeated. The run cannot tell another server's prefix from a tool name, so
a tool of a server that stays in muster's namespace and whose prefix starts
with a moved connector's prefix and `_` (`github_enterprise` beside a moved
`github`) fails its release the same way: replace it with that server's
`server:` selector or a preset. Like any failed release, it holds the
chart-major hop of its chart source's other releases, but not their renames.

A `tools` entry keeps its setting. A new name the list carries already is
listed once; with two settings the release fails and is left as it is, and so
does a list the rename takes over the chart's limit of 8192 bytes of
selectors: define a preset for its tools. A dry run lists every rename in
`changes.toolSelectors` and in the diffs, and every failure; review them
before the move change.

The rename runs on whichever path the target range picks, beside its rewrite.
A release whose values are on the target major already is renamed whatever its
chart source or its siblings say (the new selectors render alike under every
chart major), and a GitOps-owned, external or platform release gets the diff
(`changes.toolSelectors` lists each rename). Such a diff is named in the
namespace's `warnings` and holds neither the phase nor an organization's
ready mark. A release that also moves to the target major's values is held,
written or diffed as its path says, with the rename in the same write or
diff. A release with `spec.valuesFrom` gets a warning that says what to
rename by hand there: the run does not read those values. On the 2.x → 3.x
path such a release is not renamed at all; on the other paths the `server:`
selectors of its `spec.values` are.

A writing run raises the generation of each release it renames, and
agent-manager drops the [approval grants](docs/tool-approval.md) written at an
older generation: a renamed agent loses its grants (a connector admin's
`Allow` over that connector's `Ask`), on the connectors that stay too, and
asks again where they applied. A connector admin sets them again with
`set_agent_approval`. The grants on a moved connector would not hold anyway:
they name the connector's old `MCPServer`.

Run it as a dry run before the move, for the diffs the move change applies in
git, and as a writing run after it; a second run changes nothing. Without the
flag no selector is renamed. Give it the installation's own target range and
namespace flags, as its Job has them: `--organization-namespaces auto` reads
the organization namespaces on the paths to 3.x and 4.x only, and the default
`--agent-chart-semver` picks the path to 4.x.

### The phases

1. **Expand.** Every release's rewrite is computed and validated against the
   target chart's `values.schema.json` (the registry's, else the embedded
   2.x copy) **before** anything is written, a release that is already on
   target values included. The releases of one chart source are written only
   when every one of them can be: a failed or pending release holds its
   writable siblings (`pending`, `held: …`), since the source cannot move and
   target values under the old chart would fail their render. A writable
   release is updated in place; a GitOps-owned or external release gets its
   rewrite as a unified diff of the manifest in the report, and its
   OCIRepository's range move too, for the pull request in the owning
   repository. Last, the namespace's agent-chart `OCIRepository` moves to the
   target range (`--agent-chart-semver`, and `--agent-chart-semver-filter`
   when given; the default range brings a filter for releases and release
   candidates), only when every release it serves is on target values and
   the registry has a version in that range. Nothing is written while the
   registry has no version in the target range.
2. **Wait.** The contract runs only when the cluster serves the target line's
   resource, every release rendering into the namespace is deployed from a
   chart in the target range, every object the target chart renders is Ready
   (2.x: the `Agent`, by the `get_agent_status` verdict; 1.x: the
   `AgentTemplate`'s entry for `--harness-name` in `status.harnesses[]`), and
   no object of the old line is still rendered by a release Flux has yet to
   upgrade. Until then the report names what is pending and the command exits
   0.
3. **Contract.** The old line's leftover agent objects in the managed
   namespaces are deleted: on 2.x the `kagent.dev/v1alpha3` `AgentTemplate`
   objects no release renders any more (Helm removes the rendered ones when a
   release upgrades), on 1.x the `kagent.dev/v1alpha2` `Agent` objects (the
   bundled example agents of the kagent 0.10 chart among them). On 1.x the
   CRDs `agents`, `sandboxagents`, `agentharnesses`, `memories` and
   `toolservers` of `kagent.dev` follow, once every managed namespace has
   passed the gate and no v1alpha2 `Agent` exists outside the managed
   namespaces. On 2.x every 0.x `kagent.dev` CRD the api.kagent.dev line no
   longer serves (those five and `modelconfigs`, `remotemcpservers`,
   `modelproviderconfigs`, `mcpservers`) is deleted once every managed
   namespace has passed the gate, which an installation that jumped from 0.x
   straight to 2.x still has; a CRD that holds an object in any namespace is
   kept and the report names its objects, as other components
   (model-manager's `ModelConfig`) may still use it.

### The report

Every run writes a ConfigMap **`agent-manager-migrate-report`**
(`--report-configmap`) in each managed namespace and prints the same to
stdout; `--dry-run` prints and writes nothing, not even the report. Keys:

| Key | Content |
|---|---|
| `phase` | `expand` (a release still on the old major's values, a diff not merged, a source not on the range), `wait` (expand done, Flux/kagent catching up), `contract` (the gate passed; leftovers deleted this run), `complete` (nothing of the old line left) |
| `summary` | one sentence |
| `report.yaml` | the structured report below |

```yaml
namespace: kagent
phase: expand
summary: "expand phase (1.x -> 2.x): 1 release(s) rewritten, 1 unchanged, 1 with a diff for the owning repository, 0 pending, 0 failed; 1 item(s) gate the next phase"
run: {at: 2026-10-06T02:00:00Z, dryRun: false, version: 2.0.0, harness: kagent, path: "1.x -> 2.x",
      chart: {ociUrl: oci://gsoci.azurecr.io/charts/giantswarm/agent, targetSemver: 2.x, latestVersion: 2.0.0, schemaVersion: 2.0.0, schemaSource: registry}}
changed: true                      # this run wrote something in the namespace
releases:
  - name: lead
    namespace: kagent
    ownership: helmrelease         # helmrelease | gitops | external
    action: rewritten              # rewritten | unchanged | diff | pending | failed
    chartVersion: 1.5.3            # deployed chart version
    changes:
      removed: ["extraTools[1].agent.isolation"]
      renamed: ["extraTools[1].agent -> extraTools[1].subAgent"]
      set: ["agent.harness=claude"]                         # 0.x -> 1.x also: skills, driftIgnoreRemoved
      toolSelectors: ["tools: server:github -> server:public-agents/github"]   # --moved-connectors
    warnings:                      # what the write does not wait for
      - "sub-agent templateRef \"helper\" names no agenttemplates.api.kagent.dev in namespace kagent; …"
    template: {name: lead, exists: true, verdict: ready, summary: "…"}  # wait phase: the Agent (2.x) or AgentTemplate (1.x)
  - {name: sre, namespace: kagent, ownership: helmrelease, action: unchanged, reason: "already on the 2.x values", chartVersion: 1.5.3}
  - name: sre-agent
    namespace: flux-giantswarm
    targetNamespace: kagent
    ownership: external
    action: diff
    reason: "never written by this command: …"
    diff: |                        # unified diff of the manifest (runtime metadata and Flux labels stripped)
      --- a/helmrelease-flux-giantswarm-sre-agent.yaml
      +++ b/helmrelease-flux-giantswarm-sre-agent.yaml
      …
sources:                           # the agent-chart OCIRepositories
  - {name: agent, namespace: kagent, ownership: helmrelease, action: moved, from: ">=1.5.0 <2.0.0", to: 2.x}      # moved | unchanged | not-moved | diff
agents:                            # the old line's agent objects found
  - {name: by-hand, namespace: kagent, kind: kagent.dev/v1alpha3 AgentTemplate, action: not-migratable, reason: "no Flux provenance labels: …"}
  - {name: sre, namespace: kagent, kind: kagent.dev/v1alpha3 AgentTemplate, owner: kagent/sre, action: awaiting-upgrade}      # awaiting-upgrade | not-migratable | deleted
pending:                           # what gates the next phase
  - "release flux-giantswarm/sre-agent: its rewrite (the diff in this report) is not applied in the owning repository yet"
contract:                          # once the gate passed
  agentsDeleted: [by-hand]
  crds:                            # the hop's CRDs (1.x -> 2.x: the 0.x kagent.dev ones)
    - {name: agents.kagent.dev, action: deleted}          # deleted | absent | kept | unchecked
```

### Exit codes and permissions

The exit code is `0` whenever the run did what the cluster's state admits
(pending or failed releases included, they are in the report) and non-zero
only for what needs an operator: no cluster access, a target range with no
migration path, the target line's kagent API not served (on 2.x a dry run goes
ahead and reports it), a read or write the API server refused, the report not
writable.

The Job runs as its own ServiceAccount, `<chart>-agent-manager-migrate` in the
kagent namespace, which the connectivity chart binds. It needs, in the
managed namespaces: `helmreleases` get/list/update, and `create`, which it
only asks about (a SelfSubjectAccessReview: the run covers the managed
namespaces where it may create one, and creates none); `ocirepositories`
get/list/update; `configmaps` get/create/update; `events` list (diagnostics;
optional); `secrets` get on the skills credential
(`--skills-git-auth-secret-name`) where a release names one of its previous
names; and per path:

- 2.x → 3.x: `agents` of `api.kagent.dev` get/list. In the organization
  namespaces it reads (`--organization-namespaces`; `auto` lists the
  `namespaces` labelled as an organization's, cluster-wide):
  `helmreleases` get/list/update, `ocirepositories` list, `agents` of
  `api.kagent.dev` list and `configmaps` get/create/update. It reads the
  skills credential there as well; without `secrets` get, a release that
  names a previous name keeps it.
- 1.x → 2.x: `agents` of `api.kagent.dev` get/list and its `agenttemplates`
  list; `agenttemplates` of `kagent.dev` list/delete.
  To remove the 0.x CRDs: cluster-wide `customresourcedefinitions` get/delete
  for the nine names above and list on their `kagent.dev` resources; without
  them the run goes on and reports those CRDs `unchecked`.
- 0.x → 1.x: `agenttemplates` of `kagent.dev` get/list, `agents`
  (`kagent.dev/v1alpha2`) list/delete; and
  cluster-wide `customresourcedefinitions` get/delete for the five names
  above and, best effort (the run goes on without it), `agents` list to refuse
  the CRD deletion while objects exist outside the managed namespaces.

In the namespaces the provenance labels and `--gitops-namespaces` name:
`helmreleases` get (and list in `--gitops-namespaces`) and `ocirepositories`
get. In the namespaces the Flux
labels of the releases and sources name: `kustomizations` of
`kustomize.toolkit.fluxcd.io` get, without which every labelled release and
source stays unwritten, and `gitrepositories` of `source.toolkit.fluxcd.io`
get, without which the report names no repository. The connectivity chart
grants these two `get` rights in `agentManager.migration.gitopsNamespaces`,
and in `agentPlatformOrganizations.fluxNamespace` while the run reads the
organization namespaces. Skill refs (0.x → 1.x) are
resolved through the GitHub API (`--skills-github-api`, `GITHUB_TOKEN`) as
`list_skills` does; without a token public repositories resolve and a private
ref is reported as pending. The Job also needs egress to the chart registry,
and to the GitHub API on 0.x → 1.x. The connectivity chart's start hook,
which creates the run's Job from its CronJob, runs as the same
ServiceAccount and gets `cronjobs` get and `jobs` get/create in the kagent
namespace; the run uses neither.

## Helm chart

`helm/agent-manager` — see its [README](helm/agent-manager/README.md). Keys
the [`giantswarm/agent-platform`](https://github.com/giantswarm/agent-platform)
meta chart sets for its `agent-manager` component: `kagent.namespace`,
`harness.name`, `agentChart.*`, `muster.url`, `mcp.enabled`, `oauth.*`,
`muster.mcpServer.*`, `skillManager.url`, `skills.repositories`, and
`flux.helmReleaseServiceAccount` (derived from `kagent.fluxServiceAccountName`).
Optional, off by default: `muster.mcpServer.enabled` (renders an
`mcpservers.muster.giantswarm.io` CR), `httpRoute.enabled`,
`networkPolicy.enabled`.

Upgrading: see [UPGRADE.md](UPGRADE.md) for what each release asks of an operator.

## Development

See [docs/development.md](docs/development.md).
