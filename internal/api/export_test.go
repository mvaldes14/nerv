package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mvaldes14/nerv/internal/investigation"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/renderer/html"
	"go.yaml.in/yaml/v3"
)

type exportReadService struct {
	// Only Get is supported: calls to any mutation or generation would fail.
	investigationService
	detail investigation.Investigation
	err    error
	reads  int
}

func (s *exportReadService) Get(context.Context, string) (investigation.Investigation, error) {
	s.reads++
	return s.detail, s.err
}

func exportRequest(h http.Handler, format, auth string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, "/investigations/inc-123/export?format="+format, nil)
	if auth != "" {
		r.Header.Set("Authorization", "Bearer "+auth)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func exportFixture() investigation.Investigation {
	start := time.Date(2026, 12, 12, 23, 0, 0, 0, time.FixedZone("UTC-4", -4*3600))
	finish := start.Add(time.Minute)
	return investigation.Investigation{
		Incident: investigation.IncidentSummary{
			ID: "inc-123", WorkflowID: "workflow-123", Source: "http.ask", Question: "Why did checkout restart?",
			Status: "completed", CreatedAt: start, UpdatedAt: finish,
			Target: &investigation.Target{Namespace: "apps", Kind: "deployment", Name: "checkout", Container: "api"},
			Labels: map[string]string{"arbitrary": "private-label"}, Annotations: map[string]string{"arbitrary": "private-annotation"},
		},
		Finding: &investigation.Finding{
			Answer: "Checkout hit its memory limit.", Confidence: "high", Uncertainty: []string{"Historical metrics unavailable."},
			RecommendedAction: "Review memory limits.", Provider: "gateway", Model: "example-model", CreatedAt: finish,
			ToolsUsed: []string{"get_pods"}, Budget: investigation.BudgetMetadata{TotalTokens: 100},
		},
		Evidence: []investigation.Evidence{
			{Source: "http.ask", Summary: "Why did checkout restart?"},
			{Ordinal: 1, Source: "tool.get_pods", Summary: `{"status":"OOMKilled"}`, ToolArguments: json.RawMessage(`{"namespace":"apps"}`)},
		},
		PersistedBudget: json.RawMessage(`{"total_tokens":100}`),
		Notes:           []investigation.Note{{ID: "note-1", Markdown: "Operator confirmed the restart.", CreatedAt: finish, EditedAt: &finish}},
		Notifications:   []investigation.NotificationAttempt{{Error: "private-notification"}},
	}
}

func TestInvestigationExportAuthAndErrors(t *testing.T) {
	s := &exportReadService{detail: exportFixture()}
	h := NewHandler(Dependencies{Service: s, AuthToken: "shared-auth-secret"})
	for _, format := range []string{"markdown", "json"} {
		for _, auth := range []string{"", "wrong"} {
			w := exportRequest(h, format, auth)
			if w.Code != http.StatusUnauthorized || s.reads != 0 || w.Header().Get("Content-Disposition") != "" {
				t.Fatalf("unauthenticated %s: %d, reads=%d", format, w.Code, s.reads)
			}
		}
	}
	if w := exportRequest(h, "html", "shared-auth-secret"); w.Code != http.StatusBadRequest || s.reads != 0 {
		t.Fatalf("invalid format: %d, reads=%d", w.Code, s.reads)
	}
	s.err = investigation.ErrInvestigationNotFound
	if w := exportRequest(h, "json", "shared-auth-secret"); w.Code != http.StatusNotFound {
		t.Fatalf("missing record: %d", w.Code)
	}
	s.err = errors.New("private database diagnostics")
	if w := exportRequest(h, "json", "shared-auth-secret"); w.Code != http.StatusInternalServerError || strings.Contains(w.Body.String(), "private") {
		t.Fatalf("unexpected error response: %d %s", w.Code, w.Body)
	}
}

func TestInvestigationExportFormatsAreDeterministicAndReadOnly(t *testing.T) {
	s := &exportReadService{detail: exportFixture()}
	before, _ := json.Marshal(s.detail)
	h := NewHandler(Dependencies{Service: s})
	for format, ext := range map[string]string{"markdown": "md", "json": "json"} {
		w := exportRequest(h, format, "")
		again := exportRequest(h, format, "")
		if w.Code != http.StatusOK || w.Body.String() != again.Body.String() || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("unexpected %s response: %d %v %s", format, w.Code, w.Header(), w.Body)
		}
		media, params, err := mime.ParseMediaType(w.Header().Get("Content-Disposition"))
		if err != nil || media != "attachment" || params["filename"] != "investigation-2026-12-13-inc-123."+ext {
			t.Fatalf("unexpected attachment: %v %v %v", media, params, err)
		}
		if format == "json" {
			var report investigationExport
			if err := json.Unmarshal(w.Body.Bytes(), &report); err != nil {
				t.Fatal(err)
			}
			if report.ID != "inc-123" || report.Question != s.detail.Incident.Question || report.Status != "completed" || report.Partial ||
				report.Target == nil || *report.Target != *s.detail.Incident.Target || report.CompletedAt == nil || report.CompletedAt.Format(time.RFC3339) != "2026-12-13T03:01:00Z" ||
				report.AIFinding == nil || report.AIFinding.Conclusion != s.detail.Finding.Answer || report.AIFinding.Confidence != "high" ||
				len(report.AIFinding.Uncertainty) != 1 || report.AIFinding.RecommendedAction != s.detail.Finding.RecommendedAction ||
				len(report.Evidence) != 2 || report.Evidence[0].Ordinal != 0 || report.Evidence[1].Ordinal != 1 || report.Evidence[1].Source != "tool.get_pods" || report.Evidence[1].Summary != s.detail.Evidence[1].Summary ||
				report.Execution.Model != "example-model" || report.Execution.Provider != "gateway" || len(report.Execution.ToolsUsed) != 1 ||
				len(report.OperatorNotes) != 1 || report.OperatorNotes[0].Markdown != s.detail.Notes[0].Markdown || report.OperatorNotes[0].EditedAt == nil {
				t.Fatalf("unexpected report: %s", w.Body)
			}
		} else {
			var rendered bytes.Buffer
			if err := goldmark.Convert(w.Body.Bytes(), &rendered); err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{"Original question", "Why did checkout restart?", "AI findings", "Checkout hit its memory limit.", "high", "Uncertainties and limitations", "Historical metrics unavailable.", "Recommended action", "Review memory limits.", "Evidence and sources", "tool.get_pods", "OOMKilled", "Model and execution metadata", "get_pods", "example-model", "Operator-authored notes", "Operator confirmed the restart."} {
				if !strings.Contains(rendered.String(), want) {
					t.Errorf("rendered Markdown missing %q: %s", want, rendered.String())
				}
			}
		}
	}
	after, _ := json.Marshal(s.detail)
	if !bytes.Equal(before, after) || s.reads != 4 {
		t.Fatalf("export changed state or read unexpectedly (%d reads)", s.reads)
	}
}

func TestInvestigationExportPartial(t *testing.T) {
	for _, status := range []string{"running", "failed", "inconclusive", "completed"} {
		t.Run(status+" without finding", func(t *testing.T) {
			s := &exportReadService{detail: exportFixture()}
			s.detail.Incident.Status, s.detail.Finding = status, nil
			h := NewHandler(Dependencies{Service: s})
			var report investigationExport
			w := exportRequest(h, "json", "")
			if err := json.Unmarshal(w.Body.Bytes(), &report); err != nil || !report.Partial || report.Status != status ||
				report.AIFinding != nil || report.Execution.ToolsUsed != nil || len(report.Execution.Budget) != 0 ||
				len(report.Evidence) != 2 || (report.CompletedAt == nil) != (status == "running") {
				t.Fatalf("unexpected partial JSON: %v %s", err, w.Body)
			}
			if w := exportRequest(h, "markdown", ""); !strings.Contains(w.Body.String(), "Partial results") || !strings.Contains(w.Body.String(), "OOMKilled") {
				t.Fatalf("unexpected partial Markdown: %s", w.Body)
			}
		})
	}
}

func TestInvestigationExportInconclusiveRetainsFinding(t *testing.T) {
	s := &exportReadService{detail: exportFixture()}
	s.detail.Incident.Status = "inconclusive"
	s.detail.PersistedBudget = json.RawMessage(`{"stop_reason":"insufficient_evidence"}`)
	w := exportRequest(NewHandler(Dependencies{Service: s}), "markdown", "")
	for _, want := range []string{"Partial results", "Checkout hit its memory limit", "insufficient_evidence"} {
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), want) {
			t.Fatalf("partial export missing %q: %d %s", want, w.Code, w.Body)
		}
	}
}

func TestInvestigationExportOmitsUnpersistedExecutionMetadata(t *testing.T) {
	s := &exportReadService{detail: exportFixture()}
	s.detail.Finding.AttemptedTools = []string{"nonpersisted-attempt"}
	s.detail.Finding.Budget.OutputTokens = 17 // Not present in the historical budget JSON.
	s.detail.PersistedBudget = json.RawMessage(`{"total_tokens":100,"rounds_used":0}`)
	s.detail.Evidence[1].Scope = "nonpersisted-scope"
	s.detail.Evidence[1].HTTPStatus = 502
	h := NewHandler(Dependencies{Service: s})
	for _, format := range []string{"json", "markdown"} {
		w := exportRequest(h, format, "")
		body := w.Body.String()
		if w.Code != http.StatusOK || !strings.Contains(body, `"total_tokens": 100`) || !strings.Contains(body, `"rounds_used": 0`) || !strings.Contains(strings.ReplaceAll(body, `\_`, "_"), "get_pods") {
			t.Fatalf("%s missing persisted execution metadata: %d %s", format, w.Code, body)
		}
		for _, unwanted := range []string{"attempted", "nonpersisted-", "output_tokens", "502"} {
			if strings.Contains(body, unwanted) {
				t.Errorf("%s exported unpersisted %q: %s", format, unwanted, body)
			}
		}
	}
	for _, absent := range []string{"", "{}", " null "} {
		s.detail.PersistedBudget = json.RawMessage(absent)
		w := exportRequest(h, "json", "")
		var report investigationExport
		if err := json.Unmarshal(w.Body.Bytes(), &report); err != nil || len(report.Execution.Budget) != 0 {
			t.Fatalf("absent stored budget %q should be omitted: %v %s", absent, err, w.Body)
		}
	}
}

func TestInvestigationExportRejectsInvalidPersistedBudget(t *testing.T) {
	s := &exportReadService{detail: exportFixture()}
	h := NewHandler(Dependencies{Service: s})
	for _, format := range []string{"json", "markdown"} {
		for _, bad := range []string{`{"secret":"private-budget-content"`, `["private-budget-content"]`} {
			s.detail.PersistedBudget = json.RawMessage(bad)
			w := exportRequest(h, format, "")
			if w.Code != http.StatusInternalServerError || w.Header().Get("Content-Disposition") != "" ||
				strings.Contains(w.Body.String(), "private-budget-content") {
				t.Errorf("invalid budget in %s: %d %v %s", format, w.Code, w.Header(), w.Body)
			}
		}
	}
}

func TestExportYAMLWithoutSensitiveValuesIsUnchanged(t *testing.T) {
	raw := "- name: 'DB_PASSWORD'   # No value provided\n- name: LOG_LEVEL\n  value: info"
	redact := newExportRedactor(nil)
	if got := redact.text(raw); got != raw {
		t.Fatalf("YAML without a sensitive value was rewritten: %q", got)
	}
}

func TestInvestigationExportRedactsNumericSecretsAndYAMLEnvValues(t *testing.T) {
	s := &exportReadService{detail: exportFixture()}
	s.detail.Evidence[0].Summary = `{"measurements":[58403726,42,584037260]}`
	s.detail.Evidence[0].ToolArguments = json.RawMessage(`{"limit":58403726}`)
	s.detail.Evidence[1].Summary = `- name: 'DB_PASSWORD'
  value: |-
    yaml-secret-part-one
    yaml-secret-part-two
- value: yaml-secret-reordered
  name: CLIENT_SECRET
- {name: API_KEY, value: yaml-secret-inline}
- name: AUTH_TOKEN
  valueFrom:
    secretKeyRef:
      name: yaml-secret-reference
      key: token
- name: LOG_LEVEL
  value: info`
	s.detail.Notes[0].Markdown = "Observed environment snippet\n\n```yaml\n- name: API_TOKEN\n  value: yaml-secret-fenced\n```"
	h := NewHandler(Dependencies{Service: s, AuthToken: "58403726"})
	for _, format := range []string{"json", "markdown"} {
		t.Run(format, func(t *testing.T) {
			w := exportRequest(h, format, "58403726")
			if w.Code != http.StatusOK {
				t.Fatalf("export: %d %s", w.Code, w.Body)
			}
			body := w.Body.String()
			if strings.Contains(strings.ReplaceAll(body, "584037260", ""), "58403726") || strings.Contains(body, "yaml-secret-") {
				t.Fatalf("credential leaked: %s", body)
			}
			for _, wanted := range []string{"REDACTED", "42", "584037260", "LOG_LEVEL", "info", "Observed environment snippet"} {
				if !strings.Contains(body, wanted) {
					t.Errorf("missing %q: %s", wanted, body)
				}
			}
		})
	}
}

func TestInvestigationExportScrubsMalformedAndEmbeddedYAML(t *testing.T) {
	cases := []struct {
		name, input string
		keep        []string
		asNote      bool
	}{
		{name: "truncated scalar", input: "- name: DB_PASSWORD\n  value: \"leaked-yaml-first\n    leaked-yaml-continuation"},
		{name: "bad indentation", input: "- name: DB_PASSWORD\n value: leaked-yaml-bad-indent"},
		{name: "truncated flow mapping", input: "- {name: DB_PASSWORD, value: leaked-yaml-flow"},
		{name: "truncated multiline flow mapping", input: "- {value: leaked-yaml-flow-first,\n   name: DB_PASSWORD"},
		{name: "unfenced snippet in prose", input: "Before the workload snippet.\n\n- value: leaked-yaml-reordered\n  name: CLIENT_SECRET\n- name: LOG_LEVEL\n  value: info\n\nAfter the workload snippet.", keep: []string{"Before the workload snippet", "LOG_LEVEL", "info", "After the workload snippet"}},
		{name: "malformed fenced snippet", input: "Before the fence.\n\n```yaml\n- name: API_TOKEN\n  value: \"leaked-yaml-fenced\n```\n\nAfter the fence.", keep: []string{"Before the fence", "After the fence"}, asNote: true},
		{name: "truncated fence", input: "Before the fence.\n\n~~~yaml\n- name: API_TOKEN\n  value: \"leaked-yaml-unclosed", keep: []string{"Before the fence"}, asNote: true},
	}
	for _, tc := range cases {
		for _, format := range []string{"markdown", "json"} {
			t.Run(tc.name+"/"+format, func(t *testing.T) {
				s := &exportReadService{detail: exportFixture()}
				if tc.asNote {
					s.detail.Notes[0].Markdown = tc.input
				} else {
					s.detail.Evidence[1].Summary = tc.input
				}
				w := exportRequest(NewHandler(Dependencies{Service: s}), format, "")
				body := w.Body.String()
				if w.Code != http.StatusOK || strings.Contains(body, "leaked-yaml-") || !strings.Contains(body, "REDACTED") {
					t.Fatalf("export failed to scrub sensitive YAML: %d %s", w.Code, body)
				}
				for _, safe := range tc.keep {
					if !strings.Contains(body, safe) {
						t.Errorf("ordinary content %q was lost: %s", safe, body)
					}
				}
			})
		}
	}
}

func TestExportNonSensitiveMalformedYAMLIsUnchanged(t *testing.T) {
	redact := newExportRedactor(nil)
	for _, raw := range []string{
		"Check the application configuration.\n\n- name: LOG_LEVEL\n  value: \"info\n\nContinue the investigation.",
		"```yaml\n- name: LOG_LEVEL\n  value: \"info\n```",
	} {
		if got := redact.text(raw); got != raw {
			t.Errorf("non-sensitive text was rewritten: %q", got)
		}
	}
}

func TestInvestigationMarkdownFrontmatter(t *testing.T) {
	for _, partial := range []bool{false, true} {
		s := &exportReadService{detail: exportFixture()}
		if partial {
			s.detail.Incident.Status = "running"
			s.detail.Incident.Target = nil
			s.detail.Finding = nil
		}
		w := exportRequest(NewHandler(Dependencies{Service: s}), "markdown", "")
		body, hasFrontmatter := strings.CutPrefix(w.Body.String(), "---\n")
		propertiesYAML, body, closed := strings.Cut(body, "\n---\n")
		if w.Code != http.StatusOK || !hasFrontmatter || !closed || !strings.HasPrefix(body, "\n# Investigation export\n") {
			t.Fatalf("expected YAML frontmatter and Markdown body: %d %s", w.Code, w.Body)
		}
		var properties map[string]any
		if err := yaml.Unmarshal([]byte(propertiesYAML), &properties); err != nil {
			t.Fatalf("invalid frontmatter: %v\n%s", err, propertiesYAML)
		}
		want := map[string]any{
			"name": "NERV investigation inc-123", "type": "investigation", "investigation_id": "inc-123",
			"status": s.detail.Incident.Status, "source": "http.ask", "partial": partial, "created_at": "2026-12-13T03:00:00Z",
		}
		if !partial {
			want["completed_at"] = "2026-12-13T03:01:00Z"
			want["target_namespace"], want["target_kind"], want["target_name"], want["target_container"] = "apps", "deployment", "checkout", "api"
			want["finding_origin"], want["confidence"] = "ai", "high"
		}
		if len(properties) != len(want) {
			t.Errorf("unexpected properties: %v", properties)
		}
		for key, value := range want {
			if properties[key] != value {
				t.Errorf("frontmatter %s = %v, want %v", key, properties[key], value)
			}
		}
	}
}

func TestInvestigationMarkdownFrontmatterStringRoundTrip(t *testing.T) {
	value := `C:\vault\nerv\ "report" \u005b https://www.example.com/a [ref] dev@example.com` + "\n---\nextra: not a property"
	report := investigationExport{ID: value}
	raw, ok := strings.CutPrefix(report.markdown(), "---\n")
	propertiesYAML, _, closed := strings.Cut(raw, "\n---\n")
	if !ok || !closed {
		t.Fatalf("missing frontmatter: %s", raw)
	}
	var properties map[string]any
	if err := yaml.Unmarshal([]byte(propertiesYAML), &properties); err != nil {
		t.Fatalf("invalid YAML: %v", err)
	}
	if properties["investigation_id"] != value || properties["name"] != "NERV investigation "+value {
		t.Fatalf("metadata did not round-trip: %#v", properties)
	}
	if _, exists := properties["extra"]; exists {
		t.Fatalf("value introduced an extra YAML property: %#v", properties)
	}
}

func TestMarkdownInlineOrderedListMarkerBoundaries(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{`2`, `2`}, {`2)`, `2\)`}, {`2) item`, `2\) item`}, {`2.item`, `2.item`},
		{`2)word`, `2)word`}, {`v1.2.3)`, `v1.2.3)`}, {`1. item`, `1\. item`},
		{`123456789) item`, `123456789\) item`}, {`1234567890) item`, `1234567890) item`},
	} {
		if got := markdownInline(tc.input); got != tc.want {
			t.Errorf("markdownInline(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}
}

func TestInvestigationMarkdownKeepsPunctuationReadable(t *testing.T) {
	s := &exportReadService{detail: exportFixture()}
	s.detail.Finding.Answer = "Run cilium-dbg status --all-health (node-1). Then check v1.2.3!\n" +
		"--all-health works on its own, too.\n" +
		"\n# Not a heading\n\n- Not a list\n\n1. Not a list\n\n2) Not a list\n\nNot a heading either\n===\n\n---\n\nwww.example.com"
	w := exportRequest(NewHandler(Dependencies{Service: s}), "markdown", "")
	if w.Code != http.StatusOK {
		t.Fatalf("export failed: %d %s", w.Code, w.Body)
	}
	for _, want := range []string{
		"> Run cilium-dbg status --all-health (node-1). Then check v1.2.3!",
		"> --all-health works on its own, too.",
		`> \# Not a heading`, `> \- Not a list`, `> 1\. Not a list`, `> 2\) Not a list`, `> \===`, `> \---`,
	} {
		if !strings.Contains(w.Body.String(), want) {
			t.Errorf("missing %q in export: %s", want, w.Body)
		}
	}
	_, body, _ := strings.Cut(w.Body.String(), "\n---\n")
	var rendered bytes.Buffer
	md := goldmark.New(goldmark.WithExtensions(extension.GFM), goldmark.WithRendererOptions(html.WithUnsafe()))
	if err := md.Convert([]byte(body), &rendered); err != nil {
		t.Fatal(err)
	}
	for _, unwanted := range []string{"<h1>Not a heading", "<li>Not a list", "<hr", "<a href="} {
		if strings.Contains(rendered.String(), unwanted) {
			t.Errorf("export rendered unexpected markup %q: %s", unwanted, rendered.String())
		}
	}
}

func TestInvestigationExportRedactsSecretsAndKeepsMarkupInert(t *testing.T) {
	s := &exportReadService{detail: exportFixture()}
	s.detail.Incident.ID = "../../inc-123\r\nX-Injected: bad"
	s.detail.Incident.Question += " shared-auth-secret"
	s.detail.Incident.Target.Container = "private-config-value"
	s.detail.Incident.Target.Name = "checkout\n---\nextra: <img src=https://remote.example/leak> www.example.com ![[embed]]"
	s.detail.Finding.Answer += "\n<img src=https://remote.example/leak>\n![bad](https://remote.example/leak)\nhttps://remote.example/leak"
	s.detail.PersistedBudget = json.RawMessage(`{"last_validation_error":"failed: Bearer leaked-bearer-value"}`)
	s.detail.Finding.Uncertainty = []string{"postgres://dbuser:leaked-dsn-password@pg/db?secret=leaked-query"}
	s.detail.Finding.RecommendedAction = "password: leaked-finding-password"
	s.detail.Evidence[0].Summary = "Authorization: Basic leaked-basic-value=\nretained result\n-----BEGIN PRIVATE KEY-----\nleaked-pem-key\n-----END PRIVATE KEY-----"
	s.detail.Evidence[0].ToolArguments = json.RawMessage(`{"nested":[{"access_token":"leaked-tool-token"}]}`)
	s.detail.Evidence[1].Summary = `{"status":"OOMKilled","headers":{"Opaque":"leaked-header"},"nested":{"apiKey":"leaked-api-key"},"config":"leaked-config","decoded":"provider-raw-secret"}`
	s.detail.Evidence = append(s.detail.Evidence,
		investigation.Evidence{Ordinal: 2, Source: "tool.logs", Summary: "```\r\n<img src=https://remote.example/leak>\r\n````"},
		investigation.Evidence{Ordinal: 3, Source: "tool.logs", Summary: `{"status":"leaked-duplicate-value","status":"ready"}`},
		investigation.Evidence{Ordinal: 4, Source: "tool.logs", Summary: "kind: ConfigMap\ndata:\n  address: leaked-private-config"},
		investigation.Evidence{Ordinal: 5, Source: "tool.logs", Summary: `[{"name":"DB_PASSWORD","value":"leaked-kube-password"}]`},
	)
	s.detail.Notes[0].Markdown = "Operator confirmed the restart.\n![[external-embed]]\nSet-Cookie: leaked-cookie-value"
	h := NewHandler(Dependencies{Service: s, AuthToken: "shared-auth-secret", ExportPrivateValues: []string{"private-config-value", "provider-raw-secret"}})
	for _, format := range []string{"markdown", "json"} {
		w := exportRequest(h, format, "shared-auth-secret")
		if w.Code != http.StatusOK {
			t.Fatalf("export failed: %d %s", w.Code, w.Body)
		}
		for _, unwanted := range []string{"shared-auth-secret", "private-config-value", "provider-raw-secret", "private-label", "private-annotation", "private-notification", "leaked-", "dbuser"} {
			if strings.Contains(w.Body.String(), unwanted) {
				t.Errorf("%s leaked %q: %s", format, unwanted, w.Body)
			}
		}
		for _, wanted := range []string{"retained result", "OOMKilled", "Operator confirmed", "REDACTED"} {
			if !strings.Contains(w.Body.String(), wanted) {
				t.Errorf("%s lost %q: %s", format, wanted, w.Body)
			}
		}
		_, params, err := mime.ParseMediaType(w.Header().Get("Content-Disposition"))
		if err != nil || !strings.HasPrefix(params["filename"], "investigation-2026-12-13-inc-123") || strings.ContainsAny(params["filename"], "/\\\r\n:") || w.Header().Get("X-Injected") != "" {
			t.Fatalf("unsafe filename: %v %v", params, err)
		}
		if format == "markdown" {
			// Even a renderer configured to allow raw HTML must not interpret persisted content as markup.
			var rendered bytes.Buffer
			md := goldmark.New(goldmark.WithExtensions(extension.GFM), goldmark.WithRendererOptions(html.WithUnsafe()))
			if err := md.Convert(w.Body.Bytes(), &rendered); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(rendered.String(), "<img") || strings.Contains(rendered.String(), "<a href=") || !strings.Contains(rendered.String(), "&lt;img") {
				t.Fatalf("untrusted Markdown was rendered as active markup: %s", rendered.String())
			}
		}
	}
}
