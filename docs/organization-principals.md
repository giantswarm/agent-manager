# Organization principals

An organization's principal is the machine identity muster holds for an
organization: a Dex client that acts as itself with `client_credentials`,
never as a person (giantswarm/muster#1730). Work muster does for the
organization without a person, such as its software development lifecycle
on muster Workflows, acts as it. So that lifecycle reads the organization's
members with `list_organization_members` as the organization, not as
whoever started the workflow.

agent-manager serves a principal next to people. It serves only the
read-only tools in `oauth.principals.tools`, `list_organization_members` by
default, and only for the principal's own organization. Everything else is
refused before anything is read.

## The token

muster calls agent-manager as the principal through an MCPServer in the
organization's namespace whose `spec.auth.principalAudience` names
agent-manager's own Dex client (`agent-manager` by default). For each call,
muster gets a token from Dex with `client_credentials`, the principal's client
secret and `scope=openid audience:server:client_id:agent-manager`. It sends
the token as `Authorization: Bearer`. Dex issues it only when agent-manager's
client lists the principal's client in `trustedPeers`. The ID token then has:

| Claim | Value |
| --- | --- |
| `iss` | the Dex issuer |
| `aud` | `[agent-manager, <principal client>]` |
| `azp` | the principal client, e.g. `org-a-principal` |
| `sub` | Dex's encoding of the client itself: base64url, unpadded, of protobuf `{user_id: <client>}` with no `conn_id` |
| `exp`, `iat` | as Dex sets them |

There is no `email` claim, no `act` claim and no organization claim.

## What agent-manager checks

A bearer is the principal verifier's to decide when its `iss` is the
configured Dex issuer and either of these holds:

- its `azp` is a configured principal client;
- its `sub` is a Dex client's own subject, with no connector.

The verifier decides such a token alone. It never falls through to the
person's OAuth path, so a principal token is never accepted as a person's.
Every other bearer, such as a person's forwarded ID token or one of this
server's access tokens, takes the person's path unchanged.

The verifier checks, in order:

1. **Signature, `iss`, `exp`, `nbf`.** mcp-oauth's trusted-issuer validator
   checks them, the same validator people's tokens of a trusted issuer go
   through. The keys come from the same source too (see *Where the keys come
   from*). An unknown `kid` refetches them. `exp` and `nbf` allow 30 s of
   clock skew. Failure answers 401 `invalid_token`.
2. **`aud` holds agent-manager's own client** (`oauth.principals.audience`).
   Failure answers 401 `invalid_token`, for example on muster's own inbound
   principal token, whose `aud` is the principal's client alone.
3. **`azp` is a configured principal client.** Failure answers 403
   `insufficient_scope`.
4. **`sub` is that client's own subject, and there is no `act` claim.** This
   refuses a person who signed in through the principal's client. Failure
   answers 403 `insufficient_scope`.

The organization comes from the configuration, which maps each client to it.

Two failures to fetch the keys get answers of their own:

- **503:** Dex did not answer (a 5xx or 429, a refused connection, a timeout).
  A retry may get past it.
- **500:** the configuration does not let agent-manager fetch the keys: an
  address the policy refuses, a certificate the CA does not sign, or a JWKS
  URL that answers 404. A retry does not help until the configuration
  changes.

## Where the keys come from

The principals' keys are fetched the way people's tokens of the same Dex are
validated, so both paths reach Dex with one address policy and one CA:

- **A trusted issuer entry for the Dex:** when `OAUTH_TRUSTED_ISSUERS` has one
  (the chart renders one for the Dex people sign in with), its `jwksURI`,
  `allowPrivateIPJWKSHosts` and CA apply.
- **Otherwise:** the options of mcp-oauth's forwarded-ID-token JWKS client
  apply. That is Dex's `<issuer>/keys`; the issuer's host and
  `OAUTH_ALLOW_PRIVATE_IP_JWKS_HOSTS` may resolve to an RFC 1918 or RFC 4193
  address, never to loopback; the CA is `OAUTH_DEX_CA_FILE`'s.

The REST API serves people, so it refuses a principal with 403.

The person's path refuses, with 403, any caller whose subject is a Dex
client's own identity, whether or not principals are configured. A client
acting as itself is no person. This covers a principal's Dex token that a
trusted issuer would accept (agent-manager's client lists it in
`trustedPeers`), and a token agent-manager's own authorization server issued
for it by token exchange. A principal is served only through its own Dex
token, which the principal verifier decides.

On the MCP endpoint, each call of a principal passes a gate before any
other work. The call is refused, as a tool error starting with
`forbidden:`, when:

- the tool is not in `oauth.principals.tools`;
- its `organization` argument is not the principal's own organization.

`tools/list` is not narrowed. A principal sees every tool with its exact
annotations, and a call outside its list says why it is refused. Each
call is logged as `organization principal call` with outcome `served` or
`refused`, the principal (`client:<client ID>`), its organization and the
tool.

At startup, agent-manager refuses a tool in `oauth.principals.tools` that it
does not serve, that is not read-only (`readOnlyHint: true`) or that takes no
required `organization`.

## What the principal reads as

A principal is no person, so its token goes to no Kubernetes API server.
agent-manager runs each Kubernetes call of a principal's request as its
ServiceAccount, impersonating the Kubernetes user `client:<client ID>` (the
subject muster names the principal by). The RBAC of the organization's
namespace decides what the principal reads there, and the API server's audit
log names it.

The chart lets the ServiceAccount impersonate exactly the configured
principals' users and nobody else. A principal reaches no workload cluster.

A principal reads its organization's members once the organization grants it
the right, as it would grant a person. An admin of the organization makes the
user `client:<client ID>` a member:

```text
add_organization_member organization=org-a role=user user=client:org-a-principal
```

From agent-platform chart 4.179.0 on, every member role may list the
RoleBindings of the organization's namespace, which is what the members are
read from.

## Configuration

Chart values, under `oauth`:

```yaml
oauth:
  enabled: true
  principals:
    clients:
      - clientId: org-a-principal
        organization: org-a
    audience: agent-manager      # agent-manager's own Dex client
    issuer: ""                   # empty: authorizationServer.upstream.issuer (Dex)
    tools: [list_organization_members]
```

The flags, each with its environment variable:

| Flag | Environment variable | Default | Meaning |
| --- | --- | --- | --- |
| `--principal-clients` | `AGENT_MANAGER_PRINCIPAL_CLIENTS` | empty: none | `<client ID>=<organization>` pairs, comma-separated |
| `--principal-audience` | `AGENT_MANAGER_PRINCIPAL_AUDIENCE` | `agent-manager` | agent-manager's own Dex client |
| `--principal-issuer` | `AGENT_MANAGER_PRINCIPAL_ISSUER` | `OAUTH_DEX_ISSUER_URL` | the Dex issuer |
| `--principal-tools` | `AGENT_MANAGER_PRINCIPAL_TOOLS` | `list_organization_members` | the tools a principal is served |

Principals need `--enable-oauth`. The keys are fetched as *Where the keys
come from* says.

Outside agent-manager, an installation needs:

- **Dex:** a client for agent-manager, `agent-manager` by default, whose
  `trustedPeers` lists every principal client.
- **muster:** the organization principals (`organizationPrincipals`) and, in
  each organization's namespace, an MCPServer for agent-manager with
  `spec.auth.principalAudience: agent-manager`.
- **The organization:** the member binding above.
