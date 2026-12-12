package api

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

func (r investigationExport) markdown() string {
	var b strings.Builder
	b.WriteString("# Investigation export\n\n")
	if r.Partial {
		b.WriteString("> **Partial results — this investigation did not complete with a final finding.** Only persisted results are included.\n\n")
	}
	fmt.Fprintf(&b, "- Investigation ID: %s\n- Status: %s\n- Source: %s\n- Created (UTC): %s\n- Completed (UTC): %s\n",
		markdownInline(r.ID), markdownInline(r.Status), markdownInline(r.Source), markdownTime(&r.CreatedAt), markdownTime(r.CompletedAt))
	if t := r.Target; t != nil {
		fmt.Fprintf(&b, "- Workload target: %s\n", markdownInline(strings.Join(nonempty(t.Namespace, t.Kind, t.Name, t.Container), " / ")))
	} else {
		b.WriteString("- Workload target: Not recorded\n")
	}
	b.WriteString("\n## Original question\n\n")
	markdownQuote(&b, r.Question)
	if r.AIFinding != nil && r.AIFinding.Origin == "policy" {
		b.WriteString("## Policy outcome (not an AI finding)\n\n")
	} else {
		b.WriteString("## AI findings\n\n")
	}
	if f := r.AIFinding; f == nil {
		b.WriteString("No finding recorded.\n\n")
	} else {
		fmt.Fprintf(&b, "- Confidence: %s\n", markdownInline(f.Confidence))
		if f.PolicyAction != "" {
			fmt.Fprintf(&b, "- Policy action: %s\n", markdownInline(f.PolicyAction))
		}
		b.WriteString("\n### Conclusion\n\n")
		markdownQuote(&b, f.Conclusion)
		b.WriteString("### Uncertainties and limitations\n\n")
		if len(f.Uncertainty) == 0 {
			b.WriteString("None recorded.\n\n")
		}
		for _, item := range f.Uncertainty {
			markdownQuote(&b, item)
		}
		b.WriteString("### Recommended action\n\n")
		markdownQuote(&b, f.RecommendedAction)
	}
	b.WriteString("## Evidence and sources\n\n")
	if len(r.Evidence) == 0 {
		b.WriteString("No evidence recorded.\n\n")
	}
	for _, item := range r.Evidence {
		fmt.Fprintf(&b, "### Evidence %d\n\n- Source: %s\n", item.Ordinal, markdownInline(item.Source))
		for _, field := range []struct{ label, value string }{
			{"Outcome", string(item.Outcome)}, {"Scope", item.Scope}, {"Failure stage", item.FailureStage}, {"Error class", item.ErrorClass},
		} {
			if field.value != "" {
				fmt.Fprintf(&b, "- %s: %s\n", field.label, markdownInline(field.value))
			}
		}
		if item.HTTPStatus != 0 {
			fmt.Fprintf(&b, "- HTTP status: %d\n", item.HTTPStatus)
		}
		b.WriteString("\n")
		markdownFence(&b, item.Summary, "text")
		if len(item.ToolArguments) > 0 {
			b.WriteString("Tool arguments:\n\n")
			markdownFence(&b, string(item.ToolArguments), "json")
		}
	}
	b.WriteString("## Model and execution metadata\n\n")
	fmt.Fprintf(&b, "- Workflow ID: %s\n- Finding created (UTC): %s\n- Provider: %s\n- Model: %s\n- Tools used: %s\n",
		markdownInline(r.Execution.WorkflowID), markdownTime(r.Execution.FindingAt), markdownInline(r.Execution.Provider),
		markdownInline(r.Execution.Model), markdownInline(strings.Join(r.Execution.ToolsUsed, ", ")))
	if len(r.Execution.AttemptedTools) > 0 {
		fmt.Fprintf(&b, "- Tools attempted: %s\n", markdownInline(strings.Join(r.Execution.AttemptedTools, ", ")))
	}
	b.WriteString("\n")
	if len(r.Execution.Budget) != 0 {
		// Indent the persisted counters and limitations for inspection in editors.
		var budget json.RawMessage = r.Execution.Budget
		pretty, _ := json.MarshalIndent(budget, "", "  ")
		markdownFence(&b, string(pretty), "json")
	}
	b.WriteString("## Operator-authored notes\n\n")
	if len(r.OperatorNotes) == 0 {
		b.WriteString("No operator notes recorded.\n")
	}
	for n, note := range r.OperatorNotes {
		fmt.Fprintf(&b, "### Note %d\n\n- Note ID: %s\n- Created (UTC): %s\n", n+1, markdownInline(note.ID), markdownTime(&note.CreatedAt))
		if note.EditedAt != nil {
			fmt.Fprintf(&b, "- Edited (UTC): %s\n", markdownTime(note.EditedAt))
		}
		b.WriteString("\n")
		// Treat note markup as text in shared exports; it may contain embeds.
		markdownQuote(&b, note.Markdown)
	}
	return b.String()
}

func nonempty(values ...string) []string {
	out := values[:0]
	for _, value := range values {
		if value != "" {
			out = append(out, value)
		}
	}
	return out
}

func markdownTime(value *time.Time) string {
	if value == nil || value.IsZero() {
		return "Not recorded"
	}
	return value.Format(time.RFC3339Nano)
}

func markdownInline(value string) string {
	if strings.TrimSpace(value) == "" {
		return "Not recorded"
	}
	var b strings.Builder
	for _, c := range value {
		switch {
		case c < ' ' || c == 127:
			b.WriteByte(' ')
		case strings.ContainsRune("\\`*_{}[]()#+-.!<>|~$&:@", c):
			b.WriteByte('\\')
			b.WriteRune(c)
		default:
			b.WriteRune(c)
		}
	}
	return b.String()
}

var markdownNewlines = strings.NewReplacer("\r\n", "\n", "\r", "\n")

func markdownQuote(b *strings.Builder, value string) {
	for _, line := range strings.Split(markdownNewlines.Replace(value), "\n") {
		// Blank quoted lines preserve paragraph boundaries in CommonMark.
		if strings.TrimSpace(line) == "" && value != "" {
			b.WriteString(">\n")
		} else {
			fmt.Fprintf(b, "> %s\n", markdownInline(line))
		}
	}
	b.WriteByte('\n')
}

func markdownFence(b *strings.Builder, value, language string) {
	// Choose a fence too long for any backtick run in the untrusted content.
	longest, run := 2, 0
	for _, c := range value {
		if c == '`' {
			run++
			longest = max(longest, run)
		} else {
			run = 0
		}
	}
	fence := strings.Repeat("`", longest+1)
	fmt.Fprintf(b, "%s%s\n%s\n%s\n\n", fence, language, markdownNewlines.Replace(value), fence)
}
