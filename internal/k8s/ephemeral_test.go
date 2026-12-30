package k8s

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestAttachEphemeralContainer(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "distroless-0", Namespace: "default"},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "app", Image: "gcr.io/distroless/static"}},
		},
	}
	cs := fake.NewSimpleClientset(pod)
	// Simulate kubelet starting the ephemeral container as soon as it is added.
	cs.PrependReactor("update", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		upd := action.(k8stesting.UpdateAction)
		p := upd.GetObject().(*corev1.Pod)
		if len(p.Spec.EphemeralContainers) > 0 {
			ec := p.Spec.EphemeralContainers[len(p.Spec.EphemeralContainers)-1]
			p.Status.EphemeralContainerStatuses = append(p.Status.EphemeralContainerStatuses, corev1.ContainerStatus{
				Name:  ec.Name,
				State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
			})
		}
		return false, p, nil
	})

	cl := &Client{clientset: cs}
	name, err := cl.AttachEphemeralContainer(context.Background(), "default", "distroless-0", "", "nicolaka/netshoot")
	if err != nil {
		t.Fatalf("AttachEphemeralContainer: %v", err)
	}
	if !strings.HasPrefix(name, "ku-debug-") {
		t.Fatalf("container name = %q, want ku-debug-*", name)
	}
	got, err := cs.CoreV1().Pods("default").Get(context.Background(), "distroless-0", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Spec.EphemeralContainers) != 1 {
		t.Fatalf("ephemeral containers = %d, want 1", len(got.Spec.EphemeralContainers))
	}
	ec := got.Spec.EphemeralContainers[0]
	if ec.Image != "nicolaka/netshoot" || ec.TargetContainerName != "app" {
		t.Fatalf("ephemeral container = %+v", ec)
	}
}
