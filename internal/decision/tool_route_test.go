package decision

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mvaldes14/nerv/internal/investigation"
)

func TestToolRouteSelectsInitialTool(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/decisions/investigation-tool-route/versions/v1:execute" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		var input investigation.ToolRouteRequest
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			t.Errorf("decode request: %v", err)
		}
		if input.Question != "Whats the pod that is using the most resources?" || len(input.AvailableTools) != 2 {
			t.Errorf("unexpected input: %#v", input)
		}
		_, _ = w.Write([]byte(`{"results":{"tool":{"choice":"get_resource_utilization"}},"provider":"laya","request_id":"route-1"}`))
	}))
	defer server.Close()

	client := NewToolRouteClient(server.URL, "", "investigation-tool-route", "v1", time.Second)
	route, err := client.Route(context.Background(), investigation.ToolRouteRequest{
		Question: "Whats the pod that is using the most resources?", AvailableTools: []string{"get_resource_utilization", "list_workloads"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if route.ToolName != "get_resource_utilization" || route.Provider != "laya" || route.RequestID != "route-1" {
		t.Fatalf("unexpected route: %#v", route)
	}
}

func TestToolRouteRejectsMissingTool(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"results":{}}`))
	}))
	defer server.Close()

	client := NewToolRouteClient(server.URL, "", "investigation-tool-route", "v1", time.Second)
	_, err := client.Route(context.Background(), investigation.ToolRouteRequest{Question: "question"})
	if err == nil || !strings.Contains(err.Error(), "missing tool") {
		t.Fatalf("error = %v", err)
	}
}
