# Developing on agent-manager

```sh
go build ./...          # the binary
go test ./...           # unit tests (fake dynamic + typed kube clients, httptest registry and GitHub)
make lint               # golangci-lint with the pre-commit linters (gosec, goconst, govet)
make helm-test          # helm lint + the helm-unittest suites in helm/agent-manager/tests (the chart-test CI job)
make helm-schema        # regenerate helm/agent-manager/values.schema.json
make helm-docs          # regenerate helm/agent-manager/README.md
```

## Layout

- `cmd/` — cobra CLI (`serve`, `migrate`, `version`); every flag has an
  environment variable, and `migrate` shares `serve`'s names (a test guards
  the parity).
- `internal/kube` — the Kubernetes clients behind the `Client` / `Provider`
  interfaces: `CallerProvider` builds one client set per caller token
  (`rest.AnonymousClientConfig` + the bearer the OAuth layer put on the
  context; no ServiceAccount fallback), `ServiceAccountProvider` is the
  one shared client of a server without OAuth.
- The user is mcp-oauth's `providers.UserInfo` (`handler.UserInfoFromContext`;
  `agents.User`, `agents.RequestedBy`, `agents.UserAttr`); agent-manager keeps
  no identity type of its own. Log lines name the user with
  `slog.Any("user", userInfo)`: issuer, subject and the actor of a delegated
  call, never profile data.
- `internal/idtoken` — the user's OpenID Connect ID token on the request,
  which the session operations present to agentgateway and, with
  `--downstream-oauth`, the Kubernetes clients present.
- `internal/oci` — a minimal OCI distribution client (anonymous bearer
  challenge, tag list, a chart archive or one file out of it, the digest a tag
  resolves to) with a fake registry for tests in `ocitest`.
- `internal/chart` — the agent chart: the resolver that tracks the latest
  in-range version (`>=4.0.0-0 <5.0.0-0`, Masterminds semantics like Flux), its
  `values.schema.json` and its in-process render (the Helm SDK), and the
  embedded copy of the chart 4.0.0-rc.3 archive as the offline fallback.
- `internal/skills` — SKILL.md discovery in GitHub repositories (the portal
  backend's `/agent-skills` semantics, each repository with the head commit it
  was read at) and the `Resolver` that pins a branch or tag to its head commit and
  an image tag to its digest.
- `internal/agents` — the domain: `compose.go` mirrors the portal's
  `composeManifests.ts` (chart 4.x values, HelmRelease, OCIRepository),
  `skills.go` validates and pins skill entries, `plugins.go` validates and
  pins plugin entries, `validate.go`
  runs the chart schema, `service.go` is list/get/create/update/delete plus
  model configs (the read model comes from the Agent object, the agent's
  RemoteMCPServer and the owning HelmRelease) and `status.go` folds the
  Agent's conditions, the HelmRelease and the Warning events into one verdict.
  `testdata/` holds what the Generic chart renders.
- `internal/migrate` — the `migrate` command: `hop.go` picks the path (0.x
  to 1.x, 1.x to 2.x, 2.x to 3.x, or 2.x and 3.x to 4.x) from the target range's major and says what each
  side renders, `values.go` rewrites 0.x values into the 1.x contract through
  the composer's own lists and skill pinning, `values_v2.go` rewrites 1.x
  values into 2.x (sub-agent bindings, the Harness admission label),
  `values_v3.go` rewrites 2.x values into 3.x (`muster.requireApproval` to
  `default: Ask`, the 2.x `modelConfig.name` default spelled out), and
  `values_v4.go` into 4.x (`toolset` to `tools`, `default` to `toolApproval`,
  the `kagent` block of chart 2.8 dropped),
  `status.go` reads a kagent.dev AgentTemplate's readiness for the 1.x wait
  phase, `diff.go` renders a GitOps-owned release's rewrite as a unified
  diff, `report.go` is the per-namespace report ConfigMap, `migrate.go` the
  expand / wait / contract phases. `testdata/` holds the four 0.x fleet
  shapes.
- `internal/api` — REST handlers and MCP tools over the service.
- `internal/server` — the HTTP listener; `oauth.go` is the mcp-oauth resource
  server (Dex or Google provider, forwarded-id_token validation through
  `TrustedAudiences`, the caller onto the context) that guards the REST API
  and the MCP endpoint while the probes and the OAuth metadata stay public.
  `oauth_test.go` runs a fake OIDC issuer on `https://localhost` with a
  self-signed certificate — mcp-oauth rejects IP-literal issuers even with
  private IPs allowed.
- `api/openapi.yaml` — the REST contract; served at `/api/v1/openapi.yaml`.
- `helm/agent-manager` — the chart.
- `.ats/main.yaml` — the ATS smoke: the chart installs on a kind cluster with
  the Flux CRDs applied; the api.kagent.dev/v1alpha3 CRDs are added once the
  kagent line's release tag carries them, so the startup discovery path is
  covered again.

## Local loop against a kind cluster serving api.kagent.dev

```sh
go build -o agent-manager .
./agent-manager serve --listen 127.0.0.1:18080 \
  --kubeconfig <kubeconfig> --kagent-namespace kagent --harness-name kagent \
  --skills-repositories https://github.com/giantswarm/agent-skills -v

curl -s localhost:18080/api/v1/info
curl -s localhost:18080/api/v1/modelconfigs
curl -s localhost:18080/api/v1/skills
curl -s -X POST localhost:18080/api/v1/agents/validate -d '{"name":"probe","modelConfig":"anthropic-sonnet","displayName":"Probe","toolset":["preset:read-only"],"skills":[{"git":{"url":"https://github.com/giantswarm/agent-skills","ref":"main"},"path":"agent-self-awareness"}]}'
curl -s -X POST localhost:18080/api/v1/agents -d '{"name":"probe","displayName":"Probe","toolset":["preset:read-only"]}'
curl -s localhost:18080/api/v1/agents/kagent/probe/status
curl -s -X PATCH localhost:18080/api/v1/agents/kagent/probe -d '{"refreshSkills":true}'
curl -s -X DELETE localhost:18080/api/v1/agents/kagent/probe
```

## In the lab (agentlab)

The lab installs the platform through the `agent-platform` meta chart; swap
this component in with `platform.devImages.agent-manager: <image:tag>` after
`make docker-build TAG=<image:tag>` — the image must run with the chart the lab
installs for agent-manager, so on a chart change point the component at the
branch's published chart build instead — and prove it with the lab's
`agents-test` and `toolsets-test` (see the agentlab README).
