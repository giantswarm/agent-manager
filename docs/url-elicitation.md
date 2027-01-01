# URL mode elicitation

agent-manager uses MCP URL mode elicitation for its own credential entry
pages when `credentials.apiURL` is set. It also relays URL interactions that
Muster requests for sign-in, consent and credential setup, preserving the
producer's message and URL. And it asks the person to connect a Git host to
skill-manager when skill-manager answers a source check with its connect
link ([Connecting a Git host to skill-manager](skill-manager.md#connecting-a-git-host-to-skill-manager)).

A client declaring the `elicitation.url` capability gets an `input_required`
result on MCP 2026-07-28 or JSON-RPC error `-32042` on 2025-11-25.
Other clients get a tool error with the message. agent-manager withholds
the page URL from ordinary tool results because they reach the model.

On 2026-07-28, `requestState` is bound to the validated identity and OAuth
client, the original tool and its arguments. An `accept` response means the
person agreed to open the page. For a credential entry page, agent-manager
checks the operation again and proceeds with the resource write once the
credential is ready. For a relayed page, it retries the original Muster call
with the producer's own state. A `decline` or `cancel` ends the
call, also when its state has expired. An `accept` with missing or expired
state starts a fresh call. Invalid state or a failure to seal new state
returns an error.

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
