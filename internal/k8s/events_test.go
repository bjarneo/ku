package k8s

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestSummarizeObjectEventsOrdersNewestFirstAndDeduplicates(t *testing.T) {
	now := time.Now()
	items := []corev1.Event{
		{
			Type:          "Normal",
			Reason:        "Scheduled",
			Message:       "Successfully assigned default/api to node-1",
			Count:         1,
			LastTimestamp: metav1.NewTime(now.Add(-10 * time.Minute)),
		},
		{
			Type:          "Warning",
			Reason:        "BackOff",
			Message:       "Back-off restarting failed container",
			Count:         2,
			LastTimestamp: metav1.NewTime(now.Add(-2 * time.Minute)),
		},
		{
			Type:          "Warning",
			Reason:        "BackOff",
			Message:       "Back-off restarting failed container",
			Count:         3,
			LastTimestamp: metav1.NewTime(now.Add(-1 * time.Minute)),
		},
	}

	got := summarizeObjectEvents(items, 10)
	if len(got) != 2 {
		t.Fatalf("got %d events, want 2: %+v", len(got), got)
	}
	if got[0].Reason != "BackOff" || got[0].Count != 5 || got[0].Type != "Warning" {
		t.Fatalf("first event = %+v, want BackOff Warning count=5", got[0])
	}
	if got[1].Reason != "Scheduled" || got[1].Count != 1 {
		t.Fatalf("second event = %+v, want Scheduled count=1", got[1])
	}
}

func TestObjectEventsFetchesMatchingEvents(t *testing.T) {
	now := time.Now()
	cs := fake.NewSimpleClientset(&corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Name: "ev-1", Namespace: "prod"},
		InvolvedObject: corev1.ObjectReference{Kind: "Pod", Name: "api-0", Namespace: "prod"},
		Type:           "Warning",
		Reason:         "FailedMount",
		Message:        "secret missing",
		Count:          4,
		LastTimestamp:  metav1.NewTime(now.Add(-30 * time.Second)),
	})
	cl := &Client{clientset: cs}
	res := ResourceInfo{Resource: "pods", Kind: "Pod", Namespaced: true}

	events, err := cl.ObjectEvents(context.Background(), res, "prod", "api-0")
	if err != nil {
		t.Fatalf("ObjectEvents: %v", err)
	}
	if len(events) != 1 || events[0].Reason != "FailedMount" || events[0].Count != 4 {
		t.Fatalf("events = %+v, want 1 FailedMount event", events)
	}
}
