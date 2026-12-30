package k8s

import (
	"strings"
	"testing"
)

func TestFormatDescribePodAndEvents(t *testing.T) {
	obj := map[string]any{
		"kind": "Pod",
		"metadata": map[string]any{
			"name":      "api-7d9",
			"namespace": "prod",
			"labels":    map[string]any{"app": "api"},
			"annotations": map[string]any{
				"kubectl.kubernetes.io/last-applied-configuration": `{"big":"blob"}`,
				"team": "platform",
			},
			"ownerReferences": []any{
				map[string]any{"kind": "ReplicaSet", "name": "api-rs"},
			},
		},
		"spec": map[string]any{
			"nodeName":           "node-1",
			"serviceAccountName": "api-sa",
			"containers": []any{
				map[string]any{
					"name":  "web",
					"image": "nginx:1.27",
					"ports": []any{map[string]any{"containerPort": 8080, "protocol": "TCP"}},
					"resources": map[string]any{
						"requests": map[string]any{"cpu": "100m", "memory": "128Mi"},
						"limits":   map[string]any{"cpu": "500m", "memory": "512Mi"},
					},
					"volumeMounts": []any{
						map[string]any{"name": "cfg", "mountPath": "/etc/cfg", "readOnly": true},
					},
				},
			},
			"volumes": []any{
				map[string]any{"name": "cfg", "configMap": map[string]any{"name": "api-cfg"}},
			},
			"tolerations": []any{
				map[string]any{"key": "dedicated", "value": "web", "effect": "NoSchedule"},
			},
		},
		"status": map[string]any{
			"phase":    "Running",
			"podIP":    "10.0.0.5",
			"qosClass": "Burstable",
			"containerStatuses": []any{
				map[string]any{
					"name":         "web",
					"ready":        true,
					"restartCount": 2,
					"state":        map[string]any{"running": map[string]any{"startedAt": "2026-01-01T00:00:00Z"}},
				},
			},
			"conditions": []any{
				map[string]any{"type": "Ready", "status": "True"},
			},
		},
	}
	events := []ObjectEvent{
		{Type: "Warning", Reason: "BackOff", Age: "2m", Message: "Back-off restarting failed container", Count: 3},
	}
	usage := &PodUsage{CPUUsedMilli: 250, MemUsedBytes: 256 * 1024 * 1024}

	out := FormatDescribe(ResourceInfo{Resource: "pods", Kind: "Pod", Namespaced: true}, obj, events, usage)

	for _, want := range []string{
		"Name:            api-7d9",
		"Namespace:       prod",
		"Controlled By:   ReplicaSet/api-rs",
		"Node:            node-1",
		"Live Usage:      cpu=250m  memory=256Mi",
		"Image:          nginx:1.27",
		"/etc/cfg from cfg (ro)",
		"dedicated=web:NoSchedule",
		"Warning  BackOff",
		"(x3)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("FormatDescribe output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "last-applied-configuration") {
		t.Fatalf("FormatDescribe should omit noisy last-applied-configuration annotation:\n%s", out)
	}
}
