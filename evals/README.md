# Investigation evaluation suite

The suite uses a versioned synthetic API fixture and production Kubernetes read-only tool executor. It never reads kubeconfig, connects to a cluster, or uses credentials in offline mode. The same `evals.Scenario` assertions drive offline deterministic tool tests and the opt-in live Agent Gateway runner. The live runner calls the production Service.Ask workflow with DBOS, PostgreSQL and a synthetic Kubernetes executor. It exercises the actual classifier, typed queries, diagnostic plans, bounded autonomous loop, admission, and persistence; no separate evaluation loop exists.

Fixture scenarios include all 14 verbatim operator controls from issue #85, plus deterministic adversarial cases for incomplete metrics, RBAC denial, unsupported history, ambiguous intent, and absent resources. `TestIssue85ControlsAreVersionedVerbatim` rejects missing, changed, duplicate, or unmapped controls. Fixtures isolate the production read-only executor; no production Kubernetes access is used.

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

Live mode sends scenario prompts to configured Agent Gateway, supplies the same tool definitions, and executes requested tools against a fresh fake-client fixture per scenario. The task starts a disposable, unexposed PostgreSQL container on a private Docker network and removes it on exit. It never uses DATABASE_URL or connects to the Kubernetes API. Direct invocation requires a dedicated local NERV_EVAL_DATABASE_URL pointing to a database named nerv_eval. Decision Gateway and notifications are intentionally disabled in the baseline. Runner writes machine-readable JSON to `evals/results/latest.json` (override with `NERV_EVAL_OUTPUT`). Reports include fixture/model versions, per-case outcome and answer, classifier provider/model/result/fallback, agent provider/model/fallback, attempts, stop reason, rounds, actual executor calls, token counts, and latency. Set `NERV_EVAL_COMMIT` and `NERV_EVAL_IMAGE` to record source revision and deployed image; unset values are omitted, so a run without them does not establish deployment identity. Reports never contain gateway credentials or raw request headers. Live run requires Agent Gateway credentials and is not silently skipped; no live baseline is checked in by default.

Scoring uses deterministic numeric, scope, identity, rank, evidence-tool, partial/unavailable, unsupported-claim and outcome assertions; no LLM judge. Latency and token usage are reported rather than judged against model-dependent thresholds. This does not establish multi-run provider reliability or release readiness. Provider/model versions, classifier behavior, tool policy, and fixture conditions affect live outcomes. RBAC denial is a synthetic fake-client reactor, not a full API-server authorization integration test. No live provider qualification is claimed by offline Docker tests; report unresolved provider limitations and any failed controls.
