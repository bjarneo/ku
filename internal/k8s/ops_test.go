package k8s

import (
	"context"
	"strings"
	"testing"
)

func TestApplyRejectsNamespaceChange(t *testing.T) {
	res := ResourceInfo{Resource: "pods", Kind: "Pod", Namespaced: true}
	tests := []struct {
		name string
		yaml string
	}{
		{
			name: "changed namespace",
			yaml: "apiVersion: v1\nkind: Pod\nmetadata:\n  name: api\n  namespace: other\n",
		},
		{
			name: "removed namespace",
			yaml: "apiVersion: v1\nkind: Pod\nmetadata:\n  name: api\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := (&Client{}).Apply(context.Background(), res, "default", "api", []byte(tt.yaml))
			if err == nil {
				t.Fatal("Apply succeeded after namespace change")
			}
			if !strings.Contains(err.Error(), "namespace") {
				t.Fatalf("Apply error = %q, want namespace rejection", err)
			}
		})
	}
}

func TestPodSelectorFromObject(t *testing.T) {
	depRes := ResourceInfo{Group: "apps", Resource: "deployments", Kind: "Deployment", Namespaced: true}
	svcRes := ResourceInfo{Resource: "services", Kind: "Service", Namespaced: true}

	sel, err := podSelectorFromObject(depRes, map[string]any{
		"spec": map[string]any{
			"selector": map[string]any{
				"matchLabels": map[string]any{"app": "api", "tier": "backend"},
			},
		},
	})
	if err != nil || sel != "app=api,tier=backend" {
		t.Fatalf("deployment selector = (%q, %v), want app=api,tier=backend", sel, err)
	}

	sel, err = podSelectorFromObject(svcRes, map[string]any{
		"spec": map[string]any{
			"selector": map[string]any{"app": "web"},
		},
	})
	if err != nil || sel != "app=web" {
		t.Fatalf("service selector = (%q, %v), want app=web", sel, err)
	}

	if _, err := podSelectorFromObject(svcRes, map[string]any{"spec": map[string]any{}}); err == nil {
		t.Fatal("expected error for service without selector")
	}
}
