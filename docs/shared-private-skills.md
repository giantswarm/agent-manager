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

Existing-agent migration, the supported release backport, live private fetch
through the egress gateway, and the installation rollout have separate issues.
These unit and admission checks do not prove live preparation or Session scope.
