package remediation

import (
	"context"
	"errors"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

func TestKubernetesExecutorScalesAllowlistedWorkload(t *testing.T) {
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "checkout", Namespace: "apps", ResourceVersion: "1", Generation: 1},
		Spec:       appsv1.DeploymentSpec{Replicas: int32Pointer(2)},
		Status: appsv1.DeploymentStatus{
			ObservedGeneration: 1,
			Replicas:           3,
			UpdatedReplicas:    3,
			ReadyReplicas:      3,
			AvailableReplicas:  3,
		},
	}
	client := fake.NewSimpleClientset(deployment)
	replicas := int32(2)
	updates := 0
	client.PrependReactor("get", "deployments", func(action ktesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "scale" {
			return false, nil, nil
		}
		return true, &autoscalingv1.Scale{ObjectMeta: metav1.ObjectMeta{Name: "checkout", Namespace: "apps", ResourceVersion: "1"}, Spec: autoscalingv1.ScaleSpec{Replicas: replicas}}, nil
	})
	client.PrependReactor("update", "deployments", func(action ktesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "scale" {
			return false, nil, nil
		}
		updates++
		scale := action.(ktesting.UpdateAction).GetObject().(*autoscalingv1.Scale).DeepCopy()
		replicas = scale.Spec.Replicas
		scale.ResourceVersion = "2"
		return true, scale, nil
	})
	executor, err := NewKubernetesExecutor(client, 50*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	result, err := executor.Execute(context.Background(), ExecutionRequest{
		Resource:         Resource{APIVersion: "apps/v1", Kind: "Deployment", Namespace: "apps", Name: "checkout"},
		ExpectedReplicas: 2,
		DesiredReplicas:  3,
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.VerificationStatus != VerificationSucceeded || result.Reference == "" {
		t.Fatalf("result = %+v", result)
	}
	scale, err := client.AppsV1().Deployments("apps").GetScale(context.Background(), "checkout", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if scale.Spec.Replicas != 3 || updates != 2 {
		t.Fatalf("replicas = %d updates = %d", scale.Spec.Replicas, updates)
	}
}

func TestKubernetesExecutorTreatsDesiredReplicaStateAsIdempotentSuccess(t *testing.T) {
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "checkout", Namespace: "apps", Generation: 1},
		Spec:       appsv1.DeploymentSpec{Replicas: int32Pointer(3)},
		Status:     appsv1.DeploymentStatus{ObservedGeneration: 1, Replicas: 3, UpdatedReplicas: 3, ReadyReplicas: 3, AvailableReplicas: 3},
	}
	client := fake.NewSimpleClientset(deployment)
	client.PrependReactor("get", "deployments", func(action ktesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "scale" {
			return false, nil, nil
		}
		return true, &autoscalingv1.Scale{ObjectMeta: metav1.ObjectMeta{Name: "checkout", Namespace: "apps", ResourceVersion: "2"}, Spec: autoscalingv1.ScaleSpec{Replicas: 3}}, nil
	})
	executor, err := NewKubernetesExecutor(client, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	result, err := executor.Execute(context.Background(), ExecutionRequest{
		Resource: Resource{APIVersion: "apps/v1", Kind: "Deployment", Namespace: "apps", Name: "checkout"}, ExpectedReplicas: 2, DesiredReplicas: 3,
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.VerificationStatus != VerificationSucceeded {
		t.Fatalf("result = %+v", result)
	}
	for _, action := range client.Actions() {
		if action.GetVerb() == "update" && action.GetSubresource() == "scale" {
			t.Fatalf("idempotent retry performed update: %+v", action)
		}
	}
}

func TestKubernetesExecutorPerformsRollingRestart(t *testing.T) {
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "checkout", Namespace: "apps", ResourceVersion: "1", Generation: 1},
		Spec:       appsv1.DeploymentSpec{Replicas: int32Pointer(2)},
		Status:     appsv1.DeploymentStatus{ObservedGeneration: 1, Replicas: 2, UpdatedReplicas: 2, ReadyReplicas: 2, AvailableReplicas: 2},
	}
	client := fake.NewSimpleClientset(deployment)
	executor, err := NewKubernetesExecutor(client, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	result, err := executor.Execute(context.Background(), ExecutionRequest{
		ActionKind: ActionRestartWorkload, RestartToken: "2026-11-25T20:00:00Z",
		Resource: Resource{APIVersion: "apps/v1", Kind: "Deployment", Namespace: "apps", Name: "checkout"}, ExpectedReplicas: 2, DesiredReplicas: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.VerificationStatus != VerificationSucceeded {
		t.Fatalf("result = %+v", result)
	}
	updated, err := client.AppsV1().Deployments("apps").Get(context.Background(), "checkout", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if updated.Spec.Template.Annotations[restartAnnotation] != "2026-11-25T20:00:00Z" {
		t.Fatalf("annotations = %+v", updated.Spec.Template.Annotations)
	}
	updates := 0
	for _, action := range client.Actions() {
		if action.GetVerb() == "update" && action.GetResource().Resource == "deployments" {
			updates++
		}
	}
	if updates != 2 {
		t.Fatalf("updates = %d, want dry-run and apply", updates)
	}
}

func TestKubernetesExecutorRejectsReplicaDrift(t *testing.T) {
	client := fake.NewSimpleClientset()
	client.PrependReactor("get", "deployments", func(action ktesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "scale" {
			return false, nil, nil
		}
		return true, &autoscalingv1.Scale{ObjectMeta: metav1.ObjectMeta{Name: "checkout", Namespace: "apps"}, Spec: autoscalingv1.ScaleSpec{Replicas: 4}}, nil
	})
	executor, err := NewKubernetesExecutor(client, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_, err = executor.Execute(context.Background(), ExecutionRequest{
		Resource:         Resource{APIVersion: "apps/v1", Kind: "Deployment", Namespace: "apps", Name: "checkout"},
		ExpectedReplicas: 2,
		DesiredReplicas:  3,
	})
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("error = %v", err)
	}
}

func TestParseKubernetesRemediationConfig(t *testing.T) {
	config, err := ParseConfig(ExecutorKubernetes, "", `[{"id":"checkout","resource":{"api_version":"apps/v1","kind":"Deployment","namespace":"apps","name":"checkout"}}]`)
	if err != nil {
		t.Fatal(err)
	}
	if config.Executor != ExecutorKubernetes || config.Repository != "kubernetes/native" || config.Targets[0].Path != "apps/deployment/checkout" {
		t.Fatalf("config = %+v", config)
	}
}

func int32Pointer(value int32) *int32 { return &value }
