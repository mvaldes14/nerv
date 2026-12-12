package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mvaldes14/nerv/internal/investigation"
)

func TestRenderOperatorNoteSafely(t *testing.T) {
	markdown := "## Follow-up\n\n**Check** the `pod`.\n\n- item\n\n" +
		"[docs](https://example.org/guide?a=1&b=2) <https://example.org/>\n\n" +
		"[bad](javascript:evil) [encoded](jav&#x61;script:evil) <javascript:evil>\n\n" +
		"[data](data:text/html,evil) ![track](https://example.org/track)\n\n" +
		"<script>alert(1)</script>\n\nrun <img src=x onerror=alert(1)> now"
	rendered := renderNote(investigation.Note{Markdown: markdown})
	if rendered.Markdown != markdown {
		t.Fatal("rendering changed the original Markdown")
	}
	for _, want := range []string{"<h2>Follow-up</h2>", "<strong>Check</strong>", "<code>pod</code>", "<li>item</li>",
		`<a href="https://example.org/guide?a=1&amp;b=2">docs</a>`, `<a href="https://example.org/">`, "[image omitted]"} {
		if !strings.Contains(rendered.HTML, want) {
			t.Errorf("missing %q in %s", want, rendered.HTML)
		}
	}
	for _, forbidden := range []string{`href="javascript:`, `href="jav&amp;`, `href="data:`, "<script", "<img", "onerror=", "/track"} {
		if strings.Contains(rendered.HTML, forbidden) {
			t.Errorf("unsafe %q in %s", forbidden, rendered.HTML)
		}
	}
}

func TestInvestigationNotesInDetailAndExports(t *testing.T) {
	edited := time.Date(2026, 12, 12, 15, 30, 0, 0, time.UTC)
	detail := investigation.Investigation{
		Incident: investigation.IncidentSummary{ID: "existing", Status: "completed"},
		Finding:  &investigation.Finding{Answer: "Original conclusion"},
		Notes: []investigation.Note{
			{ID: "note-1", Markdown: "**Verify failover**", CreatedAt: edited.Add(-time.Hour), EditedAt: &edited},
			{ID: "note-2", Markdown: "Open a follow-up", CreatedAt: edited},
		},
	}
	h := NewHandler(Dependencies{Service: &fakeInvestigationService{detail: detail}})
	get := func(path string) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "/investigations/existing"+path, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s: got %d: %s", path, w.Code, w.Body)
		}
		return w
	}
	var view struct {
		Notes   []renderedNote        `json:"notes"`
		Finding investigation.Finding `json:"finding"`
	}
	if err := json.Unmarshal(get("").Body.Bytes(), &view); err != nil || len(view.Notes) != 2 ||
		!strings.Contains(view.Notes[0].HTML, "<strong>Verify failover</strong>") || view.Finding.Answer != detail.Finding.Answer {
		t.Fatalf("detail: %+v, %v", view, err)
	}
	var report investigationExport
	if err := json.Unmarshal(get("/export?format=json").Body.Bytes(), &report); err != nil || len(report.OperatorNotes) != 2 ||
		report.OperatorNotes[0].Markdown != detail.Notes[0].Markdown || report.OperatorNotes[0].EditedAt == nil ||
		!report.OperatorNotes[0].EditedAt.Equal(edited) || report.AIFinding == nil || report.AIFinding.Conclusion != detail.Finding.Answer {
		t.Fatalf("JSON export: %+v, %v", report, err)
	}
	markdown := get("/export?format=markdown").Body.String()
	for _, want := range []string{"## AI findings", "## Operator-authored notes", "Verify failover", "Open a follow", edited.Format(time.RFC3339)} {
		if !strings.Contains(markdown, want) {
			t.Errorf("Markdown export is missing %q", want)
		}
	}
}

type noteAPITestStore struct {
	creates int
}

func (s *noteAPITestStore) CreateNote(_ context.Context, id, markdown string) (investigation.Note, error) {
	s.creates++
	if id != "existing" {
		return investigation.Note{}, investigation.ErrNoteNotFound
	}
	return investigation.Note{ID: "note-1", Markdown: markdown, CreatedAt: time.Unix(100, 0).UTC()}, nil
}

func (s *noteAPITestStore) UpdateNote(_ context.Context, _, _, _ string) (investigation.Note, error) {
	return investigation.Note{}, investigation.ErrNoteNotFound
}

func (s *noteAPITestStore) DeleteNote(_ context.Context, _, _ string) error {
	return investigation.ErrNoteNotFound
}

func TestNotesAPIAuthAndValidation(t *testing.T) {
	store := &noteAPITestStore{}
	h := NewHandler(Dependencies{Notes: store, AuthToken: "note-api-test-token"})
	const path = "/investigations/existing/notes"
	for _, tt := range []struct {
		method, url, body string
		auth              bool
		status            int
	}{
		{"POST", path, `{"markdown":"note"}`, false, http.StatusUnauthorized},
		{"PUT", path + "/not-found", `{"markdown":"note"}`, false, http.StatusUnauthorized},
		{"DELETE", path + "/not-found", "", false, http.StatusUnauthorized},
		{"GET", "/investigations/existing", "", false, http.StatusUnauthorized},
		{"GET", "/investigations/existing/export?format=json", "", false, http.StatusUnauthorized},
		{"POST", path, `{"markdown":" \n "}`, true, http.StatusBadRequest},
		{"POST", path, `{"markdown":"\u0000"}`, true, http.StatusBadRequest},
		{"POST", path, `{"markdown":"` + strings.Repeat("x", investigation.MaxNoteBytes+1) + `"}`, true, http.StatusBadRequest},
		{"POST", path, `{"markdown":"note"}` + strings.Repeat(" ", 8*investigation.MaxNoteBytes), true, http.StatusBadRequest},
		{"POST", path, `{"markdown":"note","created_at":"overridden"}`, true, http.StatusBadRequest},
		{"POST", path, `{"markdown":"note"} {}`, true, http.StatusBadRequest},
		{"POST", "/investigations/missing/notes", `{"markdown":"note"}`, true, http.StatusNotFound},
		{"PUT", path + "/not-found", `{"markdown":"note"}`, true, http.StatusNotFound},
		{"DELETE", path + "/not-found", "", true, http.StatusNotFound},
		{"POST", path, `{"markdown":"**note**\n"}`, true, http.StatusCreated},
	} {
		req := httptest.NewRequest(tt.method, tt.url, strings.NewReader(tt.body))
		if tt.auth {
			req.Header.Set("Authorization", "Bearer note-api-test-token")
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != tt.status {
			t.Fatalf("%s %s: got %d, want %d: %s", tt.method, tt.url, w.Code, tt.status, w.Body)
		}
		if w.Code == http.StatusCreated {
			var note renderedNote
			if err := json.Unmarshal(w.Body.Bytes(), &note); err != nil || note.Markdown != "**note**\n" || note.HTML != "<p><strong>note</strong></p>\n" {
				t.Fatalf("created note response: %+v, %v", note, err)
			}
		}
	}
	if store.creates != 2 {
		t.Fatalf("unexpected calls to CreateNote: %d", store.creates)
	}
}
