package k8s

import (
	"context"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const maxObjectEvents = 15

// ObjectEvent is one recent Kubernetes event associated with a single object.
type ObjectEvent struct {
	Age     string
	Type    string // "Warning" or "Normal"
	Reason  string
	Message string
	Count   int
}

// ObjectEvents fetches recent Kubernetes events targeting the named object,
// sorted newest-first and deduplicated by (type, reason, message).
func (c *Client) ObjectEvents(ctx context.Context, res ResourceInfo, namespace, name string) ([]ObjectEvent, error) {
	if name == "" || c.clientset == nil {
		return nil, nil
	}
	ns := ""
	if res.Namespaced {
		ns = namespace
	}
	sel := "involvedObject.name=" + name
	if res.Kind != "" {
		sel += ",involvedObject.kind=" + res.Kind
	}
	list, err := c.clientset.CoreV1().Events(ns).List(ctx, metav1.ListOptions{
		FieldSelector: sel,
		Limit:         100,
	})
	if err != nil {
		return nil, err
	}
	return summarizeObjectEvents(list.Items, maxObjectEvents), nil
}

func summarizeObjectEvents(items []corev1.Event, limit int) []ObjectEvent {
	if len(items) == 0 {
		return nil
	}
	sorted := make([]corev1.Event, len(items))
	copy(sorted, items)
	sort.Slice(sorted, func(i, j int) bool {
		return eventTime(&sorted[i]).After(eventTime(&sorted[j]))
	})

	seen := make(map[string]int, len(sorted))
	out := make([]ObjectEvent, 0, min(len(sorted), limit))
	for i := range sorted {
		e := &sorted[i]
		msg := strings.Join(strings.Fields(e.Message), " ")
		cnt := int(e.Count)
		if cnt < 1 {
			cnt = 1
		}
		key := e.Type + "|" + e.Reason + "|" + msg
		if idx, ok := seen[key]; ok {
			out[idx].Count += cnt
			continue
		}
		if len(out) >= limit {
			continue
		}
		seen[key] = len(out)
		out = append(out, ObjectEvent{
			Age:     ageString(eventTime(e)),
			Type:    e.Type,
			Reason:  e.Reason,
			Message: msg,
			Count:   cnt,
		})
	}
	return out
}
