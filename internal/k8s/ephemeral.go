package k8s

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// AttachEphemeralContainer adds an ephemeral debug container targeting a pod's
// container (sharing its process namespace, like `kubectl debug -it`) and waits
// until the ephemeral container is running.
func (c *Client) AttachEphemeralContainer(ctx context.Context, namespace, podName, targetContainer, image string) (string, error) {
	p, err := c.clientset.CoreV1().Pods(namespace).Get(ctx, podName, metav1.GetOptions{})
	if err != nil {
		return "", err
	}
	if targetContainer == "" && len(p.Spec.Containers) > 0 {
		targetContainer = p.Spec.Containers[0].Name
	}
	image = strings.TrimSpace(image)
	if image == "" {
		image = strings.TrimSpace(os.Getenv("KU_DEBUG_IMAGE"))
	}
	if image == "" {
		image = "busybox"
	}

	name := debugContainerName()
	ec := corev1.EphemeralContainer{
		EphemeralContainerCommon: corev1.EphemeralContainerCommon{
			Name:            name,
			Image:           image,
			ImagePullPolicy: corev1.PullIfNotPresent,
			Stdin:           true,
			TTY:             true,
			Command:         []string{"sh"},
		},
		TargetContainerName: targetContainer,
	}
	updated := p.DeepCopy()
	updated.Spec.EphemeralContainers = append(updated.Spec.EphemeralContainers, ec)
	if _, err := c.clientset.CoreV1().Pods(namespace).UpdateEphemeralContainers(ctx, podName, updated, metav1.UpdateOptions{}); err != nil {
		return "", fmt.Errorf("attach ephemeral container: %w", err)
	}

	return name, c.waitEphemeralContainerRunning(ctx, namespace, podName, name)
}

func (c *Client) waitEphemeralContainerRunning(ctx context.Context, namespace, podName, container string) error {
	for {
		p, err := c.clientset.CoreV1().Pods(namespace).Get(ctx, podName, metav1.GetOptions{})
		if err != nil {
			return err
		}
		for _, st := range p.Status.EphemeralContainerStatuses {
			if st.Name != container {
				continue
			}
			if st.State.Running != nil {
				return nil
			}
			if st.State.Terminated != nil {
				return fmt.Errorf("debug container %s exited: %s", container, st.State.Terminated.Reason)
			}
			if st.State.Waiting != nil && (st.State.Waiting.Reason == "ErrImagePull" || st.State.Waiting.Reason == "ImagePullBackOff") {
				return fmt.Errorf("debug container %s: %s", container, st.State.Waiting.Message)
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
	}
}

func debugContainerName() string {
	var b [3]byte
	_, _ = rand.Read(b[:])
	return "ku-debug-" + hex.EncodeToString(b[:])
}
