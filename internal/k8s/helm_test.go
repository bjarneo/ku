package k8s

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func encodeTestHelmRelease(t *testing.T, payload string) []byte {
	t.Helper()
	var gzBuf bytes.Buffer
	gz := gzip.NewWriter(&gzBuf)
	if _, err := gz.Write([]byte(payload)); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return []byte(base64.StdEncoding.EncodeToString(gzBuf.Bytes()))
}

func TestListAndFormatHelmReleases(t *testing.T) {
	rev1 := encodeTestHelmRelease(t, `{"name":"web","namespace":"prod","version":1,"info":{"status":"superseded","description":"Install complete"},"chart":{"metadata":{"name":"nginx","version":"1.0.0","appVersion":"1.25"}}}`)
	rev2 := encodeTestHelmRelease(t, `{"name":"web","namespace":"prod","version":2,"info":{"status":"deployed","description":"Upgrade complete"},"chart":{"metadata":{"name":"nginx","version":"1.1.0","appVersion":"1.27"}},"config":{"replicaCount":3},"manifest":"apiVersion: v1\nkind: Service\nmetadata:\n  name: web"}`)

	cs := fake.NewSimpleClientset(
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "sh.helm.release.v1.web.v1", Namespace: "prod", Labels: map[string]string{"owner": "helm"}},
			Type:       "helm.sh/release.v1",
			Data:       map[string][]byte{"release": rev1},
		},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "sh.helm.release.v1.web.v2", Namespace: "prod", Labels: map[string]string{"owner": "helm"}},
			Type:       "helm.sh/release.v1",
			Data:       map[string][]byte{"release": rev2},
		},
	)
	cl := &Client{clientset: cs}
	rels, err := cl.ListHelmReleases(context.Background(), "")
	if err != nil {
		t.Fatalf("ListHelmReleases: %v", err)
	}
	if len(rels) != 1 {
		t.Fatalf("got %d releases, want 1", len(rels))
	}
	r := rels[0]
	if r.Name != "web" || r.Revision != 2 || r.Status != "deployed" || len(r.History) != 2 {
		t.Fatalf("unexpected release: %+v", r)
	}
	text := FormatHelmRelease(r)
	for _, want := range []string{"Release:", "web", "nginx-1.1.0", "rev 2", "rev 1", "replicaCount: 3", "kind: Service"} {
		if !strings.Contains(text, want) {
			t.Errorf("FormatHelmRelease missing %q:\n%s", want, text)
		}
	}
}
