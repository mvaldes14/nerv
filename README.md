<p align="center">
  <img src="assets/nerv-logo.svg" alt="NERV, Kubernetes incident investigation agent" width="820">
</p>

<p align="center">
  Durable incident investigation for Kubernetes.
</p>

NERV investigates Kubernetes failures from inside your cluster. Ask a question in the console or CLI, send an Alertmanager webhook, or let NERV detect sustained Pod, workload, and optional Flux reconciliation failures.

## Investigate a rollout

> Why is checkout restarting after the rollout?

In this example, NERV compares the new Deployment revision with the previous one and checks the failed containers’ logs. Both pods report a missing environment variable. The finding identifies the missing Secret reference and suggests how to verify the fix.

![Investigation with the checkout diagnosis, recommended action, and export controls](assets/history.png)

The screenshots use sample data. To try your own investigation, open **Investigate** and optionally specify a namespace, resource kind, and name. **History** keeps manual questions, including CLI requests. **Incidents** collects alerts and detector investigations.

<details>
<summary>See the investigation form</summary>

![Investigate tab with a question about the checkout rollout](assets/investigate.png)

</details>

Add Markdown **Notes** to keep operator observations separate from the model’s findings. Export the record as Markdown with Obsidian frontmatter or as JSON. Incomplete investigations are marked as partial.

## Monitor usage

Check **Dashboard** for the remaining UTC daily token budget, active investigations, and effective configuration. Activity counts cover retained history. Model and tool rankings cover seven UTC calendar days. Tool token estimates reflect retained evidence size, so use the model table for recorded token totals.

![Dashboard showing daily token consumption, investigation activity, and model usage](assets/dashboard.png)

## How it works

DBOS checkpoints model rounds and tool executions in PostgreSQL so investigations can resume after a restart. Go validates read-only tool calls and enforces execution budgets. NERV stores findings and supporting evidence and can send Gotify notifications.

Overlapping alerts and detector events can share an active incident when they identify the same failure. A completed investigation means NERV finished its analysis. Check the workload to confirm recovery.

**Remediation requires human approval.** Choose **Suggest GitOps fix** on a completed investigation or paste its ID into **Remediation**. NERV checks matching Git manifests and asks the model whether the evidence supports changing replicas. It can decline. Review the pending proposal and diff, then approve and execute in separate steps. The GitOps executor opens a pull request. The optional Kubernetes executor supports scaling and rolling restarts with dedicated RBAC and is disabled by default.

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

Open `http://127.0.0.1:8080/` and enter `NERV_AUTH_TOKEN`. Operator panels remain hidden until token validation succeeds. The UI keeps the token in browser `sessionStorage` for at most 30 minutes. If a request times out, check **History** before retrying. The workflow may still be running.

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
| `GET /api/stats` | Read usage, activity, and effective configuration |
| `POST /ask` | Run an investigation and return the finding |
| `POST /alert` | Durably accept alerts and return workflow IDs |
| `GET /investigations/filter-options` | Return source, status, namespace, and workload dropdown values |
| `GET /investigations` | List incident history with bounded pagination and filters |
| `GET /investigations/{id}` | Return incident metadata, status, finding, evidence, notifications, and operator notes |
| `GET /investigations/{id}/export?format=markdown` | Download a snapshot. Use `format=json` for JSON |
| `POST /investigations/{id}/cancel` | Stop a running investigation and release its admission lease |
| `POST /investigations/{id}/notes` | Add a Markdown operator note |
| `PUT / DELETE /investigations/{id}/notes/{noteID}` | Edit or delete an operator note |
| `POST /investigations/{id}/remediation-review` | Request a pending GitOps replica proposal or a reason to abstain |
| `POST/GET /investigations/{id}/remediation-proposals` | Create or list bounded remediation proposals |
| `GET /remediation-proposals/{id}` | Return proposal, evidence snapshots, deterministic projection, and diff |
| `POST /remediation-proposals/{id}/approve` | Record human approval only |
| `POST /remediation-proposals/{id}/reject` | Record human rejection only |
| `POST /remediation-proposals/{id}/execute` | Execute through configured GitOps or Kubernetes-native executor (`/submit` remains an alias) |
| `POST /remediation-proposals/{id}/refresh` | Poll and persist PR open/closed/merged state |
| `GET /` | Embedded operator UI shell (API calls still require bearer authentication) |

Request examples and response fields: [docs/api.md](docs/api.md).

Environment variables and service addresses: [docs/configuration.md](docs/configuration.md). For optional MCP onboarding and troubleshooting, see the [MCP operator runbook](docs/mcp-operations.md).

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
internal/llm/         OpenAI-compatible and echo providers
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
- Core investigation uses native Kubernetes API reads. Optional Metrics API and MCP tools can add evidence but are not required for baseline answers.
- Agent rounds, tool calls, tokens, time, concurrency, logs, evidence, and tool output have validated limits.
- Logs, events, status messages, and annotations are treated as untrusted input.
- LLM fallback is disabled unless `NERV_LLM_FALLBACK_MODEL` is explicitly configured, and only retryable primary provider/transport failures qualify.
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
