package kubernetes

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/mvaldes14/nerv/internal/investigation"
)

// Exercise real client-go request paths, selectors, response decoding and
// aggregated API errors without a live cluster or external metrics backend.
func TestNodeToolsHTTPIntegration(t *testing.T) {
	for _, mode := range []string{"success", "partial", "forbidden", "unavailable", "missing"} {
		t.Run(mode, func(t *testing.T) {
			node := nodeFixture("edge-1", corev1.ConditionTrue)
			node.Labels = map[string]string{"pool": "edge"}
			other := nodeFixture("edge-2", corev1.ConditionFalse)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				send := func(value any) { _ = json.NewEncoder(w).Encode(value) }
				if r.Method != http.MethodGet {
					t.Errorf("non-read-only request: %s %s", r.Method, r.URL)
				}
				q := r.URL.Query()
				switch r.URL.Path {
				case "/api/v1/nodes":
					if q.Get("limit") != "1000" || (q.Get("fieldSelector") != "" && (q.Get("fieldSelector") != "metadata.name=edge-1" || q.Get("labelSelector") != "pool=edge")) {
						t.Errorf("unexpected node list options: %v", q)
					}
					items := []corev1.Node{*node, *other}
					meta := metav1.ListMeta{}
					if mode == "partial" {
						meta.Continue = "next-nodes"
					}
					send(corev1.NodeList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "NodeList"}, ListMeta: meta, Items: items})
				case "/api/v1/nodes/edge-1":
					copy := node.DeepCopy()
					copy.TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: "Node"}
					send(copy)
				case "/apis/metrics.k8s.io/v1beta1/nodes", "/apis/metrics.k8s.io/v1beta1/nodes/edge-1":
					var apiErr *apierrors.StatusError
					switch mode {
					case "forbidden":
						apiErr = apierrors.NewForbidden(nodeMetricsGVR.GroupResource(), "edge-1", fmt.Errorf("private authorization detail"))
					case "unavailable":
						apiErr = apierrors.NewGenericServerResponse(404, "get", nodeMetricsGVR.GroupResource(), "", "", 0, false)
					case "missing":
						apiErr = apierrors.NewNotFound(nodeMetricsGVR.GroupResource(), "edge-1")
					}
					if apiErr != nil {
						status := apiErr.ErrStatus
						status.TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}
						w.WriteHeader(int(status.Code))
						send(status)
						return
					}
					sample := nodeSample(node.Name, "500m", "1Gi", time.Now())
					if strings.HasSuffix(r.URL.Path, "/edge-1") {
						send(sample)
						return
					}
					if q.Get("limit") != "1000" {
						t.Errorf("unexpected Metrics API list options: %v", q)
					}
					metadata := map[string]any{}
					if mode == "partial" {
						metadata["continue"] = "next-samples"
					}
					send(map[string]any{"apiVersion": "metrics.k8s.io/v1beta1", "kind": "NodeMetricsList", "metadata": metadata, "items": []any{sample}})
				case "/api/v1/namespaces/apps/pods":
					if q.Get("fieldSelector") != "spec.nodeName=edge-1" || q.Get("labelSelector") != "app=web" || q.Get("limit") != "1000" {
						t.Errorf("unexpected pod list options: %v", q)
					}
					controller := true
					pods := []corev1.Pod{{
						ObjectMeta: metav1.ObjectMeta{Name: "web-0", Namespace: "apps", OwnerReferences: []metav1.OwnerReference{{Kind: "StatefulSet", Name: "web", Controller: &controller}}},
						Spec:       corev1.PodSpec{NodeName: node.Name},
						Status:     corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}, ContainerStatuses: []corev1.ContainerStatus{{Name: "app", Ready: true, RestartCount: 3}}},
					}, {ObjectMeta: metav1.ObjectMeta{Name: "web-1", Namespace: "apps"}, Spec: corev1.PodSpec{NodeName: other.Name}}}
					send(corev1.PodList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "PodList"}, ListMeta: metav1.ListMeta{Continue: "more-pods"}, Items: pods})
				default:
					t.Errorf("unexpected request: %s", r.URL)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			cfg := &rest.Config{Host: server.URL}
			core, err := kubernetes.NewForConfig(cfg)
			if err != nil {
				t.Fatal(err)
			}
			metrics, err := dynamic.NewForConfig(cfg)
			if err != nil {
				t.Fatal(err)
			}
			c := NewWithClients(core, metrics)

			switch mode {
			case "forbidden", "unavailable":
				res := runNodeTool(c, "get_node_metrics", `{"name":"edge-1"}`)
				want, status := investigation.EvidenceForbidden, 403
				if mode == "unavailable" {
					want, status = investigation.EvidenceUnavailable, 404
				}
				if res.Outcome != want || res.HTTPStatus != status || strings.Contains(res.Content, "private authorization detail") {
					t.Fatalf("unexpected failure: %+v", res)
				}
			case "missing":
				res := decodeNodeResult[nodeMetricsResult](t, runNodeTool(c, "get_node_metrics", `{"name":"edge-1"}`))
				if res.MissingNodeCount != 1 || res.MeasuredNodeCount != 0 || !res.CountComplete || res.Complete {
					t.Fatalf("unexpected missing sample coverage: %+v", res)
				}
			case "partial", "success":
				inv := decodeNodeResult[nodeInventoryResult](t, runNodeTool(c, "list_nodes", `{}`))
				if inv.CountComplete != (mode == "success") || inv.Truncated != (mode == "partial") || inv.ReadyCount != 1 || inv.NotReadyCount != 1 {
					t.Fatalf("unexpected inventory: %+v", inv)
				}
				res := decodeNodeResult[nodeMetricsListResult](t, runNodeTool(c, "list_node_metrics", `{"sort_by":"cpu_usage"}`))
				if res.FreshNodeCount != 1 || res.CountComplete != (mode == "success") || res.Complete || res.RankingComplete || res.RankableNodeCount != 1 {
					t.Fatalf("unexpected metrics coverage: %+v", res)
				}
				if mode == "partial" && (res.Items[1].SampleStatus != "unobserved" || res.MissingNodeCount != 0 || !res.Truncated) {
					t.Fatalf("unexpected partial response: %+v", res)
				}
				if mode == "success" {
					filtered := decodeNodeResult[nodeInventoryResult](t, runNodeTool(c, "list_nodes", `{"name":"edge-1","label_selector":"pool=edge"}`))
					if filtered.TotalNodeCount != 1 || filtered.Items[0].Name != "edge-1" {
						t.Fatalf("unexpected node selector result: %+v", filtered)
					}
					res := runNodeTool(c, "list_workloads", `{"namespace":"apps","kind":"pod","label_selector":"app=web","node_name":"edge-1","pod_status":"running"}`)
					pods := decodeNodeResult[workloadListResult](t, res)
					if pods.MatchedCount != 1 || pods.ReturnedCount != 1 || pods.CountComplete || !pods.Truncated || strings.Contains(res.Content, "web-1") {
						t.Fatalf("unexpected workload coverage: %s", res.Content)
					}
					for _, want := range []string{`"node":"edge-1"`, `"phase":"Running"`, `"ready":true`, `"restart_count":3`, `"workload":{"kind":"StatefulSet","namespace":"apps","name":"web"}`} {
						if !strings.Contains(res.Content, want) {
							t.Errorf("missing %s: %s", want, res.Content)
						}
					}
				}
			}
		})
	}
}

func TestNodeToolsHonorCanceledContext(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("received a request with a canceled client context")
	}))
	defer server.Close()
	core, err := kubernetes.NewForConfig(&rest.Config{Host: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res := NewWithClient(core).Execute(ctx, investigation.ToolCall{Function: investigation.ToolCallFunction{Name: "list_nodes", Arguments: `{}`}})
	if res.Error == "" {
		t.Fatalf("unexpected canceled response: %+v", res)
	}
}
