package kubernetes

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/mvaldes14/nerv/internal/investigation"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
)

func TestResourceRankingRanksBeforeLimit(t *testing.T) {
	pods := []runtime.Object{}
	metrics := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{podMetricsGVR: "PodMetricsList"})
	for _, item := range []struct{ name, cpu, memory string }{{"a", "10m", "100Mi"}, {"b", "20m", "200Mi"}, {"z", "90m", "100Mi"}, {"unmeasured", "", ""}} {
		pods = append(pods, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: item.name, Namespace: "apps"}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app"}}}})
		if item.cpu == "" {
			continue
		}
		metric := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "metrics.k8s.io/v1beta1", "kind": "PodMetrics", "metadata": map[string]any{"name": item.name, "namespace": "apps"},
			"timestamp": "2026-01-01T00:00:00Z", "window": "30s",
			"containers": []any{map[string]any{"name": "app", "usage": map[string]any{"cpu": item.cpu, "memory": item.memory}}},
		}}
		if err := metrics.Tracker().Create(podMetricsGVR, metric, "apps"); err != nil {
			t.Fatal(err)
		}
	}
	client := NewWithClients(fake.NewClientset(pods...), metrics)
	for _, tc := range []struct{ kind, metric, first, second string }{{"pod", "cpu", "z", "b"}, {"workload", "memory", "b", "a"}} {
		result := client.Execute(context.Background(), investigation.ToolCall{ID: "rank", Function: investigation.ToolCallFunction{Name: "rank_resource_usage", Arguments: `{"namespace":"apps","label_selector":"","name_contains":"","kind":"` + tc.kind + `","metric":"` + tc.metric + `","limit":2}`}})
		var output struct {
			Result resourceRankingResult `json:"result"`
		}
		if result.Error != "" {
			t.Fatalf("ranking: %+v", result)
		}
		if err := json.Unmarshal([]byte(result.Content), &output); err != nil {
			t.Fatal(err)
		}
		got := output.Result
		if got.Complete || got.MeasuredPods != 3 || got.EligiblePods != 4 || got.ObservedCount != 3 || got.ReturnedCount != 2 || len(got.Items) != 2 || got.Items[0].Name != tc.first || got.Items[1].Name != tc.second || got.Samples.MinWindowNS != 30000000000 {
			t.Fatalf("wrong ranking: %+v", got)
		}
	}
}

func TestMemoryLimitRiskRanksContainersBeforeWorkloadBounds(t *testing.T) {
	controller := true
	pods := []runtime.Object{}
	metrics := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{podMetricsGVR: "PodMetricsList"})
	for _, item := range []struct {
		pod, workload, usage, limit string
	}{
		{"a-pod", "alpha", "20Mi", "100Mi"},
		{"z-pod", "zeta", "90Mi", "100Mi"},
		{"tie-pod", "tie", "90Mi", "100Mi"},
		{"missing-limit", "omega", "10Mi", ""},
		{"unmeasured", "unmeasured", "", "100Mi"},
	} {
		container := corev1.Container{Name: "app"}
		if item.limit != "" {
			container.Resources.Limits = corev1.ResourceList{corev1.ResourceMemory: resource.MustParse(item.limit)}
		}
		pods = append(pods, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: item.pod, Namespace: "apps", OwnerReferences: []metav1.OwnerReference{{Kind: "Deployment", Name: item.workload, Controller: &controller}}},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{container}},
		})
		if item.usage == "" {
			continue
		}
		metric := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "metrics.k8s.io/v1beta1", "kind": "PodMetrics", "metadata": map[string]any{"name": item.pod, "namespace": "apps"},
			"containers": []any{map[string]any{"name": "app", "usage": map[string]any{"cpu": "1m", "memory": item.usage}}},
		}}
		if err := metrics.Tracker().Create(podMetricsGVR, metric, "apps"); err != nil {
			t.Fatal(err)
		}
	}
	client := NewWithClients(fake.NewClientset(pods...), metrics)
	got, err := client.getResourceUtilization(context.Background(), utilizationArgs{Namespace: "apps", Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	risk := got.MemoryLimitRisk
	if risk.Complete || risk.EligibleContainers != 5 || risk.MeasuredContainers != 4 || risk.RankedContainers != 3 || risk.MissingLimitCount != 1 || risk.UnmeasuredCount != 1 || len(risk.Items) != 1 {
		t.Fatalf("incorrect risk coverage: %+v", risk)
	}
	first := risk.Items[0]
	if first.Pod != "tie-pod" || first.Workload != "tie" || first.Container != "app" || first.Usage != 90*1024*1024 || first.Limit != 100*1024*1024 || first.UtilizationPct != 90 {
		t.Fatalf("high-risk identity or ratio lost: %+v", first)
	}
	encoded, err := encodeResourceUtilizationOutput(got, 8192)
	if err != nil {
		t.Fatal(err)
	}
	var output struct {
		Result resourceUtilizationResult `json:"result"`
	}
	if err := json.Unmarshal([]byte(encoded), &output); err != nil {
		t.Fatal(err)
	}
	if len(output.Result.Workloads) != 1 || output.Result.Workloads[0].Name != "alpha" || len(output.Result.MemoryLimitRisk.Items) != 1 || output.Result.MemoryLimitRisk.Items[0].Pod != "tie-pod" {
		t.Fatalf("bounded workload output dropped independent risk ranking: %s", encoded)
	}
}

func TestMissingResourceConfigDoesNotNeedMetricsAndDistinguishesZero(t *testing.T) {
	zero := resource.MustParse("0")
	client := NewWithClient(fake.NewClientset(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "api", Namespace: "apps"},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: zero},
			Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("128Mi")},
		}}}},
	}))
	result := client.Execute(context.Background(), investigation.ToolCall{ID: "config", Function: investigation.ToolCallFunction{Name: "list_missing_resource_config", Arguments: `{"namespace":"apps","label_selector":"","name_contains":"api","limit":10}`}})
	var output struct {
		Result missingResourceConfigResult `json:"result"`
	}
	if result.Error != "" {
		t.Fatalf("inventory: %+v", result)
	}
	if err := json.Unmarshal([]byte(result.Content), &output); err != nil {
		t.Fatal(err)
	}
	if !output.Result.CountComplete || len(output.Result.Items) != 1 {
		t.Fatalf("inventory: %+v", output.Result)
	}
	got := output.Result.Items[0]
	if got.MissingCPURequest || !got.MissingCPULimit || !got.MissingMemoryRequest || got.MissingMemoryLimit {
		t.Fatalf("wrong missing config: %+v", got)
	}
	var usage utilizationValue
	addConfiguredResources(&usage, &zero, nil, true)
	if usage.MissingRequestCount != 0 || usage.MissingLimitCount != 1 || usage.Request != 0 {
		t.Fatalf("zero configuration conflated with absence: %+v", usage)
	}
}

func TestRankingRejectsConflictingDuplicateSamplesAndNegativeUsage(t *testing.T) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "api", Namespace: "apps"}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "duplicate"}, {Name: "negative"}, {Name: "valid"}}}}
	metrics := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{podMetricsGVR: "PodMetricsList"})
	metric := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "metrics.k8s.io/v1beta1", "kind": "PodMetrics", "metadata": map[string]any{"name": "api", "namespace": "apps"},
		"containers": []any{
			map[string]any{"name": "duplicate", "usage": map[string]any{"cpu": "999m", "memory": "1Gi"}},
			map[string]any{"name": "duplicate", "usage": map[string]any{"cpu": "1m", "memory": "1Mi"}},
			map[string]any{"name": "negative", "usage": map[string]any{"cpu": "-1m", "memory": "1Mi"}},
			map[string]any{"name": "valid", "usage": map[string]any{"cpu": "0", "memory": "2Mi"}},
		},
	}}
	if err := metrics.Tracker().Create(podMetricsGVR, metric, "apps"); err != nil {
		t.Fatal(err)
	}
	client := NewWithClients(fake.NewClientset(pod), metrics)
	got, err := client.getResourceUtilization(context.Background(), utilizationArgs{Namespace: "apps", Limit: 1, rankKind: "pod", rankMetric: "cpu"})
	if err != nil {
		t.Fatal(err)
	}
	if got.Ranking.Complete || got.Ranking.MeasuredContainers != 1 || got.InvalidUsageCount != 3 || len(got.Ranking.Items) != 1 || got.Ranking.Items[0].CPU.Usage != 0 || got.Ranking.Items[0].Memory.Usage != 2*1024*1024 {
		t.Fatalf("ambiguous or negative samples were aggregated: %+v", got.Ranking)
	}
}
