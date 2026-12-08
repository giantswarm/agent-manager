# Platform editors

The platform namespaces are the namespaces agent-manager is configured with,
`--kagent-namespace` and `--managed-namespaces` (`kagent` and
`public-agents`), where the platform's editors keep the agents it offers to
every person. agent-manager writes as the caller, and Kubernetes RBAC cannot
take a right away: anybody whom the API server lets write there, a
cluster-admin too, could otherwise create agents in the shared space.

`--platform-editors` (`AGENT_MANAGER_PLATFORM_EDITORS`, chart
`platformEditors`) names the editors as a JSON list of RBAC subjects, as the
API server authenticates callers (with the OIDC prefixes):

```json
[{"kind": "Group", "name": "oidc:team-platform"}, {"kind": "User", "name": "oidc:lead@example.com"}]
```

`kind` is `User`, `Group` or `ServiceAccount` (with `namespace`); `apiGroup`
is accepted and ignored. agent-manager asks the API server who the caller is
(a `SelfSubjectReview`) and matches the username and groups. With editors
set:

- every agent write in a platform namespace by anybody else is refused with
  `forbidden`, before the API server is asked, naming the person's team
  organization and its public namespace as the places to write instead:
  `create_agent`, `update_agent`, `update_agent_access`,
  `set_agent_approval`, `delete_agent` (a forced bare Agent too) and
  `move_agent` into or out of one, in both modes, dry runs included.
  `validate_agent` for a create lists the refusal among its errors;
- `get_info` `namespaces.managed` leaves the platform namespaces out for
  anybody else, so the portal does not offer them. When the review fails,
  they are left out for everybody.

Reads, sessions and organization namespaces (`agents-<name>`,
`public-agents-<name>`) are untouched, and so are agents on a workload
cluster. Without editors the API server alone decides, as before.

## Scope

The gate is enforced by agent-manager, so it covers the Dev Portal and
agent-manager's MCP and REST tools. A cluster-admin's direct Kubernetes
writes (kubectl, Flux, Teleport) are not stopped. RBAC cannot take that
right away; an admission policy on the platform namespaces would be the place
if that is ever wanted.
