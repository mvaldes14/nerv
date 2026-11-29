package remediation

import (
	"context"
	"fmt"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
)

const (
	defaultKubernetesVerificationTimeout = 2 * time.Minute
	restartAnnotation                    = "nerv.io/restartedAt"
)

type KubernetesExecutor struct {
	client              kubernetes.Interface
	verificationTimeout time.Duration
}

func NewKubernetesExecutor(client kubernetes.Interface, verificationTimeout time.Duration) (*KubernetesExecutor, error) {
	if client == nil {
		return nil, fmt.Errorf("Kubernetes remediation client is required")
	}
	if verificationTimeout <= 0 {
		verificationTimeout = defaultKubernetesVerificationTimeout
	}
	return &KubernetesExecutor{client: client, verificationTimeout: verificationTimeout}, nil
}

func (e *KubernetesExecutor) Execute(ctx context.Context, request ExecutionRequest) (ExecutionResult, error) {
	if request.ActionKind == "" {
		request.ActionKind = ActionSetWorkloadReplicas
	}
	if request.ActionKind == ActionRestartWorkload {
		return e.restart(ctx, request)
	}
	if request.ActionKind != ActionSetWorkloadReplicas {
		return ExecutionResult{}, invalid("unsupported Kubernetes remediation action %q", request.ActionKind)
	}
	resource := request.Resource
	if resource.APIVersion != "apps/v1" || (resource.Kind != "Deployment" && resource.Kind != "StatefulSet") {
		return ExecutionResult{}, invalid("Kubernetes executor supports apps/v1 Deployment and StatefulSet targets")
	}
	if request.ExpectedReplicas < MinReplicas || request.ExpectedReplicas > MaxReplicas || request.DesiredReplicas < MinReplicas || request.DesiredReplicas > MaxReplicas {
		return ExecutionResult{}, invalid("replicas must be between %d and %d", MinReplicas, MaxReplicas)
	}

	scale, err := e.getScale(ctx, resource)
	if err != nil {
		return ExecutionResult{}, err
	}
	current := int(scale.Spec.Replicas)
	referenceVersion := scale.ResourceVersion
	message := fmt.Sprintf("spec.replicas already at desired value %d", request.DesiredReplicas)
	if current != request.DesiredReplicas {
		if current != request.ExpectedReplicas {
			return ExecutionResult{}, fmt.Errorf("%w: Kubernetes resource has replicas %d, expected %d", ErrConflict, current, request.ExpectedReplicas)
		}
		desired := scale.DeepCopy()
		desired.Spec.Replicas = int32(request.DesiredReplicas)
		if _, err := e.updateScale(ctx, resource, desired, metav1.UpdateOptions{DryRun: []string{metav1.DryRunAll}}); err != nil {
			return ExecutionResult{}, fmt.Errorf("dry-run Kubernetes scale update: %w", err)
		}
		updated, err := e.updateScale(ctx, resource, desired, metav1.UpdateOptions{})
		if err != nil {
			return ExecutionResult{}, fmt.Errorf("update Kubernetes scale: %w", err)
		}
		referenceVersion = updated.ResourceVersion
		message = fmt.Sprintf("spec.replicas updated to %d", request.DesiredReplicas)
	}

	reference := fmt.Sprintf("%s/%s/%s@%s", resource.APIVersion, resource.Kind, resource.Namespace+"/"+resource.Name, referenceVersion)
	verificationStatus := VerificationSucceeded
	verifyCtx, cancel := context.WithTimeout(ctx, e.verificationTimeout)
	defer cancel()
	if err := wait.PollUntilContextCancel(verifyCtx, time.Second, true, func(ctx context.Context) (bool, error) {
		return e.ready(ctx, resource, int32(request.DesiredReplicas))
	}); err != nil {
		verificationStatus = VerificationFailed
		message = fmt.Sprintf("scale update persisted but readiness verification failed: %v", err)
	}
	verifiedAt := time.Now().UTC()
	return ExecutionResult{
		Reference:           reference,
		VerificationStatus:  verificationStatus,
		VerificationMessage: message,
		VerifiedAt:          &verifiedAt,
	}, nil
}

func (e *KubernetesExecutor) restart(ctx context.Context, request ExecutionRequest) (ExecutionResult, error) {
	if request.RestartToken == "" {
		return ExecutionResult{}, invalid("restart token is required")
	}
	resource := request.Resource
	var reference string
	switch resource.Kind {
	case "Deployment":
		workload, err := e.client.AppsV1().Deployments(resource.Namespace).Get(ctx, resource.Name, metav1.GetOptions{})
		if err != nil {
			return ExecutionResult{}, fmt.Errorf("get Deployment for restart: %w", err)
		}
		if workload.Spec.Replicas == nil || int(*workload.Spec.Replicas) != request.ExpectedReplicas {
			return ExecutionResult{}, fmt.Errorf("%w: Deployment has replicas %d, expected %d", ErrConflict, replicaValue(workload.Spec.Replicas), request.ExpectedReplicas)
		}
		if workload.Spec.Template.Annotations == nil || workload.Spec.Template.Annotations[restartAnnotation] != request.RestartToken {
			desired := workload.DeepCopy()
			if desired.Spec.Template.Annotations == nil {
				desired.Spec.Template.Annotations = map[string]string{}
			}
			desired.Spec.Template.Annotations[restartAnnotation] = request.RestartToken
			if _, err := e.client.AppsV1().Deployments(resource.Namespace).Update(ctx, desired, metav1.UpdateOptions{DryRun: []string{metav1.DryRunAll}}); err != nil {
				return ExecutionResult{}, fmt.Errorf("dry-run Deployment restart: %w", err)
			}
			workload, err = e.client.AppsV1().Deployments(resource.Namespace).Update(ctx, desired, metav1.UpdateOptions{})
			if err != nil {
				return ExecutionResult{}, fmt.Errorf("update Deployment restart annotation: %w", err)
			}
		}
		reference = fmt.Sprintf("%s/%s/%s/%s@%s", resource.APIVersion, resource.Kind, resource.Namespace, resource.Name, workload.ResourceVersion)
	case "StatefulSet":
		workload, err := e.client.AppsV1().StatefulSets(resource.Namespace).Get(ctx, resource.Name, metav1.GetOptions{})
		if err != nil {
			return ExecutionResult{}, fmt.Errorf("get StatefulSet for restart: %w", err)
		}
		if workload.Spec.Replicas == nil || int(*workload.Spec.Replicas) != request.ExpectedReplicas {
			return ExecutionResult{}, fmt.Errorf("%w: StatefulSet has replicas %d, expected %d", ErrConflict, replicaValue(workload.Spec.Replicas), request.ExpectedReplicas)
		}
		if workload.Spec.Template.Annotations == nil || workload.Spec.Template.Annotations[restartAnnotation] != request.RestartToken {
			desired := workload.DeepCopy()
			if desired.Spec.Template.Annotations == nil {
				desired.Spec.Template.Annotations = map[string]string{}
			}
			desired.Spec.Template.Annotations[restartAnnotation] = request.RestartToken
			if _, err := e.client.AppsV1().StatefulSets(resource.Namespace).Update(ctx, desired, metav1.UpdateOptions{DryRun: []string{metav1.DryRunAll}}); err != nil {
				return ExecutionResult{}, fmt.Errorf("dry-run StatefulSet restart: %w", err)
			}
			workload, err = e.client.AppsV1().StatefulSets(resource.Namespace).Update(ctx, desired, metav1.UpdateOptions{})
			if err != nil {
				return ExecutionResult{}, fmt.Errorf("update StatefulSet restart annotation: %w", err)
			}
		}
		reference = fmt.Sprintf("%s/%s/%s/%s@%s", resource.APIVersion, resource.Kind, resource.Namespace, resource.Name, workload.ResourceVersion)
	default:
		return ExecutionResult{}, invalid("Kubernetes restart supports Deployment and StatefulSet targets")
	}

	verifyCtx, cancel := context.WithTimeout(ctx, e.verificationTimeout)
	defer cancel()
	verificationStatus := VerificationSucceeded
	message := "rolling restart completed and workload is ready"
	if err := wait.PollUntilContextCancel(verifyCtx, time.Second, true, func(ctx context.Context) (bool, error) {
		return e.ready(ctx, resource, int32(request.ExpectedReplicas))
	}); err != nil {
		verificationStatus = VerificationFailed
		message = fmt.Sprintf("restart annotation persisted but rollout verification failed: %v", err)
	}
	verifiedAt := time.Now().UTC()
	return ExecutionResult{Reference: reference, VerificationStatus: verificationStatus, VerificationMessage: message, VerifiedAt: &verifiedAt}, nil
}

func replicaValue(value *int32) int32 {
	if value == nil {
		return 0
	}
	return *value
}

func (e *KubernetesExecutor) getScale(ctx context.Context, resource Resource) (*autoscalingv1.Scale, error) {
	switch resource.Kind {
	case "Deployment":
		scale, err := e.client.AppsV1().Deployments(resource.Namespace).GetScale(ctx, resource.Name, metav1.GetOptions{})
		if err != nil {
			return nil, fmt.Errorf("get Deployment scale: %w", err)
		}
		return scale, nil
	case "StatefulSet":
		scale, err := e.client.AppsV1().StatefulSets(resource.Namespace).GetScale(ctx, resource.Name, metav1.GetOptions{})
		if err != nil {
			return nil, fmt.Errorf("get StatefulSet scale: %w", err)
		}
		return scale, nil
	default:
		return nil, invalid("unsupported Kubernetes target kind %q", resource.Kind)
	}
}

func (e *KubernetesExecutor) updateScale(ctx context.Context, resource Resource, scale *autoscalingv1.Scale, options metav1.UpdateOptions) (*autoscalingv1.Scale, error) {
	switch resource.Kind {
	case "Deployment":
		return e.client.AppsV1().Deployments(resource.Namespace).UpdateScale(ctx, resource.Name, scale, options)
	case "StatefulSet":
		return e.client.AppsV1().StatefulSets(resource.Namespace).UpdateScale(ctx, resource.Name, scale, options)
	default:
		return nil, invalid("unsupported Kubernetes target kind %q", resource.Kind)
	}
}

func (e *KubernetesExecutor) ready(ctx context.Context, resource Resource, desired int32) (bool, error) {
	switch resource.Kind {
	case "Deployment":
		workload, err := e.client.AppsV1().Deployments(resource.Namespace).Get(ctx, resource.Name, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		return deploymentReady(workload, desired), nil
	case "StatefulSet":
		workload, err := e.client.AppsV1().StatefulSets(resource.Namespace).Get(ctx, resource.Name, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		return statefulSetReady(workload, desired), nil
	default:
		return false, invalid("unsupported Kubernetes target kind %q", resource.Kind)
	}
}

func deploymentReady(workload *appsv1.Deployment, desired int32) bool {
	return workload.Status.ObservedGeneration >= workload.Generation &&
		workload.Status.Replicas == desired && workload.Status.UpdatedReplicas == desired &&
		workload.Status.ReadyReplicas == desired && workload.Status.AvailableReplicas == desired
}

func statefulSetReady(workload *appsv1.StatefulSet, desired int32) bool {
	return workload.Status.ObservedGeneration >= workload.Generation &&
		workload.Status.Replicas == desired && workload.Status.CurrentReplicas == desired &&
		workload.Status.UpdatedReplicas == desired && workload.Status.ReadyReplicas == desired
}
