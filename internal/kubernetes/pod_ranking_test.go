package kubernetes

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/mvaldes14/nerv/internal/investigation"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
)

func TestPodLeadersSurviveWorkloadTruncation(t *testing.T) {
	for _, missing := range []bool{false, true} {
		t.Run(fmt.Sprintf("missing_metrics=%v", missing), func(t *testing.T) {
			pods := []runtime.Object{}
			dynamicClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{podMetricsGVR: "PodMetricsList"})
			for i := 0; i < 40; i++ {
				name := fmt.Sprintf("worker-%02d", i)
				pods = append(pods, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "apps"}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app"}, {Name: "sidecar"}}}})
				if missing && i == 39 {
					continue
				}
				metric := &unstructured.Unstructured{Object: map[string]any{
					"apiVersion": "metrics.k8s.io/v1beta1", "kind": "PodMetrics", "metadata": map[string]any{"name": name, "namespace": "apps"},
					"containers": []any{
						map[string]any{"name": "app", "usage": map[string]any{"cpu": fmt.Sprintf("%dm", i+1), "memory": fmt.Sprintf("%dMi", 40-i)}},
						map[string]any{"name": "sidecar", "usage": map[string]any{"cpu": "10m", "memory": "10Mi"}},
					},
				}}
				if err := dynamicClient.Tracker().Create(podMetricsGVR, metric, "apps"); err != nil {
					t.Fatal(err)
				}
			}
			client := NewWithClients(fake.NewClientset(pods...), dynamicClient)
			result := client.Execute(context.Background(), investigation.ToolCall{ID: "rank", Function: investigation.ToolCallFunction{Name: "get_resource_utilization", Arguments: `{"namespace":"apps","label_selector":"","name_contains":"","limit":1,"max_bytes":4096}`}})
			if result.Error != "" {
				t.Fatal(result.Error)
			}
			var output struct {
				Result resourceUtilizationResult `json:"result"`
			}
			if err := json.Unmarshal([]byte(result.Content), &output); err != nil {
				t.Fatal(err)
			}
			leaders := output.Result.PodLeaders
			wantCPU := "worker-39"
			if missing {
				wantCPU = "worker-38"
			}
			if leaders.CPU == nil || leaders.Memory == nil || leaders.CPU.Name != wantCPU || leaders.Memory.Name != "worker-00" {
				t.Fatalf("wrong Pod leaders: %+v", leaders)
			}
			if leaders.Complete == missing || leaders.Memory.Memory.Usage != 50*1024*1024 {
				t.Fatalf("wrong coverage or container aggregation: %+v", leaders)
			}
			if !output.Result.Truncated || len(output.Result.Workloads) != 1 || len(result.Content) > 4096 {
				t.Fatalf("output bound violated: %s", result.Content)
			}
		})
	}
}

func TestPodLeaderTiesDeterministic(t *testing.T) {
	for i := 0; i < 50; i++ {
		leaders := rankPodUsage(map[string]*workloadUtilization{
			"apps/z": {Name: "z", CPU: utilizationValue{Usage: 10}, Memory: utilizationValue{Usage: 100}},
			"apps/a": {Name: "a", CPU: utilizationValue{Usage: 10}, Memory: utilizationValue{Usage: 100}},
		})
		if leaders.CPU.Name != "a" || leaders.Memory.Name != "a" || leaders.CPUTies != 2 || leaders.MemoryTies != 2 {
			t.Fatalf("unstable ties: %+v", leaders)
		}
	}
}
