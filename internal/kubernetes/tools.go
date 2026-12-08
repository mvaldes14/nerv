package kubernetes

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/mvaldes14/nerv/internal/investigation"
	"github.com/mvaldes14/nerv/internal/telemetry"
)

const maxEvidenceBytes = 32 * 1024

type Client struct {
	client          kubernetes.Interface
	dynamic         dynamic.Interface
	maxToolBytes    int
	maxLogTailLines int64
}

func New(kubeconfig string) (*Client, error) {
	var cfg *rest.Config
	var err error
	if kubeconfig != "" {
		cfg, err = clientcmd.BuildConfigFromFlags("", kubeconfig)
	} else {
		cfg, err = rest.InClusterConfig()
		if err != nil {
			loadingRules := clientcmd.NewDefaultClientConfigLoadingRules()
			cfg, err = clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loadingRules, &clientcmd.ConfigOverrides{}).ClientConfig()
		}
	}
	if err != nil {
		return nil, fmt.Errorf("load Kubernetes config: %w", err)
	}
	client, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("create Kubernetes client: %w", err)
	}
	dynamicClient, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("create Kubernetes dynamic client: %w", err)
	}
	return &Client{client: client, dynamic: dynamicClient, maxToolBytes: maxEvidenceBytes, maxLogTailLines: 1000}, nil
}

func NewWithClient(client kubernetes.Interface) *Client {
	return NewWithClients(client, nil)
}

func NewWithClients(client kubernetes.Interface, dynamicClient dynamic.Interface) *Client {
	return &Client{client: client, dynamic: dynamicClient, maxToolBytes: maxEvidenceBytes, maxLogTailLines: 1000}
}

func (c *Client) ConfigureAgentTools(maxOutputBytes int, maxTailLines int64) {
	if maxOutputBytes > 0 {
		c.maxToolBytes = maxOutputBytes
	}
	if maxTailLines > 0 {
		c.maxLogTailLines = maxTailLines
	}
}

func (c *Client) Clientset() kubernetes.Interface { return c.client }

func (c *Client) Dynamic() dynamic.Interface { return c.dynamic }

func (c *Client) Collect(ctx context.Context, req investigation.Request) ([]investigation.Evidence, error) {
	if req.Target == nil || req.Target.Name == "" {
		return nil, nil
	}
	target := *req.Target
	kind := strings.ToLower(target.Kind)
	if kind == "" {
		kind = "pod"
	}
	var evidence []investigation.Evidence

	describeCtx, describeSpan := telemetry.StartTool(ctx, "describe_resource", "function", "")
	description, err := c.DescribeResource(describeCtx, target.Namespace, kind, target.Name)
	describeSpan.End(err, "")
	if err != nil {
		return nil, err
	}
	evidence = append(evidence, investigation.Evidence{Source: "kubernetes.describe", Summary: description})

	eventsCtx, eventsSpan := telemetry.StartTool(ctx, "list_events", "function", "")
	events, err := c.ListEvents(eventsCtx, target.Namespace, kind, target.Name)
	eventsSpan.End(err, "")
	if err == nil && len(events) > 0 {
		evidence = append(evidence, investigation.Evidence{Source: "kubernetes.events", Summary: events})
	}

	if kind == "pod" || kind == "pods" {
		logsCtx, logsSpan := telemetry.StartTool(ctx, "get_pod_logs", "function", "")
		logs, logErr := c.GetPodLogs(logsCtx, target.Namespace, target.Name, target.Container, false, min(c.maxLogTailLines, int64(200)))
		logsSpan.End(logErr, "")
		if logErr == nil && strings.TrimSpace(logs) != "" {
			evidence = append(evidence, investigation.Evidence{Source: "kubernetes.logs", Summary: logs})
		}

		previousCtx, previousSpan := telemetry.StartTool(ctx, "get_previous_pod_logs", "function", "")
		previous, previousErr := c.GetPodLogs(previousCtx, target.Namespace, target.Name, target.Container, true, min(c.maxLogTailLines, int64(200)))
		previousSpan.End(previousErr, "")
		if previousErr == nil && strings.TrimSpace(previous) != "" {
			evidence = append(evidence, investigation.Evidence{Source: "kubernetes.previous_logs", Summary: previous})
		}

		ownersCtx, ownersSpan := telemetry.StartTool(ctx, "get_owner_chain", "function", "")
		owners, ownerErr := c.GetOwnerChain(ownersCtx, target.Namespace, target.Name)
		ownersSpan.End(ownerErr, "")
		if ownerErr == nil && owners != "" {
			evidence = append(evidence, investigation.Evidence{Source: "kubernetes.owner_chain", Summary: owners})
		}
	}
	return evidence, nil
}

func (c *Client) GetPod(ctx context.Context, namespace, name string) (*corev1.Pod, error) {
	return c.client.CoreV1().Pods(namespace).Get(ctx, name, metav1.GetOptions{})
}

func (c *Client) ListPods(ctx context.Context, namespace, labelSelector string) ([]corev1.Pod, error) {
	list, err := c.client.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: labelSelector})
	if err != nil {
		return nil, err
	}
	return list.Items, nil
}

func (c *Client) GetPodLogs(ctx context.Context, namespace, name, container string, previous bool, tailLines int64) (string, error) {
	text, _, err := c.getPodLogSample(ctx, namespace, name, container, previous, tailLines)
	return text, err
}

func (c *Client) getPodLogSample(ctx context.Context, namespace, name, container string, previous bool, tailLines int64) (string, bool, error) {
	if tailLines < 1 || tailLines > c.maxLogTailLines {
		return "", false, fmt.Errorf("tail_lines must be between 1 and %d", c.maxLogTailLines)
	}
	opts := &corev1.PodLogOptions{Container: container, Previous: previous, TailLines: &tailLines}
	stream, err := c.client.CoreV1().Pods(namespace).GetLogs(name, opts).Stream(ctx)
	if err != nil {
		return "", false, err
	}
	defer stream.Close()
	return readLogTail(stream, maxEvidenceBytes)
}

// Keep the latest bytes of the requested finite, non-follow log sample.
// The Kubernetes request context bounds the read duration. Storage stays
// bounded even if individual lines exceed the byte budget.
func readLogTail(reader io.Reader, limit int) (string, bool, error) {
	if limit <= 0 {
		return "", false, fmt.Errorf("log byte limit must be positive")
	}
	tail := &logTailBuffer{limit: limit}
	if _, err := io.Copy(tail, reader); err != nil {
		return "", false, err
	}
	text := strings.ToValidUTF8(string(tail.data), "�")
	return text, tail.clipped || text != string(tail.data), nil
}

type logTailBuffer struct {
	data    []byte
	limit   int
	clipped bool
}

func (b *logTailBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if n >= b.limit {
		b.clipped = b.clipped || len(b.data) > 0 || n > b.limit
		b.data = append(b.data[:0], p[n-b.limit:]...)
		return n, nil
	}
	if drop := len(b.data) + n - b.limit; drop > 0 {
		b.clipped = true
		copy(b.data, b.data[drop:])
		b.data = b.data[:len(b.data)-drop]
	}
	b.data = append(b.data, p...)
	return n, nil
}

func (c *Client) DescribeResource(ctx context.Context, namespace, kind, name string) (string, error) {
	value, err := c.describeResourceValue(ctx, namespace, kind, name)
	if err != nil {
		return "", err
	}
	return boundedJSON(value)
}

func (c *Client) describeResourceValue(ctx context.Context, namespace, kind, name string) (any, error) {
	var resource any
	switch strings.ToLower(kind) {
	case "pod", "pods":
		pod, err := c.client.CoreV1().Pods(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return nil, err
		}
		resource = summarizePod(pod)
	case "deployment", "deployments":
		deployment, err := c.client.AppsV1().Deployments(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return nil, err
		}
		resource = summarizeDeployment(deployment)
	case "statefulset", "statefulsets":
		statefulSet, err := c.client.AppsV1().StatefulSets(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return nil, err
		}
		resource = summarizeStatefulSet(statefulSet)
	case "daemonset", "daemonsets":
		daemonSet, err := c.client.AppsV1().DaemonSets(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return nil, err
		}
		resource = summarizeDaemonSet(daemonSet)
	case "node", "nodes":
		node, err := c.client.CoreV1().Nodes().Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return nil, err
		}
		resource = summarizeNode(node)
	case "kustomization", "kustomizations":
		value, err := c.describeFluxResource(ctx, "kustomization", namespace, name)
		if err != nil {
			return nil, err
		}
		resource = value
	case "helmrelease", "helmreleases":
		value, err := c.describeFluxResource(ctx, "helmrelease", namespace, name)
		if err != nil {
			return nil, err
		}
		resource = value
	default:
		return nil, fmt.Errorf("unsupported Kubernetes resource kind %q", kind)
	}
	return resource, nil
}

func (c *Client) ListEvents(ctx context.Context, namespace, kind, name string) (string, error) {
	selector := fields.AndSelectors(
		fields.OneTermEqualSelector("involvedObject.name", name),
		fields.OneTermEqualSelector("involvedObject.kind", canonicalKind(kind)),
	).String()
	list, err := c.client.CoreV1().Events(namespace).List(ctx, metav1.ListOptions{FieldSelector: selector})
	if err != nil {
		return "", err
	}
	type eventSummary struct {
		Type    string `json:"type"`
		Reason  string `json:"reason"`
		Message string `json:"message"`
		Count   int32  `json:"count"`
	}
	out := make([]eventSummary, 0, len(list.Items))
	for _, event := range list.Items {
		out = append(out, eventSummary{Type: event.Type, Reason: event.Reason, Message: event.Message, Count: event.Count})
	}
	return boundedJSON(out)
}

func (c *Client) GetDeployment(ctx context.Context, namespace, name string) (*appsv1.Deployment, error) {
	return c.client.AppsV1().Deployments(namespace).Get(ctx, name, metav1.GetOptions{})
}

func (c *Client) GetStatefulSet(ctx context.Context, namespace, name string) (*appsv1.StatefulSet, error) {
	return c.client.AppsV1().StatefulSets(namespace).Get(ctx, name, metav1.GetOptions{})
}

func (c *Client) GetDaemonSet(ctx context.Context, namespace, name string) (*appsv1.DaemonSet, error) {
	return c.client.AppsV1().DaemonSets(namespace).Get(ctx, name, metav1.GetOptions{})
}

func (c *Client) GetNode(ctx context.Context, name string) (*corev1.Node, error) {
	return c.client.CoreV1().Nodes().Get(ctx, name, metav1.GetOptions{})
}

func (c *Client) GetOwnerChain(ctx context.Context, namespace, podName string) (string, error) {
	pod, err := c.GetPod(ctx, namespace, podName)
	if err != nil {
		return "", err
	}
	chain := []string{"Pod/" + pod.Name}
	owners := pod.OwnerReferences
	for len(owners) > 0 {
		owner := owners[0]
		chain = append(chain, owner.Kind+"/"+owner.Name)
		if owner.Kind != "ReplicaSet" {
			break
		}
		rs, err := c.client.AppsV1().ReplicaSets(namespace).Get(ctx, owner.Name, metav1.GetOptions{})
		if err != nil || len(rs.OwnerReferences) == 0 {
			break
		}
		owners = rs.OwnerReferences
	}
	return strings.Join(chain, " -> "), nil
}

type conditionSummary struct {
	Type    string `json:"type"`
	Status  string `json:"status"`
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
}

type terminationSummary struct {
	Reason     string       `json:"reason,omitempty"`
	Message    string       `json:"message,omitempty"`
	ExitCode   int32        `json:"exitCode"`
	Signal     int32        `json:"signal,omitempty"`
	StartedAt  *metav1.Time `json:"startedAt,omitempty"`
	FinishedAt *metav1.Time `json:"finishedAt,omitempty"`
}

type resourceRequirementsSummary struct {
	Requests map[string]string `json:"requests,omitempty"`
	Limits   map[string]string `json:"limits,omitempty"`
}

type containerSummary struct {
	Name            string                       `json:"name"`
	Image           string                       `json:"image"`
	Ready           bool                         `json:"ready"`
	RestartCount    int32                        `json:"restartCount"`
	State           string                       `json:"state"`
	Reason          string                       `json:"reason,omitempty"`
	Message         string                       `json:"message,omitempty"`
	StartedAt       *metav1.Time                 `json:"startedAt,omitempty"`
	Termination     *terminationSummary          `json:"termination,omitempty"`
	LastTermination *terminationSummary          `json:"lastTermination,omitempty"`
	Resources       *resourceRequirementsSummary `json:"resources,omitempty"`
}

func summarizePod(pod *corev1.Pod) any {
	containerResources := make(map[string]corev1.ResourceRequirements, len(pod.Spec.Containers))
	for _, container := range pod.Spec.Containers {
		containerResources[container.Name] = container.Resources
	}
	initContainerResources := make(map[string]corev1.ResourceRequirements, len(pod.Spec.InitContainers))
	for _, container := range pod.Spec.InitContainers {
		initContainerResources[container.Name] = container.Resources
	}
	containers := summarizeContainerStatuses(pod.Status.ContainerStatuses, containerResources)
	initContainers := summarizeContainerStatuses(pod.Status.InitContainerStatuses, initContainerResources)
	conditions := make([]conditionSummary, 0, len(pod.Status.Conditions))
	for _, condition := range pod.Status.Conditions {
		conditions = append(conditions, conditionSummary{Type: string(condition.Type), Status: string(condition.Status), Reason: condition.Reason, Message: condition.Message})
	}
	return struct {
		Name           string                  `json:"name"`
		Namespace      string                  `json:"namespace"`
		Phase          corev1.PodPhase         `json:"phase"`
		Reason         string                  `json:"reason,omitempty"`
		Message        string                  `json:"message,omitempty"`
		QoSClass       corev1.PodQOSClass      `json:"qosClass,omitempty"`
		Node           string                  `json:"node,omitempty"`
		PodIP          string                  `json:"podIP,omitempty"`
		CreatedAt      metav1.Time             `json:"createdAt"`
		Owners         []metav1.OwnerReference `json:"owners,omitempty"`
		Conditions     []conditionSummary      `json:"conditions,omitempty"`
		InitContainers []containerSummary      `json:"initContainers,omitempty"`
		Containers     []containerSummary      `json:"containers,omitempty"`
	}{pod.Name, pod.Namespace, pod.Status.Phase, pod.Status.Reason, pod.Status.Message, pod.Status.QOSClass, pod.Spec.NodeName, pod.Status.PodIP, pod.CreationTimestamp, pod.OwnerReferences, conditions, initContainers, containers}
}

func summarizeContainerStatuses(statuses []corev1.ContainerStatus, resources map[string]corev1.ResourceRequirements) []containerSummary {
	containers := make([]containerSummary, 0, len(statuses))
	for _, status := range statuses {
		state, reason, message, startedAt, termination := containerState(status.State)
		containers = append(containers, containerSummary{
			Name:            status.Name,
			Image:           status.Image,
			Ready:           status.Ready,
			RestartCount:    status.RestartCount,
			State:           state,
			Reason:          reason,
			Message:         message,
			StartedAt:       startedAt,
			Termination:     termination,
			LastTermination: summarizeTermination(status.LastTerminationState.Terminated),
			Resources:       summarizeResourceRequirements(resources[status.Name]),
		})
	}
	return containers
}

func summarizeTermination(terminated *corev1.ContainerStateTerminated) *terminationSummary {
	if terminated == nil {
		return nil
	}
	return &terminationSummary{
		Reason:     terminated.Reason,
		Message:    terminated.Message,
		ExitCode:   terminated.ExitCode,
		Signal:     terminated.Signal,
		StartedAt:  nonZeroTime(terminated.StartedAt),
		FinishedAt: nonZeroTime(terminated.FinishedAt),
	}
}

func nonZeroTime(value metav1.Time) *metav1.Time {
	if value.IsZero() {
		return nil
	}
	return &value
}

func summarizeResourceRequirements(resources corev1.ResourceRequirements) *resourceRequirementsSummary {
	requests := summarizeResourceList(resources.Requests)
	limits := summarizeResourceList(resources.Limits)
	if len(requests) == 0 && len(limits) == 0 {
		return nil
	}
	return &resourceRequirementsSummary{Requests: requests, Limits: limits}
}

func summarizeResourceList(resources corev1.ResourceList) map[string]string {
	if len(resources) == 0 {
		return nil
	}
	values := make(map[string]string, len(resources))
	for name, quantity := range resources {
		values[string(name)] = quantity.String()
	}
	return values
}

func summarizeDeployment(value *appsv1.Deployment) any {
	conditions := make([]conditionSummary, 0, len(value.Status.Conditions))
	for _, condition := range value.Status.Conditions {
		conditions = append(conditions, conditionSummary{Type: string(condition.Type), Status: string(condition.Status), Reason: condition.Reason, Message: condition.Message})
	}
	return map[string]any{"name": value.Name, "namespace": value.Namespace, "generation": value.Generation, "observedGeneration": value.Status.ObservedGeneration, "replicas": value.Status.Replicas, "readyReplicas": value.Status.ReadyReplicas, "availableReplicas": value.Status.AvailableReplicas, "unavailableReplicas": value.Status.UnavailableReplicas, "conditions": conditions}
}

func summarizeStatefulSet(value *appsv1.StatefulSet) any {
	conditions := make([]conditionSummary, 0, len(value.Status.Conditions))
	for _, condition := range value.Status.Conditions {
		conditions = append(conditions, conditionSummary{Type: string(condition.Type), Status: string(condition.Status), Reason: condition.Reason, Message: condition.Message})
	}
	return map[string]any{"name": value.Name, "namespace": value.Namespace, "generation": value.Generation, "observedGeneration": value.Status.ObservedGeneration, "replicas": value.Status.Replicas, "readyReplicas": value.Status.ReadyReplicas, "currentReplicas": value.Status.CurrentReplicas, "updatedReplicas": value.Status.UpdatedReplicas, "conditions": conditions}
}

func summarizeDaemonSet(value *appsv1.DaemonSet) any {
	conditions := make([]conditionSummary, 0, len(value.Status.Conditions))
	for _, condition := range value.Status.Conditions {
		conditions = append(conditions, conditionSummary{Type: string(condition.Type), Status: string(condition.Status), Reason: condition.Reason, Message: condition.Message})
	}
	return map[string]any{"name": value.Name, "namespace": value.Namespace, "generation": value.Generation, "observedGeneration": value.Status.ObservedGeneration, "desiredNumberScheduled": value.Status.DesiredNumberScheduled, "numberReady": value.Status.NumberReady, "numberAvailable": value.Status.NumberAvailable, "numberUnavailable": value.Status.NumberUnavailable, "updatedNumberScheduled": value.Status.UpdatedNumberScheduled, "conditions": conditions}
}

func summarizeNode(value *corev1.Node) any {
	conditions := make([]conditionSummary, 0, len(value.Status.Conditions))
	for _, condition := range value.Status.Conditions {
		conditions = append(conditions, conditionSummary{Type: string(condition.Type), Status: string(condition.Status), Reason: condition.Reason, Message: condition.Message})
	}
	return map[string]any{"name": value.Name, "unschedulable": value.Spec.Unschedulable, "conditions": conditions, "capacity": value.Status.Capacity, "allocatable": value.Status.Allocatable}
}

func containerState(state corev1.ContainerState) (string, string, string, *metav1.Time, *terminationSummary) {
	if state.Waiting != nil {
		return "waiting", state.Waiting.Reason, state.Waiting.Message, nil, nil
	}
	if state.Terminated != nil {
		return "terminated", state.Terminated.Reason, state.Terminated.Message, nil, summarizeTermination(state.Terminated)
	}
	if state.Running != nil {
		return "running", "", "", nonZeroTime(state.Running.StartedAt), nil
	}
	return "unknown", "", "", nil, nil
}

func boundedJSON(value any) (string, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	if len(data) > maxEvidenceBytes {
		return "", fmt.Errorf("resource summary exceeds evidence limit")
	}
	return string(data), nil
}

func canonicalKind(kind string) string {
	switch strings.ToLower(kind) {
	case "pod", "pods":
		return "Pod"
	case "deployment", "deployments":
		return "Deployment"
	case "statefulset", "statefulsets":
		return "StatefulSet"
	case "daemonset", "daemonsets":
		return "DaemonSet"
	case "node", "nodes":
		return "Node"
	case "kustomization", "kustomizations":
		return "Kustomization"
	case "helmrelease", "helmreleases":
		return "HelmRelease"
	default:
		return kind
	}
}
