# Model and organization credentials

This page describes credentials entered on credential-api, with
`credentials.apiURL` set. Without it the credential form takes the value, as
before: see [organization-credentials-form.md](organization-credentials-form.md).

Models and EgressPolicies name credential Secrets by reference. The
organization tools accept no credential values: a person enters a value on
[credential-api](https://github.com/giantswarm/credential-api)'s own page, and
agent-manager writes the objects that name it. Ordinary edits with existing
credentials open no operation and change no Secret; a new value for an
existing credential goes through `replace_organization_credential`.

## How a write waits for a credential

A model or egress write first dry-runs its objects as the caller, so admission
refuses a bad write before anyone is asked for a value. Then, for each
credential the objects name:

| Credential | `credentials[].state` | What the person does on credential-api's page |
|---|---|---|
| Exists | `present` | Nothing: the objects name it |
| Does not exist | `missing` | Enters a new one (verb `create`); its `generateName` is the named Secret and a dash, `tenant-credential-<kind>-<name>-` when the call names none, and credential-api appends five random characters, as the Kubernetes API server does |
| `replace_organization_credential`, or its model reports the key missing | `replace` or `missing` | Enters the whole value again (verb `update`) |

Where a credential may be sent is decided by Kubernetes RBAC on the objects
that name it, nothing else: an object may name any existing credential Secret
of its namespace, and the caller allowed to write that object is the approval.
A second object on an existing credential, or an object sending it to a new
origin, asks nothing of a person. Whether the Secret exists is a dry-run
create as the caller, which also refuses a caller who may not create it.

In commit mode, agent-manager checks the GitOps manifest paths against the
repository's rules before opening an operation. It checks them again before
committing the encrypted credential and the manifests in one pull request.

agent-manager opens the operation through
[`credential-api/client`](https://github.com/giantswarm/credential-api/tree/main/client),
naming the person, the namespace, the ModelConfig and EgressPolicy consumers it finds (kind
and name, shown on the page as text), and the keys to ask for, from the
objects as the API server admits them (defaults included). The call then
answers pending, writing nothing:

- A client that declared URL elicitation gets the operation's page as one
  ([MCP 2025-11-25](https://modelcontextprotocol.io/specification/2025-11-25/client/elicitation):
  `-32042` with an `elicitationId`;
  [2026-07-28](https://modelcontextprotocol.io/specification/2026-07-28/client/elicitation):
  `input_required`, whose URL mode params carry no `elicitationId`). No
  `notifications/elicitation/complete` is sent (a MAY in 2025-11-25, removed in
  2026-07-28). The client repeats the call after the person finishes. On
  2026-07-28 it echoes the sealed `requestState` and sends `inputResponses`.
  Clients without URL mode receive a tool error without the page URL.
- The page signs the person in and accepts only the person who started the
  call. The link grants no authority. A delegated caller cannot open an
  operation. The operation is bound to the person (issuer and subject), the
  OAuth client, the tool and its arguments, not to the MCP session, so a
  client that reconnects finds the same operation.
- The client repeats the call with the same arguments. Optional `requestId`
  distinguishes intentional repeats; an operation that was cancelled (its
  `Denied` condition) or whose save is uncertain (`Complete` `Unknown`) needs a
  new one. Once the person saved, the repeated call writes the objects, naming
  the credential credential-api wrote. An operation that reports another
  Secret than the one asked for (the `name` sent for `update`, a name
  generated from the `generateName` sent for `create`) is refused with
  `conflict`, writing nothing.

credential-api takes operations only in namespaces where agent-manager's
ServiceAccount is bound to `credential-api:manager`; elsewhere a write that
needs a person is refused, writing nothing.

A connector's credential cannot be entered yet
(giantswarm/giantswarm#39284). A connector may name an existing Secret.
Without `--credential-api-url` every write that needs a person is refused with
`unsupported`.

A consumer, in credential-api's terms, is an object that references a
credential Secret (a ModelConfig or an EgressPolicy).

## Apply and commit mode

In apply mode credential-api writes the Secret as the person; agent-manager
writes the objects after the repeated call.

In commit mode agent-manager sends the repository's age recipients from its
`.sops.yaml` and credential-api encrypts the value. The repeated call takes
the encrypted Secret from the operation's status and checks it without
decrypting (gitops-commit's `sopsenc.InspectSecret`): its name and namespace
must be the operation's Secret and namespace, its keys the keys asked for and
its recipients the ones sent; any other file is refused with `conflict`,
writing nothing. It then opens one pull request with the objects and the
encrypted Secret. The objects the person confirms are
the content path's files after the merge, each dry-run so admission and
defaults apply: git is what Flux applies. A live object that sends the
credential and that git does not apply is refused. The credential's state
`committed` means a pull request exists, not that Flux applied it. See
[repository requirements](organizations-commit-mode.md).

## Models

Native `AnthropicVertexAI` and `GeminiVertexAI` take nonsecret `projectID` and
`location`; their credential key defaults to `GOOGLE_APPLICATION_CREDENTIALS`,
and the page asks for a Google service account key file. credential-api
refuses a file that is not one (`client.GoogleServiceAccountKey`'s
`contentSchema`, credential-api 0.9 or later); whether Google accepts the key
is known when the model uses it. `location` is `global`, `us`, `eu` or a Google
region such as `europe-west1`; `projectID` is a Google project ID. Vertex AI calls go from the
agent to Google directly: the LLM gateway's metering, rate limits and spend
reporting do not apply to them. Model deletion keeps its Secret.

Model tools also accept the configured installation namespace, agent-manager's
default namespace (`--kagent-namespace`). There each tool asks a
SelfSubjectAccessReview as the person for its own verb on ModelConfigs in that
namespace, before it writes, dry-runs or opens a credential operation:
`set_organization_model` `create` for a new model and `update` for one that
exists (it lists the namespace's ModelConfigs as the person first, to tell
which), `replace_organization_credential` `update`, and
`delete_organization_object` `delete`. The namespace's RBAC decides, whatever
role grants the verb: a cluster-admin passes, and so does the platform team's
`agent-platform:admin` where the default namespace is the Platform public
namespace `public-agents`. A
refusal names the verb, the resource and the namespace. The writes and their
dry runs stay the person's, and credential-api (or, without it, the credential
form) checks the person's own Secret write. Its target declares `scope: platform`, without an organization.
`endpoint`, `insecureSkipTLSVerify` and `noCredential: true` (keyless
endpoints, excluding Vertex) apply to installation models only; an
organization model with one of them is refused. In the installation namespace
a model may reference any existing Secret, such as one GitOps or Helm manages,
and its value is replaced where it is managed. Installation commit mode
requires an explicit `tenants.commit.platformModelsPath`. Where credential-api refuses agent-manager in the installation
namespace (no `credential-api:manager` binding there; with organizations, until the installation moves its models to the Platform public namespace
`public-agents`), an installation model's key is refused with `unsupported`, writing nothing: a platform engineer adds
the key as an encrypted Secret in the installation's git, and the model names it with `credentialSecret`.

`set_organization_model` refuses a change of the provider of an existing model
that keeps the model's credential Secret, with `conflict` (`409`), in apply and
commit mode: the Secret holds the old provider's key, so either order of the
two changes sends one provider's key to the other for a time. Give a new
`credentialSecret` that does not exist yet, or create a new model.

## Create only

`set_organization_model`, `set_organization_connector` and
`set_organization_egress_policy` with `create: true` only create: an object of
that name that is live, or whose file is in git, is refused with
`already_exists` (`409`), at the call and when the create meets an object made
since. An object made while the person entered the credential is refused the
same way when the call is repeated; the credential stays, and another object
may name it.

## Replacing a credential

`replace_organization_credential` takes the organization (none for an
installation model), the Secret and the key, and opens an operation that
writes the Secret and no object. The person enters the whole value again:
a rotation is an update with every key. At least one ModelConfig or EgressPolicy of
the namespace must read that key, else it answers `not_found`; a Secret a
connector reads is refused. The Secret is written whole with every key its
objects read. In apply mode a Secret whose object Flux applies is refused:
replace it in commit mode.

## Write-only credentials

Neither the person nor agent-manager reads a credential Secret: `get`, `list`,
`watch` and `patch` all return its data, so the organization admin role grants
none of them on Secrets. Whether a Secret exists is the answer to a
server-side dry-run create as the caller: `AlreadyExists` means it exists, and
nothing is written. A ModelConfig whose `ResolvedRefs` condition is `False`
with reason `APIKeySecretKeyNotFound` for its current generation names a
missing credential.

## GitHub authorization

Commit mode needs a GitHub App user grant in addition to the person's
platform identity. Configure a confidential [RFC 8693 client](https://www.rfc-editor.org/rfc/rfc8693.html):

```yaml
github:
  enabled: true
  tokenExchange:
    tokenEndpoint: https://muster.example.com/oauth/token
    audience: <muster provider App>
    clientID: ""
    existingSecret: agent-manager-github-token-exchange
    caSecretName: ""
```

`audience` is the RFC 8693 target and muster's provider App (its
`aggregator.providerApps` key) whose grant it releases: a GitHub App
installed with contents and pull-request write on every repository a commit
targets. The Secret contains `client-secret`, and `client-id` when `clientID`
is empty; the chart mounts the whole Secret. With `clientSecret` instead of
`existingSecret` the chart renders `<fullname>-github-token-exchange`. An
optional CA Secret contains `ca.crt`. The endpoint and audience are
operator-controlled; requests cannot change them. This mode requires
`github.enabled`, OAuth and downstream authorization. With a local authorization
server, the supported upstream is Dex. In resource-server-only mode, exactly one
trusted issuer must have `openIDProvider: true`; its issuer identifies the subject
token to the broker. An active Google upstream is not supported.

The authorization server must independently validate the subject ID token and
confidential client, allow that client only the manager App's target audience,
and release only that person's prior consented grant. The manager rejects
actor-bearing identities, refresh-token responses and redirects, verifies the
returned user grant through GitHub's `/user`, and keeps it request-local. No
installation token substitutes for the person. No incoming bearer is sent to
GitHub. Missing consent answers the MCP tool with
`{"status": "grant_required", "apps": ["<audience>"]}` in `structuredContent`;
REST returns `auth_required`.

## Configuration

```yaml
credentials:
  apiURL: http://credential-api.agent-platform-credential-api.svc:8080
  audience: credential-api
```

`credentials.apiURL` (`--credential-api-url`) is credential-api's manager API.
agent-manager authenticates with a projected ServiceAccount token for
`credentials.audience` (`--credential-api-token-file`), read on every call; it
never forwards the person's token. Its ServiceAccount must be bound to
credential-api's `credential-api:manager` ClusterRole by a RoleBinding in each
namespace it writes credentials in, never cluster-wide. OAuth and downstream
authorization are required: the person who enters a credential is the caller.
