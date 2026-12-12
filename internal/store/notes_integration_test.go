package store

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/mvaldes14/nerv/internal/api"
	"github.com/mvaldes14/nerv/internal/investigation"
)

func TestInvestigationNotesPersistAndAreScoped(t *testing.T) {
	p := openIntegrationPostgres(t)
	ctx := context.Background()
	const incident = "note-investigation"
	const other = "other-investigation"
	h := api.NewHandler(api.Dependencies{Notes: p, AuthToken: "test-token"})
	request := func(method, incidentID, noteID, markdown string, expected int) investigation.Note {
		t.Helper()
		path := "/investigations/" + incidentID + "/notes"
		if noteID != "" {
			path += "/" + noteID
		}
		var body string
		if method != http.MethodDelete {
			encoded, err := json.Marshal(map[string]string{"markdown": markdown})
			if err != nil {
				t.Fatal(err)
			}
			body = string(encoded)
		}
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer test-token")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != expected {
			t.Fatalf("%s %s: got %d, want %d: %s", method, path, w.Code, expected, w.Body)
		}
		var note investigation.Note
		if w.Code == http.StatusOK || w.Code == http.StatusCreated {
			if err := json.Unmarshal(w.Body.Bytes(), &note); err != nil {
				t.Fatal(err)
			}
		}
		return note
	}
	createCompletedIncident(t, p, incident)
	createCompletedIncident(t, p, other)

	before, err := p.GetInvestigation(ctx, incident)
	if err != nil {
		t.Fatal(err)
	}
	first := request(http.MethodPost, incident, "", "**Operator observation**\n", http.StatusCreated)
	if first.ID == "" || first.CreatedAt.IsZero() || first.EditedAt != nil {
		t.Fatalf("create first: %+v", first)
	}
	second := request(http.MethodPost, incident, "", "Second note", http.StatusCreated)
	if second.ID == first.ID {
		t.Fatalf("create second: %+v", second)
	}
	request(http.MethodPost, "missing", "", "Note", http.StatusNotFound)
	request(http.MethodPut, other, first.ID, "Wrong investigation", http.StatusNotFound)
	request(http.MethodDelete, other, first.ID, "", http.StatusNotFound)

	updated := request(http.MethodPut, incident, first.ID, "## Updated observation\n", http.StatusOK)
	if updated.ID != first.ID || !updated.CreatedAt.Equal(first.CreatedAt) ||
		updated.EditedAt == nil || updated.EditedAt.Before(updated.CreatedAt) {
		t.Fatalf("update: %+v", updated)
	}

	// Reopen the database as application startup does; no in-memory state survives.
	p.Close()
	p, err = Open(ctx, os.Getenv("NERV_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	h = api.NewHandler(api.Dependencies{Notes: p, AuthToken: "test-token"})
	after, err := p.GetInvestigation(ctx, incident)
	if err != nil {
		t.Fatal(err)
	}
	if len(after.Notes) != 2 || after.Notes[0].ID != first.ID || after.Notes[0].Markdown != updated.Markdown ||
		after.Notes[0].EditedAt == nil || !after.Notes[0].EditedAt.Equal(*updated.EditedAt) ||
		after.Notes[1].ID != second.ID || after.Notes[1].Markdown != "Second note" || after.Notes[1].EditedAt != nil {
		t.Fatalf("notes after reopening: %+v", after.Notes)
	}
	if !reflect.DeepEqual(after.Finding, before.Finding) || !reflect.DeepEqual(after.Incident, before.Incident) {
		t.Fatal("note writes changed the AI finding or incident")
	}

	request(http.MethodDelete, incident, first.ID, "", http.StatusNoContent)
	request(http.MethodDelete, incident, first.ID, "", http.StatusNotFound)
	after, err = p.GetInvestigation(ctx, incident)
	if err != nil || len(after.Notes) != 1 || after.Notes[0].ID != second.ID {
		t.Fatalf("notes after delete: %+v, %v", after.Notes, err)
	}

	if _, err := p.pool.Exec(ctx, `DELETE FROM nerv.incidents WHERE id = $1`, incident); err != nil {
		t.Fatal(err)
	}
	if got := retentionCount(t, p, `SELECT count(*) FROM nerv.investigation_notes WHERE incident_id = $1`, incident); got != 0 {
		t.Fatalf("parent deletion left %d notes", got)
	}
}
