# Paperless regression replay

Investigation `59570c63-b631-484f-9c25-cb499bddb6b1` was reported to enter synthesis after one unsuccessful SigNoz log query. Its reported tool-definition payload was 38,941 bytes, up from 15,544 bytes native-only. The original transcript and provider usage were not available for this replay. The offline test reconstructs the failure and uses the 15,544-byte native catalog from the baseline revision plus three normalized SigNoz schema fixtures; its mixed catalog is smaller than the reported production catalog. It uses scripted decisions and equivalent, synthetic tool responses, not a live model quality test.

Both runs use the default 4 rounds, 6 calls, and 12,000 tokens. The first SigNoz query fails in both. The progressive run refines the search and independently discovers the workload with Kubernetes. A processing timeout and workload identity do not establish a cause, so the finding remains inconclusive.

| Measure | Full schemas (before) | Progressive (after) |
| --- | ---: | ---: |
| First request tool-definition bytes | 19,035 | 339 |
| Total tool-definition bytes sent | 19,035 | 7,465 |
| Total capability bytes, including catalog and added collection instructions | 19,035 | 15,183 |
| Simulated input / output / total tokens | 5,957 / 111 / 6,068 | 6,612 / 277 / 6,889 |
| Model rounds | 2 | 4 |
| Charged calls / executed tools | 1 / 1 | 4 / 3 |
| Finding | No usable evidence; synthesis triggered by reserve | Refined logs and verified workload identity; root cause not established |

Tool-definition bytes fell 98% on the first request and 61% across the entire replay, despite two extra rounds. Capability bytes fell 20% even counting the catalog and instructions. The progressive run consumed more simulated tokens overall because it did more work. Token figures use the same four-bytes-per-token fixture on both sides; they are not provider measurements or a guarantee of savings for every workload.

Run `go test -v ./internal/investigation -run TestPaperlessProgressiveDiscoveryReplay` in the Go test container to reproduce. For a live comparison, record `budget.model_requests` from comparable investigations against the same provider, model and budgets. Compare `input_estimate` with `input_tokens`, and aggregate provider-reported input, output, total, and cached input separately. Inspect `tool_definition_bytes` with system message bytes (which include the catalog), and correlate synthesis transitions with remaining budget and usable evidence. Check whether the model actually refines failed queries and qualifies insufficient evidence; the scripted replay only verifies that the loop makes that behavior possible.
