package decision

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/mvaldes14/nerv/internal/investigation"
)

type QualityClient struct {
	baseURL string
	token   string
	name    string
	version string
	client  *http.Client
}

type qualityExecuteResponse struct {
	Results map[string]struct {
		Choice string `json:"choice"`
	} `json:"results"`
	Provider  string `json:"provider"`
	RequestID string `json:"request_id"`
}

func NewQualityClient(baseURL, token, name, version string, timeout time.Duration) *QualityClient {
	return &QualityClient{
		baseURL: strings.TrimRight(baseURL, "/"),
		token:   token,
		name:    name,
		version: version,
		client:  &http.Client{Timeout: timeout},
	}
}

func (c *QualityClient) Review(ctx context.Context, candidate investigation.QualityCandidate) (investigation.QualityReview, error) {
	if c.baseURL == "" || c.name == "" || c.version == "" {
		return investigation.QualityReview{}, fmt.Errorf("Decision Gateway URL, quality decision name, and version are required")
	}
	// v1 rejects extra properties; v2 requires capabilities even when empty.
	payload := struct {
		investigation.QualityCandidate
		AvailableTools *[]investigation.ToolCapability `json:"available_tools,omitempty"`
	}{QualityCandidate: candidate}
	if c.version != "v1" {
		capabilities := append([]investigation.ToolCapability{}, candidate.AvailableTools...)
		payload.AvailableTools = &capabilities
	}
	if candidate.Uncertainty == nil {
		candidate.Uncertainty = []string{}
	}
	if candidate.EvidenceUsed == nil {
		candidate.EvidenceUsed = []string{}
	}
	if candidate.ToolsUsed == nil {
		candidate.ToolsUsed = []string{}
	}
	if candidate.Evidence == nil {
		candidate.Evidence = []investigation.Evidence{}
	}
	payload.QualityCandidate = candidate
	body, err := json.Marshal(payload)
	if err != nil {
		return investigation.QualityReview{}, fmt.Errorf("encode quality review request: %w", err)
	}
	endpoint := fmt.Sprintf("%s/v1/decisions/%s/versions/%s:execute", c.baseURL, url.PathEscape(c.name), url.PathEscape(c.version))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return investigation.QualityReview{}, fmt.Errorf("create quality review request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return investigation.QualityReview{}, fmt.Errorf("call Decision Gateway quality review: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		message, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return investigation.QualityReview{}, fmt.Errorf("Decision Gateway quality review returned %s: %s", resp.Status, strings.TrimSpace(string(message)))
	}
	var result qualityExecuteResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return investigation.QualityReview{}, fmt.Errorf("decode Decision Gateway quality review response: %w", err)
	}
	verdictResult, ok := result.Results["verdict"]
	if !ok {
		return investigation.QualityReview{}, fmt.Errorf("Decision Gateway quality review response missing verdict")
	}
	gapResult, ok := result.Results["gap"]
	if !ok {
		return investigation.QualityReview{}, fmt.Errorf("Decision Gateway quality review response missing gap")
	}
	verdict := verdictResult.Choice
	gap := gapResult.Choice
	if verdict != "accept" && verdict != "retry" {
		return investigation.QualityReview{}, fmt.Errorf("Decision Gateway quality review returned unsupported verdict %q", verdict)
	}
	switch gap {
	case "none", "insufficient_evidence", "no_conclusion", "unsupported_claim", "weak_action", "unanswered_question":
	default:
		return investigation.QualityReview{}, fmt.Errorf("Decision Gateway quality review returned unsupported gap %q", gap)
	}
	// Gateway definition requires gap=none for accept. Enforce locally too;
	// malformed semantic output must not bypass the quality gate.
	accepted := verdict == "accept" && gap == "none"
	return investigation.QualityReview{
		Accepted:  accepted,
		Gap:       gap,
		Feedback:  qualityFeedback(gap),
		Provider:  result.Provider,
		RequestID: result.RequestID,
	}, nil
}

func qualityFeedback(gap string) string {
	switch gap {
	case "none", "":
		return ""
	case "insufficient_evidence":
		return "Evidence does not sufficiently support the conclusion. Ground the finding in available observations and state any evidence gap."
	case "no_conclusion":
		return "Candidate describes investigation steps but does not provide a concrete conclusion."
	case "unsupported_claim":
		return "Candidate contains claims not grounded in cited executed evidence."
	case "weak_action":
		return "Recommended action is not specific or actionable enough for the evidence."
	case "unanswered_question":
		return "Candidate does not directly answer the incident question."
	default:
		return "Decision Gateway identified quality gap " + gap + "."
	}
}
