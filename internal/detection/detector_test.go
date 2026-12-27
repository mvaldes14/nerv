package detection

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/mvaldes14/nerv/internal/investigation"
)

type recordingAcceptor struct {
	mu       sync.Mutex
	requests []investigation.Request
	accepted chan struct{}
}

func (a *recordingAcceptor) Accept(_ context.Context, req investigation.Request) (investigation.Accepted, error) {
	a.mu.Lock()
	a.requests = append(a.requests, req)
	count := len(a.requests)
	a.mu.Unlock()
	if count == 1 {
		close(a.accepted)
	}
	return investigation.Accepted{ID: "incident", WorkflowID: "workflow", Status: "accepted"}, nil
}

func TestDetectorTrimsLongFailureTitles(t *testing.T) {
	acceptor := &recordingAcceptor{accepted: make(chan struct{})}
	detector := &Detector{
		tracker:  NewTracker(0, 0),
		acceptor: acceptor,
		clock:    realClock{},
		cfg:      Config{AcceptTimeout: time.Second},
		logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	failure := Failure{
		Identity: FailureFluxKustomization, Kind: "Kustomization", Namespace: "clickhouse", Name: "schema",
		Reason: "ReconciliationFailed", Summary: "Flux Kustomization reconciliation is not ready: " + strings.Repeat("verbose Kubernetes validation detail ", 20),
	}
	detector.trigger(context.Background(), failure)

	acceptor.mu.Lock()
	question := acceptor.requests[0].Question
	acceptor.mu.Unlock()
	if got := len([]rune(question)); got > 300 {
		t.Fatalf("title length = %d, want at most 300 including ellipsis", got)
	}
	if !strings.HasSuffix(question, "…") {
		t.Fatalf("title missing truncation marker: %q", question)
	}
}

func TestDetectorRequiresDynamicClientForFluxDetection(t *testing.T) {
	_, err := New(fake.NewSimpleClientset(), nil, &recordingAcceptor{accepted: make(chan struct{})}, Config{FluxEnabled: true}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err == nil || !strings.Contains(err.Error(), "dynamic Kubernetes client is required") {
		t.Fatalf("error = %v", err)
	}
}

func TestDetectorNamespaceAllowlistFiltersEventsBeforeQueueing(t *testing.T) {
	client := fake.NewSimpleClientset()
	acceptor := &recordingAcceptor{accepted: make(chan struct{})}
	detector, err := New(client, nil, acceptor, Config{Namespaces: []string{"nerv"}, QueueCapacity: 4}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	detector.enqueue("pod", &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "ignored", Namespace: "default"}})
	if got := len(detector.queue.items); got != 0 {
		t.Fatalf("non-allowlisted event queued: %d", got)
	}
	detector.enqueue("pod", &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "accepted", Namespace: "nerv"}})
	if got := len(detector.queue.items); got != 1 {
		t.Fatalf("allowlisted event queue length = %d, want 1", got)
	}
}

func TestBoundedQueueReportsDepthCapacityAndWait(t *testing.T) {
	queue := newBoundedQueue(1)
	if !queue.Enqueue("pod:nerv/one") {
		t.Fatal("first enqueue rejected")
	}
	if queue.Enqueue("pod:nerv/two") {
		t.Fatal("full queue accepted second key")
	}
	if queue.Depth() != 1 || queue.Capacity() != 1 {
		t.Fatalf("depth/capacity = %d/%d", queue.Depth(), queue.Capacity())
	}
	time.Sleep(time.Millisecond)
	key, wait, ok := queue.Next(context.Background())
	if !ok || key != "pod:nerv/one" || wait <= 0 {
		t.Fatalf("Next() = key %q wait %s ok %v", key, wait, ok)
	}
}

func TestDetectorStartupReconciliationTriggersFluxInvestigation(t *testing.T) {
	client := fake.NewSimpleClientset()
	kustomizationGVR := schema.GroupVersionResource{Group: "kustomize.toolkit.fluxcd.io", Version: "v1", Resource: "kustomizations"}
	helmReleaseGVR := schema.GroupVersionResource{Group: "helm.toolkit.fluxcd.io", Version: "v2", Resource: "helmreleases"}
	dynamicClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		kustomizationGVR: "KustomizationList",
		helmReleaseGVR:   "HelmReleaseList",
	}, fluxResource("Kustomization", "broken", 3, 3, false))
	acceptor := &recordingAcceptor{accepted: make(chan struct{})}
	detector, err := New(client, dynamicClient, acceptor, Config{
		Persistence: 0, Cooldown: time.Hour, Resync: time.Hour, Workers: 1, QueueCapacity: 16, FluxEnabled: true,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- detector.Run(ctx) }()
	select {
	case <-acceptor.accepted:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("startup reconciliation did not accept Flux investigation")
	}
	acceptor.mu.Lock()
	requests := append([]investigation.Request(nil), acceptor.requests...)
	acceptor.mu.Unlock()
	if len(requests) != 1 || requests[0].Target == nil || requests[0].Target.Kind != "Kustomization" || requests[0].Target.Name != "broken" {
		t.Fatalf("requests = %+v", requests)
	}
	if !strings.Contains(requests[0].Question, "manifest generation failed") {
		t.Fatalf("question = %q", requests[0].Question)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Detector.Run() error = %v", err)
	}
}

func TestDetectorStartupReconciliationTriggersOneCrashLoopInvestigation(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "broken", Namespace: "default"},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
			Name: "app", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
		}}},
	}
	client := fake.NewSimpleClientset(pod)
	acceptor := &recordingAcceptor{accepted: make(chan struct{})}
	detector, err := New(client, nil, acceptor, Config{
		Persistence:      0,
		Cooldown:         time.Hour,
		Resync:           time.Hour,
		Workers:          1,
		QueueCapacity:    16,
		RestartThreshold: 3,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- detector.Run(ctx) }()

	select {
	case <-acceptor.accepted:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("startup reconciliation did not accept investigation")
	}

	detector.process(ctx, "pod:default/broken")
	acceptor.mu.Lock()
	requests := append([]investigation.Request(nil), acceptor.requests...)
	acceptor.mu.Unlock()
	if len(requests) != 1 {
		t.Fatalf("repeated reconciliation accepted %d investigations, want 1", len(requests))
	}
	wantKey := investigation.CorrelationKey(requests[0].Target, FailureCrashLoop)
	if requests[0].IdempotencyKey != wantKey {
		t.Fatalf("idempotency key = %q, want %q", requests[0].IdempotencyKey, wantKey)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Detector.Run() error = %v", err)
	}
}

func TestDetectorSilenceReconcilesWithoutAcceptingUntilResumed(t *testing.T) {
	ctx := context.Background()
	acceptor := &recordingAcceptor{accepted: make(chan struct{})}
	silenced := true
	var lookupErr error
	d, err := New(fake.NewSimpleClientset(), nil, acceptor, Config{
		Silence: func(context.Context) (investigation.DetectorSilence, error) {
			return investigation.DetectorSilence{Active: silenced}, lookupErr
		},
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "persistent", Namespace: "default"},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
			Name: "app", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
		}}},
	}
	recovered := pod.DeepCopy()
	recovered.Name = "recovered"
	cache := d.pods.GetStore()
	if err := cache.Add(pod); err != nil {
		t.Fatal(err)
	}
	if err := cache.Add(recovered); err != nil {
		t.Fatal(err)
	}
	d.process(ctx, "pod:default/persistent")
	d.process(ctx, "pod:default/recovered")
	if len(acceptor.requests) != 0 {
		t.Fatal("accepted during silence")
	}

	healthy := recovered.DeepCopy()
	healthy.Status = corev1.PodStatus{}
	if err := cache.Update(healthy); err != nil {
		t.Fatal(err)
	}
	d.process(ctx, "pod:default/recovered")

	silenced = false
	lookupErr = errors.New("database unavailable")
	d.process(ctx, "pod:default/persistent")
	if len(acceptor.requests) != 0 {
		t.Fatal("accepted with unknown silence status")
	}

	lookupErr = nil
	d.process(ctx, "pod:default/recovered")
	d.process(ctx, "pod:default/persistent")
	d.process(ctx, "pod:default/persistent")
	if len(acceptor.requests) != 1 || acceptor.requests[0].Target.Name != "persistent" {
		t.Fatalf("resume accepted wrong requests: %+v", acceptor.requests)
	}
}
