# Unified investigation engine refactor

## Before and after

| Concern | Before | After |
|---|---|---|
| Request handling | Classifier selected typed-query, diagnostic, advisory, or general-agent routes; target evidence could be collected eagerly. | Every non-suppressed request enters one durable AgentLLM loop. Trigger context is retained; model selects approved tools. |
| Tool choice | Classifier, diagnostic plan, or quality reviewer could select/force tools; query code imposed question-specific collection and evidence rules. | Model selects tools from schemas and results. Go enforces authorization, schema/argument validity, read-only execution, provenance, and generic integrity checks. |
| Completion | Separate route-specific renderers and diagnostic synthesis determined outcomes. | Model returns structured finding; configured AgentBudget ceilings bound rounds, tool calls, tokens, cost, and elapsed time. Final model round reserved for synthesis; answers without successful tool evidence remain inconclusive. |
| Final-answer recovery | Separate one-shot validation repair could compact context and disable tools. | Validation feedback returns to the same loop. Model may continue selecting tools while global budgets permit. Token-reserve compaction may switch to synthesis when configured global token budget requires it. |
| Review | Optional remote quality review could reject candidate findings and return feedback. | No remote quality-review service; local structural and evidence validation remains authoritative. Remediation proposals require completed findings with recorded tool use. |
| Startup/evidence | Legacy LLM path and deterministic target collector could bypass the tool loop. | AgentLLM is required; all live evidence collection goes through approved model-selected tool calls. |

Remediation remains outside investigation tools and human-approved. DBOS persistence, admission, provenance, integrations, and read-only tool implementations remain in place.

## Validation

- Baseline before refactor: `task test` passed.
- Current: `task test`, `task vet`, and `git diff --check` pass in Docker.
- Offline fixture suite: `task evals` (synthetic Kubernetes data; no cluster credentials).
- No live before/after model run was available in this environment: Agent Gateway URL/token and model provider credentials were unset. Existing deployed control-question report is from the prior typed-query engine and is not a comparable post-change measurement.

## Performance comparison

The refactor removes the classifier model call from flows that previously ran it. It does not establish a lower net model-call count, end-to-end latency, or token use: the unified agent may make a different number of tool/model turns, and no post-change live measurements were collected. Do not infer a latency or cost improvement from architecture alone.

For a comparable measurement, run the same versioned live fixture, provider/model, budgets, and synthetic tool data against both revisions. Record request success, model attempts, rounds, tool calls, input/output/total tokens, and wall time per scenario; compare distributions, not only averages. Keep credentials external to result artifacts.
