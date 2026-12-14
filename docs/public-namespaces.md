# Public namespaces

Every organization with the Agent Platform has two namespaces, both kept by
agent-platform-operator:

- its organization namespace, `agents-<name>`, which its members reach;
- its public namespace, `public-agents-<name>`, where it shares agents and MCP
  servers with every person on the installation. The operator binds the
  organization's admins (`agent-platform:admin`) and the installation's
  "everyone" subjects (`agent-platform:platform-user`) there, and nobody else.

The operator reports both in the `Organization`'s status: the organization
namespace in the `agentPlatform` entry of `status.namespaces`, the public
namespace in `status.capabilities.agentPlatform.publicNamespace`. It labels
both with the organization's name (`agent-platform.giantswarm.io/organization`)
and UID (`agent-platform.giantswarm.io/organization-uid`), and the public one
also with `agent-platform.giantswarm.io/space: public`. A namespace is public
only with that label. agent-manager finds the namespace with mcp-toolkit's
`k8s/organization` resolver: a reported namespace that is missing, being
deleted, or does not carry all of these labels, the UID included, is not
ready, and the call is refused with nothing written.

## The `public` argument

Every MCP tool that takes `organization` also takes `public`, a boolean.
`public: true` sends the call to the organization's public namespace in place
of its organization namespace, and the answer carries `public: true`. For
example, `get_agent` with `organization: acme`, `name: triage` and
`public: true` reads the agent `triage` in `public-agents-acme`.

- `public: true` without `organization` is refused, except on `list_agents`
  (see below). `public` with `namespace`, or with `cluster`, is refused: the
  organization decides the namespace, and a public namespace has no workload
  clusters. A value that is not `true` or `false` is refused.
- `list_organization_members`, `add_organization_member` and
  `remove_organization_member` refuse `public: true`: an organization's
  members are those of its organization namespace, and the public namespace
  has no members of its own.
- `get_organization`, `update_organization`, `delete_organization` and
  `create_organization` act on the `Organization` itself, by its `name`. They
  take `public` and ignore it: it changes neither whom they admit nor what
  they write. `get_organization` answers both namespaces,
  `delete_organization` erases both, and agent-platform-operator creates both
  and follows an update in both.
- `move_agent` acts in both namespaces, so it takes `to` (`public` or
  `private`) in place of `public`; see [Moving an
  agent](#moving-an-agent-between-the-two-namespaces).
- A call with `namespace: public-agents-<name>` is refused with the
  organization's name and `public: true`, for every caller: every person
  reaches a public namespace.
- `set_organization_model` with `public: true` writes the public namespace's
  own ModelConfig, and credential-api writes its key there.
- Mode commit with `public: true` writes the organization's public path,
  `<contentPrefix>/<name>/public`, which the Kustomization
  `public-agents-<name>` applies into the public namespace: an agent's files
  under `agent-manager/` there, a model, connector, egress policy or
  credential as its counterpart goes in the content path. Public files never
  land in the content path itself, and the content path's
  `kustomization.yaml` never lists `public`. A content path without a
  kustomization file refuses the write, and so does a public path whose
  kustomization file has another name than `kustomization.yaml` (an agent
  write is not refused: it lists `agent-manager` in that file). [Organizations in commit
  mode](organizations-commit-mode.md#the-public-path) has the rules. Without
  the organizations commit mode, which names the public path, mode commit
  refuses a public namespace (`unsupported`). A namespace that
  `--managed-namespaces` names takes the same rules when it is public.

The REST routes name their namespace, `public-agents-<name>` as
`agents-<name>`, and refuse `?public=true`; their `organization` and
`cluster` query parameters name a workload cluster. `GET /api/v1/agents`
takes `?public=true` without a namespace, organization or cluster, as
`list_agents` does. The credential route,
`GET /api/v1/organizations/{organization}/credentials/{secret}`, takes
`?public=true`.

## Moving an agent between the two namespaces

`move_agent` moves an organization's agent from its organization namespace to
its public namespace (`to: public`), or back (`to: private`), as the caller.
`organization`, `name` and `to` are required; `to` has no default. Both
namespaces are resolved as for every tool, the organization namespace first,
so a person who is no member gets `not_found`. It is an MCP tool only: no
REST route moves an agent.

In mode apply it writes the agent's HelmRelease in the target with the
source's `spec.values` unchanged but for the model (see "The model" below),
then deletes the source's HelmRelease, both as the caller, so Kubernetes
RBAC decides; today only the organization's admins may write both
namespaces. Before either write the API server judges
both with a dry run (`dryRun=All`): a caller who may not create in the target
or delete in the source is refused, and nothing is written. A write of the
target that fails deletes nothing. The source is deleted only while it is the
release that was read (a delete precondition on its UID and
resourceVersion): a source that another write changed meanwhile is kept.
When the delete of the source fails after the target was written, the answer
says that the agent is in both namespaces, that a changed source was kept,
and to finish with `delete_agent` on the source; `move_agent` refuses the
agent while the target holds it.

**The model.** Each namespace has its own ModelConfigs, and the two
namespaces of an organization often name their models differently. When the
target has a
ModelConfig of the name in the values (`modelConfig.name`), the model stays.
When it has none, the move writes the target's default model in its place:
the one ModelConfig there annotated
`agent-platform.giantswarm.io/is-default-model-config: "true"`, the model
that `create_agent` takes when it is given none. This holds in both
directions and in both modes. The answer, and its dry run, name the switch in
`modelChange`:

- `from`: the model that the source's values name;
- `to`: the target's default model, which the moved release names;
- `reason`: one sentence, which `notes` repeats.

`modelChange` is absent when the model stays. In mode commit the pull
request's body states the switch too. A target that lacks the model and has
no default model (none marked, or several) refuses the move
(`invalid_request`), and the refusal names the missing model and the
ModelConfigs of the target, or, when it has none, who adds one.

Values that name no model move as they are, with no `modelChange`, and the
chart renders the same model for them in the target as in the source: up to
agent chart 2.x, values without `modelConfig` take the chart's default name,
`default-model-config`, which the target may not hold; from chart 3.0.0 they
render no model, as an empty `modelConfig.name` does. Either way the Agent is
not Ready until the namespace holds a model of that name, or until something
sets one.

The model that the chart renders decides. The chart renders the escape
hatch `extraAgentSpec.modelConfig.name` over `modelConfig.name`, an empty one
too, and the move never rewrites it. When the target holds the model that the
override names, the Agent runs on it there: the move switches nothing,
`modelConfig.name` included, and `modelChange` is absent. An empty override
renders an empty model name, which the Agent's CRD refuses in both
namespaces: the move switches nothing for it either, and the API server's dry
run of the rendered objects refuses the move. When the target has no
ModelConfig of the name that the override gives, no switch of
`modelConfig.name` would reach the Agent: the move is refused
(`invalid_request`) and says to take `extraAgentSpec.modelConfig` out first.

Nothing is written when:

- the target holds the name (`conflict`), as `create_agent` checks it;
- the target lacks the agent's model and has no default model, or lacks the
  model that `extraAgentSpec.modelConfig.name` gives (see "The model" above);
- the values name what the target does not hold: their egress policies,
  connectors or Harness, each local to its namespace, or a default workspace
  of the source namespace; on a coding Harness, the model that the agent
  runs on in the target speaks another protocol or a plugin has a format the
  Harness does not read; or the values fail the chart's schema or the API
  server's dry run of the rendered objects there. The move rewrites no other
  value: change the agent first, or add what is missing to the target;
- the target has no agent chart source yet (agent-platform-operator keeps one
  in each namespace of an organization);
- the source's release is suspended, takes `spec.valuesFrom`, ships with the
  platform or is a bare Agent; one applied from git needs mode commit, as for
  every agent write.

The move takes no MCP server along and rewrites no tool list. An admin creates
an MCP server where it belongs, with its credential entered again.

The answer, and its dry run, say what the move ends and what stays behind:

- `sessions`: kagent deletes the Sessions of a deleted Agent, running and
  stopped ones, so the agent's Sessions in the source go, the caller's and
  every other person's, in both directions. `sessions.yours` names the
  caller's own, as kagent lists them to the caller. `sessions.others` counts
  every other person's, running and stopped, with no name and no content, as
  `delete_organization`'s preview counts them: agent-manager asks kagent as
  the caller for every person's Sessions of the agent. kagent allows that
  only to a caller who may list Sessions in the whole cluster, which no role
  of an organization grants, so for an organization's admin `others` is null
  and `sessions.othersUnavailable` states that every other person's Sessions
  go too, with kagent's refusal as the reason they are not counted. No new
  right is given to anybody for this.
- `privateServers` and `warnings`, on a move to the public namespace: the
  selectors of the agent's tool list that name an MCP server outside the
  public namespaces and muster's own namespace, a `server:` selector with
  another namespace (`server:<namespace>/<name>`) or a `tool:` selector of a
  managed namespace that is not public (`tool:x_<namespace>_<server>_<tool>`).
  A person who is no member of that namespace gets none of their tools.
  Presets and workflows are muster's to resolve and are not looked into.
- `notes`: the agent's own skills credential Secret (`gitAuthSecretName`) is
  not copied, and the target needs one of that name. Its approval grants are
  keyed to the source's release and do not move. Mode apply drops them with the source's delete (`dropped`);
  the tool settings move with the values, and a connector admin grants an
  Allow over a connector's Ask again with `set_agent_approval`.

In mode commit the move is one pull request as the caller: it adds the
release's file under `agent-manager/` of the target's path (the public path,
or the content path) and removes the source's, with the source's chart
source file when no other release uses that chart source and the file holds
it alone; a file that holds more, or none, stays, and `notes` names it. The
target's file takes
`spec.values` of the source's file in git, with the model switched as "The
model" above says, as every agent write in mode
commit starts from the file: a change that is merged and that Flux has not
applied yet moves too, and a difference from the live release is not
refused. The checks above judge those values. The pull request follows the
rules of every public write: public files only in the public path, a content
path with a kustomization file, and a content path whose `kustomization.yaml`
never lists `public`. Both files must be in one repository and on one branch, in two
directories, and the target's path must not hold the agent's file already.
Nothing is written live; after the merge Flux installs the agent
in the target and uninstalls it from the source.

## Who reaches which namespace

agent-manager finds an organization's namespace in the `Organization`'s
status and checks that namespace's labels: the organization's name, its UID
where both are known, and the `space` label on the public namespace and none
on the organization namespace. A namespace that is not reported yet, or whose
labels do not match, answers `conflict` ("not ready"). Only the namespace a
call goes to is checked: a call to the organization namespace does not
depend on the public namespace.

A caller passes when it manages the `Organization` (`update`), or when it may
list Agents in the namespace the call goes to: the public one with
`public: true`, the organization namespace without. Every other caller gets
`not_found`, as for an organization that does not exist. Every read and write
after that runs as the caller, so Kubernetes RBAC and kagent decide it.

`list_organizations`, its `listAgents` and `createAgents` permissions and
`member` ask about the organization namespace only: a person who may not
list its agents there is not listed, though every person may list the Agents
of every public namespace.
`list_organizations` and `get_organization` answer `publicNamespace` beside
`namespace`, to the callers they list or answer by those rules. What a
delete erases names the
public namespace under `erases.public`, with its agents and their sessions,
which people who are not members started too.

agent-manager's own ServiceAccount reads the `Organization`, the namespaces'
labels, an agent's HelmRelease for its tool approval settings, and the
approval grants. None of these gives a caller something the caller cannot
read:

- an agent's grants are attached only to a release the caller read, and the
  listing of grants asks for the caller's list of the releases first;
- a session start binds the release's tool list in muster, and answers it
  only where the caller reads the release or where it is the live one the
  agent's RemoteMCPServer carries; else `toolsetWithheld` says why it is
  left out;
- a write refused while the organization is being erased, or is in Pending
  erase, names that state to a caller admitted to the organization
  namespace; any other caller learns that the organization takes no writes.

## `list_agents` with `public` alone

`list_agents` with `public: true` and no `organization` answers the agents of
every public namespace the caller may list, each with the `organization`
whose public namespace it is in and `public: true`. It takes the public
namespaces from agent-manager's own cached list of labelled namespaces and
reads each as the caller, as `list_agents` reads one namespace: its Agents,
RemoteMCPServers and HelmReleases, then its muster `MCPServer`s, up to eight
namespaces at once. A namespace whose Agents the caller may not list is
neither listed nor named; `unreadableCount` counts the ones that failed for
another reason.

`publicNamespaces` names, with its organization, each public namespace that
holds an agent or a muster `MCPServer` the caller may list, so a client can
name a public MCP server of a namespace with no agent. An empty public namespace is named nowhere: a person learns an
organization from what it shares, or by asking with its name, never from a
list of every organization.

## The managed namespaces

The public namespaces carry the organization label, so they are managed
namespaces too. What each user of the managed namespaces does with them:

| Consumer | Public namespaces |
|---|---|
| `get_info` `namespaces.managed` | In it, where the caller may create HelmReleases: one more access review for each organization. |
| `list_agents` without `organization` | Not reached: it lists one namespace, by default the installation's kagent namespace. |
| `list_approval_grants` without `namespace` or `organization` | Left out; with `organization` and `public: true`, that public namespace's grants. When the public namespaces cannot be listed, only the configured namespaces are read. |
| `toolchain_users` | In it; each agent and session there carries its organization and `public: true`. |
| `get_session`, `delete_session` | A session of a public agent answers its organization and `public: true`, from the namespace's labels. |
| The default agent (`get_info` `defaultAgent`, `default` on agents) | Left out: an agent of a public namespace is never the installation's default. When the public namespaces cannot be listed, only the configured namespaces are read. |
| The name check of the platform's agents | In it: a name the platform ships is refused there too. |
| The startup sweep of pending grant syncs | In it. |
| `agent-manager migrate --organizations auto` | In it: it checks and marks the agent chart major of each labelled namespace, which agent-platform-operator waits for before it moves the namespace's chart source. |
| A REST route with a namespace | Accepts a public namespace, as an organization namespace. |
