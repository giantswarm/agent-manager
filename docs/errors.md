# Errors

A REST error is an RFC 9457 problem (`application/problem+json`) with a stable `code`. An MCP tool error is a tool result whose text starts with `<code>: `. The codes that servers share are documented in [mcp-toolkit](https://github.com/giantswarm/mcp-toolkit/blob/main/docs/problems.md); agent-manager adds the ones below.

The member `error` (`{code, message, grant}`) is deprecated: it repeats `code`, `detail`, `apps` and `connectUrl` for clients of the older body.

## already_exists

409. A create whose object exists by then, live or as its file in git: `set_organization_model`, `set_organization_connector` or `set_organization_egress_policy` with `create`, also when the call is repeated after the person entered its credential.

## approval_unavailable

503. The write needs muster's word on what an entry of the agent's tool list selects, and muster cannot give it.
