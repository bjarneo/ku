package k8s

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestParseAndApplyManifest(t *testing.T) {
	manifest := []byte(`
apiVersion: v1
kind: ConfigMap
metadata:
  name: app-cfg
data:
  key: val
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: api
  namespace: prod
spec:
  replicas: 2
`)
	docs, err := ParseManifestDocs(manifest)
	if err != nil {
		t.Fatalf("ParseManifestDocs: %v", err)
	}
	if len(docs) != 2 {
		t.Fatalf("got %d docs, want 2", len(docs))
	}

	scheme := runtime.NewScheme()
	dyn := dynfake.NewSimpleDynamicClientWithCustomListKinds(scheme, map[schema.GroupVersionResource]string{
		{Group: "", Version: "v1", Resource: "configmaps"}:      "ConfigMapList",
		{Group: "apps", Version: "v1", Resource: "deployments"}: "DeploymentList",
	})
	var patched []string
	dyn.PrependReactor("patch", "*", func(action k8stesting.Action) (bool, runtime.Object, error) {
		pa := action.(k8stesting.PatchAction)
		patched = append(patched, pa.GetNamespace()+"/"+pa.GetResource().Resource+"/"+pa.GetName())
		return true, nil, nil
	})
	reg := NewRegistry([]ResourceInfo{
		{Resource: "configmaps", Version: "v1", Kind: "ConfigMap", Namespaced: true},
		{Resource: "deployments", Group: "apps", Version: "v1", Kind: "Deployment", Namespaced: true},
	})
	cl := &Client{dynamic: dyn, registry: reg}

	applied, err := cl.ApplyManifest(context.Background(), "staging", manifest)
	if err != nil {
		t.Fatalf("ApplyManifest: %v", err)
	}
	wantApplied := []string{"configmap/app-cfg", "deployment/api"}
	if !reflect.DeepEqual(applied, wantApplied) {
		t.Fatalf("applied = %v, want %v", applied, wantApplied)
	}
	wantPatched := []string{"staging/configmaps/app-cfg", "prod/deployments/api"}
	if !reflect.DeepEqual(patched, wantPatched) {
		t.Fatalf("patched = %v, want %v", patched, wantPatched)
	}

	// Reject malformed manifest missing name.
	if _, err := ParseManifestDocs([]byte("apiVersion: v1\nkind: ConfigMap\nmetadata: {}\n")); err == nil || !strings.Contains(err.Error(), "metadata.name") {
		t.Fatalf("expected missing name error, got %v", err)
	}
}
