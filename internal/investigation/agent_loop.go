package investigation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/dbos-inc/dbos-transact-golang/dbos"
	"github.com/mvaldes14/nerv/internal/telemetry"
)

type agentLoopStart struct {
	StartedAt   time.Time        `json:"started_at"`
	Budget      AgentBudget      `json:"budget"`
	Definitions []ToolDefinition `json:"definitions"`
}

type agentModelStep func(context.Context, int, time.Duration, AgentRequest) (AgentResponse, error)
type agentToolStep func(context.Context, int, time.Duration, ToolCall) (<-chan dbos.StepOutcome[ToolResult], error)
type agentReviewStep func(context.Context, int, QualityCandidate) (QualityReview, error)

func (s *Service) runAgentLoop(ctx dbos.Context, workflowSpan context.Context, client AgentLLM, req Request, decision Decision, trigger Evidence) (Generation, error) {
	configuredDefinitions := []ToolDefinition(nil)
	if s.tools != nil {
		configuredDefinitions = s.tools.Definitions()
	}
	state, err := dbos.RunAsStep(ctx, func(context.Context) (agentLoopStart, error) {
		return agentLoopStart{
			StartedAt: time.Now().UTC(), Budget: s.agentBudget, Definitions: configuredDefinitions,
		}, nil
	}, dbos.WithStepName("agent-budget-start"))
	if err != nil {
		return Generation{}, err
	}
	modelStep := func(parent context.Context, round int, timeout time.Duration, request AgentRequest) (AgentResponse, error) {
		return dbos.RunAsStep(ctx, func(stepCtx context.Context) (AgentResponse, error) {
			modelCtx, cancel := context.WithTimeout(telemetry.WithSpan(stepCtx, parent), timeout)
			defer cancel()
			response, err := client.Complete(modelCtx, request)
			if err == nil {
				return response, nil
			}
			var diagnostic interface {
				ModelFailure() *AgentModelFailure
			}
			if errors.As(err, &diagnostic) {
				response.Failure = diagnostic.ModelFailure()
			} else {
				response.Failure = &AgentModelFailure{Category: "model_error", Phase: "model_request", OutputLimit: request.MaxOutputTokens, ToolChoicePresent: request.ToolChoice != nil, ResponseFormatPresent: request.ResponseFormat != nil, Attempt: 1}
			}
			return response, nil
		}, dbos.WithStepName(fmt.Sprintf("agent-model-round-%02d", round)))
	}
	toolStep := func(parent context.Context, ordinal int, timeout time.Duration, call ToolCall) (<-chan dbos.StepOutcome[ToolResult], error) {
		return dbos.Go(ctx, func(stepCtx context.Context) (ToolResult, error) {
			toolCtx, cancel := context.WithTimeout(telemetry.WithSpan(stepCtx, parent), timeout)
			defer cancel()
			return s.tools.Execute(toolCtx, call), nil
		}, dbos.WithStepName(fmt.Sprintf("execute-tool-%02d", ordinal)))
	}
	var reviewStep agentReviewStep
	if s.qualityReviewer != nil {
		reviewStep = func(parent context.Context, round int, candidate QualityCandidate) (QualityReview, error) {
			return dbos.RunAsStep(ctx, func(stepCtx context.Context) (QualityReview, error) {
				reviewCtx := telemetry.WithSpan(stepCtx, parent)
				if deadline, ok := parent.Deadline(); ok {
					var cancel context.CancelFunc
					reviewCtx, cancel = context.WithDeadline(reviewCtx, deadline)
					defer cancel()
				}
				return s.qualityReviewer.Review(reviewCtx, candidate)
			}, dbos.WithStepName(fmt.Sprintf("quality-gate-round-%02d", round)), dbos.WithStepMaxRetries(2))
		}
	}
	return s.runAgentLoopWithSteps(workflowSpan, req, decision, trigger, state, modelStep, toolStep, reviewStep)
}

func estimateRequestTokens(request AgentRequest) int {
	encoded, err := json.Marshal(request)
	if err != nil {
		// Return a large sentinel that fails budget checks without overflowing
		// when the synthesis reserve is added or the estimate is subtracted.
		return int(^uint(0)>>1) / 2
	}
	// JSON byte count is a conservative, provider-independent approximation.
	// Include per-message framing overhead; actual usage remains authoritative.
	return (len(encoded)+2)/3 + len(request.Messages)*4 + 32
}

func (s *Service) runAgentLoopWithSteps(workflowSpan context.Context, req Request, decision Decision, trigger Evidence, state agentLoopStart, modelStep agentModelStep, toolStep agentToolStep, reviewSteps ...agentReviewStep) (generation Generation, loopErr error) {
	startedAt, limits, definitions := state.StartedAt, state.Budget, state.Definitions
	systemPrompt := agentSystemPrompt()
	agentCtx, agentSpan := telemetry.StartAgent(workflowSpan, s.agentProvider, s.agentModel, limits.MaxRounds, limits.MaxToolCalls, limits.MaxTokens)
	messages := []AgentMessage{
		{Role: "system", Content: systemPrompt},
		{Role: "user", Content: agentUserPrompt(req, decision, trigger)},
	}
	budget := BudgetMetadata{
		MaxRounds:      limits.MaxRounds,
		MaxToolCalls:   limits.MaxToolCalls,
		MaxTokens:      limits.MaxTokens,
		TimeoutMillis:  limits.Timeout.Milliseconds(),
		CostAccounting: "unknown_disabled",
	}
	defer func() {
		agentSpan.AgentResult(budget.RoundsUsed, budget.ToolCallsUsed, budget.TotalTokens, budget.StopReason)
		agentSpan.End(loopErr, "")
	}()
	var evidence []Evidence
	evidenceBytes := 0
	var toolsUsed []string
	var attemptedTools []string
	seenAttempts := map[string]bool{}
	seenTools := map[string]bool{}
	allowedTools := make(map[string]bool, len(definitions))
	capabilities := make([]ToolCapability, 0, len(definitions))
	for _, definition := range definitions {
		allowedTools[definition.Function.Name] = true
		capabilities = append(capabilities, ToolCapability{Name: definition.Function.Name, Description: definition.Function.Description})
	}
	seenCallIDs := map[string]bool{}
	seenCalls := map[string]bool{}
	var reviewStep agentReviewStep
	if len(reviewSteps) > 0 {
		reviewStep = reviewSteps[0]
	}
	lastProvider, lastModel := s.agentProvider, s.agentModel
	lastRejectedCandidate := ""
	lastRejectedToolCount := -1
	synthesisLocked := false
	var synthesisEvidence []Evidence
	var synthesisTools []string
	var synthesisOrdinals []int

	stop := func(reason string) Generation {
		budget.StopReason = reason
		budget.Outcome = "inconclusive"
		switch reason {
		case "model_error", "quality_review_error", "tool_error":
			budget.Outcome = "execution_failed"
		case "time_limit", "token_limit", "token_limit_evidence_required", "cost_limit", "round_limit":
			budget.Outcome = "budget_exhausted"
		}
		cost, accounting := calculateCost(limits, budget.InputTokens, budget.OutputTokens)
		budget.CostUSD, budget.CostAccounting = cost, accounting
		if reason == "token_usage_unavailable" {
			budget.CostUSD, budget.CostAccounting = nil, "unavailable"
		}
		answer := fmt.Sprintf("Investigation stopped before a complete finding was produced (%s).", reason)
		action := "Review the retained observations and narrow the question if further evidence is needed."
		if strings.HasPrefix(reason, "token_limit") {
			answer = fmt.Sprintf("Investigation stopped to stay within its token budget (%d/%d tokens consumed); the next request or required evidence could not fit.", budget.TotalTokens, limits.MaxTokens)
		}
		observations := renderRetainedObservations(evidence)
		if observations != "" {
			answer += "\n\n" + observations
		} else {
			answer += " No usable structured observations were retained; see evidence details for collection outcomes."
		}
		return Generation{
			Answer:            answer,
			Confidence:        "unknown",
			Uncertainty:       []string{"Agent did not reach a complete grounded structured finding before execution stopped. Retained observations are not a confirmed diagnosis."},
			RecommendedAction: action,
			ToolsUsed:         toolsUsed,
			AttemptedTools:    attemptedTools,
			Evidence:          evidence,
			Provider:          lastProvider,
			Model:             lastModel,
			Budget:            budget,
		}
	}

	for round := 1; round <= limits.MaxRounds; round++ {
		if time.Since(startedAt) >= limits.Timeout {
			return stop("time_limit"), nil
		}
		if budget.TotalTokens >= limits.MaxTokens {
			return stop("token_limit"), nil
		}
		if cost, accounting := calculateCost(limits, budget.InputTokens, budget.OutputTokens); accounting == "known" {
			budget.CostUSD, budget.CostAccounting = cost, accounting
			if limits.MaxCostUSD > 0 && *cost >= limits.MaxCostUSD {
				return stop("cost_limit"), nil
			}
		}

		remaining := limits.Timeout - time.Since(startedAt)
		callTimeout := min(remaining, limits.ModelTimeout)
		if callTimeout <= 0 {
			return stop("time_limit"), nil
		}
		remainingTokens := limits.MaxTokens - budget.TotalTokens
		tools := definitions
		toolChoice := any("auto")
		// Keep final configured round for interpreting evidence. A tool call here
		// would leave results with no model turn to synthesize them.
		toolsAvailable := round < limits.MaxRounds && !synthesisLocked && budget.ToolCallsUsed < limits.MaxToolCalls
		if !toolsAvailable {
			tools = nil
			toolChoice = "none"
			if !synthesisLocked {
				messages = append(messages, AgentMessage{Role: "user", Content: "Tool execution is finished. Return the required complete structured finding now using only collected evidence. Do not generate evidence provenance; state capability gaps and uncertainty explicitly, and do not request more tools."})
			}
		}
		request := AgentRequest{Messages: messages, Tools: tools, ToolChoice: toolChoice}
		if !toolsAvailable {
			// Collection and final finding synthesis are separate provider-neutral
			// phases. Never combine native tool definitions with final JSON schema.
			request.ResponseFormat = findingResponseFormat()
		}
		inputEstimate := estimateRequestTokens(request)
		if toolsAvailable && remainingTokens <= inputEstimate+limits.FinalAnswerTokenReserve {
			// Preserve configured output budget for a structured finding.
			toolsAvailable = false
			// Replace the tool-call transcript and tool schemas with a compact
			// synthesis request. Whole evidence records only; never clip JSON.
			request, synthesisEvidence, synthesisTools, synthesisOrdinals = compactSynthesisRequest(req, decision, trigger, evidence, remainingTokens)
			recordSynthesisTransition(&budget, "token_reserve", len(evidence), synthesisOrdinals)
			if len(toolsUsed) > 0 && len(synthesisTools) == 0 {
				return stop("token_limit"), nil
			}
			synthesisLocked = true
			budget.SynthesisCompactions++
			messages = request.Messages
			inputEstimate = estimateRequestTokens(request)
		} else if !toolsAvailable && !synthesisLocked && remainingTokens <= inputEstimate {
			request, synthesisEvidence, synthesisTools, synthesisOrdinals = compactSynthesisRequest(req, decision, trigger, evidence, remainingTokens)
			recordSynthesisTransition(&budget, "synthesis_round", len(evidence), synthesisOrdinals)
			if len(toolsUsed) > 0 && len(synthesisTools) == 0 {
				return stop("token_limit"), nil
			}
			synthesisLocked = true
			budget.SynthesisCompactions++
			messages = request.Messages
			inputEstimate = estimateRequestTokens(request)
		}
		budget.LastInputEstimate = inputEstimate
		maxOutputTokens := remainingTokens - inputEstimate
		if toolsAvailable {
			maxOutputTokens -= limits.FinalAnswerTokenReserve
		}
		if maxOutputTokens <= 0 {
			return stop("token_limit"), nil
		}
		request.MaxOutputTokens = maxOutputTokens
		response, err := modelStep(agentCtx, round, callTimeout, request)
		if err != nil {
			return stop("model_error"), nil
		}
		if response.Failure != nil {
			failure := *response.Failure
			if failure.Attempt <= 0 {
				failure.Attempt = max(response.Attempts, 1)
			}
			budget.ModelFailure = &failure
			budget.ModelAttempts += failure.Attempt
			return stop("model_error"), nil
		}
		budget.RoundsUsed = round
		budget.InputTokens += response.Usage.InputTokens
		budget.OutputTokens += response.Usage.OutputTokens
		budget.ModelAttempts += max(response.Attempts, 1)
		budget.FallbackUsed = budget.FallbackUsed || response.FallbackUsed
		budget.ModelFinishReason = response.FinishReason
		lastProvider, lastModel = response.Provider, response.Model
		used := response.Usage.TotalTokens
		if used <= 0 {
			used = response.Usage.InputTokens + response.Usage.OutputTokens
		}
		if used <= 0 {
			return stop("token_usage_unavailable"), nil
		}
		budget.TotalTokens += used
		budget.CostUSD, budget.CostAccounting = calculateCost(limits, budget.InputTokens, budget.OutputTokens)
		if budget.TotalTokens > limits.MaxTokens {
			return stop("token_limit"), nil
		}
		if limits.MaxCostUSD > 0 && budget.CostUSD != nil && *budget.CostUSD > limits.MaxCostUSD {
			return stop("cost_limit"), nil
		}
		if finishReasonTruncated(response.FinishReason) {
			budget.OutputTruncations++
			if round == limits.MaxRounds {
				return stop("model_output_limit"), nil
			}
			messages = append(messages, AgentMessage{Role: "user", Content: "Previous model response was truncated by its output limit and cannot be used. Retry with a concise, complete structured finding. Do not omit conclusions after an introductory heading."})
			continue
		}
		messages = append(messages, response.Message)

		if len(response.Message.ToolCalls) == 0 {
			candidateText := strings.TrimSpace(response.Message.Content)
			if candidateText == lastRejectedCandidate && budget.ToolCallsUsed == lastRejectedToolCount {
				return stop("no_progress"), nil
			}
			visibleEvidence, visibleTools := evidence, toolsUsed
			if synthesisLocked {
				visibleEvidence, visibleTools = synthesisEvidence, synthesisTools
			}
			answer, parseErr := parseFinding(response.Message.Content)
			if parseErr == nil && len(visibleTools) == 0 {
				answer.Confidence = "unknown"
			}
			if parseErr == nil {
				// Provenance records the observations supplied to the model,
				// not a claim-by-claim citation chosen by the model. Discard
				// legacy metadata from providers that still emit the old field.
				answer.EvidenceUsed = append([]string(nil), visibleTools...)
			}
			if parseErr == nil {
				parseErr = validateGroundedResourceReferences(answer.Answer, answer.RecommendedAction, visibleEvidence, req.Target)
			}
			if parseErr == nil && synthesisLocked && len(synthesisEvidence) != len(evidence) {
				answer.Confidence = "low"
				answer.Uncertainty = append(answer.Uncertainty[:min(len(answer.Uncertainty), 11)], "Some retained evidence did not fit the final synthesis request; the finding covers only the supplied observations.")
			}
			if parseErr == nil {
				parseErr = validateEvidenceIntegrity(visibleEvidence, visibleTools)
			}
			if parseErr == nil && len(visibleTools) == 0 && (len(attemptedTools) > 0 || budget.ToolCallsUsed > 0) {
				parseErr = validateCapabilityGapFinding(answer)
			}
			if parseErr == nil {
				for _, item := range visibleEvidence {
					if item.Outcome == EvidencePartial && usableAgentEvidence(item.Outcome, item.Summary) {
						if answer.Confidence == "high" {
							answer.Confidence = "medium"
						}
						answer.Uncertainty = append(answer.Uncertainty[:min(len(answer.Uncertainty), 11)], "Some observations are partial. Conclusions cover only retained rows and independently complete counts, not unobserved resources.")
						break
					}
				}
			}
			if parseErr != nil {
				budget.ValidationFailures++
				budget.LastValidationError = boundedDiagnosticText(parseErr.Error(), 256)
				lastRejectedCandidate, lastRejectedToolCount = candidateText, budget.ToolCallsUsed
				instruction := "Return only a complete grounded structured finding or request approved tools."
				messages = append(messages, AgentMessage{Role: "user", Content: fmt.Sprintf("Previous response failed final-answer validation: %v. %s", parseErr, instruction)})
				continue
			}
			if reviewStep != nil && decision.ReviewRequired {
				remaining := limits.Timeout - time.Since(startedAt)
				if remaining <= 0 {
					return stop("time_limit"), nil
				}
				reviewCtx, cancel := context.WithTimeout(agentCtx, remaining)
				reviewEvidence := append([]Evidence{trigger}, visibleEvidence...)
				review, reviewErr := reviewStep(reviewCtx, round, QualityCandidate{
					Question: req.Question, Source: req.Source, Action: decision.Action,
					Answer: answer.Answer, Confidence: answer.Confidence, Uncertainty: answer.Uncertainty,
					RecommendedAction: answer.RecommendedAction, EvidenceUsed: answer.EvidenceUsed, ToolsUsed: visibleTools, Evidence: reviewEvidence,
					AvailableTools: capabilities,
				})
				cancel()
				if reviewErr != nil {
					budget.QualityReviewFailures++
					return stop("quality_review_error"), nil
				}
				if time.Since(startedAt) >= limits.Timeout {
					return stop("time_limit"), nil
				}
				budget.QualityReviews++
				budget.QualityProvider = review.Provider
				budget.QualityRequestID = review.RequestID
				if !review.Accepted {
					budget.QualityRejections++
					lastRejectedCandidate, lastRejectedToolCount = candidateText, budget.ToolCallsUsed
					feedback := strings.TrimSpace(review.Feedback)
					if feedback == "" {
						feedback = "Decision Gateway judged the finding unsatisfactory. Gather stronger evidence or produce a more conclusive grounded answer."
					}
					messages = append(messages, AgentMessage{Role: "user", Content: "Decision Gateway rejected the candidate finding: " + feedback})
					continue
				}
			}
			cost, accounting := calculateCost(limits, budget.InputTokens, budget.OutputTokens)
			budget.CostUSD, budget.CostAccounting = cost, accounting
			budget.Outcome = "answered"
			if len(toolsUsed) == 0 && budget.ToolCallsUsed == 0 {
				budget.Outcome = "inconclusive"
				budget.StopReason = "no_evidence"
			} else if len(toolsUsed) == 0 && budget.ToolCallsUsed > 0 {
				budget.Outcome = "execution_failed"
				budget.StopReason = "no_usable_evidence"
				for _, item := range evidence {
					if item.Outcome == EvidenceUnavailable || item.Outcome == EvidenceForbidden {
						budget.Outcome = "capability_unavailable"
						budget.StopReason = "capability_unavailable"
						break
					}
				}
			} else if synthesisLocked && len(synthesisEvidence) != len(evidence) {
				budget.Outcome = "inconclusive"
				budget.StopReason = "synthesis_evidence_omitted"
			}
			return Generation{
				Answer:            answer.Answer,
				Confidence:        answer.Confidence,
				Uncertainty:       answer.Uncertainty,
				RecommendedAction: answer.RecommendedAction,
				ToolsUsed:         toolsUsed,
				AttemptedTools:    attemptedTools,
				Evidence:          evidence,
				Provider:          lastProvider,
				Model:             lastModel,
				Budget:            budget,
			}, nil
		}

		if budget.TotalTokens >= limits.MaxTokens {
			return stop("token_limit"), nil
		}
		calls := response.Message.ToolCalls
		if len(calls) > 0 && !toolsAvailable {
			return stop("tool_call_after_tools_disabled"), nil
		}
		if len(calls) > 0 && toolStep == nil {
			return Generation{}, fmt.Errorf("tool step is required when the model requests tools")
		}
		for base := 0; base < len(calls); base += max(limits.ToolConcurrency, 1) {
			end := min(base+max(limits.ToolConcurrency, 1), len(calls))
			type pending struct {
				call   ToolCall
				ch     <-chan dbos.StepOutcome[ToolResult]
				result *ToolResult
			}
			batch := make([]pending, 0, end-base)
			for index := base; index < end; index++ {
				call := calls[index]
				if call.ID == "" {
					call.ID = fmt.Sprintf("round-%02d-call-%02d", round, index+1)
				}
				if budget.ToolCallsUsed >= limits.MaxToolCalls {
					result := ToolResult{CallID: call.ID, Name: call.Function.Name, Error: "tool call budget exhausted", Content: `{"error":"tool call budget exhausted"}`}
					batch = append(batch, pending{call: call, result: &result})
					continue
				}
				budget.ToolCallsUsed++
				ordinal := budget.ToolCallsUsed
				rejection := validateToolCallEnvelope(call, seenCallIDs, seenCalls)
				if rejection != "" {
					result := toolCallError(call, rejection)
					batch = append(batch, pending{call: call, result: &result})
					continue
				}
				if !allowedTools[call.Function.Name] || !hasToolDefinition(request.Tools, call.Function.Name) {
					result := toolCallError(call, "unknown or unapproved tool rejected")
					batch = append(batch, pending{call: call, result: &result})
					continue
				}
				if !seenAttempts[call.Function.Name] {
					seenAttempts[call.Function.Name] = true
					attemptedTools = append(attemptedTools, call.Function.Name)
				}
				if s.tools == nil {
					result := ToolResult{CallID: call.ID, Name: call.Function.Name, Error: "Kubernetes tools unavailable", Content: `{"ok":false,"error_class":"unavailable"}`, Outcome: EvidenceUnavailable, FailureStage: "execute", ErrorClass: "unavailable"}
					batch = append(batch, pending{call: call, result: &result})
					continue
				}
				toolCall := call
				toolTimeout := min(limits.ToolTimeout, limits.Timeout-time.Since(startedAt))
				if toolTimeout <= 0 {
					return stop("time_limit"), nil
				}
				ch, runErr := toolStep(agentCtx, ordinal, toolTimeout, toolCall)
				if runErr != nil {
					return stop("tool_error"), nil
				}
				batch = append(batch, pending{call: call, ch: ch})
			}
			for i := range batch {
				item := &batch[i]
				var result ToolResult
				if item.result != nil {
					result = *item.result
				} else {
					outcome := <-item.ch
					if outcome.Err != nil {
						result = ToolResult{CallID: item.call.ID, Name: item.call.Function.Name, Error: "tool execution failed", Content: `{"ok":false,"error":"tool execution failed"}`, Outcome: classifyEvidenceFailure(outcome.Err), FailureStage: "execution"}
					} else {
						result = outcome.Result
					}
				}
				if result.CallID == "" {
					result.CallID = item.call.ID
				}
				if result.Name == "" {
					result.Name = item.call.Function.Name
				}
				inferredOutcome := inferToolOutcome(result)
				if result.Outcome == "" || (result.Outcome == EvidenceSuccess && inferredOutcome != EvidenceSuccess) {
					result.Outcome = inferredOutcome
				}
				remainingEvidence := limits.MaxEvidenceBytes - evidenceBytes
				evidenceContent, usedBytes := boundedToolContent(result.Content, remainingEvidence)
				if result.Outcome == EvidenceSuccess && evidenceContent != result.Content {
					result.Outcome = EvidencePartial
				}
				messages = append(messages, AgentMessage{Role: "tool", ToolCallID: result.CallID, Name: result.Name, Content: evidenceContent})
				if usedBytes > 0 {
					evidenceBytes += usedBytes
					evidence = append(evidence, Evidence{Ordinal: len(evidence) + 1, Source: "tool." + result.Name, Summary: evidenceContent, Outcome: result.Outcome, ToolArguments: SanitizeToolArguments(item.call, definitions), FailureStage: result.FailureStage, ErrorClass: result.ErrorClass, HTTPStatus: result.HTTPStatus})
				}
				if result.Error == "" && usedBytes > 0 && evidenceContent == result.Content && usableAgentEvidence(result.Outcome, evidenceContent) {
					if !seenTools[result.Name] {
						seenTools[result.Name] = true
						toolsUsed = append(toolsUsed, result.Name)
					}
				}
			}
		}
	}
	return stop("round_limit"), nil
}
