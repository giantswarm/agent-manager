# Tool approval per agent

What agent-manager does for it. The concept (modes, floors, connector
settings) is in [Governing tool calls](https://github.com/giantswarm/agent-platform/blob/main/docs/tool-approval.md).

## The tool list

The agent chart's `tools`: selectors (`preset:`, `server:`, `workflow:`,
`tool:`), each optionally `Allow`, `Ask` or `Block`, plus an optional
`toolApproval` for entries without a setting. The tools take both under these names;
`default` and, in answers, `defaultApproval` are the deprecated names of `toolApproval`.

```yaml
tools:
  - server:pagerduty
  - server:github: Ask
  - tool:x_github_merge_pull_request: Allow   # holds over GitHub's Ask only with a grant
  - tool:x_github_delete_repository: Block
toolApproval: Ask
```

- muster combines these with the connectors' settings (strictest wins). An
  `Allow` over a connector's `Ask` holds only with a grant (below).
- `tools`/`toolApproval` are written only where the chart the release gets takes
  them (on create: the namespace's agent chart source, per its
  `status.artifact.revision`; on update: the release runs such a chart or
  already has `toolApproval`), which every 4.x chart does. Otherwise the save
  is refused `conflict`: move the agent to chart 4.x with `migrate` first. It is
  `unsupported` where the installation itself is configured for an older chart.
- Settings are refused `unsupported` while this installation does not bind
  them (`muster.toolApproval.enabled` off, or no bindings endpoint or sender
  token). The chart leaves it off by default; the agent-platform chart turns
  it on where muster binds `muster-approval-binder` to agent-manager's
  ServiceAccount. A muster that refuses the sender token (403) starts no
  Session: the start fails `approval_unavailable`, naming the Role.
- `toolset` stays accepted (a list without settings).
- `get_agent`/`list_agents` report `toolSettings`, `toolApproval`, `grants`,
  `approvalSettings` and `approvalEnforcement`: `enforced`, `not-enforced`
  (no sender, no release, `spec.valuesFrom`, or an older chart without
  `tools`: sessions of an agent with settings are refused) or `pending` (the
  release has not run its current generation); `approvalEnforced` is the same
  as a boolean, omitted while pending.
- The chart also renders the settings as the header `X-Muster-Tool-Approval`
  on the agent's RemoteMCPServer, which muster applies to calls no Session
  binding covers. It carries no grants, so it only tightens.

## Which tool changes what

| Tool | Changes | Refuses |
|---|---|---|
| `create_agent` | everything | an `Allow` over a connector's `Ask`; `default: Allow` |
| `update_agent` | display name, tags, description, prompt, model, icon, labels, annotations | every other field, naming the tool that takes it |
| `update_agent_access` | `tools` (`toolset`), skills, plugins, egress, `egressPolicyRefs`, connectors, Harness, git credential, `refreshSkills`, default workspace, toolchains | a new or changed `Allow` over a connector's `Ask`; `default` |
| `set_agent_approval` | `settings` of listed entries, `toolApproval` | an unlisted entry; an `Allow` over `Ask` for a caller who is no connector admin; a grant in mode commit or on a release with `valuesFrom` |

- **Allow over Ask**: agent-manager asks muster's `filter_tools` with the
  agent's list (`agentTools`) as the caller, at `--muster-mcp-url`. A muster
  that cannot answer, or does not echo `agentTools`, refuses such a write with
  `approval_unavailable`. A request without an `Allow` never asks.
- **Connector admin**: a `SelfSubjectAccessReview` as the caller for `update`
  on `mcpservers.muster.giantswarm.io` in the connector's namespace. Only with
  downstream OAuth; otherwise nobody is one.
- The split tools take only their declared arguments, exactly as named.
- **Conflicts**: `get_agent`/`list_agents` report an opaque `etag`; pass it as
  `etag` to `update_agent`, `update_agent_access`, `set_agent_approval` or
  REST `PATCH` and the write is refused `conflict`, writing nothing, when the
  release's spec changed or the release was recreated since: read the agent
  again with `get_agent` and apply the change to what it holds now.
  `validate_agent` with `update: true` takes `etag` too and reports a stale one
  as `valid: false` with the same message in `errors`. A status change of the
  release leaves the `etag` as it was.
  `generation` and `expectedGeneration` still work the same way, but `etag`
  replaces them and they will be removed; a call that sends both is checked
  by `etag` only. `set_agent_approval` also answers `conflict` when the list
  changed under it.

## Approval grants

A grant is one connector admin's `Allow` over one connector's `Ask`, for one
entry (or the `toolApproval`) of one agent. Grants are agent-manager's own records,
never part of the agent's values, so a value written past agent-manager
(GitOps, a hand edit) cannot carry one.

- **Storage**: ConfigMap `approval-grants-<agent uid>` (key `grants.json`,
  versioned `approval.agent-manager.giantswarm.io/v1`) in a namespace that
  holds nothing else (`--approval-grants-namespace`, chart
  `muster.toolApproval.grantsNamespace`, default
  `<release name>-approval-grants`). Only agent-manager's ServiceAccount reaches
  it. Each grant records entry, server, connector UID, `grantedBy`, `grantedAt`,
  the release `generation` and the server's own `tools` covered when granted:
  a tool the connector starts asking for later is not covered.
- **Trust boundary**: RBAC. Whoever may write ConfigMaps in the grants
  namespace may lift any connector's `Ask` for any agent. A record whose name,
  labels and agent disagree, or that does not decode, is skipped and logged.
- **Reads**: `list_approval_grants` (optional `namespace`, `server`) and the
  `grants` of `get_agent`/`list_agents`. It answers `{grants, unreadable,
  unreadableCount}`: a namespace the caller may not list is named in
  `unreadable`, an organization the caller is no member of is skipped, other
  read failures are only counted.
- **Generation**: a grant holds only for the HelmRelease `metadata.generation`
  its save wrote. Any spec change (a chart bump, `suspend`) moves it and drops
  the grant at the next bind or save.
- **Preview**: `validate_agent` with `update: true` reports existing exceptions
  the proposed save drops, including the entry, connector and reason. Pass
  `approval` with the `settings` or `toolApproval` for a following
  `set_agent_approval` to validate it against the proposed list. A refused
  approval makes the preview invalid. The write checks the caller again.
  For either a create or an edit with a subsequent approval write, require
  both `valid: true` and `approvalChecked: true`. The latter confirms the
  proposed approval passed the caller's checks, including permission to update
  the HelmRelease in apply mode. An edit preview reports the grants either
  write would drop, including a grant renewed later for future sessions. These
  grants govern the agent's tool calls. Connector OAuth credentials are separate.
  With MCP 2025-06-18 and later, `validate_agent` declares its `outputSchema`
  and returns the report in both `structuredContent` and JSON text. Earlier
  versions receive the JSON text.
- **Saving**: every live save keeps a grant only while its entry is `Allow` and
  the saver is admin of its connector, and re-records it. A call muster marks
  as an agent's (`X-Muster-Caller-Kind: agent`) keeps none; on
  `set_agent_approval` it records only what it names, after muster asked the
  person. A save to git (mode commit) drops every grant; `delete_agent` drops
  the record. A recreated agent has a new uid and no grants.
- **Running Sessions**: after every save or drop of an agent with grant
  history, agent-manager sends `PATCH /session-bindings/grants` to muster with
  the grants to `keep`, removing the other marks from running Sessions. The
  record is marked `pendingSessionSync` until muster confirms (three tries
  with backoff); a mark left set is resent on the agent's next start, save or
  read and swept at agent-manager start (sender token alone). When muster was
  not told, the save result carries `sessionsUpdated: false` and a warning, and
  running Sessions keep their grants until the resend.

## Session bindings

With `--muster-approval-sender-token-file` (chart `muster.toolApproval.enabled`)
every bind of a Session carries the agent (`<namespace>/<name>`), `agentDisplayName`
(its `ui.giantswarm.io/display-name`, at most 80 characters), the settings,
`default` and live grant marks, sent with agent-manager's projected
ServiceAccount token (audience `muster`) in `X-Muster-Approval-Sender`, which
muster reviews. `delete_session` unbinds with the same token.

- **Which release**: the one rendering the agent, found by its Flux labels.
  Agents listed in `muster.toolApproval.platformReleases` (the default agent)
  are bound by that release only; the start is refused when their labels name
  another. Any other agent is bound by the release `create_agent` made
  (agent's namespace, agent's name), or by a release in a namespace listed in
  `muster.toolApproval.releaseNamespaces` (an installation's own GitOps
  namespace, whose writers it trusts); a label naming another release is
  refused. The release must render that very Agent.
- **Who reads**: each object the start checks (the Agent, the release, the
  agent's RemoteMCPServer) is read by the first reader that may:
  agent-manager's ServiceAccount, else the person starting the Session. The
  ServiceAccount gets HelmReleases where this chart grants it (the managed
  namespaces, `platformReleases`, `releaseNamespaces`) and, with tool approval
  on, in an organization namespace where agent-platform-operator binds it
  (`get` on HelmReleases only). It reads no other kind there: the Agent and the
  RemoteMCPServer are read as the person.
- **Release on another cluster**: `muster.toolApproval.platformAgents` carries
  the release's `tools` and `toolApproval` (from an agent chart below 4.x:
  `toolset`, `default` and `muster.requireApproval`), bound without grants. The start is refused when the Agent is unreadable, its labels name
  another release, or its RemoteMCPServer's `X-Muster-Tool-Approval` differs.
- **Refused** (`approval_unavailable`) rather than run without the agent's
  `Ask` and `Block`: a Flux-rendered agent has no release or one rendering
  another Agent; the release takes `spec.valuesFrom` with settings, inline or
  in the `X-Muster-Tool-Approval` header of the agent's RemoteMCPServer (only
  inline values are bound; also with tool approval off); this installation does
  not bind settings; muster did not take them (`X-Muster-Approval-Settings` not
  `bound`; the binding is removed again).
- **Refused** (`forbidden`) when no reader may read an object the start
  checks: the Agent or the release, or, for a release with `spec.valuesFrom`
  and no inline settings, the agent's RemoteMCPServer (also with tool approval
  off). Any other error of these reads fails the start.
- A muster without per-agent settings refuses the bind's new fields: agents
  without settings still bind, agents with settings are refused.
- The bindings URL defaults to muster's in-cluster Service over http (a log
  warning for http outside the cluster). For https, trust comes from the
  system CAs and `--muster-bindings-ca-file` (chart `muster.bindingsCA`). The
  path shares muster's MCP port, so a NetworkPolicy cannot narrow it: muster's
  sender review is the boundary.

## Logs

Every line carries `agent`, `tool`, `savedBy`, `callerKind`.

| `msg` | Extra fields |
|---|---|
| `agent tools changed` | `before`, `after` |
| `agent access changed` | `field`, `before`, `after` |
| `approval grant recorded` | `entry`, `server`, `connectorUid`, `generation`, `tools`, `kept` |
| `approval grant dropped` | `entry`, `server`, `connectorUid`, `reason` |
| `approval grants removed from running sessions` | `kept`, `bindings`, `dropped` |
| `approval grants record skipped` (warn) | `configmap`, `reason` |
| `pending approval grant syncs swept` | `sent`, `failed` |

Skill and plugin URLs with credentials (`user:password@`) are refused; one
written before is redacted (`***@`) in `agent access changed`.
