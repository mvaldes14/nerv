package kubernetes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/mvaldes14/nerv/internal/investigation"
)

func TestKubernetesToolFailureClassificationAndSanitization(t *testing.T) {
	cases := []struct {
		err    error
		want   investigation.EvidenceOutcome
		status int
	}{
		{apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "secret-name", errors.New("token=private")), investigation.EvidenceForbidden, 403},
		{apierrors.NewNotFound(schema.GroupResource{Resource: "pods"}, "missing"), investigation.EvidenceUnavailable, 404},
		{apierrors.NewTimeoutError("slow", 1), investigation.EvidenceTimeout, 0},
	}
	client := NewWithClient(fake.NewClientset())
	for _, tc := range cases {
		outcome, _, _, status := classifyKubernetesToolError(tc.err)
		if outcome != tc.want || status != tc.status {
			t.Errorf("classification=(%q,%d), want (%q,%d)", outcome, status, tc.want, tc.status)
		}
		content := client.errorOutput(tc.err)
		if strings.Contains(content, "private") || strings.Contains(content, "secret-name") {
			t.Errorf("error output leaked details: %s", content)
		}
	}
}

func TestNormalizeOptionalNamespace(t *testing.T) {
	for input, want := range map[string]string{"": "", "all": "", "ALL": "", " all ": "", "apps": "apps", " apps ": "apps"} {
		if got := normalizeOptionalNamespace(input); got != want {
			t.Errorf("normalizeOptionalNamespace(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestAgentToolDefinitionsAreStrict(t *testing.T) {
	tools := NewWithClient(fake.NewClientset()).Definitions()
	if len(tools) != 18 {
		t.Fatalf("definitions = %d, want 18", len(tools))
	}
	for _, tool := range tools {
		if !tool.Function.Strict {
			t.Errorf("tool %s is not strict", tool.Function.Name)
		}
		if got := tool.Function.Parameters["additionalProperties"]; got != false {
			t.Errorf("tool %s additionalProperties = %#v", tool.Function.Name, got)
		}
		if _, ok := tool.Function.Parameters["required"]; !ok {
			t.Errorf("tool %s missing required fields", tool.Function.Name)
		}
		if strings.TrimSpace(tool.Function.Description) == "" {
			t.Errorf("tool %s missing description", tool.Function.Name)
		}
		for name, field := range tool.Function.Parameters["properties"].(map[string]any) {
			description, _ := field.(map[string]any)["description"].(string)
			if strings.TrimSpace(description) == "" {
				t.Errorf("tool %s parameter %s missing description", tool.Function.Name, name)
			}
		}
	}
}

func TestRegistryPreservesNativeCatalogWireFormat(t *testing.T) {
	client := NewWithClient(fake.NewClientset())
	client.ConfigureAgentTools(32768, 1000)
	registry, err := investigation.NewToolRegistry(client, 32768)
	if err != nil {
		t.Fatal(err)
	}
	got, err := json.Marshal(registry.Definitions())
	if err != nil {
		t.Fatal(err)
	}
	want, err := json.Marshal(client.Definitions())
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Fatal("registered Kubernetes catalog differs from the native wire format")
	}
}

func TestResourceAndRestartDescriptionsPreserveMeasurementSemantics(t *testing.T) {
	want := map[string][]string{
		"get_resource_utilization": {"Current Pod CPU/memory usage", "top five measured memory-limit ratios", "Not a ranking", "Missing limits are not zero usage"},
		"rank_resource_usage":      {"Top-N current absolute CPU or memory usage", "Check complete and scan_complete", "Not limit ratios"},
		"list_workloads":           {"count_complete=true", "zero applies only to the exact filter", "not interval restart counts"},
	}
	for _, tool := range NewWithClient(fake.NewClientset()).Definitions() {
		phrases, ok := want[tool.Function.Name]
		if !ok {
			continue
		}
		for _, phrase := range phrases {
			if !strings.Contains(tool.Function.Description, phrase) {
				t.Errorf("%s description missing %q", tool.Function.Name, phrase)
			}
		}
	}
}

func TestToolDefinitionsKeepOperationalLimitsServerSide(t *testing.T) {
	for _, tool := range NewWithClient(fake.NewClientset()).Definitions() {
		properties := tool.Function.Parameters["properties"].(map[string]any)
		required := tool.Function.Parameters["required"].([]string)
		for _, field := range []string{"max_bytes", "tail_lines"} {
			if _, exists := properties[field]; exists {
				t.Fatalf("%s exposes operational argument %s", tool.Function.Name, field)
			}
		}
		if len(properties) != len(required) {
			t.Fatalf("%s is not a strict required-field schema", tool.Function.Name)
		}
	}
}

func TestAgentClusterHealthSummarizesCurrentAPIState(t *testing.T) {
	replicas := int32(2)
	client := NewWithClient(fake.NewClientset(
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}, Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}},
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-2"}, Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionFalse}}}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "healthy", Namespace: "apps"}, Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pending", Namespace: "apps"}, Status: corev1.PodStatus{Phase: corev1.PodPending}},
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "api", Namespace: "apps", Generation: 1}, Spec: appsv1.DeploymentSpec{Replicas: &replicas}, Status: appsv1.DeploymentStatus{ObservedGeneration: 1, AvailableReplicas: 1}},
		&corev1.Event{ObjectMeta: metav1.ObjectMeta{Name: "warning", Namespace: "apps"}, Type: corev1.EventTypeWarning, Reason: "FailedScheduling", Message: "no capacity", InvolvedObject: corev1.ObjectReference{Kind: "Pod", Name: "pending"}},
	))
	result := client.Execute(context.Background(), investigation.ToolCall{ID: "health-1", Function: investigation.ToolCallFunction{Name: "get_cluster_health", Arguments: `{"warning_limit":10,"max_bytes":8192}`}})
	if result.Error != "" {
		t.Fatal(result.Error)
	}
	for _, want := range []string{`"api_server_reachable":true`, `"nodes":{"total":2,"ready":1,"not_ready":1`, `"pods":{"total":2,"ready":1,"not_ready":1,"pending":1,"running":1`, `"deployments":{"total":1,"healthy":0,"degraded":1`, `"reason":"FailedScheduling"`, `use get_resource_utilization`} {
		if !strings.Contains(result.Content, want) {
			t.Fatalf("cluster health missing %s: %s", want, result.Content)
		}
	}
}

func TestClusterHealthSeparatesCompletedTerminatingAndUnhealthyPods(t *testing.T) {
	now := metav1.Now()
	client := NewWithClient(fake.NewClientset(
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "ready", Namespace: "apps"}, Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "not-ready", Namespace: "apps"}, Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse, Reason: "ContainersNotReady"}}}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pending", Namespace: "apps"}, Status: corev1.PodStatus{Phase: corev1.PodPending, Reason: "Unschedulable"}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "failed", Namespace: "jobs"}, Status: corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Error"}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "completed", Namespace: "jobs"}, Status: corev1.PodStatus{Phase: corev1.PodSucceeded}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "terminating", Namespace: "apps", DeletionTimestamp: &now, Finalizers: []string{"test"}}, Status: corev1.PodStatus{Phase: corev1.PodRunning}},
	))

	health, err := client.getClusterHealth(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if health.Pods.Total != 6 || health.Pods.Running != 2 || health.Pods.Pending != 1 || health.Pods.Failed != 1 || health.Pods.Succeeded != 1 || health.Pods.Terminating != 1 {
		t.Fatalf("unexpected Pod lifecycle counts: %#v", health.Pods.clusterHealthCount)
	}
	if health.Pods.Ready != 1 || health.Pods.NotReady != 3 || health.Pods.UnhealthyCount != 3 {
		t.Fatalf("completed or terminating Pod inflated unhealthy counts: %#v", health.Pods)
	}
	for _, issue := range health.Pods.Unhealthy {
		if issue.Name == "completed" || issue.Name == "terminating" {
			t.Fatalf("non-unhealthy Pod included: %#v", issue)
		}
	}
}

func TestClusterHealthPreservesSectionsWhenDeploymentListForbidden(t *testing.T) {
	clientset := fake.NewClientset(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pending", Namespace: "apps"}, Status: corev1.PodStatus{Phase: corev1.PodPending}})
	clientset.PrependReactor("list", "deployments", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: "apps", Resource: "deployments"}, "", errors.New("denied"))
	})
	client := NewWithClient(clientset)

	health, err := client.getClusterHealth(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if health.Complete || health.Deployments.Coverage.Complete || health.Deployments.Coverage.Outcome != string(investigation.EvidenceForbidden) {
		t.Fatalf("deployment coverage not marked forbidden: %#v", health.Deployments.Coverage)
	}
	if health.Pods.Total != 1 || health.Pods.Pending != 1 || !health.Pods.Coverage.Complete {
		t.Fatalf("successful Pod section lost after Deployment failure: %#v", health.Pods)
	}
}

func TestClusterHealthHandlesPaginationAndWorkloadGenerations(t *testing.T) {
	zero := int32(0)
	clientset := fake.NewClientset(
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "scaled-zero", Namespace: "apps", Generation: 2}, Spec: appsv1.DeploymentSpec{Replicas: &zero}, Status: appsv1.DeploymentStatus{ObservedGeneration: 2}},
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "stale-zero", Namespace: "apps", Generation: 3}, Spec: appsv1.DeploymentSpec{Replicas: &zero}, Status: appsv1.DeploymentStatus{ObservedGeneration: 2}},
	)
	page := 0
	clientset.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		page++
		if page == 1 {
			return true, &corev1.PodList{ListMeta: metav1.ListMeta{Continue: "next"}, Items: []corev1.Pod{{ObjectMeta: metav1.ObjectMeta{Name: "one", Namespace: "apps"}, Status: corev1.PodStatus{Phase: corev1.PodRunning}}}}, nil
		}
		return true, &corev1.PodList{Items: []corev1.Pod{{ObjectMeta: metav1.ObjectMeta{Name: "two", Namespace: "apps"}, Status: corev1.PodStatus{Phase: corev1.PodPending}}}}, nil
	})
	client := NewWithClient(clientset)

	health, err := client.getClusterHealth(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if page != 2 || health.Pods.Total != 2 || !health.Pods.Coverage.Complete {
		t.Fatalf("pagination not consumed safely: pages=%d pods=%#v", page, health.Pods)
	}
	if health.Deployments.Healthy != 1 || health.Deployments.Degraded != 1 || health.Deployments.UnhealthyCount != 1 || health.Deployments.Unhealthy[0].Reason != "StaleObservedGeneration" || health.Deployments.Unhealthy[0].DesiredReplicas == nil || *health.Deployments.Unhealthy[0].DesiredReplicas != 0 {
		t.Fatalf("scale-to-zero or generation handling incorrect: %#v", health.Deployments)
	}
}

func TestClusterHealthEmptyClusterIsComplete(t *testing.T) {
	health, err := NewWithClient(fake.NewClientset()).getClusterHealth(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if !health.Complete || !health.APIServerReachable || health.Nodes.Total != 0 || health.Pods.Total != 0 || health.WarningEvents.MatchedCount != 0 {
		t.Fatalf("unexpected empty cluster health: %#v", health)
	}
}

func TestClusterHealthWarningFailureIsPartial(t *testing.T) {
	clientset := fake.NewClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node"}, Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}})
	clientset.PrependReactor("list", "events", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "events"}, "", errors.New("denied"))
	})
	client := NewWithClient(clientset)

	health, err := client.getClusterHealth(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if health.Complete || health.WarningEvents.Coverage.Outcome != string(investigation.EvidenceForbidden) || health.Nodes.Ready != 1 {
		t.Fatalf("warning failure discarded other health: %#v", health)
	}
}

func TestClusterHealthOutputLimitPreservesSummaries(t *testing.T) {
	objects := make([]runtime.Object, 0, 60)
	for i := 0; i < 60; i++ {
		objects = append(objects, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("pending-with-long-resource-name-%02d", i), Namespace: "applications"}, Status: corev1.PodStatus{Phase: corev1.PodPending, Reason: "Unschedulable"}})
	}
	client := NewWithClient(fake.NewClientset(objects...))
	result := client.Execute(context.Background(), investigation.ToolCall{ID: "bounded-health", Function: investigation.ToolCallFunction{Name: "get_cluster_health", Arguments: `{"warning_limit":0,"max_bytes":4096}`}})
	if result.Error != "" {
		t.Fatal(result.Error)
	}
	if len(result.Content) > 4096 || strings.Contains(result.Content, `"preview"`) {
		t.Fatalf("cluster health used lossy generic truncation: %s", result.Content)
	}
	var output struct {
		OK     bool                `json:"ok"`
		Result clusterHealthResult `json:"result"`
	}
	if err := json.Unmarshal([]byte(result.Content), &output); err != nil {
		t.Fatal(err)
	}
	if !output.OK || output.Result.Pods.Total != 60 || output.Result.Pods.Pending != 60 || output.Result.Pods.UnhealthyCount != 60 || !output.Result.Pods.DetailsTruncated {
		t.Fatalf("essential health summary lost: %#v", output.Result.Pods)
	}
}

func TestAgentListWorkloadsDiscoversAcrossNamespaces(t *testing.T) {
	client := NewWithClient(fake.NewClientset(
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "vault-0", Namespace: "security"}, Status: corev1.PodStatus{Phase: corev1.PodRunning}},
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "api", Namespace: "apps"}},
	))
	result := client.Execute(context.Background(), investigation.ToolCall{ID: "call-1", Function: investigation.ToolCallFunction{Name: "list_workloads", Arguments: `{"namespace":"","kind":"all","label_selector":"","name_contains":"vault","include_items":true,"limit":20,"max_bytes":4096}`}})
	if result.Error != "" {
		t.Fatal(result.Error)
	}
	for _, want := range []string{"vault-0", "security", `"kind":"Pod"`} {
		if !strings.Contains(result.Content, want) {
			t.Errorf("result missing %q: %s", want, result.Content)
		}
	}
	for _, unwanted := range []string{"api", `"kind":"Deployment"`} {
		if strings.Contains(result.Content, unwanted) {
			t.Errorf("result unexpectedly contains %q: %s", unwanted, result.Content)
		}
	}
}

func TestAgentListWorkloadsPreservesCountWithinOutputLimit(t *testing.T) {
	objects := make([]runtime.Object, 0, 50)
	for i := 0; i < 50; i++ {
		objects = append(objects, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("pod-%02d", i), Namespace: "apps"},
			Status:     corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
		})
	}
	client := NewWithClient(fake.NewClientset(objects...))
	result := client.Execute(context.Background(), investigation.ToolCall{ID: "call-count", Function: investigation.ToolCallFunction{Name: "list_workloads", Arguments: `{"namespace":"","kind":"pod","label_selector":"","name_contains":"","include_items":true,"limit":50,"max_bytes":4096}`}})
	if result.Error != "" {
		t.Fatal(result.Error)
	}
	if len(result.Content) > 4096 || strings.Contains(result.Content, "tool output exceeded") {
		t.Fatalf("invalid bounded output (%d bytes): %s", len(result.Content), result.Content)
	}
	var output struct {
		OK     bool               `json:"ok"`
		Result workloadListResult `json:"result"`
	}
	if err := json.Unmarshal([]byte(result.Content), &output); err != nil {
		t.Fatal(err)
	}
	if !output.OK || output.Result.MatchedCount != 50 || !output.Result.CountComplete {
		t.Fatalf("count metadata lost: %#v", output.Result)
	}
	if output.Result.ReturnedCount != len(output.Result.Items) || !output.Result.Truncated || !output.Result.ItemsIncluded {
		t.Fatalf("truncation metadata invalid: %#v", output.Result)
	}

	countOnly := client.Execute(context.Background(), investigation.ToolCall{ID: "call-count-only", Function: investigation.ToolCallFunction{Name: "list_workloads", Arguments: `{"namespace":"","kind":"pod","label_selector":"","name_contains":"","include_items":false,"limit":50,"max_bytes":4096}`}})
	if countOnly.Error != "" {
		t.Fatal(countOnly.Error)
	}
	if err := json.Unmarshal([]byte(countOnly.Content), &output); err != nil {
		t.Fatal(err)
	}
	if output.Result.MatchedCount != 50 || output.Result.ReturnedCount != 0 || output.Result.ItemsIncluded || len(output.Result.Items) != 0 {
		t.Fatalf("count-only output invalid: %#v", output.Result)
	}
	if len(countOnly.Content) >= len(result.Content) {
		t.Fatalf("count-only output was not smaller: count=%d list=%d", len(countOnly.Content), len(result.Content))
	}
}

func TestAgentListWorkloadsMatchesProductLabelsAcrossNamespaces(t *testing.T) {
	client := NewWithClient(fake.NewClientset(
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "operator-7f9", Namespace: "ops", Labels: map[string]string{"app.kubernetes.io/name": "nerv"}}, Status: corev1.PodStatus{Phase: corev1.PodRunning}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: "apps", Labels: map[string]string{"app": "other"}}, Status: corev1.PodStatus{Phase: corev1.PodRunning}},
	))
	result := client.Execute(context.Background(), investigation.ToolCall{ID: "label-search", Function: investigation.ToolCallFunction{Name: "list_workloads", Arguments: `{"namespace":"","kind":"pod","label_selector":"","name_contains":"nerv","pod_status":"all","min_restarts":0,"restart_window_seconds":0,"include_items":false,"limit":20,"max_bytes":4096}`}})
	if result.Error != "" {
		t.Fatal(result.Error)
	}
	var output struct {
		OK     bool               `json:"ok"`
		Result workloadListResult `json:"result"`
	}
	if err := json.Unmarshal([]byte(result.Content), &output); err != nil {
		t.Fatal(err)
	}
	if output.Result.MatchedCount != 1 || !output.Result.CountComplete || output.Result.ObservedAt.IsZero() {
		t.Fatalf("unexpected product discovery result: %#v", output.Result)
	}
}

func TestAgentListWorkloadsDistinguishesRunningFromReadyPods(t *testing.T) {
	client := NewWithClient(fake.NewClientset(
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "ready", Namespace: "apps"}, Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "not-ready", Namespace: "apps"}, Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}}}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pending", Namespace: "apps"}, Status: corev1.PodStatus{Phase: corev1.PodPending}},
	))
	for _, test := range []struct {
		state string
		count int
	}{
		{state: "running", count: 2},
		{state: "ready", count: 1},
	} {
		result := client.Execute(context.Background(), investigation.ToolCall{ID: test.state, Function: investigation.ToolCallFunction{Name: "list_workloads", Arguments: fmt.Sprintf(`{"namespace":"apps","kind":"pod","label_selector":"","name_contains":"","pod_status":%q,"min_restarts":0,"restart_window_seconds":0,"include_items":false,"limit":20,"max_bytes":4096}`, test.state)}})
		if result.Error != "" {
			t.Fatal(result.Error)
		}
		var output struct {
			OK     bool               `json:"ok"`
			Result workloadListResult `json:"result"`
		}
		if err := json.Unmarshal([]byte(result.Content), &output); err != nil {
			t.Fatal(err)
		}
		if !output.OK || !output.Result.CountComplete || output.Result.MatchedCount != test.count {
			t.Fatalf("state=%s result=%#v", test.state, output.Result)
		}
	}
}

func TestAgentListWorkloadsFiltersPendingOrRestartingPods(t *testing.T) {
	client := NewWithClient(fake.NewClientset(
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pending", Namespace: "apps"}, Status: corev1.PodStatus{Phase: corev1.PodPending}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "restarting", Namespace: "apps"}, Status: corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{{Name: "app", RestartCount: 4, State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}, LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: "Error", FinishedAt: metav1.NewTime(time.Now().Add(-time.Minute))}}}}}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "healthy", Namespace: "apps"}, Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "stale-restarts", Namespace: "apps"}, Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}, ContainerStatuses: []corev1.ContainerStatus{{Name: "app", RestartCount: 100, LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: "Error", FinishedAt: metav1.NewTime(time.Now().Add(-24 * time.Hour))}}}}}},
	))
	result := client.Execute(context.Background(), investigation.ToolCall{ID: "problem-pods", Function: investigation.ToolCallFunction{Name: "list_workloads", Arguments: `{"namespace":"","kind":"pod","label_selector":"","name_contains":"","pod_status":"pending_or_restarting","min_restarts":3,"restart_window_seconds":600,"include_items":true,"limit":20,"max_bytes":4096}`}})
	if result.Error != "" {
		t.Fatal(result.Error)
	}
	for _, want := range []string{`"matched_count":2`, `"name":"pending"`, `"name":"restarting"`, `"restarts":4`, `"currently_restarting":true`, `"reason":"CrashLoopBackOff"`} {
		if !strings.Contains(result.Content, want) {
			t.Errorf("result missing %s: %s", want, result.Content)
		}
	}
	for _, unwanted := range []string{`"name":"healthy"`, `"name":"stale-restarts"`} {
		if strings.Contains(result.Content, unwanted) {
			t.Fatalf("problem Pod filter included %s: %s", unwanted, result.Content)
		}
	}
}

func TestAgentWarningEventsSupportClusterWideDiscovery(t *testing.T) {
	client := NewWithClient(fake.NewClientset(
		&corev1.Event{ObjectMeta: metav1.ObjectMeta{Name: "one", Namespace: "apps"}, Type: corev1.EventTypeWarning, Reason: "FailedScheduling", InvolvedObject: corev1.ObjectReference{Kind: "Pod", Name: "pending"}},
		&corev1.Event{ObjectMeta: metav1.ObjectMeta{Name: "two", Namespace: "monitoring"}, Type: corev1.EventTypeWarning, Reason: "BackOff", InvolvedObject: corev1.ObjectReference{Kind: "Pod", Name: "collector"}},
	))
	result := client.Execute(context.Background(), investigation.ToolCall{ID: "warnings", Function: investigation.ToolCallFunction{Name: "list_warning_events", Arguments: `{"namespace":"","limit":20,"max_bytes":4096}`}})
	if result.Error != "" {
		t.Fatal(result.Error)
	}
	for _, want := range []string{`"namespace":"apps"`, `"namespace":"monitoring"`} {
		if !strings.Contains(result.Content, want) {
			t.Errorf("cluster-wide warnings missing %s: %s", want, result.Content)
		}
	}
}

func TestAgentResourceUtilizationAggregatesMetricsByWorkloadForAllNamespaceSentinel(t *testing.T) {
	controller := true
	requests := corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m"), corev1.ResourceMemory: resource.MustParse("256Mi")}
	limits := corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("512Mi")}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "api-abc", Namespace: "apps", Labels: map[string]string{"app.kubernetes.io/name": "checkout"}, OwnerReferences: []metav1.OwnerReference{{Kind: "ReplicaSet", Name: "api-rs", Controller: &controller}}},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Resources: corev1.ResourceRequirements{Requests: requests, Limits: limits}}}},
	}
	replicaSet := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: "api-rs", Namespace: "apps", OwnerReferences: []metav1.OwnerReference{{Kind: "Deployment", Name: "checkout", Controller: &controller}}}}
	metric := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "metrics.k8s.io/v1beta1", "kind": "PodMetrics",
		"metadata":  map[string]any{"name": "api-abc", "namespace": "apps"},
		"timestamp": time.Now().UTC().Format(time.RFC3339), "window": "30s",
		"containers": []any{map[string]any{"name": "app", "usage": map[string]any{"cpu": "100m", "memory": "128Mi"}}},
	}}
	dynamicClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{podMetricsGVR: "PodMetricsList"})
	if err := dynamicClient.Tracker().Create(podMetricsGVR, metric, "apps"); err != nil {
		t.Fatal(err)
	}
	client := NewWithClients(fake.NewClientset(pod, replicaSet), dynamicClient)
	result := client.Execute(context.Background(), investigation.ToolCall{ID: "utilization", Function: investigation.ToolCallFunction{Name: "get_resource_utilization", Arguments: `{"namespace":"all","label_selector":"","name_contains":"checkout","limit":20,"max_bytes":8192}`}})
	if result.Error != "" {
		t.Fatal(result.Error)
	}
	for _, want := range []string{`"metrics_available":true`, `"kind":"Deployment"`, `"namespace":"apps"`, `"name":"checkout"`, `"usage":100`, `"request":500`, `"request_utilization_pct":20`, `"usage":134217728`, `"request_utilization_pct":50`} {
		if !strings.Contains(result.Content, want) {
			t.Errorf("utilization result missing %s: %s", want, result.Content)
		}
	}
}

func TestAgentResourceUtilizationReportsUnavailableMetricsAPI(t *testing.T) {
	client := NewWithClient(fake.NewClientset())
	result := client.Execute(context.Background(), investigation.ToolCall{ID: "utilization", Function: investigation.ToolCallFunction{Name: "get_resource_utilization", Arguments: `{"namespace":"","label_selector":"","name_contains":"","limit":20,"max_bytes":4096}`}})
	if result.Outcome != investigation.EvidenceUnavailable || !strings.Contains(result.Content, `"error_class":"unavailable"`) {
		t.Fatalf("unexpected result: %#v", result)
	}
}

func TestAgentResourceUtilizationReportsMissingRequests(t *testing.T) {
	metric := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "metrics.k8s.io/v1beta1", "kind": "PodMetrics",
		"metadata":   map[string]any{"name": "worker", "namespace": "apps"},
		"containers": []any{map[string]any{"name": "app", "usage": map[string]any{"cpu": "20m", "memory": "64Mi"}}},
	}}
	dynamicClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{podMetricsGVR: "PodMetricsList"})
	if err := dynamicClient.Tracker().Create(podMetricsGVR, metric, "apps"); err != nil {
		t.Fatal(err)
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "worker", Namespace: "apps"}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app"}}}}
	client := NewWithClients(fake.NewClientset(pod), dynamicClient)
	result := client.Execute(context.Background(), investigation.ToolCall{ID: "utilization", Function: investigation.ToolCallFunction{Name: "get_resource_utilization", Arguments: `{"namespace":"apps","label_selector":"","name_contains":"","limit":20,"max_bytes":8192}`}})
	if result.Error != "" {
		t.Fatal(result.Error)
	}
	for _, want := range []string{`"usage":20`, `"usage":67108864`, `"missing_request_count":1`, `"missing_limit_count":1`} {
		if !strings.Contains(result.Content, want) {
			t.Errorf("missing resource metadata absent %s: %s", want, result.Content)
		}
	}
	if strings.Contains(result.Content, `request_utilization_pct`) {
		t.Fatalf("utilization percentage invented without requests: %s", result.Content)
	}
}

func TestAgentResourceUtilizationPreservesStructuredResultWithinTokenSafeBound(t *testing.T) {
	const workloadCount = 40
	pods := make([]runtime.Object, 0, workloadCount)
	metrics := make([]runtime.Object, 0, workloadCount)
	for i := 0; i < workloadCount; i++ {
		name := fmt.Sprintf("worker-%02d", i)
		pods = append(pods, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "apps"},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app"}}},
		})
		metrics = append(metrics, &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "metrics.k8s.io/v1beta1", "kind": "PodMetrics",
			"metadata":   map[string]any{"name": name, "namespace": "apps"},
			"containers": []any{map[string]any{"name": "app", "usage": map[string]any{"cpu": "20m", "memory": "64Mi"}}},
		}})
	}
	dynamicClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{podMetricsGVR: "PodMetricsList"})
	for _, object := range metrics {
		if err := dynamicClient.Tracker().Create(podMetricsGVR, object, "apps"); err != nil {
			t.Fatal(err)
		}
	}
	client := NewWithClients(fake.NewClientset(pods...), dynamicClient)
	result := client.Execute(context.Background(), investigation.ToolCall{ID: "bounded-utilization", Function: investigation.ToolCallFunction{Name: "get_resource_utilization", Arguments: `{"namespace":"apps","label_selector":"","name_contains":"","limit":200,"max_bytes":32768}`}})
	if result.Error != "" {
		t.Fatal(result.Error)
	}
	if len(result.Content) > maxResourceUtilizationBytes {
		t.Fatalf("resource utilization content = %d bytes, want at most %d", len(result.Content), maxResourceUtilizationBytes)
	}
	if strings.Contains(result.Content, `"preview"`) {
		t.Fatalf("resource utilization degraded to opaque preview: %s", result.Content)
	}
	var output struct {
		OK     bool                      `json:"ok"`
		Result resourceUtilizationResult `json:"result"`
	}
	if err := json.Unmarshal([]byte(result.Content), &output); err != nil {
		t.Fatal(err)
	}
	if !output.OK || output.Result.MatchedWorkloadCount != workloadCount || output.Result.ReturnedCount == 0 || !output.Result.Truncated {
		t.Fatalf("bounded utilization lost structured metadata or all workloads: %#v", output.Result)
	}
}

func TestAgentResourceUtilizationDistinguishesEmptyMetrics(t *testing.T) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "worker", Namespace: "apps"}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app"}}}}
	dynamicClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{podMetricsGVR: "PodMetricsList"})
	client := NewWithClients(fake.NewClientset(pod), dynamicClient)
	result := client.Execute(context.Background(), investigation.ToolCall{ID: "empty-utilization", Function: investigation.ToolCallFunction{Name: "get_resource_utilization", Arguments: `{"namespace":"apps","label_selector":"","name_contains":"","limit":20,"max_bytes":4096}`}})
	if result.Error != "" {
		t.Fatal(result.Error)
	}
	for _, want := range []string{`"state":"empty"`, `"empty_reason":"no_pod_metrics"`, `"metrics_pod_count":0`, `"selected_pod_count":1`, `"pods_without_metrics_count":1`} {
		if !strings.Contains(result.Content, want) {
			t.Errorf("empty metrics result missing %s: %s", want, result.Content)
		}
	}
}

func TestAgentResourceUtilizationSurfacesMetricsAPIErrors(t *testing.T) {
	dynamicClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{podMetricsGVR: "PodMetricsList"})
	dynamicClient.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("metrics backend unavailable")
	})
	client := NewWithClients(fake.NewClientset(), dynamicClient)
	result := client.Execute(context.Background(), investigation.ToolCall{ID: "failed-utilization", Function: investigation.ToolCallFunction{Name: "get_resource_utilization", Arguments: `{"namespace":"","label_selector":"","name_contains":"","limit":20,"max_bytes":4096}`}})
	if result.Outcome != investigation.EvidenceUnavailable || strings.Contains(result.Content, "metrics backend unavailable") || !strings.Contains(result.Content, `"ok":false`) {
		t.Fatalf("Metrics API error was not surfaced: %#v", result)
	}
}

func TestAgentResourceUtilizationReportsCorrelationGaps(t *testing.T) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "worker", Namespace: "apps"}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app"}}}}
	metric := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "metrics.k8s.io/v1beta1", "kind": "PodMetrics",
		"metadata": map[string]any{"name": "worker", "namespace": "apps"},
		"containers": []any{
			map[string]any{"name": "app", "usage": map[string]any{"cpu": "20m", "memory": "64Mi"}},
			map[string]any{"name": "stale-sidecar", "usage": map[string]any{"cpu": "10m", "memory": "32Mi"}},
		},
	}}
	dynamicClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{podMetricsGVR: "PodMetricsList"})
	if err := dynamicClient.Tracker().Create(podMetricsGVR, metric, "apps"); err != nil {
		t.Fatal(err)
	}
	client := NewWithClients(fake.NewClientset(pod), dynamicClient)
	result := client.Execute(context.Background(), investigation.ToolCall{ID: "correlation-utilization", Function: investigation.ToolCallFunction{Name: "get_resource_utilization", Arguments: `{"namespace":"apps","label_selector":"","name_contains":"","limit":20,"max_bytes":4096}`}})
	if result.Error != "" {
		t.Fatal(result.Error)
	}
	for _, want := range []string{`"correlated_pod_count":1`, `"unmatched_metric_container_count":1`, `"containers_measured":1`, `"usage":20`} {
		if !strings.Contains(result.Content, want) {
			t.Errorf("correlation result missing %s: %s", want, result.Content)
		}
	}
}

func TestAgentFluxDiagnosticsFindNotReadyResources(t *testing.T) {
	gvr := schema.GroupVersionResource{Group: "kustomize.toolkit.fluxcd.io", Version: "v1", Resource: "kustomizations"}
	ready := fluxObject("healthy", "True", "ReconciliationSucceeded", "main@sha1:abc")
	failed := fluxObject("broken", "False", "BuildFailed", "main@sha1:def")
	dynamicClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{gvr: "KustomizationList"}, ready, failed)
	client := NewWithClients(fake.NewClientset(), dynamicClient)
	result := client.Execute(context.Background(), investigation.ToolCall{ID: "flux-1", Function: investigation.ToolCallFunction{Name: "list_flux_resources", Arguments: `{"kind":"kustomization","namespace":"flux-system","status":"not_ready","limit":20,"max_bytes":4096}`}})
	if result.Error != "" {
		t.Fatal(result.Error)
	}
	if !strings.Contains(result.Content, `"name":"broken"`) || !strings.Contains(result.Content, `"reason":"BuildFailed"`) || strings.Contains(result.Content, `"name":"healthy"`) {
		t.Fatalf("unexpected Flux result: %s", result.Content)
	}
	var output struct {
		OK     bool           `json:"ok"`
		Result fluxListResult `json:"result"`
	}
	if err := json.Unmarshal([]byte(result.Content), &output); err != nil {
		t.Fatal(err)
	}
	if !output.Result.CountComplete || output.Result.ObservedAt.IsZero() || output.Result.Scope != "namespace flux-system" || output.Result.MatchedCount != 1 {
		t.Fatalf("Flux count metadata incomplete: %#v", output.Result)
	}
}

func TestAgentWarningEventsDiscoverNamespaceFailures(t *testing.T) {
	now := time.Now().UTC()
	client := NewWithClient(fake.NewClientset(
		&corev1.Event{ObjectMeta: metav1.ObjectMeta{Name: "old", Namespace: "apps"}, Type: corev1.EventTypeWarning, Reason: "FailedMount", Message: "missing secret", InvolvedObject: corev1.ObjectReference{Kind: "Pod", Name: "api-1"}, LastTimestamp: metav1.NewTime(now.Add(-time.Minute))},
		&corev1.Event{ObjectMeta: metav1.ObjectMeta{Name: "new", Namespace: "apps"}, Type: corev1.EventTypeWarning, Reason: "Unhealthy", Message: "readiness failed", InvolvedObject: corev1.ObjectReference{Kind: "Pod", Name: "api-2"}, LastTimestamp: metav1.NewTime(now)},
		&corev1.Event{ObjectMeta: metav1.ObjectMeta{Name: "normal", Namespace: "apps"}, Type: corev1.EventTypeNormal, Reason: "Pulled", Message: "image pulled"},
	))
	result := client.Execute(context.Background(), investigation.ToolCall{ID: "events-1", Function: investigation.ToolCallFunction{Name: "list_warning_events", Arguments: `{"namespace":"apps","limit":1,"max_bytes":4096}`}})
	if result.Error != "" {
		t.Fatal(result.Error)
	}
	if !strings.Contains(result.Content, "Unhealthy") || strings.Contains(result.Content, "FailedMount") || strings.Contains(result.Content, "Pulled") {
		t.Fatalf("unexpected warning events: %s", result.Content)
	}
	var output struct {
		Result warningEventListResult `json:"result"`
	}
	if err := json.Unmarshal([]byte(result.Content), &output); err != nil {
		t.Fatal(err)
	}
	if output.Result.MatchedCount != 2 || output.Result.ReturnedCount != 1 || !output.Result.CountComplete || !output.Result.Truncated {
		t.Fatalf("unexpected warning event coverage: %+v", output.Result)
	}
}

func TestAgentServiceDependenciesTraceEndpointsAndPods(t *testing.T) {
	ready := true
	client := NewWithClient(fake.NewClientset(
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "api", Namespace: "apps"}, Spec: corev1.ServiceSpec{Selector: map[string]string{"app": "api"}, Ports: []corev1.ServicePort{{Name: "http", Port: 80}}}},
		&discoveryv1.EndpointSlice{ObjectMeta: metav1.ObjectMeta{Name: "api-abc", Namespace: "apps", Labels: map[string]string{"kubernetes.io/service-name": "api"}}, AddressType: discoveryv1.AddressTypeIPv4, Endpoints: []discoveryv1.Endpoint{{Addresses: []string{"10.42.0.10"}, Conditions: discoveryv1.EndpointConditions{Ready: &ready}, TargetRef: &corev1.ObjectReference{Kind: "Pod", Name: "api-1"}}}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "api-1", Namespace: "apps", Labels: map[string]string{"app": "api"}}, Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}},
	))
	result := client.Execute(context.Background(), investigation.ToolCall{ID: "service-1", Function: investigation.ToolCallFunction{Name: "get_service_dependencies", Arguments: `{"namespace":"apps","name":"api","max_bytes":8192}`}})
	if result.Error != "" {
		t.Fatal(result.Error)
	}
	for _, want := range []string{`"ready_endpoint_count":1`, `"api-abc"`, `"api-1"`} {
		if !strings.Contains(result.Content, want) {
			t.Fatalf("service dependencies missing %s: %s", want, result.Content)
		}
	}
}

func fluxObject(name, ready, reason, revision string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kustomize.toolkit.fluxcd.io/v1", "kind": "Kustomization",
		"metadata": map[string]any{"name": name, "namespace": "flux-system", "generation": int64(2)},
		"status":   map[string]any{"observedGeneration": int64(2), "lastAppliedRevision": revision, "conditions": []any{map[string]any{"type": "Ready", "status": ready, "reason": reason, "message": reason}}},
	}}
}

func TestBoundJSONBytesPreservesIdentityWithoutPreview(t *testing.T) {
	content := boundJSONBytes([]byte(`{"ok":true,"result":{"name":"api","namespace":"apps","message":"`+strings.Repeat("x", 1000)+`"}}`), 256)
	if len(content) > 256 || !json.Valid([]byte(content)) || strings.Contains(content, `"preview"`) ||
		!strings.Contains(content, `"truncated":true`) || !strings.Contains(content, `"name":"api"`) {
		t.Fatalf("invalid bounded content (%d bytes): %s", len(content), content)
	}
}

func TestAgentToolsRejectUnsafeAndMalformedCalls(t *testing.T) {
	client := NewWithClient(fake.NewClientset())
	client.ConfigureAgentTools(1024, 100)
	tests := []investigation.ToolCall{
		{Function: investigation.ToolCallFunction{Name: "exec", Arguments: `{}`}},
		{Function: investigation.ToolCallFunction{Name: "describe_resource", Arguments: `{"kind":"Secret","namespace":"default","name":"token","max_bytes":512}`}},
		{Function: investigation.ToolCallFunction{Name: "describe_resource", Arguments: `{"kind":"Pod","namespace":"../bad","name":"pod","max_bytes":512}`}},
		{Function: investigation.ToolCallFunction{Name: "get_pod_logs", Arguments: `{"namespace":"default","name":"pod","container":"","tail_lines":101,"max_bytes":512}`}},
		{Function: investigation.ToolCallFunction{Name: "get_owner_chain", Arguments: `{"namespace":"default","name":"pod","max_bytes":2048}`}},
		{Function: investigation.ToolCallFunction{Name: "get_owner_chain", Arguments: `not-json`}},
		{Function: investigation.ToolCallFunction{Name: "get_node", Arguments: `{"name":"node","max_bytes":512,"extra":true}`}},
		{Function: investigation.ToolCallFunction{Name: "list_flux_resources", Arguments: `{"kind":"Kustomization","namespace":"flux-system","status":"all","limit":20,"max_bytes":512}`}},
	}
	for _, call := range tests {
		result := client.Execute(context.Background(), call)
		if result.Error == "" || !strings.Contains(result.Content, "error") {
			t.Errorf("call %#v was not safely rejected: %#v", call.Function, result)
		}
		if len(result.Content) > 1024 {
			t.Errorf("error output exceeded bound: %d", len(result.Content))
		}
	}
}

func TestWarningEventOutputPreservesMetadataWhenDetailsExceedByteLimit(t *testing.T) {
	value := warningEventListResult{
		MatchedCount: 2, ReturnedCount: 2, CountComplete: true,
		Items: []warningEventSummary{
			{Namespace: "apps", InvolvedKind: "Pod", InvolvedName: "api", Reason: "Unhealthy", Message: strings.Repeat("x", 4096)},
			{Namespace: "apps", InvolvedKind: "Pod", InvolvedName: "worker", Reason: "BackOff"},
		},
	}
	content, err := encodeWarningEventOutput(value, 256)
	if err != nil {
		t.Fatal(err)
	}
	var output struct {
		OK     bool                   `json:"ok"`
		Result warningEventListResult `json:"result"`
	}
	if err := json.Unmarshal([]byte(content), &output); err != nil {
		t.Fatal(err)
	}
	if len(content) > 256 || !output.OK || !output.Result.CountComplete || !output.Result.Truncated || output.Result.MatchedCount != 2 || output.Result.ReturnedCount != 0 || output.Result.Items == nil {
		t.Fatalf("metadata lost under byte limit: %s", content)
	}
}

func TestWarningEventListMarksUnscannedPagesIncomplete(t *testing.T) {
	clientset := fake.NewClientset()
	clientset.PrependReactor("list", "events", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, &corev1.EventList{
			ListMeta: metav1.ListMeta{Continue: "next"},
			Items:    []corev1.Event{{ObjectMeta: metav1.ObjectMeta{Name: "warning", Namespace: "apps"}, Type: corev1.EventTypeWarning, Reason: "Unhealthy"}},
		}, nil
	})
	result, err := NewWithClient(clientset).listWarningEvents(context.Background(), "", 20)
	if err != nil {
		t.Fatal(err)
	}
	if result.CountComplete || result.MatchedCount != 1 || result.ReturnedCount != 1 || result.Truncated {
		t.Fatalf("incomplete API scan was misclassified: %+v", result)
	}
}

func TestLogValidationHintIsActionableAndSanitized(t *testing.T) {
	client := NewWithClient(fake.NewClientset())
	for _, tc := range []struct{ args, want string }{
		{`{"namespace":"","name":"api","container":""}`, "nonempty namespace"},
		{`{"namespace":"apps","name":"private token=secret","container":""}`, "exact valid Pod name"},
		{`{"namespace":"apps","name":"api","container":"","unknown":"private"}`, "advertised tool schema"},
	} {
		got := client.Execute(context.Background(), investigation.ToolCall{ID: "logs", Function: investigation.ToolCallFunction{Name: "get_pod_logs", Arguments: tc.args}})
		if got.Outcome != investigation.EvidenceInvalidArguments || !strings.Contains(got.Content, tc.want) || strings.Contains(got.Content, "secret") || strings.Contains(got.Content, "private") {
			t.Fatalf("missing or unsafe validation hint: %+v", got)
		}
	}
}
