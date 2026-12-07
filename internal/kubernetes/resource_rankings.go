package kubernetes

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
)

type resourceScope struct {
	Namespace     string `json:"namespace"`
	LabelSelector string `json:"label_selector"`
	NameContains  string `json:"name_contains"`
	Limit         int    `json:"limit"`
}

type resourceRankingArgs struct {
	resourceScope
	Kind   string `json:"kind"`
	Metric string `json:"metric"`
}

func validateResourceScope(args *resourceScope) error {
	args.Namespace = normalizeOptionalNamespace(args.Namespace)
	if args.Namespace != "" {
		if err := validateNamespace(args.Namespace); err != nil {
			return err
		}
	}
	if _, err := labels.Parse(args.LabelSelector); err != nil {
		return fmt.Errorf("invalid label_selector: %w", err)
	}
	args.NameContains = strings.ToLower(strings.TrimSpace(args.NameContains))
	if len(args.NameContains) > 253 || args.Limit < 1 || args.Limit > maxDiscoveryItems {
		return fmt.Errorf("invalid name_contains or limit")
	}
	return nil
}

type resourceSampleTimes struct {
	Oldest        *time.Time `json:"oldest_sample,omitempty"`
	Newest        *time.Time `json:"newest_sample,omitempty"`
	MinWindowNS   int64      `json:"min_window_ns,omitempty"`
	MaxWindowNS   int64      `json:"max_window_ns,omitempty"`
	MissingTime   int        `json:"missing_timestamp_count"`
	MissingWindow int        `json:"missing_window_count"`
}

func (s *resourceSampleTimes) add(metric *unstructured.Unstructured) {
	text, _, _ := unstructured.NestedString(metric.Object, "timestamp")
	stamp, err := time.Parse(time.RFC3339Nano, text)
	if err != nil || stamp.IsZero() {
		s.MissingTime++
	} else {
		stamp = stamp.UTC()
		if s.Oldest == nil || stamp.Before(*s.Oldest) {
			s.Oldest = &stamp
		}
		if s.Newest == nil || stamp.After(*s.Newest) {
			s.Newest = &stamp
		}
	}
	window, _, _ := unstructured.NestedString(metric.Object, "window")
	duration, err := time.ParseDuration(window)
	if err != nil || duration <= 0 {
		s.MissingWindow++
		return
	}
	ns := duration.Nanoseconds()
	if s.MinWindowNS == 0 || ns < s.MinWindowNS {
		s.MinWindowNS = ns
	}
	if ns > s.MaxWindowNS {
		s.MaxWindowNS = ns
	}
}

type resourceRankingResult struct {
	Kind                      string                `json:"kind"`
	Metric                    string                `json:"metric"`
	Order                     string                `json:"order"`
	ObservedAt                time.Time             `json:"observed_at"`
	Complete                  bool                  `json:"complete"`
	CountComplete             bool                  `json:"count_complete"`
	ScanComplete              bool                  `json:"scan_complete"`
	EligiblePods              int                   `json:"eligible_pods"`
	MeasuredPods              int                   `json:"measured_pods"`
	EligibleContainers        int                   `json:"eligible_containers"`
	MeasuredContainers        int                   `json:"measured_containers"`
	UnmatchedMetricPods       int                   `json:"unmatched_metric_pods"`
	UnmatchedMetricContainers int                   `json:"unmatched_metric_containers"`
	InvalidUsageCount         int                   `json:"invalid_usage_count"`
	RequestedLimit            int                   `json:"requested_limit"`
	ObservedCount             int                   `json:"observed_count"`
	ReturnedCount             int                   `json:"returned_count"`
	Truncated                 bool                  `json:"truncated"`
	Samples                   resourceSampleTimes   `json:"samples"`
	Items                     []workloadUtilization `json:"items"`
}

func sortResourceUsage(items []workloadUtilization, metric string) {
	usage := func(item workloadUtilization) int64 {
		if metric == "memory" {
			return item.Memory.Usage
		}
		return item.CPU.Usage
	}
	sort.Slice(items, func(i, j int) bool {
		a, b := items[i], items[j]
		if usage(a) != usage(b) {
			return usage(a) > usage(b)
		}
		if a.Namespace != b.Namespace {
			return a.Namespace < b.Namespace
		}
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		return a.Kind < b.Kind
	})
}

type missingResourceContainer struct {
	Namespace            string `json:"namespace"`
	Pod                  string `json:"pod"`
	Container            string `json:"container"`
	MissingCPURequest    bool   `json:"missing_cpu_request"`
	MissingCPULimit      bool   `json:"missing_cpu_limit"`
	MissingMemoryRequest bool   `json:"missing_memory_request"`
	MissingMemoryLimit   bool   `json:"missing_memory_limit"`
}

type missingResourceConfigResult struct {
	ObservedAt        time.Time                  `json:"observed_at"`
	CountComplete     bool                       `json:"count_complete"`
	ScannedPods       int                        `json:"scanned_pods"`
	CheckedContainers int                        `json:"checked_containers"`
	MatchedCount      int                        `json:"matched_count"`
	ReturnedCount     int                        `json:"returned_count"`
	Truncated         bool                       `json:"truncated"`
	Items             []missingResourceContainer `json:"items"`
}

func (c *Client) listMissingResourceConfig(ctx context.Context, args resourceScope) (missingResourceConfigResult, error) {
	pods, err := c.client.CoreV1().Pods(args.Namespace).List(ctx, metav1.ListOptions{LabelSelector: args.LabelSelector, Limit: 1000})
	if err != nil {
		return missingResourceConfigResult{}, fmt.Errorf("list Pods for resource configuration: %w", err)
	}
	result := missingResourceConfigResult{ObservedAt: time.Now().UTC(), CountComplete: pods.Continue == "", Items: []missingResourceContainer{}}
	for _, pod := range pods.Items {
		if !matchesUtilizationSearch(&pod, workloadIdentity{Name: pod.Name}, args.NameContains) {
			continue
		}
		result.ScannedPods++
		for _, container := range pod.Spec.Containers {
			result.CheckedContainers++
			item := missingResourceContainer{
				Namespace: pod.Namespace, Pod: pod.Name, Container: container.Name,
				MissingCPURequest: configuredQuantity(container.Resources.Requests, corev1.ResourceCPU) == nil,
				MissingCPULimit: configuredQuantity(container.Resources.Limits, corev1.ResourceCPU) == nil,
				MissingMemoryRequest: configuredQuantity(container.Resources.Requests, corev1.ResourceMemory) == nil,
				MissingMemoryLimit: configuredQuantity(container.Resources.Limits, corev1.ResourceMemory) == nil,
			}
			if item.MissingCPURequest || item.MissingCPULimit || item.MissingMemoryRequest || item.MissingMemoryLimit {
				result.Items = append(result.Items, item)
			}
		}
	}
	sort.Slice(result.Items, func(i, j int) bool {
		a, b := result.Items[i], result.Items[j]
		if a.Namespace != b.Namespace {
			return a.Namespace < b.Namespace
		}
		if a.Pod != b.Pod {
			return a.Pod < b.Pod
		}
		return a.Container < b.Container
	})
	result.MatchedCount = len(result.Items)
	result.Items = result.Items[:min(len(result.Items), args.Limit)]
	result.ReturnedCount = len(result.Items)
	result.Truncated = result.ReturnedCount < result.MatchedCount
	return result, nil
}

func encodeResourceRows(maxBytes, rows int, candidate func(int) any) (string, error) {
	low, high := 0, rows
	var best []byte
	for low <= high {
		middle := low + (high-low)/2
		data, err := json.Marshal(map[string]any{"ok": true, "result": candidate(middle)})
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
		return "", fmt.Errorf("max_bytes too small for resource metadata")
	}
	return string(best), nil
}

func encodeRankingOutput(value resourceRankingResult, maxBytes int) (string, error) {
	return encodeResourceRows(maxBytes, len(value.Items), func(n int) any {
		candidate := value
		candidate.Items = value.Items[:n]
		candidate.ReturnedCount = n
		candidate.Truncated = n < len(value.Items)
		return candidate
	})
}

func encodeMissingConfigOutput(value missingResourceConfigResult, maxBytes int) (string, error) {
	return encodeResourceRows(maxBytes, len(value.Items), func(n int) any {
		candidate := value
		candidate.Items = value.Items[:n]
		candidate.ReturnedCount = n
		candidate.Truncated = n < value.MatchedCount
		return candidate
	})
}
