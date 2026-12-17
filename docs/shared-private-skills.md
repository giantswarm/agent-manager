# Shared private skills

This interim mode shares an installation's configured repositories with editors
and users of consuming agents in **every Organization namespace**. It does not
isolate repositories between Organizations. It is off by default. Prepared files
and running Sessions are not recalled when a repository is removed.

The platform derives both minting and admission from `skillManager.sources`.
Enable it only with the companion admission rules, a verified manager release,
and the required live lab proof. The manager chart takes:

```yaml
skills:
  sharedCredential:
    secretName: agent-platform-shared-skills-token
    repositories:
      - https://github.com/example/shared-skills
```

All entries must be canonical HTTPS GitHub repository URLs in one account.
The App must be installed on them. Empty, malformed and more than 500 distinct
repositories are refused; they never fall back to an unrestricted token.
Tokens request an explicit repository list and `contents: read` through the
[GitHub installation-token API](https://docs.github.com/en/rest/apps/apps#create-an-installation-access-token-for-an-app).
There is no personal-token fallback or per-Organization Secret operation.

Create and update check the full effective source lists, including plugins,
retained pins and `extraAgentSpec`. An unlisted source must be readable
anonymously. A failed check refuses the request before agent, Git or credential
writes, in both apply and commit modes. The person's existing source read check
still applies. `valuesFrom` cannot hide sources from this check. Private sources
get the reserved reference through the chart's existing `extraAgentSpec` field;
unlisted public sources receive no reference and do not widen token scope.

The reserved Secret uses key `token` and the existing Basic-auth encoding.
`history.json` is private Secret data used only by the issuer. Admission permits
only key `token` for an approved artifact URL and denies other consumers,
tenant mutation and deletion. The gateway's existing Secret read is unchanged.

Renewal and repository additions publish a replacement while overlap tokens
remain valid until expiry. History retains each published token, its scope and
expiry. Removing access, including a mixed addition/removal, first records every
required retirement. Failed publication or revocation leaves that obligation
stored. The issuer retries it after restart and reports incomplete withdrawal
in `get_info.sharedSkills.error`, without tokens or GitHub response bodies.
A maximum of 64 unexpired entries bounds each history; issuance stops rather
than dropping retirement work. Expiry or successful retirement frees capacity.

The chart requires one replica and uses `Recreate`: old and new issuer pods do
not overlap during a supported rollout. Manager requests pause during upgrades
until the replacement pod is ready. `--skills-shared-revision` receives the
Helm release revision, which increases on upgrade and rollback. Persisted
revision and Kubernetes resourceVersion checks refuse stale or concurrent
writes. Do not reset Helm release history while its protected Secrets remain.
A direct binary deployment must supply the same positive revision contract.

The supported release backport, live private fetch through the egress gateway,
and the installation rollout have separate issues. These unit and admission
checks do not prove live preparation or Session scope.

## Migrating existing agents

Agents created or updated after shared mode is on get the reference
automatically. Agents saved before it still need it. An administrator runs
`hack/migrate-shared-skills` once per installation, first as a preview,
then with `--apply`, and repeats it until every agent is settled:

```sh
export AGENT_MANAGER_TOKEN=<your bearer token for agent-manager>
go run ./hack/migrate-shared-skills --url https://agent-manager.<installation>          # preview
go run ./hack/migrate-shared-skills --url https://agent-manager.<installation> --apply  # write
```

The script calls agent-manager's REST API as the person who runs it, over
HTTPS only: it refuses an `http://` URL and follows no redirect, so the bearer
token never travels in plain text. That API runs the same service methods as
the MCP tools. It adds no tool and stores no progress. It lists the agents
with `readOnly=true`, which sends no pending approval-grant sync again, so a
preview writes nothing. For each agent in each organization namespace that
`get_info.sharedSkills` lists (`--namespace` narrows the run), it calls
`update_agent` with no field to change and with the release `etag` it read.
That save adds the reserved reference to the listed git sources. Pins, sources
and settings stay as they are. Every save in shared mode also removes the
agent's own skills credential (`skillsGitAuthSecretRef`) and the own
`credentialRef` of a source outside the shared repositories. The script passes
`keepCredentials: true`, so agent-manager itself refuses, at the preview and
again at the write, a save that would replace a source's own `credentialRef`,
or remove `skillsGitAuthSecretRef` while a git source would not get the shared
reference in its place. The agent is then `refused`, the `detail` names the
credential, and nothing is written. Where every git source of the agent is in
the shared repositories, the shared reference replaces the agent's own
`skillsGitAuthSecretRef`. The script also passes `keepGrants: true`: a save
that would drop an approval grant of the agent (for example one on a
connector the caller is no connector admin of) is `refused` at the preview
and at the write, naming the grants, and the grants, the running sessions'
marks and the release stay. An agent that already holds every shared
reference is never refused for its grants: its save writes nothing. In mode
`commit` every grant of the agent goes with the save, whoever saves: such an
agent is refused, and an administrator saves it without the script, then
grants its tools again once Flux applied the merge. Should the caller's connector access change
between that check and the grants' settlement after a live write, the grants
are kept at the written generation rather than dropped. For a live release, a connector admin of those
connectors runs the script for such agents. A release that Flux applies from git, or may apply
(`managed: unconfirmed`), gets a pull request opened as the caller (mode
`commit`, with the caller's GitHub App grant). Every other release is written
live with the caller's Kubernetes access (mode `apply`). A release the caller
may not read is `failed`. Each write first checks that the namespace's credential is
published. `--apply` also refuses to start while `get_info.sharedSkills` reports
an error or no refresh.

The script writes an agent only where the save adds a reference that the
values it starts from lack: the live values in mode `apply`, the file in git
in mode `commit`. A save that would change other values alone is not made.
In mode `commit` the write passes `newPullRequest: true`, so it never adds
to a pull request of the agent opened after the preview; that write answers
`conflict` instead. Like every `update_agent` in mode `commit`, it keeps
what the release's file sets besides `spec.values` (other spec fields,
labels, annotations) and adds no spec field the file omits (no
`spec.serviceAccountName`, no `spec.chartRef` beside a `spec.chart`), and it
is refused with `conflict` when the file changes on the base between its
read and its commit. A `valuesFrom` in the file refuses the write, as one on
the live release does. When git holds the change by the time of the write
(a merge since the preview), the write commits nothing: it passes
`onlySharedReferences: true`, so a save that adds no shared reference to the
values it starts from writes nothing, live or in git, even where it would
reformat the file or normalize other values. No branch or pull request opens. The script then
lists the agent again and reports it from the release as it is now:
`pending-flux`, or `preparing` or `completed` where Flux applied the merge
meanwhile. The script needs an agent-manager release that takes
`newPullRequest`, `keepCredentials`, `keepGrants`, `onlySharedReferences` and `fileRevision`: an older one refuses the
fields (`refused`, `invalid_request`).

In mode commit the migration's pull request moves the curated `skills` and
`plugins` entries it copies into the `extraAgentSpec` override, pins and all:
the chart renders the same sources, and the pull request changes the curated
lines too. A person's repin of one of them merged while the pull request is in
review then conflicts in git, rather than being shadowed by the override's
older pin; close the pull request and run the script again.

The script prints a JSON report with one entry per agent:

| State | Meaning |
|---|---|
| `proposed` | A preview found the change; nothing was written. |
| `pending-review` | A pull request of the agent is open (`pullRequest`). The script never adds a commit to an open pull request, which may hold a person's change. Merge it, or close it, then run again. |
| `pending-flux` | Git holds the references; Flux has not applied all of them, with their pins, to the release yet. Where `get_agent_status` reports the release's Flux Kustomization not Ready, the `detail` gives its reason and attempted revision. The agent is `failed` only where the attempted commit holds the references and the reason is no wait (such as `DependencyNotReady`): the commit the preview read them at (`commit.baseRevision`), or, after unrelated commits moved the branch, the attempted commit itself, which the script reads with a preview at it (`fileRevision`). A failure of a commit without them, such as one before the merge, stays `pending-flux`. |
| `preparing` | The release holds the reference, and Flux or kagent has not settled its current generation yet. A release whose Ready is Unknown is still being applied, whatever the earlier Agent reports. |
| `completed` | The release holds the reference, its HelmRelease is Ready at its current generation, and kagent observed the Agent's current generation and reports it Ready, and the rendered Agent (status `agent.gitSources`) reads every shared source with the credential; a rendered Agent without it is `failed` (a chart version that does not pass `credentialRef` on). A Ready from an earlier generation does not count: the script reads the status a second time, so the Agent it judges was read after Flux was seen to apply the release. |
| `failed` | Flux failed to apply the release, preparation of the applied generation failed, a call failed, or the caller lacks access (`forbidden`). |
| `refused` | agent-manager refused the save before any write, for example for a private source outside the shared repositories, or the save would remove the agent's own credentials or drop its approval grants. The `detail` names the cause. |
| `conflict` | agent-manager answered `conflict`: usually the agent or its file changed since the run read it, or a pull request opened meanwhile, and a rerun picks it up. The script also reports `conflict` where the release's etag (`get_agent_status` `helmRelease.etag`, its UID and generation) is not the one the run read or wrote, as for a release replaced under the same name, or where the release (`helmRelease.generation`), or what Flux observed of it, is at a later generation than the one it judges: another save changed the release meanwhile, and a Ready of the earlier generation says nothing of it. Some conflicts last (a suspended release, a release file outside agent-manager's directory); the `detail` names the cause. |
| `not-needed`, `skipped` | No git source of the shared repositories, or no release that agent-manager writes. |

The script exits non-zero when an entry is `failed` or `conflict`. It also
exits non-zero, without reporting any agent, when shared mode is off: it never
claims a migration for an installation without the credential. A rerun computes
the report again from the agents, their open pull requests and their status. It
writes only agents still `proposed`, so completed work is never repeated. The
report drops credentials and query strings from every URL it prints.

The changed configuration lets kagent prepare the Agent again, with its own
retries. The script adds no forced retry. A `failed` entry stays failed until
kagent prepares it successfully or a person fixes its cause; a rerun with no
change does not reset it.
