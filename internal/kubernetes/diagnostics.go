package kubernetes

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

type fluxResourceType struct {
	Kind string
	GVR  schema.GroupVersionResource
}

var fluxResourceTypes = map[string]fluxResourceType{
	"kustomization":  {Kind: "Kustomization", GVR: schema.GroupVersionResource{Group: "kustomize.toolkit.fluxcd.io", Version: "v1", Resource: "kustomizations"}},
	"helmrelease":    {Kind: "HelmRelease", GVR: schema.GroupVersionResource{Group: "helm.toolkit.fluxcd.io", Version: "v2", Resource: "helmreleases"}},
	"gitrepository":  {Kind: "GitRepository", GVR: schema.GroupVersionResource{Group: "source.toolkit.fluxcd.io", Version: "v1", Resource: "gitrepositories"}},
	"helmrepository": {Kind: "HelmRepository", GVR: schema.GroupVersionResource{Group: "source.toolkit.fluxcd.io", Version: "v1", Resource: "helmrepositories"}},
}

type fluxListResult struct {
	ObservedAt    time.Time `json:"observed_at"`
	Scope         string    `json:"scope"`
	MatchedCount  int       `json:"matched_count"`
	ReturnedCount int       `json:"returned_count"`
	Truncated     bool      `json:"truncated"`
	CountComplete bool      `json:"count_complete"`
	Items         []any     `json:"items"`
}

func (c *Client) listFluxResources(ctx context.Context, kind, namespace, status string, limit int) (fluxListResult, error) {
	if c.dynamic == nil {
		return fluxListResult{}, fmt.Errorf("Flux diagnostics are unavailable: dynamic Kubernetes client is not configured")
	}
	resourceType, ok := fluxResourceTypes[strings.ToLower(kind)]
	if !ok {
		return fluxListResult{}, fmt.Errorf("unsupported Flux resource kind %q", kind)
	}
	list, err := c.dynamic.Resource(resourceType.GVR).Namespace(namespace).List(ctx, metav1.ListOptions{Limit: 1000})
	if err != nil {
		return fluxListResult{}, fmt.Errorf("list Flux %s resources: %w", resourceType.Kind, err)
	}
	scope := "all namespaces"
	if namespace != "" {
		scope = "namespace " + namespace
	}
	result := fluxListResult{
		ObservedAt: time.Now().UTC(), Scope: scope,
		Items:     make([]any, 0, min(limit, len(list.Items))),
		Truncated: list.GetContinue() != "", CountComplete: list.GetContinue() == "",
	}
	for i := range list.Items {
		summary := summarizeFluxResource(resourceType.Kind, &list.Items[i])
		ready, _ := summary["ready"].(bool)
		if status == "not_ready" && ready {
			continue
		}
		result.MatchedCount++
		if len(result.Items) < limit {
			result.Items = append(result.Items, summary)
		} else {
			result.Truncated = true
		}
	}
	result.ReturnedCount = len(result.Items)
	return result, nil
}

func (c *Client) describeFluxResource(ctx context.Context, kind, namespace, name string) (any, error) {
	if c.dynamic == nil {
		return nil, fmt.Errorf("Flux diagnostics are unavailable: dynamic Kubernetes client is not configured")
	}
	resourceType, ok := fluxResourceTypes[strings.ToLower(kind)]
	if !ok {
		return nil, fmt.Errorf("unsupported Flux resource kind %q", kind)
	}
	resource, err := c.dynamic.Resource(resourceType.GVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("get Flux %s %s/%s: %w", resourceType.Kind, namespace, name, err)
	}
	return summarizeFluxResource(resourceType.Kind, resource), nil
}

func summarizeFluxResource(kind string, resource *unstructured.Unstructured) map[string]any {
	conditions, _, _ := unstructured.NestedSlice(resource.Object, "status", "conditions")
	conditionSummaries := make([]map[string]any, 0, len(conditions))
	ready := false
	for _, raw := range conditions {
		condition, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		summary := map[string]any{
			"type":               condition["type"],
			"status":             condition["status"],
			"reason":             condition["reason"],
			"message":            condition["message"],
			"last_transition_at": condition["lastTransitionTime"],
		}
		conditionSummaries = append(conditionSummaries, summary)
		if condition["type"] == "Ready" && condition["status"] == "True" {
			ready = true
		}
	}
	result := map[string]any{
		"api_version":        resource.GetAPIVersion(),
		"kind":               kind,
		"namespace":          resource.GetNamespace(),
		"name":               resource.GetName(),
		"generation":         resource.GetGeneration(),
		"ready":              ready,
		"conditions":         conditionSummaries,
		"deletion_timestamp": resource.GetDeletionTimestamp(),
	}
	copyNestedField(result, resource.Object, "observed_generation", "status", "observedGeneration")
	copyNestedField(result, resource.Object, "last_applied_revision", "status", "lastAppliedRevision")
	copyNestedField(result, resource.Object, "last_attempted_revision", "status", "lastAttemptedRevision")
	copyNestedField(result, resource.Object, "artifact", "status", "artifact")
	copyNestedField(result, resource.Object, "suspend", "spec", "suspend")
	copyNestedField(result, resource.Object, "source_ref", "spec", "sourceRef")
	copyNestedField(result, resource.Object, "chart_source_ref", "spec", "chart", "spec", "sourceRef")
	copyNestedField(result, resource.Object, "depends_on", "spec", "dependsOn")
	copyNestedField(result, resource.Object, "path", "spec", "path")
	copyNestedField(result, resource.Object, "interval", "spec", "interval")
	return result
}

func copyNestedField(target map[string]any, source map[string]any, name string, fields ...string) {
	value, found, err := unstructured.NestedFieldNoCopy(source, fields...)
	if err == nil && found {
		target[name] = value
	}
}

type warningEventSummary struct {
	Namespace      string    `json:"namespace"`
	InvolvedKind   string    `json:"involved_kind"`
	InvolvedName   string    `json:"involved_name"`
	Reason         string    `json:"reason"`
	Message        string    `json:"message"`
	Count          int32     `json:"count"`
	FirstTimestamp time.Time `json:"first_timestamp,omitempty"`
	LastTimestamp  time.Time `json:"last_timestamp,omitempty"`
}

type warningEventListResult struct {
	MatchedCount  int                   `json:"matched_count"`
	ReturnedCount int                   `json:"returned_count"`
	CountComplete bool                  `json:"count_complete"`
	Truncated     bool                  `json:"truncated"`
	Items         []warningEventSummary `json:"items"`
}

func (c *Client) listWarningEvents(ctx context.Context, namespace string, limit int) (warningEventListResult, error) {
	list, err := c.client.CoreV1().Events(namespace).List(ctx, metav1.ListOptions{FieldSelector: "type=Warning", Limit: 1000})
	if err != nil {
		return warningEventListResult{}, fmt.Errorf("list warning events in namespace %s: %w", namespace, err)
	}
	events := make([]warningEventSummary, 0, len(list.Items))
	for i := range list.Items {
		event := &list.Items[i]
		if event.Type != corev1.EventTypeWarning {
			continue
		}
		last := event.LastTimestamp.Time
		if last.IsZero() && !event.EventTime.IsZero() {
			last = event.EventTime.Time
		}
		if last.IsZero() {
			last = event.CreationTimestamp.Time
		}
		events = append(events, warningEventSummary{
			Namespace: event.Namespace, InvolvedKind: event.InvolvedObject.Kind, InvolvedName: event.InvolvedObject.Name,
			Reason: event.Reason, Message: event.Message, Count: event.Count,
			FirstTimestamp: event.FirstTimestamp.Time, LastTimestamp: last,
		})
	}
	sort.Slice(events, func(i, j int) bool { return events[i].LastTimestamp.After(events[j].LastTimestamp) })
	result := warningEventListResult{MatchedCount: len(events), CountComplete: list.Continue == ""}
	if len(events) > limit {
		events = events[:limit]
		result.Truncated = true
	}
	result.Items = events
	result.ReturnedCount = len(events)
	return result, nil
}

const (
	clusterHealthPageSize    int64 = 500
	clusterHealthScanLimit         = 10000
	clusterHealthDetailLimit       = 50
)

type healthSectionCoverage struct {
	Outcome      string    `json:"outcome"`
	Complete     bool      `json:"complete"`
	Scope        string    `json:"scope"`
	ObservedAt   time.Time `json:"observed_at"`
	ScannedCount int       `json:"scanned_count"`
	ErrorClass   string    `json:"error_class,omitempty"`
	HTTPStatus   int       `json:"http_status,omitempty"`
}

type healthIssue struct {
	Kind               string `json:"kind"`
	Namespace          string `json:"namespace,omitempty"`
	Name               string `json:"name"`
	Reason             string `json:"reason"`
	Message            string `json:"message,omitempty"`
	Generation         *int64 `json:"generation,omitempty"`
	ObservedGeneration *int64 `json:"observed_generation,omitempty"`
	DesiredReplicas    *int32 `json:"desired_replicas,omitempty"`
	ReadyReplicas      *int32 `json:"ready_replicas,omitempty"`
	AvailableReplicas  *int32 `json:"available_replicas,omitempty"`
}

type clusterHealthCount struct {
	Total       int `json:"total"`
	Ready       int `json:"ready,omitempty"`
	NotReady    int `json:"not_ready,omitempty"`
	Pending     int `json:"pending,omitempty"`
	Running     int `json:"running,omitempty"`
	Succeeded   int `json:"succeeded,omitempty"`
	Failed      int `json:"failed,omitempty"`
	Terminating int `json:"terminating,omitempty"`
	Unknown     int `json:"unknown,omitempty"`
	Restarts    int `json:"container_restarts,omitempty"`
}

type workloadHealthCount struct {
	Total    int `json:"total"`
	Healthy  int `json:"healthy"`
	Degraded int `json:"degraded"`
}

type countHealthSection struct {
	clusterHealthCount
	Coverage         healthSectionCoverage `json:"coverage"`
	Unhealthy        []healthIssue         `json:"unhealthy"`
	UnhealthyCount   int                   `json:"unhealthy_count"`
	DetailsReturned  int                   `json:"details_returned"`
	DetailsTruncated bool                  `json:"details_truncated"`
}

type workloadHealthSection struct {
	workloadHealthCount
	Coverage         healthSectionCoverage `json:"coverage"`
	Unhealthy        []healthIssue         `json:"unhealthy"`
	UnhealthyCount   int                   `json:"unhealthy_count"`
	DetailsReturned  int                   `json:"details_returned"`
	DetailsTruncated bool                  `json:"details_truncated"`
}

type warningHealthSection struct {
	Coverage      healthSectionCoverage `json:"coverage"`
	MatchedCount  int                   `json:"matched_count"`
	ReturnedCount int                   `json:"returned_count"`
	Truncated     bool                  `json:"truncated"`
	Items         []warningEventSummary `json:"items"`
}

type clusterHealthResult struct {
	ObservedAt         time.Time             `json:"observed_at"`
	Complete           bool                  `json:"complete"`
	APIServerReachable bool                  `json:"api_server_reachable"`
	Nodes              countHealthSection    `json:"nodes"`
	Pods               countHealthSection    `json:"pods"`
	Deployments        workloadHealthSection `json:"deployments"`
	StatefulSets       workloadHealthSection `json:"statefulsets"`
	DaemonSets         workloadHealthSection `json:"daemonsets"`
	WarningEvents      warningHealthSection  `json:"warning_events"`
	Limitations        []string              `json:"limitations"`
}

func newHealthCoverage(observedAt time.Time, scope string) healthSectionCoverage {
	return healthSectionCoverage{Outcome: "success", Complete: true, Scope: scope, ObservedAt: observedAt}
}

func failHealthCoverage(coverage *healthSectionCoverage, err error) {
	outcome, _, class, status := classifyKubernetesToolError(err)
	coverage.Complete = false
	coverage.ErrorClass = class
	coverage.HTTPStatus = status
	if coverage.ScannedCount > 0 {
		coverage.Outcome = "partial"
	} else {
		coverage.Outcome = string(outcome)
	}
}

func healthCondition(conditions []corev1.PodCondition, conditionType corev1.PodConditionType) (bool, string, string) {
	for _, condition := range conditions {
		if condition.Type != conditionType {
			continue
		}
		return condition.Status == corev1.ConditionTrue, condition.Reason, condition.Message
	}
	return false, "ConditionMissing", ""
}

func nodeReadyCondition(conditions []corev1.NodeCondition) (bool, string, string) {
	for _, condition := range conditions {
		if condition.Type != corev1.NodeReady {
			continue
		}
		reason := condition.Reason
		if reason == "" {
			reason = "Ready" + string(condition.Status)
		}
		return condition.Status == corev1.ConditionTrue, reason, condition.Message
	}
	return false, "ReadyConditionMissing", ""
}

func podHealthReason(pod *corev1.Pod, conditionReason, conditionMessage string) (string, string) {
	if pod.Status.Reason != "" {
		return pod.Status.Reason, pod.Status.Message
	}
	for _, status := range pod.Status.ContainerStatuses {
		if status.State.Waiting != nil && status.State.Waiting.Reason != "" {
			return status.State.Waiting.Reason, status.State.Waiting.Message
		}
		if status.State.Terminated != nil && status.State.Terminated.Reason != "" {
			return status.State.Terminated.Reason, status.State.Terminated.Message
		}
	}
	if conditionReason != "" {
		return conditionReason, conditionMessage
	}
	return string(pod.Status.Phase), conditionMessage
}

func deploymentHealthReason(item *appsv1.Deployment) (string, string) {
	if item.Status.ObservedGeneration < item.Generation {
		return "StaleObservedGeneration", ""
	}
	for _, condition := range item.Status.Conditions {
		if (condition.Type == appsv1.DeploymentReplicaFailure && condition.Status == corev1.ConditionTrue) ||
			(condition.Type == appsv1.DeploymentAvailable && condition.Status == corev1.ConditionFalse) ||
			(condition.Type == appsv1.DeploymentProgressing && condition.Status == corev1.ConditionFalse) {
			return condition.Reason, condition.Message
		}
	}
	return "ReplicasUnavailable", ""
}

func statefulSetHealthReason(item *appsv1.StatefulSet) (string, string) {
	if item.Status.ObservedGeneration < item.Generation {
		return "StaleObservedGeneration", ""
	}
	for _, condition := range item.Status.Conditions {
		if condition.Status == corev1.ConditionFalse {
			return condition.Reason, condition.Message
		}
	}
	return "ReplicasNotReady", ""
}

func daemonSetHealthReason(item *appsv1.DaemonSet) (string, string) {
	if item.Status.ObservedGeneration < item.Generation {
		return "StaleObservedGeneration", ""
	}
	for _, condition := range item.Status.Conditions {
		if condition.Status == corev1.ConditionFalse {
			return condition.Reason, condition.Message
		}
	}
	return "PodsNotReady", ""
}

func appendHealthIssue(items *[]healthIssue, total *int, issue healthIssue) {
	(*total)++
	if len(*items) < clusterHealthDetailLimit {
		*items = append(*items, issue)
	}
}

func finalizeCountSection(section *countHealthSection) {
	section.DetailsReturned = len(section.Unhealthy)
	section.DetailsTruncated = section.DetailsReturned < section.UnhealthyCount
}

func finalizeWorkloadSection(section *workloadHealthSection) {
	section.DetailsReturned = len(section.Unhealthy)
	section.DetailsTruncated = section.DetailsReturned < section.UnhealthyCount
}

func (c *Client) getClusterHealth(ctx context.Context, warningLimit int) (clusterHealthResult, error) {
	observedAt := time.Now().UTC()
	result := clusterHealthResult{
		ObservedAt:    observedAt,
		Complete:      true,
		Nodes:         countHealthSection{Coverage: newHealthCoverage(observedAt, "cluster-wide"), Unhealthy: []healthIssue{}},
		Pods:          countHealthSection{Coverage: newHealthCoverage(observedAt, "all namespaces"), Unhealthy: []healthIssue{}},
		Deployments:   workloadHealthSection{Coverage: newHealthCoverage(observedAt, "all namespaces"), Unhealthy: []healthIssue{}},
		StatefulSets:  workloadHealthSection{Coverage: newHealthCoverage(observedAt, "all namespaces"), Unhealthy: []healthIssue{}},
		DaemonSets:    workloadHealthSection{Coverage: newHealthCoverage(observedAt, "all namespaces"), Unhealthy: []healthIssue{}},
		WarningEvents: warningHealthSection{Coverage: newHealthCoverage(observedAt, "all namespaces"), Items: []warningEventSummary{}},
		Limitations: []string{
			"API responses establish Kubernetes object state and API access only; they do not establish control-plane health.",
			"CPU, memory, utilization, and cluster capacity are not included; use get_resource_utilization for current Pod usage when the optional Metrics API is available.",
		},
	}

	continueToken := ""
	for result.Nodes.Coverage.ScannedCount < clusterHealthScanLimit {
		list, err := c.client.CoreV1().Nodes().List(ctx, metav1.ListOptions{Limit: clusterHealthPageSize, Continue: continueToken})
		if err != nil {
			failHealthCoverage(&result.Nodes.Coverage, err)
			break
		}
		result.APIServerReachable = true
		for i := range list.Items {
			item := &list.Items[i]
			result.Nodes.Total++
			result.Nodes.Coverage.ScannedCount++
			ready, reason, message := nodeReadyCondition(item.Status.Conditions)
			if ready {
				result.Nodes.Ready++
			} else {
				result.Nodes.NotReady++
				appendHealthIssue(&result.Nodes.Unhealthy, &result.Nodes.UnhealthyCount, healthIssue{Kind: "Node", Name: item.Name, Reason: reason, Message: message})
			}
		}
		continueToken = list.Continue
		if continueToken == "" {
			break
		}
	}
	if continueToken != "" {
		result.Nodes.Coverage.Complete = false
		result.Nodes.Coverage.Outcome = "partial"
	}
	finalizeCountSection(&result.Nodes)

	continueToken = ""
	for result.Pods.Coverage.ScannedCount < clusterHealthScanLimit {
		list, err := c.client.CoreV1().Pods("").List(ctx, metav1.ListOptions{Limit: clusterHealthPageSize, Continue: continueToken})
		if err != nil {
			failHealthCoverage(&result.Pods.Coverage, err)
			break
		}
		result.APIServerReachable = true
		for i := range list.Items {
			pod := &list.Items[i]
			result.Pods.Total++
			result.Pods.Coverage.ScannedCount++
			for _, container := range pod.Status.ContainerStatuses {
				result.Pods.Restarts += int(container.RestartCount)
			}
			if pod.DeletionTimestamp != nil {
				result.Pods.Terminating++
				continue
			}
			if pod.Status.Phase == corev1.PodSucceeded {
				result.Pods.Succeeded++
				continue
			}
			ready, reason, message := healthCondition(pod.Status.Conditions, corev1.PodReady)
			if ready {
				result.Pods.Ready++
			} else {
				result.Pods.NotReady++
			}
			switch pod.Status.Phase {
			case corev1.PodPending:
				result.Pods.Pending++
			case corev1.PodRunning:
				result.Pods.Running++
			case corev1.PodFailed:
				result.Pods.Failed++
			default:
				result.Pods.Unknown++
			}
			if !ready || pod.Status.Phase == corev1.PodPending || pod.Status.Phase == corev1.PodFailed {
				reason, message = podHealthReason(pod, reason, message)
				appendHealthIssue(&result.Pods.Unhealthy, &result.Pods.UnhealthyCount, healthIssue{Kind: "Pod", Namespace: pod.Namespace, Name: pod.Name, Reason: reason, Message: message})
			}
		}
		continueToken = list.Continue
		if continueToken == "" {
			break
		}
	}
	if continueToken != "" {
		result.Pods.Coverage.Complete = false
		result.Pods.Coverage.Outcome = "partial"
	}
	finalizeCountSection(&result.Pods)

	continueToken = ""
	for result.Deployments.Coverage.ScannedCount < clusterHealthScanLimit {
		list, err := c.client.AppsV1().Deployments("").List(ctx, metav1.ListOptions{Limit: clusterHealthPageSize, Continue: continueToken})
		if err != nil {
			failHealthCoverage(&result.Deployments.Coverage, err)
			break
		}
		result.APIServerReachable = true
		for i := range list.Items {
			item := &list.Items[i]
			desired := int32(1)
			if item.Spec.Replicas != nil {
				desired = *item.Spec.Replicas
			}
			result.Deployments.Total++
			result.Deployments.Coverage.ScannedCount++
			healthy := item.Status.ObservedGeneration >= item.Generation && item.Status.ReadyReplicas >= desired && item.Status.AvailableReplicas >= desired
			if healthy {
				result.Deployments.Healthy++
			} else {
				result.Deployments.Degraded++
				reason, message := deploymentHealthReason(item)
				generation, observedGeneration := item.Generation, item.Status.ObservedGeneration
				readyReplicas, availableReplicas := item.Status.ReadyReplicas, item.Status.AvailableReplicas
				appendHealthIssue(&result.Deployments.Unhealthy, &result.Deployments.UnhealthyCount, healthIssue{Kind: "Deployment", Namespace: item.Namespace, Name: item.Name, Reason: reason, Message: message, Generation: &generation, ObservedGeneration: &observedGeneration, DesiredReplicas: &desired, ReadyReplicas: &readyReplicas, AvailableReplicas: &availableReplicas})
			}
		}
		continueToken = list.Continue
		if continueToken == "" {
			break
		}
	}
	if continueToken != "" {
		result.Deployments.Coverage.Complete = false
		result.Deployments.Coverage.Outcome = "partial"
	}
	finalizeWorkloadSection(&result.Deployments)

	continueToken = ""
	for result.StatefulSets.Coverage.ScannedCount < clusterHealthScanLimit {
		list, err := c.client.AppsV1().StatefulSets("").List(ctx, metav1.ListOptions{Limit: clusterHealthPageSize, Continue: continueToken})
		if err != nil {
			failHealthCoverage(&result.StatefulSets.Coverage, err)
			break
		}
		result.APIServerReachable = true
		for i := range list.Items {
			item := &list.Items[i]
			desired := int32(1)
			if item.Spec.Replicas != nil {
				desired = *item.Spec.Replicas
			}
			result.StatefulSets.Total++
			result.StatefulSets.Coverage.ScannedCount++
			healthy := item.Status.ObservedGeneration >= item.Generation && item.Status.ReadyReplicas >= desired && item.Status.CurrentReplicas >= desired
			if healthy {
				result.StatefulSets.Healthy++
			} else {
				result.StatefulSets.Degraded++
				reason, message := statefulSetHealthReason(item)
				generation, observedGeneration := item.Generation, item.Status.ObservedGeneration
				readyReplicas, currentReplicas := item.Status.ReadyReplicas, item.Status.CurrentReplicas
				appendHealthIssue(&result.StatefulSets.Unhealthy, &result.StatefulSets.UnhealthyCount, healthIssue{Kind: "StatefulSet", Namespace: item.Namespace, Name: item.Name, Reason: reason, Message: message, Generation: &generation, ObservedGeneration: &observedGeneration, DesiredReplicas: &desired, ReadyReplicas: &readyReplicas, AvailableReplicas: &currentReplicas})
			}
		}
		continueToken = list.Continue
		if continueToken == "" {
			break
		}
	}
	if continueToken != "" {
		result.StatefulSets.Coverage.Complete = false
		result.StatefulSets.Coverage.Outcome = "partial"
	}
	finalizeWorkloadSection(&result.StatefulSets)

	continueToken = ""
	for result.DaemonSets.Coverage.ScannedCount < clusterHealthScanLimit {
		list, err := c.client.AppsV1().DaemonSets("").List(ctx, metav1.ListOptions{Limit: clusterHealthPageSize, Continue: continueToken})
		if err != nil {
			failHealthCoverage(&result.DaemonSets.Coverage, err)
			break
		}
		result.APIServerReachable = true
		for i := range list.Items {
			item := &list.Items[i]
			desired := item.Status.DesiredNumberScheduled
			result.DaemonSets.Total++
			result.DaemonSets.Coverage.ScannedCount++
			healthy := item.Status.ObservedGeneration >= item.Generation && item.Status.NumberReady >= desired && item.Status.NumberAvailable >= desired
			if healthy {
				result.DaemonSets.Healthy++
			} else {
				result.DaemonSets.Degraded++
				reason, message := daemonSetHealthReason(item)
				generation, observedGeneration := item.Generation, item.Status.ObservedGeneration
				readyReplicas, availableReplicas := item.Status.NumberReady, item.Status.NumberAvailable
				appendHealthIssue(&result.DaemonSets.Unhealthy, &result.DaemonSets.UnhealthyCount, healthIssue{Kind: "DaemonSet", Namespace: item.Namespace, Name: item.Name, Reason: reason, Message: message, Generation: &generation, ObservedGeneration: &observedGeneration, DesiredReplicas: &desired, ReadyReplicas: &readyReplicas, AvailableReplicas: &availableReplicas})
			}
		}
		continueToken = list.Continue
		if continueToken == "" {
			break
		}
	}
	if continueToken != "" {
		result.DaemonSets.Coverage.Complete = false
		result.DaemonSets.Coverage.Outcome = "partial"
	}
	finalizeWorkloadSection(&result.DaemonSets)

	if warningLimit > 0 {
		continueToken = ""
		allWarnings := make([]warningEventSummary, 0, warningLimit)
		for result.WarningEvents.Coverage.ScannedCount < clusterHealthScanLimit {
			list, err := c.client.CoreV1().Events("").List(ctx, metav1.ListOptions{FieldSelector: "type=Warning", Limit: clusterHealthPageSize, Continue: continueToken})
			if err != nil {
				failHealthCoverage(&result.WarningEvents.Coverage, err)
				break
			}
			result.APIServerReachable = true
			for i := range list.Items {
				event := &list.Items[i]
				result.WarningEvents.Coverage.ScannedCount++
				if event.Type != corev1.EventTypeWarning {
					continue
				}
				last := event.LastTimestamp.Time
				if last.IsZero() && !event.EventTime.IsZero() {
					last = event.EventTime.Time
				}
				if last.IsZero() {
					last = event.CreationTimestamp.Time
				}
				allWarnings = append(allWarnings, warningEventSummary{Namespace: event.Namespace, InvolvedKind: event.InvolvedObject.Kind, InvolvedName: event.InvolvedObject.Name, Reason: event.Reason, Message: event.Message, Count: event.Count, FirstTimestamp: event.FirstTimestamp.Time, LastTimestamp: last})
			}
			continueToken = list.Continue
			if continueToken == "" {
				break
			}
		}
		if continueToken != "" {
			result.WarningEvents.Coverage.Complete = false
			result.WarningEvents.Coverage.Outcome = "partial"
		}
		sort.Slice(allWarnings, func(i, j int) bool { return allWarnings[i].LastTimestamp.After(allWarnings[j].LastTimestamp) })
		result.WarningEvents.MatchedCount = len(allWarnings)
		if len(allWarnings) > warningLimit {
			result.WarningEvents.Items = allWarnings[:warningLimit]
			result.WarningEvents.Truncated = true
		} else {
			result.WarningEvents.Items = allWarnings
		}
		result.WarningEvents.ReturnedCount = len(result.WarningEvents.Items)
	} else {
		result.WarningEvents.Coverage.Scope = "disabled by warning_limit=0"
	}

	result.Complete = result.Nodes.Coverage.Complete && result.Pods.Coverage.Complete && result.Deployments.Coverage.Complete && result.StatefulSets.Coverage.Complete && result.DaemonSets.Coverage.Complete && result.WarningEvents.Coverage.Complete
	return result, nil
}

func (c *Client) getServiceDependencies(ctx context.Context, namespace, name string) (any, error) {
	service, err := c.client.CoreV1().Services(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("get Service %s/%s: %w", namespace, name, err)
	}
	endpointSlices, err := c.client.DiscoveryV1().EndpointSlices(namespace).List(ctx, metav1.ListOptions{LabelSelector: labels.Set{"kubernetes.io/service-name": name}.String(), Limit: 200})
	if err != nil {
		return nil, fmt.Errorf("list EndpointSlices for Service %s/%s: %w", namespace, name, err)
	}
	selector := labels.Set(service.Spec.Selector).String()
	pods := []corev1.Pod{}
	countComplete := endpointSlices.Continue == ""
	if selector != "" {
		podList, err := c.client.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: selector, Limit: 200})
		if err != nil {
			return nil, fmt.Errorf("list Pods for Service %s/%s: %w", namespace, name, err)
		}
		pods = podList.Items
		countComplete = countComplete && podList.Continue == ""
	}
	ports := make([]map[string]any, 0, len(service.Spec.Ports))
	for _, port := range service.Spec.Ports {
		ports = append(ports, map[string]any{"name": port.Name, "protocol": port.Protocol, "port": port.Port, "target_port": port.TargetPort.String(), "node_port": port.NodePort})
	}
	slices := make([]map[string]any, 0, len(endpointSlices.Items))
	readyEndpoints := 0
	for i := range endpointSlices.Items {
		slice := &endpointSlices.Items[i]
		endpoints := make([]map[string]any, 0, len(slice.Endpoints))
		for _, endpoint := range slice.Endpoints {
			ready := endpoint.Conditions.Ready == nil || *endpoint.Conditions.Ready
			if ready {
				readyEndpoints++
			}
			target := ""
			if endpoint.TargetRef != nil {
				target = endpoint.TargetRef.Kind + "/" + endpoint.TargetRef.Name
			}
			endpoints = append(endpoints, map[string]any{"addresses": endpoint.Addresses, "ready": ready, "serving": endpoint.Conditions.Serving, "terminating": endpoint.Conditions.Terminating, "target": target, "node": endpoint.NodeName})
		}
		slices = append(slices, map[string]any{"name": slice.Name, "address_type": slice.AddressType, "endpoints": endpoints})
	}
	podSummaries := make([]any, 0, len(pods))
	for i := range pods {
		podSummaries = append(podSummaries, summarizePod(&pods[i]))
	}
	return map[string]any{
		"service":  map[string]any{"namespace": service.Namespace, "name": service.Name, "type": service.Spec.Type, "cluster_ips": service.Spec.ClusterIPs, "selector": service.Spec.Selector, "ports": ports},
		"selector": selector, "ready_endpoint_count": readyEndpoints, "endpoint_slices": slices, "matching_pods": podSummaries, "count_complete": countComplete,
	}, nil
}
