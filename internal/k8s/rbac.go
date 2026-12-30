package k8s

import (
	"context"
	"fmt"
	"strings"

	authv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// VerbAccess reports whether the active identity is permitted to perform one
// verb (optionally on a subresource) against a resource.
type VerbAccess struct {
	Verb        string
	Subresource string
	Allowed     bool
	Reason      string
}

// CheckAccess runs SelfSubjectAccessReview checks for standard Kubernetes verbs
// on the given resource, namespace, and optional object name. It automatically
// honors any active --as/--as-group/--as-uid impersonation configured on Client.
func (c *Client) CheckAccess(ctx context.Context, res ResourceInfo, namespace, name string) ([]VerbAccess, error) {
	type probe struct {
		verb string
		sub  string
	}
	probes := []probe{
		{"get", ""},
		{"list", ""},
		{"watch", ""},
		{"create", ""},
		{"update", ""},
		{"patch", ""},
		{"delete", ""},
	}
	if res.IsPod() {
		probes = append(probes,
			probe{"get", "log"},
			probe{"create", "exec"},
			probe{"create", "portforward"},
			probe{"create", "eviction"},
		)
	}

	ns := ""
	if res.Namespaced {
		ns = namespace
	}
	out := make([]VerbAccess, 0, len(probes))
	for _, p := range probes {
		review := &authv1.SelfSubjectAccessReview{
			Spec: authv1.SelfSubjectAccessReviewSpec{
				ResourceAttributes: &authv1.ResourceAttributes{
					Namespace:   ns,
					Verb:        p.verb,
					Group:       res.Group,
					Version:     res.Version,
					Resource:    res.Resource,
					Subresource: p.sub,
					Name:        name,
				},
			},
		}
		resp, err := c.clientset.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, review, metav1.CreateOptions{})
		if err != nil {
			return nil, err
		}
		out = append(out, VerbAccess{
			Verb:        p.verb,
			Subresource: p.sub,
			Allowed:     resp.Status.Allowed,
			Reason:      resp.Status.Reason,
		})
	}
	return out, nil
}

// FormatAccessCheck renders RBAC SelfSubjectAccessReview results as a readable table.
func FormatAccessCheck(res ResourceInfo, namespace, name, identity string, results []VerbAccess) string {
	var b strings.Builder
	writeKV(&b, "Resource", res.Key())
	if res.Namespaced {
		nsLabel := namespace
		if nsLabel == "" {
			nsLabel = "(all namespaces)"
		}
		writeKV(&b, "Namespace", nsLabel)
	} else {
		writeKV(&b, "Scope", "cluster")
	}
	if name != "" {
		writeKV(&b, "Object", name)
	}
	if identity != "" {
		writeKV(&b, "Identity", identity)
	}
	b.WriteString("\nPermissions:\n")
	for _, r := range results {
		action := r.Verb
		if r.Subresource != "" {
			action += " (" + r.Subresource + ")"
		}
		status := "DENIED"
		mark := "✘"
		if r.Allowed {
			status = "ALLOWED"
			mark = "✓"
		}
		line := fmt.Sprintf("  %s %-22s %-8s", mark, action, status)
		if r.Reason != "" {
			line += " " + r.Reason
		}
		b.WriteString(line + "\n")
	}
	return b.String()
}
