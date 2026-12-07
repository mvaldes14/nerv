package investigation

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/dbos-inc/dbos-transact-golang/dbos"
	"github.com/mvaldes14/nerv/internal/telemetry"
)

type agentLoopStart struct {
	StartedAt          time.Time        `json:"started_at"`
	Budget             AgentBudget      `json:"budget"`
	Definitions        []ToolDefinition `json:"definitions"`
	InitialTool        string           `json:"initial_tool,omitempty"`
	ToolRouteProvider  string           `json:"tool_route_provider,omitempty"`
	ToolRouteRequestID string           `json:"tool_route_request_id,omitempty"`
}

type agentModelStep func(context.Context, int, time.Duration, AgentRequest) (AgentResponse, error)
type agentToolStep func(context.Context, int, time.Duration, ToolCall) (<-chan dbos.StepOutcome[ToolResult], error)
type agentReviewStep func(context.Context, int, QualityCandidate) (QualityReview, error)

func (s *Service) runAgentLoop(ctx dbos.Context, workflowSpan context.Context, client AgentLLM, req Request, decision Decision, trigger Evidence) (Generation, error) {
	configuredDefinitions := []ToolDefinition(nil)
	if s.tools != nil {
		configuredDefinitions = s.tools.Definitions()
	}
	initialTool := ""
	toolRouteProvider := ""
	toolRouteRequestID := ""
	if s.toolRouter != nil && len(configuredDefinitions) > 0 {
		availableTools := make([]string, 0, len(configuredDefinitions))
		available := make(map[string]bool, len(configuredDefinitions))
		for _, definition := range configuredDefinitions {
			availableTools = append(availableTools, definition.Function.Name)
			available[definition.Function.Name] = true
		}
		route, routeErr := dbos.RunAsStep(ctx, func(stepCtx context.Context) (ToolRoute, error) {
			return s.toolRouter.Route(telemetry.WithSpan(stepCtx, workflowSpan), ToolRouteRequest{
				Question: req.Question, Source: req.Source, Action: decision.Action, Target: req.Target, AvailableTools: availableTools,
			})
		}, dbos.WithStepName("tool-route-decision"), dbos.WithStepMaxRetries(2))
		if routeErr != nil {
			return Generation{}, routeErr
		}
		toolRouteProvider = route.Provider
		toolRouteRequestID = route.RequestID
		if route.ToolName != "" && route.ToolName != "auto" {
			if !available[route.ToolName] {
				return Generation{}, fmt.Errorf("Decision Gateway selected unavailable tool %q", route.ToolName)
			}
			initialTool = route.ToolName
		}
	}
	state, err := dbos.RunAsStep(ctx, func(context.Context) (agentLoopStart, error) {
		return agentLoopStart{
			StartedAt: time.Now().UTC(), Budget: s.agentBudget, Definitions: configuredDefinitions,
			InitialTool: initialTool, ToolRouteProvider: toolRouteProvider, ToolRouteRequestID: toolRouteRequestID,
		}, nil
	}, dbos.WithStepName("agent-budget-start"))
	if err != nil {
		return Generation{}, err
	}
	modelStep := func(parent context.Context, round int, timeout time.Duration, request AgentRequest) (AgentResponse, error) {
		return dbos.RunAsStep(ctx, func(stepCtx context.Context) (AgentResponse, error) {
			modelCtx, cancel := context.WithTimeout(telemetry.WithSpan(stepCtx, parent), timeout)
			defer cancel()
			return client.Complete(modelCtx, request)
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

const synthesisTokenReserve = 2048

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
	agentCtx, agentSpan := telemetry.StartAgent(workflowSpan, s.agentProvider, s.agentModel, limits.MaxRounds, limits.MaxToolCalls, limits.MaxTokens)
	messages := []AgentMessage{
		{Role: "system", Content: agentSystemPrompt()},
		{Role: "user", Content: agentUserPrompt(req, decision, trigger)},
	}
	budget := BudgetMetadata{
		MaxRounds:          limits.MaxRounds,
		MaxToolCalls:       limits.MaxToolCalls,
		MaxTokens:          limits.MaxTokens,
		TimeoutMillis:      limits.Timeout.Milliseconds(),
		CostAccounting:     "unknown_disabled",
		InitialTool:        state.InitialTool,
		ToolRouteProvider:  state.ToolRouteProvider,
		ToolRouteRequestID: state.ToolRouteRequestID,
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
	requireExecutedEvidence := len(definitions) > 0 && decision.Action != "suppress"
	lastProvider, lastModel := s.agentProvider, s.agentModel
	lastRejectedCandidate := ""
	lastRejectedToolCount := -1
	needsEvidence := false
	requiredEvidenceTool := ""
	localRequiredTool := false
	unresolvedLocalTools := map[string]bool{}
	reviewerExhaustedTools := false
	synthesisLocked := false
	var synthesisEvidence []Evidence
	var synthesisTools []string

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
		budget.RequiredEvidenceTool = requiredEvidenceTool
		answer := fmt.Sprintf("Investigation stopped before a complete finding was produced (%s).", reason)
		action := "Review the retained observations and narrow the question if further evidence is needed."
		if strings.HasPrefix(reason, "token_limit") {
			answer = fmt.Sprintf("Investigation stopped to stay within its token budget (%d/%d tokens consumed); the next request or required evidence could not fit.", budget.TotalTokens, limits.MaxTokens)
		}
		if requiredEvidenceTool != "" {
			answer += " Required evidence from " + requiredEvidenceTool + " was not obtained."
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
		toolsAvailable := !synthesisLocked && !reviewerExhaustedTools && round < limits.MaxRounds && budget.ToolCallsUsed < limits.MaxToolCalls
		if needsEvidence && !toolsAvailable {
			return stop("evidence_required"), nil
		}
		if needsEvidence {
			toolChoice = "required"
			if requiredEvidenceTool != "" {
				toolChoice = forcedToolChoice(requiredEvidenceTool)
			}
		}
		if toolsAvailable && round == 1 && state.InitialTool != "" && allowedTools[state.InitialTool] {
			toolChoice = forcedToolChoice(state.InitialTool)
			tools = selectedToolDefinitions(definitions, state.InitialTool)
		} else if toolsAvailable && requiredEvidenceTool != "" {
			tools = selectedToolDefinitions(definitions, requiredEvidenceTool)
		}
		outputLimit := 2048
		if budget.OutputTruncations > 0 {
			outputLimit = 4096
		}
		if !toolsAvailable {
			tools = nil
			toolChoice = "none"
			outputLimit = 4096
			messages = append(messages, AgentMessage{Role: "user", Content: "Tool execution is finished. Return the required complete structured finding now using only collected evidence. Cite only successful tools or trigger evidence, state capability gaps and uncertainty explicitly, and do not request more tools."})
		}
		request := AgentRequest{Messages: messages, Tools: tools, ToolChoice: toolChoice, ResponseFormat: finalResponseFormat()}
		inputEstimate := estimateRequestTokens(request)
		if toolsAvailable && remainingTokens <= inputEstimate+synthesisTokenReserve {
			// Stop gathering evidence while enough budget remains for a final finding.
			if needsEvidence {
				return stop("token_limit_evidence_required"), nil
			}
			toolsAvailable = false
			outputLimit = 4096
			// Replace the tool-call transcript and tool schemas with a compact
			// synthesis request. Whole evidence records only; never clip JSON.
			request, synthesisEvidence, synthesisTools = compactSynthesisRequest(req, decision, trigger, evidence, remainingTokens)
			if len(toolsUsed) > 0 && len(synthesisTools) == 0 {
				return stop("token_limit"), nil
			}
			synthesisLocked = true
			budget.SynthesisCompactions++
			messages = request.Messages
			inputEstimate = estimateRequestTokens(request)
		} else if !toolsAvailable && !synthesisLocked && remainingTokens <= inputEstimate+256 {
			request, synthesisEvidence, synthesisTools = compactSynthesisRequest(req, decision, trigger, evidence, remainingTokens)
			if len(toolsUsed) > 0 && len(synthesisTools) == 0 {
				return stop("token_limit"), nil
			}
			synthesisLocked = true
			budget.SynthesisCompactions++
			messages = request.Messages
			inputEstimate = estimateRequestTokens(request)
		}
		budget.LastInputEstimate = inputEstimate
		outputBudget := remainingTokens - inputEstimate
		if toolsAvailable {
			outputBudget -= synthesisTokenReserve
		}
		maxOutputTokens := min(outputBudget, outputLimit)
		if maxOutputTokens <= 0 {
			return stop("token_limit"), nil
		}
		request.MaxOutputTokens = maxOutputTokens
		response, err := modelStep(agentCtx, round, callTimeout, request)
		if err != nil {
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
			// A rephrased answer cannot satisfy an explicit evidence request.
			if needsEvidence {
				return stop("no_progress"), nil
			}
			candidateText := strings.TrimSpace(response.Message.Content)
			if candidateText == lastRejectedCandidate && budget.ToolCallsUsed == lastRejectedToolCount {
				return stop("no_progress"), nil
			}
			visibleEvidence, visibleTools := evidence, toolsUsed
			if synthesisLocked {
				visibleEvidence, visibleTools = synthesisEvidence, synthesisTools
			}
			answer, parseErr := parseStructuredAnswer(response.Message.Content)
			if parseErr == nil {
				// Never silently trim an unsupported citation: that could leave
				// the corresponding unsupported claim intact.
				parseErr = validateEvidenceReferences(answer.EvidenceUsed, visibleTools, trigger.Source)
			}
			if parseErr == nil {
				parseErr = validateGroundedResourceReferences(answer.Answer, answer.RecommendedAction, visibleEvidence, req.Target)
			}
			if parseErr == nil && synthesisLocked && len(synthesisEvidence) != len(evidence) {
				answer.Confidence = "low"
				answer.Uncertainty = append(answer.Uncertainty[:min(len(answer.Uncertainty), 11)], "Some retained evidence did not fit the final synthesis request; the finding covers only the supplied observations.")
			}
			if parseErr == nil {
				parseErr = validateCandidateQuality(answer, visibleTools, requireExecutedEvidence && len(attemptedTools) == 0)
			}
			if parseErr == nil && len(visibleTools) == 0 && len(attemptedTools) > 0 {
				parseErr = validateCapabilityGapFinding(answer)
			}
			if parseErr == nil && len(unresolvedLocalTools) > 0 {
				answer.Confidence = "low"
				answer.Uncertainty = append(answer.Uncertainty[:min(len(answer.Uncertainty), 11)], "A suggested evidence collection tool rejected its arguments; its observations are unavailable. Recommendations remain conditional.")
			}
			if parseErr != nil {
				budget.ValidationFailures++
				budget.LastValidationError = boundedDiagnosticText(parseErr.Error(), 256)
				lastRejectedCandidate, lastRejectedToolCount = candidateText, budget.ToolCallsUsed
				messages = append(messages, AgentMessage{Role: "user", Content: fmt.Sprintf("Previous response failed final-answer validation: %v. Return only a complete grounded structured finding or request approved tools.", parseErr)})
				continue
			}
			// A failed or partial attempt must not be forced repeatedly simply
			// because its name appears in an otherwise grounded candidate.
			if toolName := unexecutedRecommendedTool(answer, definitions, attemptedTools); toolName != "" {
				budget.ValidationFailures++
				budget.LastValidationError = "recommended tool not attempted: " + toolName
				requiredEvidenceTool = toolName
				lastRejectedCandidate, lastRejectedToolCount = candidateText, budget.ToolCallsUsed
				if !toolsAvailable {
					return stop("required_tool_not_called"), nil
				}
				needsEvidence = true
				requiredEvidenceTool = toolName
				localRequiredTool = true
				reviewerExhaustedTools = false
				messages = append(messages, AgentMessage{Role: "user", Content: fmt.Sprintf("You recommended the available tool %q but have not executed it. Call that tool now and use its result before finalizing.", toolName)})
				continue
			}
			if reviewStep != nil && (budget.QualityRejections > 0 || answer.Confidence != "high" || len(answer.Uncertainty) > 0 || len(toolsUsed) > 1) {
				if budget.QualityReviews >= 2 {
					return stop("quality_review_limit"), nil
				}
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
					return stop("quality_review_error"), nil
				}
				if time.Since(startedAt) >= limits.Timeout {
					return stop("time_limit"), nil
				}
				budget.QualityReviews++
				if review.RequiredTool != "" && !allowedTools[review.RequiredTool] {
					return stop("invalid_required_tool"), nil
				}
				budget.QualityProvider = review.Provider
				budget.QualityRequestID = review.RequestID
				if !review.Accepted {
					budget.QualityRejections++
					lastRejectedCandidate, lastRejectedToolCount = candidateText, budget.ToolCallsUsed
					switch review.Gap {
					case "insufficient_evidence", "unanswered_question":
						needsEvidence = !review.ToolSelectionProvided || review.RequiredTool != ""
						requiredEvidenceTool = review.RequiredTool
						localRequiredTool = false
						reviewerExhaustedTools = review.ToolSelectionProvided && review.RequiredTool == ""
					}
					feedback := strings.TrimSpace(review.Feedback)
					if feedback == "" {
						feedback = "Decision Gateway judged the finding unsatisfactory. Gather stronger evidence or produce a more conclusive grounded answer."
					}
					if round == limits.MaxRounds {
						return stop("quality_gate_rejected"), nil
					}
					messages = append(messages, AgentMessage{Role: "user", Content: "Decision Gateway rejected the candidate finding: " + feedback})
					continue
				}
			}
			cost, accounting := calculateCost(limits, budget.InputTokens, budget.OutputTokens)
			budget.CostUSD, budget.CostAccounting = cost, accounting
			budget.Outcome = "answered"
			if len(toolsUsed) == 0 {
				budget.Outcome = "capability_unavailable"
				budget.StopReason = "no_executed_evidence"
			} else if synthesisLocked && len(synthesisEvidence) != len(evidence) {
				budget.Outcome = "inconclusive"
				budget.StopReason = "synthesis_evidence_omitted"
			} else if len(unresolvedLocalTools) > 0 {
				budget.Outcome = "inconclusive"
				budget.StopReason = "invalid_tool_arguments_unresolved"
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
		if needsEvidence && requiredEvidenceTool != "" {
			requiredCalled := false
			for _, call := range calls {
				if call.Function.Name == requiredEvidenceTool {
					requiredCalled = true
					break
				}
			}
			if !requiredCalled {
				return stop("required_tool_not_called"), nil
			}
		}
		if len(calls) > 0 && !toolsAvailable {
			return stop("tool_call_after_tools_disabled"), nil
		}
		if len(calls) > 0 && toolStep == nil {
			return Generation{}, fmt.Errorf("tool step is required when the model requests tools")
		}
		localRecoveryNeeded := false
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
				if rejection := validateToolCallEnvelope(call, seenCallIDs, seenCalls); rejection != "" {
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
					evidence = append(evidence, Evidence{Source: "tool." + result.Name, Summary: evidenceContent, Outcome: result.Outcome, FailureStage: result.FailureStage, ErrorClass: result.ErrorClass, HTTPStatus: result.HTTPStatus})
				}
				if result.Outcome == EvidenceSuccess && result.Error == "" && usedBytes > 0 && evidenceContent == result.Content {
					if !seenTools[result.Name] {
						seenTools[result.Name] = true
						toolsUsed = append(toolsUsed, result.Name)
					}
					delete(unresolvedLocalTools, result.Name)
					if !needsEvidence || requiredEvidenceTool == "" || result.Name == requiredEvidenceTool {
						needsEvidence = false
						requiredEvidenceTool = ""
						localRequiredTool = false
						reviewerExhaustedTools = false
					}
				} else if localRequiredTool && !decision.ReviewRequired && budget.QualityRejections == 0 &&
					(req.Source == SourceHTTPAsk || req.Source == SourceCLI) &&
					result.Name == requiredEvidenceTool && result.Outcome == EvidenceInvalidArguments {
					// The model's own suggested tool is not a policy mandate.
					// Let it discover a valid target or explain the missing
					// observation instead of forcing the same invalid call.
					unresolvedLocalTools[result.Name] = true
					needsEvidence = false
					requiredEvidenceTool = ""
					localRequiredTool = false
					localRecoveryNeeded = true
				}
			}
		}
		if localRecoveryNeeded {
			messages = append(messages, AgentMessage{Role: "user", Content: "The suggested tool rejected its arguments. You may use other approved tools to discover the exact target, or finish with a grounded answer that explicitly states the missing evidence. Do not invent target names or repeat invalid arguments."})
		}
	}
	return stop("round_limit"), nil
}
