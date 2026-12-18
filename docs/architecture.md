# Architecture

NERV is a Go service that runs inside Kubernetes. It uses DBOS for durable execution and PostgreSQL for workflow state, incident records, evidence, findings, and notification history.

## Components

| Component | Responsibility |
| --- | --- |
| HTTP API | Accept operator questions and Alertmanager-compatible webhooks |
| Kubernetes detector | Reconcile Pod and workload informer state into deterministic failure conditions |
| DBOS | Checkpoint workflow steps and recover interrupted investigations |
| PostgreSQL | Store DBOS state, NERV reporting tables, and remediation approval state |
| Remediation domain | Validate allowlisted GitOps targets, render deterministic projections/diffs, and record human decisions |
| Kubernetes tools | Read pods, workloads, nodes, events, logs, owner references, and optional Metrics API utilization |
| Agentgateway | Route OpenAI-compatible LLM requests |
| Gotify | Deliver investigation findings |
| OpenTelemetry | Export HTTP, service, and GenAI semantic-convention traces |

## Investigation workflow

`/ask`, `/alert`, and qualified autonomous Kubernetes failures start `nerv.investigate`.

1. Normalize the request and assign an incident ID.
2. Start the workflow with a stable DBOS workflow ID.
3. Persist the incident in the `nerv` PostgreSQL schema.
4. Persist normalized trigger evidence and apply local `investigate` policy to every supported intake source.
5. Start the bounded agent loop with the question, trigger evidence, optional target, and approved read-only tool definitions. Use a structured finding schema in synthesis.
6. The model chooses tools from the approved definitions.
7. Run each model round as a named DBOS step and validate tool calls. Unknown, malformed, unsafe, duplicate, and over-budget calls return bounded errors without reaching a provider.
8. Run independent tool calls as named DBOS steps with concurrency cap, append results as untrusted tool messages, and persist tool evidence.
9. Validate final findings against retained observations and observed quoted `namespace/name` identities. NERV owns tool provenance rather than asking the model to generate citation strings. Valid bounded structured partial results support qualified observations and independently complete counts, while failed or generic truncation envelopes do not. An explicit reviewer request still requires successful evidence. With no external reviewer, a rejected finding with usable evidence gets at most one compact final-answer repair without tool schemas or prior rejected candidates. Reject empty required text, malformed or oversized structured responses, and provider output-limit finishes, then retry within budget. Final punctuation alone is not a reliable indication of truncation.
10. Stop deterministically on grounded structured finding or round, tool, token, time, model-output, or known-cost budget boundary.
11. Persist finding, conditionally notify event-driven sources through Gotify, and mark incident complete or inconclusive.

Completed model and tool steps replay from DBOS state after recovery instead of repeating external calls. Before upgrading from a release with external first-tool routing, drain active investigations: removing that durable step changes the workflow execution sequence. Historical finding metadata remains readable.

## Tool providers (M1 foundation)

`investigation.ToolRegistry` implements the existing `ToolExecutor` contract. Without explicit MCP enablement, NERV registers only native Kubernetes tools. The registry preserves all native names, schema bytes, order, typed validation, defaults, bounds, and Kubernetes RBAC checks. There is no native-only prompt or model payload overhead. Added providers get aliases of the form `ext_<namespace>_<tool>`; invalid names, reserved native aliases, and collisions fail registration. The same model/tool loop handles every alias. No question classifier or deterministic tool selection is involved.

The loop checks the call envelope and investigation allowlist, and enforces round, concurrency, timeout, token, and aggregate evidence budgets. For each approved added tool, NERV compiles the original JSON Schema locally and builds a separate, closed model projection. Equivalent schema spellings are normalized generically; unsupported assertions fail discovery instead of being dropped. The registry enforces both the closed argument policy and the original compiled schema before forwarding canonical arguments. Compilation cannot fetch external resources. Added schemas do not advertise the model API's strict mode. Native schemas continue to use existing typed validators. Added-provider executors must honor cancellation, enforce read-only authorization, and bound reads at their own boundary. Before DBOS checkpoints the result, the registry verifies reply identity, normalizes failures to fixed classes, and caps both raw and encoded output. A successful added-provider result carries bounded JSON as untrusted observation text, not as NERV status fields or verified Kubernetes identity. Failed, malformed, or discarded content does not count as grounding. Provider-specific partial evidence remains out of scope.

`agent-budget-start` checkpoints the ordered definitions, budgets, and a binding digest per alias. The digest pins the provider namespace, exact tool name, model-facing definition, and non-secret backend/policy revision. The owner must change that revision when backend identity or execution policy changes. Resolution runs *inside* the existing `execute-tool-NN` step: a previously committed step replays without consulting the registry, while a pending tool whose binding changed returns unavailable instead of routing elsewhere. Older snapshots without bindings can only resume through the native catalog by exact legacy name. No step was added, removed, or renumbered for this milestone. A PostgreSQL integration test interrupts a process before tool step 2 commits and verifies legacy resume and new-format route drift.

The added-provider path uses the existing tool span helper with bounded alias and failure labels; native instrumentation is unchanged. Dashboard tool usage still reflects retained evidence and estimated evidence tokens, not model-provider usage.

### M2: Optional MCP client

For route checks and operational troubleshooting, see the [MCP operator runbook](mcp-operations.md).

- MCP stays disabled by default. NERV makes separate Streamable HTTP requests even when Agentgateway fronts both inference and MCP. HTTPS is required by default; trusted development backends can opt into plaintext and cannot use bearer credentials. Only operator-configured routes and exact allowlist names participate. NERV requests no client capabilities (such as sampling) and uses only tool discovery and calls. Use read-only backend policy and credentials; MCP annotations do not authorize tools.
- Discovery initializes a session asynchronously and scans up to 32 `tools/list` pages and 4 MiB of combined list responses per server every 30 seconds. It retains only supported allowlist matches. Catalogs expire after two minutes and are withdrawn on a failed refresh or expired session. Each successful sweep replaces that server's catalog atomically. It never blocks startup, readiness, or native investigations.
- A tool call uses the tighter server/workflow deadline and byte limit. NERV accepts bounded JSON and SSE POST responses, never follows redirects or provider links, and exposes only bounded text or structured observations. Protocol errors, `isError`, unsupported content, and discarded output cannot ground findings. MCP observations cannot establish Kubernetes resource identity.
- The existing DBOS start step snapshots definitions and binding digests together. Provider identity hashes the approved route, effective limits and operator policy revision; tokens and session IDs stay in memory. Newly discovered tools apply to new workflows. A pending call needs the same live binding; prior results replay even if the catalog is gone. No DBOS steps changed. Mock TLS peers verify the protocol without a live model or MCP server.

## Deployment verification

Before comparing live evaluation results, verify the running image corresponds to the intended source revision. A merged pull request does not by itself establish that the fix is deployed.

The CI workflow publishes images on pushes to main and version tags, after Go tests succeed. Pull request checks and manual workflow dispatches do not publish images under the current workflow condition. Confirm that the main-branch image build succeeded and that GitOps reconciliation updated the Deployment and running Pods before repeating a regression test.

## GenAI telemetry

Agentgateway inference emits OpenTelemetry GenAI semantic-convention spans. Each OpenAI-compatible request creates a `chat <model>` client span with operation, provider, requested and returned model, response ID, finish reasons, token usage, server address, and low-cardinality error type when available. The underlying HTTP request is also instrumented for propagation and transport diagnostics.

Prompt text, Kubernetes evidence, model output, system instructions, and tool payloads are not recorded in telemetry. These fields can contain credentials, personal data, or untrusted workload content.

Investigation emits `invoke_workflow NERV`, nested `invoke_agent NERV`, one `chat <model>` span per primary/fallback attempt, and one `execute_tool <tool>` span per validated executor call. Spans include low-cardinality model, finish, token, budget-limit, tool-name, call-ID, and error metadata only. DBOS recovery does not depend on keeping one span open across process restarts: intake trace context is serialized into workflow input, and each execution or recovery attempt links back to originating intake span.

Telemetry conformance will be checked against a pinned GenAI semantic-convention registry with OpenTelemetry Weaver. Semantic violations should fail the conformance test; coverage reporting remains non-blocking.

## Incident identity

Operator questions receive a new UUID unless the caller supplies `idempotency_key`. Idempotency keys are source-independent. Autonomous failures use a canonical key containing namespace, kind, name, container, and deterministic failure class. Recognized external alerts build the same key; other alerts retain their Alertmanager fingerprint. PostgreSQL resolves that key to one active incident ID transactionally, and DBOS uses the incident ID as workflow identity. This suppresses overlapping watcher, reconnect, and external intake across process restarts. PostgreSQL/DBOS correlation is the only authority for reusing an incident.

Detector state also suppresses repeated informer updates while a condition remains active. Recovery clears in-memory active state. Completed correlations remain mapped to their incident through the configured cooldown, then may resolve to a new incident ID. Correlations whose workflows are still running remain active, preventing downstream PostgreSQL or AI failures from causing unbounded new work.

## Durable admission control

Before starting a DBOS workflow, NERV serializes admission in PostgreSQL. Fixed UTC-minute counters enforce source-specific intake rates, and expiring workflow leases enforce one global concurrency ceiling across replicas. Existing workflow IDs bypass duplicate accounting. Completed workflows release their lease; abandoned work ages out through a bounded TTL.

Settled finding budgets provide UTC-day token and optional cost totals. New work is denied after the configured daily ceiling. In-flight investigations can create a bounded overshoot equal to global concurrency multiplied by per-investigation budget. HTTP callers receive `429` plus `Retry-After`; detector failures retry through normal informer resync.

## Autonomous Kubernetes detection

Shared client-go informers watch Pods, Deployments, StatefulSets, and DaemonSets. When explicitly enabled, dynamic informers also watch Flux Kustomizations and HelmReleases for sustained current-generation `Ready=False` reconciliation failures. Initial cache lists provide startup reconciliation; client-go relists and periodic resyncs provide reconnect reconciliation. A bounded, deduplicating queue feeds fixed workers, so event storms cannot create goroutine-per-event or unbounded work.

Pure rules detect CrashLoopBackOff, image pull failures, sustained unschedulable Pending Pods, repeated unexpected container restarts, failed or unavailable Deployments, and unavailable StatefulSets or DaemonSets. Observed workload generation must be current. Kubernetes Events are not used as historical state. Maintenance annotations suppress resource evaluation.

Conditions must persist for a configured threshold. Brief recovery clears pending state. Qualified requests go through `Service.Accept` and the same DBOS workflow as HTTP intake. Acceptance errors remain retryable on later resync; accepted work is suppressed before LLM calls.

## Human-approved remediation executors

Remediation lifecycle is isolated from DBOS investigation execution. PostgreSQL proposals link to completed incidents and copy selected evidence snapshots. Trusted process configuration owns repository, relative YAML path, and exact `apps/v1` Deployment or StatefulSet identity. Caller supplies only target ID plus bounded replica intent, text, risk, evidence ordinals, and TTL.

Server generates deterministic `manifest_projection/v1` before/after documents and unified diff. It never parses executable intent from `Finding.recommended_action` and never accepts raw patches, repository/path/resource overrides, commands, shell, kubectl, URLs, file content, or caller-rendered diffs.

Decision state machine is `pending -> approved|rejected`; database-time expiry is persisted lazily as `expired`. Atomic conditional updates ensure one concurrent human decision wins. Approval records actor, shared bearer auth subject, comment, and timestamp only.

Approved proposals have a separate durable execution state: `not_submitted -> submitting -> submitted|failed`. GitOps execution authenticates as a least-privilege GitHub App installation, verifies base-branch state, creates a deterministic branch, performs one allowlisted replica edit, commits, and opens a pull request. Kubernetes-native execution verifies live expected replicas, dry-runs an allowlisted scale or Pod-template restart update, then records rollout readiness verification. Failed precondition checks fail closed; execution remains separate from model tools.

Submitted PRs are polled through GitHub REST and persist open/closed/merged state plus close/merge/check timestamps; no webhook is required. Closed-unmerged PRs remain visible as canceled outcomes. NERV cannot merge, push to the base branch, mutate Flux, or write Kubernetes resources. Remaining lifecycle work begins after merge: correlate the repository revision with Flux reconciliation, verify resulting Kubernetes state, and persist success or escalation.

## Kubernetes evidence

Model receives only explicit typed read operations:

- list Pods, Deployments, StatefulSets, and DaemonSets in one namespace or all namespaces, with product-name/label discovery and complete-count metadata
- filter Pods by Pending, failed, not-ready, current restart state, or recent repeated restarts without treating stale lifetime restart counts as current failures
- join optional `metrics.k8s.io` Pod usage with configured requests/limits and aggregate it by owning workload for point-in-time utilization analysis
- describe Pods, Deployments, StatefulSets, DaemonSets, and Nodes
- list attached Kubernetes Events or recent namespace-wide or cluster-wide Warning events
- current and previous Pod logs
- Pod owner chain
- [discover Nodes, inspect readiness, pressure and configured capacity, and query optional Node Metrics API samples](node-observability.md); filter Pod discovery by assigned node
- list and inspect Flux Kustomizations, HelmReleases, GitRepositories, and HelmRepositories
- trace a Service through EndpointSlices to selector-matched Pods

Schemas reject extra properties and bound selectors, discovery count, restart windows, log tails, and output bytes. List results include observation timestamps and completeness metadata so zero counts and current-state claims can fail closed. Pod summaries expose bounded diagnostic state including current and previous termination details, exit codes, resource requests/limits, QoS class, and init-container status. This allows explicit `OOMKilled` diagnosis without claiming live usage; exit code 137 alone is not treated as proof of OOM. Resource summaries exclude environment variables, annotations, managed fields, and full Pod specs. No shell, exec, Helm, arbitrary URL, generic resource client, Secret/ConfigMap read, or mutation tool exists.

Metrics results preserve their structured `result` object when output limits require dropping workload rows. Previously, generic byte bounding replaced oversized utilization results with a string `preview`; downstream structured consumers then observed a missing `result` and interpreted its zero-value workload count as no data even though Metrics API retrieval succeeded. Utilization output now retains counts and state while setting `truncated`, and distinguishes API data, an empty Metrics API response, unmatched Pod/container correlation, unparseable usage, and API errors. Correlation keys are namespace, Pod name, and container name. Usage remains reportable when requests or limits are absent; only corresponding utilization percentages are omitted.

## Local investigation policy

All supported request sources (`http.ask`, `cli`, `http.alert`, and `kubernetes.detector`) receive the same local `investigate` decision with provider `nerv.local`. Intake-specific admission controls, deduplication, detector persistence and cooldowns, and notification behavior remain in place. No external classification or quality-review service participates in routing or agent completion.

## Investigation quality gate

Every request uses one durable model/tool loop. The model receives the request, context, and approved capabilities; it can answer from supplied context or choose one or more tools. Go validates tool authorization and arguments, executes read-only tools, retains provenance and completeness metadata, and returns results to the model. The loop continues until the model returns a valid finding or configured round, tool-call, token, cost, or wall-clock budget is exhausted. The final configured model round is reserved for synthesis; no-evidence answers are retained but remain inconclusive, not completed. No question classifier, intent-specific renderer, or separate diagnostic execution path chooses tools. Local validation enforces response structure, resource identity, evidence integrity, and untrusted-output boundaries; it does not prescribe tool selection by question. Tool-free answers are allowed, while any claims based on current state must be grounded in retained successful or usable partial tool output.

### Progressive discovery

For a mixed native/MCP snapshot, NERV starts with an alias-and-hint catalog and the local `nerv_activate_tools` function. The model can select up to four aliases. Only those tools' model-facing schemas are sent on subsequent collection turns; another activation replaces the set. Activation consumes one tool call and one collection turn, never dispatches to a provider, and never counts as evidence. The execution allowlist and per-tool argument, RBAC, and provider-binding validation still apply. Native-only snapshots, older checkpoints, and budgets too small for activation + execution + synthesis keep the original request behavior.

Activation is reconstructed from checkpointed model responses against the checkpointed definitions. Recovery does not discover replacement bindings; a pending call fails closed if its provider binding changed, while completed results replay unchanged. Synthesis drops catalog, schemas, and transcript and receives whole retained evidence records. `evidence_sufficient` is the model's explicit assessment, separate from tool execution success. An insufficient finding with usable observations is `inconclusive`, even when all calls executed successfully.

In mixed mode, NERV uses provider-reported prompt usage to calibrate a growing collection transcript with the same active schemas; new sets and synthesis use the byte estimate. The synthesis reserve is total prompt plus output headroom, with a minimum sized to fit the compact base prompt and a short answer. Reported provider input, output, and total usage remain authoritative; estimates are preflight guards, not billing. See [Paperless replay](paperless-replay.md) for measurements and limits.

### Reliability boundaries

Model and tool-step errors preserve already collected evidence and token accounting. `budget.outcome` distinguishes answered, capability unavailable, budget exhausted, execution failed, and other inconclusive results. Tool output discarded or changed by aggregate evidence bounding is not credited as successful grounding. Current-state claims must be supported by successful or usable partial retained evidence.

Metrics output includes workload aggregates plus individual `pod_leaders` for CPU and memory, computed before workload count/byte limits. Leaders sum all measured regular containers per Pod. Coverage is explicit: missing or partial Pod metrics and paginated API lists make `pod_leaders.complete=false`. Ties report counts and select the lexicographically first namespace/name. Rankings describe observed samples, not historical peaks or a combined CPU/memory score.

Remaining limitations: semantic judges can still misclassify relevant evidence, and the model may stop before collecting sufficient evidence. Global budgets and generic no-progress checks bound these cases; automated failure-path tests do not replace repeated live model evaluation.

## Persistence

DBOS creates its system tables in the `dbos` schema. NERV creates product tables in the `nerv` schema:

- `nerv.incidents`
- `nerv.evidence`
- `nerv.findings`
- `nerv.remediation_proposals`
- `nerv.remediation_proposal_evidence`
- `nerv.incident_correlations`
- `nerv.notification_attempts`
- `nerv.notification_batches`
- `nerv.notification_batch_items`

NERV runs its schema migration during startup. Readiness fails when PostgreSQL is unavailable.

## Notifications

Gotify delivery is a DBOS step with bounded retries. Operator questions (`http.ask` and `cli`) skip notification because the response is returned directly; external alerts notify immediately. Autonomous detector findings enter a PostgreSQL-backed sliding debounce batch; each new finding extends the quiet-period deadline up to five debounce intervals from batch creation, then the leader workflow sends one digest covering every incident in the batch. If a leader incident becomes terminal before delivery, the next joining incident is elected leader so a pending batch cannot remain permanently orphaned. Individual investigations and per-incident delivery records remain available.

NERV checks for a recorded successful delivery before sending again. A process failure after Gotify accepts a message but before PostgreSQL records it can still produce a duplicate. Gotify does not provide an idempotency key for this case.

## Security boundary

The Kubernetes ServiceAccount has read-only permissions only. The base ClusterRole covers Pods, Pod logs, Events, Nodes, Services, EndpointSlices, Deployments, ReplicaSets, StatefulSets, DaemonSets, approved Flux reconciliation resources, and `get`/`list` access to Pod metrics. Metrics API absence degrades only utilization questions; baseline investigation remains available.

The base role is cluster-wide. A production overlay should replace it with namespace-scoped Roles when NERV only monitors an allowlist of namespaces.

Native Kubernetes tools remain sufficient for baseline cluster investigation. Optional MCP tools add evidence when configured, but core answers cannot depend on an MCP server or external observability backend.

NERV does not expose a shell tool or a generic Kubernetes mutation client to the model. Prompt instructions do not change RBAC permissions. GitOps mode retains read-only Kubernetes RBAC; GitHub writes are isolated to an App installation scoped to selected repositories and NERV has no merge operation. Optional Kubernetes-native mode requires a dedicated namespace-scoped identity limited to workload reads, `/scale` updates, and Pod-template updates needed for rolling restart; only approved allowlisted actions can reach it. Operator UI is a bearer-authenticated thin client with Dashboard, Investigate, History, Incidents, and Remediation views. Manual and operational investigations share one lifecycle, with console listings separated by source metadata.

## Failure behavior

- PostgreSQL unavailable at startup: NERV fails to start.
- PostgreSQL unavailable after startup: readiness fails, workflow steps retry according to DBOS policy, and detector acceptance retries only on bounded informer resyncs.
- Kubernetes API unavailable: tool returns bounded error evidence and model may continue or report uncertainty.
- Agentgateway unavailable: primary retries are bounded; configured fallback runs once only for eligible transport/provider failure. With no fallback or failed fallback, workflow fails.
- Gotify unavailable: notification retries without rerunning completed investigation steps.
- NERV restarts: DBOS resumes incomplete workflows from PostgreSQL; informer startup reconciliation re-evaluates current cluster state without multiplying stable workflow identities.
