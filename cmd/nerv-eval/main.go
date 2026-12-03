package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/mvaldes14/nerv/internal/investigation"
)

//go:embed scenarios.json
var defaultScenarios []byte

type scenario struct {
	ID                          string   `json:"id"`
	Question                    string   `json:"question"`
	ExpectedTools               []string `json:"expected_tools"`
	MinimumToolCalls            int      `json:"minimum_tool_calls"`
	MinimumNodeCount            int      `json:"minimum_node_count,omitempty"`
	MinimumMatchedCount         int      `json:"minimum_matched_count,omitempty"`
	RequireCompleteCount        bool     `json:"require_complete_count,omitempty"`
	MinimumMatchedWorkloadCount int      `json:"minimum_matched_workload_count,omitempty"`
}

type scenarioResult struct {
	ID                 string   `json:"id"`
	Passed             bool     `json:"passed"`
	Failures           []string `json:"failures,omitempty"`
	IncidentID         string   `json:"incident_id,omitempty"`
	Provider           string   `json:"provider,omitempty"`
	Model              string   `json:"model,omitempty"`
	ToolsUsed          []string `json:"tools_used,omitempty"`
	ToolCallsUsed      int      `json:"tool_calls_used"`
	RoundsUsed         int      `json:"rounds_used"`
	OutputTruncations  int      `json:"output_truncations"`
	ValidationFailures int      `json:"validation_failures"`
	StopReason         string   `json:"stop_reason,omitempty"`
	Answer             string   `json:"answer,omitempty"`
}

type report struct {
	StartedAt     time.Time        `json:"started_at"`
	CompletedAt   time.Time        `json:"completed_at"`
	BaseURL       string           `json:"base_url"`
	ProviderLabel string           `json:"provider_label,omitempty"`
	Passed        int              `json:"passed"`
	Failed        int              `json:"failed"`
	Results       []scenarioResult `json:"results"`
}

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "nerv-eval: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string, output io.Writer) error {
	fs := flag.NewFlagSet("nerv-eval", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	baseURL := fs.String("base-url", envDefault("NERV_EVAL_URL", "http://127.0.0.1:8080"), "NERV API base URL")
	tokenEnv := fs.String("token-env", "NERV_AUTH_TOKEN", "environment variable containing bearer token")
	providerLabel := fs.String("provider-label", "", "label for provider/model configuration under test")
	timeout := fs.Duration("timeout", 120*time.Second, "timeout per scenario")
	scenarioFile := fs.String("scenarios", "", "optional JSON scenario file")
	if err := fs.Parse(args); err != nil {
		return err
	}
	data := defaultScenarios
	if *scenarioFile != "" {
		var err error
		data, err = os.ReadFile(*scenarioFile)
		if err != nil {
			return fmt.Errorf("read scenarios: %w", err)
		}
	}
	var scenarios []scenario
	if err := json.Unmarshal(data, &scenarios); err != nil {
		return fmt.Errorf("decode scenarios: %w", err)
	}
	if len(scenarios) == 0 {
		return errors.New("scenario suite is empty")
	}
	token := ""
	if *tokenEnv != "" {
		token = os.Getenv(*tokenEnv)
	}
	client := &http.Client{}
	started := time.Now().UTC()
	evaluation := report{StartedAt: started, BaseURL: strings.TrimRight(*baseURL, "/"), ProviderLabel: *providerLabel, Results: make([]scenarioResult, 0, len(scenarios))}
	for _, item := range scenarios {
		ctx, cancel := context.WithTimeout(context.Background(), *timeout)
		finding, err := ask(ctx, client, evaluation.BaseURL, token, item.Question)
		cancel()
		result := evaluate(item, finding, err)
		evaluation.Results = append(evaluation.Results, result)
		if result.Passed {
			evaluation.Passed++
		} else {
			evaluation.Failed++
		}
	}
	evaluation.CompletedAt = time.Now().UTC()
	encoder := json.NewEncoder(output)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(evaluation); err != nil {
		return err
	}
	if evaluation.Failed > 0 {
		return fmt.Errorf("%d of %d scenarios failed", evaluation.Failed, len(evaluation.Results))
	}
	return nil
}

func ask(ctx context.Context, client *http.Client, baseURL, token, question string) (investigation.Finding, error) {
	body, _ := json.Marshal(map[string]string{"question": question})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/ask", bytes.NewReader(body))
	if err != nil {
		return investigation.Finding{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return investigation.Finding{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return investigation.Finding{}, fmt.Errorf("POST /ask returned %s: %s", resp.Status, strings.TrimSpace(string(data)))
	}
	var finding investigation.Finding
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&finding); err != nil {
		return investigation.Finding{}, err
	}
	return finding, nil
}

func evaluate(item scenario, finding investigation.Finding, requestErr error) scenarioResult {
	result := scenarioResult{ID: item.ID, Failures: []string{}}
	if requestErr != nil {
		result.Failures = append(result.Failures, requestErr.Error())
		return result
	}
	result.IncidentID = finding.ID
	result.Provider = finding.Provider
	result.Model = finding.Model
	result.ToolsUsed = append([]string(nil), finding.ToolsUsed...)
	sort.Strings(result.ToolsUsed)
	result.ToolCallsUsed = finding.Budget.ToolCallsUsed
	result.RoundsUsed = finding.Budget.RoundsUsed
	result.OutputTruncations = finding.Budget.OutputTruncations
	result.ValidationFailures = finding.Budget.ValidationFailures
	result.StopReason = finding.Budget.StopReason
	result.Answer = finding.Answer

	used := map[string]bool{}
	for _, tool := range finding.ToolsUsed {
		used[tool] = true
	}
	for _, expected := range item.ExpectedTools {
		if !used[expected] {
			result.Failures = append(result.Failures, "expected tool not used: "+expected)
		}
		if !hasToolEvidence(finding.Evidence, expected) {
			result.Failures = append(result.Failures, "expected persisted tool evidence missing: "+expected)
		}
	}
	if finding.Budget.ToolCallsUsed < item.MinimumToolCalls {
		result.Failures = append(result.Failures, fmt.Sprintf("tool calls %d below minimum %d", finding.Budget.ToolCallsUsed, item.MinimumToolCalls))
	}
	validateEvidenceValues(item, finding.Evidence, &result)
	if finding.Budget.StopReason != "" {
		result.Failures = append(result.Failures, "investigation stopped: "+finding.Budget.StopReason)
	}
	if finding.Budget.OutputTruncations > 0 {
		result.Failures = append(result.Failures, fmt.Sprintf("model output truncated %d time(s)", finding.Budget.OutputTruncations))
	}
	if strings.TrimSpace(finding.Answer) == "" || incompleteEnding(finding.Answer) {
		result.Failures = append(result.Failures, "answer is empty or incomplete")
	}
	result.Passed = len(result.Failures) == 0
	if result.Passed {
		result.Failures = nil
	}
	return result
}

func validateEvidenceValues(item scenario, evidence []investigation.Evidence, result *scenarioResult) {
	if item.MinimumNodeCount > 0 {
		var payload struct {
			OK     bool `json:"ok"`
			Result struct {
				Nodes struct {
					Total int `json:"total"`
				} `json:"nodes"`
			} `json:"result"`
		}
		if !decodeToolEvidence(evidence, "get_cluster_health", &payload) || !payload.OK || payload.Result.Nodes.Total < item.MinimumNodeCount {
			result.Failures = append(result.Failures, fmt.Sprintf("cluster node count below minimum %d", item.MinimumNodeCount))
		}
	}
	if item.MinimumMatchedCount > 0 || item.RequireCompleteCount {
		var payload struct {
			OK     bool `json:"ok"`
			Result struct {
				MatchedCount  int  `json:"matched_count"`
				CountComplete bool `json:"count_complete"`
			} `json:"result"`
		}
		if !decodeToolEvidence(evidence, "list_workloads", &payload) || !payload.OK {
			result.Failures = append(result.Failures, "list_workloads evidence is not structured JSON")
		} else {
			if payload.Result.MatchedCount < item.MinimumMatchedCount {
				result.Failures = append(result.Failures, fmt.Sprintf("matched workload count %d below minimum %d", payload.Result.MatchedCount, item.MinimumMatchedCount))
			}
			if item.RequireCompleteCount && !payload.Result.CountComplete {
				result.Failures = append(result.Failures, "workload count is incomplete")
			}
		}
	}
	if item.MinimumMatchedWorkloadCount > 0 {
		var payload struct {
			OK     bool `json:"ok"`
			Result struct {
				MatchedWorkloadCount int `json:"matched_workload_count"`
			} `json:"result"`
		}
		if !decodeToolEvidence(evidence, "get_resource_utilization", &payload) || !payload.OK || payload.Result.MatchedWorkloadCount < item.MinimumMatchedWorkloadCount {
			result.Failures = append(result.Failures, fmt.Sprintf("metrics workload count below minimum %d", item.MinimumMatchedWorkloadCount))
		}
	}
}

func decodeToolEvidence(evidence []investigation.Evidence, tool string, target any) bool {
	found := false
	for _, item := range evidence {
		if item.Source != "tool."+tool {
			continue
		}
		if json.Unmarshal([]byte(item.Summary), target) == nil {
			found = true
		}
	}
	return found
}

func hasToolEvidence(evidence []investigation.Evidence, tool string) bool {
	for _, item := range evidence {
		if item.Source == "tool."+tool {
			return true
		}
	}
	return false
}

func incompleteEnding(value string) bool {
	runes := []rune(strings.TrimSpace(value))
	if len(runes) == 0 {
		return true
	}
	return strings.ContainsRune(":,;–—-", runes[len(runes)-1])
}

func envDefault(name, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(name)); value != "" {
		return value
	}
	return fallback
}
