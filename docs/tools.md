# The tools

Generated from the registered tools (`make tools-doc`); through muster every tool is `x_agent-manager_<name>`.

| Tool | Kind |
|---|---|
| `add_organization_member` | write |
| `create_agent` | write |
| `create_organization` | write |
| `delete_agent` | write, destructive |
| `delete_organization` | write, destructive |
| `delete_organization_object` | write, destructive |
| `delete_session` | write, destructive |
| `get_agent` | read-only |
| `get_agent_status` | read-only |
| `get_info` | read-only |
| `get_organization` | read-only |
| `get_session` | read-only |
| `get_session_turn` | read-only |
| `list_agents` | read-only |
| `list_approval_grants` | read-only |
| `list_egress_policies` | read-only |
| `list_model_configs` | read-only |
| `list_organization_connectors` | read-only |
| `list_organization_members` | read-only |
| `list_organizations` | read-only |
| `list_sessions` | read-only |
| `list_skills` | read-only |
| `move_agent` | write, destructive |
| `remove_organization_member` | write, destructive |
| `rename_session` | write |
| `replace_organization_credential` | write, destructive |
| `send_session_message` | write |
| `set_agent_approval` | write, destructive |
| `set_organization_connector` | write, destructive |
| `set_organization_egress_policy` | write, destructive |
| `set_organization_model` | write, destructive |
| `start_session` | write |
| `toolchain_users` | read-only |
| `update_agent` | write, destructive |
| `update_agent_access` | write, destructive |
| `update_organization` | write, destructive |
| `validate_agent` | read-only |

## `add_organization_member`

```text
Add a group or a person to an organization with a role, as you.

Writes the RoleBinding organization-<role>s, dry run first; a member already holding the role is left as is. The admin role is refused: the admins are the Organization's spec.admins, changed with update_organization. Needs agent-platform:admin in the organization, or agent-platform:organizations-admin.
```

```json
{
  "properties": {
    "dryRun": {
      "description": "Check every write with the API server as you and write nothing (default false)",
      "type": "boolean"
    },
    "group": {
      "description": "Identity provider group, as the API server sees it; offer a group first: membership then changes in the identity provider",
      "type": "string"
    },
    "mode": {
      "description": "apply (default): write live as you; refused with gitops_owned for what git applies. commit: dry-run as you, then open a pull request as you",
      "enum": [
        "apply",
        "commit"
      ],
      "type": "string"
    },
    "organization": {
      "description": "The organization's name (list_organizations); agent-manager finds its namespace",
      "type": "string"
    },
    "public": {
      "description": "Refused when true: members are of the organization namespace; the public one binds the admins and every person.",
      "type": "boolean"
    },
    "role": {
      "description": "editor creates agents; user uses them. Not admin: the admins are the Organization's spec.admins (update_organization)",
      "enum": [
        "editor",
        "user"
      ],
      "type": "string"
    },
    "user": {
      "description": "A person, as the API server sees them; when no group fits",
      "type": "string"
    }
  },
  "required": [
    "organization",
    "role"
  ],
  "type": "object"
}
```

## `create_agent`

```text
Create an agent: a HelmRelease of the Generic agent chart. It needs a tool list; confirm its name with the person.

name is the one the person chose, never derived from displayName. modelConfig must exist (list_model_configs); omitted, the namespace default is written and reported. Skills and plugins are pinned at write time (list_skills); values pass the chart schema and the API server's dry-run of the rendered objects; a failure writes nothing. Presets: preset:read-only, preset:none, preset:infrastructure, preset:agent-platform, preset:default, preset:full. Poll get_agent_status until ready.
```

```json
{
  "properties": {
    "annotations": {
      "additionalProperties": {
        "type": "string"
      },
      "description": "Extra annotations on the Agent object (string values).",
      "properties": {},
      "type": "object"
    },
    "branch": {
      "description": "mode commit with repository: the base branch the pull request goes to.",
      "type": "string"
    },
    "cluster": {
      "description": "With organization: the workload cluster the agent runs on; its HelmRelease stays on the installation. namespace is on the cluster.",
      "type": "string"
    },
    "connectors": {
      "description": "Organization connectors the agent binds: RemoteMCPServer names in the agent's organization namespace (list_organization_connectors).",
      "items": {
        "type": "string"
      },
      "type": "array"
    },
    "default": {
      "description": "Deprecated, use toolApproval",
      "enum": [
        "Ask",
        "Block",
        ""
      ],
      "type": "string"
    },
    "defaultToolchains": {
      "description": "Toolchains, name[@version] (default latest), a start_session naming none mounts; none: github.",
      "items": {
        "type": "string"
      },
      "type": "array"
    },
    "defaultWorkspace": {
      "description": "Workspace <namespace>/<name> of the agent's namespace that a start_session naming none starts in, authorized as its starter.",
      "type": "string"
    },
    "description": {
      "description": "What the agent is for",
      "type": "string"
    },
    "displayName": {
      "description": "Friendly Unicode name (max 63 chars), shown by the portal",
      "type": "string"
    },
    "dryRun": {
      "description": "Return what the write would do, the manifests and with mode commit the pull request's files, and write nothing (default false).",
      "type": "boolean"
    },
    "egress": {
      "description": "Extra origins the agent may reach: http(s)://<host>[:<port>] or tls://<host>:<port>, at most 64; a wildcard replaces the leftmost label.",
      "items": {
        "type": "string"
      },
      "type": "array"
    },
    "egressPolicyRefs": {
      "description": "EgressPolicies the agent may also reach: names in its namespace (list_egress_policies), at most 16; curated ones only on a coding Harness.",
      "items": {
        "type": "string"
      },
      "type": "array"
    },
    "gitAuthHost": {
      "description": "Host the gitAuthSecretName token is for, e.g. gitlab.example.com or git.example.com:9443; needed when the git sources are on several hosts",
      "type": "string"
    },
    "gitAuthSecretName": {
      "description": "Secret (key token) for one host's private git skills and plugins; omit for the installation's (github.com, get_info skillsGitHosts)",
      "type": "string"
    },
    "harness": {
      "description": "Harness that runs the agent; omit for the platform Harness. A coding Harness (claude, codex, …) fixes egress, refuses extra bindings.",
      "type": "string"
    },
    "iconUrl": {
      "description": "Avatar URL (chart agent.iconUrl, rendered as the ui.giantswarm.io/icon-url annotation); omit unless the installation serves avatars",
      "type": "string"
    },
    "labels": {
      "additionalProperties": {
        "type": "string"
      },
      "description": "Extra labels on the Agent object (string values).",
      "properties": {},
      "type": "object"
    },
    "mode": {
      "description": "apply (default): write live as you; a release applied from git is refused with gitops_owned. commit: open a pull request as you.",
      "enum": [
        "apply",
        "commit"
      ],
      "type": "string"
    },
    "modelConfig": {
      "description": "Name of an existing kagent ModelConfig in the namespace (list_model_configs); omit for the namespace default",
      "type": "string"
    },
    "name": {
      "description": "DNS-1123 technical name (max 63 chars): the HelmRelease and Agent name",
      "type": "string"
    },
    "namespace": {
      "description": "Installation platform namespace (default: get_info's namespaces.default); with cluster, on that cluster. Never an organization's: use organization.",
      "type": "string"
    },
    "organization": {
      "description": "The organization's name (list_organizations): its agents, in the namespace agent-manager finds. With cluster: on that workload cluster of it.",
      "type": "string"
    },
    "path": {
      "description": "mode commit with repository: the directory a Flux Kustomization builds from; files go into its agent-manager/ subdirectory.",
      "type": "string"
    },
    "plugins": {
      "description": "Plugins the agent loads: {git: {url, ref | commit} or oci: <reference>, path, skills} entries, pinned at write time.",
      "items": {
        "properties": {
          "git": {
            "properties": {
              "commit": {
                "description": "Full commit id (40 or 64 hex characters) to pin",
                "type": "string"
              },
              "ref": {
                "description": "Branch or tag to resolve to its head commit at write time; omit for the default branch",
                "type": "string"
              },
              "url": {
                "description": "Repository URL (http or https)",
                "type": "string"
              }
            },
            "required": [
              "url"
            ],
            "type": "object"
          },
          "oci": {
            "description": "OCI reference: <registry>/<repository>:<tag> (resolved to its digest) or <registry>/<repository>@sha256:<digest>",
            "type": "string"
          },
          "path": {
            "description": "Directory of the plugin within the artifact, relative without '..'; empty for the root",
            "type": "string"
          },
          "skills": {
            "description": "Skills to enable from an Agent Plugins format package, unique, never a name skills or another plugin uses; omit for a Claude Code format plugin",
            "items": {
              "type": "string"
            },
            "type": "array"
          }
        },
        "type": "object"
      },
      "type": "array"
    },
    "public": {
      "description": "With organization: its public namespace, shared with every person, in place of its own (default false). Not with namespace or cluster.",
      "type": "boolean"
    },
    "repository": {
      "description": "mode commit: owner/name, only where agent-manager finds no target; in an organization only its content or public path. Needs branch.",
      "type": "string"
    },
    "skills": {
      "description": "Skills to mount: {name, path, git: {url, ref | commit}} or {name, oci} entries, pinned at write time.",
      "items": {
        "properties": {
          "git": {
            "properties": {
              "commit": {
                "description": "Full commit id (40 or 64 hex characters) to pin; list_skills reports it",
                "type": "string"
              },
              "ref": {
                "description": "Branch or tag to resolve to its head commit at write time; omit for the default branch",
                "type": "string"
              },
              "url": {
                "description": "Repository URL (http or https)",
                "type": "string"
              }
            },
            "required": [
              "url"
            ],
            "type": "object"
          },
          "name": {
            "description": "Name the skill mounts under; defaults to the last path segment, else the repository or image name",
            "type": "string"
          },
          "oci": {
            "description": "OCI reference: <registry>/<repository>:<tag> (resolved to its digest) or <registry>/<repository>@sha256:<digest>",
            "type": "string"
          },
          "path": {
            "description": "Skill directory (holds SKILL.md), relative without '..'; empty for the repository root (git skills only)",
            "type": "string"
          }
        },
        "type": "object"
      },
      "type": "array"
    },
    "systemMessage": {
      "description": "System prompt; omit for the chart's default prompt. At most 20000 characters; put long reference material in a skill.",
      "type": "string"
    },
    "tags": {
      "description": "Tags as the agent chart takes them (get_info capabilities.tags); lowercased and deduplicated.",
      "items": {
        "type": "string"
      },
      "type": "array"
    },
    "toolApproval": {
      "description": "Setting of every listed tool without its own; \"\": none",
      "enum": [
        "Ask",
        "Block",
        ""
      ],
      "type": "string"
    },
    "tools": {
      "description": "Tool list: at most 128 selectors, each once, or {selector: Allow|Ask|Block}. Unlisted tools are invisible; strictest setting wins",
      "items": {
        "oneOf": [
          {
            "description": "A selector without a setting: the connectors' settings apply",
            "type": "string"
          },
          {
            "additionalProperties": {
              "enum": [
                "Allow",
                "Ask",
                "Block"
              ],
              "type": "string"
            },
            "description": "{selector: setting}",
            "maxProperties": 1,
            "minProperties": 1,
            "type": "object"
          }
        ]
      },
      "maxItems": 128,
      "type": "array"
    },
    "toolset": {
      "description": "Deprecated, use tools. Selectors without settings; preset:none: no tools",
      "items": {
        "type": "string"
      },
      "maxItems": 128,
      "type": "array"
    }
  },
  "required": [
    "name"
  ],
  "type": "object"
}
```

## `create_organization`

```text
Create an organization as you: an Organization with the Agent Platform enabled and its admins.

Dry-runs as you first. The admins go in spec.admins: agent-platform-operator creates the organization namespace and binds them to agent-platform:admin there; list_organizations shows the namespace once it reports it. An Organization of that name that exists is refused. mode commit opens one pull request instead. Prefer a group as admin. Needs agent-platform:organizations-admin, bound cluster-wide.
```

```json
{
  "properties": {
    "adminGroups": {
      "description": "Admins: identity provider groups, as the API server sees them (preferred)",
      "items": {
        "type": "string"
      },
      "type": "array"
    },
    "adminUsers": {
      "description": "Admins: users, as the API server sees them",
      "items": {
        "type": "string"
      },
      "type": "array"
    },
    "displayName": {
      "description": "Name people see",
      "type": "string"
    },
    "dryRun": {
      "description": "Check every write with the API server as you and write nothing (default false)",
      "type": "boolean"
    },
    "harnesses": {
      "description": "Curated Harnesses the organization gets",
      "items": {
        "type": "string"
      },
      "type": "array"
    },
    "mode": {
      "description": "apply (default): write live as you; refused with gitops_owned for what git applies. commit: dry-run as you, then open a pull request as you",
      "enum": [
        "apply",
        "commit"
      ],
      "type": "string"
    },
    "name": {
      "description": "The organization's name: the name of its Organization (at most 56 characters, no dot)",
      "type": "string"
    },
    "public": {
      "description": "No effect: agent-platform-operator creates both namespaces of the organization.",
      "type": "boolean"
    },
    "workerReplicas": {
      "description": "Warm workers of its WorkerPool; omitted means 1, 0 runs none. They run only while the organization has a model and an agent or a session",
      "type": "number"
    }
  },
  "required": [
    "name"
  ],
  "type": "object"
}
```

## `delete_agent`

```text
Delete an agent: its HelmRelease, which removes the Agent and its muster RemoteMCPServer.

The chart's shared OCIRepository goes too when nothing else in the namespace uses it; the answer says why it was kept. A bare Agent or a suspended release is refused unless force is true; a GitOps-owned one needs mode commit; a platform one (managed: platform) is refused.
```

```json
{
  "properties": {
    "branch": {
      "description": "mode commit with repository: the base branch the pull request goes to.",
      "type": "string"
    },
    "cluster": {
      "description": "With organization: the workload cluster the agent runs on; its HelmRelease stays on the installation. namespace is on the cluster.",
      "type": "string"
    },
    "dryRun": {
      "description": "Return what the write would do, the manifests and with mode commit the pull request's files, and write nothing (default false).",
      "type": "boolean"
    },
    "etag": {
      "description": "The etag get_agent reported: refused with conflict when the agent changed since (omit to delete regardless)",
      "type": "string"
    },
    "force": {
      "description": "Also delete bare Agent objects and suspended releases (default false). A GitOps-owned release is never deleted live: use mode commit",
      "type": "boolean"
    },
    "mode": {
      "description": "apply (default): write live as you; a release applied from git is refused with gitops_owned. commit: open a pull request as you.",
      "enum": [
        "apply",
        "commit"
      ],
      "type": "string"
    },
    "name": {
      "description": "Agent name",
      "type": "string"
    },
    "namespace": {
      "description": "Installation platform namespace (default: get_info's namespaces.default); with cluster, on that cluster. Never an organization's: use organization.",
      "type": "string"
    },
    "organization": {
      "description": "The organization's name (list_organizations): its agents, in the namespace agent-manager finds. With cluster: on that workload cluster of it.",
      "type": "string"
    },
    "path": {
      "description": "mode commit with repository: the directory a Flux Kustomization builds from; files go into its agent-manager/ subdirectory.",
      "type": "string"
    },
    "public": {
      "description": "With organization: its public namespace, shared with every person, in place of its own (default false). Not with namespace or cluster.",
      "type": "boolean"
    },
    "repository": {
      "description": "mode commit: owner/name, only where no Flux Kustomization lists the agent; in an organization only its content or public path. Needs branch.",
      "type": "string"
    }
  },
  "required": [
    "name"
  ],
  "type": "object"
}
```

## `delete_organization`

```text
Delete an organization as you, which erases it: its namespace, agents, sessions, snapshots and credentials.

Without confirm it answers what is erased (erases.organizationNamespace: organization-operator's namespace, deleted too): show it to the person, who types the name; call again with that confirm. Sets the delete intent (kustomize.toolkit.fluxcd.io/prune: enabled), then deletes; the operator erases it. mode commit: without confirm it opens a pull request removing it from git; once merged (Pending erase), confirm erases it. Session tombstones stay. Needs agent-platform:organizations-admin.
```

```json
{
  "properties": {
    "confirm": {
      "description": "The organization's name, as the person typed it",
      "type": "string"
    },
    "dryRun": {
      "description": "Check every write with the API server as you and write nothing (default false)",
      "type": "boolean"
    },
    "etag": {
      "description": "The etag get_organization or list_organizations answered: refused with conflict when it changed since (omit to delete regardless)",
      "type": "string"
    },
    "mode": {
      "description": "apply (default): write live as you; refused with gitops_owned for what git applies. commit: dry-run as you, then open a pull request as you",
      "enum": [
        "apply",
        "commit"
      ],
      "type": "string"
    },
    "name": {
      "description": "The organization's name: the name of its Organization (at most 56 characters, no dot)",
      "type": "string"
    },
    "public": {
      "description": "No effect: the whole organization is deleted, its organization namespace and its public namespace both.",
      "type": "boolean"
    }
  },
  "required": [
    "name"
  ],
  "type": "object"
}
```

## `delete_organization_object`

```text
Delete an organization object or installation model as you.

Dry run first. Its credential Secret stays. Deleting the default model leaves its namespace without one until another is marked. Copies the platform curates are refused. Needs agent-platform:admin in an organization; installation models need delete on ModelConfigs in their namespace.
```

```json
{
  "properties": {
    "dryRun": {
      "description": "Check every write with the API server as you and write nothing (default false)",
      "type": "boolean"
    },
    "etag": {
      "description": "The etag its list answered: refused with conflict when it changed since (omit to delete regardless)",
      "type": "string"
    },
    "kind": {
      "enum": [
        "model",
        "connector",
        "egressPolicy"
      ],
      "type": "string"
    },
    "mode": {
      "description": "apply (default): write live as you; refused with gitops_owned for what git applies. commit: dry-run as you, then open a pull request as you",
      "enum": [
        "apply",
        "commit"
      ],
      "type": "string"
    },
    "name": {
      "description": "Object name",
      "type": "string"
    },
    "organization": {
      "description": "The organization's name (list_organizations); agent-manager finds its namespace; omit for the installation's models",
      "type": "string"
    },
    "public": {
      "description": "With organization: its public namespace, where it shares agents with every person, in place of its own (default false).",
      "type": "boolean"
    }
  },
  "required": [
    "kind",
    "name"
  ],
  "type": "object"
}
```

## `delete_session`

```text
Delete one of your conversations and its state for good; it cannot be read back.

Another person's session is refused as not_found. While another operation on it runs, it is refused with conflict: retry shortly. A session bound in muster is unbound; warning says when that failed.
```

```json
{
  "properties": {
    "sessionId": {
      "description": "Session id (a UUID, from start_session or list_sessions)",
      "type": "string"
    }
  },
  "required": [
    "sessionId"
  ],
  "type": "object"
}
```

## `get_agent`

```text
Get one agent: its HelmRelease values, Harness, pinned skills and plugins, toolset and Agent status.

default: true is the installation's default agent, to preselect when starting a session. connectors are the organization's RemoteMCPServers the agent's values bind (extraTools). If you may not read the agent's HelmRelease, you get the Agent alone with releaseWithheld explaining the denial; managed is unknown unless its platform label establishes ownership.
```

```json
{
  "properties": {
    "cluster": {
      "description": "With organization: the workload cluster the agent runs on; its HelmRelease stays on the installation. namespace is on the cluster.",
      "type": "string"
    },
    "name": {
      "description": "Agent name",
      "type": "string"
    },
    "namespace": {
      "description": "Installation platform namespace (default: get_info's namespaces.default); with cluster, on that cluster. Never an organization's: use organization.",
      "type": "string"
    },
    "organization": {
      "description": "The organization's name (list_organizations): its agents, in the namespace agent-manager finds. With cluster: on that workload cluster of it.",
      "type": "string"
    },
    "public": {
      "description": "With organization: its public namespace, shared with every person, in place of its own (default false). Not with namespace or cluster.",
      "type": "boolean"
    }
  },
  "required": [
    "name"
  ],
  "type": "object"
}
```

## `get_agent_status`

```text
One readiness verdict for an agent: ready, progressing, failed or unknown, with a one-line summary.

From the Agent's conditions and warnings, the HelmRelease's conditions and history, and recent Warning events. Poll it after a create or update until ready. No Deployment or pod is involved: agents run as Substrate actors. If you may not read the agent's HelmRelease, the verdict comes from the Agent alone and releaseWithheld says why.
```

```json
{
  "properties": {
    "cluster": {
      "description": "With organization: the workload cluster the agent runs on; its HelmRelease stays on the installation. namespace is on the cluster.",
      "type": "string"
    },
    "name": {
      "description": "Agent name",
      "type": "string"
    },
    "namespace": {
      "description": "Installation platform namespace (default: get_info's namespaces.default); with cluster, on that cluster. Never an organization's: use organization.",
      "type": "string"
    },
    "organization": {
      "description": "The organization's name (list_organizations): its agents, in the namespace agent-manager finds. With cluster: on that workload cluster of it.",
      "type": "string"
    },
    "public": {
      "description": "With organization: its public namespace, shared with every person, in place of its own (default false). Not with namespace or cluster.",
      "type": "boolean"
    }
  },
  "required": [
    "name"
  ],
  "type": "object"
}
```

## `get_info`

```text
Where you can create agents and what this installation offers: managed namespaces, chart, Harness, capabilities.

Call it first: capabilities says whether this installation offers mode commit, the session tools and workload clusters; defaultAgent (namespace/name) is the agent to preselect when starting a session; a portal agent id is <installation>/<namespace>/<name>. Also the service version, the served API versions, the muster URL and Flux settings composed into every agent, and how writes are authenticated.
```

```json
{
  "properties": {},
  "required": [],
  "type": "object"
}
```

## `get_organization`

```text
Read one organization and what deleting it would erase.

erases lists, as you can read them in the organization namespace, its agents, HelmReleases, models, connectors, egress policies, credential Secrets (names only), member bindings and snapshot prefix; what you may not read is named in unreadable. sessions counts, per agent and across every person, the running and stopped sessions the erase deletes; when they cannot be listed it is null and sessionsUnavailable says why.
```

```json
{
  "properties": {
    "name": {
      "description": "The organization's name: the name of its Organization (at most 56 characters, no dot)",
      "type": "string"
    },
    "public": {
      "description": "No effect: the organization is read with both namespaces, namespace and publicNamespace.",
      "type": "boolean"
    }
  },
  "required": [
    "name"
  ],
  "type": "object"
}
```

## `get_session`

```text
Read a conversation's turns, oldest first. To poll, use lastTurns: 1 until the last turn's state is final.

Final states: COMPLETED, FAILED, CANCELED, REJECTED, INPUT_REQUIRED, AUTH_REQUIRED (send_session_message). Oldest turns drop to fit maxBytes (default 100000; omittedTurns counts them); summary and transcript answer at most 200 turns. One turn or tool call whole: get_session_turn. detail full with a large maxBytes answers all turns, far beyond a context window: write it to a file (muster call <tool> --output json, after muster auth login). It holds all the agent saw: customer data.
```

```json
{
  "properties": {
    "detail": {
      "description": "summary (default): per turn messages, state, a stub per tool call; transcript: every message and artifact, tool results as stubs; full: raw A2A tasks",
      "enum": [
        "summary",
        "transcript",
        "full"
      ],
      "type": "string"
    },
    "lastTurns": {
      "description": "Only the last n turns",
      "type": "number"
    },
    "maxBytes": {
      "description": "Max answer size in bytes, 4096-33554432, default 100000",
      "type": "number"
    },
    "sessionId": {
      "description": "Session id (from start_session or list_sessions)",
      "type": "string"
    }
  },
  "required": [
    "sessionId"
  ],
  "type": "object"
}
```

## `get_session_turn`

```text
Read one turn of a conversation, or with toolCall one tool call's arguments and full response.

detail: transcript (default) clips tool arguments and gives tool results as stubs (read one with toolCall); full gives the raw A2A objects. If the answer is cut to fit maxBytes, call again with fromMessage set to nextMessage. A large maxBytes can answer more than a context window holds: write it to a file. It holds all the agent saw: customer data.
```

```json
{
  "properties": {
    "detail": {
      "enum": [
        "transcript",
        "full"
      ],
      "type": "string"
    },
    "fromMessage": {
      "description": "First message index, default 0",
      "type": "number"
    },
    "maxBytes": {
      "description": "Max answer size in bytes, 4096-33554432, default 100000",
      "type": "number"
    },
    "sessionId": {
      "description": "Session id",
      "type": "string"
    },
    "toolCall": {
      "description": "Index or id of a tool call in this turn",
      "type": "string"
    },
    "turn": {
      "description": "taskId, index (from 0) or last",
      "type": "string"
    }
  },
  "required": [
    "sessionId",
    "turn"
  ],
  "type": "object"
}
```

## `list_agents`

```text
List the agents of a namespace, one summary each: model, Harness, toolset, readiness and how it is managed.

managed: helmrelease is writable; gitops, and unconfirmed (Flux labels unconfirmed, gitOpsUnconfirmed says why), need mode commit; platform is read-only; none is a bare Agent; unknown: Flux unreadable (releaseWithheld). default: true marks the agent to preselect. implicitFullAccess: true: every gateway tool is visible, a toolset is needed (update_agent). toolsetBound: true binds the toolset at session start, else the runtime declares it. Prompt, skills, plugins and values: get_agent.
```

```json
{
  "properties": {
    "cluster": {
      "description": "With organization: the workload cluster the agent runs on; its HelmRelease stays on the installation. namespace is on the cluster.",
      "type": "string"
    },
    "details": {
      "description": "Report every agent in full, as get_agent does (default false). Large: prefer get_agent for the agents you need.",
      "type": "boolean"
    },
    "namespace": {
      "description": "Installation platform namespace (default: get_info's namespaces.default); with cluster, on that cluster. Never an organization's: use organization.",
      "type": "string"
    },
    "organization": {
      "description": "The organization's name (list_organizations): its agents, in the namespace agent-manager finds. With cluster: on that workload cluster of it.",
      "type": "string"
    },
    "public": {
      "description": "With organization: its public namespace. Alone: the agents of every public namespace you may list, each with its organization (default false).",
      "type": "boolean"
    },
    "tags": {
      "description": "Only those with any of these tags",
      "items": {
        "type": "string"
      },
      "type": "array"
    }
  },
  "required": [],
  "type": "object"
}
```

## `list_approval_grants`

```text
List approval grants: which agents may run a connector's asking tools without asking, granted by whom.

Each grant names the agent and its display name, the entry (or default), the connector, the tools it covers, who granted it and when. Read as you: without namespace every managed namespace incl. organizations you may list HelmReleases in (unreadable names configured ones you may not, unreadableCount counts failed organizations); with namespace or organization, those agents.
```

```json
{
  "properties": {
    "namespace": {
      "description": "Only this installation platform namespace of agents; omit for every managed namespace you may read. Never an organization's: use organization",
      "type": "string"
    },
    "organization": {
      "description": "Only this organization's agents: its name (list_organizations)",
      "type": "string"
    },
    "public": {
      "description": "With organization: its public namespace, shared with every person, in place of its own (default false). Not with namespace or cluster.",
      "type": "boolean"
    },
    "server": {
      "description": "Only grants on this connector: its muster server key",
      "type": "string"
    }
  },
  "required": [],
  "type": "object"
}
```

## `list_egress_policies`

```text
List the EgressPolicies of a namespace: the names create_agent and update_agent accept for egressPolicyRefs.

Each origin with, where the egress gateway adds a credential, credentialHeader and credentialSecret, credentialKey or credentialProvider {name, path} (the Session person's own): names only, never a value. overrides: the credential under a pathPrefix. curated: the platform's policy or agent-platform-operator's copy, read-only. Read as you; organization admins write the rest with set_organization_egress_policy. A change reaches each agent that picks it from its next Session.
```

```json
{
  "properties": {
    "cluster": {
      "description": "With organization: the workload cluster the agent runs on; its HelmRelease stays on the installation. namespace is on the cluster.",
      "type": "string"
    },
    "namespace": {
      "description": "Installation platform namespace (default: get_info's namespaces.default); with cluster, on that cluster. Never an organization's: use organization.",
      "type": "string"
    },
    "organization": {
      "description": "The organization's name (list_organizations): its agents, in the namespace agent-manager finds. With cluster: on that workload cluster of it.",
      "type": "string"
    },
    "public": {
      "description": "With organization: its public namespace, shared with every person, in place of its own (default false). Not with namespace or cluster.",
      "type": "boolean"
    }
  },
  "required": [],
  "type": "object"
}
```

## `list_model_configs`

```text
List the ModelConfigs of a namespace: the values create_agent accepts for modelConfig.

Each with provider, model, its Accepted and ResolvedRefs conditions, who manages it, and default: the one create_agent writes when modelConfig is omitted (the single ModelConfig annotated agent-platform.giantswarm.io/is-default-model-config=true; none or several is no default), and its settings: displayName, maxTokens, promptCaching (with cacheTTL while on; omitted for a provider without it), credentialSecret/credentialKey of its key (names only). Organization admins write them with set_organization_model.
```

```json
{
  "properties": {
    "cluster": {
      "description": "With organization: the workload cluster the agent runs on; its HelmRelease stays on the installation. namespace is on the cluster.",
      "type": "string"
    },
    "namespace": {
      "description": "Installation platform namespace (default: get_info's namespaces.default); with cluster, on that cluster. Never an organization's: use organization.",
      "type": "string"
    },
    "organization": {
      "description": "The organization's name (list_organizations): its agents, in the namespace agent-manager finds. With cluster: on that workload cluster of it.",
      "type": "string"
    },
    "public": {
      "description": "With organization: its public namespace, shared with every person, in place of its own (default false). Not with namespace or cluster.",
      "type": "boolean"
    }
  },
  "required": [],
  "type": "object"
}
```

## `list_organization_connectors`

```text
List an organization's connectors (RemoteMCPServers): URL, description and the credential headers by Secret name.

Read as you. A credential in a URL written elsewhere shows as REDACTED. curated marks a read-only copy of what the platform curates. A credential's state: present or missing, whether its Secret exists (a dry-run create as you, never a read; unknown if you may not create it), not whether it holds the key. accepted, reason, message: kagent's Accepted condition. musterBindingOf: the agent whose muster binding it is (no connector). create_agent takes the rest as connectors.
```

```json
{
  "properties": {
    "organization": {
      "description": "The organization's name (list_organizations); agent-manager finds its namespace",
      "type": "string"
    },
    "public": {
      "description": "Its public namespace, where it shares agents with every person, in place of its own (default false).",
      "type": "boolean"
    }
  },
  "required": [
    "organization"
  ],
  "type": "object"
}
```

## `list_organization_members`

```text
List an organization's members: the groups and people bound to agent-platform:admin, editor or user, groups first.

Read as you; every member role (user, editor or admin) may read them, from agent-platform chart 4.179.0 on. An admin's from says it comes from the Organization's spec.admins, which update_organization changes.
```

```json
{
  "properties": {
    "organization": {
      "description": "The organization's name (list_organizations); agent-manager finds its namespace",
      "type": "string"
    },
    "public": {
      "description": "Refused when true: members are of the organization namespace; the public one binds the admins and every person.",
      "type": "boolean"
    }
  },
  "required": [
    "organization"
  ],
  "type": "object"
}
```

## `list_organizations`

```text
List the organizations (Organizations with the Agent Platform) you can access.

Each with namespace, Orphaned, deleting, permissions asked as you (updateOrganization, listAgents, createAgents: what create_agent needs; missing: not known), and member: a RoleBinding there names you or your group, your own organization, not your rights (missing: not known). Where you may update it, organization is its summary (admins, harnesses, workers, Ready, DefaultModelConfigured, lastAppliedRevision; in mode commit lastAppliedRevisionUrl, lastAppliedFile, lastAppliedFileUrl). none says who can add you.
```

```json
{
  "properties": {},
  "required": [],
  "type": "object"
}
```

## `list_sessions`

```text
List your conversations with one agent: id, name, state, failure and timestamps.

Read through agentgateway as you. allCreators includes every person's sessions, when the controller authorizes you for it. At most 2000 sessions are answered at a time; nextPageToken says more follow: list again with it as pageToken.
```

```json
{
  "properties": {
    "allCreators": {
      "description": "Include every person's sessions of the agent, when the controller authorizes the caller for it (default false)",
      "type": "boolean"
    },
    "name": {
      "description": "Agent name",
      "type": "string"
    },
    "namespace": {
      "description": "Installation platform namespace (default: get_info's namespaces.default); with cluster, on that cluster. Never an organization's: use organization.",
      "type": "string"
    },
    "organization": {
      "description": "The organization's name (list_organizations) whose agent it is; omit for the installation's own agents.",
      "type": "string"
    },
    "pageToken": {
      "description": "nextPageToken of the previous answer, with the same name, namespace and allCreators; empty lists from the start",
      "maxLength": 512,
      "type": "string"
    },
    "public": {
      "description": "With organization: an agent of its public namespace, which every person may start (default false).",
      "type": "boolean"
    }
  },
  "required": [
    "name"
  ],
  "type": "object"
}
```

## `list_skills`

```text
Deprecated, use skill-manager's list_skills: the skills agents can mount, per repository with its head commit.

Per repository: the ref read, the commit it resolved to (what a skills entry pins) and each SKILL.md's name, description, path and tags (metadata.tags). Cached briefly; refresh re-reads its host. With skill-manager (get_info skillManager) this is its list_skills, as you.
```

```json
{
  "properties": {
    "ref": {
      "description": "Git ref to read; default: the default branch (the ref refreshSkills follows). Refused with skill-manager",
      "type": "string"
    },
    "refresh": {
      "description": "Bypass the cache (default false)",
      "type": "boolean"
    },
    "repository": {
      "description": "Only this repository, by the URL list_skills reports; default: every configured one",
      "type": "string"
    },
    "tags": {
      "description": "Only those with any of these tags",
      "items": {
        "type": "string"
      },
      "type": "array"
    }
  },
  "required": [],
  "type": "object"
}
```

## `move_agent`

```text
Move an organization's agent between its organization namespace and its public namespace, as you.

to: public shares it with every person, private takes it back. Writes its HelmRelease in the target with the same values, then deletes the source, and kagent its Sessions, every person's. A model the target lacks becomes its default (modelChange); no default: refused. Needs writes in both namespaces. Moves no MCP server. dryRun names your Sessions that go, counts others' where kagent lets you, tool-list servers outside public namespaces, grants, which stay. A name the target holds is refused.
```

```json
{
  "additionalProperties": false,
  "properties": {
    "dryRun": {
      "description": "Return what the write would do, the manifests and with mode commit the pull request's files, and write nothing (default false).",
      "type": "boolean"
    },
    "mode": {
      "description": "apply (default): write live as you; a release applied from git is refused with gitops_owned. commit: open a pull request as you.",
      "enum": [
        "apply",
        "commit"
      ],
      "type": "string"
    },
    "name": {
      "description": "Agent name, in both namespaces",
      "type": "string"
    },
    "organization": {
      "description": "The organization's name (list_organizations)",
      "type": "string"
    },
    "to": {
      "description": "public: from the organization namespace to its public namespace; private: back",
      "enum": [
        "public",
        "private"
      ],
      "type": "string"
    }
  },
  "required": [
    "name",
    "organization",
    "to"
  ],
  "type": "object"
}
```

## `remove_organization_member`

```text
Remove a group or a person from an organization's roles, as you.

From every binding of the role that holds them, dry run first; an emptied binding goes. An admin stays one (note says so): the admins are the Organization's spec.admins, changed with update_organization. Needs agent-platform:admin in the organization.
```

```json
{
  "properties": {
    "dryRun": {
      "description": "Check every write with the API server as you and write nothing (default false)",
      "type": "boolean"
    },
    "etag": {
      "description": "The etag list_organization_members answered for this role; needs role. Refused with conflict when changed since (omit to remove regardless)",
      "type": "string"
    },
    "group": {
      "description": "Identity provider group, as the API server sees it; offer a group first: membership then changes in the identity provider",
      "type": "string"
    },
    "mode": {
      "description": "apply (default): write live as you; refused with gitops_owned for what git applies. commit: dry-run as you, then open a pull request as you",
      "enum": [
        "apply",
        "commit"
      ],
      "type": "string"
    },
    "organization": {
      "description": "The organization's name (list_organizations); agent-manager finds its namespace",
      "type": "string"
    },
    "public": {
      "description": "Refused when true: members are of the organization namespace; the public one binds the admins and every person.",
      "type": "boolean"
    },
    "role": {
      "description": "Only this role; omit for editor and user",
      "enum": [
        "editor",
        "user"
      ],
      "type": "string"
    },
    "user": {
      "description": "A person, as the API server sees them; when no group fits",
      "type": "string"
    }
  },
  "required": [
    "organization"
  ],
  "type": "object"
}
```

## `rename_session`

```text
Rename one of your conversations.

Another person's session is refused as not_found.
```

```json
{
  "properties": {
    "sessionId": {
      "description": "Session id (a UUID, from start_session or list_sessions)",
      "type": "string"
    },
    "sessionName": {
      "description": "The conversation's new display name (at most 200 characters)",
      "type": "string"
    }
  },
  "required": [
    "sessionId",
    "sessionName"
  ],
  "type": "object"
}
```

## `replace_organization_credential`

```text
Replace an organization credential or installation model credential by its Secret and key, as you.

Only the Secret is written, by credential-api; its page lists the consumers and asks for the whole value again. Refused if unused, if a connector reads it, or if another key is referenced: the one-key Secret is replaced whole. Use mode commit for consumers applied from git. Never pass a value. Needs agent-platform:admin in an organization; installation models need update on ModelConfigs in their namespace.
```

```json
{
  "properties": {
    "dryRun": {
      "description": "Check every write with the API server as you and write nothing (default false)",
      "type": "boolean"
    },
    "key": {
      "description": "Key of that Secret the objects read, e.g. apiKey or token",
      "type": "string"
    },
    "mode": {
      "description": "apply (default): write live as you; refused with gitops_owned for what git applies. commit: dry-run as you, then open a pull request as you",
      "enum": [
        "apply",
        "commit"
      ],
      "type": "string"
    },
    "organization": {
      "description": "The organization's name (list_organizations); agent-manager finds its namespace; omit for the installation's models",
      "type": "string"
    },
    "public": {
      "description": "With organization: its public namespace, where it shares agents with every person, in place of its own (default false).",
      "type": "boolean"
    },
    "requestId": {
      "description": "Idempotency key (max 128 chars): the same key and arguments find the same credential operation; use a new key after a cancelled or uncertain one.",
      "type": "string"
    },
    "secret": {
      "description": "Secret in the target namespace, by name; organizations need tenant-credential-...; never a value",
      "type": "string"
    }
  },
  "required": [
    "secret",
    "key"
  ],
  "type": "object"
}
```

## `send_session_message`

```text
Send the next message of a conversation as you, or have the person answer a turn that waits for input.

With message it starts the next turn and answers once the agent accepted it: poll get_session with lastTurns: 1. Refused with conflict while the last turn runs. Without message, when the last turn is INPUT_REQUIRED (a question or tool approval), it asks the person with a form elicitation and sends their answer; that needs a client with form elicitation. Another person's session is not_found. Reuse requestId on a retry: it never sends twice.
```

```json
{
  "properties": {
    "message": {
      "description": "The user message, text only, at most 32000 characters; omit it to answer the turn that waits for input.",
      "type": "string"
    },
    "requestId": {
      "description": "Idempotency key of a message (max 128 chars): reuse it on a retry after a lost answer, else the message is sent again.",
      "type": "string"
    },
    "sessionId": {
      "description": "Session id (a UUID, from start_session or list_sessions)",
      "type": "string"
    }
  },
  "required": [
    "sessionId"
  ],
  "type": "object"
}
```

## `set_agent_approval`

```text
Set an agent's approval settings: Allow, Ask or Block per tool list entry, and for the entries without one.

settings names entries of the agent's tools ({"tool:x": "Allow"}; "" removes a setting); toolApproval is for entries without one. The only way to let an agent skip a connector's Ask: such an Allow needs you to be its connector admin (update mcpservers in its namespace), is recorded as a grant, mode apply only. Saving drops other grants of connectors you are not admin of. An agent calling it is asked first.
```

```json
{
  "additionalProperties": false,
  "properties": {
    "branch": {
      "description": "mode commit with repository: the base branch the pull request goes to.",
      "type": "string"
    },
    "cluster": {
      "description": "With organization: the workload cluster the agent runs on; its HelmRelease stays on the installation. namespace is on the cluster.",
      "type": "string"
    },
    "default": {
      "description": "Deprecated, use toolApproval",
      "enum": [
        "Allow",
        "Ask",
        "Block",
        ""
      ],
      "type": "string"
    },
    "dryRun": {
      "description": "Return what the write would do, the manifests and with mode commit the pull request's files, and write nothing (default false).",
      "type": "boolean"
    },
    "etag": {
      "description": "The etag get_agent reported: refused with conflict when the agent changed since (omit to write regardless). Wins over expectedGeneration",
      "type": "string"
    },
    "expectedGeneration": {
      "description": "Replaced by etag; this argument will be removed. The generation get_agent reported: refused with conflict when the agent changed since",
      "type": "integer"
    },
    "force": {
      "description": "Write even when the HelmRelease is suspended (default false)",
      "type": "boolean"
    },
    "mode": {
      "description": "apply (default): write live as you; a release applied from git is refused with gitops_owned. commit: open a pull request as you.",
      "enum": [
        "apply",
        "commit"
      ],
      "type": "string"
    },
    "name": {
      "description": "Agent name",
      "type": "string"
    },
    "namespace": {
      "description": "Installation platform namespace (default: get_info's namespaces.default); with cluster, on that cluster. Never an organization's: use organization.",
      "type": "string"
    },
    "organization": {
      "description": "The organization's name (list_organizations): its agents, in the namespace agent-manager finds. With cluster: on that workload cluster of it.",
      "type": "string"
    },
    "path": {
      "description": "mode commit with repository: the directory a Flux Kustomization builds from; files go into its agent-manager/ subdirectory.",
      "type": "string"
    },
    "public": {
      "description": "With organization: its public namespace, shared with every person, in place of its own (default false). Not with namespace or cluster.",
      "type": "boolean"
    },
    "repository": {
      "description": "mode commit: owner/name, only where no Flux Kustomization lists the agent; in an organization only its content or public path. Needs branch.",
      "type": "string"
    },
    "settings": {
      "additionalProperties": {
        "enum": [
          "Allow",
          "Ask",
          "Block",
          ""
        ],
        "type": "string"
      },
      "description": "Setting per entry of the agent's tools: Allow, Ask, Block, or \"\" to remove it",
      "properties": {},
      "type": "object"
    },
    "toolApproval": {
      "description": "Setting of the entries without their own; \"\" removes it; omit to keep it",
      "enum": [
        "Allow",
        "Ask",
        "Block",
        ""
      ],
      "type": "string"
    }
  },
  "required": [
    "name"
  ],
  "type": "object"
}
```

## `set_organization_connector`

```text
Create or change an organization's connector (a RemoteMCPServer) as you; its credential is a Secret named by reference.

A credential field sets the Secret-backed header it names (default: the only one, else Authorization; key token, the whole value); other headers stay; noCredential removes them. A URL with userinfo, a fragment, a credential-like or unparsable query is refused. Name an existing Secret: entering a connector's credential is not supported yet. Never pass a value. Needs agent-platform:admin.
```

```json
{
  "properties": {
    "create": {
      "description": "Only create: a connector of that name, live or in git, is refused with already_exists, not changed (default false: create or change)",
      "type": "boolean"
    },
    "credentialHeader": {
      "description": "Header the credential goes in; default Authorization",
      "type": "string"
    },
    "credentialKey": {
      "description": "Key of that Secret; default token",
      "type": "string"
    },
    "credentialSecret": {
      "description": "Secret in the target namespace, by name; organizations need tenant-credential-...; never a value",
      "type": "string"
    },
    "description": {
      "description": "What the server offers",
      "type": "string"
    },
    "dryRun": {
      "description": "Check every write with the API server as you and write nothing (default false)",
      "type": "boolean"
    },
    "mode": {
      "description": "apply (default): write live as you; refused with gitops_owned for what git applies. commit: dry-run as you, then open a pull request as you",
      "enum": [
        "apply",
        "commit"
      ],
      "type": "string"
    },
    "name": {
      "description": "RemoteMCPServer name",
      "type": "string"
    },
    "noCredential": {
      "description": "Remove the credential header (default false)",
      "type": "boolean"
    },
    "organization": {
      "description": "The organization's name (list_organizations); agent-manager finds its namespace",
      "type": "string"
    },
    "public": {
      "description": "Its public namespace, where it shares agents with every person, in place of its own (default false).",
      "type": "boolean"
    },
    "requestId": {
      "description": "Idempotency key (max 128 chars): the same key and arguments find the same credential operation; use a new key after a cancelled or uncertain one.",
      "type": "string"
    },
    "url": {
      "description": "MCP endpoint URL, without a credential in it; required to create",
      "type": "string"
    }
  },
  "required": [
    "organization",
    "name"
  ],
  "type": "object"
}
```

## `set_organization_egress_policy`

```text
Create or replace an organization's egress policy as you: origins its agents may reach, credentials by Secret name.

destinations replaces the whole list. A credentialHeader makes the egress gateway add that header from the Secret (default: the origin's current one, else a new one credential-api names tenant-credential-egresspolicy-<policy>-<suffix>; key token). Never pass a value: a credential to enter is a URL elicitation of credential-api's page. Refused for a curated policy and one with overrides, credentialProvider or actorJwt, which it would drop. Needs agent-platform:admin.
```

```json
{
  "properties": {
    "create": {
      "description": "Only create: a policy of that name, live or in git, is refused with already_exists, not replaced (default false: create or replace)",
      "type": "boolean"
    },
    "destinations": {
      "description": "Origins, each {origin, credentialHeader, credentialPrefix, credentialSecret, credentialKey}",
      "items": {
        "properties": {
          "credentialHeader": {
            "description": "Header the gateway adds; omit for no credential",
            "type": "string"
          },
          "credentialKey": {
            "description": "Key of that Secret; default token",
            "type": "string"
          },
          "credentialPrefix": {
            "description": "Text before the value, e.g. \"Bearer \"",
            "type": "string"
          },
          "credentialSecret": {
            "description": "Secret in the target namespace, by name; organizations need tenant-credential-...; never a value",
            "type": "string"
          },
          "origin": {
            "description": "https://host[:port]; a host may start with *.",
            "type": "string"
          }
        },
        "required": [
          "origin"
        ],
        "type": "object"
      },
      "type": "array"
    },
    "dryRun": {
      "description": "Check every write with the API server as you and write nothing (default false)",
      "type": "boolean"
    },
    "expectedDestinations": {
      "description": "The policy's original destinations list, as returned by list_egress_policies. Rejects the update if the list differs or the policy no longer exists.",
      "items": {
        "properties": {
          "credentialHeader": {
            "description": "Header the gateway adds; omit for no credential",
            "type": "string"
          },
          "credentialKey": {
            "description": "Key of that Secret; default token",
            "type": "string"
          },
          "credentialPrefix": {
            "description": "Text before the value, e.g. \"Bearer \"",
            "type": "string"
          },
          "credentialSecret": {
            "description": "Secret in the target namespace, by name; organizations need tenant-credential-...; never a value",
            "type": "string"
          },
          "origin": {
            "description": "https://host[:port]; a host may start with *.",
            "type": "string"
          }
        },
        "required": [
          "origin"
        ],
        "type": "object"
      },
      "type": "array"
    },
    "mode": {
      "description": "apply (default): write live as you; refused with gitops_owned for what git applies. commit: dry-run as you, then open a pull request as you",
      "enum": [
        "apply",
        "commit"
      ],
      "type": "string"
    },
    "name": {
      "description": "EgressPolicy name",
      "type": "string"
    },
    "organization": {
      "description": "The organization's name (list_organizations); agent-manager finds its namespace",
      "type": "string"
    },
    "public": {
      "description": "Its public namespace, where it shares agents with every person, in place of its own (default false).",
      "type": "boolean"
    },
    "requestId": {
      "description": "Idempotency key (max 128 chars): the same key and arguments find the same credential operation; use a new key after a cancelled or uncertain one.",
      "type": "string"
    }
  },
  "required": [
    "organization",
    "name",
    "destinations"
  ],
  "type": "object"
}
```

## `set_organization_model`

```text
Create or change an organization or installation model as you; credentials are Secret references.

A new model becomes the default when none is set; default true moves the mark. New Anthropic models cache prompts (5m) unless promptCaching is false; omitted settings stay. Never pass a key: a credential to enter is a URL elicitation of credential-api's page. Vertex AI calls bypass the LLM gateway's metering, rate limits and spend reporting. list_model_configs lists them. Needs agent-platform:admin (organization) or create/update on the installation's ModelConfigs.
```

```json
{
  "properties": {
    "cacheTTL": {
      "description": "How long a cached prompt stays while caching is on: 5m or 1h (1h costs more per write)",
      "type": "string"
    },
    "create": {
      "description": "Only create: a model of that name, live or in git, is refused with already_exists, not changed (default false: create or change)",
      "type": "boolean"
    },
    "credentialKey": {
      "description": "Key of that Secret; default GOOGLE_APPLICATION_CREDENTIALS for Vertex AI, apiKey otherwise",
      "type": "string"
    },
    "credentialSecret": {
      "description": "Secret in the target namespace, by name; organizations need tenant-credential-...; never a value; default: the model's current one, else a new one",
      "type": "string"
    },
    "default": {
      "description": "Make this the namespace's default model, moving the mark (default false)",
      "type": "boolean"
    },
    "displayName": {
      "description": "Name people see; \"\" removes it",
      "type": "string"
    },
    "dryRun": {
      "description": "Check every write with the API server as you and write nothing (default false)",
      "type": "boolean"
    },
    "endpoint": {
      "description": "Installation models only: OpenAI/Anthropic base URL or Ollama host, without userinfo, fragment or credential query; empty removes it",
      "type": "string"
    },
    "insecureSkipTLSVerify": {
      "description": "Installation models only: disable model endpoint certificate verification; default false",
      "type": "boolean"
    },
    "location": {
      "description": "Vertex AI location: global, us, eu or a Google region",
      "type": "string"
    },
    "maxTokens": {
      "description": "Token limit of an answer (Anthropic, Mistral, OpenAI); 0 removes it: the provider's default",
      "type": "number"
    },
    "mode": {
      "description": "apply (default): write live as you; refused with gitops_owned for what git applies. commit: dry-run as you, then open a pull request as you",
      "enum": [
        "apply",
        "commit"
      ],
      "type": "string"
    },
    "model": {
      "description": "Model id, e.g. claude-sonnet-4-6; required to create",
      "type": "string"
    },
    "name": {
      "description": "ModelConfig name",
      "type": "string"
    },
    "noCredential": {
      "description": "Installation models only: the endpoint requires no credential; never valid for Vertex AI",
      "type": "boolean"
    },
    "organization": {
      "description": "The organization's name (list_organizations); agent-manager finds its namespace; omit for the installation's models",
      "type": "string"
    },
    "projectID": {
      "description": "Vertex AI Google project ID; required to create a Vertex model",
      "type": "string"
    },
    "promptCaching": {
      "description": "Prompt caching (Anthropic); a new Anthropic model has it on, false turns it off",
      "type": "boolean"
    },
    "provider": {
      "description": "Provider as kagent's ModelConfig takes it, e.g. Anthropic, OpenAI; required to create; a change needs a new credentialSecret too",
      "type": "string"
    },
    "public": {
      "description": "With organization: its public namespace's own models and keys, in place of its own (default false).",
      "type": "boolean"
    },
    "requestId": {
      "description": "Idempotency key (max 128 chars): the same key and arguments find the same credential operation; use a new key after a cancelled or uncertain one.",
      "type": "string"
    }
  },
  "required": [
    "name"
  ],
  "type": "object"
}
```

## `start_session`

```text
Start a conversation with an agent as you, optionally sending the first message. Read replies with get_session.

Refused with conflict while the agent has no ready revision (get_agent_status). With message it answers once the agent accepted the turn; the agent keeps working. Without it, send the first message with send_session_message. The agent runs its tools as you, within toolset (the answer's: bound to the session; update_agent applies to new sessions). Pass a requestId and reuse it on a retry: it never starts a second turn.
```

```json
{
  "properties": {
    "message": {
      "description": "The first user message, text only, at most 32000 characters; omit it to send the first message with send_session_message.",
      "type": "string"
    },
    "name": {
      "description": "Agent name",
      "type": "string"
    },
    "namespace": {
      "description": "Installation platform namespace (default: get_info's namespaces.default); with cluster, on that cluster. Never an organization's: use organization.",
      "type": "string"
    },
    "noToolchains": {
      "description": "Start without toolchains, the agent's defaultToolchains included.",
      "type": "boolean"
    },
    "noWorkspace": {
      "description": "Start without a workspace. With neither it nor workspaceGrant: the agent's defaultWorkspace, as you; a refusal or auth_required starts nothing.",
      "type": "boolean"
    },
    "organization": {
      "description": "The organization's name (list_organizations) whose agent it is; omit for the installation's own agents.",
      "type": "string"
    },
    "public": {
      "description": "With organization: an agent of its public namespace, which every person may start (default false).",
      "type": "boolean"
    },
    "requestId": {
      "description": "Idempotency key (max 128 chars): reuse it on a retry after a lost answer, else a second session starts; a refused start spends it: use a new one.",
      "type": "string"
    },
    "sessionName": {
      "description": "Display name of the conversation (at most 200 characters); default: unnamed",
      "type": "string"
    },
    "toolchains": {
      "description": "Toolchains, name[@version] (default latest), mounted at /opt/kagent/tools/<name>; omitted: defaultToolchains, else github. A misfit starts nothing.",
      "items": {
        "type": "string"
      },
      "type": "array"
    },
    "workspaceGrant": {
      "description": "The grant authorize_workspace returned to you: the session works in that workspace, its sandbox bound to you in muster. Others' are refused.",
      "type": "string"
    }
  },
  "required": [
    "name"
  ],
  "type": "object"
}
```

## `toolchain_users`

```text
Get toolchain usage: the agents whose defaultToolchains name it and the sessions that mount it.

Read as you in every managed namespace, every person's sessions where the controller lets you; what you cannot read is under unreadable. With version only the agents naming that version and the sessions holding its digest. Use this to inspect usage before deprecating a toolchain.
```

```json
{
  "properties": {
    "name": {
      "description": "Toolchain name",
      "type": "string"
    },
    "version": {
      "description": "One version, vX.Y.Z or its image tag X.Y.Z; default every version",
      "type": "string"
    }
  },
  "required": [
    "name"
  ],
  "type": "object"
}
```

## `update_agent`

```text
Change what an agent is: name, description, prompt, model, tags, labels, annotations; only fields passed change.

"" clears a text field to the chart default; tags, labels, annotations replace the whole value. Reach changes with update_agent_access, approval settings with set_agent_approval. Returns values before and after. A suspended release needs force; GitOps-owned mode commit; platform is refused. Saving drops approval grants of connectors you are not connector admin of.
```

```json
{
  "additionalProperties": false,
  "properties": {
    "annotations": {
      "additionalProperties": {
        "type": "string"
      },
      "description": "Replaces all extra annotations on the Agent ({} clears them; the creator annotation always stays); pass every one to keep.",
      "properties": {},
      "type": "object"
    },
    "branch": {
      "description": "mode commit with repository: the base branch the pull request goes to.",
      "type": "string"
    },
    "cluster": {
      "description": "With organization: the workload cluster the agent runs on; its HelmRelease stays on the installation. namespace is on the cluster.",
      "type": "string"
    },
    "description": {
      "description": "New description; \"\" clears it",
      "type": "string"
    },
    "displayName": {
      "description": "New friendly name; \"\" clears it",
      "type": "string"
    },
    "dryRun": {
      "description": "Return what the write would do, the manifests and with mode commit the pull request's files, and write nothing (default false).",
      "type": "boolean"
    },
    "etag": {
      "description": "The etag get_agent reported: refused with conflict when the agent changed since (omit to write regardless). Wins over expectedGeneration",
      "type": "string"
    },
    "expectedGeneration": {
      "description": "Replaced by etag; this argument will be removed. The generation get_agent reported: refused with conflict when the agent changed since",
      "type": "integer"
    },
    "force": {
      "description": "Write even when the HelmRelease is suspended (default false). A GitOps-owned release is never written live: use mode commit",
      "type": "boolean"
    },
    "iconUrl": {
      "description": "New avatar URL; \"\" clears it",
      "type": "string"
    },
    "labels": {
      "additionalProperties": {
        "type": "string"
      },
      "description": "Replaces all extra labels on the Agent object ({} clears them); pass every label to keep.",
      "properties": {},
      "type": "object"
    },
    "mode": {
      "description": "apply (default): write live as you; a release applied from git is refused with gitops_owned. commit: open a pull request as you.",
      "enum": [
        "apply",
        "commit"
      ],
      "type": "string"
    },
    "modelConfig": {
      "description": "Name of an existing ModelConfig in the namespace",
      "type": "string"
    },
    "name": {
      "description": "Agent name",
      "type": "string"
    },
    "namespace": {
      "description": "Installation platform namespace (default: get_info's namespaces.default); with cluster, on that cluster. Never an organization's: use organization.",
      "type": "string"
    },
    "organization": {
      "description": "The organization's name (list_organizations): its agents, in the namespace agent-manager finds. With cluster: on that workload cluster of it.",
      "type": "string"
    },
    "path": {
      "description": "mode commit with repository: the directory a Flux Kustomization builds from; files go into its agent-manager/ subdirectory.",
      "type": "string"
    },
    "public": {
      "description": "With organization: its public namespace, shared with every person, in place of its own (default false). Not with namespace or cluster.",
      "type": "boolean"
    },
    "repository": {
      "description": "mode commit: owner/name, only where no Flux Kustomization lists the agent; in an organization only its content or public path. Needs branch.",
      "type": "string"
    },
    "systemMessage": {
      "description": "New system prompt; \"\" restores the chart default. At most 20000 characters; put long reference material in a skill.",
      "type": "string"
    },
    "tags": {
      "description": "Replaces the whole tag list ([] clears it). Tags as the agent chart takes them (get_info capabilities.tags); lowercased and deduplicated.",
      "items": {
        "type": "string"
      },
      "type": "array"
    }
  },
  "required": [
    "name"
  ],
  "type": "object"
}
```

## `update_agent_access`

```text
Change what an agent can reach: tool list, skills, plugins, egress, connectors, Harness, workspace, toolchains.

Only fields passed change; a list replaces the whole value. Presets: preset:read-only, preset:none, preset:infrastructure, preset:agent-platform, preset:default, preset:full. refreshSkills re-pins git skills and plugins. tools keeps carried-over settings; a new Allow over a connector's Ask is refused (set_agent_approval grants it). Saving drops grants of connectors you are not connector admin of. Returns values before and after, grants kept and dropped.
```

```json
{
  "additionalProperties": false,
  "properties": {
    "branch": {
      "description": "mode commit with repository: the base branch the pull request goes to.",
      "type": "string"
    },
    "cluster": {
      "description": "With organization: the workload cluster the agent runs on; its HelmRelease stays on the installation. namespace is on the cluster.",
      "type": "string"
    },
    "connectors": {
      "description": "Replaces the connectors ([] removes them): RemoteMCPServer names in the agent's organization namespace (list_organization_connectors).",
      "items": {
        "type": "string"
      },
      "type": "array"
    },
    "defaultToolchains": {
      "description": "Toolchains, name[@version] (default latest), a start_session naming none mounts; none: github; [] removes them.",
      "items": {
        "type": "string"
      },
      "type": "array"
    },
    "defaultWorkspace": {
      "description": "Workspace <namespace>/<name> of the agent's namespace that a start_session naming none starts in, authorized as its starter; \"\" removes it.",
      "type": "string"
    },
    "dryRun": {
      "description": "Return what the write would do, the manifests and with mode commit the pull request's files, and write nothing (default false).",
      "type": "boolean"
    },
    "egress": {
      "description": "Replaces the whole egress list ([] clears it): http(s)://<host>[:<port>] or tls://<host>:<port>, at most 64; a wildcard replaces the leftmost label.",
      "items": {
        "type": "string"
      },
      "type": "array"
    },
    "egressPolicyRefs": {
      "description": "Replaces the EgressPolicy list ([] clears it): names in its namespace (list_egress_policies), at most 16; curated ones only on a coding Harness.",
      "items": {
        "type": "string"
      },
      "type": "array"
    },
    "etag": {
      "description": "The etag get_agent reported: refused with conflict when the agent changed since (omit to write regardless). Wins over expectedGeneration",
      "type": "string"
    },
    "expectedGeneration": {
      "description": "Replaced by etag; this argument will be removed. The generation get_agent reported: refused with conflict when the agent changed since",
      "type": "integer"
    },
    "force": {
      "description": "Write even when the HelmRelease is suspended (default false). A GitOps-owned release is never written live: use mode commit",
      "type": "boolean"
    },
    "gitAuthHost": {
      "description": "Host the gitAuthSecretName token is for, e.g. gitlab.example.com or git.example.com:9443; needed when the git sources are on several hosts",
      "type": "string"
    },
    "gitAuthSecretName": {
      "description": "Secret (key token) for one host's private git skills and plugins; omit for the installation's (github.com, get_info skillsGitHosts); \"\" resets",
      "type": "string"
    },
    "harness": {
      "description": "Move the agent to another Harness of the namespace; \"\" selects the platform Harness. Existing Sessions keep their runtime",
      "type": "string"
    },
    "mode": {
      "description": "apply (default): write live as you; a release applied from git is refused with gitops_owned. commit: open a pull request as you.",
      "enum": [
        "apply",
        "commit"
      ],
      "type": "string"
    },
    "name": {
      "description": "Agent name",
      "type": "string"
    },
    "namespace": {
      "description": "Installation platform namespace (default: get_info's namespaces.default); with cluster, on that cluster. Never an organization's: use organization.",
      "type": "string"
    },
    "organization": {
      "description": "The organization's name (list_organizations): its agents, in the namespace agent-manager finds. With cluster: on that workload cluster of it.",
      "type": "string"
    },
    "path": {
      "description": "mode commit with repository: the directory a Flux Kustomization builds from; files go into its agent-manager/ subdirectory.",
      "type": "string"
    },
    "plugins": {
      "description": "Replaces the whole plugin list ([] clears it): {git: {url, ref | commit} or oci: <reference>, path, skills} entries, pinned at write time.",
      "items": {
        "properties": {
          "git": {
            "properties": {
              "commit": {
                "description": "Full commit id (40 or 64 hex characters) to pin",
                "type": "string"
              },
              "ref": {
                "description": "Branch or tag to resolve to its head commit at write time; omit for the default branch",
                "type": "string"
              },
              "url": {
                "description": "Repository URL (http or https)",
                "type": "string"
              }
            },
            "required": [
              "url"
            ],
            "type": "object"
          },
          "oci": {
            "description": "OCI reference: <registry>/<repository>:<tag> (resolved to its digest) or <registry>/<repository>@sha256:<digest>",
            "type": "string"
          },
          "path": {
            "description": "Directory of the plugin within the artifact, relative without '..'; empty for the root",
            "type": "string"
          },
          "skills": {
            "description": "Skills to enable from an Agent Plugins format package, unique, never a name skills or another plugin uses; omit for a Claude Code format plugin",
            "items": {
              "type": "string"
            },
            "type": "array"
          }
        },
        "type": "object"
      },
      "type": "array"
    },
    "public": {
      "description": "With organization: its public namespace, shared with every person, in place of its own (default false). Not with namespace or cluster.",
      "type": "boolean"
    },
    "refreshSkills": {
      "description": "Re-pin every git skill and git plugin to its default-branch head (with skill-manager: its source's ref); nothing else changes (default false).",
      "type": "boolean"
    },
    "repository": {
      "description": "mode commit: owner/name, only where no Flux Kustomization lists the agent; in an organization only its content or public path. Needs branch.",
      "type": "string"
    },
    "skills": {
      "description": "Replaces the whole skill list: {name, path, git: {url, ref | commit}} or {name, oci} entries, pinned at write time.",
      "items": {
        "properties": {
          "git": {
            "properties": {
              "commit": {
                "description": "Full commit id (40 or 64 hex characters) to pin; list_skills reports it",
                "type": "string"
              },
              "ref": {
                "description": "Branch or tag to resolve to its head commit at write time; omit for the default branch",
                "type": "string"
              },
              "url": {
                "description": "Repository URL (http or https)",
                "type": "string"
              }
            },
            "required": [
              "url"
            ],
            "type": "object"
          },
          "name": {
            "description": "Name the skill mounts under; defaults to the last path segment, else the repository or image name",
            "type": "string"
          },
          "oci": {
            "description": "OCI reference: <registry>/<repository>:<tag> (resolved to its digest) or <registry>/<repository>@sha256:<digest>",
            "type": "string"
          },
          "path": {
            "description": "Skill directory (holds SKILL.md), relative without '..'; empty for the repository root (git skills only)",
            "type": "string"
          }
        },
        "type": "object"
      },
      "type": "array"
    },
    "tools": {
      "description": "Replaces the tool list: at most 128 selectors, each once, or {selector: Allow|Ask|Block}; [] is refused (preset:none)",
      "items": {
        "oneOf": [
          {
            "description": "A selector without a setting: the connectors' settings apply",
            "type": "string"
          },
          {
            "additionalProperties": {
              "enum": [
                "Allow",
                "Ask",
                "Block"
              ],
              "type": "string"
            },
            "description": "{selector: setting}",
            "maxProperties": 1,
            "minProperties": 1,
            "type": "object"
          }
        ]
      },
      "maxItems": 128,
      "type": "array"
    },
    "toolset": {
      "description": "Deprecated, use tools. Replaces the tool list with selectors without settings; [] is refused (preset:none)",
      "items": {
        "type": "string"
      },
      "maxItems": 128,
      "type": "array"
    }
  },
  "required": [
    "name"
  ],
  "type": "object"
}
```

## `update_organization`

```text
Change an organization's display name, admins, harnesses or worker replicas as you.

An omitted field stays; harnesses replaces the whole list, adminGroups the admin groups and adminUsers the admin users ([] removes them); displayName "" removes it. Dry-runs as you first. agent-platform-operator follows spec.admins with the admins' binding. Mode apply refuses an organization with gitops or gitOpsUnconfirmed set (Flux applies it from git, or may): use mode commit, which names a cause it cannot pass. Needs agent-platform:organizations-admin.
```

```json
{
  "properties": {
    "adminGroups": {
      "description": "Admin groups, replacing the ones in spec.admins",
      "items": {
        "type": "string"
      },
      "type": "array"
    },
    "adminUsers": {
      "description": "Admin users, replacing the ones in spec.admins",
      "items": {
        "type": "string"
      },
      "type": "array"
    },
    "displayName": {
      "description": "Name people see",
      "type": "string"
    },
    "dryRun": {
      "description": "Check every write with the API server as you and write nothing (default false)",
      "type": "boolean"
    },
    "etag": {
      "description": "The etag get_organization or list_organizations answered: refused with conflict when it changed since (omit to update regardless)",
      "type": "string"
    },
    "harnesses": {
      "description": "Curated Harnesses the organization gets",
      "items": {
        "type": "string"
      },
      "type": "array"
    },
    "mode": {
      "description": "apply (default): write live as you; refused with gitops_owned for what git applies. commit: dry-run as you, then open a pull request as you",
      "enum": [
        "apply",
        "commit"
      ],
      "type": "string"
    },
    "name": {
      "description": "The organization's name: the name of its Organization (at most 56 characters, no dot)",
      "type": "string"
    },
    "public": {
      "description": "No effect: the Organization itself changes, which both its namespaces follow.",
      "type": "boolean"
    },
    "workerReplicas": {
      "description": "Warm workers; omitted keeps the value (none set means 1), 0 runs none. They run only while the organization has a model and an agent or a session",
      "type": "number"
    }
  },
  "required": [
    "name"
  ],
  "type": "object"
}
```

## `validate_agent`

```text
Dry run of create_agent, or of update_agent with update: true: the manifests and every violation. Writes nothing.

Checks the name, modelConfig (omitted: the default), egressPolicyRefs, connectors, harness and toolset (required for a create), pins the skills and plugins, validates the values against the chart schema and has the API server dry-run the rendered Agent and RemoteMCPServer (its field errors are the errors; an object the caller may not write is a note). mode answers as the write would. With update: true, lists, labels and annotations replace the whole value, as in update_agent.
```

```json
{
  "additionalProperties": false,
  "properties": {
    "annotations": {
      "additionalProperties": {
        "type": "string"
      },
      "description": "Extra annotations on the Agent object (string values).",
      "properties": {},
      "type": "object"
    },
    "approval": {
      "additionalProperties": false,
      "description": "Settings and toolApproval for a subsequent set_agent_approval on the proposed tool list. Require valid and approvalChecked before writing.",
      "properties": {
        "default": {
          "description": "Deprecated, use toolApproval",
          "enum": [
            "Allow",
            "Ask",
            "Block",
            ""
          ],
          "type": "string"
        },
        "settings": {
          "additionalProperties": {
            "enum": [
              "Allow",
              "Ask",
              "Block",
              ""
            ],
            "type": "string"
          },
          "type": "object"
        },
        "toolApproval": {
          "enum": [
            "Allow",
            "Ask",
            "Block",
            ""
          ],
          "type": "string"
        }
      },
      "type": "object"
    },
    "cluster": {
      "description": "With organization: the workload cluster the agent runs on; its HelmRelease stays on the installation. namespace is on the cluster.",
      "type": "string"
    },
    "connectors": {
      "description": "Organization connectors the agent binds: RemoteMCPServer names in the agent's organization namespace (list_organization_connectors).",
      "items": {
        "type": "string"
      },
      "type": "array"
    },
    "default": {
      "description": "Deprecated, use toolApproval",
      "enum": [
        "Ask",
        "Block",
        ""
      ],
      "type": "string"
    },
    "defaultToolchains": {
      "description": "Toolchains, name[@version] (default latest), a start_session naming none mounts; none: github.",
      "items": {
        "type": "string"
      },
      "type": "array"
    },
    "defaultWorkspace": {
      "description": "Workspace <namespace>/<name> of the agent's namespace that a start_session naming none starts in, authorized as its starter.",
      "type": "string"
    },
    "description": {
      "description": "Description",
      "type": "string"
    },
    "displayName": {
      "description": "Friendly name",
      "type": "string"
    },
    "egress": {
      "description": "Extra origins the agent may reach: http(s)://<host>[:<port>] or tls://<host>:<port>, at most 64; a wildcard replaces the leftmost label.",
      "items": {
        "type": "string"
      },
      "type": "array"
    },
    "egressPolicyRefs": {
      "description": "EgressPolicies the agent may also reach: names in its namespace (list_egress_policies), at most 16; curated ones only on a coding Harness.",
      "items": {
        "type": "string"
      },
      "type": "array"
    },
    "etag": {
      "description": "The etag get_agent reported: refused with conflict when the agent changed since (omit to write regardless). Wins over expectedGeneration",
      "type": "string"
    },
    "expectedGeneration": {
      "description": "Replaced by etag; this argument will be removed. The generation get_agent reported: refused with conflict when the agent changed since",
      "type": "integer"
    },
    "force": {
      "description": "With update: validate a change to a suspended HelmRelease anyway (default false). A GitOps-owned release is never written live: use mode commit",
      "type": "boolean"
    },
    "gitAuthHost": {
      "description": "Host the gitAuthSecretName token is for, e.g. gitlab.example.com or git.example.com:9443; needed when the git sources are on several hosts",
      "type": "string"
    },
    "gitAuthSecretName": {
      "description": "Secret (key token) for one host's private git skills and plugins; omit for the installation's (github.com, get_info skillsGitHosts)",
      "type": "string"
    },
    "harness": {
      "description": "Harness that runs the agent; omit for the platform Harness. A coding Harness (claude, codex, …) fixes egress, refuses extra bindings.",
      "type": "string"
    },
    "iconUrl": {
      "description": "Avatar URL",
      "type": "string"
    },
    "labels": {
      "additionalProperties": {
        "type": "string"
      },
      "description": "Extra labels on the Agent object (string values).",
      "properties": {},
      "type": "object"
    },
    "mode": {
      "description": "apply (default): write live as you; a release applied from git is refused with gitops_owned. commit: open a pull request as you.",
      "enum": [
        "apply",
        "commit"
      ],
      "type": "string"
    },
    "modelConfig": {
      "description": "ModelConfig name; omitted on a create, the namespace default. The result names the one a create writes, with a note when it is not ResolvedRefs=True",
      "type": "string"
    },
    "name": {
      "description": "Agent name",
      "type": "string"
    },
    "namespace": {
      "description": "Installation platform namespace (default: get_info's namespaces.default); with cluster, on that cluster. Never an organization's: use organization.",
      "type": "string"
    },
    "organization": {
      "description": "The organization's name (list_organizations): its agents, in the namespace agent-manager finds. With cluster: on that workload cluster of it.",
      "type": "string"
    },
    "plugins": {
      "description": "Plugins the agent loads: {git: {url, ref | commit} or oci: <reference>, path, skills} entries, pinned at write time.",
      "items": {
        "properties": {
          "git": {
            "properties": {
              "commit": {
                "description": "Full commit id (40 or 64 hex characters) to pin",
                "type": "string"
              },
              "ref": {
                "description": "Branch or tag to resolve to its head commit at write time; omit for the default branch",
                "type": "string"
              },
              "url": {
                "description": "Repository URL (http or https)",
                "type": "string"
              }
            },
            "required": [
              "url"
            ],
            "type": "object"
          },
          "oci": {
            "description": "OCI reference: <registry>/<repository>:<tag> (resolved to its digest) or <registry>/<repository>@sha256:<digest>",
            "type": "string"
          },
          "path": {
            "description": "Directory of the plugin within the artifact, relative without '..'; empty for the root",
            "type": "string"
          },
          "skills": {
            "description": "Skills to enable from an Agent Plugins format package, unique, never a name skills or another plugin uses; omit for a Claude Code format plugin",
            "items": {
              "type": "string"
            },
            "type": "array"
          }
        },
        "type": "object"
      },
      "type": "array"
    },
    "public": {
      "description": "With organization: its public namespace, shared with every person, in place of its own (default false). Not with namespace or cluster.",
      "type": "boolean"
    },
    "refreshSkills": {
      "description": "Re-pin every git skill and git plugin to its default-branch head (with skill-manager: its source's ref); nothing else changes (default false).",
      "type": "boolean"
    },
    "skills": {
      "description": "Skills to mount: {name, path, git: {url, ref | commit}} or {name, oci} entries, pinned at write time.",
      "items": {
        "properties": {
          "git": {
            "properties": {
              "commit": {
                "description": "Full commit id (40 or 64 hex characters) to pin; list_skills reports it",
                "type": "string"
              },
              "ref": {
                "description": "Branch or tag to resolve to its head commit at write time; omit for the default branch",
                "type": "string"
              },
              "url": {
                "description": "Repository URL (http or https)",
                "type": "string"
              }
            },
            "required": [
              "url"
            ],
            "type": "object"
          },
          "name": {
            "description": "Name the skill mounts under; defaults to the last path segment, else the repository or image name",
            "type": "string"
          },
          "oci": {
            "description": "OCI reference: <registry>/<repository>:<tag> (resolved to its digest) or <registry>/<repository>@sha256:<digest>",
            "type": "string"
          },
          "path": {
            "description": "Skill directory (holds SKILL.md), relative without '..'; empty for the repository root (git skills only)",
            "type": "string"
          }
        },
        "type": "object"
      },
      "type": "array"
    },
    "systemMessage": {
      "description": "System prompt. At most 20000 characters; put long reference material in a skill.",
      "type": "string"
    },
    "tags": {
      "description": "Tags as the agent chart takes them (get_info capabilities.tags); lowercased and deduplicated.",
      "items": {
        "type": "string"
      },
      "type": "array"
    },
    "toolApproval": {
      "description": "Setting of every listed tool without its own; \"\": none",
      "enum": [
        "Ask",
        "Block",
        ""
      ],
      "type": "string"
    },
    "tools": {
      "description": "Tool list: at most 128 selectors, each once, or {selector: Allow|Ask|Block}. Unlisted tools are invisible; strictest setting wins",
      "items": {
        "oneOf": [
          {
            "description": "A selector without a setting: the connectors' settings apply",
            "type": "string"
          },
          {
            "additionalProperties": {
              "enum": [
                "Allow",
                "Ask",
                "Block"
              ],
              "type": "string"
            },
            "description": "{selector: setting}",
            "maxProperties": 1,
            "minProperties": 1,
            "type": "object"
          }
        ]
      },
      "maxItems": 128,
      "type": "array"
    },
    "toolset": {
      "description": "Deprecated, use tools. Selectors without settings; preset:none: no tools",
      "items": {
        "type": "string"
      },
      "maxItems": 128,
      "type": "array"
    },
    "update": {
      "description": "Validate as an update of the existing agent instead of a create (default false)",
      "type": "boolean"
    }
  },
  "required": [
    "name"
  ],
  "type": "object"
}
```
