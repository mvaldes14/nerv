package kubernetes

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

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
	MatchedCount  int   `json:"matched_count"`
	ReturnedCount int   `json:"returned_count"`
	Truncated     bool  `json:"truncated"`
	Items         []any `json:"items"`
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
	result := fluxListResult{Items: make([]any, 0, min(limit, len(list.Items))), Truncated: list.GetContinue() != ""}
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

func (c *Client) listWarningEvents(ctx context.Context, namespace string, limit int) ([]warningEventSummary, error) {
	list, err := c.client.CoreV1().Events(namespace).List(ctx, metav1.ListOptions{FieldSelector: "type=Warning", Limit: 1000})
	if err != nil {
		return nil, fmt.Errorf("list warning events in namespace %s: %w", namespace, err)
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
	if len(events) > limit {
		events = events[:limit]
	}
	return events, nil
}

type clusterHealthCount struct {
	Total     int `json:"total"`
	Ready     int `json:"ready,omitempty"`
	NotReady  int `json:"not_ready,omitempty"`
	Pending   int `json:"pending,omitempty"`
	Running   int `json:"running,omitempty"`
	Succeeded int `json:"succeeded,omitempty"`
	Failed    int `json:"failed,omitempty"`
	Unknown   int `json:"unknown,omitempty"`
	Restarts  int `json:"container_restarts,omitempty"`
}

type workloadHealthCount struct {
	Total    int `json:"total"`
	Healthy  int `json:"healthy"`
	Degraded int `json:"degraded"`
}

type clusterHealthResult struct {
	ObservedAt         time.Time                      `json:"observed_at"`
	Complete           bool                           `json:"complete"`
	APIServerReachable bool                           `json:"api_server_reachable"`
	Nodes              clusterHealthCount             `json:"nodes"`
	Pods               clusterHealthCount             `json:"pods"`
	Workloads          map[string]workloadHealthCount `json:"workloads"`
	WarningEvents      []warningEventSummary          `json:"warning_events"`
	Limitations        []string                       `json:"limitations"`
}

func (c *Client) getClusterHealth(ctx context.Context, warningLimit int) (clusterHealthResult, error) {
	const queryLimit int64 = 1000
	result := clusterHealthResult{
		ObservedAt:         time.Now().UTC(),
		Complete:           true,
		APIServerReachable: true,
		Workloads:          map[string]workloadHealthCount{},
		WarningEvents:      []warningEventSummary{},
		Limitations: []string{
			"CPU and memory usage are not included in this health summary; use get_resource_utilization when the optional Metrics API is available.",
			"Control-plane component health and cluster capacity are not directly assessed.",
		},
	}

	nodes, err := c.client.CoreV1().Nodes().List(ctx, metav1.ListOptions{Limit: queryLimit})
	if err != nil {
		return clusterHealthResult{}, fmt.Errorf("list Nodes for cluster health: %w", err)
	}
	result.Complete = result.Complete && nodes.Continue == ""
	result.Nodes.Total = len(nodes.Items)
	for i := range nodes.Items {
		ready := false
		for _, condition := range nodes.Items[i].Status.Conditions {
			if condition.Type == corev1.NodeReady && condition.Status == corev1.ConditionTrue {
				ready = true
				break
			}
		}
		if ready {
			result.Nodes.Ready++
		} else {
			result.Nodes.NotReady++
		}
	}

	pods, err := c.client.CoreV1().Pods("").List(ctx, metav1.ListOptions{Limit: queryLimit})
	if err != nil {
		return clusterHealthResult{}, fmt.Errorf("list Pods for cluster health: %w", err)
	}
	result.Complete = result.Complete && pods.Continue == ""
	result.Pods.Total = len(pods.Items)
	for i := range pods.Items {
		pod := &pods.Items[i]
		ready := false
		for _, condition := range pod.Status.Conditions {
			if condition.Type == corev1.PodReady && condition.Status == corev1.ConditionTrue {
				ready = true
				break
			}
		}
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
		case corev1.PodSucceeded:
			result.Pods.Succeeded++
		case corev1.PodFailed:
			result.Pods.Failed++
		default:
			result.Pods.Unknown++
		}
		for _, container := range pod.Status.ContainerStatuses {
			result.Pods.Restarts += int(container.RestartCount)
		}
	}

	deployments, err := c.client.AppsV1().Deployments("").List(ctx, metav1.ListOptions{Limit: queryLimit})
	if err != nil {
		return clusterHealthResult{}, fmt.Errorf("list Deployments for cluster health: %w", err)
	}
	result.Complete = result.Complete && deployments.Continue == ""
	deploymentHealth := workloadHealthCount{Total: len(deployments.Items)}
	for i := range deployments.Items {
		desired := int32(1)
		if deployments.Items[i].Spec.Replicas != nil {
			desired = *deployments.Items[i].Spec.Replicas
		}
		if deployments.Items[i].Status.ObservedGeneration >= deployments.Items[i].Generation && deployments.Items[i].Status.AvailableReplicas >= desired {
			deploymentHealth.Healthy++
		} else {
			deploymentHealth.Degraded++
		}
	}
	result.Workloads["deployments"] = deploymentHealth

	statefulSets, err := c.client.AppsV1().StatefulSets("").List(ctx, metav1.ListOptions{Limit: queryLimit})
	if err != nil {
		return clusterHealthResult{}, fmt.Errorf("list StatefulSets for cluster health: %w", err)
	}
	result.Complete = result.Complete && statefulSets.Continue == ""
	statefulSetHealth := workloadHealthCount{Total: len(statefulSets.Items)}
	for i := range statefulSets.Items {
		desired := int32(1)
		if statefulSets.Items[i].Spec.Replicas != nil {
			desired = *statefulSets.Items[i].Spec.Replicas
		}
		if statefulSets.Items[i].Status.ObservedGeneration >= statefulSets.Items[i].Generation && statefulSets.Items[i].Status.ReadyReplicas >= desired {
			statefulSetHealth.Healthy++
		} else {
			statefulSetHealth.Degraded++
		}
	}
	result.Workloads["statefulsets"] = statefulSetHealth

	daemonSets, err := c.client.AppsV1().DaemonSets("").List(ctx, metav1.ListOptions{Limit: queryLimit})
	if err != nil {
		return clusterHealthResult{}, fmt.Errorf("list DaemonSets for cluster health: %w", err)
	}
	result.Complete = result.Complete && daemonSets.Continue == ""
	daemonSetHealth := workloadHealthCount{Total: len(daemonSets.Items)}
	for i := range daemonSets.Items {
		item := &daemonSets.Items[i]
		if item.Status.ObservedGeneration >= item.Generation && item.Status.NumberReady >= item.Status.DesiredNumberScheduled {
			daemonSetHealth.Healthy++
		} else {
			daemonSetHealth.Degraded++
		}
	}
	result.Workloads["daemonsets"] = daemonSetHealth

	if warningLimit > 0 {
		warnings, err := c.listWarningEvents(ctx, "", warningLimit)
		if err != nil {
			return clusterHealthResult{}, fmt.Errorf("list Warning events for cluster health: %w", err)
		}
		result.WarningEvents = warnings
	}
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
	if selector != "" {
		podList, err := c.client.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: selector, Limit: 200})
		if err != nil {
			return nil, fmt.Errorf("list Pods for Service %s/%s: %w", namespace, name, err)
		}
		pods = podList.Items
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
		"selector": selector, "ready_endpoint_count": readyEndpoints, "endpoint_slices": slices, "matching_pods": podSummaries,
	}, nil
}
