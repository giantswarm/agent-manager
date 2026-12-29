# Errors

A REST error is an RFC 9457 problem (`application/problem+json`) with a stable `code`. An MCP tool error is a tool result whose text starts with `<code>: `. The codes that servers share are documented in [mcp-toolkit](https://github.com/giantswarm/mcp-toolkit/blob/main/docs/problems.md); agent-manager adds the ones below.

The member `error` (`{code, message, grant}`) is deprecated: it repeats `code`, `detail`, `apps` and `connectUrl` for clients of the older body.

## approval_unavailable

503. The write needs muster's word on what an entry of the agent's tool list selects, and muster cannot give it.

## clone_credential_unusable

503. The installation has a clone Secret for the GitLab instance the skills or plugins are on ([skill-manager.md](skill-manager.md#one-clone-secret-per-gitlab-instance)), and agents cannot clone with it: the Secret is missing, GitLab rejects its token because it expired or was revoked, or the token lacks `read_repository`. Nothing was written. An operator renews the token in the same Secret; `get_info` (`skillsGitHosts`) shows its state and expiry date.
