# Upgrade notes

What an operator has to do or decide when upgrading, newest first. The
release notes on GitHub list every change; this file covers the actions.

A section is headed with the version that ships it (`## 4.1.0 — <title>`).
A pull request that adds notes heads them `## Next — <title>`; the release
renames each `Next` to its version.

## Next — the agent chart from a private registry

Nothing to do unless `agentChart.ociUrl` names a registry with a private CA or
credentials. There, set `agentChart.registryConfig.caSecretName` (a Secret with
the key `ca.crt`) and `agentChart.registryConfig.secretName` (a
`kubernetes.io/dockerconfigjson` Secret), both in agent-manager's namespace.
`get_info` then reports `chart.schemaSource: registry`; until it does,
`chart.error` says why, and agents are validated against the embedded chart,
which may be older than the one Flux installs.

## Next — the agent chart source follows its configured URL

On start, agent-manager also moves the `spec.url` of the `OCIRepository` it
created in a managed namespace to `agentChart.ociUrl`, within the chart's major.
It keeps the source's `secretRef` and `certSecretRef` and adds none: before you
move `agentChart.ociUrl` to a registry that needs them, set them on the source,
or Flux cannot pull the chart. A source that another tool or person owns, or
whose URL one of them set, stays; the log names it, both URLs and the reason
(`chart source not moved to the configured chart`).

## Next — a 401 is only the caller's own token

REST errors are RFC 9457 problems (`application/problem+json`): read the
top-level `code`, `detail`, `apps` and `connectUrl`. The member `error` still
repeats them and is deprecated. A client that switches on the status or the
code, also at the start of an MCP tool error, has to follow these changes:

| Case | Was | Is |
|---|---|---|
| the caller's token is missing or refused | 401 `unauthenticated` | 401 `invalid_token` |
| a provider App grant is missing (REST) | 401 `auth_required` | 403 `grant_required` |
| a sign-in to another server is missing | 401 `auth_required` | 403 `auth_required` |
| the call must come from the person, with a verified identity and an OAuth client | 401 `unauthenticated` | 403 `forbidden` |
| a workload cluster refuses the caller's token | 401 `unauthenticated` | 502 `backend_error` |

klaus-gateway must read `invalid_token` first (giantswarm/klaus-gateway#748).

## Next — kagent 2.0 sessions

**Breaking.** Take it only with the agent-platform chart that runs kagent 2.0,
not through a version range.

- **The session tools call `kagent.api.v1`.** A kagent 1.x controller, which
  serves only `kagent.api.v1alpha1`, answers every session tool
  `unimplemented`.
- **A session's `agent` is `{"ref": {"namespace", "name"}, "uid"}`** in every
  session tool and REST answer, the kagent 2.0 Session as the controller
  answers it, and its `providers` is gone. Clients that read `agent.namespace`
  and `agent.name` read `agent.ref.namespace` and `agent.ref.name`.
- **A session's muster binding lists no providers.** The agent's EgressPolicies
  select them. It needs a muster that takes such a binding
  (giantswarm/muster#2174 on 5.x, giantswarm/muster#2175 on 6.x); an earlier
  one refuses every `start_session`. Who may write an EgressPolicy with a
  `credentialProvider` decides where a person's credential goes: hold it by
  admission, as the agent-platform chart does.
- **`start_session` does not ask for a missing provider App grant.** The
  sandbox's request to such an origin is answered 403 (`actor egress policy
  denied`) until the person signs in through muster (`core_auth_login` with the
  App). The answer does not say so; the gateway's and muster's logs do.
- **Agents render from the Generic chart 4.x**, the line that renders the Agent
  of kagent 2; the next section has its range and values.
- **Run `agent-manager migrate` after kagent 2.0 is serving**, with `--dry-run`
  first: it moves the values of 2.x and 3.x releases to 4.x and refuses to
  start while the cluster serves the Agent of kagent 1. For a release applied
  from Git it reports the diff to commit.

## Next — agent chart 4.x names one tool list

**Breaking.** Needs an agent chart 4.x with `tools` as its only tool list and
`toolApproval`, and an agent-platform that defines the preset `default`.

- **agent-manager writes `tools` and `toolApproval`**, never `toolset` or
  `default`, on every release of a 4.x chart. The tool arguments and
  answers name the setting `toolApproval` too. `default` as an argument and
  `defaultApproval` in answers are deprecated and still work, as `toolset` does;
  `toolApproval` and `default` together are refused.
- **Saving tools of an agent on a chart below 4.x is a `conflict` (409)**, with
  `migrate` as the way out.
- **The default chart range is `>=4.0.0-0 <5.0.0-0`** with a tag filter for
  releases and release candidates (`agentChart.semver`,
  `agentChart.semverFilter`). An installation that sets its own range sets the
  filter with it.
- **`migrate` to 4.x renames both** and drops `context`. An agent without a tool
  list had implicit full access; it gets `tools: ["preset:default"]`, named in
  the report under `changes.set`. Set `preset:full` on an agent that needs
  everything.
- **Approval grants do not outlive the rename.** A grant holds for the
  release's generation it was given for, and the new values are a new one. The
  agent's next new session drops the old grants (once muster took the change), sessions already running keep
  them until then: a connector admin sets the `Allow` again with
  `set_agent_approval`.
- **A release with `spec.upgrade.preserveValues` is not moved.** Helm would
  merge the removed keys back in: write every value it needs into
  `spec.values`, remove the field and run `migrate` again.
- **A GitOps-owned release gets the diff in the report.** Apply it together with
  the move of its chart source to 4.x: charts 2.x do not know `tools`.
- **A release can fail once on the way.** The values and the chart source are two
  objects: a release Flux reconciles between the two renders the old chart with
  the new values, keeps its running revision and upgrades when the 4.x chart
  arrives.
- **Going back to 3.x needs the old values too.** Chart 3.x refuses
  `toolApproval`: keep each HelmRelease's `spec.values` and `spec.valuesFrom`, with the ConfigMaps and
  Secrets it names, from before the run and
  restore them with the chart source, once kagent is back on 1.x (agent-platform's
  UPGRADE.md has the order): kagent 2 refuses the Agent chart 3.x renders. Keep the preset `default` in muster until
  no agent names it and the sessions started with it have ended; muster refuses
  every tool call of an agent whose preset does not exist.

## Next — migrate pins skills in process

`migrate` no longer calls skill-manager: `--skill-manager-url`,
`--skill-manager-token` and their variables `AGENT_MANAGER_SKILL_MANAGER_URL`
and `SKILL_MANAGER_TOKEN` are removed. Only the 0.x to 1.x hop pins skills,
and it now pins them in process with `--skills-github-token`. A run that
passes either flag fails with an unknown flag; the variables are ignored.

## Next — one OAuth encryption key

`oauth.encryptionKey.secretKeyRef` names agent-manager's own 32-byte key,
mounted as mcp-oauth's `OAUTH_ENCRYPTION_KEY_FILE`; mcp-oauth derives the
requestState sealing key of URL mode elicitation from it.
`oauth.requestStateSecret` is deprecated: mcp-oauth logs a deprecation
warning for it on every start. Move to `oauth.encryptionKey` and unset
`oauth.requestStateSecret` in the same change, since the chart refuses both;
a retry carrying a requestState sealed with the old key fails, and its
caller calls the tool again.

## Next — credentials entered on credential-api

**Breaking.** Take this major only with the agent-platform chart that wires
credential-api and a developer portal that opens credential-api's page, not
through a version range.

- **Declare MCP URL mode elicitation to enter credentials.** On MCP
  2026-07-28, handle the page in `inputRequests` and repeat the tool call
  with `requestState` and `inputResponses`. On 2025-11-25, handle the
  `-32042` error and repeat the call after saving. Clients that omit
  `elicitation.url` receive a tool error without the page. Clients migrating
  from the 4.x form must replace their `credentialOperation` and `formUrl`
  flow. credential-api authenticates the person on its page.
  Earlier agent-manager releases could return `credentials[].elicitation` in
  ordinary tool results for clients without URL mode. That field has been
  removed from the advertised output schema. Update clients that read it to
  handle the MCP interaction above.
- **A Vertex AI model's project changes like any setting.** agent-manager no
  longer checks a key against a project, so a project change keeps the
  model's credential and a new Vertex AI model may name any existing one;
  the provider checks the key when the model calls it.
- **`credentials.apiURL` replaces `credentials.uiURL`.** Set it to
  credential-api's manager API and bind agent-manager's ServiceAccount to
  `credential-api:manager` with a RoleBinding in each namespace it writes
  credentials in. `credentials.uiURL` and `credentials.operationsNamespace`
  are accepted and ignored. Without `apiURL`, a write that needs a person to
  enter a credential is refused with `unsupported`, and without `tenants.enabled` the
  installation model tools are not served.
- **The credential operation routes are removed.** `GET`, `POST` and `DELETE
  /api/v1/credential-operations/{operation}` and `GET
  /api/v1/organizations/{organization}/credentials/{secret}` answer `404`.
  Upgrade the developer portal to a version that opens credential-api's page
  first.
- **Unfinished operations are dropped.** Operations opened before the upgrade
  are not carried over: the person repeats the call and enters the credential
  on credential-api's page. Delete the old operations namespace once no
  release uses it.
- **RBAC alone decides where a credential is sent.** An object may name any
  existing credential Secret of its namespace; the caller who may write the
  object is the approval. There is no `credential-destinations` list, no
  `destinationsMissing` state and no step that adds destinations: a second
  object on an existing credential, or one sending it to a new origin, asks
  nothing of a person. A new model or egress credential without
  `credentialSecret` is always a new Secret.
- **A rotation re-enters the value.** `replace_organization_credential` asks
  the person for every key of the Secret again; there is no update without a
  value.
- **Commit mode checks the encrypted file.** The repeated call takes the
  encrypted Secret from credential-api's operation status, refuses it with
  `conflict` unless its name, namespace, keys and recipients are the
  operation's, and commits no `destinations.yaml`. Remove a `destinations.yaml`
  an earlier 5.0.0 release candidate committed to a content path.
- **credential-api's value-entry contract.** Take this release with the
  credential-api release of its client `client/v0.6.0`, which carries the
  encrypted file in the operation status and no destinations, names a new
  Secret with Kubernetes `generateName` and reports an operation's outcome as
  Kubernetes conditions (`Approved`, `Denied`, `Complete`).

## 4.1.0 — tool approval per agent

- **Initial messages can pause.** `start_session` with `message` requests
  kagent's HITL extension. Clients must present any request for input and
  resume the same A2A task after the person's answer. Starting a session or
  accepting a URL interaction does not authorize the pending operation.
- **Tool approval is off by default.** `muster.toolApproval.enabled` defaults
  to `false`. The agent-platform chart turns it on from 4.188.0, where muster
  binds its `muster-approval-binder` Role to agent-manager's ServiceAccount.
  Turning it on without that binding makes muster refuse every session start
  (`approval_unavailable`). While it is off, an agent that carries tool
  settings or a `default` does not start sessions.
- **Agents deployed by your own GitOps.** With tool approval on, a session
  binds an agent's settings only from the release agent-manager created for it
  or one listed in `muster.toolApproval.platformReleases`. If your agents'
  HelmReleases live in a Flux namespace of your own, list it in
  `muster.toolApproval.releaseNamespaces`; otherwise their sessions are
  refused with `approval_unavailable`. The ServiceAccount gets `get` and
  `list` on HelmReleases there.
- **The muster MCPServer carries `spec.approval`.** The chart renders
  `muster.mcpServer.approval` with every tool `Allow`, the same effect as
  before. Set `muster.mcpServer.approval: null` to render none; `{}` does not
  clear it.
- **Agent chart 3.0.** Before an installation's agents move to the agent chart
  3.x, run `agent-manager migrate` with `--agent-chart-semver '>=3.0.0 <4.0.0'`.
  It rewrites `muster.requireApproval: true` to `default: Ask`. Move a chart
  source to 3.x only once its organization is marked ready. See
  [Migrating an installation](README.md#migrating-an-installation-agent-manager-migrate).

## 4.0.0 — Organization kind and chart values on mcp-oauth's layout

**Breaking.** The organization tools work on the KaaS `Organization`
(`security.giantswarm.io/v1alpha1`) and take the organization's name instead
of a namespace. Take this major only with the agent-platform chart that ships
giantswarm/agent-platform#1489, not through a version range.

- **Credential UI template.** `credentials.uiURL` takes `{operation}`,
  `{organization}` and `{namespace}`. A template with `{parent}` is refused.
- **Pending credential operations.** Operations prepared before the upgrade get
  new IDs. Finish or cancel them before upgrading.
- **Renamed values.** The chart takes mcp-oauth's layout
  (`oauth.resourceServer`, `oauth.authorizationServer`). The old names keep
  working, deprecated, and the install notes name each one that is set. Move
  to the new names before the release that removes the old ones.

  | Old | New |
  |---|---|
  | `oauth.baseURL` | `oauth.authorizationServer.issuer` |
  | `oauth.provider` | `oauth.authorizationServer.upstream.type` |
  | `oauth.dex.issuerURL` | `oauth.authorizationServer.upstream.issuer` |
  | `oauth.dex.clientID` | `oauth.authorizationServer.upstream.client.id` |
  | `oauth.dex.clientSecret` | `oauth.authorizationServer.upstream.client.secretKeyRef` |
  | `oauth.dex.caSecret` | `oauth.authorizationServer.upstream.certificateAuthority.secretKeyRef` |
  | `oauth.google.clientID` | `oauth.authorizationServer.upstream.client.id` |
  | `oauth.google.clientSecret` | `oauth.authorizationServer.upstream.client.secretKeyRef` |
  | `oauth.existingSecret` | `oauth.authorizationServer.upstream.client.secretKeyRef` |
  | `oauth.trustedAudiences` | the `audiences` of an `oauth.resourceServer.trustedIssuers` entry |
  | `oauth.sso.allowPrivateIPJWKSHosts` | the `allowPrivateIPJWKSHosts` of an `oauth.resourceServer.trustedIssuers` entry |
  | `oauth.allowPublicClientRegistration` | nothing: MCP clients register with client ID metadata documents |
  | `oauth.dex.allowPrivateURLs` | nothing: it has no effect |
  | `oauth.sso.allowPrivateIPs` | nothing: it has no effect |

- **Flags and variables.** Outside the chart, the server reads mcp-oauth's
  `OAUTH_*` variables. `--oauth-base-url`, `--oauth-provider`, `--dex-*`,
  `--google-*`, `--oauth-trusted-audiences`,
  `--sso-allow-private-ip-jwks-hosts`, `--allow-public-client-registration` and
  their variables still work, deprecated, and log the replacement; an `OAUTH_*`
  variable wins over them. `OAUTH_PROVIDER=github` is refused at startup.
- **URL prompts (optional).** To relay muster's URL elicitations to the
  caller, set `oauth.requestStateSecret` to a Secret with a 32-byte key.
  Without it a URL interaction is answered as a tool error naming its URL.

## 3.5.0 — private JWKS hosts

`oauth.sso.allowPrivateIPs` has no effect: the issuer host of the configured
Dex may resolve to a private address without it. A JWKS on another private
host must be listed in `oauth.sso.allowPrivateIPJWKSHosts`. A private token
exchange endpoint given as an IP literal is refused.

## 3.4.0 — no GitHub App pin

`github.authorizationServer` is gone. `github.enabled` needs
`github.tokenExchange`, or the chart fails to render.

## 3.2.0 — obsolete private-URL settings

`oauth.dex.allowPrivateURLs` has no effect and logs a warning. Remove it: the
Dex client reaches private addresses and follows `HTTP_PROXY`, `HTTPS_PROXY`
and `NO_PROXY` without it.

## 3.0.0 — GitHub token exchange values

**Breaking values.** Move top-level `githubTokenExchange` to
`github.tokenExchange`: `endpoint` becomes `tokenEndpoint`, `secretName`
becomes `existingSecret`, `grantApp` is dropped and `audience` names the
muster provider App. `github.tokenExchange` needs `github.enabled: true`.
