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
only with that label.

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
  `create_organization` take the organization's `name`, not `organization`,
  and no `public`. `get_organization` and `delete_organization` answer both
  namespaces; `update_organization` refuses `public` as an argument it does
  not take.
- A call with `namespace: public-agents-<name>` is refused with the
  organization's name and `public: true`, for every caller: every person
  reaches a public namespace.
- `set_organization_model` with `public: true` writes the public namespace's
  own ModelConfig, and the credential form saves its key there.
- Mode commit with `public: true` is refused (`unsupported`): a later release
  writes the public namespace in git. Nothing is written, in git or live, and
  the organization's content path is never the target.

The REST routes take a namespace in their path and address
`public-agents-<name>` as they address `agents-<name>`; their `organization`
and `cluster` query parameters name a workload cluster. The credential route,
`GET /api/v1/organizations/{organization}/credentials/{secret}`, takes
`?public=true`.

## Who reaches which namespace

agent-manager finds an organization's namespace in the `Organization`'s
status and checks that namespace's labels: the organization's name, its UID
where both are known, and the `space` label on the public namespace and none
on the organization namespace. A namespace that is not reported yet, or whose
labels do not match, answers `conflict` ("not ready"). A call to the
organization namespace answers as before when the public namespace is not
reported.

A caller passes when it manages the `Organization` (`update`), or when it may
list Agents in the namespace the call goes to: the public one with
`public: true`, the organization namespace without. Every other caller gets
`not_found`, as for an organization that does not exist. Every read and write
after that runs as the caller, so Kubernetes RBAC and kagent decide it.

`list_organizations`, and its `member` and `createAgents` permissions, ask
about the organization namespace only: a person who is no member is not
listed, though every person may list the Agents of every public namespace.
`list_organizations` and `get_organization` answer `publicNamespace` beside
`namespace`, to the same callers as before. What a delete erases names the
public namespace under `erases.public`, with its agents and their sessions,
which people who are not members started too.

agent-manager's own ServiceAccount reads the `Organization`, the namespaces'
labels, an agent's HelmRelease for its tool approval settings, and the
approval grants. None of these gives a caller something the caller cannot
read: an agent's grants are attached only to a release the caller read, the
listing of grants asks for the caller's list of the releases first, and a
session start answers only the toolset the agent's RemoteMCPServer carries.

## `list_agents` with `public` alone

`list_agents` with `public: true` and no `organization` answers the agents of
every public namespace the caller may list, each with the `organization`
whose public namespace it is in and `public: true`. It takes the public
namespaces from agent-manager's own cached list of labelled namespaces and
lists the Agents of each as the caller: one list for each organization. A
namespace whose Agents the caller may not list is neither listed nor named;
`unreadableCount` counts the ones that failed for another reason.

`publicNamespaces` names, with its organization, each public namespace that
holds an agent or a muster `MCPServer` the caller may list (a second list in
each namespace), so a client can name a public MCP server of a namespace with
no agent. An empty public namespace is named nowhere: a person learns an
organization from what it shares, or by asking with its name, never from a
list of every organization.

## The managed namespaces

The public namespaces carry the organization label, so they are managed
namespaces too. What each user of the managed namespaces does with them:

| Consumer | Public namespaces |
|---|---|
| `get_info` `namespaces.managed` | In it, where the caller may create HelmReleases: one more access review for each organization. |
| `list_agents` without `organization` | Not reached: it lists one namespace, by default the installation's kagent namespace. |
| `list_approval_grants` without `namespace` or `organization` | Left out, as before public namespaces existed; with `organization` and `public: true`, that public namespace's grants. |
| `toolchain_users` | In it; each agent and session there carries its organization and `public: true`. |
| `get_session`, `delete_session` | A session of a public agent answers its organization and `public: true`, from the namespace's labels. |
| The default agent (`get_info` `defaultAgent`, `default` on agents) | Left out: an agent of a public namespace is never the installation's default. |
| The name check of the platform's agents | In it: a name the platform ships is refused there too. |
| The startup sweep of pending grant syncs | In it. |
| `agent-manager migrate --organizations auto` | In it: it checks and marks the agent chart major of each labelled namespace, which agent-platform-operator waits for before it moves the namespace's chart source. |
| A REST route with a namespace in its path | Accepts a public namespace, as an organization namespace. |
