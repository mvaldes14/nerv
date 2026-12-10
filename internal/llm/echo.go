package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/mvaldes14/nerv/internal/investigation"
)

type EchoProvider struct {
	provider string
	model    string
}

func NewEchoProvider(provider, model string) EchoProvider {
	if provider == "" {
		provider = "echo"
	}
	if model == "" {
		model = "echo-v0"
	}
	return EchoProvider{provider: provider, model: model}
}

func (p EchoProvider) Complete(ctx context.Context, request investigation.AgentRequest) (investigation.AgentResponse, error) {
	select {
	case <-ctx.Done():
		return investigation.AgentResponse{}, ctx.Err()
	default:
	}
	answer := map[string]any{
		"answer":             "Echo provider is a development stub; no Kubernetes investigation was performed.",
		"confidence":         "unknown",
		"uncertainty":        []string{"Replace echo provider with a tool-calling LLM provider for live investigation."},
		"recommended_action": "Configure an Agent Gateway-backed LLM provider.",
	}
	content, err := json.Marshal(answer)
	if err != nil {
		return investigation.AgentResponse{}, err
	}
	return investigation.AgentResponse{Message: investigation.AgentMessage{Role: "assistant", Content: string(content)}, Provider: p.provider, Model: p.model, Attempts: 1, Usage: investigation.TokenUsage{TotalTokens: 1}}, nil
}

func (p EchoProvider) Generate(ctx context.Context, prompt string, evidence []investigation.Evidence) (string, string, string, error) {
	select {
	case <-ctx.Done():
		return "", p.provider, p.model, ctx.Err()
	default:
	}

	summaries := make([]string, 0, len(evidence))
	for _, item := range evidence {
		summaries = append(summaries, fmt.Sprintf("%s: %s", item.Source, item.Summary))
	}

	answer := "NERV scaffold response. Replace the echo provider with a real LLM adapter and MCP-backed observability tools."
	if len(summaries) > 0 {
		answer += " Evidence collected: " + strings.Join(summaries, "; ") + "."
	}
	_ = prompt
	return answer, p.provider, p.model, nil
}
