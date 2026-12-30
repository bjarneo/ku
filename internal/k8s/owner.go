package k8s

import (
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// OwnerTarget identifies the parent or linked resource to jump to (for example
// a Pod's controlling ReplicaSet, a ReplicaSet's Deployment, a PVC's PV, or a
// Service's Endpoints).
type OwnerTarget struct {
	ResourceQuery string
	Namespace     string
	Name          string
}

// ResolveOwnerTarget fetches an object and extracts its controlling owner or
// primary linked resource.
func (c *Client) ResolveOwnerTarget(ctx context.Context, res ResourceInfo, namespace, name string) (OwnerTarget, error) {
	obj, err := c.GetObject(ctx, res, namespace, name)
	if err != nil {
		return OwnerTarget{}, err
	}
	return ownerTargetFromObject(res, namespace, name, obj)
}

func ownerTargetFromObject(res ResourceInfo, namespace, name string, obj map[string]any) (OwnerTarget, error) {
	if refs, found, _ := unstructured.NestedSlice(obj, "metadata", "ownerReferences"); found && len(refs) > 0 {
		var chosen map[string]any
		for _, raw := range refs {
			m, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			if chosen == nil {
				chosen = m
			}
			if ctrl, ok := m["controller"].(bool); ok && ctrl {
				chosen = m
				break
			}
		}
		if chosen != nil {
			kind, _ := chosen["kind"].(string)
			ownerName, _ := chosen["name"].(string)
			if kind != "" && ownerName != "" {
				return OwnerTarget{
					ResourceQuery: kind,
					Namespace:     namespace,
					Name:          ownerName,
				}, nil
			}
		}
	}

	// Well-known cross-resource links when no ownerReference exists.
	if res.Kind == "PersistentVolumeClaim" || res.Resource == "persistentvolumeclaims" {
		if pv, found, _ := unstructured.NestedString(obj, "spec", "volumeName"); found && pv != "" {
			return OwnerTarget{ResourceQuery: "persistentvolumes", Name: pv}, nil
		}
	}
	if res.IsService() {
		return OwnerTarget{ResourceQuery: "endpoints", Namespace: namespace, Name: name}, nil
	}

	return OwnerTarget{}, fmt.Errorf("%s/%s has no owner reference", res.Resource, name)
}
