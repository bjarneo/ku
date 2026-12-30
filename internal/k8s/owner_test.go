package k8s

import "testing"

func TestOwnerTargetFromObject(t *testing.T) {
	podRes := ResourceInfo{Resource: "pods", Kind: "Pod", Namespaced: true}
	pvcRes := ResourceInfo{Resource: "persistentvolumeclaims", Kind: "PersistentVolumeClaim", Namespaced: true}
	svcRes := ResourceInfo{Resource: "services", Kind: "Service", Namespaced: true}

	t.Run("prefers controller ownerReference", func(t *testing.T) {
		obj := map[string]any{
			"metadata": map[string]any{
				"ownerReferences": []any{
					map[string]any{"kind": "Other", "name": "other-1"},
					map[string]any{"kind": "ReplicaSet", "name": "api-abc", "controller": true},
				},
			},
		}
		got, err := ownerTargetFromObject(podRes, "prod", "api-abc-xyz", obj)
		if err != nil {
			t.Fatal(err)
		}
		if got.ResourceQuery != "ReplicaSet" || got.Namespace != "prod" || got.Name != "api-abc" {
			t.Fatalf("got = %+v", got)
		}
	})

	t.Run("PVC jumps to bound PV", func(t *testing.T) {
		obj := map[string]any{"spec": map[string]any{"volumeName": "pv-01"}}
		got, err := ownerTargetFromObject(pvcRes, "default", "data-0", obj)
		if err != nil {
			t.Fatal(err)
		}
		if got.ResourceQuery != "persistentvolumes" || got.Name != "pv-01" || got.Namespace != "" {
			t.Fatalf("got = %+v", got)
		}
	})

	t.Run("Service jumps to Endpoints", func(t *testing.T) {
		got, err := ownerTargetFromObject(svcRes, "default", "api", map[string]any{})
		if err != nil {
			t.Fatal(err)
		}
		if got.ResourceQuery != "endpoints" || got.Namespace != "default" || got.Name != "api" {
			t.Fatalf("got = %+v", got)
		}
	})

	t.Run("no owner returns error", func(t *testing.T) {
		if _, err := ownerTargetFromObject(podRes, "default", "standalone", map[string]any{}); err == nil {
			t.Fatal("expected error for object without owner")
		}
	})
}
