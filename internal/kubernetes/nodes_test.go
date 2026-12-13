package kubernetes

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/mvaldes14/nerv/internal/investigation"
)

func nodeFixture(name string, condition corev1.ConditionStatus) *corev1.Node {
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID("uid-" + name), CreationTimestamp: metav1.NewTime(time.Now().Add(-time.Hour))},
		Status: corev1.NodeStatus{
			Capacity:    corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4"), corev1.ResourceMemory: resource.MustParse("8Gi")},
			Allocatable: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("3500m"), corev1.ResourceMemory: resource.MustParse("7Gi")},
		},
	}
	if condition != "" {
		node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: condition}}
	}
	return node
}

func runNodeTool(c *Client, name, arguments string) investigation.ToolResult {
	return c.Execute(context.Background(), investigation.ToolCall{Function: investigation.ToolCallFunction{Name: name, Arguments: arguments}})
}

func decodeNodeResult[T any](t *testing.T, tool investigation.ToolResult) T {
	t.Helper()
	var output struct {
		OK     bool `json:"ok"`
		Result T    `json:"result"`
	}
	if err := json.Unmarshal([]byte(tool.Content), &output); err != nil || !output.OK || tool.Error != "" {
		t.Fatalf("bad %s response (%v): %+v", tool.Name, err, tool)
	}
	return output.Result
}

func TestNodeInventoryAndDetail(t *testing.T) {
	ready := nodeFixture("a-ready", corev1.ConditionTrue)
	down := nodeFixture("b-down", corev1.ConditionFalse)
	unknown := nodeFixture("c-unknown", "")
	down.Labels = map[string]string{"pool": "edge", "node-role.kubernetes.io/worker": "", "kubernetes.io/role": "worker", "node-role.kubernetes.io/control-plane": ""}
	down.Spec.Unschedulable = true
	down.Spec.Taints = []corev1.Taint{{Key: "maintenance", Effect: corev1.TaintEffectNoSchedule}}
	down.Status.NodeInfo = corev1.NodeSystemInfo{KubeletVersion: "v1.33.0", ContainerRuntimeVersion: "containerd://2.0", OperatingSystem: "linux", OSImage: "Debian", Architecture: "arm64"}
	stamp := metav1.NewTime(time.Now().UTC().Truncate(time.Second))
	down.Status.Conditions[0].Reason = "KubeletNotReady"
	down.Status.Conditions[0].Message = "example not-ready message"
	down.Status.Conditions[0].LastHeartbeatTime = stamp
	down.Status.Conditions[0].LastTransitionTime = stamp
	down.Status.Conditions = append(down.Status.Conditions, corev1.NodeCondition{Type: corev1.NodeDiskPressure, Status: corev1.ConditionTrue})
	c := NewWithClient(fake.NewClientset(ready, down, unknown))

	all := decodeNodeResult[nodeInventoryResult](t, runNodeTool(c, "list_nodes", `{}`))
	if all.TotalNodeCount != 3 || all.ReadyCount != 1 || all.NotReadyCount != 1 || all.UnknownCount != 1 || !all.Complete || all.ObservedAt.IsZero() {
		t.Fatalf("unexpected inventory: %+v", all)
	}
	filtered := decodeNodeResult[nodeInventoryResult](t, runNodeTool(c, "list_nodes", `{"name":"b-down","label_selector":"pool=edge"}`))
	if filtered.TotalNodeCount != 1 || !filtered.Items[0].Unschedulable || filtered.Items[0].Conditions[corev1.NodeDiskPressure] != corev1.ConditionTrue || strings.Join(filtered.Items[0].Roles, ",") != "control-plane,worker" {
		t.Fatalf("unexpected filtered inventory: %+v", filtered)
	}
	zero := decodeNodeResult[nodeInventoryResult](t, runNodeTool(c, "list_nodes", `{"name":"b-down","label_selector":"pool=other"}`))
	if zero.TotalNodeCount != 0 || !zero.Complete {
		t.Fatalf("unexpected zero-match inventory: %+v", zero)
	}
	limited := decodeNodeResult[nodeInventoryResult](t, runNodeTool(c, "list_nodes", `{"limit":1}`))
	if limited.ReturnedCount != 1 || limited.Items[0].Name != down.Name || !limited.CountComplete || !limited.Truncated || limited.Complete {
		t.Fatalf("unexpected limited inventory: %+v", limited)
	}
	bounded := runNodeTool(c, "list_nodes", `{"max_bytes":290}`)
	value := decodeNodeResult[nodeInventoryResult](t, bounded)
	if len(bounded.Content) > 290 || value.ReturnedCount != 0 || value.TotalNodeCount != 3 || !value.Truncated || !value.CountComplete {
		t.Fatalf("unexpected byte-limited inventory: %s", bounded.Content)
	}
	detail := runNodeTool(c, "get_node", `{"name":"b-down"}`)
	valueMap := decodeNodeResult[map[string]any](t, detail)
	for key, want := range map[string]any{"name": down.Name, "uid": string(down.UID), "readiness": "NotReady", "host_reachability": "not_measured", "unschedulable": true, "kubeletVersion": "v1.33.0", "containerRuntimeVersion": "containerd://2.0", "operatingSystem": "linux", "architecture": "arm64"} {
		if valueMap[key] != want {
			t.Errorf("%s=%v, want %v", key, valueMap[key], want)
		}
	}
	for _, want := range []string{`"lastHeartbeatTime":"` + stamp.Format(time.RFC3339), `"lastTransitionTime":"` + stamp.Format(time.RFC3339), `"reason":"KubeletNotReady"`, `"message":"example not-ready message"`, `"taints":[{"key":"maintenance"`, `"createdAt":`, `"capacity":`, `"allocatable":`} {
		if !strings.Contains(detail.Content, want) {
			t.Errorf("node detail missing %q: %s", want, detail.Content)
		}
	}
}

func nodeSample(name, cpu, memory string, stamp time.Time) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "metrics.k8s.io/v1beta1", "kind": "NodeMetrics", "metadata": map[string]any{"name": name},
		"timestamp": stamp.UTC().Format(time.RFC3339Nano), "window": "30s", "usage": map[string]any{"cpu": cpu, "memory": memory},
	}}
}

func TestNodeMetricsCoverageAndUtilization(t *testing.T) {
	now := time.Now()
	fresh := nodeFixture("a-fresh", corev1.ConditionTrue)
	stale := nodeFixture("b-stale", corev1.ConditionFalse)
	missing := nodeFixture("c-missing", corev1.ConditionUnknown)
	invalid := nodeFixture("d-invalid", corev1.ConditionTrue)
	core := fake.NewClientset(fresh, stale, missing, invalid)
	metrics := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{nodeMetricsGVR: "NodeMetricsList"})
	for _, sample := range []*unstructured.Unstructured{
		nodeSample(fresh.Name, "1750000000n", "4Gi", now), nodeSample(stale.Name, "100m", "1Gi", now.Add(-5*time.Minute)),
		nodeSample(invalid.Name, "bad-unit", "0", now), nodeSample("orphan", "42", "8Gi", now),
	} {
		if err := metrics.Tracker().Create(nodeMetricsGVR, sample, ""); err != nil {
			t.Fatal(err)
		}
	}
	c := NewWithClients(core, metrics)
	all := decodeNodeResult[nodeMetricsListResult](t, runNodeTool(c, "list_node_metrics", `{"sort_by":"cpu_usage"}`))
	if all.EligibleNodeCount != 4 || all.MeasuredNodeCount != 2 || all.FreshNodeCount != 1 || all.StaleNodeCount != 1 || all.MissingNodeCount != 1 || all.InvalidNodeCount != 1 || !all.CountComplete || all.Truncated || all.Complete {
		t.Fatalf("unexpected coverage: %+v", all)
	}
	core.ClearActions()
	metrics.ClearActions()
	one := decodeNodeResult[nodeMetricsResult](t, runNodeTool(c, "get_node_metrics", `{"name":"a-fresh"}`))
	for _, actions := range [][]k8stesting.Action{core.Actions(), metrics.Actions()} {
		if len(actions) != 1 || !actions[0].Matches("get", "nodes") || actions[0].(k8stesting.GetAction).GetName() != fresh.Name {
			t.Fatalf("expected only an exact node GET, got %v", actions)
		}
	}
	a := one.Items[0]
	if a.Timestamp == nil || !a.Timestamp.Equal(now) || a.Window != "30s" || a.SampleStatus != "fresh" {
		t.Fatalf("unexpected sample metadata: %+v", a)
	}
	if cpu := a.CPUMillicores; cpu.Usage == nil || *cpu.Usage != 1750 || *cpu.Capacity != 4000 || *cpu.Allocatable != 3500 || *cpu.PercentOfCapacity != 43.75 || *cpu.PercentOfAllocatable != 50 {
		t.Fatalf("unexpected CPU: %+v", cpu)
	}
	if mem := a.MemoryWorkingSetBytes; mem.Usage == nil || *mem.Usage != 4<<30 || *mem.Capacity != 8<<30 || *mem.Allocatable != 7<<30 || *mem.PercentOfCapacity != 50 {
		t.Fatalf("unexpected memory: %+v", mem)
	}
	for i, want := range []string{"stale", "missing", "invalid"} {
		row := all.Items[i+1]
		if row.SampleStatus != want || (row.CPUMillicores == nil) != (want != "stale") {
			t.Errorf("unexpected sample: %+v, want %s", row, want)
		}
	}
	for _, x := range []struct{ name, state string }{{fresh.Name, "fresh"}, {missing.Name, "missing"}} {
		one := decodeNodeResult[nodeMetricsResult](t, runNodeTool(c, "get_node_metrics", fmt.Sprintf(`{"name":%q}`, x.name)))
		if one.EligibleNodeCount != 1 || one.ReturnedCount != 1 || one.Items[0].SampleStatus != x.state || one.Complete != (x.state == "fresh") {
			t.Errorf("unexpected scoped metrics: %+v", one)
		}
	}
	bounded := runNodeTool(c, "list_node_metrics", `{"sort_by":"cpu_usage","max_bytes":650}`)
	value := decodeNodeResult[nodeMetricsListResult](t, bounded)
	if len(bounded.Content) > 650 || !value.Truncated || !value.CountComplete || value.EligibleNodeCount != 4 || value.ReturnedCount != len(value.Items) || value.ReturnedCount >= 4 {
		t.Fatalf("unexpected byte-limited metrics: %s", bounded.Content)
	}
	unavailable := runNodeTool(NewWithClient(core), "get_node_metrics", `{"name":"a-fresh"}`)
	if unavailable.Outcome != investigation.EvidenceUnavailable {
		t.Fatalf("unexpected missing client response: %+v", unavailable)
	}
}

func TestListNodeMetricsRanksBeforeLimiting(t *testing.T) {
	now := time.Now()
	core := fake.NewClientset()
	metrics := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{nodeMetricsGVR: "NodeMetricsList"})
	for _, fixture := range []struct {
		name, cpu, memory, cpuCapacity, memoryCapacity string
		age                                            time.Duration
	}{
		{"a-small", "900m", "2Gi", "1", "2Gi", 0},
		{"b-no-capacity", "1100m", "1Gi", "", "", 0},
		{"x-stale", "4000m", "4Gi", "4", "8Gi", 5 * time.Minute},
		{"y-big", "2000m", "1Gi", "4", "8Gi", 0},
		{"z-memory", "900m", "3Gi", "4", "8Gi", 0},
	} {
		node := nodeFixture(fixture.name, corev1.ConditionTrue)
		node.Status.Capacity = nil
		if fixture.cpuCapacity != "" {
			node.Status.Capacity = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(fixture.cpuCapacity), corev1.ResourceMemory: resource.MustParse(fixture.memoryCapacity)}
		}
		if err := core.Tracker().Create(corev1.SchemeGroupVersion.WithResource("nodes"), node, ""); err != nil {
			t.Fatal(err)
		}
		if err := metrics.Tracker().Create(nodeMetricsGVR, nodeSample(fixture.name, fixture.cpu, fixture.memory, now.Add(-fixture.age)), ""); err != nil {
			t.Fatal(err)
		}
	}
	c := NewWithClients(core, metrics)
	for _, tc := range []struct {
		sortBy, first, second string
		rankable              int
	}{
		{"cpu_usage", "y-big", "b-no-capacity", 4},
		{"memory_usage", "z-memory", "a-small", 4},
		{"cpu_percent_of_capacity", "a-small", "y-big", 3},
		{"memory_percent_of_capacity", "a-small", "z-memory", 3},
	} {
		t.Run(tc.sortBy, func(t *testing.T) {
			result := decodeNodeResult[nodeMetricsListResult](t, runNodeTool(c, "list_node_metrics", fmt.Sprintf(`{"sort_by":%q,"limit":2}`, tc.sortBy)))
			if !result.CountComplete || !result.Truncated || result.RankingComplete || result.RankableNodeCount != tc.rankable || result.StaleNodeCount != 1 || result.ReturnedCount != 2 {
				t.Fatalf("unexpected coverage: %+v", result)
			}
			if result.Items[0].Name != tc.first || result.Items[0].Rank != 1 || result.Items[1].Name != tc.second || result.Items[1].Rank != 2 {
				t.Fatalf("unexpected ranking: %+v", result.Items)
			}
		})
	}
}

func TestNodeQueryValidation(t *testing.T) {
	c := NewWithClient(fake.NewClientset())
	for name, cases := range map[string][]string{
		"list_nodes":        {`{"name":"node*"}`, `{"label_selector":"pool in ("}`, `{"extra":false}`, `{"limit":201}`},
		"get_node_metrics":  {`{}`, `{"name":""}`, `{"name":null}`, `{"name":" "}`, `{"name":"../node"}`, `{"name":"a","limit":1}`},
		"list_node_metrics": {`{}`, `{"sort_by":"bad"}`, `{"sort_by":"cpu_usage","name":"a"}`, `{"sort_by":"memory_usage","limit":0}`},
		"list_workloads":    {`{"kind":"all","node_name":"node"}`, `{"kind":"pod","node_name":"node*"}`},
	} {
		for _, args := range cases {
			if got := runNodeTool(c, name, args); got.Outcome != investigation.EvidenceInvalidArguments {
				t.Errorf("%s %s: got %+v", name, args, got)
			}
		}
	}
}
