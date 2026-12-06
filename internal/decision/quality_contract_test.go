package decision

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/mvaldes14/nerv/internal/investigation"
)

func TestQualityContractCompatibility(t *testing.T) {
	for _, version := range []string{"v1", "v2", "v3"} {
		t.Run(version, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var payload map[string]json.RawMessage
				if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
					t.Error(err)
				}
				_, hasCapabilities := payload["available_tools"]
				if hasCapabilities && string(payload["available_tools"]) == "null" {
					t.Error("null capabilities violate v2 schema")
				}
				if hasCapabilities != (version != "v1") {
					t.Errorf("capabilities=%v for %s", hasCapabilities, version)
				}
				for _, key := range []string{"uncertainty", "evidence_used", "tools_used", "evidence"} {
					if string(payload[key]) != "[]" {
						t.Errorf("%s=%s; need empty array, not null", key, payload[key])
					}
				}
				body := `{"results":{"verdict":{"choice":"accept"},"gap":{"choice":"none"}}}`
				if version == "v3" {
					body = `{"results":{"verdict":{"choice":"accept"},"gap":{"choice":"none"},"required_tool":{"choice":"none"}}}`
				}
				_, _ = w.Write([]byte(body))
			}))
			defer server.Close()
			client := NewQualityClient(server.URL, "", "investigation-quality", version, time.Second)
			got, err := client.Review(context.Background(), investigation.QualityCandidate{AvailableTools: []investigation.ToolCapability{{Name: "metrics", Description: "Current usage"}}})
			if err != nil || !got.Accepted {
				t.Fatalf("review=%+v err=%v", got, err)
			}
			if _, err := client.Review(context.Background(), investigation.QualityCandidate{}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
