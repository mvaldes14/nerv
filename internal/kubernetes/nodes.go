package kubernetes

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
)

// Like workload discovery, scan one bounded API page. A continuation token
// makes the counts lower bounds independently of any response-size limit.
const nodeScanLimit int64 = 1000

const nodeStatusSource = "core/v1 Nodes"

type nodeInventoryArgs struct {
	Name          string `json:"name"`
	LabelSelector string `json:"label_selector"`
	Limit         int    `json:"limit"`
	MaxBytes      int    `json:"max_bytes"`
}

func (c *Client) validateNodeList(limit, maxBytes int) error {
	if limit < 1 || limit > maxDiscoveryItems {
		return fmt.Errorf("limit must be between 1 and %d", maxDiscoveryItems)
	}
	return c.validateMaxBytes(maxBytes)
}

func (c *Client) executeNodeQuery(ctx context.Context, tool, raw string) (string, error) {
	if tool == "list_nodes" {
		args := nodeInventoryArgs{Limit: 50, MaxBytes: c.defaultToolBytes()}
		if err := decodeStrict(raw, &args); err != nil {
			return "", err
		}
		if args.Name != "" {
			if err := validateName("node", args.Name); err != nil {
				return "", err
			}
		}
		if err := c.validateNodeList(args.Limit, args.MaxBytes); err != nil {
			return "", err
		}
		if len(args.LabelSelector) > 1024 {
			return "", fmt.Errorf("label_selector must be at most 1024 bytes")
		}
		selector, err := labels.Parse(args.LabelSelector)
		if err != nil {
			return "", fmt.Errorf("invalid label_selector: %w", err)
		}
		return c.listNodes(ctx, args, selector)
	}
	if tool == "get_node_metrics" {
		args := nodeArgs{MaxBytes: c.defaultToolBytes()}
		if err := decodeStrict(raw, &args); err != nil {
			return "", err
		}
		if err := validateName("node", args.Name); err != nil {
			return "", err
		}
		if err := c.validateMaxBytes(args.MaxBytes); err != nil {
			return "", err
		}
		return c.getNodeMetrics(ctx, args)
	}
	args := nodeMetricsListArgs{Limit: 50, MaxBytes: c.defaultToolBytes()}
	if err := decodeStrict(raw, &args); err != nil {
		return "", err
	}
	if !slices.Contains(nodeMetricSorts[:], args.SortBy) {
		return "", fmt.Errorf("invalid sort_by: choose cpu_usage, memory_usage, cpu_percent_of_capacity or memory_percent_of_capacity")
	}
	if err := c.validateNodeList(args.Limit, args.MaxBytes); err != nil {
		return "", err
	}
	return c.listNodeMetrics(ctx, args)
}

type nodeObservation struct {
	Source        string    `json:"source"`
	ObservedAt    time.Time `json:"observed_at"`
	CountComplete bool      `json:"count_complete"`
	ReturnedCount int       `json:"returned_count"`
	Truncated     bool      `json:"truncated"`
	Complete      bool      `json:"complete"`
}

func (o *nodeObservation) setCoverage(returned, scanned int, dataComplete bool) {
	o.ReturnedCount = returned
	o.Truncated = returned < scanned || !o.CountComplete
	o.Complete = dataComplete && !o.Truncated
}

// Fit whole rows under the byte ceiling without dropping coverage metadata.
func encodeNodeRows[T any](rows []T, limit, maxBytes int, candidate func([]T) any) (string, error) {
	low, high := 0, min(limit, len(rows))
	var best []byte
	for low <= high {
		mid := low + (high-low)/2
		data, err := json.Marshal(map[string]any{"ok": true, "result": candidate(rows[:mid])})
		if err != nil {
			return "", err
		}
		if len(data) <= maxBytes {
			best = data
			low = mid + 1
		} else {
			high = mid - 1
		}
	}
	if len(best) == 0 {
		return "", fmt.Errorf("max_bytes too small for node coverage metadata")
	}
	return string(best), nil
}

type nodeInventoryItem struct {
	Name          string                                              `json:"name"`
	Readiness     string                                              `json:"readiness"`
	Conditions    map[corev1.NodeConditionType]corev1.ConditionStatus `json:"conditions"`
	Capacity      corev1.ResourceList                                 `json:"capacity"`
	Allocatable   corev1.ResourceList                                 `json:"allocatable"`
	Unschedulable bool                                                `json:"unschedulable"`
	Roles         []string                                            `json:"roles"`
}

type nodeInventoryResult struct {
	nodeObservation
	TotalNodeCount int                 `json:"total_node_count"`
	ReadyCount     int                 `json:"ready_count"`
	NotReadyCount  int                 `json:"not_ready_count"`
	UnknownCount   int                 `json:"unknown_count"`
	Items          []nodeInventoryItem `json:"items"`
}

func (c *Client) listNodes(ctx context.Context, args nodeInventoryArgs, selector labels.Selector) (string, error) {
	opts := metav1.ListOptions{LabelSelector: args.LabelSelector, Limit: nodeScanLimit}
	if args.Name != "" {
		opts.FieldSelector = fields.OneTermEqualSelector("metadata.name", args.Name).String()
	}
	nodes, err := c.client.CoreV1().Nodes().List(ctx, opts)
	if err != nil {
		return "", fmt.Errorf("list Nodes: %w", err)
	}
	result := nodeInventoryResult{nodeObservation: nodeObservation{Source: nodeStatusSource, ObservedAt: time.Now().UTC(), CountComplete: nodes.Continue == ""}}
	rows := make([]nodeInventoryItem, 0, len(nodes.Items))
	for _, node := range nodes.Items {
		if (args.Name != "" && args.Name != node.Name) || !selector.Matches(labels.Set(node.Labels)) {
			continue
		}
		conditions := make(map[corev1.NodeConditionType]corev1.ConditionStatus, len(node.Status.Conditions))
		for _, condition := range node.Status.Conditions {
			conditions[condition.Type] = condition.Status
		}
		readiness := nodeReadiness(conditions[corev1.NodeReady])
		switch readiness {
		case "Ready":
			result.ReadyCount++
		case "NotReady":
			result.NotReadyCount++
		case "Unknown":
			result.UnknownCount++
		}
		rows = append(rows, nodeInventoryItem{
			Name: node.Name, Readiness: readiness, Conditions: conditions,
			Capacity: node.Status.Capacity, Allocatable: node.Status.Allocatable,
			Unschedulable: node.Spec.Unschedulable, Roles: nodeRoles(node.Labels),
		})
	}
	result.TotalNodeCount = len(rows)
	// Preserve non-ready details first when the output budget is tight.
	sort.Slice(rows, func(i, j int) bool {
		if (rows[i].Readiness == "Ready") != (rows[j].Readiness == "Ready") {
			return rows[i].Readiness != "Ready"
		}
		return rows[i].Name < rows[j].Name
	})
	return encodeNodeRows(rows, args.Limit, args.MaxBytes, func(items []nodeInventoryItem) any {
		result.Items = items
		result.setCoverage(len(items), len(rows), true)
		return result
	})
}

func nodeReadiness(status corev1.ConditionStatus) string {
	switch status {
	case corev1.ConditionTrue:
		return "Ready"
	case corev1.ConditionFalse:
		return "NotReady"
	default:
		return "Unknown"
	}
}

func nodeRoles(nodeLabels map[string]string) []string {
	seen := make(map[string]bool)
	for label, value := range nodeLabels {
		if role, ok := strings.CutPrefix(label, "node-role.kubernetes.io/"); ok && role != "" {
			seen[role] = true
		} else if label == "kubernetes.io/role" && value != "" {
			seen[value] = true
		}
	}
	roles := make([]string, 0, len(seen))
	for role := range seen {
		roles = append(roles, role)
	}
	sort.Strings(roles)
	return roles
}

func describeNode(node *corev1.Node) map[string]any {
	type timedCondition struct {
		conditionSummary
		LastHeartbeatTime  metav1.Time `json:"lastHeartbeatTime"`
		LastTransitionTime metav1.Time `json:"lastTransitionTime"`
	}
	conditions := make([]timedCondition, 0, len(node.Status.Conditions))
	readiness := "Unknown"
	for _, cond := range node.Status.Conditions {
		if cond.Type == corev1.NodeReady {
			readiness = nodeReadiness(cond.Status)
		}
		conditions = append(conditions, timedCondition{
			conditionSummary:  conditionSummary{Type: string(cond.Type), Status: string(cond.Status), Reason: cond.Reason, Message: cond.Message},
			LastHeartbeatTime: cond.LastHeartbeatTime, LastTransitionTime: cond.LastTransitionTime,
		})
	}
	info := node.Status.NodeInfo
	return map[string]any{
		"source": nodeStatusSource, "observed_at": time.Now().UTC(),
		"name": node.Name, "uid": node.UID, "createdAt": node.CreationTimestamp,
		"readiness": readiness, "host_reachability": "not_measured", "conditions": conditions,
		"unschedulable": node.Spec.Unschedulable, "taints": node.Spec.Taints, "roles": nodeRoles(node.Labels),
		"capacity": node.Status.Capacity, "allocatable": node.Status.Allocatable,
		"kubeletVersion": info.KubeletVersion, "containerRuntimeVersion": info.ContainerRuntimeVersion,
		"operatingSystem": info.OperatingSystem, "osImage": info.OSImage, "architecture": info.Architecture,
	}
}
