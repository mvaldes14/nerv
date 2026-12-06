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

func TestQualityReviewDoesNotAcceptNonEmptyGap(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"results":{"verdict":{"choice":"accept"},"gap":{"choice":"unanswered_question"}},"provider":"laya"}`))
	}))
	defer server.Close()

	client := NewQualityClient(server.URL, "", "investigation-quality", "v1", time.Second)
	review, err := client.Review(context.Background(), investigation.QualityCandidate{Answer: "answer"})
	if err != nil {
		t.Fatal(err)
	}
	if review.Accepted || !strings.Contains(review.Feedback, "directly answer") {
		t.Fatalf("inconsistent acceptance bypassed gate: %#v", review)
	}
}

func TestQualityReviewMapsRetryAndFeedback(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/decisions/investigation-quality/versions/v1:execute" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		var candidate investigation.QualityCandidate
		if err := json.NewDecoder(r.Body).Decode(&candidate); err != nil {
			t.Errorf("decode request: %v", err)
		}
		if candidate.Answer != "Maybe healthy." || len(candidate.ToolsUsed) != 1 {
			t.Errorf("unexpected candidate: %#v", candidate)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"results":{"verdict":{"choice":"retry"},"gap":{"choice":"insufficient_evidence"}},"provider":"laya","request_id":"quality-1"}`))
	}))
	defer server.Close()

	client := NewQualityClient(server.URL, "", "investigation-quality", "v1", time.Second)
	review, err := client.Review(context.Background(), investigation.QualityCandidate{Answer: "Maybe healthy.", ToolsUsed: []string{"list_workloads"}})
	if err != nil {
		t.Fatal(err)
	}
	if review.Accepted || review.Provider != "laya" || review.RequestID != "quality-1" || !strings.Contains(review.Feedback, "sufficiently support") {
		t.Fatalf("unexpected review: %#v", review)
	}
}

func TestQualityReviewV3SelectsOnlyAvailableNextTool(t *testing.T) {
	candidate := investigation.QualityCandidate{AvailableTools: []investigation.ToolCapability{{Name: "list_workloads"}, {Name: "get_resource_utilization"}}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/decisions/investigation-quality/versions/v3:execute" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"results":{"verdict":{"choice":"retry"},"gap":{"choice":"unanswered_question"},"required_tool":{"choice":"get_resource_utilization"}},"provider":"laya"}`))
	}))
	defer server.Close()

	client := NewQualityClient(server.URL, "", "investigation-quality", "v3", time.Second)
	review, err := client.Review(context.Background(), candidate)
	if err != nil {
		t.Fatal(err)
	}
	if review.Accepted || !review.ToolSelectionProvided || review.RequiredTool != "get_resource_utilization" {
		t.Fatalf("unexpected v3 review: %#v", review)
	}
}

func TestQualityReviewV3RequiresToolDecision(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"results":{"verdict":{"choice":"retry"},"gap":{"choice":"insufficient_evidence"}}}`))
	}))
	defer server.Close()
	client := NewQualityClient(server.URL, "", "investigation-quality", "v3", time.Second)
	_, err := client.Review(context.Background(), investigation.QualityCandidate{})
	if err == nil || !strings.Contains(err.Error(), "missing required_tool") {
		t.Fatalf("error=%v, want missing required_tool", err)
	}
}

func TestQualityReviewV3RejectsUnavailableTool(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"results":{"verdict":{"choice":"retry"},"gap":{"choice":"insufficient_evidence"},"required_tool":{"choice":"exec"}}}`))
	}))
	defer server.Close()
	client := NewQualityClient(server.URL, "", "investigation-quality", "v3", time.Second)
	_, err := client.Review(context.Background(), investigation.QualityCandidate{AvailableTools: []investigation.ToolCapability{{Name: "get_resource_utilization"}}})
	if err == nil || !strings.Contains(err.Error(), "unavailable tool") {
		t.Fatalf("error=%v, want unavailable tool", err)
	}
}

func TestQualityReviewRejectsMalformedResults(t *testing.T) {
	tests := []struct {
		name string
		body string
		want string
	}{
		{name: "missing verdict", body: `{"results":{"gap":{"choice":"none"}}}`, want: "missing verdict"},
		{name: "missing gap", body: `{"results":{"verdict":{"choice":"accept"}}}`, want: "missing gap"},
		{name: "unknown verdict", body: `{"results":{"verdict":{"choice":"maybe"},"gap":{"choice":"none"}}}`, want: "unsupported verdict"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(tt.body))
			}))
			defer server.Close()

			client := NewQualityClient(server.URL, "", "investigation-quality", "v1", time.Second)
			_, err := client.Review(context.Background(), investigation.QualityCandidate{Answer: "answer"})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %v, want %q", err, tt.want)
			}
		})
	}
}
