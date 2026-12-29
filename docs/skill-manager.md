# Pinning through skill-manager

With `--skill-manager-url` (chart `skillManager.url`) every pin goes through
[skill-manager](https://github.com/giantswarm/skill-manager)'s
`POST /v1/resolve`, skills and plugins in one call, as the caller (the bearer
agent-manager received): `create_agent`, `update_agent` (with
`refreshSkills`), `validate_agent` and `migrate` (skill-manager's service
token, `--skill-manager-token` / `SKILL_MANAGER_TOKEN`, as it has no
caller). skill-manager checks that the caller can read each repository and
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
`gitAuthSecretName`. The installation's skills credential is a GitHub token and
never reaches another host.

skill-manager reads such a repository with the person's own authorization at
the GitLab instance. A person who has not given it connects in one of
skill-manager's own tools (`x_skill-manager_resolve_skills` with the skill to
pin), which asks with a sign-in link; agent-manager then pins it.
