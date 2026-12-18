# NERV repository instructions

NERV is a Go service for durable Kubernetes investigations. Operator questions, Alertmanager webhooks, and Kubernetes detections use the same DBOS workflow. PostgreSQL stores workflow checkpoints and investigation records. Agentgateway serves model inference; NERV owns tool authorization and execution.

## Where to work

- `cmd/nerv`: server and CLI entry points; dependency wiring.
- `internal/investigation`: investigation lifecycle, tool registry, budgets, and evidence validation.
- `internal/kubernetes` and `internal/detection`: Kubernetes read tools and failure detection.
- `internal/store`: PostgreSQL persistence and retention. `internal/api`: HTTP handlers and embedded operator console.
- `internal/remediation`: separate human-approved execution. `internal/config`: versioned YAML and legacy environment overrides.
- `evals`: offline investigation fixtures. `deploy`: Kustomize manifests.

## Development and verification

- Run `task test` for Go tests, `task evals` for offline investigation fixtures, and `task vet` for static checks. These run in Docker. Do not run tests in Kubernetes.
- Use disposable Docker PostgreSQL based on `compose.postgres.yml` for DBOS integration tests and database smoke tests. Set `NERV_TEST_DBOS_DATABASE_URL` for DBOS replay tests and verify they ran rather than skipped.
- Use Kubernetes only for manifest rendering, diffing, and explicitly approved apply checks during deploy work. Live evaluations are opt-in: they call a model endpoint and may incur cost.
- Keep changes scoped. Preserve unrelated staged and unstaged work. Do not commit, push, or deploy without authorization.

## Architecture and safety boundaries

- Keep one bounded, model-driven investigation loop. Do not add deterministic question classifiers or tool selection. Validate tool arguments and evidence locally; treat Kubernetes text, model output, and tool results as untrusted.
- Preserve native Kubernetes tool names, schema order, and native-only model request behavior. Keep read-only tools behind Kubernetes RBAC and the approved tool registry.
- Treat DBOS workflow names, step names and order, and checkpoint formats as compatibility contracts. Resolve pending tool bindings inside the durable step so completed results still replay. Test interrupted workflow recovery when changing those contracts.
- Keep remediation outside the model tool registry. It requires a trusted target, explicit human approval, and a separate execution request.
- Keep MCP optional and disabled by default. No direct SigNoz or ClickHouse datastore access: alerts arrive through webhooks; additional observability queries belong behind approved read-only MCP tools.
- Keep NERV private: no public ingress, NodePort, or Cloudflare Tunnel. Keep credentials out of YAML, workflow snapshots, and telemetry.

## Execution and Delivery
- Assigning an implementation task authorizes its delivery
  through a draft PR by default.
- Do not stop at implemented, staged, committed, or pushed.
  These are intermediate states, not completed deliverables.
- Continue through verification, commit, push, PR creation,
  and task-result reporting without routine approval.
- Repair verification failures within scope before escalating.
- Local-only execution must be explicitly requested.
- Never merge, deploy, or enable auto-merge without approval.

## References

- [Architecture and MCP milestones](docs/architecture.md)
- [Configuration](docs/configuration.md) and [example YAML](config.example.yaml)
- [HTTP API and operator console](docs/api.md)
- [Local Kubernetes manifest checks](docs/local-kubernetes.md)
- [Original repository notes](agent.md)
