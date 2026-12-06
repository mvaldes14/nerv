# Investigation evaluation suite

The suite uses a versioned synthetic API fixture and production Kubernetes read-only tool executor. It never reads kubeconfig, connects to a cluster, or uses credentials in offline mode. The same `evals.Scenario` assertions drive offline deterministic tool tests and the opt-in live Agent Gateway runner. The runner uses NERV's production agent system/user prompts, structured response schema, tool definitions, and read-only executor contract, shared by query and diagnostic paths.

Fixture scenarios cover namespace/product pod counts and paraphrases, running/ready distinction, cluster health and Warning events, pending/crash-looping pods, degraded deployment, failing Flux HelmRelease, CPU/memory ranking with incomplete samples, missing resource limits, absent Metrics API, RBAC denial, unknown resource, ambiguous intent, and unsupported historical questions.

## Offline

```sh
task evals
```

Runs in Docker without model access or secrets. Tests verify exact counts, scope, identity, evidence completeness, and capability/error distinctions.

## Live Agent Gateway

```sh
export NERV_AGENTGATEWAY_URL=...
export NERV_AGENTGATEWAY_TOKEN=...
export NERV_LLM_PROVIDER=agentgateway
export NERV_LLM_MODEL=...
task evals:live
```

Live mode sends scenario prompts to configured Agent Gateway, supplies the same tool definitions, and executes requested tools against a fresh fake-client fixture per scenario. It does not call Kubernetes API or require PostgreSQL. Runner writes machine-readable JSON to `evals/results/latest.json` (override with `NERV_EVAL_OUTPUT`); files contain fixture/model versions, per-case outcome, final answer, tool calls, token counts, and latency, never gateway credentials or raw request headers. Live run skipped when credentials are unavailable; no baseline is checked in by default.

Scoring uses deterministic numeric, scope, identity, rank, evidence-tool, partial/unavailable, unsupported-claim and outcome assertions; no LLM judge. Latency and token usage are reported rather than judged against model-dependent thresholds. RBAC denial is a synthetic fake-client reactor, not a full API-server authorization integration test.
