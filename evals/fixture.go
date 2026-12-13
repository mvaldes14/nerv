package evals

import (
	"fmt"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	kube "github.com/mvaldes14/nerv/internal/kubernetes"
)

// NewFixture constructs isolated synthetic API state; never reads kubeconfig.
func NewFixture() *kube.Client { return NewFixtureForScenario(false, false, false) }

func NewFixtureMode(metricsUnavailable bool) *kube.Client {
	return NewFixtureForScenario(metricsUnavailable, false, false)
}

func NewFixtureForScenario(metricsUnavailable, rbacDenied, metricsEmpty bool) *kube.Client {
	pods := []runtime.Object{
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "atlas-api-0", Namespace: "apps", Labels: map[string]string{"app": "atlas"}}, Spec: corev1.PodSpec{NodeName: "node-2", Containers: []corev1.Container{{Name: "api", Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: quantity("100m"), corev1.ResourceMemory: quantity("64Mi")}, Limits: corev1.ResourceList{corev1.ResourceCPU: quantity("500m"), corev1.ResourceMemory: quantity("256Mi")}}}}}, Status: corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{{Name: "api", RestartCount: 5, LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: "OOMKilled", ExitCode: 137, FinishedAt: metav1.NewTime(time.Now().Add(-time.Minute))}}, State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}}}}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "atlas-api-1", Namespace: "apps", Labels: map[string]string{"app": "atlas"}}, Spec: corev1.PodSpec{NodeName: "node-1", Containers: []corev1.Container{{Name: "api"}}}, Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "worker-pending", Namespace: "apps"}, Status: corev1.PodStatus{Phase: corev1.PodPending}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "cache", Namespace: "apps"}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "api"}}}, Status: corev1.PodStatus{Phase: corev1.PodRunning}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "external", Namespace: "other"}, Status: corev1.PodStatus{Phase: corev1.PodRunning}},
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}, Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}},
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-2"}, Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionFalse, Reason: "KubeletNotReady"}}}},
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "atlas-api", Namespace: "apps", Generation: 1}, Spec: appsv1.DeploymentSpec{Replicas: int32ptr(3)}, Status: appsv1.DeploymentStatus{ObservedGeneration: 1, Replicas: 3, ReadyReplicas: 2, AvailableReplicas: 2}},
		&corev1.Event{ObjectMeta: metav1.ObjectMeta{Name: "pending-warning", Namespace: "apps"}, Type: corev1.EventTypeWarning, Reason: "FailedScheduling", Message: "insufficient capacity", InvolvedObject: corev1.ObjectReference{Kind: "Pod", Name: "worker-pending"}},
	}
	metricsGVR := schema.GroupVersionResource{Group: "metrics.k8s.io", Version: "v1beta1", Resource: "pods"}
	fluxGVR := schema.GroupVersionResource{Group: "helm.toolkit.fluxcd.io", Version: "v2", Resource: "helmreleases"}
	scheme := runtime.NewScheme()
	nodeMetricsGVR := schema.GroupVersionResource{Group: "metrics.k8s.io", Version: "v1beta1", Resource: "nodes"}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, map[schema.GroupVersionResource]string{metricsGVR: "PodMetricsList", nodeMetricsGVR: "NodeMetricsList", fluxGVR: "HelmReleaseList"})
	if !metricsEmpty {
		for _, sample := range []struct{ name, cpu, memory string }{{"node-1", "1250m", "3Gi"}, {"node-2", "250m", "1Gi"}} {
			o := &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "metrics.k8s.io/v1beta1", "kind": "NodeMetrics", "metadata": map[string]any{"name": sample.name},
				"timestamp": time.Now().UTC().Format(time.RFC3339Nano), "window": "30s", "usage": map[string]any{"cpu": sample.cpu, "memory": sample.memory},
			}}
			if err := dyn.Tracker().Create(nodeMetricsGVR, o, ""); err != nil {
				panic(err)
			}
		}
	}
	for _, m := range []struct{ name, ns, cpu, memory string }{{"atlas-api-0", "apps", "250m", "128Mi"}, {"atlas-api-1", "apps", "80m", "96Mi"}, {"cache", "apps", "20m", "32Mi"}} {
		if metricsEmpty {
			break
		}
		o := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "metrics.k8s.io/v1beta1", "kind": "PodMetrics", "metadata": map[string]any{"name": m.name, "namespace": m.ns}, "containers": []any{map[string]any{"name": "api", "usage": map[string]any{"cpu": m.cpu, "memory": m.memory}}}}}
		if err := dyn.Tracker().Create(metricsGVR, o, m.ns); err != nil {
			panic(err)
		}
	}
	for _, x := range []struct {
		name   string
		ready  bool
		reason string
	}{{"payments", false, "UpgradeFailed"}, {"catalog", true, "ReconciliationSucceeded"}} {
		status := "True"
		if !x.ready {
			status = "False"
		}
		o := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "helm.toolkit.fluxcd.io/v2", "kind": "HelmRelease", "metadata": map[string]any{"name": x.name, "namespace": "flux-system"}, "status": map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": status, "reason": x.reason}}}}}
		if err := dyn.Tracker().Create(fluxGVR, o, "flux-system"); err != nil {
			panic(err)
		}
	}
	var dynClient dynamic.Interface = dyn
	if metricsUnavailable {
		dynClient = nil
	}
	client := kube.NewWithClients(fake.NewClientset(pods...), dynClient)
	if rbacDenied {
		client.Clientset().(*fake.Clientset).PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "synthetic", fmt.Errorf("synthetic RBAC denial"))
		})
	}
	return client
}

func quantity(s string) resource.Quantity { return resource.MustParse(s) }
func int32ptr(v int32) *int32             { return &v }
