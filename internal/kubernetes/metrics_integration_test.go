package kubernetes

import (
	"context"
	"encoding/json"
	"os"
	"testing"

	"github.com/mvaldes14/nerv/internal/investigation"
)

func liveClient(t *testing.T) *Client {
	t.Helper()
	if os.Getenv("NERV_TEST_KUBERNETES") != "1" {
		t.Skip("NERV_TEST_KUBERNETES is not set to 1")
	}
	client, err := New(os.Getenv("NERV_TEST_KUBECONFIG"))
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func TestLiveEvaluationQueries(t *testing.T) {
	client := liveClient(t)
	health := client.Execute(context.Background(), investigation.ToolCall{
		ID:       "live-health",
		Function: investigation.ToolCallFunction{Name: "get_cluster_health", Arguments: `{"warning_limit":10,"max_bytes":32768}`},
	})
	if health.Error != "" {
		t.Fatal(health.Error)
	}
	var healthOutput struct {
		OK     bool                `json:"ok"`
		Result clusterHealthResult `json:"result"`
	}
	if err := json.Unmarshal([]byte(health.Content), &healthOutput); err != nil {
		t.Fatal(err)
	}
	if !healthOutput.OK || healthOutput.Result.Nodes.Total == 0 || healthOutput.Result.Pods.Total == 0 {
		t.Fatalf("unexpected live cluster health: %#v", healthOutput.Result)
	}

	discovery := client.Execute(context.Background(), investigation.ToolCall{
		ID:       "live-discovery",
		Function: investigation.ToolCallFunction{Name: "list_workloads", Arguments: `{"namespace":"","kind":"pod","label_selector":"","name_contains":"nerv","pod_status":"all","min_restarts":0,"restart_window_seconds":0,"include_items":true,"limit":20,"max_bytes":32768}`},
	})
	if discovery.Error != "" {
		t.Fatal(discovery.Error)
	}
	var discoveryOutput struct {
		OK     bool               `json:"ok"`
		Result workloadListResult `json:"result"`
	}
	if err := json.Unmarshal([]byte(discovery.Content), &discoveryOutput); err != nil {
		t.Fatal(err)
	}
	if !discoveryOutput.OK || discoveryOutput.Result.MatchedCount == 0 || len(discoveryOutput.Result.Items) == 0 {
		t.Fatalf("NERV Pod discovery did not match live cluster state: %#v", discoveryOutput.Result)
	}
}

func TestLiveResourceUtilization(t *testing.T) {
	client := liveClient(t)
	result := client.Execute(context.Background(), investigation.ToolCall{
		ID: "live-metrics",
		Function: investigation.ToolCallFunction{
			Name:      "get_resource_utilization",
			Arguments: `{"namespace":"","label_selector":"","name_contains":"","limit":20,"max_bytes":32768}`,
		},
	})
	if result.Error != "" {
		t.Fatal(result.Error)
	}
	var output struct {
		OK     bool                      `json:"ok"`
		Result resourceUtilizationResult `json:"result"`
	}
	if err := json.Unmarshal([]byte(result.Content), &output); err != nil {
		t.Fatal(err)
	}
	if !output.OK || !output.Result.MetricsAvailable || output.Result.MatchedWorkloadCount == 0 {
		t.Fatalf("unexpected live Metrics API result: %#v", output.Result)
	}
}
