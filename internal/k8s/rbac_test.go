package k8s

import (
	"context"
	"strings"
	"testing"

	authv1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestCheckAccessAndFormat(t *testing.T) {
	cs := fake.NewSimpleClientset()
	cs.PrependReactor("create", "selfsubjectaccessreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
		sar := action.(k8stesting.CreateAction).GetObject().(*authv1.SelfSubjectAccessReview).DeepCopy()
		ra := sar.Spec.ResourceAttributes
		if ra.Verb == "get" || ra.Verb == "list" {
			sar.Status.Allowed = true
			sar.Status.Reason = "RBAC: allowed by view role"
		} else {
			sar.Status.Allowed = false
		}
		return true, sar, nil
	})
	cl := &Client{clientset: cs}
	res := ResourceInfo{Resource: "pods", Version: "v1", Kind: "Pod", Namespaced: true}

	results, err := cl.CheckAccess(context.Background(), res, "prod", "api-0")
	if err != nil {
		t.Fatalf("CheckAccess: %v", err)
	}
	if len(results) != 11 {
		t.Fatalf("got %d pod probes, want 11", len(results))
	}
	out := FormatAccessCheck(res, "prod", "api-0", "dev-user", results)
	for _, want := range []string{"Resource:", "pods", "Identity:", "dev-user", "✓ get", "ALLOWED", "✘ delete", "DENIED", "create (exec)"} {
		if !strings.Contains(out, want) {
			t.Errorf("FormatAccessCheck missing %q:\n%s", want, out)
		}
	}
}
