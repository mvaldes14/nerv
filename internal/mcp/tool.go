package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"time"

	"github.com/mvaldes14/nerv/internal/investigation"
)

type executor struct {
	conn     *session
	timeout  time.Duration
	limit    int
	defs     []investigation.ToolDefinition
	names    map[string]bool
	rejected []toolRejection
}

func (e *executor) Definitions() []investigation.ToolDefinition { return e.defs }

// Execute receives an exact provider-local name and canonical, locally
// validated arguments from the registry. No protocol metadata is evidence.
func (e *executor) Execute(parent context.Context, call investigation.ToolCall) investigation.ToolResult {
	reply := investigation.ToolResult{CallID: call.ID, Name: call.Function.Name}
	fail := func(outcome investigation.EvidenceOutcome) investigation.ToolResult {
		reply.Outcome = outcome
		reply.Error = string(outcome)
		return reply
	}
	if !e.names[call.Function.Name] || e.conn.expired.Load() {
		return fail(investigation.EvidenceUnavailable)
	}
	ctx, cancel := context.WithTimeout(parent, e.timeout)
	defer cancel()
	raw, err := e.conn.post(ctx, "tools/call", map[string]any{
		"name":      call.Function.Name,
		"arguments": json.RawMessage(call.Function.Arguments),
	}, e.limit)
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fail(investigation.EvidenceTimeout)
	}
	if errors.Is(err, errExpired) || errors.Is(err, errLimit) || ctx.Err() != nil {
		return fail(investigation.EvidenceUnavailable)
	}
	if err != nil {
		return fail(investigation.EvidenceExecutionError)
	}
	var result struct {
		IsError bool `json:"isError"`
		Content []struct {
			Type string  `json:"type"`
			Text *string `json:"text"`
		} `json:"content"`
		Structured jsontext.Value `json:"structuredContent"`
	}
	if jsonv2.Unmarshal(raw, &result) != nil || result.IsError {
		return fail(investigation.EvidenceExecutionError)
	}
	observation := make(map[string]any, 2)
	var text []string
	for _, item := range result.Content {
		if item.Type != "text" || item.Text == nil {
			return fail(investigation.EvidenceExecutionError)
		}
		if *item.Text != "" {
			text = append(text, *item.Text)
		}
	}
	if len(text) > 0 {
		observation["text"] = text
	}
	if result.Structured != nil {
		var structured map[string]any
		d := json.NewDecoder(bytes.NewReader(result.Structured))
		d.UseNumber()
		if d.Decode(&structured) != nil || structured == nil {
			return fail(investigation.EvidenceExecutionError)
		}
		if len(structured) > 0 {
			observation["structured"] = structured
		}
	}
	if len(observation) == 0 {
		return fail(investigation.EvidenceExecutionError)
	}
	content, err := json.Marshal(observation)
	if err != nil || e.conn.containsCredential(content) {
		return fail(investigation.EvidenceExecutionError)
	}
	if len(content) > e.limit {
		return fail(investigation.EvidenceUnavailable)
	}
	reply.Content = string(content)
	reply.Outcome = investigation.EvidenceSuccess
	return reply
}
