package kubernetes

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/mvaldes14/nerv/internal/investigation"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestModelToolCallsUseServerDefaults(t *testing.T) {
	client := NewWithClient(fake.NewClientset(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "api", Namespace: "apps"}}))
	client.ConfigureAgentTools(4096, 100)
	result := client.Execute(context.Background(), investigation.ToolCall{ID: "default", Function: investigation.ToolCallFunction{Name: "describe_resource", Arguments: `{"namespace":"apps","kind":"Pod","name":"api"}`}})
	if result.Error != "" || len(result.Content) > 4096 || !strings.Contains(result.Content, `"name":"api"`) {
		t.Fatalf("server default failed: %+v", result)
	}
}

func TestFluxDetailsPreserveCountAtByteLimit(t *testing.T) {
	value := fluxListResult{MatchedCount: 2, ReturnedCount: 2, CountComplete: true, Items: []any{map[string]any{"name": "large", "message": strings.Repeat("x", 4096)}, map[string]any{"name": "second"}}}
	content, err := encodeFluxListOutput(value, 512)
	if err != nil {
		t.Fatal(err)
	}
	var output struct {
		Result fluxListResult `json:"result"`
	}
	if err := json.Unmarshal([]byte(content), &output); err != nil {
		t.Fatal(err)
	}
	if len(content) > 512 || !output.Result.CountComplete || !output.Result.Truncated || output.Result.MatchedCount != 2 || output.Result.ReturnedCount != 0 {
		t.Fatalf("lost count metadata: %s", content)
	}
}

func TestLogClippingPreservesUnicodeAndIdentity(t *testing.T) {
	args := logArgs{Namespace: "apps", Name: "api", Container: "app", TailLines: 100, MaxBytes: 256}
	content, err := encodeLogSample(args, true, strings.Repeat("猫😀", 500), false)
	if err != nil {
		t.Fatal(err)
	}
	var output struct {
		Result podLogSample `json:"result"`
	}
	if err := json.Unmarshal([]byte(content), &output); err != nil {
		t.Fatal(err)
	}
	got := output.Result
	if len(content) > args.MaxBytes || !got.Truncated || !got.Previous || got.Name != "api" || got.Text == "" || !utf8.ValidString(got.Text) || strings.ContainsRune(got.Text, '�') {
		t.Fatalf("invalid clipped logs: %s", content)
	}
}

func TestResourceEventsPreserveScopeAndCounts(t *testing.T) {
	client := NewWithClient(fake.NewClientset(
		&corev1.Event{ObjectMeta: metav1.ObjectMeta{Name: "one", Namespace: "apps"}, InvolvedObject: corev1.ObjectReference{Kind: "Pod", Name: "api"}, Message: strings.Repeat("x", 4096)},
		&corev1.Event{ObjectMeta: metav1.ObjectMeta{Name: "two", Namespace: "apps"}, InvolvedObject: corev1.ObjectReference{Kind: "Pod", Name: "other"}},
	))
	result := client.Execute(context.Background(), investigation.ToolCall{ID: "events", Function: investigation.ToolCallFunction{Name: "list_events", Arguments: `{"namespace":"apps","kind":"Pod","name":"api","max_bytes":512}`}})
	var output struct {
		Result resourceEventResult `json:"result"`
	}
	if result.Error != "" {
		t.Fatalf("events: %+v", result)
	}
	if err := json.Unmarshal([]byte(result.Content), &output); err != nil {
		t.Fatal(err)
	}
	if output.Result.MatchedCount != 1 || !output.Result.CountComplete || !output.Result.Truncated || output.Result.Name != "api" {
		t.Fatalf("lost scoped count: %s", result.Content)
	}
}


func TestMalformedBoundedEvidenceFailsClosed(t *testing.T) {
	for _, raw := range []string{"not-json", `{"ok":true,"result":null}`, `{"ok":true,"result":"`+strings.Repeat("x", 1000)+`"}`} {
		limit := 256
		if raw == `{"ok":true,"result":null}` {
			limit = 16
		}
		got := boundJSONBytes([]byte(raw), limit)
		if len(got) > limit || (got != "" && (!json.Valid([]byte(got)) || !strings.Contains(got, `"ok":false`))) {
			t.Fatalf("malformed input accepted: %s", got)
		}
	}
}

func TestEmptyLogAndPriorEventTruncation(t *testing.T) {
	for _, clipped := range []bool{false, true} {
		content, err := encodeLogSample(logArgs{Namespace: "apps", Name: "api", TailLines: 1, MaxBytes: 256}, false, "", clipped)
		if err != nil || !strings.Contains(content, `"text":""`) || strings.Contains(content, `"truncated":true`) != clipped {
			t.Fatalf("empty log: %s %v", content, err)
		}
	}
	content, err := encodeResourceEventOutput(resourceEventResult{MatchedCount: 2, ReturnedCount: 1, CountComplete: true, Truncated: true, Items: []resourceEvent{{Reason: "BackOff"}}}, 4096)
	if err != nil || !strings.Contains(content, `"truncated":true`) {
		t.Fatalf("earlier row truncation lost: %s %v", content, err)
	}
	client := NewWithClient(fake.NewClientset())
	client.ConfigureAgentTools(4096, 10)
	if _, _, err := client.getPodLogSample(context.Background(), "apps", "api", "", false, 11); err == nil || !strings.Contains(err.Error(), "tail_lines") {
		t.Fatalf("unbounded log read accepted: %v", err)
	}
}

func TestLogTailRetainsFinalTerminationMessage(t *testing.T) {
	const fatal = "Leader election lost, shutting down."
	raw := strings.Repeat("startup message\n", 5000) + fatal
	tail, clipped, err := readLogTail(strings.NewReader(raw), maxEvidenceBytes)
	if err != nil || !clipped || len(tail) > maxEvidenceBytes || !strings.HasSuffix(tail, fatal) {
		t.Fatalf("source log tail lost termination message: clipped=%v err=%v", clipped, err)
	}
	args := logArgs{Namespace: "apps", Name: "operator", Container: "app", TailLines: 100, MaxBytes: 512}
	content, err := encodeLogSample(args, true, tail, clipped)
	if err != nil {
		t.Fatal(err)
	}
	var output struct {
		Result podLogSample `json:"result"`
	}
	if err := json.Unmarshal([]byte(content), &output); err != nil {
		t.Fatal(err)
	}
	if len(content) > args.MaxBytes || !output.Result.Truncated || !strings.HasSuffix(output.Result.Text, fatal) {
		t.Fatalf("serialized log tail lost terminal event: %s", content)
	}
}

func TestLogTailBufferMultipleWrites(t *testing.T) {
	b := &logTailBuffer{limit: 5}
	for _, chunk := range []string{"ab", "cd", "efg", "hijklm", "n"} {
		n, err := b.Write([]byte(chunk))
		if err != nil || n != len(chunk) || len(b.data) > 5 {
			t.Fatalf("invalid write n=%d err=%v buffer=%q", n, err, b.data)
		}
	}
	if string(b.data) != "jklmn" || !b.clipped {
		t.Fatalf("expected bounded suffix, got %q clipped=%v", b.data, b.clipped)
	}
	text, clipped, err := readLogTail(strings.NewReader("abc"), 3)
	if err != nil || clipped || text != "abc" {
		t.Fatalf("exact-limit read incorrectly truncated: %q %v %v", text, clipped, err)
	}
}
