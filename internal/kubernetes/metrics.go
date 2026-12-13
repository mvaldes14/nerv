package kubernetes

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var podMetricsGVR = schema.GroupVersionResource{Group: "metrics.k8s.io", Version: "v1beta1", Resource: "pods"}

type utilizationValue struct {
	Usage               int64    `json:"usage"`
	Request             int64    `json:"request"`
	Limit               int64    `json:"limit"`
	RequestUtilization  *float64 `json:"request_utilization_pct,omitempty"`
	LimitUtilization    *float64 `json:"limit_utilization_pct,omitempty"`
	MissingRequestCount int      `json:"missing_request_count"`
	MissingLimitCount   int      `json:"missing_limit_count"`
}

type workloadUtilization struct {
	Kind               string           `json:"kind"`
	Namespace          string           `json:"namespace"`
	Name               string           `json:"name"`
	PodCount           int              `json:"pod_count"`
	ContainersMeasured int              `json:"containers_measured"`
	CPU                utilizationValue `json:"cpu_millicores"`
	Memory             utilizationValue `json:"memory_bytes"`
}

// PodUsageLeaders ranks observed Pods separately for CPU and memory; there is
// no meaningful single combined "most resources" score.
type podUsageLeaders struct {
	CPU          *workloadUtilization `json:"cpu,omitempty"`
	Memory       *workloadUtilization `json:"memory,omitempty"`
	Complete     bool                 `json:"complete"`
	MeasuredPods int                  `json:"measured_pods"`
	CPUTies      int                  `json:"cpu_ties"`
	MemoryTies   int                  `json:"memory_ties"`
}

type memoryLimitRisk struct {
	Namespace      string  `json:"namespace"`
	WorkloadKind   string  `json:"workload_kind"`
	Workload       string  `json:"workload"`
	Pod            string  `json:"pod"`
	Container      string  `json:"container"`
	Usage          int64   `json:"usage_bytes"`
	Limit          int64   `json:"limit_bytes"`
	UtilizationPct float64 `json:"utilization_pct"`
}

type memoryLimitRiskRanking struct {
	EligibleContainers int               `json:"eligible_containers"`
	MeasuredContainers int               `json:"measured_containers"`
	RankedContainers   int               `json:"ranked_containers"`
	ReturnedCount      int               `json:"returned_count"`
	Truncated          bool              `json:"truncated"`
	MissingLimitCount  int               `json:"missing_or_nonpositive_limit_count"`
	UnmeasuredCount    int               `json:"unmeasured_count"`
	InvalidSampleCount int               `json:"invalid_sample_count"`
	Complete           bool              `json:"complete"`
	Items              []memoryLimitRisk `json:"items"`
}

type resourceUtilizationResult struct {
	Ranking                       *resourceRankingResult `json:"-"`
	PodLeaders                    podUsageLeaders        `json:"pod_leaders"`
	MemoryLimitRisk               memoryLimitRiskRanking `json:"memory_limit_risk"`
	ObservedAt                    time.Time              `json:"observed_at"`
	Complete                      bool                   `json:"complete"`
	MetricsAvailable              bool                   `json:"metrics_available"`
	State                         string                 `json:"state"`
	EmptyReason                   string                 `json:"empty_reason,omitempty"`
	MetricsPodCount               int                    `json:"metrics_pod_count"`
	SelectedPodCount              int                    `json:"selected_pod_count"`
	CorrelatedPodCount            int                    `json:"correlated_pod_count"`
	PodsWithoutMetricsCount       int                    `json:"pods_without_metrics_count"`
	UnmatchedMetricPodCount       int                    `json:"unmatched_metric_pod_count"`
	UnmatchedMetricContainerCount int                    `json:"unmatched_metric_container_count"`
	InvalidUsageCount             int                    `json:"invalid_usage_count"`
	MatchedWorkloadCount          int                    `json:"matched_workload_count"`
	ReturnedCount                 int                    `json:"returned_count"`
	Truncated                     bool                   `json:"truncated"`
	Workloads                     []workloadUtilization  `json:"workloads"`
	Limitations                   []string               `json:"limitations"`
}

type workloadIdentity struct {
	Kind      string `json:"kind"`
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

func (c *Client) getResourceUtilization(ctx context.Context, args utilizationArgs) (resourceUtilizationResult, error) {
	if c.dynamic == nil {
		return resourceUtilizationResult{}, fmt.Errorf("Kubernetes Metrics API is unavailable: dynamic Kubernetes client is not configured")
	}
	const queryLimit int64 = 1000
	metrics, err := c.dynamic.Resource(podMetricsGVR).Namespace(args.Namespace).List(ctx, metav1.ListOptions{LabelSelector: args.LabelSelector, Limit: queryLimit})
	if err != nil {
		return resourceUtilizationResult{}, fmt.Errorf("query optional Kubernetes Metrics API metrics.k8s.io/v1beta1: %w", err)
	}
	pods, err := c.client.CoreV1().Pods(args.Namespace).List(ctx, metav1.ListOptions{LabelSelector: args.LabelSelector, Limit: queryLimit})
	if err != nil {
		return resourceUtilizationResult{}, fmt.Errorf("list Pods for resource utilization: %w", err)
	}
	replicaSets, err := c.client.AppsV1().ReplicaSets(args.Namespace).List(ctx, metav1.ListOptions{Limit: queryLimit})
	if err != nil {
		return resourceUtilizationResult{}, fmt.Errorf("list ReplicaSets for resource utilization: %w", err)
	}

	podByKey := make(map[string]*corev1.Pod, len(pods.Items))
	for i := range pods.Items {
		pod := &pods.Items[i]
		podByKey[pod.Namespace+"/"+pod.Name] = pod
	}
	replicaSetOwners := make(map[string]workloadIdentity, len(replicaSets.Items))
	for i := range replicaSets.Items {
		replicaSet := &replicaSets.Items[i]
		identity := workloadIdentity{Kind: "ReplicaSet", Namespace: replicaSet.Namespace, Name: replicaSet.Name}
		if owner := controllerOwner(replicaSet.OwnerReferences); owner != nil {
			identity.Kind = owner.Kind
			identity.Name = owner.Name
		}
		replicaSetOwners[replicaSet.Namespace+"/"+replicaSet.Name] = identity
	}
	selectedPods := make(map[string]workloadIdentity, len(pods.Items))
	for key, pod := range podByKey {
		identity := workloadForPod(pod, replicaSetOwners)
		if matchesUtilizationSearch(pod, identity, args.NameContains) {
			selectedPods[key] = identity
		}
	}

	aggregates := map[string]*workloadUtilization{}
	podAggregates := map[string]*workloadUtilization{}
	seenPods := map[string]bool{}
	correlatedPods := map[string]bool{}
	unmatchedMetricPodCount := 0
	unmatchedMetricContainerCount := 0
	invalidUsageCount := 0
	seenContainers := map[string]bool{}
	// Count identities before aggregation, so conflicting duplicate samples
	// cannot make the first arbitrary occurrence a ranking observation.
	containerOccurrences := map[string]int{}
	for i := range metrics.Items {
		metric := &metrics.Items[i]
		podKey := metric.GetNamespace() + "/" + metric.GetName()
		if _, selected := selectedPods[podKey]; !selected {
			continue
		}
		containers, _, _ := unstructured.NestedSlice(metric.Object, "containers")
		for _, raw := range containers {
			if container, ok := raw.(map[string]any); ok {
				if name, ok := container["name"].(string); ok && name != "" {
					containerOccurrences[podKey+"\x00"+name]++
				}
			}
		}
	}
	eligibleContainers := 0
	for key := range selectedPods {
		eligibleContainers += len(podByKey[key].Spec.Containers)
	}
	riskByContainer := make([]memoryLimitRisk, 0, eligibleContainers)
	riskUnmeasured := map[string]bool{}
	missingMemoryLimitCount := 0
	for key := range selectedPods {
		for _, container := range podByKey[key].Spec.Containers {
			containerKey := key + "\x00" + container.Name
			riskUnmeasured[containerKey] = true
			limit := configuredQuantity(container.Resources.Limits, corev1.ResourceMemory)
			if limit == nil || limit.Sign() <= 0 {
				missingMemoryLimitCount++
			}
		}
	}
	sampleTimes := resourceSampleTimes{}
	for i := range metrics.Items {
		metric := &metrics.Items[i]
		podKey := metric.GetNamespace() + "/" + metric.GetName()
		pod := podByKey[podKey]
		if pod == nil {
			unmatchedMetricPodCount++
			continue
		}
		identity, selected := selectedPods[podKey]
		if !selected {
			continue
		}
		correlatedPods[podKey] = true
		containers, found, err := unstructured.NestedSlice(metric.Object, "containers")
		if err != nil || !found {
			invalidUsageCount++
			continue
		}
		resourcesByContainer := podContainerResources(pod)
		metricMeasured := false
		for _, raw := range containers {
			container, ok := raw.(map[string]any)
			if !ok {
				invalidUsageCount++
				continue
			}
			name, _ := container["name"].(string)
			resources, matched := resourcesByContainer[name]
			if name == "" || !matched {
				unmatchedMetricContainerCount++
				continue
			}
			usage, ok := container["usage"].(map[string]any)
			if !ok {
				invalidUsageCount++
				continue
			}
			cpuUsage, cpuOK := quantityValue(usage["cpu"], true)
			memoryUsage, memoryOK := quantityValue(usage["memory"], false)
			if !cpuOK || !memoryOK {
				invalidUsageCount++
				continue
			}
			containerKey := podKey + "\x00" + name
			if containerOccurrences[containerKey] != 1 {
				invalidUsageCount++
				continue
			}
			seenContainers[containerKey] = true
			delete(riskUnmeasured, containerKey)
			metricMeasured = true
			limit := configuredQuantity(resources.Limits, corev1.ResourceMemory)
			if limit != nil && limit.Sign() > 0 {
				limitBytes := limit.Value()
				if limitBytes > 0 {
					riskByContainer = append(riskByContainer, memoryLimitRisk{
						Namespace: pod.Namespace, WorkloadKind: identity.Kind, Workload: identity.Name,
						Pod: pod.Name, Container: name, Usage: memoryUsage, Limit: limitBytes,
						UtilizationPct: float64(memoryUsage) / float64(limitBytes) * 100,
					})
				}
			}
			key := identity.Kind + "\x00" + identity.Namespace + "\x00" + identity.Name
			aggregate := aggregates[key]
			if aggregate == nil {
				aggregate = &workloadUtilization{Kind: identity.Kind, Namespace: identity.Namespace, Name: identity.Name}
				aggregates[key] = aggregate
			}
			if !seenPods[podKey] {
				aggregate.PodCount++
				seenPods[podKey] = true
			}
			podAggregate := podAggregates[podKey]
			if podAggregate == nil {
				podAggregate = &workloadUtilization{Kind: "Pod", Namespace: pod.Namespace, Name: pod.Name, PodCount: 1}
				podAggregates[podKey] = podAggregate
			}
			podAggregate.ContainersMeasured++
			podAggregate.CPU.Usage += cpuUsage
			podAggregate.Memory.Usage += memoryUsage
			addConfiguredResources(&podAggregate.CPU, configuredQuantity(resources.Requests, corev1.ResourceCPU), configuredQuantity(resources.Limits, corev1.ResourceCPU), true)
			addConfiguredResources(&podAggregate.Memory, configuredQuantity(resources.Requests, corev1.ResourceMemory), configuredQuantity(resources.Limits, corev1.ResourceMemory), false)
			aggregate.ContainersMeasured++
			aggregate.CPU.Usage += cpuUsage
			aggregate.Memory.Usage += memoryUsage
			addConfiguredResources(&aggregate.CPU, configuredQuantity(resources.Requests, corev1.ResourceCPU), configuredQuantity(resources.Limits, corev1.ResourceCPU), true)
			addConfiguredResources(&aggregate.Memory, configuredQuantity(resources.Requests, corev1.ResourceMemory), configuredQuantity(resources.Limits, corev1.ResourceMemory), false)
		}
		if metricMeasured {
			sampleTimes.add(metric)
		}
	}

	items := make([]workloadUtilization, 0, len(aggregates))
	for _, aggregate := range aggregates {
		finalizeUtilization(&aggregate.CPU)
		finalizeUtilization(&aggregate.Memory)
		items = append(items, *aggregate)
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].Namespace != items[j].Namespace {
			return items[i].Namespace < items[j].Namespace
		}
		if items[i].Kind != items[j].Kind {
			return items[i].Kind < items[j].Kind
		}
		return items[i].Name < items[j].Name
	})

	result := resourceUtilizationResult{
		ObservedAt:                    time.Now().UTC(),
		Complete:                      metrics.GetContinue() == "" && pods.Continue == "" && replicaSets.Continue == "",
		MetricsAvailable:              true,
		State:                         "data",
		MetricsPodCount:               len(metrics.Items),
		SelectedPodCount:              len(selectedPods),
		CorrelatedPodCount:            len(correlatedPods),
		PodsWithoutMetricsCount:       max(len(selectedPods)-len(correlatedPods), 0),
		UnmatchedMetricPodCount:       unmatchedMetricPodCount,
		UnmatchedMetricContainerCount: unmatchedMetricContainerCount,
		InvalidUsageCount:             invalidUsageCount,
		MatchedWorkloadCount:          len(items),
		ReturnedCount:                 len(items),
		Workloads:                     items,
		Limitations: []string{
			"Metrics API values are a point-in-time sample and do not establish sustained utilization or capacity trends.",
			"Recommendations must account for workload behavior, autoscaling, disruption tolerance, and historical peaks before changing resources.",
		},
	}
	sort.Slice(riskByContainer, func(i, j int) bool {
		a, b := riskByContainer[i], riskByContainer[j]
		if a.UtilizationPct != b.UtilizationPct {
			return a.UtilizationPct > b.UtilizationPct
		}
		if a.Namespace != b.Namespace {
			return a.Namespace < b.Namespace
		}
		if a.Pod != b.Pod {
			return a.Pod < b.Pod
		}
		return a.Container < b.Container
	})
	result.MemoryLimitRisk = memoryLimitRiskRanking{
		EligibleContainers: eligibleContainers, MeasuredContainers: len(seenContainers),
		RankedContainers: len(riskByContainer), ReturnedCount: min(len(riskByContainer), min(args.Limit, 5)),
		Truncated: len(riskByContainer) > min(args.Limit, 5), MissingLimitCount: missingMemoryLimitCount,
		UnmeasuredCount: len(riskUnmeasured), InvalidSampleCount: invalidUsageCount + unmatchedMetricContainerCount + unmatchedMetricPodCount,
		Complete: result.Complete && len(riskUnmeasured) == 0 && missingMemoryLimitCount == 0 && invalidUsageCount == 0 && unmatchedMetricContainerCount == 0 && unmatchedMetricPodCount == 0,
		Items:    riskByContainer[:min(len(riskByContainer), min(args.Limit, 5))],
	}
	result.PodLeaders = rankPodUsage(podAggregates)
	result.PodLeaders.Complete = result.Complete && len(selectedPods) > 0 && len(podAggregates) == len(selectedPods) && invalidUsageCount == 0 && unmatchedMetricContainerCount == 0
	for key := range selectedPods {
		if measured := podAggregates[key]; measured == nil || measured.ContainersMeasured != len(podByKey[key].Spec.Containers) {
			result.PodLeaders.Complete = false
		}
	}
	result.Limitations = append(result.Limitations, "Pod leaders rank observed samples separately by CPU and memory. Complete=false means unobserved or partial Pods may exceed these leaders. Ties select the lexicographically first namespace/name.")
	if len(items) == 0 {
		result.State = "empty"
		switch {
		case len(metrics.Items) == 0:
			result.EmptyReason = "no_pod_metrics"
		case len(selectedPods) == 0:
			result.EmptyReason = "no_matching_pods"
		case len(correlatedPods) == 0:
			result.EmptyReason = "no_correlated_pod_metrics"
		default:
			result.EmptyReason = "no_parseable_container_metrics"
		}
	}
	if args.rankKind != "" {
		ranked := items
		if args.rankKind == "pod" {
			ranked = make([]workloadUtilization, 0, len(podAggregates))
			for _, pod := range podAggregates {
				ranked = append(ranked, *pod)
			}
		}
		sortResourceUsage(ranked, args.rankMetric)
		ranking := resourceRankingResult{
			Kind: args.rankKind, Metric: args.rankMetric, Order: "descending",
			ObservedAt: result.ObservedAt, Complete: result.PodLeaders.Complete && unmatchedMetricPodCount == 0,
			ScanComplete: result.Complete, EligiblePods: len(selectedPods), MeasuredPods: len(podAggregates),
			EligibleContainers: eligibleContainers, MeasuredContainers: len(seenContainers),
			UnmatchedMetricPods: unmatchedMetricPodCount, UnmatchedMetricContainers: unmatchedMetricContainerCount,
			InvalidUsageCount: invalidUsageCount, RequestedLimit: args.Limit,
			ObservedCount: len(ranked), Samples: sampleTimes,
		}
		ranking.CountComplete = ranking.Complete
		ranking.Items = ranked[:min(len(ranked), args.Limit)]
		ranking.ReturnedCount = len(ranking.Items)
		result.Ranking = &ranking
	}
	if len(result.Workloads) > args.Limit {
		result.Workloads = result.Workloads[:args.Limit]
		result.ReturnedCount = len(result.Workloads)
		result.Truncated = true
	}
	if !result.Complete {
		result.Truncated = true
	}
	return result, nil
}

func rankPodUsage(pods map[string]*workloadUtilization) podUsageLeaders {
	leaders := podUsageLeaders{MeasuredPods: len(pods)}
	keys := make([]string, 0, len(pods))
	for key := range pods {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		pod := pods[key]
		finalizeUtilization(&pod.CPU)
		finalizeUtilization(&pod.Memory)
		if leaders.CPU == nil || pod.CPU.Usage > leaders.CPU.CPU.Usage {
			leaders.CPU, leaders.CPUTies = pod, 1
		} else if pod.CPU.Usage == leaders.CPU.CPU.Usage {
			leaders.CPUTies++
		}
		if leaders.Memory == nil || pod.Memory.Usage > leaders.Memory.Memory.Usage {
			leaders.Memory, leaders.MemoryTies = pod, 1
		} else if pod.Memory.Usage == leaders.Memory.Memory.Usage {
			leaders.MemoryTies++
		}
	}
	return leaders
}

func podContainerResources(pod *corev1.Pod) map[string]corev1.ResourceRequirements {
	result := make(map[string]corev1.ResourceRequirements, len(pod.Spec.Containers))
	for _, container := range pod.Spec.Containers {
		result[container.Name] = container.Resources
	}
	return result
}

func configuredQuantity(values corev1.ResourceList, name corev1.ResourceName) *resource.Quantity {
	value, ok := values[name]
	if !ok {
		return nil
	}
	return &value
}

func addConfiguredResources(target *utilizationValue, request, limit *resource.Quantity, cpu bool) {
	if request == nil {
		target.MissingRequestCount++
	} else if cpu {
		target.Request += request.MilliValue()
	} else {
		target.Request += request.Value()
	}
	if limit == nil {
		target.MissingLimitCount++
	} else if cpu {
		target.Limit += limit.MilliValue()
	} else {
		target.Limit += limit.Value()
	}
}

func finalizeUtilization(value *utilizationValue) {
	if value.Request > 0 && value.MissingRequestCount == 0 {
		percentage := float64(value.Usage) / float64(value.Request) * 100
		value.RequestUtilization = &percentage
	}
	if value.Limit > 0 && value.MissingLimitCount == 0 {
		percentage := float64(value.Usage) / float64(value.Limit) * 100
		value.LimitUtilization = &percentage
	}
}

func quantityValue(value any, cpu bool) (int64, bool) {
	text, ok := value.(string)
	if !ok || text == "" {
		return 0, false
	}
	quantity, err := resource.ParseQuantity(text)
	if err != nil || quantity.Sign() < 0 {
		return 0, false
	}
	if cpu {
		return quantity.MilliValue(), true
	}
	return quantity.Value(), true
}

func workloadForPod(pod *corev1.Pod, replicaSetOwners map[string]workloadIdentity) workloadIdentity {
	identity := workloadIdentity{Kind: "Pod", Namespace: pod.Namespace, Name: pod.Name}
	owner := controllerOwner(pod.OwnerReferences)
	if owner == nil {
		return identity
	}
	identity.Kind = owner.Kind
	identity.Name = owner.Name
	if owner.Kind == "ReplicaSet" {
		if resolved, ok := replicaSetOwners[pod.Namespace+"/"+owner.Name]; ok {
			return resolved
		}
	}
	return identity
}

func controllerOwner(owners []metav1.OwnerReference) *metav1.OwnerReference {
	for i := range owners {
		if owners[i].Controller != nil && *owners[i].Controller {
			return &owners[i]
		}
	}
	return nil
}

func matchesUtilizationSearch(pod *corev1.Pod, workload workloadIdentity, needle string) bool {
	if needle == "" || strings.Contains(strings.ToLower(pod.Name), needle) || strings.Contains(strings.ToLower(workload.Name), needle) {
		return true
	}
	for _, value := range pod.Labels {
		if strings.Contains(strings.ToLower(value), needle) {
			return true
		}
	}
	return false
}
