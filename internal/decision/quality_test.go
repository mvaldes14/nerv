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

func TestQualityReviewRejectsUnknownVerdict(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"results":{"verdict":{"choice":"maybe"},"gap":{"choice":"none"}}}`))
	}))
	defer server.Close()

	client := NewQualityClient(server.URL, "", "investigation-quality", "v1", time.Second)
	if _, err := client.Review(context.Background(), investigation.QualityCandidate{Answer: "answer"}); err == nil {
		t.Fatal("unknown verdict accepted")
	}
}
