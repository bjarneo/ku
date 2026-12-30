package k8s

import (
	"context"
	"fmt"
	"io"
	"sort"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// LogTarget identifies one pod container log stream.
type LogTarget struct {
	Namespace string
	Pod       string
	Container string
}

// LogMode selects the current live container or its finite previous instance.
type LogMode int

const (
	LogCurrent LogMode = iota
	LogPrevious
)

// PodContainer describes one container available for logs or exec.
type PodContainer struct {
	Name              string
	PreviousAvailable bool
}

// PodContainers returns the containers of a pod (init containers first, then
// regular containers) and whether each has a previous terminated instance.
func (c *Client) PodContainers(ctx context.Context, namespace, pod string) ([]PodContainer, error) {
	p, err := c.clientset.CoreV1().Pods(namespace).Get(ctx, pod, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	return podContainers(p), nil
}

// DeploymentLogTargets returns every pod/container selected by a Deployment.
func (c *Client) DeploymentLogTargets(ctx context.Context, namespace, name string) ([]LogTarget, error) {
	return c.WorkloadLogTargets(ctx, ResourceInfo{Group: "apps", Resource: "deployments", Kind: "Deployment", Namespaced: true}, namespace, name)
}

// WorkloadLogTargets returns every pod/container selected by a Deployment,
// StatefulSet, DaemonSet, or Job.
func (c *Client) WorkloadLogTargets(ctx context.Context, res ResourceInfo, namespace, name string) ([]LogTarget, error) {
	var ls *metav1.LabelSelector
	switch res.Resource {
	case "deployments":
		obj, err := c.clientset.AppsV1().Deployments(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return nil, err
		}
		ls = obj.Spec.Selector
	case "statefulsets":
		obj, err := c.clientset.AppsV1().StatefulSets(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return nil, err
		}
		ls = obj.Spec.Selector
	case "daemonsets":
		obj, err := c.clientset.AppsV1().DaemonSets(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return nil, err
		}
		ls = obj.Spec.Selector
	case "jobs":
		obj, err := c.clientset.BatchV1().Jobs(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return nil, err
		}
		ls = obj.Spec.Selector
	default:
		return nil, fmt.Errorf("workload logs unsupported for %s", res.Resource)
	}
	if ls == nil {
		return nil, fmt.Errorf("%s %q has no selector", res.Resource, name)
	}
	selector, err := metav1.LabelSelectorAsSelector(ls)
	if err != nil {
		return nil, fmt.Errorf("selector: %w", err)
	}
	if selector.Empty() {
		return nil, fmt.Errorf("%s %q has empty selector", res.Resource, name)
	}
	return c.logTargetsForSelector(ctx, namespace, selector.String())
}

func (c *Client) logTargetsForSelector(ctx context.Context, namespace, labelSelector string) ([]LogTarget, error) {
	pods, err := c.clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: labelSelector})
	if err != nil {
		return nil, err
	}
	sort.Slice(pods.Items, func(i, j int) bool { return pods.Items[i].Name < pods.Items[j].Name })

	var targets []LogTarget
	for i := range pods.Items {
		pod := &pods.Items[i]
		for _, container := range podContainerNames(pod) {
			targets = append(targets, LogTarget{Namespace: pod.Namespace, Pod: pod.Name, Container: container})
		}
	}
	return targets, nil
}

func podContainerNames(p *corev1.Pod) []string {
	containers := podContainers(p)
	names := make([]string, len(containers))
	for i := range containers {
		names[i] = containers[i].Name
	}
	return names
}

func podContainers(p *corev1.Pod) []PodContainer {
	previous := make(map[string]bool, len(p.Status.InitContainerStatuses)+len(p.Status.ContainerStatuses))
	for _, status := range p.Status.InitContainerStatuses {
		previous[status.Name] = hasPreviousInstance(status)
	}
	for _, status := range p.Status.ContainerStatuses {
		previous[status.Name] = hasPreviousInstance(status)
	}

	containers := make([]PodContainer, 0, len(p.Spec.InitContainers)+len(p.Spec.Containers))
	for i := range p.Spec.InitContainers {
		name := p.Spec.InitContainers[i].Name
		containers = append(containers, PodContainer{Name: name, PreviousAvailable: previous[name]})
	}
	for i := range p.Spec.Containers {
		name := p.Spec.Containers[i].Name
		containers = append(containers, PodContainer{Name: name, PreviousAvailable: previous[name]})
	}
	return containers
}

func hasPreviousInstance(status corev1.ContainerStatus) bool {
	terminated := status.LastTerminationState.Terminated
	return terminated != nil && terminated.ContainerID != ""
}

// LogOptions configures a pod container log request.
type LogOptions struct {
	TailLines    int64 // >= 0 limits lines; < 0 omits tailLines (e.g. when SinceSeconds is set)
	SinceSeconds int64 // > 0 limits logs to the last N seconds
	Mode         LogMode
	Timestamps   bool
}

// LogStream opens logs for the selected container instance. Current logs follow
// until the caller closes the reader or cancels ctx; previous logs are finite.
func (c *Client) LogStream(ctx context.Context, namespace, pod, container string, tail int64, mode LogMode) (io.ReadCloser, error) {
	return c.LogStreamWithTimestamps(ctx, namespace, pod, container, tail, mode, false)
}

// LogStreamWithTimestamps opens logs like LogStream, optionally prefixing each
// line with its RFC3339 timestamp from the kubelet.
func (c *Client) LogStreamWithTimestamps(ctx context.Context, namespace, pod, container string, tail int64, mode LogMode, timestamps bool) (io.ReadCloser, error) {
	return c.LogStreamWithOptions(ctx, namespace, pod, container, LogOptions{
		TailLines:  tail,
		Mode:       mode,
		Timestamps: timestamps,
	})
}

// LogStreamWithOptions opens logs using full tail, since, mode, and timestamp
// options.
func (c *Client) LogStreamWithOptions(ctx context.Context, namespace, pod, container string, lo LogOptions) (io.ReadCloser, error) {
	opts := podLogOptionsFrom(container, lo)
	return c.clientset.CoreV1().Pods(namespace).GetLogs(pod, opts).Stream(ctx)
}

func podLogOptions(container string, tail int64, mode LogMode, timestamps bool) *corev1.PodLogOptions {
	return podLogOptionsFrom(container, LogOptions{TailLines: tail, Mode: mode, Timestamps: timestamps})
}

func podLogOptionsFrom(container string, lo LogOptions) *corev1.PodLogOptions {
	previous := lo.Mode == LogPrevious
	opts := &corev1.PodLogOptions{
		Container:  container,
		Follow:     !previous,
		Previous:   previous,
		Timestamps: lo.Timestamps,
	}
	if lo.SinceSeconds > 0 {
		s := lo.SinceSeconds
		opts.SinceSeconds = &s
	} else if lo.TailLines >= 0 {
		t := lo.TailLines
		opts.TailLines = &t
	}
	return opts
}
