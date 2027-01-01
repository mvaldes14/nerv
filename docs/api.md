# HTTP API

NERV serves JSON over HTTP and can download investigation exports as Markdown. All data routes require a bearer token when `NERV_AUTH_TOKEN` is set. `/healthz`, `/readyz`, and the static `/` UI shell do not require credentials; every API call made by the UI uses the bearer token.

```http
Authorization: Bearer <token>
Content-Type: application/json
```

## Health

### `GET /healthz`

Returns `200` while the process is running.

```json
{"status":"ok"}
```

### `GET /readyz`

Checks PostgreSQL with a two-second timeout. It returns `503` when PostgreSQL cannot be reached.

```json
{"status":"ready"}
```

## Ask

### `POST /ask`

Starts an investigation and waits for finding. Server wait timeout is agent budget plus 15 seconds (90 seconds with defaults).

```json
{
  "question": "why is this pod restarting?",
  "idempotency_key": "optional-caller-key",
  "target": {
    "namespace": "apps",
    "kind": "pod",
    "name": "checkout-abc",
    "container": "checkout"
  }
}
```

Only `question` is required; it is limited to 4,000 characters, and target fields are limited to 253 characters. Without a target, bounded agent loop can discover relevant workloads with approved all-namespace or namespace-scoped list tools. All supported request sources use local `investigate` policy with provider `nerv.local`. CLI `ask` command uses same policy.

```bash
curl -sS http://127.0.0.1:8080/ask \
  -H 'Authorization: Bearer dev-token' \
  -H 'Content-Type: application/json' \
  -d '{
    "question":"why is this pod restarting?",
    "target":{"namespace":"apps","kind":"pod","name":"checkout-abc"}
  }' | jq
```

Example response:

```json
{
  "id": "3a0cc572-879d-4c5d-b53f-9e84a75b8450",
  "workflow_id": "incident-3a0cc572-879d-4c5d-b53f-9e84a75b8450",
  "question": "why is this pod restarting?",
  "answer": "...",
  "evidence": [
    {"source":"kubernetes.describe","summary":"..."},
    {"source":"kubernetes.events","summary":"..."}
  ],
  "decision": {
    "action": "investigate",
    "reason": "explicit operator investigation request",
    "provider": "nerv.local"
  },
  "confidence": "high",
  "uncertainty": [],
  "recommended_action": "Continue monitoring Vault readiness.",
  "tools_used": ["list_workloads", "describe_resource"],
  "budget": {
    "max_rounds": 4,
    "rounds_used": 3,
    "max_tool_calls": 6,
    "tool_calls_used": 2,
    "max_tokens": 12000,
    "total_tokens": 1840,
    "cost_accounting": "unknown_disabled"
  },
  "provider": "agentgateway",
  "model": "openai/gpt-5-mini",
  "created_at": "2026-10-30T22:52:25Z"
}
```

## Alert intake

### `POST /alert`

Accepts an Alertmanager-compatible webhook. NERV starts one workflow for each item in `alerts` and returns `202` after DBOS accepts them.

```bash
curl -sS http://127.0.0.1:8080/alert \
  -H 'Authorization: Bearer dev-token' \
  -H 'Content-Type: application/json' \
  --data-binary @testdata/signoz-alert.sample.json | jq
```

Example response:

```json
{
  "status": "accepted",
  "receiver": "nerv",
  "investigations": [
    {
      "id": "8f76c07a5f2bd8f824dd6c13d5d0c451",
      "workflow_id": "incident-8f76c07a5f2bd8f824dd6c13d5d0c451",
      "status": "accepted"
    }
  ]
}
```

NERV derives the incident ID from the alert fingerprint. Replaying the same fingerprint returns the existing workflow. Alert and autonomous `kubernetes.detector` requests use local `investigate` policy.

## Investigation listings

### `GET /investigations/filter-options`

Returns known and persisted values for `sources`, `statuses`, `namespaces`, and `workloads`. Operator UI uses these values for dropdown filters.

### `GET /investigations`

Returns incidents newest first. `limit` defaults to 50 and is capped at 100. `offset` is capped at 10000. Optional exact-match filters are `source`, `status`, `namespace`, and `workload` (target name). Use `category=manual` for `http.ask` and `cli` sources or `category=operational` for all other sources. Category and exact-match filters combine; omit category to list across all sources. List entries include `confidence` when a stored finding has it. Statuses include `running`, `completed`, `inconclusive`, and `failed`; `inconclusive` means bounded execution ended without an accepted grounded finding.

```bash
curl -sS 'http://127.0.0.1:8080/investigations?limit=25&status=completed&namespace=apps' \
  -H 'Authorization: Bearer dev-token' | jq
```

```json
{
  "items": [
    {
      "id": "8f76c07a5f2bd8f824dd6c13d5d0c451",
      "workflow_id": "incident-8f76c07a5f2bd8f824dd6c13d5d0c451",
      "source": "kubernetes.detector",
      "question": "Investigate autonomous Kubernetes failure...",
      "status": "completed",
      "target": {"namespace":"apps","kind":"deployment","name":"checkout"},
      "created_at": "2026-10-30T22:52:25Z",
      "updated_at": "2026-10-30T22:52:32Z"
    }
  ],
  "limit": 25,
  "offset": 0,
  "has_more": false
}
```

Autonomous detections, alerts, and operator questions share this endpoint and the same detail flow.

## Investigation lookup

### `GET /investigations/{id}`

Returns product status and persisted finding. Historical findings may retain policy actions and provider metadata from removed integrations.

```bash
curl -sS http://127.0.0.1:8080/investigations/<incident-id> \
  -H 'Authorization: Bearer dev-token' | jq
```

```json
{
  "incident": {
    "id": "8f76c07a5f2bd8f824dd6c13d5d0c451",
    "source": "http.alert",
    "status": "completed",
    "question": "p95 latency exceeded threshold",
    "created_at": "2026-10-30T22:52:25Z",
    "updated_at": "2026-10-30T22:52:32Z"
  },
  "status": "completed",
  "finding": {
    "id": "8f76c07a5f2bd8f824dd6c13d5d0c451",
    "workflow_id": "incident-8f76c07a5f2bd8f824dd6c13d5d0c451",
    "question": "p95 latency exceeded threshold",
    "answer": "Investigation suppressed by policy.\nReason: disposition=duplicate urgency=immediate\nDecision provider: laya\nDecision request ID: req-1\nPolicy decision metadata does not identify or link an existing incident.",
    "evidence": [],
    "decision": {
      "action":"suppress",
      "reason":"disposition=duplicate urgency=immediate",
      "provider":"laya",
      "request_id":"req-1"
    },
    "confidence": "unknown",
    "provider": "laya",
    "model": "",
    "created_at": "2026-10-30T22:52:25Z"
  },
  "evidence": [{"source":"kubernetes.events","summary":"..."}],
  "notifications": [{"sink":"gotify","status":"sent","attempted_at":"2026-10-30T22:52:32Z"}]
}
```

Evidence/tool output is returned separately from finding and is explicitly executed evidence, not suggested follow-up. `confidence`, `uncertainty`, `recommended_action`, `tools_used`, and `budget` expose structured result and accounting. Older persisted findings may contain `budget.initial_tool`, `tool_route_provider`, and `tool_route_request_id`; new executions do not use external first-tool routing. `budget.model_finish_reason` records the provider's final completion reason; validation and truncation counters expose rejected responses; `budget.stop_reason` is present when the loop ends on a limit or repeated no-progress response. Cost accounting is `unknown_disabled` unless both configured prices are available. Decision metadata remains backward-compatible under `finding.decision`: `action`, `reason`, `review_required`, `provider`, and `request_id` are present when available.

Historical findings with `decision.action` values such as `suppress`, `escalate`, or `research` remain readable with their original metadata. Current requests always use local `investigate` policy; new external classifications and quality reviews are not performed.

### `GET /investigations/{id}/export?format=markdown|json`

Downloads a read-only snapshot of the persisted investigation. Both formats include the original question, target, status and UTC timestamps, findings, evidence and sources, execution metadata, and separate operator notes. `completed_at` is `null` while running; for terminal records it is the persisted status transition time. Running, inconclusive, and failed investigations, or records with no finding, are flagged as partial. The filename uses the investigation's UTC creation date and ID.

Markdown starts with YAML frontmatter for Obsidian and other note tools. It includes the note name and type, investigation ID, status, source, partial flag, and recorded UTC timestamps. Workload target and finding properties are included when available. The same core details remain readable in the Markdown body for viewers that ignore frontmatter. JSON is unchanged.

Execution metadata includes the successful tool list and budget fields when recorded. It does not infer attempted tools, per-evidence diagnostics, or counters missing from older records. JSON uses `null` for an unrecorded successful tool list.

The existing bearer auth applies. Export content excludes raw configuration, request metadata, and notifications, and redacts recognized credentials in persisted content. Review before sharing externally. Markdown is also available through **Copy as Markdown** on the investigation detail page.

```bash
curl -fsS -OJ 'http://127.0.0.1:8080/investigations/<incident-id>/export?format=markdown' \
  -H 'Authorization: Bearer dev-token'
```

### `POST /investigations/{id}/cancel`

Cancels a running DBOS workflow, marks the incident `failed`, releases its admission lease, and applies the configured detector cooldown. If DBOS already records the workflow as `ERROR`, `CANCELLED`, or recovery-exhausted, the endpoint repairs stale NERV state without attempting another cancellation. Completed or already-failed incidents return `409 Conflict`.

```bash
curl -sS -X POST http://127.0.0.1:8080/investigations/<incident-id>/cancel \
  -H 'Authorization: Bearer dev-token' | jq
```

This operator action is bearer-protected and available through the incident detail view only while persisted incident status is `running`.

## Investigation operator notes

`GET /investigations/{id}` includes a `notes` array ordered by creation time. Notes are separate from `finding`. Each note has `id`, original `markdown`, safely rendered `html`, `created_at`, and `edited_at` (`null` until first edited). Raw HTML and images are not rendered, and links are limited to HTTP(S) and mailto. Investigation exports include the operator notes separately from the AI finding.

All note routes use the existing bearer authentication:

| Route | Request | Success |
| --- | --- | --- |
| `POST /investigations/{id}/notes` | `{"markdown":"**Observation**"}` | `201` and the note |
| `PUT /investigations/{id}/notes/{noteID}` | `{"markdown":"Updated observation"}` | `200` and the updated note |
| `DELETE /investigations/{id}/notes/{noteID}` | No body | `204`; the UI asks for confirmation first |

Markdown must be non-blank and at most 16 KiB (UTF-8). Invalid input returns `400`; a missing investigation or note returns `404`. Deleting the investigation also removes its notes. Creating and editing notes never resets the investigation’s retention age or changes its finding, and note content is not sent to the model.

## Human-approved remediation proposals

All remediation routes use existing bearer authentication. Proposals are linked only to completed incidents whose findings record successful tool use; selected evidence is copied into immutable snapshots. Configured GitOps targets accept `set_workload_replicas/v1`; Kubernetes-native targets also accept `restart_workload/v1`.

### `POST /investigations/{id}/remediation-review`

Send an empty body. In the console, select **Suggest GitOps fix** on a completed investigation or enter its ID under **Remediation**. This is an operator request, not an automatic step when a detector fires. It requires the GitOps executor, GitHub App, Kubernetes read access, and a non-echo model.

NERV matches structured workload identities from successful `describe_resource`, `list_workloads`, `get_resource_utilization`, or `rank_resource_usage` evidence against configured targets. It reads up to ten matching manifests at one base-branch commit using a read-only installation token. The model receives the finding, matching evidence and replica settings with revision, not entire manifests or GitHub credentials. It cannot select arbitrary files, run tools, approve or execute. NERV checks cited ordinals, target, replica bounds and the live workload's desired replica count against Git. Review cannot propose scaling to zero.

- `200 {"proposal": {...}}`: pending proposal, with projected diff and Git revision in its rationale. Approval and execution remain separate. Execution checks the current repository replica count, not a lock on the whole commit.
- `200 {"reason": "..."}`: no proposal created, for example because no configured workload matched, Git and live replicas differ, or evidence does not justify scaling.
- `409`: investigation not eligible or review already running in this process. `429`: admission denied. `503`: review not configured. `502`: upstream read or model review failed.

Review uses shared operator admission and a bounded model request (up to 1,024 output tokens). It can incur inference costs. Existing daily limits are checked, but review tokens do not create findings and are not included in finding-based daily totals.

### `POST /investigations/{id}/remediation-proposals`

```json
{
  "action_kind": "set_workload_replicas/v1",
  "target_id": "checkout",
  "expected": {"replicas": 2},
  "desired": {"replicas": 4},
  "summary": "Scale checkout for sustained load",
  "rationale": "Persisted metrics show saturation.",
  "risk": {"level": "medium", "detail": "Higher resource use."},
  "evidence_ordinals": [0, 2],
  "ttl_seconds": 86400
}
```

Unknown fields are rejected. Scale replica values must be 0 through 1000 and differ. Rolling restart requires `expected.replicas`; NERV generates the restart token and keeps desired replicas unchanged. At least one valid evidence ordinal is required. TTL defaults to 24 hours and must be 5 minutes through 7 days. Repository, path, resource, patch, command, shell, kubectl, URL, file content, and rendered diff fields are not accepted.

Returns `201` with trusted repository/path/resource, evidence snapshots, deterministic `manifest_projection/v1` before/after text, unified diff, and `pending` status.

### `GET /investigations/{id}/remediation-proposals`

Returns up to 50 proposals newest first:

```json
{"items": []}
```

### `GET /remediation-proposals`

Returns the operator remediation queue across incidents, with pending proposals first. Optional `status=pending|approved|rejected|expired` filters the queue.

### `GET /remediation-proposals/{id}`

Returns one proposal. Reads lazily persist `expired` when database time reaches `expires_at`.

### `POST /remediation-proposals/{id}/approve`
### `POST /remediation-proposals/{id}/reject`

```json
{"actor":"alice","comment":"Reviewed evidence and target."}
```

One atomic transition from `pending` wins. Terminal or expired proposals return `409`; missing proposals return `404`. `decision_auth_subject` is persisted as `shared-bearer`. Approval and rejection only update PostgreSQL state.

### `POST /remediation-proposals/{id}/execute`

Requires an approved proposal and configured remediation executor. Execution atomically claims the proposal. GitOps mode verifies repository state, creates a deterministic branch, changes only `spec.replicas`, commits, and opens a pull request. Kubernetes-native mode verifies live replicas, dry-runs either a `/scale` update or Pod-template restart annotation, and waits for rollout readiness. Response persists execution status, reference, and verification outcome; GitOps responses also persist branch, commit, and PR fields. Failed pre-execution attempts persist a bounded error and may be retried. `POST /remediation-proposals/{id}/submit` remains a backward-compatible alias.

### `POST /remediation-proposals/{id}/refresh`

Polls GitHub for a submitted pull request and persists its open/closed state, merged flag, close/merge timestamps, and last checked time. Operator UI automatically refreshes open PRs when remediation queue loads and also provides a manual refresh action. No webhook is required.

NERV never merges pull requests, pushes to the base branch, or calls Flux mutation APIs. Repository or live replica drift returns `409` rather than overwriting unexpected state. Kubernetes writes occur only when the explicitly configured `kubernetes` executor receives a separately approved and submitted allowlisted proposal.

## Operator UI

### `GET /`

Serves embedded HTML, CSS, and vanilla JavaScript from the same Go binary. The initial screen is an authentication gate; operator panels remain hidden until `GET /auth/check` validates the bearer token. The token is stored only in browser `sessionStorage` with a 30-minute expiry and is never inserted into HTML, JavaScript, URLs, or server logs. Static UI assets are not a security boundary; every data and mutation API remains bearer-protected.

### Detector maintenance silence

Use **Dashboard → Maintenance → Silence detector** before planned cluster maintenance. Choose a duration (up to 24 hours) and optionally record a reason. Resume early with **Resume detection**; otherwise the silence expires automatically. The silence is shared across replicas and survives service restarts. Kubernetes and Flux informers continue reconciling; new detector investigations are deferred before workflow admission, and still-present failures are eligible on the next informer resync after expiry or resume. Manual requests, Alertmanager webhooks, and already-admitted workflows are not silenced. This is not a Kubernetes mutation or a change to startup configuration.

Authenticated endpoints (all return the current status with `active`, plus `until`, database-measured `remaining_seconds`, and an optional `reason` when active):

- `GET /api/detector-silence` — current status.
- `PUT /api/detector-silence` — replace the silence: `{"minutes":60,"reason":"Node upgrades"}` (integer 1–1440 minutes; optional reason up to 256 UTF-8 bytes).
- `DELETE /api/detector-silence` — resume immediately.

`GET /api/stats` also includes `detector_silence` (null if unavailable).

The authenticated console provides **Dashboard**, **Investigate**, **History**, **Incidents**, and **Remediation**. Investigate launches a standalone investigation via the synchronous `POST /ask` API. Static suggestions fill the question without submitting it. The optional resource target accepts namespace, kind, name, and container. While waiting for the response, the launcher shows the original question and elapsed time. If waiting times out or the request fails, look in History before retrying; the browser cannot infer whether a durable run has stopped. To cancel a persisted run, open its running detail and use **Cancel investigation**. The API records cancellation as `failed`.

History (`#history`) lists manual UI, HTTP, and CLI investigations. Incidents (`#incidents`) lists alert, detector, and other event-driven investigations. Both support pagination and status, namespace, and workload filters; Incidents also supports source filtering. Open manual details via `#history/<id>`. Existing `#incidents/<id>` links still resolve, including links to records now categorized under History. The launcher shows the five most recent manual investigations, and **New Investigation** in a manual detail returns to a blank launcher.

Remediation exposes evidence, deterministic diff, approval/rejection controls, execution and verification status, plus PR lifecycle when using GitOps. Approval and execution require separate explicit browser confirmations. The UI has no direct PostgreSQL, Kubernetes, SigNoz, ClickHouse, Git, or GitHub access.

## Errors

Errors use a small JSON envelope:

```json
{"error":"question is required"}
```

Common status codes:

| Status | Meaning |
| --- | --- |
| `400` | Invalid JSON, validation failure, missing question, or empty alert list |
| `401` | Missing or invalid bearer token |
| `404` | Investigation or remediation proposal ID not found |
| `409` | Incident not completed with verified finding, proposal state conflict, concurrent submission, or repository drift |
| `429` | Durable rate, concurrency, daily token, or daily spend limit rejected new work; response includes `Retry-After` |
| `500` | Investigation failed while `/ask` was waiting |
| `503` | Alert could not be durably accepted, or readiness failed |
