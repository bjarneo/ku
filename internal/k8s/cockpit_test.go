package k8s

import (
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

func TestDeploymentReadyUsesDesiredReplicas(t *testing.T) {
	replicas := func(n int32) *int32 { return &n }
	tests := []struct {
		name    string
		desired *int32
		ready   int32
		want    bool
	}{
		{name: "stale zero status with desired replicas", desired: replicas(3), ready: 0, want: false},
		{name: "fully ready", desired: replicas(3), ready: 3, want: true},
		{name: "partially ready", desired: replicas(3), ready: 2, want: false},
		{name: "scaled to zero", desired: replicas(0), ready: 0, want: true},
		{name: "nil desired defaults to one", desired: nil, ready: 1, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := deploymentReady(&appsv1.Deployment{
				Spec:   appsv1.DeploymentSpec{Replicas: tt.desired},
				Status: appsv1.DeploymentStatus{ReadyReplicas: tt.ready},
			})
			if got != tt.want {
				t.Fatalf("deploymentReady() = %t, want %t", got, tt.want)
			}
		})
	}
}

func TestPodRequests(t *testing.T) {
	req := func(cpu, mem string) corev1.ResourceRequirements {
		return corev1.ResourceRequirements{Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse(cpu),
			corev1.ResourceMemory: resource.MustParse(mem),
		}}
	}
	tests := []struct {
		name    string
		pod     corev1.Pod
		wantCPU int64
		wantMem int64
	}{
		{name: "no requests", pod: corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{{}}}}},
		{
			name: "app containers are summed",
			pod: corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{
				{Resources: req("250m", "128Mi")}, {Resources: req("750m", "384Mi")},
			}}},
			wantCPU: 1000, wantMem: 512 << 20,
		},
		{
			name: "largest init container wins over the app sum",
			pod: corev1.Pod{Spec: corev1.PodSpec{
				Containers:     []corev1.Container{{Resources: req("100m", "64Mi")}},
				InitContainers: []corev1.Container{{Resources: req("2", "32Mi")}, {Resources: req("50m", "1Gi")}},
			}},
			wantCPU: 2000, wantMem: 1 << 30,
		},
		{
			name: "overhead is added",
			pod: corev1.Pod{Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Resources: req("100m", "64Mi")}},
				Overhead:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("10m"), corev1.ResourceMemory: resource.MustParse("16Mi")},
			}},
			wantCPU: 110, wantMem: 80 << 20,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cpu, mem := podRequests(&tt.pod)
			if cpu != tt.wantCPU || mem != tt.wantMem {
				t.Fatalf("podRequests() = (%d, %d), want (%d, %d)", cpu, mem, tt.wantCPU, tt.wantMem)
			}
		})
	}
}

func TestPodCrashLoopingCountsPodOnceAndChecksInitContainers(t *testing.T) {
	waiting := func(reason string) corev1.ContainerStatus {
		return corev1.ContainerStatus{State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason}}}
	}
	tests := []struct {
		name string
		pod  corev1.Pod
		want bool
	}{
		{name: "healthy", pod: corev1.Pod{}},
		{name: "two crashing app containers", pod: corev1.Pod{Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{waiting("CrashLoopBackOff"), waiting("ErrImagePull")},
		}}, want: true},
		{name: "init container image pull backoff", pod: corev1.Pod{Status: corev1.PodStatus{
			InitContainerStatuses: []corev1.ContainerStatus{waiting("ImagePullBackOff")},
		}}, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := podCrashLooping(&tt.pod); got != tt.want {
				t.Fatalf("podCrashLooping() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestAgeStringClampsFutureTimestamps(t *testing.T) {
	if got := ageString(time.Now().Add(30 * time.Second)); got != "0s" {
		t.Fatalf("ageString(future) = %q, want 0s", got)
	}
}
