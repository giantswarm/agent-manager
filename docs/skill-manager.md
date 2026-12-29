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
needs a credential the running agent clones it with: the installation's for that
instance ([below](#one-clone-secret-per-gitlab-instance)) or the agent's own
Secret, `gitAuthSecretName`. The installation's skills credential and the shared
one ([shared-private-skills.md](shared-private-skills.md)) are GitHub tokens: the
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

## One clone Secret per GitLab instance

An agent clones its skills when nobody is signed in, so it needs a token of its
own. The operator provides one per instance, for all agents in agent-manager's
managed namespaces (`kagent.namespace` and `kagent.additionalNamespaces`):

```yaml
skills:
  gitHosts:
    - url: https://gitlab.example.com
      cloneSecretName: gitlab-skills
      caSecretRef: # only for a private CA
        name: gitlab-ca
```

1. Create a **group access token** with the role Reporter and the scope
   `read_repository`, and nothing else, on a group that holds only skills. The
   token reads every project of its group and its subgroups, and every
   `internal` project of the instance; every agent that has the Secret clones
   with it. A project that is no skill does not belong in that group. agent-manager checks what a caller reads before it
   attaches the Secret; somebody who may write an agent's HelmRelease past
   agent-manager is not checked.
2. Write `base64("oauth2:<token>")` to the key `token` of a Secret named
   `cloneSecretName`, in every managed namespace. The chart does not render the
   Secret; it gives agent-manager's ServiceAccount `get` on it by name.

What agent-manager does with it:

- An agent gets the Secret for its git sources on that host, and for no other
  host, once skill-manager confirmed that the caller reads each of them. An
  update that changes neither skills nor plugins keeps what the agent has and
  attaches nothing new.
- An agent that names its own `gitAuthSecretName` for the host keeps that one.
- Agents in an Organization's namespace and on a workload cluster never get it:
  the Secret is not there. They name their own.

### When the token expires

GitLab ends every group access token on its expiry date. New and restarted
agents then cannot clone, and nothing in Kubernetes says why: the agent stays
without a ready revision. agent-manager asks the instance about the token
itself and says it:

| Where | What it says |
|---|---|
| `get_info`, `skillsGitHosts` | Per host and namespace: `state`, the token's `expiresAt`, and a `message` when it is not `ok` |
| `create_agent`, `update_agent` with skills or plugins, `validate_agent` | `clone_credential_unusable` (503) before anything is written |
| `get_agent_status` | `failed` with the reason, for an agent without a ready revision that clones with the Secret |

| `state` | Meaning |
|---|---|
| `ok` | GitLab accepts the token and it may read repositories |
| `rejected` | GitLab refuses the token: it expired or was revoked |
| `insufficient_scope` | The token lacks `read_repository` |
| `missing` | The namespace has no Secret of that name, or its key `token` does not hold `base64("<user>:<token>")` |
| `unknown` | It could not be checked: the instance did not answer (a network policy that does not let agent-manager reach it looks the same), or the credential is not a GitLab access token (a deploy token). Nothing is refused for it |

These name the host and the Secret, never a project. Only a caller whom
skill-manager confirmed as a reader of a project is told that the token does
not reach it. Everybody else gets skill-manager's refusal, the same one as for
a project that does not exist.

To renew, write the new token to the same Secret, before `expiresAt`. The
agents' egress gateway reads it on every clone, so a running agent needs
nothing.

After the token has ended, an agent keeps answering with the last revision that
started, also when an update was made in the meantime. A revision that failed to
start is not tried again by the renewal alone: any update of the agent, for
example of its description, starts it.
