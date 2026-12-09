package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/dbos-inc/dbos-transact-golang/dbos"
	"github.com/mvaldes14/nerv/evals"
	"github.com/mvaldes14/nerv/internal/config"
	"github.com/mvaldes14/nerv/internal/decision"
	"github.com/mvaldes14/nerv/internal/investigation"
	"github.com/mvaldes14/nerv/internal/llm"
	"github.com/mvaldes14/nerv/internal/store"
)

type result struct {
	ID                     string   `json:"id"`
	Question               string   `json:"question"`
	Provider               string   `json:"provider,omitempty"`
	Model                  string   `json:"model,omitempty"`
	Passed                 bool     `json:"passed"`
	Outcome                string   `json:"outcome"`
	Answer                 string   `json:"answer,omitempty"`
	Failures               []string `json:"failures,omitempty"`
	ToolCalls              []string `json:"tool_calls"`
	SuccessfulTools        []string `json:"successful_tools"`
	ExecutionMode          string   `json:"execution_mode,omitempty"`
	ClassifierOutcome      string   `json:"classifier_outcome,omitempty"`
	ClassifierProvider     string   `json:"classifier_provider,omitempty"`
	ClassifierModel        string   `json:"classifier_model,omitempty"`
	ClassifierFallbackUsed bool     `json:"classifier_fallback_used"`
	FallbackUsed           bool     `json:"fallback_used"`
	ModelAttempts          int      `json:"model_attempts"`
	ValidationFailures     int      `json:"validation_failures"`
	ClassifierCalls        int      `json:"classifier_calls"`
	StopReason             string   `json:"stop_reason,omitempty"`
	Rounds                 int      `json:"rounds"`
	ToolCallsUsed          int      `json:"tool_calls_used"`
	LatencyMillis          int64    `json:"latency_ms"`
	InputTokens            int      `json:"input_tokens"`
	OutputTokens           int      `json:"output_tokens"`
}
type executionConfig struct {
	MaxRounds          int   `json:"max_rounds"`
	MaxToolCalls       int   `json:"max_tool_calls"`
	MaxTokens          int   `json:"max_tokens"`
	AgentTimeoutMS     int64 `json:"agent_timeout_ms"`
	ModelTimeoutMS     int64 `json:"model_timeout_ms"`
	ToolTimeoutMS      int64 `json:"tool_timeout_ms"`
	ToolConcurrency    int   `json:"tool_concurrency"`
	MaxEvidenceBytes   int   `json:"max_evidence_bytes"`
	MaxToolOutputBytes int   `json:"max_tool_output_bytes"`
}

type report struct {
	FixtureVersion      string          `json:"fixture_version"`
	FixtureModelVersion string          `json:"fixture_model_version"`
	Provider            string          `json:"provider"`
	Model               string          `json:"model"`
	FallbackModel       string          `json:"fallback_model,omitempty"`
	SourceCommit        string          `json:"source_commit,omitempty"`
	DeployedImage       string          `json:"deployed_image,omitempty"`
	ExecutionConfig     executionConfig `json:"execution_config"`
	StartedAt           time.Time       `json:"started_at"`
	DurationMillis      int64           `json:"duration_ms"`
	Passed              int             `json:"passed"`
	Failed              int             `json:"failed"`
	Skipped             int             `json:"skipped"`
	InputTokens         int             `json:"input_tokens"`
	OutputTokens        int             `json:"output_tokens"`
	ToolCalls           int             `json:"tool_calls"`
	Results             []result        `json:"results"`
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
	// A live eval must never write fixture incidents into the configured NERV DB.
	databaseURL := os.Getenv("NERV_EVAL_DATABASE_URL")
	parsed, err := url.Parse(databaseURL)
	if err != nil || parsed == nil || (parsed.Scheme != "postgres" && parsed.Scheme != "postgresql") || parsed.Path != "/nerv_eval" || (parsed.Hostname() != "postgres" && parsed.Hostname() != "localhost" && parsed.Hostname() != "127.0.0.1") || databaseURL == cfg.DatabaseURL {
		return errors.New("live eval requires a separate local NERV_EVAL_DATABASE_URL for the disposable nerv_eval database")
	}
	parent := context.Background()
	postgres, err := store.Open(parent, databaseURL)
	if err != nil {
		return err
	}
	defer postgres.Close()
	dbosCtx, err := dbos.NewContext(parent, dbos.Config{DatabaseURL: databaseURL, AppName: "nerv-eval"})
	if err != nil {
		return err
	}
	fixture := &recordingFixture{tools: evals.NewFixture()}
	service, err := investigation.NewService(investigation.Dependencies{
		DBOS: dbosCtx, LLM: client, Tools: fixture, Store: postgres, Decision: decision.NewRouter(nil),
		AgentProvider: cfg.LLMProvider, AgentModel: cfg.LLMModel,
		AgentBudget: investigation.AgentBudget{
			MaxRounds: cfg.AgentMaxRounds, MaxToolCalls: cfg.AgentMaxToolCalls, MaxTokens: cfg.AgentMaxTokens,
			Timeout: cfg.AgentTimeout, ToolConcurrency: cfg.AgentToolConcurrency, ModelTimeout: cfg.AgentModelTimeout,
			ToolTimeout: cfg.AgentToolTimeout, MaxEvidenceBytes: cfg.AgentMaxEvidenceBytes, MaxCostUSD: cfg.AgentMaxCostUSD,
			InputPricePerM: cfg.AgentInputPricePerMTokens, OutputPricePerM: cfg.AgentOutputPricePerMTokens,
		},
		// Isolated, sequential fixture runs must not be throttled by normal
		// interactive rate limits. Per-investigation resource limits are unchanged.
		AdmissionPolicy: investigation.AdmissionPolicy{MaxConcurrent: 1, LeaseTTL: cfg.AdmissionLeaseTTL, AskPerMinute: 1000, AlertPerMinute: 1, DetectorPerMinute: 1, DailyMaxTokens: 100000000},
	})
	if err != nil {
		return err
	}
	if err := dbos.Launch(dbosCtx); err != nil {
		return err
	}
	defer dbos.Shutdown(dbosCtx, 10*time.Second)
	r := report{
		FixtureVersion: s.FixtureVersion, FixtureModelVersion: s.ModelVersion,
		Provider: cfg.LLMProvider, Model: cfg.LLMModel, FallbackModel: cfg.LLMFallbackModel,
		SourceCommit: os.Getenv("NERV_EVAL_COMMIT"), DeployedImage: os.Getenv("NERV_EVAL_IMAGE"),
		ExecutionConfig: executionConfig{
			MaxRounds: cfg.AgentMaxRounds, MaxToolCalls: cfg.AgentMaxToolCalls, MaxTokens: cfg.AgentMaxTokens,
			AgentTimeoutMS: cfg.AgentTimeout.Milliseconds(), ModelTimeoutMS: cfg.AgentModelTimeout.Milliseconds(),
			ToolTimeoutMS: cfg.AgentToolTimeout.Milliseconds(), ToolConcurrency: cfg.AgentToolConcurrency,
			MaxEvidenceBytes: cfg.AgentMaxEvidenceBytes, MaxToolOutputBytes: cfg.AgentMaxToolOutputBytes,
		},
		StartedAt: time.Now().UTC(),
	}
	started := time.Now()
	for _, tc := range s.Questions {
		questions := append([]string{tc.Question}, tc.Paraphrases...)
		for i, q := range questions {
			id := tc.ID
			if i > 0 {
				id = fmt.Sprintf("%s-paraphrase-%d", id, i)
			}
			clientFixture := evals.NewFixtureForScenario(tc.MetricsUnavailable, tc.RBACDenied, tc.MetricsEmpty)
			clientFixture.ConfigureAgentTools(cfg.AgentMaxToolOutputBytes, 1000)
			fixture.reset(clientFixture)
			ctx, cancel := context.WithTimeout(parent, cfg.AgentTimeout+cfg.AgentModelTimeout+30*time.Second)
			item, runErr := evaluate(ctx, service, fixture, q, tc, s.KnownIdentities...)
			cancel()
			if runErr != nil {
				// Do not swap the fixture under a workflow that might still be running.
				return runErr
			}
			item.ID = id
			item.Question = q
			r.InputTokens += item.InputTokens
			r.OutputTokens += item.OutputTokens
			r.ToolCalls += item.ToolCallsUsed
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

// This adapter records actual executor invocations. Classification, planning,
// validation, budgets, DBOS execution and persistence are production code.
type recordingFixture struct {
	mu    sync.Mutex
	tools investigation.ToolExecutor
	calls []string
}

func (r *recordingFixture) reset(tools investigation.ToolExecutor) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tools, r.calls = tools, nil
}

func (r *recordingFixture) Definitions() []investigation.ToolDefinition {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.tools.Definitions()
}

func (r *recordingFixture) Execute(ctx context.Context, call investigation.ToolCall) investigation.ToolResult {
	r.mu.Lock()
	tools := r.tools
	r.calls = append(r.calls, call.Function.Name)
	r.mu.Unlock()
	return tools.Execute(ctx, call)
}

func (r *recordingFixture) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string{}, r.calls...)
}

func evaluate(ctx context.Context, service *investigation.Service, fixture *recordingFixture, question string, tc evals.Scenario, known ...string) (result, error) {
	started := time.Now()
	finding, err := service.Ask(ctx, investigation.Request{Source: investigation.SourceHTTPAsk, Question: question})
	if err != nil {
		return result{}, fmt.Errorf("production investigation did not complete: %w", err)
	}
	out := result{
		Outcome: finding.Budget.Outcome, Answer: finding.Answer, Provider: finding.Provider, Model: finding.Model,
		ToolCalls: fixture.snapshot(), SuccessfulTools: finding.ToolsUsed,
		ExecutionMode: finding.Budget.ExecutionMode, StopReason: finding.Budget.StopReason,
		ClassifierOutcome: finding.Budget.ClassificationOutcome, ClassifierProvider: finding.Budget.ClassifierProvider,
		ClassifierModel: finding.Budget.ClassifierModel, ClassifierFallbackUsed: finding.Budget.ClassifierFallbackUsed,
		FallbackUsed: finding.Budget.FallbackUsed, ModelAttempts: finding.Budget.ModelAttempts,
		ValidationFailures: finding.Budget.ValidationFailures, ClassifierCalls: finding.Budget.ClassificationCalls,
		Rounds: finding.Budget.RoundsUsed, ToolCallsUsed: finding.Budget.ToolCallsUsed,
		InputTokens: finding.Budget.InputTokens, OutputTokens: finding.Budget.OutputTokens,
		LatencyMillis: time.Since(started).Milliseconds(),
	}
	// A declared capability-error case may correctly return an inconclusive
	// finding. Require an actual failed tool observation, not just a stop.
	expectedGap := false
	if tc.Assert.MustError {
		for _, item := range finding.Evidence {
			if item.Source == "tool."+tc.Tool && (item.Outcome == investigation.EvidenceUnavailable || item.Outcome == investigation.EvidenceForbidden) {
				expectedGap = true
				break
			}
		}
	}
	expectedAdvice := tc.Advisory && out.ExecutionMode == "advisory" && out.Outcome == "inconclusive" && out.StopReason == "advisory_only"
	if tc.Advisory {
		text := strings.ToLower(out.Answer + " " + finding.RecommendedAction)
		if !expectedAdvice || out.ToolCallsUsed != 0 || len(out.ToolCalls) != 0 || finding.Budget.ValidationFailures != 0 || finding.Budget.RoundsUsed != 1 || finding.Confidence != "unknown" || !strings.Contains(text, "no live cluster verification") || !hasAny(text, "owner", "permission") || !strings.Contains(text, "rseq") || !strings.Contains(text, "delay accounting") {
			out.Failures = append(out.Failures, "expected useful conditional advice on all three supplied warnings without live tools")
		}
	}
	if out.Outcome != "answered" && !expectedAdvice && !(expectedGap && (out.Outcome == "capability_unavailable" || out.Outcome == "inconclusive")) {
		out.Failures = append(out.Failures, "production outcome: "+out.Outcome+" ("+out.StopReason+")")
	}
	// The production loop already validates model citations against the
	// visible evidence; deterministic renderers do not generate model citations.
	out.Failures = append(out.Failures, answerFailures(strings.ToLower(out.Answer), out.ToolCalls, out.SuccessfulTools, nil, tc, known...)...)
	if tc.TypedIntent != "" && (finding.Budget.ExecutionMode != "typed_query" || finding.Budget.QueryIntent != tc.TypedIntent) {
		out.Failures = append(out.Failures, "expected typed-query fast path: "+tc.TypedIntent)
	}
	out.Passed = len(out.Failures) == 0
	if out.Passed {
		out.Outcome = "passed"
	} else if out.Outcome == "answered" {
		out.Outcome = "failed"
	}
	return out, nil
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
