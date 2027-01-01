package remediation

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/mvaldes14/nerv/internal/investigation"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

const candidate = `{"decision":"propose","confidence":"high","target_id":"checkout","desired_replicas":4,"evidence_ordinals":[7],"rationale":"Sustained CPU saturation","risk":{"level":"medium","detail":"Higher cost"}}`

type reviewStub struct {
	detail     investigation.Investigation
	output     string
	messages   []investigation.AgentMessage
	repository string
	repoErr    error
}

func (a *reviewStub) Get(context.Context, string) (investigation.Investigation, error) {
	return a.detail, nil
}
func (a *reviewStub) CompleteReview(_ context.Context, messages []investigation.AgentMessage) (investigation.AgentResponse, error) {
	a.messages = messages
	return investigation.AgentResponse{Message: investigation.AgentMessage{Content: a.output}, FinishReason: "stop"}, nil
}
func (a *reviewStub) ReviewTargets(_ context.Context, repo string, targets []Target) ([]TargetSnapshot, error) {
	a.repository = repo
	return []TargetSnapshot{{Target: targets[0], Replicas: 2, Revision: "abc123"}}, a.repoErr
}
func setupReview(t *testing.T, live int32) (*Service, *reviewStub, *fakeStore, *fakeExecutor) {
	t.Helper()
	store, executor := &fakeStore{}, &fakeExecutor{}
	svc, err := NewService(testConfig(), store, executor)
	if err != nil {
		t.Fatal(err)
	}
	stub := &reviewStub{output: candidate, detail: investigation.Investigation{
		Incident: investigation.IncidentSummary{ID: "inc", Status: "completed", Question: "Why is checkout slow?"},
		Finding:  &investigation.Finding{Answer: "CPU saturation", Confidence: "high", ToolsUsed: []string{"get_resource_utilization"}},
		Evidence: []investigation.Evidence{{Ordinal: 0, Source: "operator", Summary: "untrusted trigger"}, {Ordinal: 7, Source: "tool.get_resource_utilization", Summary: `{"ok":true,"result":{"workloads":[{"kind":"Deployment","namespace":"apps","name":"checkout","cpu_millicores":{"request_utilization_pct":180}}]}}`}},
	}}
	cluster := fake.NewSimpleClientset(&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "checkout", Namespace: "apps"}, Spec: appsv1.DeploymentSpec{Replicas: &live}})
	svc.ConfigureReview(stub, stub, cluster)
	return svc, stub, store, executor
}
func TestReviewDraftsOnlyPendingGitOpsProposal(t *testing.T) {
	s, a, store, executor := setupReview(t, 2)
	result, err := s.Review(t.Context(), "inc")
	if err != nil {
		t.Fatal(err)
	}
	p := result.Proposal
	if p == nil || p.Status != StatusPending || p.IncidentID != "inc" || p.TargetID != "checkout" || p.ExpectedState.Replicas != 2 || p.DesiredChange.Replicas != 4 || !strings.Contains(p.Rationale, "abc123") || !strings.Contains(p.RenderedDiff, "+  replicas: 4") || len(store.ordinals) != 1 || store.ordinals[0] != 7 {
		t.Fatalf("unexpected draft: %+v", p)
	}
	if executor.request.ProposalID != "" || store.status != "" {
		t.Fatal("review executed or approved a proposal")
	}
	if a.repository != testConfig().Repository || len(a.messages) != 2 || a.messages[0].Role != "system" || !strings.Contains(a.messages[1].Content, "abc123") || !strings.Contains(a.messages[1].Content, "CPU saturation") || strings.Contains(a.messages[1].Content, "untrusted trigger") {
		t.Fatalf("unexpected review input: %+v", a.messages)
	}
}
func TestCanceledReviewSkipsWorkloadRead(t *testing.T) {
	s, _, store, _ := setupReview(t, 2)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := s.draftReview(ctx, "inc", candidate, []TargetSnapshot{{Target: testConfig().Targets[0], Replicas: 2, Revision: "abc123"}}, map[string]map[int]bool{"checkout": {7: true}})
	if !errors.Is(err, context.Canceled) || len(s.reviewer.cluster.(*fake.Clientset).Actions()) != 0 || store.created.IncidentID != "" {
		t.Fatalf("expected canceled review without Kubernetes or proposal writes; err=%v", err)
	}
}

func TestReviewScopeMatchesNativeEvidence(t *testing.T) {
	target := testConfig().Targets[0]
	for _, tc := range []struct{ tool, body string }{
		{"describe_resource", `{"name":"checkout","namespace":"apps"}`},
		{"list_workloads", `{"items":[{"kind":"Deployment","resource":{"name":"checkout","namespace":"apps"}}]}`},
		{"rank_resource_usage", `{"items":[{"kind":"Deployment","name":"checkout","namespace":"apps"}]}`},
	} {
		e := investigation.Evidence{Ordinal: 1, Source: "tool." + tc.tool, Summary: `{"ok":true,"result":` + tc.body + `}`, ToolArguments: []byte(`{"kind":"Deployment","name":"checkout","namespace":"apps"}`)}
		detail := investigation.Investigation{Finding: &investigation.Finding{ToolsUsed: []string{tc.tool}}, Evidence: []investigation.Evidence{e}}
		selected, _, allowed := reviewScope([]Target{target}, detail)
		if len(selected) != 1 || !allowed[target.ID][1] {
			t.Errorf("%s: missing evidence", tc.tool)
		}
	}
}

func TestReviewFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name    string
		modify  func(*reviewStub)
		live    int32
		wantErr bool
	}{
		{"abstain", func(a *reviewStub) { a.output = `{"decision":"abstain","reason":"Not a scaling issue"}` }, 2, false},
		{"drift", func(*reviewStub) {}, 3, false},
		{"low confidence", func(a *reviewStub) { a.output = strings.Replace(candidate, "high", "low", 1) }, 2, false},
		{"zero", func(a *reviewStub) { a.output = strings.Replace(candidate, ":4", ":0", 1) }, 2, false},
		{"noop", func(a *reviewStub) { a.output = strings.Replace(candidate, ":4", ":2", 1) }, 2, true},
		{"wrong evidence", func(a *reviewStub) { a.output = strings.Replace(candidate, "[7]", "[0]", 1) }, 2, true},
		{"wrong target", func(a *reviewStub) { a.output = strings.Replace(candidate, "checkout", "admin", 1) }, 2, true},
		{"injected path", func(a *reviewStub) { a.output = `{"path":"other.yaml",` + candidate[1:] }, 2, true},
		{"trailing JSON", func(a *reviewStub) { a.output += `{}` }, 2, true},
		{"missing finding", func(a *reviewStub) { a.detail.Finding = nil }, 2, true},
		{"running", func(a *reviewStub) { a.detail.Incident.Status = "running" }, 2, true},
		{"unverified", func(a *reviewStub) { a.detail.Finding.ToolsUsed = nil }, 2, true},
		{"unrelated", func(a *reviewStub) {
			a.detail.Evidence[1].Summary = strings.Replace(a.detail.Evidence[1].Summary, "apps", "other", 1)
		}, 2, false},
		{"failed result", func(a *reviewStub) {
			a.detail.Evidence[1].Summary = strings.Replace(a.detail.Evidence[1].Summary, "true", "false", 1)
		}, 2, false},
		{"repository failure", func(a *reviewStub) { a.repoErr = errors.New("sensitive") }, 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, a, store, _ := setupReview(t, tc.live)
			tc.modify(a)
			result, err := s.Review(t.Context(), "inc")
			if (err != nil) != tc.wantErr || result.Proposal != nil || store.created.IncidentID != "" || (err == nil && result.Reason == "") || (err != nil && strings.Contains(err.Error(), "sensitive")) {
				t.Fatalf("result=%+v err=%v", result, err)
			}
			if (tc.name == "unrelated" || tc.name == "failed result") && (a.repository != "" || len(a.messages) != 0) {
				t.Fatal("called GitHub or model without matching evidence")
			}
		})
	}
}
