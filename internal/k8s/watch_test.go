package k8s

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"k8s.io/client-go/rest"
)

func TestWatchChangesEmitsAndIgnoresBookmarks(t *testing.T) {
	var gotPath, gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		flusher, _ := w.(http.Flusher)
		fmt.Fprintln(w, `{"type":"BOOKMARK","object":{}}`)
		if flusher != nil {
			flusher.Flush()
		}
		fmt.Fprintln(w, `{"type":"MODIFIED","object":{}}`)
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer srv.Close()

	cl := &Client{
		restConfig: &rest.Config{Host: srv.URL},
		httpClient: srv.Client(),
	}
	res := ResourceInfo{Resource: "pods", Version: "v1", Namespaced: true}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	ch, err := cl.WatchChanges(ctx, res, "default", "spec.nodeName=n1", "app=api", "42")
	if err != nil {
		t.Fatalf("WatchChanges: %v", err)
	}
	select {
	case _, ok := <-ch:
		if !ok {
			t.Fatal("watch channel closed without emitting MODIFIED event")
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for watch signal")
	}
	// Channel closes cleanly after server finishes.
	select {
	case _, ok := <-ch:
		if ok {
			t.Fatal("expected channel to close after single MODIFIED event")
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for watch channel close")
	}

	if gotPath != "/api/v1/namespaces/default/pods" {
		t.Fatalf("path = %q", gotPath)
	}
	for _, want := range []string{"watch=true", "resourceVersion=42", "fieldSelector=spec.nodeName%3Dn1", "labelSelector=app%3Dapi"} {
		if !containsQuery(gotQuery, want) {
			t.Fatalf("query %q missing %q", gotQuery, want)
		}
	}
}

func containsQuery(q, sub string) bool {
	for _, part := range splitAmp(q) {
		if part == sub {
			return true
		}
	}
	return false
}

func splitAmp(s string) []string {
	var out []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '&' {
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	out = append(out, s[start:])
	return out
}
