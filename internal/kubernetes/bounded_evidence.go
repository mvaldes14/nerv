package kubernetes

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
)

func encodeFluxListOutput(value fluxListResult, maxBytes int) (string, error) {
	return encodeBoundedDetailRows(maxBytes, len(value.Items), func(n int) any {
		candidate := value
		candidate.Items = value.Items[:n]
		candidate.ReturnedCount = n
		candidate.Truncated = value.Truncated || n < len(value.Items)
		return candidate
	})
}

func encodeBoundedDetailRows(maxBytes, rows int, build func(int) any) (string, error) {
	low, high := 0, rows
	var best []byte
	for low <= high {
		middle := low + (high-low)/2
		data, err := json.Marshal(map[string]any{"ok": true, "result": build(middle)})
		if err != nil {
			return "", err
		}
		if len(data) <= maxBytes {
			best = data
			low = middle + 1
		} else {
			high = middle - 1
		}
	}
	if len(best) == 0 {
		return "", fmt.Errorf("max_bytes too small for structured tool metadata")
	}
	return string(best), nil
}

type resourceEvent struct {
	Namespace    string     `json:"namespace"`
	InvolvedKind string     `json:"involved_kind"`
	InvolvedName string     `json:"involved_name"`
	Type         string     `json:"type"`
	Reason       string     `json:"reason"`
	Message      string     `json:"message"`
	Count        int32      `json:"count"`
	LastObserved *time.Time `json:"last_timestamp,omitempty"`
}

type resourceEventResult struct {
	Namespace     string          `json:"namespace"`
	Kind          string          `json:"kind"`
	Name          string          `json:"name"`
	ObservedAt    time.Time       `json:"observed_at"`
	MatchedCount  int             `json:"matched_count"`
	ReturnedCount int             `json:"returned_count"`
	CountComplete bool            `json:"count_complete"`
	Truncated     bool            `json:"truncated"`
	Items         []resourceEvent `json:"items"`
}

func (c *Client) listResourceEvents(ctx context.Context, args resourceArgs) (resourceEventResult, error) {
	kind := canonicalKind(args.Kind)
	selector := fields.AndSelectors(fields.OneTermEqualSelector("involvedObject.name", args.Name), fields.OneTermEqualSelector("involvedObject.kind", kind)).String()
	list, err := c.client.CoreV1().Events(args.Namespace).List(ctx, metav1.ListOptions{FieldSelector: selector, Limit: 1000})
	if err != nil {
		return resourceEventResult{}, err
	}
	result := resourceEventResult{Namespace: args.Namespace, Kind: kind, Name: args.Name, ObservedAt: time.Now().UTC(), CountComplete: list.Continue == "", Items: []resourceEvent{}}
	for _, event := range list.Items {
		if event.InvolvedObject.Name != args.Name || event.InvolvedObject.Kind != kind {
			continue
		}
		if args.Namespace != "" && event.Namespace != args.Namespace {
			continue
		}
		item := resourceEvent{Namespace: event.Namespace, InvolvedKind: kind, InvolvedName: args.Name, Type: event.Type, Reason: event.Reason, Message: event.Message, Count: event.Count}
		last := event.LastTimestamp.Time
		if last.IsZero() {
			last = event.EventTime.Time
		}
		if last.IsZero() {
			last = event.CreationTimestamp.Time
		}
		if !last.IsZero() {
			item.LastObserved = &last
		}
		result.MatchedCount++
		if len(result.Items) < maxDiscoveryItems {
			result.Items = append(result.Items, item)
		}
	}
	result.ReturnedCount = len(result.Items)
	result.Truncated = result.ReturnedCount < result.MatchedCount
	return result, nil
}

func encodeResourceEventOutput(value resourceEventResult, maxBytes int) (string, error) {
	return encodeBoundedDetailRows(maxBytes, len(value.Items), func(n int) any {
		candidate := value
		candidate.Items = value.Items[:n]
		candidate.ReturnedCount = n
		candidate.Truncated = value.Truncated || n < len(value.Items)
		return candidate
	})
}

type podLogSample struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	Container string `json:"container"`
	Previous  bool   `json:"previous"`
	TailLines int64  `json:"requested_tail_lines"`
	Text      string `json:"text"`
	Truncated bool   `json:"truncated"`
}

func encodeLogSample(args logArgs, previous bool, text string, sourceClipped bool) (string, error) {
	normalized := strings.ToValidUTF8(text, "�")
	runes := []rune(normalized)
	return encodeBoundedDetailRows(args.MaxBytes, len(runes), func(n int) any {
		return podLogSample{
			Namespace: args.Namespace, Name: args.Name, Container: args.Container,
			Previous: previous, TailLines: args.TailLines, Text: string(runes[len(runes)-n:]),
			Truncated: sourceClipped || normalized != text || n < len(runes),
		}
	})
}
