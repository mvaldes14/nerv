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
	StartedAt   time.Time              `json:"started_at"`
	Budget      AgentBudget            `json:"budget"`
	Definitions []ToolDefinition       `json:"definitions"`
	Bindings    map[string]toolBinding `json:"tool_bindings,omitempty"`
	Progressive bool                   `json:"progressive_discovery,omitempty"`
}

type agentModelStep func(context.Context, int, time.Duration, AgentRequest) (AgentResponse, error)
type agentToolStep func(context.Context, int, time.Duration, ToolCall) (<-chan dbos.StepOutcome[ToolResult], error)

func (s *Service) runAgentLoop(ctx dbos.Context, workflowSpan context.Context, client AgentLLM, req Request, decision Decision, trigger Evidence) (Generation, error) {
	state, err := dbos.RunAsStep(ctx, func(context.Context) (agentLoopStart, error) {
		state := agentLoopStart{StartedAt: time.Now().UTC(), Budget: s.agentBudget}
		state.Definitions, state.Bindings = toolCatalogSnapshot(s.tools)
		// Missing flag means an older checkpoint: replay the original loop
		// behavior, including tool ordinals and model request shapes.
		state.Progressive = hasAddedTools(state.Definitions) && state.Budget.MaxRounds >= 3 && state.Budget.MaxToolCalls >= 2
		return state, nil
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
			// Resolve only inside the durable step. Completed results must replay
			// even when their provider binding no longer exists in this process.
			return executeCheckpointedTool(toolCtx, s.tools, state.Bindings, call), nil
		}, dbos.WithStepName(fmt.Sprintf("execute-tool-%02d", ordinal)))
	}
	return s.runAgentLoopWithSteps(workflowSpan, req, decision, trigger, state, modelStep, toolStep)
}

func toolCatalogSnapshot(tools ToolExecutor) ([]ToolDefinition, map[string]toolBinding) {
	if registry, ok := tools.(*ToolRegistry); ok {
		snapshot := registry.snapshot()
		return snapshot.definitionsCopy(), snapshot.bindings()
	}
	if tools != nil {
		return tools.Definitions(), nil
	}
	return nil, nil
}

func executeCheckpointedTool(ctx context.Context, tools ToolExecutor, bindings map[string]toolBinding, call ToolCall) ToolResult {
	if tools == nil {
		return failedProviderTool(call, EvidenceUnavailable, "dispatch", "tool_executor_unavailable")
	}
	if registry, ok := tools.(*ToolRegistry); ok {
		return registry.executeBound(ctx, call, bindings[call.Function.Name], bindings == nil)
	}
	// Legacy executors are native-only and cannot satisfy snapshots with
	// explicit registry bindings or serve names in the added-provider space.
	if bindings != nil || strings.HasPrefix(call.Function.Name, addedToolPrefix) {
		return failedProviderTool(call, EvidenceUnavailable, "dispatch", "tool_binding_unavailable")
	}
	return tools.Execute(ctx, call)
}

func requestByteSize(value any) int {
	encoded, err := json.Marshal(value)
	if err != nil {
		return 0
	}
	return len(encoded)
}

func requestMessageSizes(messages []AgentMessage) (system, user, assistant, nativeTool int) {
	for _, message := range messages {
		size := requestByteSize(message)
		switch message.Role {
		case "system":
			system += size
		case "user":
			user += size
		case "assistant":
			assistant += size
		case "tool":
			nativeTool += size
		}
	}
	return
}

func requestMode(synthesisLocked, toolsAvailable bool) string {
	if synthesisLocked || !toolsAvailable {
		return "synthesis"
	}
	return "tool_enabled"
}

const invalidInputEstimate = int(^uint(0)>>1) / 2

func estimateRequestTokens(request AgentRequest) int {
	encoded, err := json.Marshal(request)
	if err != nil {
		// Return a large sentinel that fails budget checks without overflowing
		// when the synthesis reserve is added or the estimate is subtracted.
		return invalidInputEstimate
	}
	// JSON byte count is a conservative, provider-independent approximation.
	// Include per-message framing overhead; actual usage remains authoritative.
	return (len(encoded)+2)/3 + len(request.Messages)*4 + 32
}

func (s *Service) runAgentLoopWithSteps(workflowSpan context.Context, req Request, decision Decision, trigger Evidence, state agentLoopStart, modelStep agentModelStep, toolStep agentToolStep) (generation Generation, loopErr error) {
	startedAt, limits, definitions := state.StartedAt, state.Budget, state.Definitions
	progressive := state.Progressive
	systemPrompt := agentSystemPromptWithSufficiency(progressive)
	var active []ToolDefinition
	var previousEstimate collectionEstimate
	var executionAttempts int
	var catalog string
	var minimumCollectionOutput int
	collectionReserve := limits.FinalAnswerTokenReserve
	if progressive {
		// Reserve covers total synthesis input + output. Do not treat it as
		// all output, or budget the collection transcript twice.
		systemPrompt += progressiveCollectionInstruction + evidenceSufficiencyInstruction
		catalog = discoveryCatalog(definitions)
		minimumCollectionOutput = 128 // Leave room to emit usable tool arguments.
		minimum, _, _, _ := buildCompactSynthesis(req, decision, trigger, nil, limits.MaxTokens, true)
		collectionReserve = max(collectionReserve, estimateRequestTokens(minimum)+compactSynthesisOutputFloor)
	}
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
	for _, definition := range definitions {
		allowedTools[definition.Function.Name] = true
	}
	seenCallIDs := map[string]bool{}
	seenCalls := map[string]bool{}
	lastProvider, lastModel := s.agentProvider, s.agentModel
	lastRejectedCandidate := ""
	lastRejectedToolCount := -1
	synthesisLocked := false
	var synthesisEvidence []Evidence
	var synthesisTools []string
	var synthesisOrdinals []int
	pendingRetryReason := ""

	stop := func(reason string) Generation {
		budget.StopReason = reason
		budget.Outcome = "inconclusive"
		switch reason {
		case "model_error", "tool_error":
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
		if progressive {
			tools = append([]ToolDefinition(nil), active...)
			if round+1 < limits.MaxRounds && budget.ToolCallsUsed+1 < limits.MaxToolCalls {
				tools = append(tools, discoveryTool())
			}
		}
		toolChoice := any("auto")
		// Keep final configured round for interpreting evidence. A tool call here
		// would leave results with no model turn to synthesize them.
		toolsAvailable := round < limits.MaxRounds && !synthesisLocked && budget.ToolCallsUsed < limits.MaxToolCalls && (!progressive || len(tools) > 0)
		if !toolsAvailable {
			tools = nil
			toolChoice = "none"
			if !synthesisLocked && !progressive {
				messages = append(messages, AgentMessage{Role: "user", Content: "Tool execution is finished. Return the required complete structured finding now using only collected evidence. Do not generate evidence provenance; state capability gaps and uncertainty explicitly, and do not request more tools."})
			}
		}
		request := AgentRequest{Messages: messages, Tools: tools, ToolChoice: toolChoice}
		if toolsAvailable && progressive && hasToolDefinition(tools, discoveryToolName) {
			request.Messages = append([]AgentMessage(nil), messages...)
			request.Messages[0].Content += catalog
		}
		if !toolsAvailable {
			// Collection and final finding synthesis are separate provider-neutral
			// phases. Never combine native tool definitions with final JSON schema.
			request.ResponseFormat = findingSchema(progressive)
		}
		rawEstimate := estimateRequestTokens(request)
		inputEstimate := rawEstimate
		if progressive && toolsAvailable {
			inputEstimate = previousEstimate.input(request, rawEstimate)
		}
		if toolsAvailable && remainingTokens <= inputEstimate+collectionReserve+minimumCollectionOutput {
			// Preserve token headroom for a structured finding.
			toolsAvailable = false
			// Replace the tool-call transcript and tool schemas with a compact
			// synthesis request. Whole evidence records only; never clip JSON.
			request, synthesisEvidence, synthesisTools, synthesisOrdinals = buildCompactSynthesis(req, decision, trigger, evidence, remainingTokens, progressive)
			recordSynthesisTransition(&budget, "token_reserve", len(evidence), synthesisOrdinals)
			if len(toolsUsed) > 0 && len(synthesisTools) == 0 {
				return stop("token_limit"), nil
			}
			synthesisLocked = true
			budget.SynthesisCompactions++
			messages = request.Messages
			inputEstimate = estimateRequestTokens(request)
		} else if !toolsAvailable && !synthesisLocked && (progressive || remainingTokens <= inputEstimate) {
			request, synthesisEvidence, synthesisTools, synthesisOrdinals = buildCompactSynthesis(req, decision, trigger, evidence, remainingTokens, progressive)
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
			maxOutputTokens -= collectionReserve
		}
		if maxOutputTokens <= 0 {
			return stop("token_limit"), nil
		}
		request.MaxOutputTokens = maxOutputTokens
		mode := requestMode(synthesisLocked, toolsAvailable)
		retryReason := pendingRetryReason
		pendingRetryReason = ""
		response, err := modelStep(agentCtx, round, callTimeout, request)
		systemBytes, userBytes, assistantBytes, nativeToolBytes := requestMessageSizes(request.Messages)
		messageBytes := systemBytes + userBytes + assistantBytes + nativeToolBytes
		toolDefinitionBytes := 0
		if len(request.Tools) > 0 {
			toolDefinitionBytes = requestByteSize(request.Tools)
		}
		responseSchemaBytes := 0
		if request.ResponseFormat != nil {
			responseSchemaBytes = requestByteSize(request.ResponseFormat)
		}
		compactedEvidenceBytes := 0
		if synthesisLocked && len(request.Messages) > 3 {
			for _, message := range request.Messages[2 : len(request.Messages)-1] {
				compactedEvidenceBytes += requestByteSize(message)
			}
		}
		if err != nil {
			budget.ModelRequests = append(budget.ModelRequests, ModelRequestAccounting{Round: round, Mode: mode, Provider: s.agentProvider, Model: s.agentModel, InputEstimate: inputEstimate, SystemMessageBytes: systemBytes, UserMessageBytes: userBytes, AssistantMessageBytes: assistantBytes, NativeToolResultBytes: nativeToolBytes, MessageBytes: messageBytes, ToolDefinitionBytes: toolDefinitionBytes, CompactedSynthesisEvidenceBytes: compactedEvidenceBytes, ResponseSchemaBytes: responseSchemaBytes, RetryReason: retryReason})
			return stop("model_error"), nil
		}
		if response.Failure != nil {
			failure := *response.Failure
			if failure.Attempt <= 0 {
				failure.Attempt = max(response.Attempts, 1)
			}
			budget.ModelFailure = &failure
			budget.ModelRequests = append(budget.ModelRequests, ModelRequestAccounting{Round: round, Mode: mode, Provider: s.agentProvider, Model: s.agentModel, Attempts: failure.Attempt, InputEstimate: inputEstimate, SystemMessageBytes: systemBytes, UserMessageBytes: userBytes, AssistantMessageBytes: assistantBytes, NativeToolResultBytes: nativeToolBytes, MessageBytes: messageBytes, ToolDefinitionBytes: toolDefinitionBytes, CompactedSynthesisEvidenceBytes: compactedEvidenceBytes, ResponseSchemaBytes: responseSchemaBytes, RetryReason: retryReason})
			budget.ModelAttempts += failure.Attempt
			return stop("model_error"), nil
		}
		budget.RoundsUsed = round
		used := response.Usage.TotalTokens
		if used <= 0 {
			used = response.Usage.InputTokens + response.Usage.OutputTokens
		}
		usageAvailable := response.Usage.Available || response.Usage.InputTokens != 0 || response.Usage.OutputTokens != 0 || response.Usage.TotalTokens != 0 || response.Usage.CachedInputTokens != nil
		budget.ModelRequests = append(budget.ModelRequests, ModelRequestAccounting{
			Round: round, Mode: mode, Provider: response.Provider, Model: response.Model,
			Attempts: response.Attempts, UsageAvailable: usageAvailable, InputTokens: response.Usage.InputTokens,
			OutputTokens: response.Usage.OutputTokens, TotalTokens: used, ProviderTotalTokens: response.Usage.TotalTokens,
			CachedInputTokens: response.Usage.CachedInputTokens, InputEstimate: inputEstimate,
			SystemMessageBytes: systemBytes, UserMessageBytes: userBytes, AssistantMessageBytes: assistantBytes,
			NativeToolResultBytes: nativeToolBytes, MessageBytes: messageBytes, ToolDefinitionBytes: toolDefinitionBytes,
			CompactedSynthesisEvidenceBytes: compactedEvidenceBytes, ResponseSchemaBytes: responseSchemaBytes, RetryReason: retryReason,
		})
		if progressive && toolsAvailable && !response.FallbackUsed {
			previousEstimate = collectionEstimate{collectionToolKey(request), rawEstimate, response.Usage.InputTokens}
		} else {
			previousEstimate = collectionEstimate{}
		}
		budget.InputTokens += response.Usage.InputTokens
		budget.OutputTokens += response.Usage.OutputTokens
		budget.ModelAttempts += max(response.Attempts, 1)
		budget.FallbackUsed = budget.FallbackUsed || response.FallbackUsed
		budget.ModelFinishReason = response.FinishReason
		lastProvider, lastModel = response.Provider, response.Model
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
			pendingRetryReason = "output_truncated"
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
			if parseErr == nil && progressive {
				switch {
				case answer.EvidenceSufficient == nil:
					parseErr = fmt.Errorf("finding must include evidence_sufficient")
				case len(visibleTools) == 0 && *answer.EvidenceSufficient:
					parseErr = fmt.Errorf("no usable observations support a sufficient finding")
				case !*answer.EvidenceSufficient && !hasUncertainty(answer):
					parseErr = fmt.Errorf("insufficient evidence requires an explicit uncertainty")
				case !*answer.EvidenceSufficient && executionAttempts == 1 && toolsAvailable && round+1 < limits.MaxRounds && budget.ToolCallsUsed < limits.MaxToolCalls && len(active) > 0:
					parseErr = fmt.Errorf("one attempt did not resolve the question; use a refined query or another relevant evidence source if available")
				case !*answer.EvidenceSufficient && len(visibleTools) > 0 && (answer.Confidence == "medium" || answer.Confidence == "high"):
					answer.Confidence = "low"
				}
			}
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
			evidenceAttempted := len(attemptedTools) > 0 || len(evidence) > 0 || (!progressive && budget.ToolCallsUsed > 0)
			if parseErr == nil && len(visibleTools) == 0 && evidenceAttempted {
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
				pendingRetryReason = "final_answer_validation"
				continue
			}
			cost, accounting := calculateCost(limits, budget.InputTokens, budget.OutputTokens)
			budget.CostUSD, budget.CostAccounting = cost, accounting
			budget.Outcome = "answered"
			if len(toolsUsed) == 0 && !evidenceAttempted {
				budget.Outcome = "inconclusive"
				budget.StopReason = "no_evidence"
			} else if len(toolsUsed) == 0 {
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
			} else if progressive && !*answer.EvidenceSufficient {
				budget.Outcome = "inconclusive"
				budget.StopReason = "insufficient_evidence"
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
		if len(calls) > 0 && toolStep == nil && !progressive {
			return Generation{}, fmt.Errorf("tool step is required when the model requests tools")
		}
		nextActive := active
		activationSeen := false
		discoveryCalls := map[string]bool{}
		inactiveCalls := map[string]bool{}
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
				localActivation := progressive && call.Function.Name == discoveryToolName
				available := (allowedTools[call.Function.Name] || localActivation) && hasToolDefinition(request.Tools, call.Function.Name)
				duplicates := seenCalls
				if progressive && !available {
					// An inactive call did not execute; allow identical arguments
					// once the tool is activated, with a new call ID.
					duplicates = inactiveCalls
				} else if localActivation {
					duplicates = discoveryCalls
				}
				rejection := validateToolCallEnvelope(call, seenCallIDs, duplicates)
				if rejection != "" {
					result := toolCallError(call, rejection)
					batch = append(batch, pending{call: call, result: &result})
					continue
				}
				if !available {
					result := toolCallError(call, "unknown or unapproved tool rejected")
					batch = append(batch, pending{call: call, result: &result})
					continue
				}
				if localActivation {
					result := toolCallError(call, "only one activation per turn is allowed")
					if !activationSeen {
						activationSeen = true
						// The model response, definitions and bindings are already
						// checkpointed. Local activation is deterministic on replay.
						selected, reply := activateTools(call, definitions)
						result = reply
						if selected != nil {
							nextActive = selected
						}
					}
					batch = append(batch, pending{call: call, result: &result})
					continue
				}
				if toolStep == nil {
					return Generation{}, fmt.Errorf("tool step is required when the model requests tools")
				}
				executionAttempts++
				if !seenAttempts[call.Function.Name] {
					seenAttempts[call.Function.Name] = true
					attemptedTools = append(attemptedTools, call.Function.Name)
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
				if progressive && item.call.Function.Name == discoveryToolName {
					messages = append(messages, AgentMessage{Role: "tool", ToolCallID: result.CallID, Name: result.Name, Content: result.Content})
					continue // Activation is protocol state, never evidence.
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
		active = nextActive
	}
	return stop("round_limit"), nil
}
