package k8s

import (
	"context"
	"encoding/json"
	"io"

	"k8s.io/apimachinery/pkg/runtime/schema"
)

// watchEventEnvelope decodes just the event type from a Kubernetes watch JSON
// frame so we can ignore BOOKMARK frames and trigger a refresh on changes.
type watchEventEnvelope struct {
	Type string `json:"type"`
}

// WatchChanges opens a Kubernetes watch stream for the resource and emits a
// coalesced signal on the returned channel whenever objects are added, modified,
// or deleted. The channel closes when ctx is canceled or the watch ends.
func (c *Client) WatchChanges(ctx context.Context, res ResourceInfo, namespace, fieldSelector, labelSelector, resourceVersion string) (<-chan struct{}, error) {
	if c == nil || c.restConfig == nil || res.Resource == "" {
		return nil, io.EOF
	}
	gv := schema.GroupVersion{Group: res.Group, Version: res.Version}
	rc, err := c.restClientFor(gv)
	if err != nil {
		return nil, err
	}

	req := rc.Get().
		Resource(res.Resource).
		Param("watch", "true").
		Param("allowWatchBookmarks", "true")
	if resourceVersion != "" {
		req = req.Param("resourceVersion", resourceVersion)
	}
	if res.Namespaced && namespace != "" {
		req = req.Namespace(namespace)
	}
	if fieldSelector != "" {
		req = req.Param("fieldSelector", fieldSelector)
	}
	if labelSelector != "" {
		req = req.Param("labelSelector", labelSelector)
	}

	body, err := req.Stream(ctx)
	if err != nil {
		return nil, err
	}

	ch := make(chan struct{}, 1)
	go func() {
		defer close(ch)
		defer body.Close()
		dec := json.NewDecoder(body)
		for {
			var ev watchEventEnvelope
			if err := dec.Decode(&ev); err != nil {
				return
			}
			switch ev.Type {
			case "ADDED", "MODIFIED", "DELETED":
				select {
				case ch <- struct{}{}:
				default:
				}
			case "ERROR":
				return
			}
		}
	}()
	return ch, nil
}
