package k8s

import (
	"context"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
)

func TestToggleCronJobSuspend(t *testing.T) {
	cj := &batchv1.CronJob{
		ObjectMeta: metav1.ObjectMeta{Name: "nightly", Namespace: "default"},
	}
	cl := &Client{clientset: fake.NewSimpleClientset(cj)}

	suspended, err := cl.ToggleCronJobSuspend(context.Background(), "default", "nightly")
	if err != nil || !suspended {
		t.Fatalf("first toggle = (%v, %v), want (true, nil)", suspended, err)
	}
	suspended, err = cl.ToggleCronJobSuspend(context.Background(), "default", "nightly")
	if err != nil || suspended {
		t.Fatalf("second toggle = (%v, %v), want (false, nil)", suspended, err)
	}
}

func TestToggleDeploymentPauseAndRollback(t *testing.T) {
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "api",
			Namespace:   "default",
			UID:         "dep-uid",
			Annotations: map[string]string{"deployment.kubernetes.io/revision": "2"},
		},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "api"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "api"}},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "api", Image: "api:v2"}}},
			},
		},
	}
	rs1 := &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "api-v1",
			Namespace:         "default",
			Labels:            map[string]string{"app": "api", "pod-template-hash": "aaa"},
			CreationTimestamp: metav1.NewTime(time.Now().Add(-10 * time.Minute)),
			OwnerReferences:   []metav1.OwnerReference{{Kind: "Deployment", Name: "api", UID: "dep-uid"}},
			Annotations: map[string]string{
				"deployment.kubernetes.io/revision": "1",
				"kubernetes.io/change-cause":        "initial deploy",
			},
		},
		Spec: appsv1.ReplicaSetSpec{
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "api", "pod-template-hash": "aaa"}},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "api", Image: "api:v1"}}},
			},
		},
	}
	rs2 := &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "api-v2",
			Namespace:         "default",
			Labels:            map[string]string{"app": "api", "pod-template-hash": "bbb"},
			CreationTimestamp: metav1.NewTime(time.Now().Add(-2 * time.Minute)),
			OwnerReferences:   []metav1.OwnerReference{{Kind: "Deployment", Name: "api", UID: "dep-uid"}},
			Annotations:       map[string]string{"deployment.kubernetes.io/revision": "2"},
		},
		Spec: appsv1.ReplicaSetSpec{
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "api", "pod-template-hash": "bbb"}},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "api", Image: "api:v2"}}},
			},
		},
	}
	cs := fake.NewSimpleClientset(dep, rs1, rs2)
	cl := &Client{clientset: cs}

	paused, err := cl.ToggleDeploymentPause(context.Background(), "default", "api")
	if err != nil || !paused {
		t.Fatalf("pause = (%v, %v), want (true, nil)", paused, err)
	}

	revs, err := cl.DeploymentRevisions(context.Background(), "default", "api")
	if err != nil || len(revs) != 2 {
		t.Fatalf("revisions = (%+v, %v), want 2 revisions", revs, err)
	}
	if revs[0].Revision != 2 || !revs[0].Current || revs[1].Revision != 1 || revs[1].Images != "api:v1" {
		t.Fatalf("unexpected revisions: %+v", revs)
	}

	if err := cl.RollbackDeployment(context.Background(), "default", "api", 1); err != nil {
		t.Fatalf("RollbackDeployment: %v", err)
	}
	updated, err := cs.AppsV1().Deployments("default").Get(context.Background(), "api", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := updated.Spec.Template.Spec.Containers[0].Image; got != "api:v1" {
		t.Fatalf("rolled back image = %q, want api:v1", got)
	}
	if _, hasHash := updated.Spec.Template.Labels[appsv1.DefaultDeploymentUniqueLabelKey]; hasHash {
		t.Fatal("rollback should strip pod-template-hash label")
	}
}

func TestForceDeleteAndEvictPod(t *testing.T) {
	pod := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "Pod",
			"metadata":   map[string]any{"name": "stuck-1", "namespace": "default"},
		},
	}
	scheme := runtime.NewScheme()
	dyn := dynfake.NewSimpleDynamicClientWithCustomListKinds(scheme,
		map[schema.GroupVersionResource]string{{Group: "", Version: "v1", Resource: "pods"}: "PodList"},
		pod,
	)
	cl := &Client{
		dynamic:   dyn,
		clientset: fake.NewSimpleClientset(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "stuck-1", Namespace: "default"}}),
	}
	res := ResourceInfo{Resource: "pods", Version: "v1", Kind: "Pod", Namespaced: true}

	if err := cl.EvictPod(context.Background(), "default", "stuck-1"); err != nil {
		t.Fatalf("EvictPod: %v", err)
	}
	if err := cl.ForceDelete(context.Background(), res, "default", "stuck-1"); err != nil {
		t.Fatalf("ForceDelete: %v", err)
	}
}
