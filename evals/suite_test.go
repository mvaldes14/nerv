package evals

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/mvaldes14/nerv/internal/investigation"
	kube "github.com/mvaldes14/nerv/internal/kubernetes"
)

type suite struct {
	FixtureVersion string     `json:"fixture_version"`
	ModelVersion   string     `json:"model_version"`
	Questions      []scenario `json:"questions"`
}
type scenario struct {
	ID          string         `json:"id"`
	Question    string         `json:"question"`
	Paraphrases []string       `json:"paraphrases"`
	Tool        string         `json:"tool"`
	Arguments   map[string]any `json:"arguments"`
	Assert      struct {
		MatchedCount  *int   `json:"matched_count"`
		CountComplete *bool  `json:"count_complete"`
		Identity      string `json:"identity"`
		MustError     bool   `json:"must_error"`
	} `json:"assert"`
}

// TestOfflineScenarioContract executes the same read-only tool contract used by
// interactive investigations against client-go fakes; it never loads kubeconfig.
func TestOfflineScenarioContract(t *testing.T) {
	data, err := os.ReadFile("fixtures/v1.json")
	if err != nil {
		t.Fatal(err)
	}
	var s suite
	if err := json.Unmarshal(data, &s); err != nil {
		t.Fatal(err)
	}
	if s.FixtureVersion != "kubernetes-v1" || len(s.Questions) == 0 {
		t.Fatalf("invalid fixture contract: %#v", s)
	}
	pods := []*corev1.Pod{
		{ObjectMeta: metav1.ObjectMeta{Name: "atlas-api-0", Namespace: "apps", Labels: map[string]string{"app": "atlas"}}, Status: corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{{Name: "api", RestartCount: 5, State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}}}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "atlas-api-1", Namespace: "apps", Labels: map[string]string{"app": "atlas"}}, Status: corev1.PodStatus{Phase: corev1.PodRunning}},
		{ObjectMeta: metav1.ObjectMeta{Name: "worker-pending", Namespace: "apps"}, Status: corev1.PodStatus{Phase: corev1.PodPending}},
		{ObjectMeta: metav1.ObjectMeta{Name: "cache", Namespace: "apps"}, Status: corev1.PodStatus{Phase: corev1.PodRunning}},
		{ObjectMeta: metav1.ObjectMeta{Name: "external", Namespace: "other"}, Status: corev1.PodStatus{Phase: corev1.PodRunning}},
	}
	objects := make([]runtime.Object, len(pods))
	for i := range pods {
		objects[i] = pods[i]
	}
	client := kube.NewWithClients(fake.NewClientset(objects...), dynamicfake.NewSimpleDynamicClient(runtime.NewScheme()))
	for _, tc := range s.Questions {
		t.Run(tc.ID, func(t *testing.T) {
			args, err := json.Marshal(tc.Arguments)
			if err != nil {
				t.Fatal(err)
			}
			result := client.Execute(context.Background(), investigation.ToolCall{ID: tc.ID, Function: investigation.ToolCallFunction{Name: tc.Tool, Arguments: string(args)}})
			if tc.Assert.MustError {
				if result.Error == "" {
					t.Fatalf("fabricated resource accepted: %s", result.Content)
				}
				return
			}
			if result.Error != "" {
				t.Fatal(result.Error)
			}
			var envelope struct {
				Result map[string]any `json:"result"`
			}
			if err := json.Unmarshal([]byte(result.Content), &envelope); err != nil {
				t.Fatalf("invalid tool JSON: %v", err)
			}
			output := envelope.Result
			if tc.Assert.MatchedCount != nil && output["matched_count"] != float64(*tc.Assert.MatchedCount) {
				t.Errorf("matched_count=%v want %d", output["matched_count"], *tc.Assert.MatchedCount)
			}
			if tc.Assert.CountComplete != nil && output["count_complete"] != *tc.Assert.CountComplete {
				t.Errorf("count_complete=%v want %v", output["count_complete"], *tc.Assert.CountComplete)
			}
			if tc.Assert.Identity != "" {
				parts := strings.SplitN(tc.Assert.Identity, "/", 2)
				if len(parts) != 2 || !strings.Contains(result.Content, `"namespace":"`+parts[0]+`"`) || !strings.Contains(result.Content, `"name":"`+parts[1]+`"`) {
					t.Errorf("identity %q absent from evidence: %s", tc.Assert.Identity, result.Content)
				}
			}
		})
	}
}
