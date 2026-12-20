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

## Private source preflight and evidence

With the shared credential enabled, create and update (apply and commit mode,
`validate_agent` included) check every effective private source: configured
ones, and unlisted ones that cannot be read anonymously. Unchanged entries of a
merged update are checked again; a source the request removes is not, so
removal and `delete_agent` need no read of it. Each private source needs:

- write authority in the Organization: create on HelmReleases for a new agent,
  update on the agent's release otherwise;
- the person's read of the repository at its pin and path through
  skill-manager. Preflight accepts skill-manager's normal permission cache,
  so a revocation may take up to five minutes to take effect. The in-process
  pinner checks visibility on every write and supports public sources only;
- the runtime skills GitHub App's read of the commit and path, with the App's
  own token. Its refusal names the entry only, never GitHub's answer, and
  never falls back to the person's token.

Public sources need none of these, configured or not: visibility is checked
first, on every write without a cache (with the runtime App's token, so the
anonymous rate limit is not spent), and a public source never gets the
credential reference. Preflight checks each public commit and path without
credentials. A failed visibility or contents lookup due to a rate limit or
outage refuses the request as unavailable.
Commit-mode updates read the release's values from the prospective merge
when there is an open pull request, and from the base branch otherwise.
Failed preflight checks leave the agent, Git, evidence and Secret unchanged.
An unlisted private source that passes every check is **pending** because
the runtime credential covers configured repositories only. A write request
records the pending validation and returns `source_pending` (a conflict)
without changing the agent, Git or the Secret. Previews and `validate_agent`
record no evidence. A configured source is pending too while the runtime
credential is not yet published in the namespace, or its published token does
not yet cover the configured repositories or is close to expiry, but the issuer
serves it (it publishes within a minute): the check only reads the Secret and
its token history, in previews as in writes, and the request is refused with
`source_pending` to be repeated then. A namespace the issuer does not serve is refused as unsupported. A
private source is admitted only on the API server's
dry-run answer for the Agent that names it: where the caller's RBAC leaves the
Agent to Flux, a request with a private source is refused. Pending evidence
and the shared credential come last: in apply mode after the API server's dry
run of the HelmRelease, in commit mode after the pull request's plan, its dry
run and the file checks. Where the agent has an open pull request, the plan,
its dry run and the file checks run on the prospective merge of its head and
the base: the test merge commit GitHub computes for the pull request (a
whole-repository merge with Git's semantics, read with the pull request and
commit APIs). A file the base gained after the pull request branched is
checked, and a file the pull request deliberately deleted stays deleted, so
the request is refused. Where GitHub reports a conflict anywhere in the
repository, the request, preview or write, is refused as a conflict until the
pull request is brought up to date with the base or closed; where GitHub has
not computed the merge of the current commits yet, it is refused to be called
again. These checks write nothing, the pull request's branch included.
Commit mode refuses transformations that could introduce sources after
preflight, even when the file contains only public sources. This includes
a Kustomization with `spec.patches`, `spec.components` or
`spec.postBuild.substitute`, or a kustomization file of the
target or its `agent-manager` directory with patches, transformers,
replacements, components, generators or another namespace (keys read in
any case, as Kustomize does). Image-only overlays also require an
untransformed target when a private source is present. These files, and the chart source's file in
the `agent-manager` directory, which must select the configured chart as the
live one must, are read on the base or on the prospective merge where a pull
request is open. A chart source managed by the target Kustomization must be
present in that file after the proposed changes. The release written must name the configured chart through an
existing OCIRepository `chartRef` (in commit mode, the one in the exact file
committed; only a create may name one it creates): its URL and range, no
`ref.tag` or `ref.digest` (which Flux prefers to the range), the configured
OCI layer selection and the chart version rendered during preflight.
If Flux has yet to resolve the chart, private-source preflight requires
a matching registry resolution. The installed Agent name must also match the name used
during validation, including when Helm supplies the name. A
release with Helm `postRenderers` or with a `spec.targetNamespace` other than
its own is refused, whatever sources the proposal names, since they could
change or move the rendered workload after validation. `validate_agent` runs
the same read-only release and Git checks before it reports a proposal
pending. A refusal at any of these records and publishes nothing.

As the last step before the write of a request with a successful preflight
(and before a pending one is refused), agent-manager stores evidence in a ConfigMap
`source-evidence-<hash>` of a protected namespace
(`--source-evidence-namespace`, else `--approval-grants-namespace`; the chart
uses the grants namespace, `muster.toolApproval.grantsNamespace`, and creates
it and the ServiceAccount's ConfigMap Role there with the shared credential
whether or not tool approval is on), with its ServiceAccount. If it cannot be
stored, or a later proposal of the agent is already stored, the request is
refused and nothing is written, so no write succeeds without its evidence;
the write result's `sourceEvidence` says `recorded`. A request refused
earlier stores none. A write that fails after the evidence was stored leaves
an abandoned proposal, which grants nothing and expires. Key
`evidence.json` is a versioned `SourceEvidence` document bound by digest to its state, the
Organization (name, UID, namespace), the intended agent, the operation, write
mode, verified writer (the verified email, else the subject), validation and
expiry time, the proposed configuration (`config`, the SHA-256 of the
release's final values in canonical JSON; the values themselves are not
stored) and every source (mount name, canonical repository, path, commit,
OCI digest reference or S3 object version, a plugin's enabled skills,
credential reference, access). Key `admission.json` is the
`SourceAdmission` projection: only the repositories the agent may reference
the shared credential for. Pending and public sources are never in it. Both
contracts are fixed by `internal/sourceevidence/testdata/`. A newer proposal
of the same agent replaces the older one; proposals expire after an hour, and
a bounded cleanup removes expired and unreadable records: every ten minutes
it reads at most ten pages of 100 records and makes at most 100 deletions;
a pass that stops mid-list is followed by the next after 30 seconds, which
continues where it stopped (when the API server has expired that position,
with the replacement it offers). Dry runs store nothing.

The [v2 Organization admission contract](source-admission.md) uses a separate
opt-in ConfigMap. Keep both legacy keys private. The proposed view includes
pending sources and cannot grant runtime access.

Evidence never changes what the issuer mints: its scope is the configured
repository list alone. Activation of a proposal (binding the live UID,
generation and applied revision) is separate work, and self-service stays
disabled until then.

**Upgrading.** Existing `skills.sharedCredential` values keep rendering, with
or without `muster.toolApproval`: the chart adds the protected namespace (set
`muster.toolApproval.createGrantsNamespace: false` where it is provisioned
beforehand) and `--source-evidence-namespace`. A direct binary deployment
passes `--source-evidence-namespace` (or `--approval-grants-namespace`) with
`--skills-shared-secret-name`; the server refuses to start without one.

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
`commit` the migration's pull request leaves the agent's grants as they are
while it is in review: they hold for the live release's generation only, and
once Flux applies the merge the release's new generation makes them stale, as
any change of the release past agent-manager does. A person grants the tools
again (`set_agent_approval`) for the applied generation. Should the caller's
connector access change between that check and the grants' settlement after a
live write, the grants are kept at the written generation rather than dropped.
A live write records in the agent's grants record, before it writes, the
generation it starts from and a digest of the values it writes: where the
settlement after the write is interrupted, a rerun, which then writes nothing,
settles the grants of that generation, only where the release moved by that
one write, holds exactly those values, and the caller can keep each grant;
grants made stale by any other change, including another writer's change that
landed instead of an interrupted write, stay stale. For a live release, a connector admin of those
connectors runs the script for agents whose grants they would drop. A release that Flux applies from git, or may apply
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
`spec.serviceAccountName`, no `spec.chartRef`). A release that selects its
chart with `spec.chart` is refused with `conflict`: private sources are
validated against the configured OCIRepository chart source only. The write
is refused with `conflict` when the file changes on the base between its
read and its commit, and a preview when it changes while the preview reads it. A `valuesFrom` in the file refuses the write, as one on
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
| `pending-flux` | Git holds the references; Flux has not applied all of them, with their pins, to the release yet. Where `get_agent_status` reports the release's Flux Kustomization not Ready, the `detail` gives its reason and attempted revision. The agent is `failed` only where the attempted commit holds the references and the reason is a failure, such as `BuildFailed` or `HealthCheckFailed`, not a wait (`DependencyNotReady`, `Progressing`, `ProgressingWithRetry`, `ArtifactFailed`, `SourceNotReady`), or where the Kustomization is Ready with the references in its applied revision and the live release still lacks them: the commit the preview read them at (`commit.baseRevision`), or, after unrelated commits moved the branch, the attempted commit itself, which the script reads with a preview at it (`fileRevision`). A failure of a commit without them, such as one before the merge, stays `pending-flux`. |
| `preparing` | The release holds the reference, and Flux or kagent has not settled its current generation yet. A release whose Ready is Unknown is still being applied, whatever the earlier Agent reports. |
| `completed` | The release holds the reference, its HelmRelease is Ready at its current generation, and kagent observed the Agent's current generation and reports it Ready, and the rendered Agent (status `agent.gitSources`) reads every shared source with the credential; a rendered Agent without it is `failed` (a chart version that does not pass `credentialRef` on). A Ready from an earlier generation does not count: the script reads the status a second time, so the Agent it judges was read after Flux was seen to apply the release. |
| `failed` | Flux failed to apply the release, preparation of the applied generation failed, a call failed, or the caller lacks access (`forbidden`). |
| `refused` | agent-manager refused the save before any write, for example for a private source outside the shared repositories, a save that would remove the agent's own credentials or drop its approval grants, or a save that would change values besides the shared references (a check of the current configuration rewrites them): save the agent with `update_agent` first, then run the script again. The `detail` names the cause. |
| `conflict` | agent-manager answered `conflict`: usually the agent or its file changed since the run read it, or a pull request opened meanwhile, and a rerun picks it up. The script also reports `conflict` where the release's etag (`get_agent_status` `helmRelease.etag`, its UID and generation) is not the one the run read or wrote, as for a release replaced under the same name, or where the release (`helmRelease.generation`), or what Flux observed of it, is at a later generation than the one it judges: another save changed the release meanwhile, and a Ready of the earlier generation says nothing of it. Some conflicts last (a suspended release, a release file outside agent-manager's directory, a release whose chart is not the configured OCIRepository chart source); the `detail` names the cause. |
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
