package api

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Keep raw frontmatter inert in Markdown renderers that don't recognize YAML.
// JSON string quoting also handles YAML backslashes, quotes, and line breaks.
// The link escaper only adds YAML-compatible Unicode escapes; it must not
// double the backslashes already emitted by json.Marshal.
var frontmatterLinkEscaper = strings.NewReplacer("[", `\u005b`, "@", `\u0040`, "://", `\u003a//`, "www.", `www\u002e`)

func (r investigationExport) writeFrontmatter(b *strings.Builder) {
	// Only flat properties from the already-redacted export belong here.
	writeString := func(key, value string) {
		if value != "" {
			quoted, _ := json.Marshal(value) // A string always marshals.
			fmt.Fprintf(b, "%s: %s\n", key, frontmatterLinkEscaper.Replace(string(quoted)))
		}
	}
	b.WriteString("---\n")
	writeString("name", strings.TrimSpace("NERV investigation "+r.ID))
	writeString("type", "investigation")
	writeString("investigation_id", r.ID)
	writeString("status", r.Status)
	writeString("source", r.Source)
	fmt.Fprintf(b, "partial: %t\n", r.Partial)
	if !r.CreatedAt.IsZero() {
		writeString("created_at", markdownTime(&r.CreatedAt))
	}
	if r.CompletedAt != nil {
		writeString("completed_at", markdownTime(r.CompletedAt))
	}
	if t := r.Target; t != nil {
		writeString("target_namespace", t.Namespace)
		writeString("target_kind", t.Kind)
		writeString("target_name", t.Name)
		writeString("target_container", t.Container)
	}
	if f := r.AIFinding; f != nil {
		writeString("finding_origin", f.Origin)
		if f.Origin == "ai" {
			writeString("confidence", f.Confidence)
		}
	}
	b.WriteString("---\n\n")
}

func (r investigationExport) markdown() string {
	var b strings.Builder
	r.writeFrontmatter(&b)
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
		fmt.Fprintf(&b, "### Evidence %d\n\n- Source: %s\n\n", item.Ordinal, markdownInline(item.Source))
		markdownFence(&b, item.Summary, "text")
		if len(item.ToolArguments) > 0 {
			b.WriteString("Tool arguments:\n\n")
			markdownFence(&b, string(item.ToolArguments), "json")
		}
	}
	b.WriteString("## Model and execution metadata\n\n")
	tools := markdownInline(strings.Join(r.Execution.ToolsUsed, ", "))
	if r.Execution.ToolsUsed != nil && len(r.Execution.ToolsUsed) == 0 {
		tools = "None"
	}
	fmt.Fprintf(&b, "- Workflow ID: %s\n- Finding created (UTC): %s\n- Provider: %s\n- Model: %s\n- Tools used: %s\n",
		markdownInline(r.Execution.WorkflowID), markdownTime(r.Execution.FindingAt), markdownInline(r.Execution.Provider),
		markdownInline(r.Execution.Model), tools)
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
	value = strings.Map(func(c rune) rune {
		if c < ' ' || c == 127 {
			return ' '
		}
		return c
	}, value)
	blockMarker := markdownBlockMarker(value)
	var b strings.Builder
	for i, c := range value {
		if i == blockMarker || strings.ContainsRune("\\`*_[]<>|~$&@", c) ||
			(c == ':' && strings.HasPrefix(value[i:], "://")) ||
			(c == '.' && i >= 3 && strings.EqualFold(value[i-3:i], "www")) {
			b.WriteByte('\\')
		}
		b.WriteRune(c)
	}
	return b.String()
}

// Quotes have their own block parsing. Escape list, heading and rule markers
// only when they could start a block, rather than escaping command flags and
// prose punctuation throughout the line.
func markdownBlockMarker(value string) int {
	line := strings.TrimLeft(value, " ")
	if line == "" {
		return -1
	}
	start := len(value) - len(line)
	followedBySpaceOrEnd := func(offset int) bool {
		return offset == len(line) || (offset < len(line) && line[offset] == ' ')
	}
	switch line[0] {
	case '#':
		if followedBySpaceOrEnd(len(line) - len(strings.TrimLeft(line, "#"))) {
			return start
		}
	case '-':
		if followedBySpaceOrEnd(1) || strings.Trim(line, "- ") == "" {
			return start
		}
	case '+':
		if followedBySpaceOrEnd(1) {
			return start
		}
	case '=':
		if strings.TrimRight(strings.TrimLeft(line, "="), " ") == "" {
			return start
		}
	default:
		n := 0
		for n < len(line) && line[n] >= '0' && line[n] <= '9' {
			n++
		}
		// A bare number is not a marker. CommonMark requires a delimiter
		// followed by whitespace or the end of the line.
		if n > 0 && n <= 9 && n < len(line) && (line[n] == '.' || line[n] == ')') && followedBySpaceOrEnd(n+1) {
			return start + n
		}
	}
	return -1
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
