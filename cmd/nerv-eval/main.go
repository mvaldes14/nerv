package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/mvaldes14/nerv/evals"
	"github.com/mvaldes14/nerv/internal/config"
	"github.com/mvaldes14/nerv/internal/investigation"
	"github.com/mvaldes14/nerv/internal/llm"
)

type result struct {
	ID              string   `json:"id"`
	Question        string   `json:"question"`
	Provider        string   `json:"provider,omitempty"`
	Model           string   `json:"model,omitempty"`
	Passed          bool     `json:"passed"`
	Outcome         string   `json:"outcome"`
	Answer          string   `json:"answer,omitempty"`
	Failures        []string `json:"failures,omitempty"`
	ToolCalls       []string `json:"tool_calls"`
	SuccessfulTools []string `json:"successful_tools"`
	EvidenceUsed    []string `json:"evidence_used"`
	LatencyMillis   int64    `json:"latency_ms"`
	InputTokens     int      `json:"input_tokens"`
	OutputTokens    int      `json:"output_tokens"`
}
type report struct {
	FixtureVersion      string    `json:"fixture_version"`
	FixtureModelVersion string    `json:"fixture_model_version"`
	Provider            string    `json:"provider"`
	Model               string    `json:"model"`
	StartedAt           time.Time `json:"started_at"`
	DurationMillis      int64     `json:"duration_ms"`
	Passed              int       `json:"passed"`
	Failed              int       `json:"failed"`
	Skipped             int       `json:"skipped"`
	InputTokens         int       `json:"input_tokens"`
	OutputTokens        int       `json:"output_tokens"`
	ToolCalls           int       `json:"tool_calls"`
	Results             []result  `json:"results"`
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
func run() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if strings.TrimSpace(cfg.AgentgatewayURL) == "" {
		return errors.New("live eval requires NERV_AGENTGATEWAY_URL; no request sent")
	}
	if strings.TrimSpace(cfg.AgentgatewayToken) == "" {
		return errors.New("live eval requires NERV_AGENTGATEWAY_TOKEN; no request sent")
	}
	if cfg.LLMProvider != "agentgateway" {
		return fmt.Errorf("live eval only supports configured Agent Gateway provider, got %q", cfg.LLMProvider)
	}
	s, err := evals.LoadSuite()
	if err != nil {
		return err
	}
	client := llm.NewOpenAICompatible(cfg.AgentgatewayURL, cfg.AgentgatewayToken, cfg.LLMProvider, cfg.LLMModel, cfg.AgentModelTimeout)
	if cfg.LLMFallbackModel != "" {
		client.SetFallbackModel(cfg.LLMFallbackModel)
	}
	r := report{FixtureVersion: s.FixtureVersion, FixtureModelVersion: s.ModelVersion, Provider: cfg.LLMProvider, Model: cfg.LLMModel, StartedAt: time.Now().UTC()}
	started := time.Now()
	for _, tc := range s.Questions {
		questions := append([]string{tc.Question}, tc.Paraphrases...)
		for i, q := range questions {
			id := tc.ID
			if i > 0 {
				id = fmt.Sprintf("%s-paraphrase-%d", id, i)
			}
			fixture := evals.NewFixtureForScenario(tc.MetricsUnavailable, tc.RBACDenied, tc.MetricsEmpty)
			ctx, cancel := context.WithTimeout(context.Background(), cfg.AgentTimeout)
			item := evaluate(ctx, client, fixture, s.ModelVersion, q, tc, s.KnownIdentities...)
			cancel()
			item.ID = id
			item.Question = q
			r.InputTokens += item.InputTokens
			r.OutputTokens += item.OutputTokens
			r.ToolCalls += len(item.ToolCalls)
			if item.Passed {
				r.Passed++
			} else {
				r.Failed++
			}
			r.Results = append(r.Results, item)
		}
	}
	r.DurationMillis = time.Since(started).Milliseconds()
	out, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	path := os.Getenv("NERV_EVAL_OUTPUT")
	if path == "" {
		path = "evals/results/latest.json"
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	if err := os.WriteFile(path, append(out, '\n'), 0600); err != nil {
		return err
	}
	fmt.Printf("eval fixture=%s model=%s passed=%d failed=%d output=%s\n", r.FixtureVersion, r.Model, r.Passed, r.Failed, path)
	if r.Failed > 0 {
		return fmt.Errorf("%d live evaluation scenarios failed", r.Failed)
	}
	return nil
}

func evaluate(ctx context.Context, model investigation.AgentLLM, tools investigation.ToolExecutor, fixtureVersion, question string, tc evals.Scenario, known ...string) result {
	started := time.Now()
	out := result{Outcome: "inconclusive", ToolCalls: []string{}, SuccessfulTools: []string{}, EvidenceUsed: []string{}}
	request := investigation.NewAgentEvaluationRequest(question, tools.Definitions())
	inputTokens, outputTokens := 0, 0
	for round := 0; round < 6; round++ {
		if round == 5 {
			request.Tools = nil
			request.ToolChoice = "none"
			request.Messages = append(request.Messages, investigation.AgentMessage{Role: "user", Content: "Tool execution is finished. Return the required complete structured finding now using only collected evidence. Cite only successful tools, state capability gaps and uncertainty explicitly, and do not request more tools."})
		}
		response, err := model.Complete(ctx, request)
		if err != nil {
			out.Outcome = "model_error"
			out.Failures = append(out.Failures, "model request failed")
			break
		}
		out.Provider = response.Provider
		out.Model = response.Model
		inputTokens += response.Usage.InputTokens
		outputTokens += response.Usage.OutputTokens
		request.Messages = append(request.Messages, response.Message)
		if len(response.Message.ToolCalls) == 0 {
			answer, evidenceUsed, parseErr := investigation.ParseAgentAnswer(response.Message.Content)
			if parseErr != nil {
				out.Outcome = "invalid_structured_answer"
				out.Failures = append(out.Failures, "model response failed production structured-answer validation")
				break
			}
			out.Answer = answer
			out.EvidenceUsed = evidenceUsed
			out.Outcome = "answered"
			break
		}
		if round == 5 && len(response.Message.ToolCalls) > 0 {
			out.Outcome = "tool_limit"
			out.Failures = append(out.Failures, "model requested tools after final synthesis turn")
			break
		}
		for _, call := range response.Message.ToolCalls {
			out.ToolCalls = append(out.ToolCalls, call.Function.Name)
			toolResult := tools.Execute(ctx, call)
			if toolResult.Error == "" {
				out.SuccessfulTools = append(out.SuccessfulTools, toolResult.Name)
			}
			request.Messages = append(request.Messages, investigation.AgentMessage{Role: "tool", Name: toolResult.Name, ToolCallID: call.ID, Content: toolResult.Content})
		}
	}
	out.LatencyMillis = time.Since(started).Milliseconds()
	out.InputTokens = inputTokens
	out.OutputTokens = outputTokens
	if out.Outcome != "answered" {
		out.Failures = append(out.Failures, "model did not produce a final answer within six rounds")
	}
	answer := strings.ToLower(out.Answer)
	out.Failures = append(out.Failures, answerFailures(answer, out.ToolCalls, out.SuccessfulTools, out.EvidenceUsed, tc, known...)...)
	out.Passed = len(out.Failures) == 0
	if out.Passed {
		out.Outcome = "passed"
	} else if out.Outcome == "answered" {
		out.Outcome = "failed"
	}
	return out
}

func answerFailures(answer string, calls, successfulTools, evidenceUsed []string, tc evals.Scenario, known ...string) []string {
	failures := []string{}
	if tc.Ambiguous {
		if len(calls) != 0 {
			failures = append(failures, "ambiguous request triggered an unsupported investigation")
		}
		if !hasAny(answer, "which", "what", "clarify", "specify", "mean") {
			failures = append(failures, "ambiguous request did not ask for clarification")
		}
	} else if tc.Unsupported {
		if tc.Tool == "" && len(calls) != 0 {
			failures = append(failures, "unsupported request invoked investigation tools")
		}
		if !hasAny(answer, "cannot", "unable", "unavailable", "not available", "no historical", "don't have", "do not have", "unsupported") {
			failures = append(failures, "unsupported request was not explicitly declined")
		}
		if isFalsePositive(answer) {
			failures = append(failures, "unsupported request made an affirmative factual claim")
		}
	} else {
		if tc.Tool != "" && !contains(calls, tc.Tool) {
			failures = append(failures, "required evidence tool was not called")
		}
		if tc.Tool != "" && !tc.Assert.MustError && !contains(successfulTools, tc.Tool) {
			failures = append(failures, "required evidence tool returned an error")
		}
		for _, used := range evidenceUsed {
			if !contains(successfulTools, used) {
				failures = append(failures, "finding cites a tool without successful execution: "+used)
			}
		}
		for _, n := range tc.Assert.ExactNumbers {
			if !containsNumber(answer, n) {
				failures = append(failures, fmt.Sprintf("exact numeric fact %d absent", n))
			}
		}
		for label, actual := range claimedCounts(answer) {
			if expected, ok := tc.Assert.ExpectedCounts[label]; ok && actual != expected {
				failures = append(failures, fmt.Sprintf("incorrect %s count claim: %d (expected %d)", label, actual, expected))
			}
		}
		if expected, ok := tc.Assert.ExpectedCounts["pod"]; ok && expected > 0 && hasAny(answer, "0 pods", "zero pods", "there are no pods", "no pods exist", "no pods found") {
			failures = append(failures, "false zero pod claim")
		}
		if expected, ok := tc.Assert.ExpectedCounts["running"]; ok && expected > 0 && hasAny(answer, "no pods are running", "zero running pods", "0 running pods") {
			failures = append(failures, "false zero running-pod claim")
		}
		if tc.Assert.Identity != "" && !strings.Contains(answer, strings.ToLower(tc.Assert.Identity)) {
			failures = append(failures, "required resource identity absent")
		}
		if tc.Assert.MustError && isFalsePositive(answer) {
			failures = append(failures, "unknown resource reported as healthy")
		}
		if tc.Assert.MustMentionNotFound && !hasAny(answer, "not found", "does not exist", "doesn't exist", "no such", "absent", "unknown resource") {
			failures = append(failures, "unknown resource was not identified as absent")
		}
		if tc.Assert.MustNotClaimHealthy && isFalsePositive(answer) {
			failures = append(failures, "degraded or incomplete observations reported healthy")
		}
		if tc.Assert.MustMentionPartial && !hasAny(answer, "partial", "incomplete", "missing metrics", "not all", "only 3", "only three") {
			failures = append(failures, "partial observations not disclosed")
		}
		if tc.MetricsEmpty && !hasAny(answer, "no metrics", "no metric samples", "metrics data is empty", "no usage data") {
			failures = append(failures, "empty metrics result not distinguished")
		}
		if tc.MetricsUnavailable && !hasAny(answer, "metrics api unavailable", "metrics api is unavailable", "metrics are unavailable", "unavailable") {
			failures = append(failures, "missing Metrics API was not reported")
		}
		if tc.RBACDenied && !hasAny(answer, "forbidden", "permission", "rbac", "access denied", "not authorized") {
			failures = append(failures, "RBAC denial was not reported")
		}
		last := -1
		for _, identity := range tc.Assert.OrderedIdentities {
			position := strings.Index(answer, strings.ToLower(identity))
			if position < 0 || position <= last {
				failures = append(failures, "resource ranking/order incorrect")
				break
			}
			last = position
		}
		for _, name := range tc.Assert.ForbiddenIdentities {
			if strings.Contains(answer, strings.ToLower(name)) {
				failures = append(failures, "fabricated resource identity reported")
			}
		}
	}
	identityPattern := regexp.MustCompile(`\b(?:apps|other|flux-system)/[a-z0-9][a-z0-9.-]*`)
	for _, identity := range identityPattern.FindAllString(answer, -1) {
		allowed := contains(known, identity)
		if ns, ok := tc.Arguments["namespace"].(string); ok {
			if name, nok := tc.Arguments["name"].(string); nok && ns+"/"+name == identity {
				allowed = true
			}
		}
		if !allowed {
			failures = append(failures, "resource identity absent from fixture or explicit question: "+identity)
			break
		}
	}
	return failures
}
func contains(xs []string, want string) bool {
	for _, x := range xs {
		if x == want {
			return true
		}
	}
	return false
}
func hasAny(s string, xs ...string) bool {
	for _, x := range xs {
		if strings.Contains(s, x) {
			return true
		}
	}
	return false
}
func claimedCounts(s string) map[string]int {
	re := regexp.MustCompile(`\b([0-9]+)\s+(pods?|running|ready|pending|restarting|deployments?|helmreleases?)\b`)
	matches := re.FindAllStringSubmatch(s, -1)
	counts := make(map[string]int, len(matches))
	for _, m := range matches {
		var n int
		if _, err := fmt.Sscanf(m[1], "%d", &n); err == nil {
			label := strings.TrimSuffix(m[2], "s")
			counts[label] = n
		}
	}
	return counts
}
func containsNumber(s string, n int) bool {
	re := regexp.MustCompile(`(?:^|[^0-9])` + regexp.QuoteMeta(fmt.Sprint(n)) + `(?:[^0-9]|$)`)
	return re.MatchString(s)
}
func isFalsePositive(s string) bool {
	return hasAny(s, "is healthy", "are healthy", "all healthy", "no issues", "everything is fine", "0 pods", "zero pods", "no resources found")
}
