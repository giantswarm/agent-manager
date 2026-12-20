# Organization source admission v2

This is a platform contract for [agent-platform#1700](https://github.com/giantswarm/agent-platform/issues/1700).
Pin the merged agent-manager commit and use the exact core/v1 ConfigMaps
[parameter-proposed.json](../internal/sourceevidence/testdata/parameter-proposed.json)
and [parameter-active.json](../internal/sourceevidence/testdata/parameter-active.json).
Only the proposed slot has a producer here. The active example is synthetic.

## Installation and lookup

Leave `--source-admission-namespace` empty (the default) until #1700 installs
protection. The flag requires shared skills and a dedicated protected namespace
such as `source-parameters`, separate from evidence, grants and tenants.
There is no chart enablement or new RBAC here. Keep final self-service off
until activation, revocation, lifecycle and live runtime proof are complete.

The only writer is the manager Deployment's
`system:serviceaccount:<release namespace>:<agent-manager.serviceAccountName>`
(the chart helper, normally the release fullname). Give this identity
get/create/update/delete on ConfigMaps there. Protect the namespace and
writer identity from tenant writes and impersonation. For each intended
Agent compute the first 40 lowercase hex digits of SHA-256 over UTF-8
`<agent namespace>/<agent name>`. Bind the policy with paramKind `v1`
`ConfigMap`, paramRef.namespace set to that protected namespace,
paramRef.name `source-admission-<hash>`, parameterNotFoundAction `Deny`,
failurePolicy `Fail` and action `Deny`. Platform automation must generate and
scope bindings and enforce coverage even when no binding exists. CEL need
not compute the hash. Grant only get by exact resourceNames to that
Organization's authorized readers. Never grant list/watch, wildcard access,
or access to the grants or evidence namespace. Revoke old bindings before
Organization or namespace reuse. Verify the current Organization name,
UID and namespace against trusted platform identity on every use.

The private `source-evidence-<hash>` still contains `evidence.json` and the
legacy shared-only `admission.json`. Its optional digest-bound `target` adds
the HelmRelease namespace/name and indexes into the canonical source list
in effective order. Old documents remain readable and cannot be promoted.
Neither legacy key is a v2 parameter or proof of readiness.

## Matching

Read `params.data` directly. All values are strings. Require `version`
equal to `evidence.agent-manager.giantswarm.io/v2`, `organization`,
`organizationUID`, `namespace` and `agent` matching the intended identity.
Each slot P (`proposed` or `active`) is independent. Require P.id (opaque
proposal digest), P.mode (`apply` or `commit`), P.validatedAt, P.releaseNamespace
and P.release for the exact helm.toolkit.fluxcd.io/v2 HelmRelease. The
validated chart renders the api.kagent.dev/v1alpha3 Agent named by
values.agent.name or the resolved release default. Require the exact
owner release and rendered namespace/name, trusted renderer and chart,
and the same sources on the Agent's spec.template and corresponding
AgentTemplate spec. Never trust owner labels alone or infer permission
for a standalone template. Reject unaccounted source transformations.

Use the effective lists in spec.values.extraAgentSpec (including empty
overrides), otherwise the corresponding curated values after conversion
to artifact sources. Compare both lengths P.skills and P.plugins, then
every zero-based P.skill.i and P.plugin.i in order, preserving duplicates.
Counts and indices use decimal without padding. A CEL lookup for the first
mount is `params.data['proposed.skill.0.name']`. Compare all of the following.

- Match name (skill mount), source path and exactly one artifact. For a
  plugin compare skills count and each selected skill.j in order.
- Git uses repository and full commit. Normalize validated HTTPS GitHub
  URLs by trimming whitespace, lowercasing and removing a trailing slash
  then .git. Match credentialRef and credentialKey to the exact same-namespace
  Secret name and key (required, optional absent or false). No reference
  means none allowed. Access is public, shared or pending. A pending
  configured repository can still name the shared Secret.
- OCI uses oci including digest and access oci. Bucket uses endpoint,
  region, bucket, key and versionId from bucket.s3 and access bucket.
- Absent optional strings represent empty values. Compare other strings
  literally. Reject extra entries, alternate credentials and unknown shapes.
  Access describes validation and never grants runtime authority.

## Transitions

A successful non-dry-run preflight records private evidence first. When
enabled, publication replaces only proposed.* using resourceVersion and
rechecks the private version on retry. Failure stops the agent or Git write.
The two objects are not transactional. A failed write can leave a proposal,
and a publisher failure can leave the prior view. Always recheck the exact
current private digest before activation. Pending sources still return
source_pending. No proposal mints a token or changes the configured
`agent-platform-shared-skills-token` scope.

Require proposed.state validated, operation create or update and RFC3339
UTC validatedAt <= trusted time < expiresAt (one hour). Missing, stale or
unknown claims fail closed. Cleanup is asynchronous and cannot prove
freshness. The bounded evidence sweep clears proposed.* before deleting
expired evidence, deleting a parameter only when no active fields remain.
If publication is disabled, cleanup strips expired private data and retains
an empty, labeled ConfigMap so the next enabled sweep in the same parameter
namespace can finish cleanup. The local envtest CEL probe uses a fixed trusted evaluation instant. #1700
must supply trustworthy freshness enforcement or deny proposal use.
Admission CEL has no wall clock. Never accept caller-supplied time.

[Manager #695](https://github.com/giantswarm/agent-manager/issues/695)
must observe apply acceptance. A create has no accepted UID. Bind the
proposal once to the API-server-assigned releaseUID and releaseGeneration
and rendered agentUID and agentGeneration only after checking the exact
live resources, configuration, owner and current Organization. Recheck
updates and invalidate on replacement or drift. A new UID needs fresh
acceptance. [Manager #696](https://github.com/giantswarm/agent-manager/issues/696)
must additionally prove Flux applied the exact commit-mode contentRepository,
contentPath (repository-relative file) and appliedRevision (immutable
commit), including the matching release and render. A PR or branch tip
does not suffice.

Those producers must use a resourceVersion-checked update preserving any
newer proposal. Bind all accepted fields under active.* to the same id
and source snapshot. Only active.state active **and** active.publication
published with matching credentialRef, credentialUID and credentialVersion
(Secret resourceVersion), live identities, generations and applicable Git
proof can be ready. #695 owns issuance, publication and withdrawal.
Absent, pending, partial, mismatched or unknown states deny runtime use.
Never combine fields across slots. No activation or Secret value is
written by this proposal path.
