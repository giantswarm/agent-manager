# URL elicitation through Muster

The manager relays URL interactions requested by Muster, including sign-in,
consent and credential setup. It preserves the producer's message and URL;
a URL elicitation alone does not identify an authentication challenge.

A client declaring URL elicitation gets an `input_required` result on MCP
2026-07-28, or JSON-RPC error `-32042` on 2025-11-25. Other clients get a tool
error with the message and without the URL, since a tool result reaches the
model. With `credentials.apiURL` set this holds for agent-manager's own
credential pages too, and a credential write that needs a value fails
without a request-state key.

A modern continuation is sealed for the validated issuer, subject, OAuth
client, original tool and arguments. Accept retries the same Muster call
with Muster's own state. It means consent to open the URL, not completion of
the browser interaction. Decline and cancel run nothing. Invalid state or a
sealing failure fails the call; it never falls back to an unsealed continuation.

agent-manager seals requestState with a key mcp-oauth derives from its
encryption key, mounted as `OAUTH_ENCRYPTION_KEY_FILE`. With `oauth.enabled`,
the chart generates it with helm-mcp-lib (`helm-mcp-lib.oauth.encryptionKeySecret`):
32 random bytes in the Secret `<fullname>-oauth-encryption-key`, entry
`encryption-key`, reused on every upgrade and kept on uninstall. The pods carry
its checksum, so every replica restarts on a new key together. To use a key of
your own, set `oauth.encryptionKey.secretKeyRef` to an existing Secret and its
key (32 random bytes, base64 or hex); do that too where manifests are rendered
offline (`helm template`), because an offline render carries no generated key.
Each server has its own key. Changing it invalidates every requestState it
sealed.

The deprecated `oauth.requestStateSecret` still mounts
`OAUTH_REQUEST_STATE_KEY_FILE` (and `OAUTH_REQUEST_STATE_PREVIOUS_KEY_FILE`
with `previousKey`); mcp-oauth logs a deprecation warning for it, and the
chart refuses it together with `oauth.encryptionKey`. toolchain-manager
configures its key with `requestStateSecret` under `auth`.

The protocol contracts are [MCP multi round-trip requests](https://modelcontextprotocol.io/specification/2026-07-28/basic/patterns/mrtr)
and [URL elicitation](https://modelcontextprotocol.io/specification/2026-07-28/client/elicitation).

This relay does not replace endpoint authentication or per-operation
authorization. The existing private identity-forwarding paths need the
[per-backend access-token migration](https://github.com/giantswarm/giantswarm/issues/39102)
for standard MCP OAuth resource-server enforcement.
