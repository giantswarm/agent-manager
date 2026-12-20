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

Existing-agent migration, the supported release backport, live private fetch
through the egress gateway, and the installation rollout have separate issues.
These unit and admission checks do not prove live preparation or Session scope.
