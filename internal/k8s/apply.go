package k8s

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
)

// ParseManifestDocs splits a single or multi-document YAML manifest into
// validated unstructured Kubernetes objects.
func ParseManifestDocs(yamlBytes []byte) ([]*unstructured.Unstructured, error) {
	dec := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(yamlBytes), 4096)
	var docs []*unstructured.Unstructured
	for {
		var raw map[string]any
		err := dec.Decode(&raw)
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("parse yaml: %w", err)
		}
		if len(raw) == 0 {
			continue
		}
		obj := &unstructured.Unstructured{Object: raw}
		gvk := obj.GroupVersionKind()
		if gvk.Kind == "" || gvk.Version == "" {
			return nil, fmt.Errorf("manifest document missing apiVersion or kind")
		}
		if obj.GetName() == "" {
			return nil, fmt.Errorf("%s document missing metadata.name", gvk.Kind)
		}
		docs = append(docs, obj)
	}
	if len(docs) == 0 {
		return nil, fmt.Errorf("manifest contains no Kubernetes objects")
	}
	return docs, nil
}

// ApplyManifest applies every object in a single or multi-document YAML file
// using Server-Side Apply (with FieldManager "ku"). Objects without an explicit
// metadata.namespace use defaultNamespace when the resource is namespaced.
func (c *Client) ApplyManifest(ctx context.Context, defaultNamespace string, yamlBytes []byte) ([]string, error) {
	docs, err := ParseManifestDocs(yamlBytes)
	if err != nil {
		return nil, err
	}
	applied := make([]string, 0, len(docs))
	force := true
	for _, obj := range docs {
		gvk := obj.GroupVersionKind()
		ri, ok := c.resolveGVK(gvk.Group, gvk.Version, gvk.Kind)
		if !ok {
			return applied, fmt.Errorf("unknown resource kind %s (%s/%s)", gvk.Kind, gvk.Group, gvk.Version)
		}
		ns := obj.GetNamespace()
		if ri.Namespaced && ns == "" {
			ns = defaultNamespace
			if ns == "" {
				ns = "default"
			}
			obj.SetNamespace(ns)
		}
		data, err := obj.MarshalJSON()
		if err != nil {
			return applied, err
		}
		_, err = c.resourceClient(ri, ns).Patch(ctx, obj.GetName(), types.ApplyPatchType, data, metav1.PatchOptions{
			FieldManager: "ku",
			Force:        &force,
		})
		if err != nil {
			return applied, fmt.Errorf("apply %s/%s: %w", gvk.Kind, obj.GetName(), err)
		}
		applied = append(applied, strings.ToLower(gvk.Kind)+"/"+obj.GetName())
	}
	return applied, nil
}

func (c *Client) resolveGVK(group, version, kind string) (ResourceInfo, bool) {
	if c.registry == nil {
		return ResourceInfo{}, false
	}
	for _, ri := range c.registry.All() {
		if strings.EqualFold(ri.Kind, kind) && ri.Group == group && (version == "" || ri.Version == version) {
			return ri, true
		}
	}
	return c.registry.Resolve(kind)
}
