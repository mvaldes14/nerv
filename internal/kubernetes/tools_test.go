package kubernetes

import (
	"context"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/mvaldes14/nerv/internal/investigation"
)

func TestCollectFluxTargetProvidesInitialEvidence(t *testing.T) {
	dynamicClient := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), fluxObject("broken", "False", "BuildFailed", "main@sha1:def"))
	tools := NewWithClients(fake.NewClientset(), dynamicClient)
	evidence, err := tools.Collect(context.Background(), investigation.Request{Target: &investigation.Target{Namespace: "flux-system", Kind: "Kustomization", Name: "broken"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(evidence) == 0 || !strings.Contains(evidence[0].Summary, "BuildFailed") {
		t.Fatalf("evidence = %+v", evidence)
	}
}

func TestDescribePodIncludesOOMAndResourceEvidence(t *testing.T) {
	startedAt := metav1.Unix(1_700_000_000, 0)
	finishedAt := metav1.Unix(1_700_000_030, 0)
	client := fake.NewClientset(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "api-1", Namespace: "apps"},
		Spec: corev1.PodSpec{
			NodeName:       "worker-1",
			InitContainers: []corev1.Container{{Name: "migrate", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("64Mi")}}}},
			Containers: []corev1.Container{{Name: "api", Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("128Mi")},
				Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m"), corev1.ResourceMemory: resource.MustParse("256Mi")},
			}}},
		},
		Status: corev1.PodStatus{
			Phase:    corev1.PodRunning,
			QOSClass: corev1.PodQOSBurstable,
			InitContainerStatuses: []corev1.ContainerStatus{{
				Name: "migrate", Image: "migrate:1", Ready: true,
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: "Completed", ExitCode: 0, StartedAt: startedAt, FinishedAt: finishedAt}},
			}},
			ContainerStatuses: []corev1.ContainerStatus{{
				Name: "api", Image: "api:1", Ready: true, RestartCount: 1,
				State:                corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: finishedAt}},
				LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: "OOMKilled", ExitCode: 137, Signal: 9, StartedAt: startedAt, FinishedAt: finishedAt}},
			}},
		},
	})
	tools := NewWithClient(client)

	description, err := tools.DescribeResource(context.Background(), "apps", "pod", "api-1")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`"qosClass":"Burstable"`,
		`"initContainers"`,
		`"lastTermination":{"reason":"OOMKilled","exitCode":137,"signal":9`,
		`"requests":{"cpu":"100m","memory":"128Mi"}`,
		`"limits":{"cpu":"500m","memory":"256Mi"}`,
	} {
		if !strings.Contains(description, want) {
			t.Errorf("description missing %s: %s", want, description)
		}
	}
}

func TestDescribeEventsAndOwnerChain(t *testing.T) {
	controller := true
	client := fake.NewClientset(
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "demo-abc", Namespace: "apps", OwnerReferences: []metav1.OwnerReference{{Kind: "ReplicaSet", Name: "demo-rs", Controller: &controller}}}},
		&appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: "demo-rs", Namespace: "apps", OwnerReferences: []metav1.OwnerReference{{Kind: "Deployment", Name: "demo", Controller: &controller}}}},
		&corev1.Event{ObjectMeta: metav1.ObjectMeta{Name: "pull-failed", Namespace: "apps"}, InvolvedObject: corev1.ObjectReference{Kind: "Pod", Name: "demo-abc"}, Type: "Warning", Reason: "Failed", Message: "image pull failed", Count: 2},
	)
	tools := NewWithClient(client)

	description, err := tools.DescribeResource(context.Background(), "apps", "pod", "demo-abc")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(description, "demo-abc") {
		t.Fatalf("description missing pod name: %s", description)
	}

	events, err := tools.ListEvents(context.Background(), "apps", "pod", "demo-abc")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(events, "image pull failed") {
		t.Fatalf("events missing message: %s", events)
	}

	chain, err := tools.GetOwnerChain(context.Background(), "apps", "demo-abc")
	if err != nil {
		t.Fatal(err)
	}
	if chain != "Pod/demo-abc -> ReplicaSet/demo-rs -> Deployment/demo" {
		t.Fatalf("unexpected owner chain %q", chain)
	}
}
