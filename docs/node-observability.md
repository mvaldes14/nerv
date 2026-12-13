# Node observability

These tools are on-demand, read-only evidence sources. They are available to the model alongside the existing registry; none is a required first step, health gate, background check, or investigation trigger.

| Tool | Evidence | Scope and limits |
| --- | --- | --- |
| `get_node` | Node UID and creation time, Kubernetes readiness and pressure conditions (with reasons, messages, condition heartbeats and transitions), cordon flag, taints, role labels, kubelet/runtime/OS details, capacity and allocatable | One exact node. `host_reachability: "not_measured"`; neither a `Ready` condition nor a condition heartbeat is a host probe or a Node Lease read. Missing conditions are not negative observations. |
| `list_nodes` | Scoped total and Ready/NotReady/Unknown counts, condition statuses, cordon flag, roles, capacity and allocatable per node | Empty `name` and `label_selector` cover the cluster. Nonempty filters are ANDed. `False` Ready is NotReady; `Unknown` or missing Ready is Unknown. A cordoned node can still be Ready. Non-Ready rows are returned first. |
| `get_node_metrics` | CPU in millicores and memory working set in bytes with timestamp and measurement window; separate normalized capacity and allocatable values and usage percentages for each positive denominator | Requires a non-empty, exact `name`; reads only that Node and its sample from the optional Node Metrics API. |
| `list_node_metrics` | Compact per-node sample status, timestamp, window, absolute usage, and percentages of configured capacity | Cluster-wide comparison through the same optional Node Metrics API. Sorts the scanned population before applying the row and byte limits. |
| `list_workloads` | Pod namespace, name, assigned node, phase, readiness, container restarts and immediate controlling workload (or self for an unmanaged Pod) | Optional exact `node_name` with `kind: "pod"`; empty or omitted retains the prior behavior. Combines `spec.nodeName` with other filters. A ReplicaSet is an immediate owner, not necessarily the top-level Deployment; `get_owner_chain` can resolve that distinction. |

The node list tools use one bounded read per API list (requested limit: 1,000). `count_complete: false` indicates a continuation token, so the counts describe scanned data only. The row `limit` and server output byte ceiling can independently reduce `returned_count`; `truncated: true` signals incomplete scans or omitted rows. Count metadata remains intact when only rows are dropped. Use exact names or narrower inventory filters when detail is truncated. The tools report observation time separately from condition and metric timestamps. The inventory and metric reads are not an atomic snapshot.

## Interpreting metric coverage

- The eligible set comes from core Node objects, including NotReady and cordoned nodes. `measured_node_count` includes valid fresh and stale samples; use `fresh_node_count` for current comparisons. `complete` requires complete scans, all rows returned, and a fresh sample for every eligible node. It does not guarantee that capacity fields were reported.
- These are node samples, not sums of Pod metrics or historical trends. `fresh` and `stale` rows have usable timestamps, positive windows, and both usage fields. A sample more than 120 seconds old or predating the Node object's creation is marked `stale`. This is an evidence freshness policy, not an alert threshold. A timestamp more than 30 seconds ahead of observation, malformed fields, or duplicate samples are `invalid`.
- `missing` means no matching sample in a complete metrics response (including a named sample not found). `unobserved` means no sample in a partial metrics list, not proof of absence. Invalid, missing and unobserved measurements are null, never zero. Permission errors and API unavailability remain distinct tool failures. CPU uses Kubernetes whole-millicore quantity conversion; memory is working set, not total RAM in use or OS-reported available memory.
- Capacity minus working set is only a capacity-relative comparison. Allocatable is the resource budget advertised to the scheduler, not free capacity; observed usage is not the amount already requested by Pods.

### Cluster-wide rankings

Set `sort_by` to `cpu_usage` (millicores), `memory_usage` (working-set bytes), `cpu_percent_of_capacity`, or `memory_percent_of_capacity`. Each sorts highest first among fresh samples with the required measurement and, for percentages, a positive capacity denominator. Ties are resolved by node name. Stale, missing, invalid, unobserved, or otherwise unrankable rows follow the ranked rows and have no `rank`.

`rankable_node_count` describes the scanned population, not just emitted rows. `ranking_complete` means both scans were complete and every eligible node could be ranked by the requested metric. With `ranking_complete: true`, `truncated: true` can simply mean a top-N prefix was returned. Check that the requested N ranks are present; a byte limit can shorten the prefix further. If `ranking_complete: false`, qualify findings as applying to the rankable nodes observed. For example, `{"sort_by":"cpu_usage","limit":3}` asks for the top three by absolute CPU usage.

## Storage, disk I/O, and network: deferred native measurements

| Capability | Appropriate source if already deployed and approved | Why there is no native fallback |
| --- | --- | --- |
| Filesystem capacity, used/available bytes, utilization and inodes | Existing host filesystem series (for example, node exporter through a read-only Prometheus endpoint, or equivalent host telemetry) | Node `ephemeral-storage` capacity/allocatable are advertised resource quantities, not live disk usage. `DiskPressure` is a condition, not a filesystem measurement. |
| Image filesystem and ephemeral storage usage | Exported kubelet/runtime stats or equivalent workload/node storage telemetry; check which filesystems and usage categories the exporter actually covers | Core Node objects and Metrics API do not expose these measurements. NERV does not query kubelet Summary API through `nodes/proxy` or add direct kubelet credentials. |
| Disk read/write throughput, operations, latency, utilization and I/O pressure | Existing host disk counters/timers and pressure stall metrics where the OS and exporter support them | Rates and latency need multiple samples and an explicit window; I/O pressure and device-level attribution are not universally available. |
| Network receive/transmit throughput, errors and drops | Existing host interface counters from an approved telemetry backend | Interface scope matters; Pod networking data cannot stand in for host-level metrics. Do not infer rates from a single cumulative sample. |

NERV's OTLP integration exports NERV telemetry; it is not a read client for host telemetry. MCP server settings are declarative in this release and do not register executable telemetry queries. There is no existing approved runtime source to wire into a native tool for these measurements. A future read-only integration should correlate exact cluster/node identity, state the device or interface and window, and report coverage explicitly. This change adds no mandatory backend, privileged workload, host mount, `nodes/proxy`, or shell access.

## Investigation checks

- Availability counts, unavailable-node allocatable capacity, pressure and cordons can be investigated from inventory without reading cluster health. Exact node detail adds reasons and timestamps; readiness does not establish host reachability.
- To compare CPU leaders or memory working set relative to capacity, use `list_node_metrics`; check ranking coverage and whether the requested number of ranked rows is present. Use `get_node_metrics` for detailed metrics on one known node.
- List Pods assigned to an unavailable node to identify affected workloads. For rescheduling, aggregate allocatable capacity can be a rough upper bound only. Actual placement needs per-node existing requests and incoming effective Pod requests, eligible nodes, taints/tolerations, affinity and topology constraints, and storage binding/topology constraints. These tools neither simulate scheduling nor guarantee that the available evidence can establish fit.
- A disk I/O bottleneck cannot be confirmed by `DiskPressure`, a capacity reading, or missing node metrics. It requires time-windowed disk telemetry; report the gap if it is not accessible.
