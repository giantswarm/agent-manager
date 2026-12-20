# Organizations in commit mode

On an installation whose configuration lives in git, the organization tools take
`mode: commit`. Every write is first dry-run on the API server as the caller, so a
change the caller could not apply live is refused before a pull request exists. Then
agent-manager opens a pull request as the caller (the GitHub App user token) in the
installation's repository. Each write's pull request has a head branch of its own, cut
from the base branch: the object's branch name (`agent-manager/<verb>-<name>`),
an underscore and a random suffix. A second write of the same object is refused while a
pull request of the object is open, also one on the name without a suffix that an older
agent-manager opened. When two writes of the same object arrive at almost the same time
and each opens a pull request, the pull request with the lower number stays: the write
that opened the other one closes it and answers the same conflict. When that close
fails, the answer names both pull requests and asks the caller to close the second one.
This page states the repository layout the tools write and
what the repository must have before an installation turns on
`tenants.commit.repository`.

Credential input uses a [prepared credential operation](organization-credentials.md).
Its HTTPS save opens one pull request containing both the consumer and encrypted
Secret. Commits, over MCP and REST, use the configured RFC 8693 manager App grant.

## The layout

| What | Path | Applied by |
|---|---|---|
| The `Organization` (`security.giantswarm.io`, with `spec.capabilities.agentPlatform` and the admins in `spec.admins`) | `<objectsPath>/<name>.yaml` | the installation's Kustomization (`deletionPolicy: Orphan`) |
| A model, connector, egress policy or member binding (`editor`, `user`) | `<contentPrefix>/<name>/<kind>-<object>.yaml` (`modelconfig-claude.yaml`, `rolebinding-organization-editors.yaml`) | the organization's own Kustomization, which agent-platform-operator creates |
| A credential Secret | `<contentPrefix>/<name>/<secret>-secret.enc.yaml` | the organization's own Kustomization, decrypted with the installation's SOPS key |
| An agent's HelmRelease (`create_agent` with `organization` and `mode: commit`) | `<contentPrefix>/<name>/agent-manager/<agent>.yaml`, listed by the content path's `kustomization.yaml` | the organization's own Kustomization |
| The public path: the public namespace's models, connectors, egress policies, credential Secrets and agents (`public: true`) | `<contentPrefix>/<name>/public/`, with each object's file as in the content path (`public/modelconfig-claude.yaml`, `public/<secret>-secret.enc.yaml`, `public/agent-manager/<agent>.yaml`) | the Kustomization `public-agents-<name>`, which agent-platform-operator creates, into the public namespace `public-agents-<name>` |

- `objectsPath` (`--organizations-objects-path`) is a directory that the installation's
  Kustomization builds. Its `kustomization.yaml` lists one file per organization. It
  stays, with `resources: []`, when the last organization goes, and agent-manager never
  changes a `kustomization.yaml` above it.
- A create writes the organization's content path with an empty `kustomization.yaml`,
  so the organization's own Kustomization (`agents-<name>`) builds it before it has
  content. The removal of the last object keeps that file, with `resources: []`.
- In the same pull request, a create writes the public path's
  `<contentPrefix>/<name>/public/kustomization.yaml`, also with `resources: []`. The
  Kustomization `public-agents-<name>` applies that path into the public namespace
  `public-agents-<name>`, so it builds from agent-platform-operator's first reconcile
  and does not fail on a path that does not exist. A dry run shows both files in
  `commit.files`. Its `commit.liveSteps` and the pull request's body name each path
  and the Kustomization that applies it. A content path that exists already gets its
  public path from the first public write (see [The public path](#the-public-path)).
- The content path's `kustomization.yaml` never lists `public`. Kustomize builds only
  what that file lists, so the organization's own Kustomization never applies the
  public files into the organization namespace. agent-manager writes both files
  beside gitops-commit's `layout.Build`, because the parent step of `layout.Build`
  lists a directory in its parent's `kustomization.yaml`, and every public write
  leaves the content path's `kustomization.yaml` as it is.
- A create refuses a content path that holds files, also when only `public/` holds
  them: an earlier organization of that name left them, and the new organization
  would get them. Remove them first.
- `contentPrefix` (`--organizations-content-prefix`, default
  `agent-platform/organizations`) must be agent-platform-operator's `commitMode.path`
  without its `{name}`. The installation's Kustomization must never include it,
  so the two directories may not contain each other (agent-manager refuses to start
  with such a configuration).
- `create_agent` writes into the content path only when no Flux Kustomization names
  the target: one that applies the namespace's agent chart source, one of its agent
  releases or the Namespace, lists it in its inventory and has no `spec.kubeConfig`,
  comes first. So the content
  path is the target of an organization's first agent. The content path, like a
  Kustomization's target, is a target that agent-manager finds: a target that the caller
  names (`repository`, `branch`, `path`) must be that same one, and another is refused
  (`conflict`) with the found target named. A caller's target is taken only where
  agent-manager finds none (see "Write modes" in the README). The agent chart source is
  never a file there: the
  organization's Kustomization cannot
  apply an `OCIRepository`, and agent-platform-operator keeps one in each organization
  namespace. Until it exists, `create_agent` refuses.
- An organization's members may not read the organization Namespace, which is
  cluster-scoped. When the caller's read of it is refused, `create_agent` uses the Flux
  labels that agent-manager's ServiceAccount reads on the Namespace, and no other label:
  labels to a Kustomization that lists the Namespace in its inventory give that
  Kustomization's target, read as the caller, as for a caller who can read the
  Namespace. A caller who may not read that Kustomization gets an error that names
  it, not the content path, unless it is the organization's own
  Kustomization (see the next item). A Namespace without the labels
  leaves the target to the content path. A read of the Namespace that fails for another
  reason is an error.
- Once the first agent is merged, its release carries the Flux labels of the
  organization's own Kustomization. agent-platform-operator keeps that Kustomization in
  its Flux namespace and names it after the organization namespace, and an organization's
  members may not read it. When the labels name that Kustomization and the caller's read
  of it is refused, agent-manager reads it with its own ServiceAccount, and its
  inventory decides as for a caller who reads it:
  - it lists the release (or, for a new agent, the Namespace): `create_agent`,
    `update_agent`, `update_agent_access`, `set_agent_approval` and `delete_agent` in
    mode commit use the content path, as for the first agent, and mode apply refuses
    the release (`gitops_owned`). The answer names no Kustomization, and a delete asks
    for no step by hand: the organization's Kustomization prunes;
  - it does not list the release, whose labels are therefore forged: mode commit refuses
    it (`conflict`: use mode apply), and mode apply writes it live;
  - it is gone or has recorded no inventory yet: both modes refuse, as for a caller who
    reads it;
  - it lists the release and builds from a source that is not a GitRepository (an
    OCIRepository, for one): both modes refuse it, naming that source, also with a
    target that the caller names, as for a caller who reads it.

  The ServiceAccount needs `get` on Kustomizations in the Flux namespace. Where it may
  read the Kustomization's GitRepository too, the target is the Kustomization's own, as
  for a caller who reads it, and the answer names the Kustomization. Where it may not
  read the Kustomization either, mode commit uses the content path without the
  inventory check, and mode apply refuses the release, as before. A refused read of a
  Kustomization of another name stays an error.

  The ServiceAccount reads the Kustomization only where the release's
  `kustomize.toolkit.fluxcd.io/namespace` label names the Flux namespace that the chart
  value `tenants.fluxNamespace` (`--organizations-flux-namespace`) gives. Labels that
  name the organization's Kustomization in another namespace are the caller's refused
  read: mode commit answers `forbidden`, mode apply refuses the release
  (`gitops_owned`), and the ServiceAccount reads nothing. (A release whose namespace
  label is missing or empty carries no Flux labels to Flux: it is written live.) The
  check needs the value:
  without it the name label alone decides, so a member who sets the namespace label to
  another namespace, where the ServiceAccount's read is refused too, gets the content
  path without the inventory check. The Agent Platform chart sets the value from
  `agentPlatformOrganizations.fluxNamespace`.
- A target that the caller names (`repository`, `branch`, `path`) is taken in an
  organization namespace only where agent-manager finds none: a release that no
  Kustomization lists (no labels, or labels that the inventory does not list, also as
  the ServiceAccount reads it), labels that cannot be confirmed, or a new agent whose
  namespace's objects give no target. It must then be the organization's content path:
  another repository, branch or path is refused (`invalid_request`), and nothing is
  written, so no pull request of an organization's agent opens where the
  organization's own Kustomization does not apply it. The answers that ask for a
  target name the content path. A target that agent-manager finds, such as the
  target of a Kustomization that lists the release, stays as it is. Without the
  organizations commit mode (`tenants.commit.repository`), which names the content
  path, a target that the caller names in an organization namespace is refused
  (`unsupported`), and nothing is written. So it is in a namespace whose
  organization label (`agent-platform.giantswarm.io/organization`) is empty, also
  with the organizations commit mode, and the refusal names that label, not a
  missing mode. In both cases the answers in which agent-manager finds no target
  ask for no target, and each names the cause: labels that cannot be confirmed
  (`conflict` in mode commit, `gitops_owned` in mode apply) say to call again once
  Flux applied the Kustomization; a new agent that no object of the namespace gives
  a target (`invalid_request`), or whose Namespace's Kustomization moves objects to
  another namespace (`conflict`), says to use mode apply; and mode apply's refusal
  of labels whose Kustomization nobody may read, or whose source gives no commit
  target, gives the cause alone. Where agent-manager's own read of the Namespace
  fails, so that it cannot tell whether the namespace belongs to an organization,
  these answers ask for no target either: they keep their codes, name that read
  with its error, and say to call again later. The public
  namespace keeps its own rule (see [The public path](#the-public-path)), and
  `move_agent` takes no target.

  `list_agents`, `get_agent`, `get_agent_status` and the answers of the writes report
  the release as these writes treat it (see "Ownership" in the README): `managed:
  gitops` where the inventory lists it, from a GitRepository or from another source;
  `helmrelease` where its labels are forged; and `unconfirmed`, with
  `helmRelease.gitOpsUnconfirmed`, where the Kustomization has no inventory yet or
  neither the caller nor the ServiceAccount may read it. Until the ServiceAccount has
  the right, an organization's members therefore see their GitOps agents as
  `unconfirmed`.
- A content path can have no `kustomization.yaml`: git did not get it from
  `create_organization` in mode commit, for example for an organization created in mode
  apply. Flux then generates its kustomization from the files there, with `agent-manager/`
  of the agent tools. An organization write in mode commit into such a content path does
  not create a `kustomization.yaml` there, also when it only removes a file, and does not
  list the content path in a `kustomization.yaml` above it. A dry run shows no such file
  in `commit.files`. Flux continues to generate the list, with the agents and every
  other file. A `kustomization.yaml` of the write's own objects would leave them out,
  and the organization's Kustomization would prune them. A write that removes a file
  adds `<contentPrefix>/<name>/.gitkeep` when git does not have it: git keeps no empty
  directory, and the organization's Kustomization would fail on a path that does not
  exist and prune nothing. Flux's generator lists YAML files only, so the `.gitkeep`
  changes nothing that Flux applies, and a delete of the organization removes it with the
  rest of the content path. Where the content path has a `kustomization.yaml`, the
  write lists its objects there, as before. Keep a kustomization file in a content
  path that has a `public/`: Flux's generated kustomization takes in every
  subdirectory, so without one the organization's own Kustomization would apply
  `public/` into the organization namespace. A public write into such a content path
  is refused (see [The public path](#the-public-path)).
- `delete_agent` in mode commit of the last agent in such a content path (one with no
  kustomization file) also adds `<contentPrefix>/<name>/.gitkeep` when git does not
  have it. Without it, the merge removes `agent-manager/` and with it the content path,
  and the organization's Kustomization fails on a path that does not exist before it
  prunes the agent's HelmRelease. With it, Flux builds the path as an empty
  kustomization and prunes the HelmRelease. This holds for every target of the agent
  tools, not only a content path (see "Write modes" in the README). A dry run shows the
  `.gitkeep` in `commit.files`.
- An organization write in mode commit into a content path whose kustomization file is
  a `kustomization.yml` or a `Kustomization`, with no `kustomization.yaml`, is refused
  (`conflict`), also on a dry run, and nothing is written. agent-manager lists and
  unlists an organization's objects only in a `kustomization.yaml`, and Flux builds
  only what the other file lists: it would not apply an object that the write adds,
  and a file that the write removes would stay listed there and fail the build. The
  answer names the file and the way out: rename it to `kustomization.yaml`, then call
  again. A content path with more than one kustomization file is refused too, and the
  answer names the files: Kustomize refuses such a directory, so Flux applies nothing
  of it. Keep one, named `kustomization.yaml`. `create_organization` and
  `delete_organization` are not refused: they write the whole content path. The check
  runs on the base, then again on the branch that the write cuts, at one commit of it,
  before the commit: a kustomization file that reaches the base after the first check
  and before the cut is refused the same way, and the cut branch stays without a commit.
  A dry run reads the base alone.
- The agent tools edit whichever kustomization file the path above `agent-manager/`
  has (see "Write modes" in the README): where the content path's kustomization file
  is a `kustomization.yml` or a `Kustomization`, an agent write in mode commit lists
  `agent-manager` there, and `delete_agent` of the last agent takes the entry out with
  the directory, so Flux prunes the HelmRelease. That path keeps its kustomization
  file, so the delete adds no `.gitkeep`.
- The admins are not a file of the content path: they are `spec.admins` of the
  organization's file, and agent-platform-operator binds them to `agent-platform:admin`
  in the organization namespace.
- The organization's file carries `kustomize.toolkit.fluxcd.io/prune: disabled`. A
  file that leaves git therefore never erases anything.
- A Secret is never in any other file. gitops-commit treats the
  `-secret.enc.yaml` name as secret, encrypts the file for the age recipients of the
  repository's `.sops.yaml`, and refuses it when no creation rule covers its path. A
  non-Secret object whose file name would contain `secret` or `credential` is refused.
- The values the files carry are what git says: an update starts from the file in git,
  not from the live object, so the API server's defaults do not enter the repository.
  The update reads the file on the base, then checks again that the file is there on
  the branch that the write cuts, at one commit of it, before the commit. A file that
  leaves the base in between, for example by the merge of the object's delete, is
  refused with the same `conflict` as a file that the base does not have, and the cut
  branch stays without a commit: the commit would bring the file back into git.
  The agent tools follow the same rule: `update_agent`, `update_agent_access` and
  `set_agent_approval` in mode commit start from `spec.values` of the agent's file, so
  a change that is merged and that Flux has not applied yet stays (see "Write modes"
  in the README). They keep what the file sets besides `spec.values` (other spec
  fields, labels and annotations) and add no spec field the file omits (no
  `spec.serviceAccountName`, no `spec.chartRef` beside a `spec.chart`), as
  mode apply keeps the live release's. A head cut from the base must still hold
  the release file that the write read: a change of it merged in between refuses
  the write (`conflict`), and nothing is committed.
  With `newPullRequest`, `update_agent` is refused (`conflict`) while a pull
  request of the agent is open, instead of adding to it. A file that holds a second release of another namespace is refused
  by these writes and by `delete_agent` in mode commit, which would remove it, only for
  a caller who can read the organization's Kustomization: for other callers,
  agent-manager cannot see its `spec.targetNamespace` or its inventory.

## Objects that Flux applies

The organization tools hold an existing object to the rule of the agent tools (see
"Write modes" in the README): the object is applied from git when its
`kustomize.toolkit.fluxcd.io/name|namespace` labels name a Kustomization that lists it
in its `status.inventory` and has no `spec.kubeConfig`, read as the caller. A
Kustomization with a `spec.kubeConfig` (a `secretRef` or a `configMapRef`) applies to
another cluster, so it applies no object of this cluster, whatever its inventory
lists. Whoever may write an object may set its labels, so labels alone do not count.
This holds for a model, a connector, an egress policy, a member binding and a
credential's consumer, in the organization namespace and in the public namespace, and for the `Organization` in `update_organization`.
Where the object's file lives stays the layout above: the objects path, the content
path or the public path.

| The Kustomization that the labels name | Mode `apply` | Mode `commit` |
|---|---|---|
| lists the object | refused (`gitops_owned`), naming the Kustomization | the pull request changes its file |
| does not list it (forged labels), has a `spec.kubeConfig` (another cluster, whatever its inventory lists, also before it has recorded one), or the object carries no labels | written live | refused (`conflict`: written live, use mode `apply`), naming the cause |
| is gone, or has no `spec.kubeConfig` and has recorded no inventory yet | refused (`gitops_owned`), naming the cause | refused (`conflict`), naming the cause: call again once Flux applied the Kustomization |
| lists it and applies it from a source that is not a `GitRepository` | refused (`gitops_owned`), naming that source | refused (`invalid_request`), naming that source |
| may not be read: by the caller, and, for the Kustomizations below, by agent-manager's ServiceAccount either | refused (`gitops_owned`): Flux may apply it | the pull request changes its file, as before the inventory rule: the labels alone count |

- An organization's members may not read the organization's own Kustomization
  (`agents-<name>`, `public-agents-<name>` in the Flux namespace). Where the caller's
  read of it is refused, agent-manager reads it with its ServiceAccount, as for the
  agent tools, and its inventory decides; with `tenants.fluxNamespace` set, only where
  the object's namespace label names that namespace.
- An organizations-admin may not read the installation's Kustomization that applies
  an `Organization`. Where the caller's read of it is refused, `update_organization`
  (both modes), `get_organization`, `list_organizations` and `delete_organization`'s
  answer read the Kustomization that the `Organization`'s labels name with the
  ServiceAccount, whatever its name, only while `tenants.fluxNamespace` is set and only
  where the namespace label names that namespace: the agent-platform chart's Role
  (`agent-manager-kustomization-reader`) gives the ServiceAccount `get` on
  Kustomizations there. Without the value, the ServiceAccount reads none for an
  `Organization`.
- The ServiceAccount reads no other Kustomization for the caller. So where the caller
  may not read another one, or the ServiceAccount does not read it, mode commit takes
  the labels alone (the last row above), and mode apply refuses. The agent tools answer
  `forbidden` there instead.
- A credential follows its consumer: `replace_organization_credential` in mode
  `apply` is refused for a consumer that Flux applies, or may, and in mode `commit`
  for a live consumer that git does not apply.
- `delete_organization` reads the `Organization`'s label alone, not the inventory: its
  second step, Erase now, follows the merge that takes the organization out of the
  installation Kustomization's inventory. So mode `apply` refuses the delete of a
  labelled organization, and mode `commit` refuses an organization without the label.
- What an answer reports follows the same rule, as the writes decide it, never the
  labels alone: `gitops` of an organization
  (`list_organizations` for a caller who manages it, `get_organization`, and the
  answers of `update_organization` and `delete_organization`) is set only where the
  Kustomization lists the object. Where it cannot confirm the labels (gone, no
  inventory yet, nobody may read it, or the read failed), `gitOpsUnconfirmed` says
  why and `gitops` is absent: Flux may apply the object, so mode `apply` refuses it,
  and mode `commit` answers as the table above says. Forged labels
  report neither. One request reads each Kustomization once.
- After an organization's delete pull request merged, the installation's
  Kustomization no longer lists it, so its answers carry no `gitops`;
  `delete_organization` still takes mode `commit`, as its `orphaned` condition
  (reason `DeleteMerged`) says.

## The public path

A write with `public: true` and `mode: commit` lands in the organization's public
path, `<contentPrefix>/<name>/public`, which the Kustomization `public-agents-<name>`
applies into the public namespace. Each object's file there is the one its
counterpart has in the content path, and a pull request of a public object has a
branch name of its own (`agent-manager/public-<verb>-<name>`), so a public object
and an organization namespace's object of the same name do not wait for each other.

- The organization tools (`set_organization_model`, `set_organization_connector`,
  `set_organization_egress_policy`, `delete_organization_object`,
  and `replace_organization_credential`) write the
  public path as they write the content path: its `kustomization.yaml` lists their
  files where it has one, keeps an empty list when the last one goes, and Flux
  generates the public path's kustomization where it has none.
- The agent tools find the target of a public agent as they find it in the
  organization namespace, but from `public-agents-<name>` or the public path: the
  public path while no Flux object of the public namespace names a target, the
  Kustomization `public-agents-<name>` that the release's Flux labels name when the
  caller may read it, and the public path when the caller may not, with the inventory
  of `public-agents-<name>` read by agent-manager's ServiceAccount as for the
  organization namespace. The files go under `agent-manager/` there.
- A public write never lands outside the public path. A target that the caller
  names (`repository`, `branch`, `path`) is refused where agent-manager finds another
  one (`conflict`, naming the found target), and, where it finds none, when it is not
  the public path (`invalid_request`). A target that the Flux labels lead to and that
  is not the public path is refused too (`conflict`). Without the organizations commit
  mode, which names the public path, mode commit refuses a public namespace
  (`unsupported`), and so it does for a public namespace whose organization label is
  empty, naming that label.
- The content path's `kustomization.yaml` never lists `public`, whatever the public
  write: gitops-commit's `layout.Build` would list the public path in the
  `kustomization.yaml` above it, the content path's, and agent-manager leaves that
  file as it is. A dry run names no file outside the public path.
- A public write is refused (`conflict`) when the content path has no kustomization
  file, neither `kustomization.yaml`, `kustomization.yml` nor `Kustomization`: Flux
  would then generate the content path's kustomization, which takes in every
  subdirectory, and the organization's own Kustomization would apply the public
  files into the organization namespace. The answer names the content path and the
  way out: add a `kustomization.yaml` there that lists its files and directories and
  not `public/`. A `kustomization.yml` or a `Kustomization` lists what Kustomize
  builds too, so a content path with one is not refused.
- The public path's own kustomization file is held to the rules of the content path's:
  an organization write into a public path whose kustomization file is a
  `kustomization.yml` or a `Kustomization`, or that has more than one kustomization
  file, is refused (`conflict`); an agent write lists `agent-manager` in that file, and
  is refused only where the path has more than one kustomization file.
- An organization created in mode commit before the public path has no public path
  in git. The first public write creates it with its own file, and the Kustomization
  `public-agents-<name>` builds it from then on; Flux generates its kustomization from
  its files. An organization created in mode apply has no kustomization file in its
  content path either, so its first public write is refused until a person adds one
  (see the item above).
- `delete_agent` of the last public agent keeps the public path, as for every
  target: without a `kustomization.yaml` there, it adds
  `<contentPrefix>/<name>/public/.gitkeep`, so the public Kustomization builds the
  path and prunes the agent's HelmRelease.
- A credential operation of the organization namespace does not read the public
  path's files: the public namespace's objects never read its Secrets.

## What the repository needs

1. **A SOPS creation rule** for the credential files, with the installation's age
   recipients, for example:

   ```yaml
   creation_rules:
     - path_regex: ^agent-platform/organizations/.*-secret\.enc\.yaml$
       encrypted_regex: ^(data|stringData)$
       age: age1...
   ```

   Do not write a rule that matches every file of the content path. gitops-commit then
   treats each file as secret and refuses every write of an object that is not a Secret,
   since it would encrypt the file once and never update it again.

2. **CODEOWNERS for the organization paths**, naming the platform team, and branch
   protection that requires a code owner's review:

   ```text
   /agent-platform/organizations/                               @giantswarm/team-bumblebee
   /management-clusters/<mc>/agent-platform-organizations/      @giantswarm/team-bumblebee
   /.github/CODEOWNERS                                          @giantswarm/team-bumblebee
   ```

   The platform team owns the CODEOWNERS file itself. An organization's admin can
   therefore neither change the rule nor approve a merge into an organization's path
   alone.

3. **"Automatically delete head branches"** turned on in the repository's settings.
   Every write opens its pull request on a new branch, and agent-manager deletes none:
   without the setting, the branch of each merged pull request stays. The branch of a
   pull request closed without a merge, and of a write refused after its branch was cut,
   stays in either case.

### Why the platform team reviews every organization pull request

Until giantswarm/agent-platform-operator#15 gives each organization its own Flux source
or SOPS key, every organization path is decrypted with the installation's one key. An
organization's `kustomization.yaml` can list a file of another organization's path
(`../billing/tenant-credential-x-secret.enc.yaml`), and its Kustomization would decrypt
and apply it in the organization's namespace. The organization's Flux identity cannot
write outside its namespace, but it can copy another organization's credential into its
own. Platform review of every merge into the organization paths is the control against
this. Two companions narrow it:

- giantswarm/giantswarm#39013: a CI check in the installation repositories that refuses
  `..`, absolute paths and remote bases in an organization's `kustomization.yaml`;
- giantswarm/flux-app#384: kustomize-controller without remote bases.

giantswarm/agent-platform-operator#15 is the long-term fix.

## Deleting an organization

`delete_organization` with `mode: commit` takes two steps:

1. Without `confirm`, it opens the pull request that removes the organization's file and
   its whole content path (every file listed under it, nested `kustomization.yaml`
   files and the public path `public/` included), and marks the live object with
   `agent-platform.giantswarm.io/delete-pull-request: <url>`. Nothing is erased.
   agent-platform-operator reports the organization `AgentPlatformOrphaned` with
   reason `DeleteMerged` once the file has left the installation Kustomization's inventory.
2. After the merge, the organization is pending erase once agent-manager has read the
   merged pull request's files, found the object's file removed by it (a move that
   GitHub reports as a rename does not count), and found that no file under the objects
   path still defines the organization on the base branch. Without `confirm` the call
   answers what is erased. With `confirm: <name>` (Erase now) it sets
   `kustomize.toolkit.fluxcd.io/prune: enabled` on the live object and deletes it; the
   operator erases it.

While the operator reports the organization `AgentPlatformOrphaned` with reason
`DeleteMerged` (Pending erase), and while it is being erased, `update_organization` and every write
tool of its contents (members, models, connectors, egress policies and credentials), in
both modes, answer `conflict`: Erase now, or restore its file to keep it. A caller who
may not read the organization gets `forbidden`, not its state. Reads and `delete_organization`
keep working.

The erase is refused:

- while the object's file is still in git, also when the pull request the object names
  is merged (a merged pull request that did not remove the file is not the delete);
- when the file is gone from git without a merged delete pull request (Missing from
  git): restore the file instead. `lastAppliedRevisionUrl` on the organization links the
  last commit that held it (the operator's
  `status.capabilities.agentPlatform.lastAppliedRevision`), and
  `lastAppliedFileUrl` the file itself at that commit (`lastAppliedFile`, the path mode
  commit keeps it at);
- when the merged delete pull request did not remove the file itself: it was edited
  before its merge, and another merge removed the file (Missing from git), or it moved
  the file to another path (a rename on GitHub), which may still define the
  organization in git. Restore the file, or move it back, and open the delete again with
  `mode: commit` and no `confirm`;
- when a file under the objects path, whatever its name, still defines the
  organization on the base branch: a move whose content changed so much that GitHub
  reports a removal and an addition, or a definition that the pull request or a later
  commit wrote there. A document defines it when it is an `Organization` of its name,
  whatever namespace it carries (the kind is cluster-scoped), also as an item of a
  `List`. Where
  a kustomization under the objects path could make another document the organization
  (the table in "What the scan is for" below gives the rule), that document is taken
  as a match too. The answer names the file, and each kustomization that made the
  match and why: remove that definition and erase again, or move the file back and
  open the delete again. A resource file that does not parse defines nothing, since
  Kustomize cannot apply it either; a kustomization that does not parse makes every
  organization document a match. When the objects path cannot
  be read (a read fails, or the repository's tree is too large for one read), nothing
  is erased (see "What the scan is for" below);
- when a kustomization under the objects path loads files from outside it: a
  `resources`, `components` or `bases` entry that is a remote (it holds `://` or `//`),
  a path that leaves the objects path, or one that names no file or directory under it.
  The scan does not read what such an entry loads, so whether it still defines the
  organization is unknown. The answer names the kustomization and the entry: bring
  what it loads under the objects path, or remove the entry, and erase again;
- when GitHub cannot list the merged pull request's files: whether it removed the file
  is unknown, so nothing is erased. Call again to retry. A pull request of more than
  3000 files never lists, since GitHub lists at most 3000: restore only the object's
  file, not the content path, and open the delete again. The merge removed the content
  path already, so the new delete pull request changes the objects path only, and its
  files list.

### What the scan is for

The scan of the objects path gives an early, clear answer for the usual mistake: a
delete pull request that moved the organization's file instead of removing it, or a
later commit that wrote it again. A file named `kustomization.yaml` (`.yml`,
`Kustomization`) is read both as its directory's kustomization and as a resource file,
since another kustomization may list it as one. The answer "pending erase" and the
erase take the same scan.

The scan reads the whole objects path at one commit: it reads the head of the base
branch once, then the tree and every file at that commit. A commit that lands during
the scan does not change what it reads, so a move of the definition between the tree
read and the file reads cannot hide it (giantswarm/agent-manager#420).

The scan reads the files as they are and does not run Kustomize. So it fails closed on
what a kustomization changes. Every kustomization file under the objects path counts,
wherever it is: an overlay in a sibling directory refers to the file by a path such as
`../../base` (giantswarm/agent-manager#399). An `Organization` is cluster-scoped, so a
`namespace` a kustomization sets changes nothing of it. For the erase of `<name>`, an
`Organization` document counts as still in git when a kustomization could make it that
organization:

| The kustomization has | The documents that count |
| --- | --- |
| `namePrefix` or `nameSuffix` | a document whose own name is a part of `<name>`: a prefix or a suffix only adds text |
| a non-empty `transformers`, `patches`, `patchesJson6902`, `patchesStrategicMerge` or `replacements` | every document: these can set any name |
| a non-empty `vars` and a non-empty `configurations` | every document: a `varReference` in a configurations file can substitute `$(VAR)` in a name |
| a value of a form the scan does not know (a `nameSuffix` that is not a string, for one) | every document |
| content that does not parse | every document |

A document whose own name is `<name>` always counts, and so does one whose name the
scan cannot read: SOPS-encrypted, or with a variable (`${...}` of Flux, `$(...)` of a
Kustomize var). The scan reads a
kustomization's keys in any case (`Patches:` is `patches:`), as Kustomize does.

The scan reads only the files under the objects path. A kustomization there whose
`resources`, `components` or `bases` entry loads files from elsewhere refuses the
erase, whatever those files hold: a remote entry (it holds `://` or `//`, or it has
a remote form such as `github.com/owner/repo/path` or `git@host:owner/repo`), an
absolute path, a path that is not under the objects path once joined with the
kustomization's directory, or a
path that names no file or directory under the objects path, which Kustomize then
loads as a remote or fails on. An entry that stays under the objects path, such as
`../../base` from a sibling overlay, is read as above and refuses nothing by itself
(giantswarm/agent-manager#437).

The cost: in a repository that uses such an overlay, an erase can be refused although
Flux's build no longer holds the organization. The answer names each kustomization and
the field that made it count; a person then removes that setting, or the overlay, and
erases again. The objects paths that agent-manager writes use no such overlay
(giantswarm/agent-manager#423).

The cluster has a second guard, which follows Flux's own Kustomize build. The
admission policy `agent-platform-organization-delete-intent`
(giantswarm/agent-platform, `helm/agent-platform-connectivity/templates/organizations/admission.yaml`)
permits the delete of an organization that carries an `AgentPlatformOrphaned`
condition (one that agent-platform-operator found applied from git) only when that
condition is `True` with reason `DeleteMerged`. The operator sets
`AgentPlatformOrphaned=True` only when the
installation's Flux Kustomization is settled (its generation observed, `Ready` true,
not reconciling) and its `status.inventory` has no entry for the organization; with
the delete annotation the reason is `DeleteMerged`. That inventory is what Flux applied
from the Kustomization's last applied revision. So while a revision that Flux applied
still builds the organization, by whichever path, the condition is `False`
(`InInventory`) and the API server refuses the erase. The limit is the same as Flux's:
a definition written after Flux applied the delete counts only once Flux has applied
that later revision. While Flux applies no new revision (the Kustomization is
suspended), the condition follows the last applied one, and while the Kustomization is
not settled (reconciling, or not `Ready`) the operator keeps the condition it had. In
both cases an earlier `DeleteMerged` still permits the erase.

### Reads

To erase, agent-manager reads the delete pull request with pull request reads only:
whether it is merged (one read), and its files (one read for each 100 files). It does
not read its reviews, or the commit statuses and check runs of its head. Then it reads
the objects path on the base branch: one read of the branch's ref (its head commit),
then, at that commit, one read of the repository's tree and two contents reads for
each file under the objects path (about two for each organization). The erase is rare, so these reads are
taken on each erase and on each answer of pending erase. The GitHub App needs no
permission beyond contents and pull requests. When GitHub refuses a step that only reads with 403, the answer
names the step and the App's permissions: a new sign-in does not change them.
