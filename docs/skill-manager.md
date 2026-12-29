# Pinning through skill-manager

With `--skill-manager-url` (chart `skillManager.url`) every pin goes through
[skill-manager](https://github.com/giantswarm/skill-manager)'s
`POST /v1/resolve`, skills and plugins in one call, as the caller (the bearer
agent-manager received): `create_agent`, `update_agent` (with
`refreshSkills`) and `validate_agent`. `migrate` has no caller and pins in
process with `--skills-github-token`. skill-manager checks that the caller can read each repository and
that each path exists, and reports each git plugin's format for the Harness
guard. An entry with neither `ref` nor `commit` below a skill-manager
source's path pins that source's ref. `list_skills` and `GET /skills` proxy
its `GET /v1/skills` (deprecated: use skill-manager's tools). Its refusals
map to `403` (repository not readable), `400` (invalid item, unknown
repository, ref, path or tag), `401` (bearer refused) and `502`
(skill-manager, a Git host or a registry failing).

Without it, discovery and pinning run in process (deprecated). In process,
an OCI tag is resolved against the registry the reference names, on public
addresses only and never by IP address. That client dials directly and
ignores `HTTP_PROXY` and `HTTPS_PROXY`: an installation that reaches
registries only through a proxy needs skill-manager.

## Repositories on GitLab

skill-manager reads repositories on github.com and on the GitLab instances its
`gitHosts` configures; agent-manager passes a skill's URL on as given, and
skill-manager refuses one on any other host. The agent gets a GitLab URL with
`.git`, as skill-manager answers it: GitLab serves clones only there. A private GitLab repository also
needs a credential the running agent clones it with: its own Secret,
`gitAuthSecretName`. The installation's skills credential and the shared one
([shared-private-skills.md](shared-private-skills.md)) are GitHub tokens: the
first never reaches another host, and an organization agent on an installation
with the second takes GitHub repositories only.

## Connecting a Git host to skill-manager

skill-manager reads a private repository with the person's own authorization
at its host. Without it, it answers `grant_required` naming its GitHub App or
the GitLab instance, and, when skill-manager keeps the grant itself, a `connectUrl` bound to the
person. agent-manager passes that requirement on for `list_skills`,
`create_agent`, `update_agent` and `update_agent_access`, also for entries with
a `commit`:

- An MCP caller declaring the `elicitation.url` capability gets a
  [URL mode elicitation](url-elicitation.md) of the `connectUrl` (input
  request key `skill_manager_connect`): `input_required` on 2026-07-28,
  `-32042` before. The link goes only in the elicitation's `url`, never in a
  tool result, a log or an error message. An `accept` on the retry runs the
  call again from its arguments as the person the requestState was sealed
  for, so skill-manager checks the sources again with that person's grant and
  asks again while there is none. `decline` or `cancel` ends the call before
  anything is checked or written. Nothing is written (agent, commit,
  credentials) until every source passed.
- Any other MCP caller, a server without a requestState key, or a
  `grant_required` without `connectUrl` (muster keeps the grant) gets the
  established tool error with structured content
  `{"status": "grant_required", "apps": [<app>], "message": ...}`, which muster
  answers with the App's sign-in.
- REST answers `403 grant_required` with `apps` and `connectUrl` (`connectUrl`
  only when skill-manager keeps the grant), for the person's browser; repeat the request as the same person
  once connected.

The connection is the person's: it authorizes skill-manager to read as them,
never another person's request, and it is not the agent's runtime credential
(`gitAuthSecretName`).
