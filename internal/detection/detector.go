package detection

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicinformer "k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"

	"github.com/mvaldes14/nerv/internal/investigation"
	"github.com/mvaldes14/nerv/internal/telemetry"
)

type Acceptor interface {
	Accept(context.Context, investigation.Request) (investigation.Accepted, error)
}

type Clock interface {
	Now() time.Time
}

type Config struct {
	Persistence           time.Duration
	Cooldown              time.Duration
	Resync                time.Duration
	Workers               int
	QueueCapacity         int
	RestartThreshold      int32
	RestartWindow         time.Duration
	Namespaces            []string
	MaintenanceAnnotation string
	AcceptTimeout         time.Duration
	FluxEnabled           bool
	// Silence is checked before acceptance; admission also enforces it to
	// cover a maintenance change racing with this preliminary check.
	Silence func(context.Context) (investigation.DetectorSilence, error)
}

type Detector struct {
	factory            informers.SharedInformerFactory
	fluxFactory        dynamicinformer.DynamicSharedInformerFactory
	fluxKustomizations cache.SharedIndexInformer
	fluxHelmReleases   cache.SharedIndexInformer
	pods               cache.SharedIndexInformer
	deployments        cache.SharedIndexInformer
	statefulSets       cache.SharedIndexInformer
	daemonSets         cache.SharedIndexInformer
	acceptor           Acceptor
	tracker            *Tracker
	queue              *boundedQueue
	clock              Clock
	logger             *slog.Logger
	cfg                Config
	namespaces         map[string]struct{}
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

func New(client kubernetes.Interface, dynamicClient dynamic.Interface, acceptor Acceptor, cfg Config, logger *slog.Logger) (*Detector, error) {
	if client == nil || acceptor == nil {
		return nil, fmt.Errorf("Kubernetes client and investigation acceptor are required")
	}
	if cfg.Workers < 1 {
		cfg.Workers = 1
	}
	if cfg.QueueCapacity < 1 {
		cfg.QueueCapacity = 256
	}
	if cfg.Resync <= 0 {
		cfg.Resync = 30 * time.Second
	}
	if cfg.AcceptTimeout <= 0 {
		cfg.AcceptTimeout = 10 * time.Second
	}
	if cfg.RestartWindow <= 0 {
		cfg.RestartWindow = 10 * time.Minute
	}
	if logger == nil {
		logger = slog.Default()
	}
	namespaces := make(map[string]struct{}, len(cfg.Namespaces))
	for _, namespace := range cfg.Namespaces {
		if namespace = strings.TrimSpace(namespace); namespace != "" {
			namespaces[namespace] = struct{}{}
		}
	}
	factory := informers.NewSharedInformerFactory(client, cfg.Resync)
	d := &Detector{
		factory:      factory,
		pods:         factory.Core().V1().Pods().Informer(),
		deployments:  factory.Apps().V1().Deployments().Informer(),
		statefulSets: factory.Apps().V1().StatefulSets().Informer(),
		daemonSets:   factory.Apps().V1().DaemonSets().Informer(),
		acceptor:     acceptor,
		tracker:      NewTracker(cfg.Persistence, cfg.Cooldown),
		queue:        newBoundedQueue(cfg.QueueCapacity),
		clock:        realClock{},
		logger:       logger,
		cfg:          cfg,
		namespaces:   namespaces,
	}
	if cfg.FluxEnabled {
		if dynamicClient == nil {
			return nil, fmt.Errorf("dynamic Kubernetes client is required when Flux detection is enabled")
		}
		d.fluxFactory = dynamicinformer.NewDynamicSharedInformerFactory(dynamicClient, cfg.Resync)
		d.fluxKustomizations = d.fluxFactory.ForResource(schema.GroupVersionResource{Group: "kustomize.toolkit.fluxcd.io", Version: "v1", Resource: "kustomizations"}).Informer()
		d.fluxHelmReleases = d.fluxFactory.ForResource(schema.GroupVersionResource{Group: "helm.toolkit.fluxcd.io", Version: "v2", Resource: "helmreleases"}).Informer()
		if d.fluxFactory == nil || d.fluxKustomizations == nil || d.fluxHelmReleases == nil {
			return nil, fmt.Errorf("initialize Flux informer factory")
		}
	}
	if err := d.registerHandlers(); err != nil {
		return nil, err
	}
	return d, nil
}

func (d *Detector) registerHandlers() error {
	type informerRegistration struct {
		kind     string
		informer cache.SharedIndexInformer
	}
	items := []informerRegistration{
		{"pod", d.pods},
		{"deployment", d.deployments},
		{"statefulset", d.statefulSets},
		{"daemonset", d.daemonSets},
	}
	if d.cfg.FluxEnabled {
		items = append(items,
			informerRegistration{"flux-kustomization", d.fluxKustomizations},
			informerRegistration{"flux-helmrelease", d.fluxHelmReleases},
		)
	}
	for _, item := range items {
		kind := item.kind
		informer := item.informer
		_, err := informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
			AddFunc:    func(obj any) { d.enqueue(kind, obj) },
			UpdateFunc: func(_, obj any) { d.enqueue(kind, obj) },
			DeleteFunc: func(obj any) { d.enqueue(kind, obj) },
		})
		if err != nil {
			return fmt.Errorf("register %s informer handler: %w", kind, err)
		}
		if err := informer.SetWatchErrorHandler(func(_ *cache.Reflector, err error) {
			d.logger.Warn("Kubernetes informer watch failed; client-go will retry", "kind", kind, "error", err)
		}); err != nil {
			return fmt.Errorf("register %s watch error handler: %w", kind, err)
		}
	}
	return nil
}

func (d *Detector) Run(ctx context.Context) error {
	var workers sync.WaitGroup
	for range d.cfg.Workers {
		workers.Add(1)
		go func() {
			defer workers.Done()
			d.worker(ctx)
		}()
	}
	defer func() {
		d.queue.Close()
		workers.Wait()
	}()

	d.factory.Start(ctx.Done())
	syncFunctions := []cache.InformerSynced{d.pods.HasSynced, d.deployments.HasSynced, d.statefulSets.HasSynced, d.daemonSets.HasSynced}
	if d.cfg.FluxEnabled {
		d.fluxFactory.Start(ctx.Done())
		syncFunctions = append(syncFunctions, d.fluxKustomizations.HasSynced, d.fluxHelmReleases.HasSynced)
	}
	if !cache.WaitForCacheSync(ctx.Done(), syncFunctions...) {
		if ctx.Err() != nil {
			return nil
		}
		return fmt.Errorf("synchronize Kubernetes informer caches")
	}
	d.enqueueStore("pod", d.pods)
	d.enqueueStore("deployment", d.deployments)
	d.enqueueStore("statefulset", d.statefulSets)
	d.enqueueStore("daemonset", d.daemonSets)
	if d.cfg.FluxEnabled {
		d.enqueueStore("flux-kustomization", d.fluxKustomizations)
		d.enqueueStore("flux-helmrelease", d.fluxHelmReleases)
	}

	<-ctx.Done()
	return nil
}

func (d *Detector) enqueue(kind string, obj any) {
	key, err := cache.DeletionHandlingMetaNamespaceKeyFunc(obj)
	if err != nil {
		d.logger.Warn("discarding Kubernetes informer event", "kind", kind, "error", err)
		return
	}
	if !d.namespaceAllowed(key) {
		return
	}
	if !d.queue.Enqueue(kind + ":" + key) {
		telemetry.RecordDetectorQueue(context.Background(), "dropped", d.queue.Depth(), d.queue.Capacity(), 0)
		d.logger.Warn("autonomous detection queue full; later informer resync will reconcile state", "kind", kind, "resource", key)
		return
	}
	telemetry.RecordDetectorQueue(context.Background(), "enqueued", d.queue.Depth(), d.queue.Capacity(), 0)
}

func (d *Detector) enqueueStore(kind string, informer cache.SharedIndexInformer) {
	for _, obj := range informer.GetStore().List() {
		d.enqueue(kind, obj)
	}
}

func (d *Detector) worker(ctx context.Context) {
	for {
		key, wait, ok := d.queue.Next(ctx)
		if !ok {
			return
		}
		telemetry.RecordDetectorQueue(ctx, "dequeued", d.queue.Depth(), d.queue.Capacity(), wait.Seconds())
		d.process(ctx, key)
	}
}

func (d *Detector) process(ctx context.Context, key string) {
	kind, namespace, name, ok := splitQueueKey(key)
	if !ok {
		d.logger.Warn("discarding invalid autonomous detection queue key", "key", key)
		return
	}
	resource := kind + ":" + namespace + "/" + name
	var failures []Failure
	var err error
	rules := RuleConfig{
		RestartThreshold:      d.cfg.RestartThreshold,
		RestartWindow:         d.cfg.RestartWindow,
		Now:                   d.clock.Now(),
		MaintenanceAnnotation: d.cfg.MaintenanceAnnotation,
	}
	switch kind {
	case "pod":
		var value *corev1.Pod
		value, err = d.factory.Core().V1().Pods().Lister().Pods(namespace).Get(name)
		if err == nil {
			failures = EvaluatePod(value, rules)
		}
	case "deployment":
		var value *appsv1.Deployment
		value, err = d.factory.Apps().V1().Deployments().Lister().Deployments(namespace).Get(name)
		if err == nil {
			failures = EvaluateDeployment(value, rules)
		}
	case "statefulset":
		var value *appsv1.StatefulSet
		value, err = d.factory.Apps().V1().StatefulSets().Lister().StatefulSets(namespace).Get(name)
		if err == nil {
			failures = EvaluateStatefulSet(value, rules)
		}
	case "daemonset":
		var value *appsv1.DaemonSet
		value, err = d.factory.Apps().V1().DaemonSets().Lister().DaemonSets(namespace).Get(name)
		if err == nil {
			failures = EvaluateDaemonSet(value, rules)
		}
	case "flux-kustomization":
		var value *unstructured.Unstructured
		value, err = getUnstructured(d.fluxKustomizations, namespace, name)
		if err == nil {
			failures = EvaluateFluxResource(value, "Kustomization", rules)
		}
	case "flux-helmrelease":
		var value *unstructured.Unstructured
		value, err = getUnstructured(d.fluxHelmReleases, namespace, name)
		if err == nil {
			failures = EvaluateFluxResource(value, "HelmRelease", rules)
		}
	}
	if err != nil && !apierrors.IsNotFound(err) {
		d.logger.Warn("failed reading informer cache", "kind", kind, "namespace", namespace, "name", name, "error", err)
		return
	}
	for _, failure := range d.tracker.Reconcile(resource, failures, d.clock.Now()) {
		d.trigger(ctx, failure)
	}
}

func getUnstructured(informer cache.SharedIndexInformer, namespace, name string) (*unstructured.Unstructured, error) {
	value, exists, err := informer.GetStore().GetByKey(namespace + "/" + name)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, apierrors.NewNotFound(schema.GroupResource{Resource: "flux-resource"}, name)
	}
	resource, ok := value.(*unstructured.Unstructured)
	if !ok {
		return nil, fmt.Errorf("unexpected Flux informer object %T", value)
	}
	return resource, nil
}

func (d *Detector) trigger(ctx context.Context, failure Failure) {
	failureType := "Kubernetes failure"
	if strings.HasPrefix(failure.Identity, "flux-") {
		failureType = "Flux reconciliation failure"
	}
	request := investigation.Request{
		IdempotencyKey: investigation.CorrelationKey(&investigation.Target{
			Namespace: failure.Namespace,
			Kind:      failure.Kind,
			Name:      failure.Name,
			Container: failure.Container,
		}, failure.Identity),
		Question: boundedFailureText(fmt.Sprintf("Investigate autonomous %s: %s. %s", failureType, failure.Reason, failure.Summary), 299),
		Source:   investigation.SourceKubernetesDetector,
		Target: &investigation.Target{
			Namespace: failure.Namespace,
			Kind:      failure.Kind,
			Name:      failure.Name,
			Container: failure.Container,
		},
		Labels: map[string]string{"nerv_failure": failure.Identity},
	}
	acceptCtx, cancel := context.WithTimeout(ctx, d.cfg.AcceptTimeout)
	defer cancel()
	if d.cfg.Silence != nil {
		silence, err := d.cfg.Silence(acceptCtx)
		if err != nil || silence.Active {
			// Do not mark the condition triggered: informer resync will
			// reconsider still-present failures when maintenance ends.
			d.tracker.Complete(failure, false, d.clock.Now())
			if err != nil {
				d.logger.Warn("detector silence lookup failed; deferring investigation", "error", err, "kind", failure.Kind, "namespace", failure.Namespace, "name", failure.Name, "failure", failure.Identity)
			}
			return
		}
	}
	accepted, err := d.acceptor.Accept(acceptCtx, request)
	now := d.clock.Now()
	if err != nil {
		d.tracker.Complete(failure, false, now)
		var denied *investigation.AdmissionError
		if errors.As(err, &denied) && denied.Reason == investigation.DetectorSilencedReason {
			return
		}
		d.logger.Warn("autonomous investigation acceptance failed; next resync will retry", "kind", failure.Kind, "namespace", failure.Namespace, "name", failure.Name, "failure", failure.Identity, "error", err)
		return
	}
	d.tracker.Complete(failure, true, now)
	d.logger.Info("autonomous Kubernetes failure accepted", "incident_id", accepted.ID, "workflow_id", accepted.WorkflowID, "kind", failure.Kind, "namespace", failure.Namespace, "name", failure.Name, "failure", failure.Identity)
}

func (d *Detector) namespaceAllowed(key string) bool {
	if len(d.namespaces) == 0 {
		return true
	}
	slash := strings.IndexByte(key, '/')
	if slash <= 0 {
		return false
	}
	_, ok := d.namespaces[key[:slash]]
	return ok
}

func splitQueueKey(value string) (kind, namespace, name string, ok bool) {
	colon := -1
	for i := range value {
		if value[i] == ':' {
			colon = i
			break
		}
	}
	if colon <= 0 {
		return "", "", "", false
	}
	kind = value[:colon]
	key := value[colon+1:]
	slash := -1
	for i := range key {
		if key[i] == '/' {
			slash = i
			break
		}
	}
	if slash < 0 {
		return kind, "", key, key != ""
	}
	return kind, key[:slash], key[slash+1:], key[slash+1:] != ""
}

type queuedItem struct {
	key        string
	enqueuedAt time.Time
}

type boundedQueue struct {
	items   chan queuedItem
	mu      sync.Mutex
	pending map[string]struct{}
	closed  bool
}

func newBoundedQueue(capacity int) *boundedQueue {
	return &boundedQueue{items: make(chan queuedItem, capacity), pending: make(map[string]struct{})}
}

func (q *boundedQueue) Enqueue(key string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return false
	}
	if _, ok := q.pending[key]; ok {
		return true
	}
	select {
	case q.items <- queuedItem{key: key, enqueuedAt: time.Now()}:
		q.pending[key] = struct{}{}
		return true
	default:
		return false
	}
}

func (q *boundedQueue) Next(ctx context.Context) (string, time.Duration, bool) {
	select {
	case <-ctx.Done():
		return "", 0, false
	case item, ok := <-q.items:
		if !ok {
			return "", 0, false
		}
		q.mu.Lock()
		delete(q.pending, item.key)
		q.mu.Unlock()
		return item.key, time.Since(item.enqueuedAt), true
	}
}

func (q *boundedQueue) Depth() int { return len(q.items) }

func (q *boundedQueue) Capacity() int { return cap(q.items) }

func (q *boundedQueue) Close() {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return
	}
	q.closed = true
	close(q.items)
}
