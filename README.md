<p align="center">
  <img src="assets/nerv-logo.svg" alt="NERV, Kubernetes incident investigation agent" width="820">
</p>

<p align="center">
  Durable incident investigation for Kubernetes.
</p>

NERV runs inside a cluster, accepts questions and alerts, autonomously detects sustained Kubernetes failures, gathers evidence, and records each investigation in PostgreSQL. DBOS checkpoints the workflow so it can resume after a restart instead of repeating completed work.

NERV keeps investigation access read-only. It can notify operators and execute human-approved remediation through either a least-privilege GitOps pull request or an optional Kubernetes-native executor (disabled by default) for scaling and rolling restarts. Kubernetes-native writes remain separate from model tools and require dedicated narrow RBAC.

## How it works

NERV starts the same investigation workflow from two inputs:

- `POST /ask` for operator questions
- `POST /alert` for Alertmanager-compatible webhooks
- client-go informers for sustained Pod, workload, and optional Flux reconciliation failures
- the embedded private operator UI at `/`

Every request runs through one bounded durable model/tool loop. NERV applies local `investigate` policy for operator questions, alerts, and autonomous detections. The model receives request context and approved read-only tool schemas, chooses whether to answer or collect evidence, and can correlate multiple tools. Go validates and executes tools, preserves evidence provenance and completeness, and enforces configured execution budgets. Each model round and tool execution is a DBOS checkpoint. NERV persists evidence, structured finding, budget accounting, and Gotify notification.

```text
question or alert
       |
       v
  DBOS workflow ------> PostgreSQL
       |
       +----> Kubernetes API
       +----> Agentgateway
       +----> Gotify
       +----> GitHub App (approved remediation PRs)
```

See [docs/architecture.md](docs/architecture.md) for workflow and component details.

## Local Kubernetes test

The local stack runs in Docker Desktop Kubernetes. It includes ephemeral PostgreSQL and uses the echo provider, so it does not call Agentgateway or Gotify.

```bash
task local:up
task local:smoke
task local:recovery
```

These tasks target the `docker-desktop` context explicitly and refuse the `homelab` context.

```bash
task local:logs
task local:down
```

Use another disposable cluster with:

```bash
task local:up KUBE_CONTEXT=kind-nerv
```

Full instructions: [docs/local-kubernetes.md](docs/local-kubernetes.md).

## Run from the host

Start PostgreSQL in Docker, then run NERV against the Kubernetes context in your local kubeconfig:

```bash
cp .env.example .env
set -a; source .env; set +a

task db:up
task run:serve
```

Open `http://127.0.0.1:8080/` and enter `NERV_AUTH_TOKEN`. Operator panels remain hidden until token validation succeeds. The console provides **Dashboard**, **Investigate**, **History**, **Incidents**, and **Remediation**. Enter a question or choose a suggested prompt in Investigate, optionally target a Kubernetes resource, then select **Run Investigation**. Each submission is independent and opens the persisted investigation detail when the synchronous request returns. History contains manual investigations (including CLI), while Incidents contains alerts and detector investigations. If a request times out or loses connectivity, check History before retrying: the durable investigation may still be running. The UI keeps the token in browser `sessionStorage` for at most 30 minutes and calls only NERV HTTP APIs.

Use **Notes** on any investigation detail to record observations and follow-ups in Markdown. Notes are separate from AI findings, included in exports, and deleted with the investigation.

Ask about a pod from the CLI:

```bash
go run ./cmd/nerv ask \
  --namespace default \
  --kind pod \
  --name my-pod \
  "why is this pod restarting?"
```

The local environment uses the echo provider unless you configure cluster AI services.

## Data retention

PostgreSQL housekeeping is opt-in. Use `nerv retention status` to inspect the policy and `nerv retention run --dry-run` to preview eligible investigation data before enabling deletion. See [retention configuration and CLI usage](docs/configuration.md#data-retention).

## API

| Route | Behavior |
| --- | --- |
| `GET /healthz` | Process liveness |
| `GET /readyz` | PostgreSQL readiness |
| `POST /ask` | Run an investigation and return the finding |
| `POST /alert` | Durably accept alerts and return workflow IDs |
| `GET /investigations/filter-options` | Return source, status, namespace, and workload dropdown values |
| `GET /investigations` | List incident history with bounded pagination and filters |
| `GET /investigations/{id}` | Return incident metadata, status, finding, evidence, notifications, and operator notes |
| `POST /investigations/{id}/notes` | Add a Markdown operator note |
| `PUT / DELETE /investigations/{id}/notes/{noteID}` | Edit or delete an operator note |
| `POST/GET /investigations/{id}/remediation-proposals` | Create or list bounded remediation proposals |
| `GET /remediation-proposals/{id}` | Return proposal, evidence snapshots, deterministic projection, and diff |
| `POST /remediation-proposals/{id}/approve` | Record human approval only |
| `POST /remediation-proposals/{id}/reject` | Record human rejection only |
| `POST /remediation-proposals/{id}/execute` | Execute through configured GitOps or Kubernetes-native executor (`/submit` remains an alias) |
| `POST /remediation-proposals/{id}/refresh` | Poll and persist PR open/closed/merged state |
| `GET /` | Embedded operator UI shell (API calls still require bearer authentication) |

Request examples and response fields: [docs/api.md](docs/api.md).

Environment variables and service addresses: [docs/configuration.md](docs/configuration.md).

## Deployment

The base manifests live in `deploy/base`. `deploy/local` adds ephemeral PostgreSQL and local-only configuration.

```bash
task deploy:build
task deploy:diff
```

Before deploying to a shared cluster:

1. Build and publish the NERV image.
2. Create a dedicated PostgreSQL database and user.
3. Replace `deploy/base/secret.example.yaml` with Vault and External Secrets configuration.
4. Set the Gotify application token.
5. Confirm Agentgateway, PostgreSQL, Gotify, and OTLP service addresses.

Do not apply the example secret to a shared cluster.

## Development

```bash
task test
task vet
task docker:build
```

Project layout:

```text
cmd/nerv/             CLI and HTTP server
internal/api/         HTTP routes and authentication
internal/investigation/ DBOS workflow
internal/kubernetes/  read-only Kubernetes tools
internal/llm/         Agentgateway and echo providers
internal/notify/      Gotify client
internal/remediation/ Proposal, approval, GitOps, and Kubernetes-native execution policy
internal/githubapp/   GitHub App authentication and PR client
internal/store/       PostgreSQL records and migrations
deploy/base/          shared Kubernetes manifests
deploy/local/         disposable local cluster overlay
docs/                 architecture, API, and testing notes
```

## Guardrails

- Kubernetes access is read-only.
- Tools use `client-go`; NERV does not execute shell commands.
- Core investigation uses native Kubernetes API reads. Optional Metrics API and future MCP integrations may deepen research but are not required for baseline answers.
- Agent rounds, tool calls, tokens, time, concurrency, logs, evidence, and tool output have validated limits.
- Logs, events, status messages, and annotations are treated as untrusted input.
- Agentgateway fallback is disabled unless `NERV_LLM_FALLBACK_MODEL` is explicitly configured, and only retryable primary provider/transport failures qualify.
- GenAI telemetry records operation, tool, budget, model, finish, and token metadata—not prompts, evidence, model output, or tool payloads.
- API routes require bearer authentication when `NERV_AUTH_TOKEN` is set. Configure it for every private or shared deployment.
- Operator UI stores bearer token in per-tab `sessionStorage` with a 30-minute expiry; token is never embedded in served HTML or JavaScript.
- NERV has no public ingress in the base manifests.
- Approval changes PostgreSQL state only; explicit submission is a separate operator action.
- GitHub App is scoped to selected repositories with `contents:write`, `pull_requests:write`, and `metadata:read`.
- Submission verifies expected repository state, edits one allowlisted workload replica field, and opens a human-reviewed PR.
- NERV has no merge operation, no direct Flux mutation, no Kubernetes write RBAC, and no shell or command executor.
- Submitted PR state is polled and persisted without requiring a webhook. Post-merge Flux reconciliation and cluster-state verification remain the next remediation increment.

Gotify, PostgreSQL, and NERV share the cluster failure domain. A total cluster outage needs an external monitor and an out-of-band notification path.

## License

[MIT](LICENSE)
