package kubernetes

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var nodeMetricsGVR = schema.GroupVersionResource{Group: "metrics.k8s.io", Version: "v1beta1", Resource: "nodes"}

const (
	nodeMetricsSource = "metrics.k8s.io/v1beta1 NodeMetrics + " + nodeStatusSource
	// Sample freshness policy for interpreting an on-demand observation, not an alert threshold.
	nodeMetricsMaxAge    = 2 * time.Minute
	nodeMetricsClockSkew = 30 * time.Second
)

type nodeMetricResource struct {
	Usage                *int64   `json:"usage"`
	Capacity             *int64   `json:"capacity"`
	Allocatable          *int64   `json:"allocatable"`
	PercentOfCapacity    *float64 `json:"percent_of_capacity"`
	PercentOfAllocatable *float64 `json:"percent_of_allocatable"`
}

type nodeMetricSample struct {
	Name         string     `json:"name"`
	SampleStatus string     `json:"sample_status"`
	Timestamp    *time.Time `json:"timestamp,omitempty"`
	Window       string     `json:"window,omitempty"`
}

type nodeMetricItem struct {
	nodeMetricSample
	CPUMillicores         nodeMetricResource `json:"cpu_millicores"`
	MemoryWorkingSetBytes nodeMetricResource `json:"memory_working_set_bytes"`
}

type nodeMetricsCoverage struct {
	nodeObservation
	EligibleNodeCount   int `json:"eligible_node_count"`
	MeasuredNodeCount   int `json:"measured_node_count"`
	FreshNodeCount      int `json:"fresh_node_count"`
	StaleNodeCount      int `json:"stale_node_count"`
	MissingNodeCount    int `json:"missing_node_count"`
	InvalidNodeCount    int `json:"invalid_node_count"`
	UnobservedNodeCount int `json:"unobserved_node_count"`
	MaxSampleAgeSeconds int `json:"max_sample_age_seconds"`
}

type nodeMetricsResult struct {
	nodeMetricsCoverage
	Items []nodeMetricItem `json:"items"`
}

type nodeMetricsListArgs struct {
	SortBy   string `json:"sort_by"`
	Limit    int    `json:"limit"`
	MaxBytes int    `json:"max_bytes"`
}

var nodeMetricSorts = [...]string{"cpu_usage", "memory_usage", "cpu_percent_of_capacity", "memory_percent_of_capacity"}

type nodeMetricListItem struct {
	nodeMetricSample
	CPUMillicores           *int64   `json:"cpu_millicores"`
	MemoryWorkingSetBytes   *int64   `json:"memory_working_set_bytes"`
	CPUPercentOfCapacity    *float64 `json:"cpu_percent_of_capacity"`
	MemoryPercentOfCapacity *float64 `json:"memory_percent_of_capacity"`
	Rank                    int      `json:"rank,omitempty"`
}

type nodeMetricsListResult struct {
	nodeMetricsCoverage
	SortBy            string               `json:"sort_by"`
	RankableNodeCount int                  `json:"rankable_node_count"`
	RankingComplete   bool                 `json:"ranking_complete"`
	Items             []nodeMetricListItem `json:"items"`
}

func (c *Client) getNodeMetrics(ctx context.Context, args nodeArgs) (string, error) {
	result, err := c.collectNodeMetrics(ctx, args.Name)
	if err != nil {
		return "", err
	}
	return encodeNodeRows(result.Items, 1, args.MaxBytes, func(items []nodeMetricItem) any {
		out := result
		out.Items = items
		out.setCoverage(len(items), len(result.Items), result.FreshNodeCount == len(result.Items))
		return out
	})
}

func (c *Client) listNodeMetrics(ctx context.Context, args nodeMetricsListArgs) (string, error) {
	report, err := c.collectNodeMetrics(ctx, "")
	if err != nil {
		return "", err
	}
	rows, rankable := rankNodeMetrics(report.Items, args.SortBy)
	result := nodeMetricsListResult{
		nodeMetricsCoverage: report.nodeMetricsCoverage, SortBy: args.SortBy, RankableNodeCount: rankable,
		RankingComplete: report.CountComplete && rankable == report.EligibleNodeCount,
	}
	return encodeNodeRows(rows, args.Limit, args.MaxBytes, func(items []nodeMetricListItem) any {
		out := result
		out.Items = items
		out.setCoverage(len(items), len(rows), report.FreshNodeCount == len(rows))
		return out
	})
}

// Rank the full observed population before applying any detail or byte limit.
func rankNodeMetrics(items []nodeMetricItem, sortBy string) ([]nodeMetricListItem, int) {
	byPercent := sortBy == "cpu_percent_of_capacity" || sortBy == "memory_percent_of_capacity"
	rankValue := func(row nodeMetricItem) (nodeMetricResource, bool) {
		value := row.CPUMillicores
		if sortBy == "memory_usage" || sortBy == "memory_percent_of_capacity" {
			value = row.MemoryWorkingSetBytes
		}
		return value, row.SampleStatus == "fresh" && value.Usage != nil && (!byPercent || value.PercentOfCapacity != nil)
	}
	sort.Slice(items, func(i, j int) bool {
		a, aOK := rankValue(items[i])
		b, bOK := rankValue(items[j])
		if aOK != bOK {
			return aOK
		}
		if aOK {
			if byPercent {
				if *a.PercentOfCapacity != *b.PercentOfCapacity {
					return *a.PercentOfCapacity > *b.PercentOfCapacity
				}
			} else if *a.Usage != *b.Usage {
				return *a.Usage > *b.Usage
			}
		}
		return items[i].Name < items[j].Name
	})
	rows := make([]nodeMetricListItem, 0, len(items))
	rankable := 0
	for _, item := range items {
		row := nodeMetricListItem{
			nodeMetricSample: item.nodeMetricSample,
			CPUMillicores:    item.CPUMillicores.Usage, MemoryWorkingSetBytes: item.MemoryWorkingSetBytes.Usage,
			CPUPercentOfCapacity: item.CPUMillicores.PercentOfCapacity, MemoryPercentOfCapacity: item.MemoryWorkingSetBytes.PercentOfCapacity,
		}
		if _, ok := rankValue(item); ok {
			rankable++
			row.Rank = rankable
		}
		rows = append(rows, row)
	}
	return rows, rankable
}

func (c *Client) collectNodeMetrics(ctx context.Context, name string) (nodeMetricsResult, error) {
	if c.dynamic == nil {
		return nodeMetricsResult{}, fmt.Errorf("Kubernetes Node Metrics API is unavailable: dynamic Kubernetes client is not configured")
	}
	var nodes []corev1.Node
	var samples []unstructured.Unstructured
	nodeScanComplete, metricScanComplete := true, true
	metrics := c.dynamic.Resource(nodeMetricsGVR)
	if name != "" {
		node, err := c.GetNode(ctx, name)
		if err != nil {
			return nodeMetricsResult{}, fmt.Errorf("read Node for metrics: %w", err)
		}
		nodes = []corev1.Node{*node}
		sample, err := metrics.Get(ctx, name, metav1.GetOptions{})
		if err == nil {
			samples = []unstructured.Unstructured{*sample}
		} else if !missingNamedNodeMetric(err, name) {
			return nodeMetricsResult{}, fmt.Errorf("read optional Kubernetes Node Metrics API: %w", err)
		}
	} else {
		opts := metav1.ListOptions{Limit: nodeScanLimit}
		nodeList, err := c.client.CoreV1().Nodes().List(ctx, opts)
		if err != nil {
			return nodeMetricsResult{}, fmt.Errorf("list Nodes for metrics: %w", err)
		}
		nodes, nodeScanComplete = nodeList.Items, nodeList.Continue == ""
		sampleList, err := metrics.List(ctx, opts)
		if err != nil {
			return nodeMetricsResult{}, fmt.Errorf("list optional Kubernetes Node Metrics API: %w", err)
		}
		samples, metricScanComplete = sampleList.Items, sampleList.GetContinue() == ""
	}

	observedAt := time.Now().UTC()
	result := nodeMetricsResult{
		nodeMetricsCoverage: nodeMetricsCoverage{
			nodeObservation:   nodeObservation{Source: nodeMetricsSource, ObservedAt: observedAt, CountComplete: nodeScanComplete && metricScanComplete},
			EligibleNodeCount: len(nodes), MaxSampleAgeSeconds: int(nodeMetricsMaxAge / time.Second),
		},
	}
	byName := make(map[string]*unstructured.Unstructured, len(samples))
	for i := range samples {
		name := samples[i].GetName()
		if _, duplicate := byName[name]; duplicate {
			byName[name] = nil // Don't pick an arbitrary sample for a duplicate identity.
		} else {
			byName[name] = &samples[i]
		}
	}
	rows := make([]nodeMetricItem, 0, len(nodes))
	for _, node := range nodes {
		row := nodeMetricItem{
			nodeMetricSample:      nodeMetricSample{Name: node.Name},
			CPUMillicores:         nodeMetricCapacity(node, corev1.ResourceCPU),
			MemoryWorkingSetBytes: nodeMetricCapacity(node, corev1.ResourceMemory),
		}
		if sample, ok := byName[node.Name]; ok {
			row.setSample(sample, observedAt, node.CreationTimestamp.Time)
		} else if !metricScanComplete {
			row.SampleStatus = "unobserved"
		} else {
			row.SampleStatus = "missing"
		}
		switch row.SampleStatus {
		case "fresh":
			result.FreshNodeCount++
		case "stale":
			result.StaleNodeCount++
		case "missing":
			result.MissingNodeCount++
		case "unobserved":
			result.UnobservedNodeCount++
		case "invalid":
			result.InvalidNodeCount++
		}
		rows = append(rows, row)
	}
	result.MeasuredNodeCount = result.FreshNodeCount + result.StaleNodeCount
	result.Items = rows
	return result, nil
}

// A 404 for a named sample is different from a 404 for the API/route itself.
func missingNamedNodeMetric(err error, name string) bool {
	var status apierrors.APIStatus
	if !apierrors.IsNotFound(err) || !errors.As(err, &status) {
		return false
	}
	details := status.Status().Details
	return details != nil && details.Name == name && details.Kind == nodeMetricsGVR.Resource && details.Group == nodeMetricsGVR.Group
}

func (row *nodeMetricItem) setSample(sample *unstructured.Unstructured, now, createdAt time.Time) {
	row.SampleStatus = "invalid"
	if sample == nil {
		return
	}
	timestamp, _, _ := unstructured.NestedString(sample.Object, "timestamp")
	window, _, _ := unstructured.NestedString(sample.Object, "window")
	stamp, stampErr := time.Parse(time.RFC3339Nano, timestamp)
	duration, windowErr := time.ParseDuration(window)
	if stampErr == nil {
		row.Timestamp = &stamp
	}
	if windowErr == nil && duration > 0 {
		row.Window = window
	}
	if stampErr != nil || windowErr != nil || duration <= 0 || stamp.IsZero() || stamp.After(now.Add(nodeMetricsClockSkew)) {
		return
	}
	cpu := parseNodeUsage(sample, corev1.ResourceCPU)
	memory := parseNodeUsage(sample, corev1.ResourceMemory)
	if cpu == nil || memory == nil {
		return
	}
	row.CPUMillicores.setUsage(cpu)
	row.MemoryWorkingSetBytes.setUsage(memory)
	row.SampleStatus = "fresh"
	if now.Sub(stamp) > nodeMetricsMaxAge || stamp.Before(createdAt) {
		row.SampleStatus = "stale"
	}
}

func nodeMetricCapacity(node corev1.Node, name corev1.ResourceName) nodeMetricResource {
	read := func(resources corev1.ResourceList) *int64 {
		q, ok := resources[name]
		if !ok {
			return nil
		}
		return nodeQuantityValue(q, name == corev1.ResourceCPU)
	}
	return nodeMetricResource{Capacity: read(node.Status.Capacity), Allocatable: read(node.Status.Allocatable)}
}

func parseNodeUsage(sample *unstructured.Unstructured, name corev1.ResourceName) *int64 {
	text, _, _ := unstructured.NestedString(sample.Object, "usage", string(name))
	q, err := resource.ParseQuantity(text)
	if err != nil {
		return nil
	}
	return nodeQuantityValue(q, name == corev1.ResourceCPU)
}

func nodeQuantityValue(q resource.Quantity, cpu bool) *int64 {
	value := q.AsApproximateFloat64()
	if cpu {
		value *= 1000
	}
	if q.Sign() < 0 || value >= float64(math.MaxInt64) || math.IsNaN(value) {
		return nil
	}
	if cpu {
		v := q.MilliValue()
		return &v
	}
	v := q.Value()
	return &v
}

func (r *nodeMetricResource) setUsage(usage *int64) {
	r.Usage = usage
	percent := func(denominator *int64) *float64 {
		if denominator == nil || *denominator <= 0 {
			return nil
		}
		v := float64(*usage) / float64(*denominator) * 100
		return &v
	}
	r.PercentOfCapacity = percent(r.Capacity)
	r.PercentOfAllocatable = percent(r.Allocatable)
}
