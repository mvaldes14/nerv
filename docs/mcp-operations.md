# Operate MCP tools in NERV

MCP is optional and off by default. Kubernetes investigations still work if discovery fails. A healthy pod proves NERV started, not that an MCP catalog loaded or a tool ran.

## Check a route before rollout

1. Pick the **exact Streamable HTTP MCP URL** NERV will call, not the Agentgateway inference URL or legacy SSE endpoint. From a trusted environment with equivalent DNS, egress, and TLS trust, connect to that URL using [MCP Inspector](https://modelcontextprotocol.io/docs/tools/inspector) or another approved client. Do not expose an internal route or paste credentials into tickets.
2. Confirm that initialization can negotiate `2025-06-18` and advertises `capabilities.tools`. For NERV, `initialize` and `tools/list` return HTTP 200 with JSON or SSE; `notifications/initialized` returns 202. A 200 from a browser or a successful initialize alone does not prove discovery works.
3. Run **List Tools** on this route. Use the exact returned names: an Agentgateway target prefix may differ from the direct backend name. Inspect the actual `inputSchema` of each intended tool against [NERV's supported subset](configuration.md#optional-mcp-tools), not just the upstream README. Inspector listing proves discovery, not NERV schema or model compatibility.
4. Start with a small, backend-enforced read-only set. `tools.allow` limits what NERV exposes to the model; it does not filter what the gateway returns during discovery. Use a dedicated scoped route if a shared catalog exceeds the discovery budget. An MCP tool's read-only annotation is not an authorization control.

For Loom, start with search and retrieval only. Keep write, update, and delete capabilities off the backend route or credential. Do not guess aliases or reuse your personal editor's broad MCP credentials: list tools on NERV's intended route and use the returned names.

## Configure and roll out

Edit `config.yaml` in the GitOps overlay that actually deploys NERV. The base Deployment mounts it at `/etc/nerv/config.yaml`; editing `config.example.yaml` does not change a deployment. Example for a **trusted development network** with an unauthenticated, read-only ClusterIP Service:

```yaml
mcp:
  enabled: true
  servers:
    signoz:
      transport: streamable_http
      url: http://signoz-mcp.observability.svc.cluster.local:8080/mcp
      insecure: true
      revision: read-only-v1
      tools:
        allow: [signoz_query_metrics, signoz_search_logs, signoz_search_traces]
```

Replace the Service DNS name, port, path, and tool names with those from your route. For an HTTPS gateway route, use its `https://` URL and omit `insecure`. If the route requires a bearer token, inject it through a Secret and reference the environment variable with `auth.token_env`. Never put token values in YAML. NERV rejects bearer auth on HTTP; `insecure: true` permits plaintext but does not bypass HTTPS certificate verification. Direct Service access bypasses gateway policy, so the backend must enforce read-only access itself.

NERV does not hot-reload config. Confirm the image from the intended source revision is published and running: a config-only rollout does not upgrade the binary. An older image may reject a new YAML key or still reject schemas supported by newer builds.

## Verify discovery and a real call

1. Check NERV pod logs for `MCP catalog ready` with the server namespace and expected `usable_tools` count. Initial discovery is asynchronous; allow one refresh cycle (about 30 seconds). `NERV listening` alone is not a catalog check.
2. Start a **new** investigation in the running console. The tool list is snapshotted when each investigation starts. Use a narrow read-only question that needs the backend. NERV's model chooses tools from the catalog; no keyword guarantees a call.

   > Using `ext_signoz_signoz_search_logs`, show up to five error logs from `checkout` in the last 15 minutes. State the time window. If the tool is unavailable, say so instead of inferring from pod logs.

   Replace the service and alias with real values. The alias is `ext_<configured-server-namespace>_<exact-tool-name>`, so the example legitimately contains `signoz` twice.

3. Check the investigation's evidence for `tool.ext_signoz_signoz_search_logs` with outcome `success`. In mixed investigations, the model first selects capabilities with `nerv_activate_tools`; activation consumes a call but does not appear as evidence. If tracing is enabled, look for `execute_tool ext_signoz_signoz_search_logs`. Successful individual calls are not written to pod stdout; catalog-ready logs are about discovery only.

## Read the discovery logs

| Log or field | What it means / what to check |
| --- | --- |
| `MCP catalog unavailable`, `stage=credentials` | Check that the exact secret environment variable is populated. Omit `auth` if the route genuinely needs no token. |
| `stage=initialize`, transport reason | Check DNS, egress policy, scheme, certificate trust, and port from NERV's network. `https_endpoint_speaks_http` means the URL uses TLS against a plaintext listener. |
| `reason=unexpected_http_status` | Check `http_status` and `stage`. A 401/403 points to route auth; a redirect or 404/405 points to route matching or transport. NERV does not follow redirects. A 200 at `initialized_notification` is still wrong; NERV expects 202. |
| `protocol_version_mismatch` or `missing_tools_capability` | The initialize response didn't negotiate the required version or advertise tools. Check the actual RPC result, not just HTTP status. |
| `page_limit`, `catalog_byte_limit`, or `deadline_exceeded` | Discovery did not finish within its bounds: up to 32 list pages, 4 MiB combined list responses, and the tighter of the server/tool timeout and 10 seconds. Scope the upstream route, not just NERV's allowlist. No partial catalog is published. |
| `MCP catalog has no usable tools`, `missing_allowed_tools > 0` | Discovery worked, but some exact names were absent. Check the direct backend versus gateway-prefixed names and the route's access policy. |
| `rejected_allowed_tools > 0` | Names matched but definitions were rejected. Check `MCP tool definition rejected` for the allowlisted `tool`, `reason`, and known schema `keyword` when available (up to 16 details per catalog change). Compare the same route's live `inputSchema` with the [supported projection and size caps](configuration.md#optional-mcp-tools). NERV does not log the schema or compiler payload. |
| Catalog ready, but no MCP evidence | Use a new investigation and verify the model chose the alias. If it did but the outcome failed, inspect the investigation evidence and tool span rather than relying on discovery logs. |

Discovery logs carry stage, reason, and optional status/page/limit fields, not endpoint URLs, bearer tokens, session IDs, cursors, or response bodies.

To back out an MCP rollout, revert that overlay's MCP changes or disable MCP and remove any server entries that the running image cannot parse. Server entries are validated even when disabled. Native-only investigations do not require an MCP backend.
