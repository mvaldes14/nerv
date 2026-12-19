# Configuration

NERV loads non-secret settings from a typed, versioned YAML file. Pass `--config /etc/nerv/config.yaml` before the command, or set `NERV_CONFIG_FILE` as a compatibility fallback. Precedence is built-in defaults < YAML < non-empty legacy environment overrides. Legacy non-secret variables remain supported during migration and are deprecated; secrets stay in environment variables and YAML references them by variable name.

| Variable | Default | Purpose |
| --- | --- | --- |
| `NERV_CONFIG_FILE` | empty | Optional version-1 YAML configuration path; unset keeps environment-only behavior |
| `NERV_ADDR` | `127.0.0.1:8080` | HTTP listen address |
| `NERV_AUTH_TOKEN` | empty | Bearer token for protected API routes and operator UI data calls; set it in private/shared deployments |
| `DATABASE_URL` | required | PostgreSQL URL used by DBOS and NERV tables |
| `KUBECONFIG` | standard client-go lookup | Local Kubernetes configuration; in-cluster auth is preferred |
| `NERV_LLM_PROVIDER` | `agentgateway` | Provider label for OpenAI-compatible inference; use `echo` for local tests |
| `NERV_LLM_MODEL` | `openai/gpt-5-mini` | Primary model identifier sent to the configured LLM endpoint |
| `NERV_LLM_FALLBACK_MODEL` | empty | Optional fallback model; disabled by default and used only after retryable primary provider/transport failures |
| `NERV_LLM_ENDPOINT` | empty | OpenAI-compatible base URL; NERV appends `/v1/chat/completions` |
| `NERV_LLM_TOKEN` | empty | Optional bearer token for the configured LLM endpoint |
| `NERV_GOTIFY_URL` | empty | Gotify base URL; empty disables delivery |
| `NERV_GOTIFY_TOKEN` | empty | Gotify application token |
| `NERV_UI_URL` | empty | Public operator-console URL added as a Markdown link and Gotify notification click target |
| `NERV_NOTIFICATION_DEBOUNCE` | `2m` | Quiet period before one digest is sent for a burst of autonomous detector incidents |
| `NERV_HTTP_TIMEOUT` | `30s` | General outbound HTTP timeout |
| `NERV_REMEDIATION_EXECUTOR` | inferred | `gitops` or `kubernetes`; defaults to `gitops` when legacy GitOps variables are configured |
| `NERV_REMEDIATION_TARGETS_JSON` | empty | Generic trusted target allowlist; Kubernetes-native targets need no repository path |
| `NERV_GITOPS_REPOSITORY` | empty | Trusted `owner/repository`; required only by the `gitops` executor |
| `NERV_GITOPS_TARGETS_JSON` | empty | Legacy alias for `NERV_REMEDIATION_TARGETS_JSON` |
| `NERV_GITHUB_APP_ID` | empty | GitHub App ID; configure together with installation ID and private key |
| `NERV_GITHUB_APP_INSTALLATION_ID` | empty | Installation ID scoped to the trusted repository |
| `NERV_GITHUB_APP_PRIVATE_KEY` | empty | RSA private key PEM; secret value supplied through Vault/ESO |
| `NERV_GITHUB_BASE_BRANCH` | `main` | Base branch used for remediation pull requests |
| `NERV_GITHUB_API_URL` | `https://api.github.com` | GitHub REST API endpoint |
| `NERV_AGENT_MAX_ROUNDS` | `4` | Maximum model rounds per investigation, including final-answer validation repairs |
| `NERV_AGENT_MAX_TOOL_CALLS` | `6` | Maximum requested tool calls; rejected calls consume budget |
| `NERV_AGENT_TIMEOUT` | `75s` | Total agent-loop wall-clock budget |
| `NERV_AGENT_MAX_TOKENS` | `12000` | Aggregate known input and output token budget across rounds/fallback |
| `NERV_AGENT_FINAL_ANSWER_RESERVE_TOKENS` | `2048` | Total token headroom for synthesis. `0` disables the configured reserve; progressive discovery still leaves minimum room for compact synthesis. |
| `NERV_AGENT_TOOL_CONCURRENCY` | `2` | Maximum concurrent durable tool steps |
| `NERV_AGENT_MODEL_TIMEOUT` | `30s` | Per model-attempt timeout |
| `NERV_AGENT_TOOL_TIMEOUT` | `30s` | Per tool-execution timeout |
| `NERV_AGENT_MAX_EVIDENCE_BYTES` | `32768` | Aggregate persisted agent-tool evidence byte limit |
| `NERV_AGENT_MAX_TOOL_OUTPUT_BYTES` | `32768` | Maximum output bytes accepted from one tool |
| `NERV_AGENT_MAX_COST_USD` | `0` | Optional known-cost ceiling; zero disables cost ceiling |
| `NERV_AGENT_INPUT_PRICE_PER_MILLION_TOKENS_USD` | `0` | Input-token price used for cost accounting |
| `NERV_AGENT_OUTPUT_PRICE_PER_MILLION_TOKENS_USD` | `0` | Output-token price used for cost accounting |
| `NERV_ADMISSION_MAX_CONCURRENT` | `2` | Maximum active investigation leases shared across replicas |
| `NERV_ADMISSION_LEASE_TTL` | `10m` | Expiry for abandoned concurrency leases; must cover the agent timeout |
| `NERV_ADMISSION_ASK_PER_MINUTE` | `6` | Global fixed-window limit for HTTP and CLI operator questions |
| `NERV_ADMISSION_ALERT_PER_MINUTE` | `30` | Global fixed-window limit for external alert investigations |
| `NERV_ADMISSION_DETECTOR_PER_MINUTE` | `30` | Global fixed-window limit for autonomous detector investigations |
| `NERV_ADMISSION_DAILY_MAX_TOKENS` | `240000` | Settled token usage allowed per UTC day before new work is rejected |
| `NERV_ADMISSION_DAILY_MAX_COST_USD` | `0` | Optional settled daily cost ceiling; zero disables it and nonzero requires model prices |
| `NERV_DETECTION_ENABLED` | `false` | Run autonomous Kubernetes detection with `serve`; the base manifest enables it explicitly |
| `NERV_DETECTION_FLUX_ENABLED` | `false` | Watch Flux Kustomizations and HelmReleases for sustained current-generation `Ready=False` conditions |
| `NERV_DETECTION_PERSISTENCE` | `2m` | Time a deterministic failure must remain present before workflow acceptance |
| `NERV_DETECTION_COOLDOWN` | `30m` | Minimum interval before a recovered failure identity can open another investigation |
| `NERV_DETECTION_RESYNC` | `30s` | Informer resync interval used for persistence checks and reconnect reconciliation |
| `NERV_DETECTION_WORKERS` | `2` | Bounded detector worker count |
| `NERV_DETECTION_QUEUE_CAPACITY` | `512` | Maximum queued resource reconciliations; later resync recovers dropped events |
| `NERV_DETECTION_RESTART_THRESHOLD` | `3` | Unexpected container restart count that qualifies as a failure condition |
| `NERV_DETECTION_RESTART_WINDOW` | `10m` | Only count an unexpected restart when its latest termination finished within this window |
| `NERV_DETECTION_NAMESPACES` | empty (all) | Comma-separated namespace allowlist; the base manifest starts with `nerv` only |
| `NERV_DETECTION_MAINTENANCE_ANNOTATION` | `nerv.io/maintenance` | Resource annotation that suppresses detection when set to `true` or present with an empty value |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | empty | OTLP gRPC URL; empty disables HTTP, service, and GenAI trace/metric export |
| `OTEL_EXPORTER_OTLP_INSECURE` | `true` | Use plaintext OTLP gRPC |

### YAML example

[`config.example.yaml`](../config.example.yaml) contains complete version-1 schema with defaults for server, database, LLM, agent, admission, retention, detection, notifications, remediation, telemetry, and MCP settings.

```sh
nerv --config /etc/nerv/config.yaml serve
nerv --config /etc/nerv/config.yaml ask "why is deployment unhealthy?"
```

`NERV_CONFIG_FILE` remains supported when `--config` is omitted. Command-line path takes precedence. Unknown keys, duplicate keys, multiple YAML documents, unsupported versions, invalid values, and unresolved required secret references fail startup. Missing MCP credentials only disable the affected optional catalog. Explicit `0`, `false`, and empty lists are retained as supplied, then validated against the same runtime constraints as legacy values.

Secret values are never accepted inline. `database.url_env`, `notifications.gotify_token_env`, and each MCP server's `auth.token_env` name environment variables holding secret values. `llm.auth.token_env` may be used when the LLM endpoint requires a bearer token; omit it when authentication is not needed. The GitHub App private key, API auth token, and other secret credentials remain environment-supplied. Non-secret GitHub App ID and installation ID can be configured under `remediation.github_app` or kept in legacy environment variables. Loading YAML does not set, unset, or rewrite process environment variables.

For each LLM connection setting, a nonempty `NERV_LLM_ENDPOINT` or `NERV_LLM_TOKEN` takes precedence over its legacy alias (`NERV_AGENTGATEWAY_URL` or `NERV_AGENTGATEWAY_TOKEN`), which takes precedence over YAML (`llm.endpoint` or `llm.auth.token_env`). Existing Agentgateway deployments can retain their old settings. When switching endpoints, review token variables too so credentials from the previous endpoint do not carry over.

For compatibility with the initial YAML loader, `notification.debounce` and `http.timeout` remain accepted aliases. New files should use `notifications.debounce` and `server.http_timeout`.

### Optional MCP tools

MCP is off unless `mcp.enabled: true` is set. Existing server definitions do not activate on upgrade. For route checks, rollout, and interpreting discovery logs, see the [MCP operator runbook](mcp-operations.md). Example (replace route, tool and secret reference with reviewed values):

```yaml
mcp:
  enabled: true
  servers:
    observability:
      transport: streamable_http
      url: https://gateway.example.net/mcp/observability
      revision: read-only-v1
      auth:
        token_env: NERV_OBSERVABILITY_MCP_TOKEN
      tools:
        allow: [query_metrics]
      timeout: 5s
      max_output_bytes: 8192
```

- Configure up to four servers, each with a non-empty list of exact tool names. The allowlist length is the tool-count ceiling for that server. Namespaces use 1–24 lowercase letters/digits and begin with a letter. Tool names use ASCII letters, digits, underscores or hyphens and must fit the 64-character alias `ext_<namespace>_<name>`. Use only trusted endpoints and server-enforced read-only credentials; allowlisting a name does not make its backend read-only.
- Use HTTPS URLs by default. URLs cannot contain userinfo, a query, or a fragment. MCP credentials are separate from inference credentials. Omit `auth.token_env` only for a backend that does not require a token. Bump the non-secret `revision` when the backend identity, permission scope or tool semantics change without a route/config change. Rotate token values without changing revision when permission scope is unchanged.
- For a trusted development network, set `insecure: true` on the individual server and give it an `http://` URL (for example, `http://signoz-mcp.observability.svc.cluster.local:8080/mcp`). Omit `auth` for HTTP: NERV rejects bearer credentials on plain HTTP. Tool arguments, results, and MCP session IDs travel in plaintext. The flag does not disable HTTPS certificate verification, enable MCP by itself, or change redirect handling.
- `timeout` (whole seconds) and `max_output_bytes` (minimum 256) can lower the global limits; omit them to inherit (zero bytes also inherits). The byte limit covers tool responses including protocol framing and the retained evidence envelope.
- Compatible servers negotiate MCP `2025-06-18` and serve Streamable HTTP POST (JSON or SSE). NERV compiles original input schemas as JSON Schema 2020-12 with external loading disabled. Only a bounded projection reaches the model. Objects must declare `properties`; NERV closes them to undeclared keys even if the upstream does not. Type arrays may combine distinct non-object types, except overlapping integer and number branches. `anyOf` and `oneOf` with distinct bare primitive types normalize to the same type arrays; arbitrary branches, references, and unknown constraints still fail closed. Supported bounds include integer ranges, string lengths, and array lengths. String enums are enforced, and scalar defaults are not injected. The registry validates against the original schema and NERV's closed argument policy before dispatch. NERV omits optional `searchContext` telemetry rather than forwarding the original request. Tool descriptions and schemas are capped at 2 KiB and 16 KiB respectively.
- NERV scans up to 32 pages and 4 MiB of combined `tools/list` response bytes per refresh, with no per-page tool-count cap. Only exact allowlist matches with supported schemas enter the model catalog. A refresh that exceeds its byte, page, or time budget does not publish a partial catalog.
- Discovery is asynchronous. A cold-start investigation (including a one-shot `nerv ask`) may see only native tools. Prefer the running server for requests that need MCP. Missing credentials, unreachable endpoints and failed discovery never block native investigations. No manifests enable MCP.
- For discovery troubleshooting, look for `MCP catalog unavailable` with `stage` and `reason` in NERV logs. HTTP failures include `http_status`; catalog limits include `page` and `limit`. `MCP catalog ready` and `MCP catalog has no usable tools` report counts, including missing allowlist names and rejected definitions, rather than private tool metadata. Discovery logs do not include endpoints, tokens, session IDs, cursors, or response bodies.

`get_resource_utilization` uses the optional `metrics.k8s.io/v1beta1` Pod Metrics API. `get_node_metrics` and `list_node_metrics` use the Node Metrics API for exact-node details and cluster-wide rankings, respectively. Base manifests grant read-only `get`/`list` on `pods` and `nodes` in that API group. On custom RBAC, grant these verbs explicitly; node metrics and inventory are cluster-scoped. If Metrics API is absent or denied, native node status and inventory, workload discovery, events, logs, and health tools continue working. See [node observability](node-observability.md) for sample semantics and deferred telemetry.

Agent and admission limits must be positive and within built-in safety caps. Startup fails on invalid values. Configure both price variables together; configuring a per-investigation or daily cost ceiling without both prices also fails startup. When prices are absent, token limits still apply and findings report cost accounting as `unknown_disabled` rather than inventing a cost.

## Data retention

```yaml
retention:
  enabled: false
  interval: 24h
  investigations: 90d
  batch_size: 100
```

Retention is YAML-only and disabled by default, including on upgrades. The interval must be positive; the investigation age must be nonnegative. Use Go duration syntax (e.g. `24h`, `1h30m`) or a standalone day duration (e.g. `90d` or `1.5d`, where a day is 24 hours). Set `investigations: 0` to disable investigation cleanup. Batch size is 1–1000 investigations per transaction. All values are validated even when disabled and appear in effective settings.

`serve` starts the first pass after one interval and waits a full interval after each pass, including failures. Scheduled and manual runs share a PostgreSQL session advisory lock (use a direct or session-pooled connection). An interrupted run rolls back its uncommitted batch; earlier batches stay committed. The next pass can safely retry. The database records the time of the last fully successful destructive pass.

Age is measured from the incident's last status update, not its creation. Only completed, inconclusive, or failed investigations with a settled DBOS workflow (`SUCCESS` or `ERROR`) can expire. Missing workflow state, resumable workflows (including cancelled or recovery-exhausted workflows), unreleased admission leases, active correlations or cooldowns, pending notification delivery and **all** remediation proposals protect investigations. Current UTC day findings are retained until admission budget accounting no longer needs them. When an investigation expires, its findings, evidence, delivery attempts, expired correlations, and released leases are deleted. Pending batches protect their leader and items. A terminal batch leader stays until all other items have expired and been removed; the leader may become eligible on a later pass. Expired items can be removed without deleting delivery state belonging to retained investigations.

Operator notes are deleted with their investigation and counted in retention reports. Adding or editing a note does not reset the investigation’s retention age.

Links to deleted investigations will no longer resolve. DBOS v1.8.0 has a supported `DeleteWorkflows` API, but it removes checkpoints and workflow IDs, which would remove existing deduplication guarantees. NERV does not prune DBOS data; DBOS storage and retained remediation audit data can still grow.

### Retention CLI

Run against a database already initialized by the current NERV version:

```sh
nerv --config /etc/nerv/config.yaml retention status
nerv --config /etc/nerv/config.yaml retention run --dry-run
nerv --config /etc/nerv/config.yaml retention run
```

`status` reports the effective policy, cutoff, last successful run, and DBOS cleanup availability. It does not evaluate eligibility; uncomputed counts are `null`. `run --dry-run` counts currently eligible investigations, their associated rows, and aged investigations skipped by their first protection reason. It uses a read-only snapshot and does not migrate the database or launch DBOS. Preview and status work with retention disabled; destructive runs require `retention.enabled: true`. A busy run exits nonzero without waiting. If a batch fails, the CLI prints any earlier committed counts and exits nonzero.

Each execution logs aggregate results without investigation data. With OTLP configured, `nerv.retention.executions` and `nerv.retention.duration` are labeled by mode and outcome; `nerv.retention.deleted` counts committed records by category, `nerv.retention.protected` counts skips by reason and mode, and `nerv.retention.last_success` reports Unix seconds.

## Remediation executor configuration

Target IDs must be unique and resources are limited to exact `apps/v1` `Deployment` and `StatefulSet` identities. Requests select only configured `target_id`; repository, path, resource identity, raw patches, commands, URLs, and caller-rendered diffs are never accepted. Approval changes PostgreSQL state only. Execution remains a separate explicit operator action.

### GitOps executor

```bash
NERV_REMEDIATION_EXECUTOR=gitops
NERV_GITOPS_REPOSITORY=mvaldes14/k8s-apps
NERV_REMEDIATION_TARGETS_JSON='[{"id":"checkout","path":"apps/checkout/deployment.yaml","resource":{"api_version":"apps/v1","kind":"Deployment","namespace":"apps","name":"checkout"}}]'
NERV_GITHUB_APP_ID=5905005
NERV_GITHUB_APP_INSTALLATION_ID=185399975
NERV_GITHUB_APP_PRIVATE_KEY='-----BEGIN RSA PRIVATE KEY-----...'
NERV_GITHUB_BASE_BRANCH=main
```

GitOps paths must be clean relative `.yaml` or `.yml` paths. Execution verifies repository state, creates a deterministic branch, changes only the allowlisted resource's `spec.replicas`, commits, and opens a pull request. NERV cannot merge it and Kubernetes RBAC remains read-only.

### Kubernetes-native executor

```bash
NERV_REMEDIATION_EXECUTOR=kubernetes
NERV_REMEDIATION_TARGETS_JSON='[{"id":"checkout","resource":{"api_version":"apps/v1","kind":"Deployment","namespace":"apps","name":"checkout"}}]'
```

Kubernetes-native execution supports `set_workload_replicas/v1` and `restart_workload/v1`. Scaling checks live replicas against `expected_state`, dry-runs, updates only the workload `/scale` subresource, and waits for readiness. Rolling restart checks expected replicas, dry-runs a Pod-template annotation update, and verifies the new rollout. Execution reference and verification outcome are persisted. Use namespace-scoped Roles granting only `get` and `update` on `deployments/scale` and `statefulsets/scale`; keep workload identities restricted by configuration.

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: nerv-remediation
  namespace: apps
rules:
  - apiGroups: ["apps"]
    resources: ["deployments", "statefulsets"]
    resourceNames: ["checkout"]
    verbs: ["get", "update"]
  - apiGroups: ["apps"]
    resources: ["deployments/scale", "statefulsets/scale"]
    resourceNames: ["checkout"]
    verbs: ["get", "update"]
```

Bind this Role only to the NERV ServiceAccount used by a Kubernetes-native installation. Do not use this mode for resources managed by Flux, Argo CD, or another reconciler because it may revert the direct change.

## Durable admission behavior

PostgreSQL serializes admission decisions across replicas. Per-source rate windows, expiring concurrency leases, and settled UTC-day token/cost usage bound new investigations. Duplicate requests resolving to an existing workflow do not consume another rate-limit unit or concurrency lease. Abandoned leases expire after `NERV_ADMISSION_LEASE_TTL`; successfully completed workflows release immediately.

HTTP `/ask` and `/alert` return `429 Too Many Requests` with `Retry-After` when admission is denied. Autonomous detector acceptance failures remain retryable through informer resync. Daily checks use completed finding budgets, so bounded in-flight work can overshoot the configured daily ceiling by at most the global concurrency limit multiplied by the per-investigation budget.

Operational metrics include `nerv.admission.requests`, `nerv.admission.active`, `nerv.admission.daily_tokens`, `nerv.admission.daily_cost`, `nerv.detector.queue.depth`, `nerv.detector.queue.dropped`, and `nerv.detector.queue.wait_time`.

## Autonomous detection behavior

`serve` starts shared informers for Pods, Deployments, StatefulSets, and DaemonSets when detection is explicitly enabled. Initial informer lists reconcile resources that were unhealthy before NERV started. Periodic resyncs re-evaluate persistence without relying on Kubernetes Events and recover state after watch reconnects. Set `NERV_DETECTION_NAMESPACES` before enabling detection in a shared cluster; an empty value watches every namespace.

A condition must remain continuously present for `NERV_DETECTION_PERSISTENCE`. Recovery before that threshold clears it. Flux detection evaluates only current-generation `Ready=False` conditions, skips suspended or maintenance-annotated objects, and suppresses propagated `DependencyNotReady` failures so the upstream reconciliation failure owns the investigation. One active condition opens one workflow; repeated updates and relists are suppressed. Completed incident correlations remain in cooldown for `NERV_DETECTION_COOLDOWN` before they can resolve to a new incident. NERV and recognized external alerts use the same stable PostgreSQL correlation key, so overlapping intake returns the existing DBOS workflow even across watcher restarts.

Repeated restart detection ignores historical restart counts unless the latest unexpected termination occurred inside `NERV_DETECTION_RESTART_WINDOW`. This prevents a rollout or old node disruption from opening incidents indefinitely.

When `NERV_UI_URL` is set, per-incident Gotify messages and click targets deep-link to that incident in the operator console. Debounced detector digests link to the Incidents tab. Autonomous detector findings keep separate incident records, but Gotify delivery uses a sliding `NERV_NOTIFICATION_DEBOUNCE` quiet period. Related findings arriving during that period extend the deadline and produce one cluster-level digest instead of one notification per workload. Operator questions do not send Gotify notifications; external alerts remain immediate.

Set the configured maintenance annotation on a Pod or workload to suppress autonomous detection for that resource. Detection resumes after annotation removal and persistence threshold elapses. NERV only reads annotations; it never creates or changes them.

## Operator UI authentication

The embedded UI is available at `/`. Its static shell can load without credentials, but incident reads and `/ask` submissions call protected NERV APIs. The operator enters `NERV_AUTH_TOKEN` in the browser; the UI stores it only in per-tab `sessionStorage` with a 30-minute expiry and sends it as a bearer token. NERV does not render the token into HTML or JavaScript. Keep the service private and set `NERV_AUTH_TOKEN` outside isolated local development.

## Local host configuration

`.env.example` uses the echo provider and local Docker PostgreSQL:

```bash
cp .env.example .env
set -a; source .env; set +a
```

## Kubernetes secrets

The base includes `deploy/base/secret.example.yaml` so Kustomize can render without external dependencies. Its values are placeholders.

For a shared cluster, remove that resource from the production overlay and create `nerv-secrets` with External Secrets or another secret controller. Required secret keys:

```text
NERV_AUTH_TOKEN
DATABASE_URL
NERV_GOTIFY_TOKEN
```

`NERV_LLM_TOKEN` is optional when the LLM endpoint does not authenticate callers.

## Current homelab service addresses

The base ConfigMap uses these internal services:

```text
http://agentgateway-proxy.agentgateway.svc.cluster.local
http://gotify-svc.gotify.svc.cluster.local
postgres.chi.svc.cluster.local:5432
signoz-signoz-helm-otel-collector.signoz.svc.cluster.local:4317
```

A different cluster should patch these values instead of editing application code.

## Telemetry content policy

NERV pins emitted telemetry to OpenTelemetry semantic conventions `1.37.0`. It exports traces plus the `gen_ai.client.token.usage` histogram, with `gen_ai.token.type=input|output`, through the configured OTLP gRPC endpoint.

NERV emits GenAI operation metadata such as model names, token counts, finish reasons, and errors. Content capture is disabled in code: it does not export prompts, Kubernetes evidence, model responses, system instructions, or tool arguments/results. Any future content capture requires an explicit security review, opt-in configuration, redaction, and size limits before export.

## Configuration migration

1. Copy [`config.example.yaml`](../config.example.yaml) and set environment references for secrets (`DATABASE_URL`, `NERV_AUTH_TOKEN`, provider/notification tokens, and GitHub App private key where used).
2. Move non-secret values from legacy variables into their YAML sections. Keep secret values outside YAML; set referenced environment variables or mount them as environment variables from Kubernetes Secrets.
3. Start NERV with `--config /etc/nerv/config.yaml`. For deployments that cannot change arguments yet, set `NERV_CONFIG_FILE`.
4. Compare effective settings in the read-only dashboard. Keys now use YAML paths such as `agent.max_rounds` and `detection.enabled`; configured credentials and secret-bearing URLs are shown only as configured/not configured.
5. Remove migrated non-secret variables from deployment manifests after rollout. During the compatibility period, any non-empty legacy variable overrides the corresponding YAML property. YAML defaults apply when legacy variable is unset or empty. Secret environment variables are not deprecated. Legacy non-secret variables remain available until a breaking removal is announced in upgrade notes; this release does not remove them.

There is no automatic conversion tool and no live reload. The baseline Kubernetes manifests in `deploy/base` and its local/homelab profiles package `config.yaml` through a Kustomize ConfigMap generator. Its content hash updates the Deployment's ConfigMap reference and triggers a controlled rollout when configuration changes. A rollback must restore the Deployment and its matching ConfigMap together as one Git revision; do not roll back either resource alone. Revert the manifest/configuration revision in Git and reconcile so the prior hash-named ConfigMap and Deployment reference are restored together. No database migration is involved.

## Upgrade notes

Decision Gateway and quality-review integration are removed. Delete these obsolete environment variables from manifests, Secret/ConfigMap resources, Helm values, and external secret definitions: `NERV_DECISION_GATEWAY_URL`, `NERV_DECISION_GATEWAY_TOKEN`, `NERV_DECISION_NAME`, `NERV_DECISION_VERSION`, `NERV_QUALITY_DECISION_NAME`, and `NERV_QUALITY_DECISION_VERSION`. NERV ignores these variables if they remain set, but they have no effect and should be removed. All accepted requests now use local `investigate` policy; remove Decision Gateway service addresses and contracts from deployment automation. The OpenAI-compatible Chat Completions endpoint remains the LLM provider interface.

No database schema migration is required. Existing investigation findings, including historical decision and quality-review metadata, remain readable. DBOS continues to use the existing `decision-gateway` checkpoint name, so recovered workflows reuse recorded decision outputs rather than calling a removed service. Drain in-flight workflows before upgrading when outstanding quality-review steps may still be running; those optional external reviews are no longer performed.
