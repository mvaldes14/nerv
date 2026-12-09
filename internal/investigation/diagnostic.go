package investigation

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/dbos-inc/dbos-transact-golang/dbos"
	"github.com/mvaldes14/nerv/internal/telemetry"
	"k8s.io/apimachinery/pkg/util/validation"
)

type diagnosticPlan struct {
	Kind   string
	Target Target
	Calls  []ToolCall
}

// Match complete DNS-style names, not substrings of resource names.
// A trailing sentence period is punctuation, not part of a valid DNS name.
var diagnosticNameToken = regexp.MustCompile("(?i)[a-z0-9.-]+")

func diagnosticLiteral(question, value string) bool {
	if value == "" {
		return false
	}
	for _, token := range diagnosticNameToken.FindAllString(question, -1) {
		if strings.EqualFold(strings.Trim(token, "."), value) {
			return true
		}
	}
	return false
}

func prepareDiagnosticPlan(req Request, classification QueryClassification, toolsAvailable bool, maxBytes int) (diagnosticPlan, bool) {
	if !toolsAvailable {
		return diagnosticPlan{}, false
	}
	var kind string
	var target Target
	switch req.Source {
	case SourceHTTPAsk, SourceCLI:
		if classification.Intent != QueryIntentDiagnostic || !classification.Recognized || classification.Ambiguous {
			return diagnosticPlan{}, false
		}
		args := classification.Arguments
		if args.NameContains != "" || args.LabelSelector != "" || args.PodState != "" || args.Resource != "" || args.WorkloadKind != "" || args.RankLimit != 0 {
			return diagnosticPlan{}, false
		}
		kind = args.DiagnosticKind
		target = Target{Namespace: strings.TrimSpace(args.Namespace), Name: strings.TrimSpace(args.TargetName), Container: strings.TrimSpace(args.TargetContainer)}
		switch kind {
		case "crash_loop", "pending_pod", "oom_killed":
			target.Kind = "Pod"
		case "deployment_rollout":
			target.Kind = "Deployment"
		case "service_unavailable":
			target.Kind = "Service"
		case "flux_reconciliation":
			switch args.FluxKind {
			case "helmrelease":
				target.Kind = "HelmRelease"
			case "kustomization":
				target.Kind = "Kustomization"
			default:
				return diagnosticPlan{}, false
			}
		default:
			return diagnosticPlan{}, false
		}
		if kind != "flux_reconciliation" && args.FluxKind != "" {
			return diagnosticPlan{}, false
		}
		if req.Target != nil {
			explicit := req.Target
			if (explicit.Kind != "" && !strings.EqualFold(explicit.Kind, target.Kind)) ||
				(explicit.Namespace != "" && target.Namespace != "" && explicit.Namespace != target.Namespace) ||
				(explicit.Name != "" && target.Name != "" && explicit.Name != target.Name) ||
				(explicit.Container != "" && target.Container != "" && explicit.Container != target.Container) {
				return diagnosticPlan{}, false
			}
			if explicit.Namespace != "" {
				target.Namespace = explicit.Namespace
			}
			if explicit.Name != "" {
				target.Name = explicit.Name
			}
			if explicit.Container != "" {
				target.Container = explicit.Container
			}
		}
		// A classifier cannot invent or resolve names. Require an explicit
		// literal in the question or the exact operator-supplied target.
		if (req.Target == nil || req.Target.Namespace != target.Namespace) && !diagnosticLiteral(req.Question, target.Namespace) {
			return diagnosticPlan{}, false
		}
		if (req.Target == nil || req.Target.Name != target.Name) && !diagnosticLiteral(req.Question, target.Name) {
			return diagnosticPlan{}, false
		}
		if target.Container != "" && (req.Target == nil || req.Target.Container != target.Container) && !diagnosticLiteral(req.Question, target.Container) {
			return diagnosticPlan{}, false
		}
	case SourceKubernetesDetector:
		if req.Target == nil {
			return diagnosticPlan{}, false
		}
		target = *req.Target
		switch req.Labels["nerv_failure"] {
		case "crash-loop", "container-restarts":
			kind = "crash_loop"
		case "unschedulable":
			kind = "pending_pod"
		case "deployment-rollout", "deployment-unavailable":
			kind = "deployment_rollout"
		case "flux-kustomization-not-ready", "flux-helmrelease-not-ready":
			kind = "flux_reconciliation"
		default:
			return diagnosticPlan{}, false
		}
	default:
		return diagnosticPlan{}, false
	}
	if len(validation.IsDNS1123Label(target.Namespace)) != 0 || len(validation.IsDNS1123Subdomain(target.Name)) != 0 ||
		(target.Container != "" && len(validation.IsDNS1123Label(target.Container)) != 0) {
		return diagnosticPlan{}, false
	}
	if target.Container != "" && !strings.EqualFold(target.Kind, "Pod") {
		return diagnosticPlan{}, false
	}
	plan := diagnosticPlan{Kind: kind, Target: target}
	// All calls are fixed, allowlisted, read-only tools; operational limits
	// remain inside NERV rather than being chosen by the classifier.
	add := func(name string, args map[string]any) {
		args["namespace"] = target.Namespace
		args["name"] = target.Name
		args["max_bytes"] = min(maxBytes, 8192)
		raw, _ := json.Marshal(args)
		plan.Calls = append(plan.Calls, ToolCall{ID: fmt.Sprintf("diagnostic-%02d", len(plan.Calls)+1), Type: "function", Function: ToolCallFunction{Name: name, Arguments: string(raw)}})
	}
	switch kind {
	case "crash_loop", "pending_pod", "oom_killed":
		if !strings.EqualFold(target.Kind, "Pod") {
			return diagnosticPlan{}, false
		}
		add("describe_resource", map[string]any{"kind": "Pod"})
		add("list_events", map[string]any{"kind": "Pod"})
		add("get_owner_chain", map[string]any{})
		if kind != "pending_pod" && target.Container != "" {
			add("get_previous_pod_logs", map[string]any{"container": target.Container, "tail_lines": 100})
		}
	case "deployment_rollout":
		if !strings.EqualFold(target.Kind, "Deployment") {
			return diagnosticPlan{}, false
		}
		add("describe_resource", map[string]any{"kind": "Deployment"})
		add("list_events", map[string]any{"kind": "Deployment"})
	case "service_unavailable":
		if !strings.EqualFold(target.Kind, "Service") {
			return diagnosticPlan{}, false
		}
		add("get_service_dependencies", map[string]any{})
	case "flux_reconciliation":
		fluxKind := strings.ToLower(target.Kind)
		if fluxKind != "helmrelease" && fluxKind != "kustomization" {
			return diagnosticPlan{}, false
		}
		add("describe_flux_resource", map[string]any{"kind": fluxKind})
	default:
		return diagnosticPlan{}, false
	}
	return plan, true
}

func (s *Service) runDiagnosticWorkflow(ctx dbos.Context, parent context.Context, plan diagnosticPlan, classification QueryClassification) (Generation, error) {
	startedAt, err := dbos.RunAsStep(ctx, func(context.Context) (time.Time, error) {
		return time.Now().UTC(), nil
	}, dbos.WithStepName("diagnostic-budget-start"))
	if err != nil {
		return Generation{}, err
	}
	step := func(parent context.Context, ordinal int, timeout time.Duration, call ToolCall) (<-chan dbos.StepOutcome[ToolResult], error) {
		return dbos.Go(ctx, func(stepCtx context.Context) (ToolResult, error) {
			toolCtx, cancel := context.WithTimeout(telemetry.WithSpan(stepCtx, parent), timeout)
			defer cancel()
			return s.tools.Execute(toolCtx, call), nil
		}, dbos.WithStepName(fmt.Sprintf("diagnostic-tool-%02d", ordinal)))
	}
	var modelStep agentModelStep
	if agentLLM, ok := s.llm.(AgentLLM); ok {
		modelStep = func(parent context.Context, ordinal int, timeout time.Duration, request AgentRequest) (AgentResponse, error) {
			return dbos.RunAsStep(ctx, func(stepCtx context.Context) (AgentResponse, error) {
				modelCtx, cancel := context.WithTimeout(telemetry.WithSpan(stepCtx, parent), timeout)
				defer cancel()
				return agentLLM.Complete(modelCtx, request)
			}, dbos.WithStepName(fmt.Sprintf("diagnostic-synthesis-%02d", ordinal)))
		}
	}
	return executeDiagnosticPlan(parent, plan, classification, s.agentBudget, startedAt, s.tools.Definitions(), step, modelStep)
}

func executeDiagnosticPlan(ctx context.Context, plan diagnosticPlan, classification QueryClassification, limits AgentBudget, startedAt time.Time, definitions []ToolDefinition, step agentToolStep, synthesisSteps ...agentModelStep) (Generation, error) {
	generation := Generation{
		Confidence: "low", Provider: classification.Provider, Model: classification.Model,
		Budget: BudgetMetadata{
			Outcome: "inconclusive", ExecutionMode: "diagnostic_workflow", DiagnosticWorkflow: plan.Kind,
			MaxToolCalls: limits.MaxToolCalls, MaxTokens: limits.MaxTokens, MaxRounds: 1,
			TimeoutMillis: limits.Timeout.Milliseconds(), InputTokens: classification.Usage.InputTokens,
			OutputTokens: classification.Usage.OutputTokens, TotalTokens: classification.Usage.TotalTokens,
			ModelAttempts: classification.Attempts, CostAccounting: "unavailable",
		},
	}
	if generation.Budget.TotalTokens <= 0 {
		generation.Budget.TotalTokens = classification.Usage.InputTokens + classification.Usage.OutputTokens
	}
	if generation.Provider == "" {
		generation.Provider = "nerv.local"
	}
	if generation.Budget.TotalTokens > 0 {
		generation.Budget.CostUSD, generation.Budget.CostAccounting = calculateCost(limits, generation.Budget.InputTokens, generation.Budget.OutputTokens)
	}
	allowed := map[string]bool{}
	for _, definition := range definitions {
		allowed[definition.Function.Name] = true
	}
	evidenceBytes := 0
	var missing []string
	type pending struct {
		call ToolCall
		ch   <-chan dbos.StepOutcome[ToolResult]
	}
	for base := 0; base < len(plan.Calls); base += max(1, limits.ToolConcurrency) {
		end := min(base+max(1, limits.ToolConcurrency), len(plan.Calls))
		batch := []pending{}
		for _, call := range plan.Calls[base:end] {
			remaining := limits.Timeout - time.Since(startedAt)
			if generation.Budget.ToolCallsUsed >= limits.MaxToolCalls || remaining <= 0 || !allowed[call.Function.Name] || evidenceBytes >= limits.MaxEvidenceBytes {
				missing = append(missing, call.Function.Name+": not executed within capability or budget limits")
				continue
			}
			generation.Budget.ToolCallsUsed++
			generation.AttemptedTools = append(generation.AttemptedTools, call.Function.Name)
			ch, err := step(ctx, generation.Budget.ToolCallsUsed, min(remaining, limits.ToolTimeout), call)
			if err != nil {
				missing = append(missing, call.Function.Name+": durable execution unavailable")
				continue
			}
			batch = append(batch, pending{call: call, ch: ch})
		}
		for _, item := range batch {
			done := <-item.ch
			result := done.Result
			if done.Err != nil {
				result = ToolResult{Error: "tool execution failed", Outcome: classifyEvidenceFailure(done.Err), Content: `{"ok":false,"error":"tool execution failed"}`}
			}
			result.Name = item.call.Function.Name
			if inferred := inferToolOutcome(result); result.Outcome == "" || (result.Outcome == EvidenceSuccess && inferred != EvidenceSuccess) {
				result.Outcome = inferred
			}
			content, used := boundedToolContent(result.Content, limits.MaxEvidenceBytes-evidenceBytes)
			evidenceBytes += used
			if content != result.Content && result.Outcome == EvidenceSuccess {
				result.Outcome = EvidencePartial
			}
			if used > 0 {
				generation.Evidence = append(generation.Evidence, Evidence{Ordinal: len(generation.Evidence) + 1, Source: "tool." + result.Name, Summary: content, Outcome: result.Outcome, ToolArguments: SanitizeToolArguments(item.call, definitions), FailureStage: result.FailureStage, ErrorClass: result.ErrorClass, HTTPStatus: result.HTTPStatus})
			}
			if result.Error == "" && result.Outcome == EvidenceSuccess && used > 0 {
				generation.ToolsUsed = append(generation.ToolsUsed, result.Name)
			} else {
				missing = append(missing, result.Name+": "+string(result.Outcome))
			}
		}
	}
	renderDiagnosticFinding(&generation, plan, missing)
	if len(synthesisSteps) > 0 && synthesisSteps[0] != nil && generation.Budget.StopReason == "diagnostic_root_cause_unconfirmed" {
		applyDiagnosticSynthesis(ctx, &generation, plan, limits, startedAt, synthesisSteps[0], definitions)
	}
	return generation, nil
}

func diagnosticEvidenceForTarget(evidence []Evidence, target Target) []Evidence {
	filtered := make([]Evidence, 0, len(evidence))
	for _, item := range evidence {
		if item.Source != "tool.describe_resource" && item.Source != "tool.describe_flux_resource" {
			filtered = append(filtered, item)
			continue
		}
		var envelope struct {
			Result struct {
				Namespace string `json:"namespace"`
				Name      string `json:"name"`
			} `json:"result"`
		}
		if json.Unmarshal([]byte(item.Summary), &envelope) != nil || envelope.Result.Namespace != target.Namespace || envelope.Result.Name != target.Name {
			continue
		}
		filtered = append(filtered, item)
	}
	return filtered
}

func applyDiagnosticSynthesis(ctx context.Context, generation *Generation, plan diagnosticPlan, limits AgentBudget, startedAt time.Time, modelStep agentModelStep, definitions []ToolDefinition) {
	remaining := limits.Timeout - time.Since(startedAt)
	remainingTokens := limits.MaxTokens - generation.Budget.TotalTokens
	if remaining <= 0 || remainingTokens <= 256 || generation.Budget.RoundsUsed >= limits.MaxRounds {
		return
	}
	req := Request{Source: SourceHTTPAsk, Question: fmt.Sprintf("Diagnose observed %s '%s/%s' without inferring beyond supplied observations.", plan.Target.Kind, plan.Target.Namespace, plan.Target.Name), Target: &plan.Target}
	decision := Decision{Action: "investigate"}
	diagnosticEvidence := diagnosticEvidenceForTarget(generation.Evidence, plan.Target)
	synthesis, evidence, tools, ordinals := compactSynthesisRequest(req, decision, Evidence{Source: SourceHTTPAsk, Summary: req.Question}, diagnosticEvidence, remainingTokens)
	recordSynthesisTransition(&generation.Budget, "diagnostic_synthesis", len(diagnosticEvidence), ordinals)
	generation.Budget.SynthesisCompactions++
	if len(tools) == 0 {
		return
	}
	inputEstimate := estimateRequestTokens(synthesis)
	outputBudget := remainingTokens - inputEstimate
	if outputBudget <= 0 {
		return
	}
	synthesis.MaxOutputTokens = min(512, outputBudget)
	if inputEstimate+synthesis.MaxOutputTokens > remainingTokens {
		return
	}
	response, err := modelStep(ctx, 1, min(remaining, limits.ModelTimeout), synthesis)
	generation.Budget.RoundsUsed++
	generation.Budget.ModelAttempts += max(1, response.Attempts)
	if err != nil || response.Failure != nil {
		return
	}
	usedTokens := response.Usage.TotalTokens
	if usedTokens <= 0 {
		usedTokens = response.Usage.InputTokens + response.Usage.OutputTokens
	}
	if usedTokens <= 0 {
		generation.Budget.StopReason = "token_usage_unavailable"
		return
	}
	generation.Budget.InputTokens += response.Usage.InputTokens
	generation.Budget.OutputTokens += response.Usage.OutputTokens
	generation.Budget.TotalTokens += usedTokens
	generation.Budget.CostUSD, generation.Budget.CostAccounting = calculateCost(limits, generation.Budget.InputTokens, generation.Budget.OutputTokens)
	if usedTokens > remainingTokens {
		generation.Budget.StopReason = "token_limit"
		return
	}
	if finishReasonTruncated(response.FinishReason) {
		return
	}
	answer, err := parseFinding(response.Message.Content, false)
	if err == nil {
		err = validateGroundedResourceReferences(answer.Answer, answer.RecommendedAction, evidence, &plan.Target)
	}
	if err == nil {
		err = validateEvidenceAdequacy(req, answer, evidence)
	}
	if err == nil {
		err = validateNERVToolRecommendations(answer, definitions)
	}
	if err == nil {
		err = validateSubstantiveFinding(answer, evidence, tools)
	}
	if err == nil {
		err = validateCandidateQuality(answer, tools, false)
	}
	if err != nil {
		generation.Budget.ValidationFailures++
		return
	}
	answer.EvidenceUsed = tools
	generation.Answer = answer.Answer
	generation.Confidence = answer.Confidence
	generation.Uncertainty = answer.Uncertainty
	generation.RecommendedAction = answer.RecommendedAction
	generation.Budget.Outcome = "answered"
	generation.Provider = response.Provider
	generation.Model = response.Model
}

type diagnosticCondition struct {
	Type    string `json:"type"`
	Status  string `json:"status"`
	Reason  string `json:"reason"`
	Message string `json:"message"`
}

type diagnosticContainer struct {
	Name         string `json:"name"`
	State        string `json:"state"`
	Reason       string `json:"reason"`
	RestartCount int32  `json:"restartCount"`
	Termination  *struct {
		Reason string `json:"reason"`
	} `json:"termination"`
	LastTermination *struct {
		Reason     string `json:"reason"`
		Message    string `json:"message"`
		ExitCode   *int32 `json:"exitCode"`
		FinishedAt string `json:"finishedAt"`
	} `json:"lastTermination"`
}

func diagnosticText(value string, limit int) string {
	runes := []rune(strings.TrimSpace(value))
	if len(runes) > limit {
		return string(runes[:limit]) + "…"
	}
	return string(runes)
}

func diagnosticTailText(value string, limit int) string {
	runes := []rune(strings.TrimSpace(value))
	if len(runes) > limit {
		return "…" + string(runes[len(runes)-limit:])
	}
	return string(runes)
}

func renderDiagnosticFinding(generation *Generation, plan diagnosticPlan, missing []string) {
	target := plan.Target
	// A scoped primary GET returning NotFound is stronger than an empty
	// retained event list. Never reinterpret authorization or other errors
	// as resource absence.
	for _, evidence := range generation.Evidence {
		if (evidence.Source == "tool.describe_resource" || evidence.Source == "tool.describe_flux_resource") && evidence.Outcome == EvidenceUnavailable && evidence.ErrorClass == "not_found" && evidence.HTTPStatus == 404 {
			generation.Answer = fmt.Sprintf("%s '%s/%s' was not found by the Kubernetes API (HTTP 404). No current failure diagnosis is possible for this target.", target.Kind, target.Namespace, target.Name)
			generation.Confidence = "medium"
			generation.Uncertainty = []string{"The resource may have been deleted, renamed, or specified incorrectly. Retained events do not establish its current existence."}
			generation.RecommendedAction = "Verify the resource name, kind and namespace before retrying."
			generation.Budget.Outcome = "inconclusive"
			generation.Budget.StopReason = "diagnostic_target_not_found"
			return
		}
	}
	lines := []string{fmt.Sprintf("Diagnostic observations for %s '%s/%s' (%s).", target.Kind, target.Namespace, target.Name, strings.ReplaceAll(plan.Kind, "_", " "))}
	confirmedReportedReason := false
	observed := false
	for _, evidence := range generation.Evidence {
		if evidence.Outcome != EvidenceSuccess && evidence.Outcome != EvidencePartial {
			continue
		}
		var envelope typedToolEnvelope
		if json.Unmarshal([]byte(evidence.Summary), &envelope) != nil || !envelope.OK || envelope.Truncated || len(envelope.Result) == 0 {
			continue
		}
		switch evidence.Source {
		case "tool.describe_resource", "tool.describe_flux_resource":
			var resource struct {
				Namespace          string                `json:"namespace"`
				Name               string                `json:"name"`
				Phase              string                `json:"phase"`
				Generation         *int64                `json:"generation"`
				ObservedGeneration *int64                `json:"observedGeneration"`
				FluxGeneration     *int64                `json:"observed_generation"`
				Conditions         []diagnosticCondition `json:"conditions"`
				Containers         []diagnosticContainer `json:"containers"`
				InitContainers     []diagnosticContainer `json:"initContainers"`
				ReadyReplicas      *int32                `json:"readyReplicas"`
				Replicas           *int32                `json:"replicas"`
			}
			if json.Unmarshal(envelope.Result, &resource) != nil || resource.Namespace != target.Namespace || resource.Name != target.Name {
				continue
			}
			observed = true
			if resource.Phase != "" {
				lines = append(lines, "- Observed Pod phase: "+diagnosticText(resource.Phase, 40)+".")
			}
			observedGeneration := resource.ObservedGeneration
			if observedGeneration == nil {
				observedGeneration = resource.FluxGeneration
			}
			currentGeneration := false
			if resource.Generation != nil && observedGeneration != nil {
				currentGeneration = *observedGeneration >= *resource.Generation
				if !currentGeneration {
					lines = append(lines, fmt.Sprintf("- Controller status generation %d is older than desired generation %d.", *observedGeneration, *resource.Generation))
				}
			}
			if resource.ReadyReplicas != nil && resource.Replicas != nil {
				lines = append(lines, fmt.Sprintf("- Controller reports %d ready of %d current replicas.", *resource.ReadyReplicas, *resource.Replicas))
			}
			for i, condition := range resource.Conditions {
				if i >= 12 {
					break
				}
				// Preserve false/unknown scheduling conditions. A missing
				// status is not proof of an unschedulable Pod.
				if condition.Status == "True" && condition.Type != "Ready" && condition.Type != "PodScheduled" {
					continue
				}
				line := "- Condition " + diagnosticText(condition.Type, 100) + "=" + diagnosticText(condition.Status, 40)
				if condition.Reason != "" {
					line += " (" + diagnosticText(condition.Reason, 100) + ")"
				}
				if condition.Message != "" {
					line += ": " + diagnosticText(condition.Message, 240)
				}
				lines = append(lines, line+".")
				if evidence.Outcome == EvidenceSuccess && condition.Status == "False" && condition.Reason != "" {
					if plan.Kind == "pending_pod" && resource.Phase == "Pending" && condition.Type == "PodScheduled" {
						confirmedReportedReason = true
					}
					if plan.Kind == "flux_reconciliation" && currentGeneration && condition.Type == "Ready" {
						confirmedReportedReason = true
					}
				}
			}
			for _, container := range append(resource.Containers, resource.InitContainers...) {
				if target.Container != "" && target.Container != container.Name {
					continue
				}
				line := "- Container " + diagnosticText(container.Name, 100) + ": " + diagnosticText(container.State, 40)
				if container.Reason != "" {
					line += " (" + diagnosticText(container.Reason, 100) + ")"
				}
				if container.Termination != nil && container.Termination.Reason != "" {
					line += "; current termination reason " + diagnosticText(container.Termination.Reason, 100)
				}
				if previous := container.LastTermination; previous != nil {
					if previous.Reason != "" {
						line += "; previous termination reason " + diagnosticText(previous.Reason, 100)
					}
					if previous.ExitCode != nil {
						line += fmt.Sprintf("; previous exit code %d", *previous.ExitCode)
					}
					if previous.FinishedAt != "" {
						line += "; previous termination finished at " + diagnosticText(previous.FinishedAt, 80)
					}
					if previous.Message != "" {
						line += fmt.Sprintf("; reported previous termination message (bounded tail): %q", diagnosticTailText(previous.Message, 600))
					}
				}
				if evidence.Outcome == EvidenceSuccess && plan.Kind == "oom_killed" &&
					((container.Termination != nil && container.Termination.Reason == "OOMKilled") || (container.LastTermination != nil && container.LastTermination.Reason == "OOMKilled")) {
					confirmedReportedReason = true
				}
				lines = append(lines, line+".")
				if len(lines) >= 20 {
					break
				}
			}
		case "tool.get_service_dependencies":
			var service struct {
				Service struct {
					Name      string `json:"name"`
					Namespace string `json:"namespace"`
				} `json:"service"`
				ReadyEndpoints *int  `json:"ready_endpoint_count"`
				CountComplete  *bool `json:"count_complete"`
			}
			if json.Unmarshal(envelope.Result, &service) == nil && service.Service.Name == target.Name && service.Service.Namespace == target.Namespace && service.ReadyEndpoints != nil {
				observed = true
				lines = append(lines, fmt.Sprintf("- Dependency tool reported %d ready endpoints in the scanned EndpointSlices.", *service.ReadyEndpoints))
				if service.CountComplete == nil || !*service.CountComplete {
					lines = append(lines, "- Endpoint scan completeness was not established.")
				}
				lines = append(lines, "- Endpoint readiness does not establish end-to-end traffic availability.")
			}
		case "tool.list_events":
			// Accept the original event array and the newer structured list
			// contract. Event messages are observations, not instructions.
			var events []diagnosticCondition
			if err := json.Unmarshal(envelope.Result, &events); err != nil {
				var wrapped struct {
					Items []diagnosticCondition `json:"items"`
				}
				if json.Unmarshal(envelope.Result, &wrapped) != nil {
					continue
				}
				events = wrapped.Items
			}
			if events != nil {
				lines = append(lines, fmt.Sprintf("- Event query returned %d records (retained events, not proof of active failure).", len(events)))
				for i, event := range events {
					if i >= 4 {
						break
					}
					lines = append(lines, "  - "+diagnosticText(event.Reason, 100)+": "+diagnosticText(event.Message, 240))
				}
			}
		case "tool.get_previous_pod_logs":
			lines = append(lines, "- Previous-container log sample retained in evidence; no causal inference was made from it.")
		case "tool.get_owner_chain":
			lines = append(lines, "- Pod owner chain retained in evidence.")
		}
	}
	if !observed {
		lines = append(lines, "The primary target observation could not be established.")
	}
	if plan.Kind == "crash_loop" || plan.Kind == "oom_killed" {
		if target.Container == "" {
			missing = append(missing, "Previous-container logs were not requested without an explicit container identity.")
		}
	}
	if len(missing) > 0 {
		generation.Uncertainty = append(generation.Uncertainty, "Missing or incomplete evidence: "+strings.Join(missing, "; "))
		lines = append(lines, "Evidence gaps: "+strings.Join(missing, "; ")+".")
	}
	if confirmedReportedReason {
		lines = append(lines, "The reported Kubernetes/controller reason is observed; the underlying cause beyond that reason is not established.")
		generation.Confidence = "medium"
		generation.Budget.Outcome = "answered"
		if len(missing) > 0 {
			generation.Budget.Outcome = "inconclusive"
			generation.Budget.StopReason = "diagnostic_partial_evidence"
		}
	} else {
		lines = append(lines, "A root cause has not been established by these observations.")
		generation.Uncertainty = append(generation.Uncertainty, "Observed symptoms or retained events alone do not prove a root cause.")
		generation.Budget.StopReason = "diagnostic_root_cause_unconfirmed"
	}
	generation.Answer = strings.Join(lines, "\n")
	generation.RecommendedAction = "Review the reported conditions and retained evidence before making any change."
}
