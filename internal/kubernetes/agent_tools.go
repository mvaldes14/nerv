package kubernetes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	kvalidation "k8s.io/apimachinery/pkg/util/validation"

	"github.com/mvaldes14/nerv/internal/investigation"
	"github.com/mvaldes14/nerv/internal/telemetry"
)

const (
	maxDiscoveryItems           = 200
	maxResourceUtilizationBytes = 12 * 1024
)

func objectSchema(properties map[string]any, required ...string) map[string]any {
	return map[string]any{"type": "object", "additionalProperties": false, "properties": properties, "required": required}
}

func (c *Client) Definitions() []investigation.ToolDefinition {
	maxBytes := c.maxToolBytes
	if maxBytes <= 0 {
		maxBytes = maxEvidenceBytes
	}
	maxTail := c.maxLogTailLines
	if maxTail <= 0 {
		maxTail = 1000
	}
	stringField := func(max int, description string) map[string]any {
		return map[string]any{"type": "string", "maxLength": max, "description": description}
	}
	maxBytesField := map[string]any{"type": "integer", "minimum": 256, "maximum": maxBytes}
	utilizationMaxBytesField := map[string]any{"type": "integer", "minimum": 256, "maximum": min(maxBytes, maxResourceUtilizationBytes)}
	definitions := []investigation.ToolDefinition{
		{Type: "function", Function: investigation.ToolFunction{Name: "get_cluster_health", Description: "Current cluster object-health summary: Node, Pod, controller and Warning-event counts/details with independent coverage. Counts are definitive only for complete sections; no live metrics or control-plane health check.", Strict: true, Parameters: objectSchema(map[string]any{
			"warning_limit": map[string]any{"description": "Maximum event detail rows to return; use a small number unless more detail is requested.", "type": "integer", "minimum": 0, "maximum": 50}, "max_bytes": maxBytesField,
		}, "warning_limit", "max_bytes")}},
		{Type: "function", Function: investigation.ToolFunction{Name: "get_resource_utilization", Description: "Current Pod CPU/memory usage, requests/limits, workload aggregates, separate CPU/memory leaders, and top five measured memory-limit ratios. Not a ranking; check coverage fields. Missing limits are not zero usage. Point-in-time; Metrics API may be unavailable.", Strict: true, Parameters: objectSchema(map[string]any{
			"namespace": stringField(253, "Exact namespace, or empty for all namespaces."), "label_selector": stringField(1024, "Kubernetes label selector; empty for no filter. Do not invent selectors."), "name_contains": stringField(253, "Case-insensitive substring of Pod name, owning workload name or label values; empty for no filter."), "limit": map[string]any{"description": "Maximum workload detail rows, not the number scanned; use a small value when only leaders or ratios are requested.", "type": "integer", "minimum": 1, "maximum": maxDiscoveryItems}, "max_bytes": utilizationMaxBytesField,
		}, "namespace", "label_selector", "name_contains", "limit", "max_bytes")}},
		{Type: "function", Function: investigation.ToolFunction{Name: "rank_resource_usage", Description: "Top-N current absolute CPU or memory usage, by Pod or owning workload; rows sorted descending. Check complete and scan_complete before claiming a global leader. Not limit ratios or historical data; use get_resource_utilization for ratios.", Strict: true, Parameters: objectSchema(map[string]any{
			"namespace": stringField(253, "Exact namespace, or empty for all namespaces."), "label_selector": stringField(1024, "Kubernetes label selector; empty for no filter. Do not invent selectors."), "name_contains": stringField(253, "Case-insensitive substring of Pod name, owning workload name or label values; empty for no filter."), "kind": map[string]any{"description": "Rank individual pods or aggregate by owning workload.", "type": "string", "enum": []string{"pod", "workload"}}, "metric": map[string]any{"description": "Absolute CPU usage (millicores) or memory usage (bytes), not percent of limit.", "type": "string", "enum": []string{"cpu", "memory"}}, "limit": map[string]any{"description": "Requested top N; choose the number asked for, or 1 for a single leader.", "type": "integer", "minimum": 1, "maximum": maxDiscoveryItems},
		}, "namespace", "label_selector", "name_contains", "kind", "metric", "limit")}},
		{Type: "function", Function: investigation.ToolFunction{Name: "list_missing_resource_config", Description: "Find regular Pod containers missing CPU/memory requests or limits; explicit zero differs from absent. matched_count is exact when count_complete=true; returned_count is detail rows and may be truncated. Counts containers, not controllers.", Strict: true, Parameters: objectSchema(map[string]any{
			"namespace": stringField(253, "Exact namespace, or empty for all namespaces."), "label_selector": stringField(1024, "Kubernetes label selector; empty for no filter. Do not invent selectors."), "name_contains": stringField(253, "Case-insensitive substring of Pod name or label values; empty for no filter."), "limit": map[string]any{"description": "Maximum matching container detail rows, not the total count.", "type": "integer", "minimum": 1, "maximum": maxDiscoveryItems},
		}, "namespace", "label_selector", "name_contains", "limit")}},
		{Type: "function", Function: investigation.ToolFunction{Name: "list_workloads", Description: "Scoped workload counts/discovery and Pod status; not usage or historical counts. Counts are exact when count_complete=true despite detail truncation; zero applies only to the exact filter. Pod node assignment is not reachability. Restart filters use cumulative count and latest termination time, not interval restart counts.", Strict: true, Parameters: objectSchema(map[string]any{
			"namespace": stringField(253, "Exact namespace, or empty for all namespaces."), "kind": map[string]any{"description": "Choose the requested resource kind; all includes Pods and controllers, so do not use all for Pod counts.", "type": "string", "enum": []string{"all", "pod", "deployment", "statefulset", "daemonset"}}, "label_selector": stringField(1024, "Kubernetes label selector; empty for no filter. Do not invent selectors."), "name_contains": stringField(253, "Case-insensitive substring of resource names or label values; empty for no filter."), "node_name": stringField(253, "Exact assigned Node name for kind=pod; empty for no filter."), "pod_status": map[string]any{"description": "Pod-only filter; running is phase, ready is Ready condition; not_ready excludes succeeded Pods. Use all for non-Pod kinds.", "type": "string", "enum": []string{"all", "running", "ready", "pending", "restarting", "pending_or_restarting", "failed", "not_ready"}}, "min_restarts": map[string]any{"description": "Set 0 to disable the cumulative threshold, or a positive minimum cumulative restart count (kind=pod; supply a positive restart_window_seconds). With restarting or pending_or_restarting, threshold plus latest termination time defines restarting; with all, threshold only. Other statuses ignore the threshold.", "type": "integer", "minimum": 0, "maximum": 1000000}, "restart_window_seconds": map[string]any{"description": "Seconds since latest termination, not an interval restart count. Set 0 to disable the window when no threshold is needed; otherwise use 1-86400. The window applies only to the restarting branch of restarting or pending_or_restarting.", "type": "integer", "minimum": 0, "maximum": 86400}, "include_items": map[string]any{"description": "False for a count; true only if names or status details are needed.", "type": "boolean"}, "limit": map[string]any{"description": "Maximum returned detail rows, not the total match count; use 1 for count-only requests.", "type": "integer", "minimum": 1, "maximum": maxDiscoveryItems}, "max_bytes": maxBytesField,
		}, "namespace", "kind", "label_selector", "name_contains", "node_name", "pod_status", "min_restarts", "restart_window_seconds", "include_items", "limit", "max_bytes")}},
		{Type: "function", Function: investigation.ToolFunction{Name: "describe_resource", Description: "Current status, conditions and configured resources for one exact Pod, controller or Node. Node-specific details are better served by get_node. Not-found applies to that identity at observation time.", Strict: true, Parameters: objectSchema(map[string]any{
			"kind": map[string]any{"description": "Exact Kubernetes resource kind; use Node only with an empty namespace.", "type": "string", "enum": []string{"Pod", "Deployment", "StatefulSet", "DaemonSet", "Node"}}, "namespace": stringField(253, "Exact namespace; empty only for Node."), "name": stringField(253, "Exact resource name, not a substring."), "max_bytes": maxBytesField,
		}, "kind", "namespace", "name", "max_bytes")}},
		{Type: "function", Function: investigation.ToolFunction{Name: "list_events", Description: "Retained events for one exact Pod, controller or Node; not a historical archive. Empty results do not establish health or resolution. Use list_warning_events for namespace/cluster warnings.", Strict: true, Parameters: objectSchema(map[string]any{
			"kind": map[string]any{"description": "Exact kind of the involved resource; use Node only with an empty namespace.", "type": "string", "enum": []string{"Pod", "Deployment", "StatefulSet", "DaemonSet", "Node"}}, "namespace": stringField(253, "Exact namespace; empty only for Node."), "name": stringField(253, "Exact resource name, not a substring."), "max_bytes": maxBytesField,
		}, "kind", "namespace", "name", "max_bytes")}},
		{Type: "function", Function: investigation.ToolFunction{Name: "get_pod_logs", Description: "Bounded current logs for one exact Pod/container; logs neither execute commands nor prove root cause. Not a controller or wildcard query.", Strict: true, Parameters: logSchema(stringField, maxBytesField, maxTail)}},
		{Type: "function", Function: investigation.ToolFunction{Name: "get_previous_pod_logs", Description: "Bounded logs from the previous instance of one exact Pod/container. Not an archive; unavailable previous logs do not rule out failure. Use get_pod_logs for current logs.", Strict: true, Parameters: logSchema(stringField, maxBytesField, maxTail)}},
		{Type: "function", Function: investigation.ToolFunction{Name: "get_owner_chain", Description: "Resolve an exact Pod's owner chain. Not an inventory, health check or usage query.", Strict: true, Parameters: objectSchema(map[string]any{"namespace": stringField(253, "Exact namespace of the target."), "name": stringField(253, "Exact Pod name, not controller name."), "max_bytes": maxBytesField}, "namespace", "name", "max_bytes")}},
		{Type: "function", Function: investigation.ToolFunction{Name: "get_node", Description: "One exact Node: Ready/pressure conditions, cordon, taints, roles, versions, capacity and allocatable. Ready is not host reachability; capacity/allocatable are not usage or free resources. Use list_nodes for inventory, node metrics tools for usage.", Strict: true, Parameters: objectSchema(map[string]any{"name": stringField(253, "Exact Node name."), "max_bytes": maxBytesField}, "name", "max_bytes")}},
		{Type: "function", Function: investigation.ToolFunction{Name: "list_nodes", Description: "Bounded Node inventory/readiness counts. Counts are exact when count_complete=true. Ready is not reachability; cordon is separate. Capacity/allocatable are configured resources, not usage, free space or scheduling proof.", Strict: true, Parameters: objectSchema(map[string]any{
			"name": stringField(253, "Exact Node name, or empty for all names."), "label_selector": stringField(1024, "Kubernetes node label selector, or empty for no label filter."),
			"limit": map[string]any{"description": "Maximum node detail rows to return, not the count scan limit.", "type": "integer", "minimum": 1, "maximum": maxDiscoveryItems},
		}, "name", "label_selector", "limit")}},
		{Type: "function", Function: investigation.ToolFunction{Name: "get_node_metrics", Description: "Recent CPU and memory working set for one exact Node from optional Metrics API, with capacity/allocatable denominators. Not Pod/workload usage, OS available memory, scheduling headroom or historical/disk/network metrics.", Strict: true, Parameters: objectSchema(map[string]any{
			"name": map[string]any{"type": "string", "minLength": 1, "maxLength": 253, "description": "Exact, non-empty Node name."},
		}, "name")}},
		{Type: "function", Function: investigation.ToolFunction{Name: "list_node_metrics", Description: "Current Node CPU/memory comparison, sorted by requested absolute usage or capacity percentage before detail limit. ranking_complete requires complete scans and rankable eligible samples; otherwise top-N is among ranked observations. Not Pod/workload usage or historical data.", Strict: true, Parameters: objectSchema(map[string]any{
			"sort_by": map[string]any{"type": "string", "enum": nodeMetricSorts[:], "description": "Descending absolute CPU millicores or memory working-set bytes, or descending CPU or memory percent of configured capacity."},
			"limit":   map[string]any{"description": "Maximum detail rows to return after sorting. Use the requested N for top-N comparisons.", "type": "integer", "minimum": 1, "maximum": maxDiscoveryItems},
		}, "sort_by", "limit")}},
		{Type: "function", Function: investigation.ToolFunction{Name: "list_flux_resources", Description: "List Flux reconciliation status by kind/scope. matched_count is exact when count_complete=true, including truncated details. Complete zero answers the scoped query. Use describe_flux_resource for one object or cause.", Strict: true, Parameters: objectSchema(map[string]any{
			"kind": map[string]any{"description": "Flux resource kind to list.", "type": "string", "enum": []string{"kustomization", "helmrelease", "gitrepository", "helmrepository"}}, "namespace": stringField(253, "Exact namespace, or empty for all namespaces."), "status": map[string]any{"description": "not_ready filters non-ready objects; all lists all statuses.", "type": "string", "enum": []string{"all", "not_ready"}}, "limit": map[string]any{"description": "Maximum returned detail rows, not the total match count.", "type": "integer", "minimum": 1, "maximum": maxDiscoveryItems}, "max_bytes": maxBytesField,
		}, "kind", "namespace", "status", "limit", "max_bytes")}},
		{Type: "function", Function: investigation.ToolFunction{Name: "describe_flux_resource", Description: "Detailed reconciliation conditions, revisions, dependencies and source/artifact metadata for one Flux object. Not an inventory or controller Pod health check.", Strict: true, Parameters: objectSchema(map[string]any{
			"kind": map[string]any{"description": "Exact Flux resource kind to inspect.", "type": "string", "enum": []string{"kustomization", "helmrelease", "gitrepository", "helmrepository"}}, "namespace": stringField(253, "Exact namespace of the target."), "name": stringField(253, "Exact resource name, not a substring."), "max_bytes": maxBytesField,
		}, "kind", "namespace", "name", "max_bytes")}},
		{Type: "function", Function: investigation.ToolFunction{Name: "list_warning_events", Description: "Retained Warning events by namespace, newest first among scanned records. matched_count is exact when count_complete=true; truncated means details omitted. Not historical counts or proof of causality. Use list_events for one object.", Strict: true, Parameters: objectSchema(map[string]any{
			"namespace": stringField(253, "Exact namespace, or empty for all namespaces."), "limit": map[string]any{"description": "Maximum warning detail rows; total retained matches may be larger.", "type": "integer", "minimum": 1, "maximum": maxDiscoveryItems}, "max_bytes": maxBytesField,
		}, "namespace", "limit", "max_bytes")}},
		{Type: "function", Function: investigation.ToolFunction{Name: "get_service_dependencies", Description: "One Service's EndpointSlices, ready endpoint count and selector-matched Pod status. Does not test connectivity or request success; inspect backend details only to resolve a gap.", Strict: true, Parameters: objectSchema(map[string]any{
			"namespace": stringField(253, "Exact namespace of the target."), "name": stringField(253, "Exact resource name, not a substring."), "max_bytes": maxBytesField,
		}, "namespace", "name", "max_bytes")}},
	}
	// Byte ceilings and log-tail defaults are server policy, not model choices.
	// Keep legacy fields accepted by direct executor callers.
	for i := range definitions {
		properties := definitions[i].Function.Parameters["properties"].(map[string]any)
		delete(properties, "max_bytes")
		delete(properties, "tail_lines")
		required := definitions[i].Function.Parameters["required"].([]string)
		kept := make([]string, 0, len(required))
		for _, field := range required {
			if field != "max_bytes" && field != "tail_lines" {
				kept = append(kept, field)
			}
		}
		definitions[i].Function.Parameters["required"] = kept
	}
	return definitions
}

func logSchema(stringField func(int, string) map[string]any, maxBytesField map[string]any, maxTail int64) map[string]any {
	return objectSchema(map[string]any{
		"namespace": stringField(253, "Exact namespace of the target."), "name": stringField(253, "Exact Pod name, not controller name."), "container": stringField(253, "Exact container name; empty only for default/single-container selection."), "tail_lines": map[string]any{"type": "integer", "minimum": 1, "maximum": maxTail}, "max_bytes": maxBytesField,
	}, "namespace", "name", "container", "tail_lines", "max_bytes")
}

type clusterHealthArgs struct {
	WarningLimit int `json:"warning_limit"`
	MaxBytes     int `json:"max_bytes"`
}

type utilizationArgs struct {
	Namespace     string `json:"namespace"`
	LabelSelector string `json:"label_selector"`
	NameContains  string `json:"name_contains"`
	Limit         int    `json:"limit"`
	MaxBytes      int    `json:"max_bytes"`
	rankKind      string
	rankMetric    string
}

type listArgs struct {
	Namespace            string `json:"namespace"`
	Kind                 string `json:"kind"`
	LabelSelector        string `json:"label_selector"`
	NameContains         string `json:"name_contains"`
	NodeName             string `json:"node_name"`
	PodStatus            string `json:"pod_status"`
	MinRestarts          int32  `json:"min_restarts"`
	RestartWindowSeconds int64  `json:"restart_window_seconds"`
	IncludeItems         bool   `json:"include_items"`
	Limit                int    `json:"limit"`
	MaxBytes             int    `json:"max_bytes"`
}
type resourceArgs struct {
	Kind      string `json:"kind"`
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	MaxBytes  int    `json:"max_bytes"`
}
type logArgs struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	Container string `json:"container"`
	TailLines int64  `json:"tail_lines"`
	MaxBytes  int    `json:"max_bytes"`
}
type podArgs struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	MaxBytes  int    `json:"max_bytes"`
}
type serviceArgs struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	MaxBytes  int    `json:"max_bytes"`
}
type nodeArgs struct {
	Name     string `json:"name"`
	MaxBytes int    `json:"max_bytes"`
}
type fluxListArgs struct {
	Kind      string `json:"kind"`
	Namespace string `json:"namespace"`
	Status    string `json:"status"`
	Limit     int    `json:"limit"`
	MaxBytes  int    `json:"max_bytes"`
}
type fluxResourceArgs struct {
	Kind      string `json:"kind"`
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	MaxBytes  int    `json:"max_bytes"`
}
type namespaceListArgs struct {
	Namespace string `json:"namespace"`
	Limit     int    `json:"limit"`
	MaxBytes  int    `json:"max_bytes"`
}

func (c *Client) Execute(ctx context.Context, call investigation.ToolCall) investigation.ToolResult {
	name := strings.TrimSpace(call.Function.Name)
	ctx, span := telemetry.StartTool(ctx, name, "function", call.ID)
	result := investigation.ToolResult{CallID: call.ID, Name: name}
	content, err := c.execute(ctx, name, call.Function.Arguments)
	if err != nil {
		result.Outcome, result.FailureStage, result.ErrorClass, result.HTTPStatus = classifyKubernetesToolError(err)
		span.ToolFailure(string(result.Outcome), result.FailureStage, result.ErrorClass, result.HTTPStatus)
		span.End(err, result.ErrorClass)
		result.Error = string(result.Outcome)
		result.Content = c.errorOutput(err)
		return result
	}
	span.End(nil, "")
	result.Content = content
	return result
}

func (c *Client) execute(ctx context.Context, name, raw string) (string, error) {
	switch name {
	case "get_cluster_health":
		args := clusterHealthArgs{WarningLimit: 10, MaxBytes: c.defaultToolBytes()}
		if err := decodeStrict(raw, &args); err != nil {
			return "", err
		}
		if err := c.validateMaxBytes(args.MaxBytes); err != nil {
			return "", err
		}
		if args.WarningLimit < 0 || args.WarningLimit > 50 {
			return "", fmt.Errorf("warning_limit must be between 0 and 50")
		}
		value, err := c.getClusterHealth(ctx, args.WarningLimit)
		if err != nil {
			return "", err
		}
		return encodeClusterHealthOutput(value, args.MaxBytes)
	case "get_resource_utilization":
		args := utilizationArgs{Limit: 50, MaxBytes: min(c.defaultToolBytes(), maxResourceUtilizationBytes)}
		if err := decodeStrict(raw, &args); err != nil {
			return "", err
		}
		if err := c.validateMaxBytes(args.MaxBytes); err != nil {
			return "", err
		}
		args.MaxBytes = min(args.MaxBytes, maxResourceUtilizationBytes)
		args.Namespace = normalizeOptionalNamespace(args.Namespace)
		if args.Namespace != "" {
			if err := validateNamespace(args.Namespace); err != nil {
				return "", err
			}
		}
		if _, err := labels.Parse(args.LabelSelector); err != nil {
			return "", fmt.Errorf("invalid label_selector: %w", err)
		}
		args.NameContains = strings.ToLower(strings.TrimSpace(args.NameContains))
		if len(args.NameContains) > 253 {
			return "", fmt.Errorf("name_contains exceeds 253 bytes")
		}
		if args.Limit < 1 || args.Limit > maxDiscoveryItems {
			return "", fmt.Errorf("limit must be between 1 and %d", maxDiscoveryItems)
		}
		value, err := c.getResourceUtilization(ctx, args)
		if err != nil {
			return "", err
		}
		return encodeResourceUtilizationOutput(value, args.MaxBytes)
	case "rank_resource_usage":
		var args resourceRankingArgs
		if err := decodeStrict(raw, &args); err != nil {
			return "", err
		}
		if err := validateResourceScope(&args.resourceScope); err != nil {
			return "", err
		}
		if args.Kind != "pod" && args.Kind != "workload" {
			return "", fmt.Errorf("kind must be pod or workload")
		}
		if args.Metric != "cpu" && args.Metric != "memory" {
			return "", fmt.Errorf("metric must be cpu or memory")
		}
		value, err := c.getResourceUtilization(ctx, utilizationArgs{Namespace: args.Namespace, LabelSelector: args.LabelSelector, NameContains: args.NameContains, Limit: args.Limit, rankKind: args.Kind, rankMetric: args.Metric})
		if err != nil {
			return "", err
		}
		return encodeRankingOutput(*value.Ranking, min(c.defaultToolBytes(), maxResourceUtilizationBytes))
	case "list_missing_resource_config":
		var args resourceScope
		if err := decodeStrict(raw, &args); err != nil {
			return "", err
		}
		if err := validateResourceScope(&args); err != nil {
			return "", err
		}
		value, err := c.listMissingResourceConfig(ctx, args)
		if err != nil {
			return "", err
		}
		return encodeMissingConfigOutput(value, min(c.defaultToolBytes(), maxResourceUtilizationBytes))
	case "list_workloads":
		args := listArgs{Limit: 50, IncludeItems: true, MaxBytes: c.defaultToolBytes()}
		if err := decodeStrict(raw, &args); err != nil {
			return "", err
		}
		if err := c.validateMaxBytes(args.MaxBytes); err != nil {
			return "", err
		}
		args.Namespace = normalizeOptionalNamespace(args.Namespace)
		if args.Namespace != "" {
			if err := validateNamespace(args.Namespace); err != nil {
				return "", err
			}
		}
		switch args.Kind {
		case "all", "pod", "deployment", "statefulset", "daemonset":
		default:
			return "", fmt.Errorf("unsupported workload kind %q", args.Kind)
		}
		if args.Limit < 1 || args.Limit > maxDiscoveryItems {
			return "", fmt.Errorf("limit must be between 1 and %d", maxDiscoveryItems)
		}
		if _, err := labels.Parse(args.LabelSelector); err != nil {
			return "", fmt.Errorf("invalid label_selector: %w", err)
		}
		args.NameContains = strings.ToLower(strings.TrimSpace(args.NameContains))
		if len(args.NameContains) > 253 {
			return "", fmt.Errorf("name_contains exceeds 253 bytes")
		}
		if args.PodStatus == "" {
			args.PodStatus = "all"
		}
		switch args.PodStatus {
		case "all", "running", "ready", "pending", "restarting", "pending_or_restarting", "failed", "not_ready":
		default:
			return "", fmt.Errorf("unsupported pod_status %q", args.PodStatus)
		}
		if args.MinRestarts < 0 {
			return "", fmt.Errorf("min_restarts must not be negative")
		}
		if args.RestartWindowSeconds < 0 || args.RestartWindowSeconds > 86400 {
			return "", fmt.Errorf("restart_window_seconds must be between 0 and 86400")
		}
		if args.MinRestarts > 0 && args.RestartWindowSeconds == 0 {
			return "", fmt.Errorf("restart_window_seconds is required when min_restarts is set")
		}
		if args.Kind != "pod" && (args.PodStatus != "all" || args.MinRestarts > 0 || args.RestartWindowSeconds > 0) {
			return "", fmt.Errorf("Pod status and restart filters require kind=pod")
		}
		if args.NodeName != "" {
			if args.Kind != "pod" {
				return "", fmt.Errorf("node_name must be empty unless kind=pod")
			}
			if err := validateName("node", args.NodeName); err != nil {
				return "", err
			}
		}
		value, err := c.listWorkloads(ctx, args)
		if err != nil {
			return "", err
		}
		return encodeWorkloadOutput(value, args.MaxBytes)
	case "describe_resource", "list_events":
		args := resourceArgs{MaxBytes: c.defaultToolBytes()}
		if err := decodeStrict(raw, &args); err != nil {
			return "", err
		}
		if err := c.validateResourceArgs(args); err != nil {
			return "", err
		}
		if name == "list_events" {
			value, err := c.listResourceEvents(ctx, args)
			if err != nil {
				return "", err
			}
			return encodeResourceEventOutput(value, args.MaxBytes)
		}
		value, err := c.describeResourceValue(ctx, args.Namespace, args.Kind, args.Name)
		if err != nil {
			return "", err
		}
		return encodeToolOutput(value, args.MaxBytes)
	case "get_pod_logs", "get_previous_pod_logs":
		args := logArgs{MaxBytes: c.defaultToolBytes(), TailLines: min(c.maxLogTailLines, int64(200))}
		if err := decodeStrict(raw, &args); err != nil {
			return "", err
		}
		if err := c.validateMaxBytes(args.MaxBytes); err != nil {
			return "", err
		}
		if err := validateNamespace(args.Namespace); err != nil {
			return "", err
		}
		if err := validateName("pod", args.Name); err != nil {
			return "", err
		}
		if args.Container != "" {
			if err := validateName("container", args.Container); err != nil {
				return "", err
			}
		}
		if args.TailLines < 1 || args.TailLines > c.maxLogTailLines {
			return "", fmt.Errorf("tail_lines must be between 1 and %d", c.maxLogTailLines)
		}
		previous := name == "get_previous_pod_logs"
		value, clipped, err := c.getPodLogSample(ctx, args.Namespace, args.Name, args.Container, previous, args.TailLines)
		if err != nil {
			return "", err
		}
		return encodeLogSample(args, previous, value, clipped)
	case "get_owner_chain":
		args := podArgs{MaxBytes: c.defaultToolBytes()}
		if err := decodeStrict(raw, &args); err != nil {
			return "", err
		}
		if err := c.validateMaxBytes(args.MaxBytes); err != nil {
			return "", err
		}
		if err := validateNamespace(args.Namespace); err != nil {
			return "", err
		}
		if err := validateName("pod", args.Name); err != nil {
			return "", err
		}
		value, err := c.GetOwnerChain(ctx, args.Namespace, args.Name)
		if err != nil {
			return "", err
		}
		return encodeToolOutput(value, args.MaxBytes)
	case "list_nodes", "get_node_metrics", "list_node_metrics":
		return c.executeNodeQuery(ctx, name, raw)
	case "get_node":
		args := nodeArgs{MaxBytes: c.defaultToolBytes()}
		if err := decodeStrict(raw, &args); err != nil {
			return "", err
		}
		if err := c.validateMaxBytes(args.MaxBytes); err != nil {
			return "", err
		}
		if err := validateName("node", args.Name); err != nil {
			return "", err
		}
		node, err := c.GetNode(ctx, args.Name)
		if err != nil {
			return "", err
		}
		return encodeToolOutput(describeNode(node), args.MaxBytes)
	case "list_flux_resources":
		args := fluxListArgs{Limit: 50, MaxBytes: c.defaultToolBytes()}
		if err := decodeStrict(raw, &args); err != nil {
			return "", err
		}
		if err := c.validateMaxBytes(args.MaxBytes); err != nil {
			return "", err
		}
		args.Namespace = normalizeOptionalNamespace(args.Namespace)
		if args.Namespace != "" {
			if err := validateNamespace(args.Namespace); err != nil {
				return "", err
			}
		}
		if _, ok := fluxResourceTypes[args.Kind]; !ok {
			return "", fmt.Errorf("unsupported Flux resource kind %q", args.Kind)
		}
		if args.Status != "all" && args.Status != "not_ready" {
			return "", fmt.Errorf("status must be all or not_ready")
		}
		if args.Limit < 1 || args.Limit > maxDiscoveryItems {
			return "", fmt.Errorf("limit must be between 1 and %d", maxDiscoveryItems)
		}
		value, err := c.listFluxResources(ctx, args.Kind, args.Namespace, args.Status, args.Limit)
		if err != nil {
			return "", err
		}
		return encodeFluxListOutput(value, args.MaxBytes)
	case "describe_flux_resource":
		args := fluxResourceArgs{MaxBytes: c.defaultToolBytes()}
		if err := decodeStrict(raw, &args); err != nil {
			return "", err
		}
		if err := c.validateMaxBytes(args.MaxBytes); err != nil {
			return "", err
		}
		if err := validateNamespace(args.Namespace); err != nil {
			return "", err
		}
		if err := validateName("Flux resource", args.Name); err != nil {
			return "", err
		}
		if _, ok := fluxResourceTypes[args.Kind]; !ok {
			return "", fmt.Errorf("unsupported Flux resource kind %q", args.Kind)
		}
		value, err := c.describeFluxResource(ctx, args.Kind, args.Namespace, args.Name)
		if err != nil {
			return "", err
		}
		return encodeToolOutput(value, args.MaxBytes)
	case "list_warning_events":
		args := namespaceListArgs{Limit: 50, MaxBytes: c.defaultToolBytes()}
		if err := decodeStrict(raw, &args); err != nil {
			return "", err
		}
		if err := c.validateMaxBytes(args.MaxBytes); err != nil {
			return "", err
		}
		args.Namespace = normalizeOptionalNamespace(args.Namespace)
		if args.Namespace != "" {
			if err := validateNamespace(args.Namespace); err != nil {
				return "", err
			}
		}
		if args.Limit < 1 || args.Limit > maxDiscoveryItems {
			return "", fmt.Errorf("limit must be between 1 and %d", maxDiscoveryItems)
		}
		value, err := c.listWarningEvents(ctx, args.Namespace, args.Limit)
		if err != nil {
			return "", err
		}
		return encodeWarningEventOutput(value, args.MaxBytes)
	case "get_service_dependencies":
		args := serviceArgs{MaxBytes: c.defaultToolBytes()}
		if err := decodeStrict(raw, &args); err != nil {
			return "", err
		}
		if err := c.validateMaxBytes(args.MaxBytes); err != nil {
			return "", err
		}
		if err := validateNamespace(args.Namespace); err != nil {
			return "", err
		}
		if err := validateName("service", args.Name); err != nil {
			return "", err
		}
		value, err := c.getServiceDependencies(ctx, args.Namespace, args.Name)
		if err != nil {
			return "", err
		}
		return encodeToolOutput(value, args.MaxBytes)
	default:
		return "", fmt.Errorf("unknown or unapproved tool %q", name)
	}
}

func decodeStrict(raw string, target any) error {
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return fmt.Errorf("invalid tool arguments: %w", err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return fmt.Errorf("invalid tool arguments: trailing JSON")
	}
	return nil
}

func (c *Client) validateResourceArgs(args resourceArgs) error {
	if err := c.validateMaxBytes(args.MaxBytes); err != nil {
		return err
	}
	kind := strings.ToLower(args.Kind)
	switch kind {
	case "pod", "deployment", "statefulset", "daemonset":
		if err := validateNamespace(args.Namespace); err != nil {
			return err
		}
	case "node":
		if args.Namespace != "" {
			return fmt.Errorf("namespace must be empty for Node")
		}
	default:
		return fmt.Errorf("unsupported Kubernetes resource kind %q", args.Kind)
	}
	return validateName(kind, args.Name)
}

// The configured cap is a hard maximum. Ordinary model calls use a smaller
// default to leave room for synthesis and additional evidence.
func (c *Client) defaultToolBytes() int {
	return min(c.maxToolBytes, 8192)
}

func (c *Client) validateMaxBytes(value int) error {
	if value < 256 || value > c.maxToolBytes {
		return fmt.Errorf("max_bytes must be between 256 and %d", c.maxToolBytes)
	}
	return nil
}

func normalizeOptionalNamespace(value string) string {
	value = strings.TrimSpace(value)
	if strings.EqualFold(value, "all") {
		return ""
	}
	return value
}

func validateNamespace(value string) error {
	if value == "" {
		return fmt.Errorf("namespace is required")
	}
	if errors := kvalidation.IsDNS1123Label(value); len(errors) > 0 {
		return fmt.Errorf("invalid namespace %q", value)
	}
	return nil
}

func validateName(kind, value string) error {
	if value == "" {
		return fmt.Errorf("%s name is required", kind)
	}
	if errors := kvalidation.IsDNS1123Subdomain(value); len(errors) > 0 {
		return fmt.Errorf("invalid %s name %q", kind, value)
	}
	return nil
}

func classifyKubernetesToolError(err error) (investigation.EvidenceOutcome, string, string, int) {
	stage, class, status := "execute", "execution_error", 0
	if apierrors.IsForbidden(err) {
		return investigation.EvidenceForbidden, stage, "forbidden", 403
	}
	if apierrors.IsNotFound(err) {
		return investigation.EvidenceUnavailable, stage, "not_found", 404
	}
	if apierrors.IsTimeout(err) || apierrors.IsServerTimeout(err) || errors.Is(err, context.DeadlineExceeded) {
		return investigation.EvidenceTimeout, stage, "timeout", 0
	}
	if apierrors.IsBadRequest(err) || apierrors.IsInvalid(err) {
		return investigation.EvidenceInvalidArguments, "validate", "invalid_arguments", 400
	}
	if apierrors.IsServiceUnavailable(err) {
		return investigation.EvidenceUnavailable, stage, "unavailable", 503
	}
	message := strings.ToLower(err.Error())
	if strings.Contains(message, "unavailable") {
		return investigation.EvidenceUnavailable, stage, "unavailable", 0
	}
	if strings.Contains(message, "invalid") || strings.Contains(message, "unsupported") || strings.Contains(message, "must be") || strings.Contains(message, "required") {
		return investigation.EvidenceInvalidArguments, "validate", "invalid_arguments", 0
	}
	return investigation.EvidenceExecutionError, stage, class, status
}

func (c *Client) errorOutput(err error) string {
	outcome, stage, class, status := classifyKubernetesToolError(err)
	value := map[string]any{"ok": false, "outcome": outcome, "failure_stage": stage, "error_class": class, "http_status": status}
	if outcome == investigation.EvidenceInvalidArguments && status == 0 {
		message := err.Error()
		switch {
		case message == "namespace is required" || strings.HasPrefix(message, "invalid namespace "):
			value["validation_hint"] = "Supply a valid, nonempty namespace for exact namespaced resource reads."
		case message == "pod name is required" || strings.HasPrefix(message, "invalid pod name "):
			value["validation_hint"] = "Supply an exact valid Pod name; discover named Pods with list_workloads include_items=true."
		case strings.HasPrefix(message, "invalid container name "):
			value["validation_hint"] = "Supply a valid container name observed in the Pod status."
		case strings.HasPrefix(message, "tail_lines must be between "):
			value["validation_hint"] = "Omit tail_lines to use the server default."
		case strings.HasPrefix(message, "max_bytes must be between "):
			value["validation_hint"] = "Omit max_bytes to use the server default."
		case strings.HasPrefix(message, "invalid tool arguments:"):
			value["validation_hint"] = "Use the advertised tool schema and correct JSON types; omit unadvertised operational fields."
		}
	}
	data, _ := json.Marshal(value)
	return boundJSONBytes(data, min(c.maxToolBytes, 4096))
}

func encodeClusterHealthOutput(value clusterHealthResult, maxBytes int) (string, error) {
	allNodes := value.Nodes.Unhealthy
	allPods := value.Pods.Unhealthy
	allDeployments := value.Deployments.Unhealthy
	allStatefulSets := value.StatefulSets.Unhealthy
	allDaemonSets := value.DaemonSets.Unhealthy
	allWarnings := value.WarningEvents.Items
	totalDetails := len(allNodes) + len(allPods) + len(allDeployments) + len(allStatefulSets) + len(allDaemonSets) + len(allWarnings)

	candidateFor := func(detailLimit int) clusterHealthResult {
		candidate := value
		remaining := detailLimit
		take := func(length int) int {
			count := min(remaining, length)
			remaining -= count
			return count
		}
		n := take(len(allNodes))
		candidate.Nodes.Unhealthy = allNodes[:n]
		candidate.Nodes.DetailsReturned = n
		candidate.Nodes.DetailsTruncated = n < value.Nodes.UnhealthyCount
		n = take(len(allPods))
		candidate.Pods.Unhealthy = allPods[:n]
		candidate.Pods.DetailsReturned = n
		candidate.Pods.DetailsTruncated = n < value.Pods.UnhealthyCount
		n = take(len(allDeployments))
		candidate.Deployments.Unhealthy = allDeployments[:n]
		candidate.Deployments.DetailsReturned = n
		candidate.Deployments.DetailsTruncated = n < value.Deployments.UnhealthyCount
		n = take(len(allStatefulSets))
		candidate.StatefulSets.Unhealthy = allStatefulSets[:n]
		candidate.StatefulSets.DetailsReturned = n
		candidate.StatefulSets.DetailsTruncated = n < value.StatefulSets.UnhealthyCount
		n = take(len(allDaemonSets))
		candidate.DaemonSets.Unhealthy = allDaemonSets[:n]
		candidate.DaemonSets.DetailsReturned = n
		candidate.DaemonSets.DetailsTruncated = n < value.DaemonSets.UnhealthyCount
		n = take(len(allWarnings))
		candidate.WarningEvents.Items = allWarnings[:n]
		candidate.WarningEvents.ReturnedCount = n
		candidate.WarningEvents.Truncated = value.WarningEvents.Truncated || n < len(allWarnings)
		return candidate
	}

	low, high := 0, totalDetails
	var best []byte
	for low <= high {
		middle := low + (high-low)/2
		data, err := json.Marshal(map[string]any{"ok": true, "result": candidateFor(middle)})
		if err != nil {
			return "", err
		}
		if len(data) <= maxBytes {
			best = data
			low = middle + 1
		} else {
			high = middle - 1
		}
	}
	if len(best) == 0 {
		return "", fmt.Errorf("max_bytes too small for cluster health metadata")
	}
	return string(best), nil
}

func encodeWorkloadOutput(value workloadListResult, maxBytes int) (string, error) {
	allItems := value.Items
	low, high := 0, len(allItems)
	var best []byte
	for low <= high {
		middle := low + (high-low)/2
		candidate := value
		candidate.Items = allItems[:middle]
		candidate.ReturnedCount = middle
		candidate.Truncated = value.Truncated || middle < len(allItems)
		data, err := json.Marshal(map[string]any{"ok": true, "result": candidate})
		if err != nil {
			return "", err
		}
		if len(data) <= maxBytes {
			best = data
			low = middle + 1
		} else {
			high = middle - 1
		}
	}
	if len(best) == 0 {
		return "", fmt.Errorf("max_bytes too small for workload metadata")
	}
	return string(best), nil
}

func encodeResourceUtilizationOutput(value resourceUtilizationResult, maxBytes int) (string, error) {
	allWorkloads := value.Workloads
	allRisks := value.MemoryLimitRisk.Items
	for riskCount := len(allRisks); riskCount >= 0; riskCount-- {
		low, high := 0, len(allWorkloads)
		var best []byte
		for low <= high {
			middle := low + (high-low)/2
			candidate := value
			candidate.Workloads = allWorkloads[:middle]
			candidate.ReturnedCount = middle
			candidate.Truncated = value.Truncated || middle < len(allWorkloads)
			candidate.MemoryLimitRisk.Items = allRisks[:riskCount]
			candidate.MemoryLimitRisk.ReturnedCount = riskCount
			candidate.MemoryLimitRisk.Truncated = value.MemoryLimitRisk.Truncated || riskCount < len(allRisks)
			data, err := json.Marshal(map[string]any{"ok": true, "result": candidate})
			if err != nil {
				return "", err
			}
			if len(data) <= maxBytes {
				best = data
				low = middle + 1
			} else {
				high = middle - 1
			}
		}
		if len(best) > 0 {
			return string(best), nil
		}
	}
	return "", fmt.Errorf("max_bytes too small for resource utilization metadata")
}

// Bound detail rows without replacing the structured warning metadata with a preview.
func encodeWarningEventOutput(value warningEventListResult, maxBytes int) (string, error) {
	allItems := value.Items
	low, high := 0, len(allItems)
	var best []byte
	for low <= high {
		middle := low + (high-low)/2
		candidate := value
		candidate.Items = allItems[:middle]
		candidate.ReturnedCount = middle
		candidate.Truncated = value.Truncated || middle < len(allItems)
		data, err := json.Marshal(map[string]any{"ok": true, "result": candidate})
		if err != nil {
			return "", err
		}
		if len(data) <= maxBytes {
			best = data
			low = middle + 1
		} else {
			high = middle - 1
		}
	}
	if len(best) == 0 {
		return "", fmt.Errorf("max_bytes too small for warning event metadata")
	}
	return string(best), nil
}

func encodeToolOutput(value any, maxBytes int) (string, error) {
	data, err := json.Marshal(map[string]any{"ok": true, "result": value})
	if err != nil {
		return "", err
	}
	return boundJSONBytes(data, maxBytes), nil
}

func encodeRawToolOutput(value string, maxBytes int) (string, error) {
	var raw json.RawMessage
	if json.Valid([]byte(value)) {
		raw = json.RawMessage(value)
	} else {
		raw, _ = json.Marshal(value)
	}
	data, err := json.Marshal(map[string]any{"ok": true, "result": raw})
	if err != nil {
		return "", err
	}
	return boundJSONBytes(data, maxBytes), nil
}

// Oversized structured values must never masquerade as successful JSON
// string previews. Preserve whole top-level fields, with an explicit outer
// truncation flag; otherwise return a typed capability gap.
func boundJSONBytes(data []byte, maxBytes int) string {
	failure := `{"ok":false,"truncated":true,"error_class":"output_limit"}`
	fail := func() string {
		if maxBytes <= 0 || len(failure) <= maxBytes {
			return failure
		}
		return ""
	}
	if !json.Valid(data) {
		return fail()
	}
	if maxBytes <= 0 || len(data) <= maxBytes {
		return string(data)
	}
	var envelope struct {
		OK     bool            `json:"ok"`
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil || !envelope.OK {
		return fail()
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(envelope.Result, &fields); err != nil || fields == nil {
		return fail()
	}
	kept := map[string]json.RawMessage{}
	keys := make([]string, 0, len(fields))
	for key := range fields {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	priority := []string{"kind", "namespace", "name", "phase", "ready", "observed_at", "count_complete", "matched_count", "returned_count", "ready_endpoint_count", "complete"}
	keys = append(priority, keys...)
	var best []byte
	for _, key := range keys {
		field, exists := fields[key]
		if !exists {
			continue
		}
		if _, exists := kept[key]; exists {
			continue
		}
		kept[key] = field
		candidate, err := json.Marshal(map[string]any{"ok": true, "truncated": true, "original_bytes": len(data), "result": kept})
		if err == nil && len(candidate) <= maxBytes {
			best = candidate
		} else {
			delete(kept, key)
		}
	}
	if len(best) > 0 {
		return string(best)
	}
	return fail()
}

type workloadListResult struct {
	ObservedAt     time.Time `json:"observed_at"`
	MatchedCount   int       `json:"matched_count"`
	ReturnedCount  int       `json:"returned_count"`
	Truncated      bool      `json:"truncated"`
	CountComplete  bool      `json:"count_complete"`
	PerKindScanned int       `json:"per_kind_scan_limit"`
	ItemsIncluded  bool      `json:"items_included"`
	Items          []any     `json:"items"`
}

func (c *Client) listWorkloads(ctx context.Context, args listArgs) (workloadListResult, error) {
	const queryLimit int64 = 1000
	observedAt := time.Now().UTC()
	result := workloadListResult{ObservedAt: observedAt, Items: make([]any, 0, args.Limit), CountComplete: true, PerKindScanned: int(queryLimit), ItemsIncluded: args.IncludeItems}
	appendValue := func(kind, name string, resourceLabels map[string]string, value any) {
		if !matchesResourceSearch(name, resourceLabels, args.NameContains) {
			return
		}
		result.MatchedCount++
		if !args.IncludeItems {
			return
		}
		if len(result.Items) >= args.Limit {
			result.Truncated = true
			return
		}
		result.Items = append(result.Items, map[string]any{"kind": kind, "resource": value})
	}
	markIncomplete := func(continueToken string) {
		if continueToken != "" {
			result.CountComplete = false
			result.Truncated = true
		}
	}
	want := func(kind string) bool { return args.Kind == "all" || strings.EqualFold(args.Kind, kind) }
	if want("pod") {
		opts := metav1.ListOptions{LabelSelector: args.LabelSelector, Limit: queryLimit}
		if args.NodeName != "" {
			opts.FieldSelector = fields.OneTermEqualSelector("spec.nodeName", args.NodeName).String()
		}
		items, err := c.client.CoreV1().Pods(args.Namespace).List(ctx, opts)
		if err != nil {
			return workloadListResult{}, err
		}
		markIncomplete(items.Continue)
		for i := range items.Items {
			pod := &items.Items[i]
			// Also enforce the filter for clients that don't honor Pod field selectors.
			if args.NodeName != "" && pod.Spec.NodeName != args.NodeName {
				continue
			}
			ready := false
			for _, condition := range pod.Status.Conditions {
				if condition.Type == "Ready" && condition.Status == "True" {
					ready = true
					break
				}
			}
			containers, restarts, currentlyRestarting, latestTermination := summarizeAgentContainerStatuses(pod.Status.ContainerStatuses)
			if !matchesPodStatus(string(pod.Status.Phase), ready, restarts, currentlyRestarting, latestTermination, args.PodStatus, args.MinRestarts, time.Duration(args.RestartWindowSeconds)*time.Second, observedAt) {
				continue
			}
			appendValue("Pod", pod.Name, pod.Labels, map[string]any{"name": pod.Name, "namespace": pod.Namespace, "phase": pod.Status.Phase, "ready": ready, "restarts": restarts, "currently_restarting": currentlyRestarting, "containers": containers, "node": pod.Spec.NodeName, "workload": workloadForPod(pod, nil)})
		}
	}
	if want("deployment") {
		items, err := c.client.AppsV1().Deployments(args.Namespace).List(ctx, metav1.ListOptions{LabelSelector: args.LabelSelector, Limit: queryLimit})
		if err != nil {
			return workloadListResult{}, err
		}
		markIncomplete(items.Continue)
		for i := range items.Items {
			item := &items.Items[i]
			appendValue("Deployment", item.Name, item.Labels, map[string]any{"name": item.Name, "namespace": item.Namespace, "replicas": item.Status.Replicas, "ready_replicas": item.Status.ReadyReplicas, "available_replicas": item.Status.AvailableReplicas})
		}
	}
	if want("statefulset") {
		items, err := c.client.AppsV1().StatefulSets(args.Namespace).List(ctx, metav1.ListOptions{LabelSelector: args.LabelSelector, Limit: queryLimit})
		if err != nil {
			return workloadListResult{}, err
		}
		markIncomplete(items.Continue)
		for i := range items.Items {
			item := &items.Items[i]
			appendValue("StatefulSet", item.Name, item.Labels, map[string]any{"name": item.Name, "namespace": item.Namespace, "replicas": item.Status.Replicas, "ready_replicas": item.Status.ReadyReplicas, "current_replicas": item.Status.CurrentReplicas})
		}
	}
	if want("daemonset") {
		items, err := c.client.AppsV1().DaemonSets(args.Namespace).List(ctx, metav1.ListOptions{LabelSelector: args.LabelSelector, Limit: queryLimit})
		if err != nil {
			return workloadListResult{}, err
		}
		markIncomplete(items.Continue)
		for i := range items.Items {
			item := &items.Items[i]
			appendValue("DaemonSet", item.Name, item.Labels, map[string]any{"name": item.Name, "namespace": item.Namespace, "desired": item.Status.DesiredNumberScheduled, "ready": item.Status.NumberReady, "available": item.Status.NumberAvailable})
		}
	}
	result.ReturnedCount = len(result.Items)
	return result, nil
}

func matchesResourceSearch(name string, resourceLabels map[string]string, needle string) bool {
	if needle == "" || strings.Contains(strings.ToLower(name), needle) {
		return true
	}
	for _, value := range resourceLabels {
		if strings.Contains(strings.ToLower(value), needle) {
			return true
		}
	}
	return false
}

func summarizeAgentContainerStatuses(statuses []corev1.ContainerStatus) ([]map[string]any, int32, bool, time.Time) {
	containers := make([]map[string]any, 0, len(statuses))
	var totalRestarts int32
	currentlyRestarting := false
	latestTermination := time.Time{}
	for _, status := range statuses {
		totalRestarts += status.RestartCount
		state := "unknown"
		reason := ""
		if status.State.Waiting != nil {
			state = "waiting"
			reason = status.State.Waiting.Reason
			switch reason {
			case "CrashLoopBackOff", "RunContainerError", "StartError":
				currentlyRestarting = true
			}
		} else if status.State.Running != nil {
			state = "running"
		} else if status.State.Terminated != nil {
			state = "terminated"
			reason = status.State.Terminated.Reason
		}
		summary := map[string]any{
			"name": status.Name, "ready": status.Ready, "restart_count": status.RestartCount,
			"state": state, "reason": reason,
		}
		if status.LastTerminationState.Terminated != nil {
			summary["last_termination_reason"] = status.LastTerminationState.Terminated.Reason
			if !status.LastTerminationState.Terminated.FinishedAt.IsZero() {
				finishedAt := status.LastTerminationState.Terminated.FinishedAt.Time
				summary["last_finished_at"] = finishedAt
				if finishedAt.After(latestTermination) {
					latestTermination = finishedAt
				}
			}
		}
		containers = append(containers, summary)
	}
	return containers, totalRestarts, currentlyRestarting, latestTermination
}

func matchesPodStatus(phase string, ready bool, restarts int32, currentlyRestarting bool, latestTermination time.Time, status string, minRestarts int32, restartWindow time.Duration, observedAt time.Time) bool {
	restarting := currentlyRestarting
	if minRestarts > 0 {
		recent := !latestTermination.IsZero() && observedAt.Sub(latestTermination) >= 0 && observedAt.Sub(latestTermination) <= restartWindow
		restarting = restarts >= minRestarts && recent
	}
	switch status {
	case "all", "":
		return minRestarts == 0 || restarts >= minRestarts
	case "running":
		return phase == "Running"
	case "ready":
		return ready
	case "pending":
		return phase == "Pending"
	case "restarting":
		return restarting
	case "pending_or_restarting":
		return phase == "Pending" || restarting
	case "failed":
		return phase == "Failed"
	case "not_ready":
		return !ready && phase != "Succeeded"
	default:
		return false
	}
}
