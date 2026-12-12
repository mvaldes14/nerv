package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/mvaldes14/nerv/internal/investigation"
)

// Export is an allowlisted projection, not a dump of API detail, requests,
// notification errors, workflow inputs, or runtime configuration.
type investigationExport struct {
	ID            string                `json:"investigation_id"`
	Question      string                `json:"question"`
	Target        *investigation.Target `json:"target"`
	Source        string                `json:"source"`
	CreatedAt     time.Time             `json:"created_at"`
	CompletedAt   *time.Time            `json:"completed_at"`
	Status        string                `json:"status"`
	Partial       bool                  `json:"partial"`
	AIFinding     *exportFinding        `json:"ai_finding"`
	Evidence      []exportEvidence      `json:"evidence"`
	Execution     exportExecution       `json:"execution"`
	OperatorNotes []investigation.Note  `json:"operator_notes"`
}

type exportFinding struct {
	Origin            string   `json:"origin"`
	Conclusion        string   `json:"conclusion"`
	Confidence        string   `json:"confidence"`
	Uncertainty       []string `json:"uncertainties_and_limitations"`
	RecommendedAction string   `json:"recommended_action"`
	PolicyAction      string   `json:"policy_action,omitempty"`
}

type exportEvidence struct {
	Ordinal       int             `json:"ordinal"`
	Source        string          `json:"source"`
	Summary       string          `json:"summary"`
	Outcome       string          `json:"outcome,omitempty"`
	ToolArguments json.RawMessage `json:"tool_arguments,omitempty"`
	Scope         string          `json:"scope,omitempty"`
	FailureStage  string          `json:"failure_stage,omitempty"`
	ErrorClass    string          `json:"error_class,omitempty"`
	HTTPStatus    int             `json:"http_status,omitempty"`
}

type exportExecution struct {
	WorkflowID     string          `json:"workflow_id"`
	FindingAt      *time.Time      `json:"finding_created_at,omitempty"`
	Provider       string          `json:"provider,omitempty"`
	Model          string          `json:"model,omitempty"`
	ToolsUsed      []string        `json:"tools_used"`
	AttemptedTools []string        `json:"attempted_tools,omitempty"`
	Budget         json.RawMessage `json:"budget,omitempty"`
}

func (h *Handler) exportInvestigation(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	format := r.URL.Query().Get("format")
	var contentType, extension string
	switch format {
	case "markdown":
		contentType, extension = "text/markdown; charset=utf-8", "md"
	case "json":
		contentType, extension = "application/json", "json"
	default:
		writeError(w, http.StatusBadRequest, "format must be markdown or json")
		return
	}
	detail, err := h.service.Get(r.Context(), r.PathValue("id"))
	if errors.Is(err, investigation.ErrInvestigationNotFound) {
		writeError(w, http.StatusNotFound, "investigation not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not read investigation")
		return
	}
	report, err := makeInvestigationExport(detail, h.exportRedactor)
	var body []byte
	if err == nil {
		if format == "markdown" {
			body = []byte(report.markdown())
		} else {
			body, err = json.MarshalIndent(report, "", "  ")
			body = append(body, '\n')
		}
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not format investigation")
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": report.filename(extension)}))
	_, _ = w.Write(body)
}

func makeInvestigationExport(detail investigation.Investigation, redact exportRedactor) (investigationExport, error) {
	i := detail.Incident
	out := investigationExport{
		ID: redact.text(i.ID), Question: redact.text(i.Question), Source: redact.text(i.Source),
		CreatedAt: i.CreatedAt.UTC(), Status: redact.text(i.Status),
		Partial:       i.Status != "completed" || detail.Finding == nil,
		Evidence:      make([]exportEvidence, 0, len(detail.Evidence)),
		OperatorNotes: make([]investigation.Note, 0, len(detail.Notes)),
		Execution:     exportExecution{WorkflowID: redact.text(i.WorkflowID), ToolsUsed: []string{}},
	}
	switch i.Status {
	case "completed", "inconclusive", "failed", "cancelled":
		// Terminal incidents record the status transition in updated_at.
		out.CompletedAt = exportTime(i.UpdatedAt)
	}
	if t := i.Target; t != nil {
		out.Target = &investigation.Target{Namespace: redact.text(t.Namespace), Kind: redact.text(t.Kind), Name: redact.text(t.Name), Container: redact.text(t.Container)}
	}
	if f := detail.Finding; f != nil {
		out.AIFinding = &exportFinding{
			Origin:     "ai",
			Conclusion: redact.text(f.Answer), Confidence: redact.text(f.Confidence),
			Uncertainty: redact.list(f.Uncertainty), RecommendedAction: redact.text(f.RecommendedAction),
			PolicyAction: redact.text(f.Decision.Action),
		}
		if f.Decision.Action == "suppress" {
			out.AIFinding.Origin = "policy"
		}
		out.Execution.FindingAt = exportTime(f.CreatedAt)
		out.Execution.Provider, out.Execution.Model = redact.text(f.Provider), redact.text(f.Model)
		out.Execution.ToolsUsed = redact.list(f.ToolsUsed)
		out.Execution.AttemptedTools = redact.list(f.AttemptedTools)
		budget, err := json.Marshal(f.Budget)
		if err != nil {
			return investigationExport{}, err
		}
		if safe, _ := redact.structured(budget); safe != nil {
			budget = safe
		}
		out.Execution.Budget = budget
	}
	for _, item := range detail.Evidence {
		args := investigation.SanitizeGeneratedToolArguments(string(item.ToolArguments))
		if safe, ok := redact.structured(args); ok {
			args = safe
		}
		out.Evidence = append(out.Evidence, exportEvidence{
			Ordinal: item.Ordinal, Source: redact.text(item.Source), Summary: redact.text(item.Summary),
			Outcome: redact.text(string(item.Outcome)), ToolArguments: args, Scope: redact.text(item.Scope),
			FailureStage: redact.text(item.FailureStage), ErrorClass: redact.text(item.ErrorClass), HTTPStatus: item.HTTPStatus,
		})
	}
	for _, note := range detail.Notes {
		note.ID, note.Markdown = redact.text(note.ID), redact.text(note.Markdown)
		note.CreatedAt = note.CreatedAt.UTC()
		if note.EditedAt != nil {
			note.EditedAt = exportTime(*note.EditedAt)
		}
		out.OperatorNotes = append(out.OperatorNotes, note)
	}
	return out, nil
}

func (r exportRedactor) list(values []string) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		out = append(out, r.text(value))
	}
	return out
}

func exportTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	t = t.UTC()
	return &t
}

var unsafeFilename = regexp.MustCompile(`[^a-zA-Z0-9_-]+`)

func (r investigationExport) filename(extension string) string {
	id := unsafeFilename.ReplaceAllString(r.ID, "-")
	id = strings.Trim(id[:min(len(id), 96)], "-")
	if id == "" {
		id = "unknown"
	}
	return fmt.Sprintf("investigation-%s-%s.%s", r.CreatedAt.Format(time.DateOnly), id, extension)
}
