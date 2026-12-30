package k8s

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
)

// RolloutRevision summarizes one ReplicaSet revision owned by a Deployment.
type RolloutRevision struct {
	Revision    int64
	ReplicaSet  string
	Images      string
	ChangeCause string
	Age         string
	Current     bool
}

// ForceDelete removes an object immediately with gracePeriodSeconds=0 and
// background propagation, for pods or objects stuck Terminating.
func (c *Client) ForceDelete(ctx context.Context, res ResourceInfo, namespace, name string) error {
	zero := int64(0)
	bg := metav1.DeletePropagationBackground
	return c.resourceClient(res, namespace).Delete(ctx, name, metav1.DeleteOptions{
		GracePeriodSeconds: &zero,
		PropagationPolicy:  &bg,
	})
}

// EvictPod evicts a single pod through the policy/v1 Eviction API so
// PodDisruptionBudgets are honored.
func (c *Client) EvictPod(ctx context.Context, namespace, name string) error {
	return c.clientset.PolicyV1().Evictions(namespace).Evict(ctx, &policyv1.Eviction{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
	})
}

// ToggleCronJobSuspend flips spec.suspend on a CronJob and returns the new
// suspended state.
func (c *Client) ToggleCronJobSuspend(ctx context.Context, namespace, name string) (bool, error) {
	cj, err := c.clientset.BatchV1().CronJobs(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return false, err
	}
	next := !(cj.Spec.Suspend != nil && *cj.Spec.Suspend)
	patch := []byte(fmt.Sprintf(`{"spec":{"suspend":%t}}`, next))
	_, err = c.clientset.BatchV1().CronJobs(namespace).Patch(ctx, name, types.StrategicMergePatchType, patch, metav1.PatchOptions{})
	if err != nil {
		return false, err
	}
	return next, nil
}

// ToggleDeploymentPause flips spec.paused on a Deployment and returns the new
// paused state.
func (c *Client) ToggleDeploymentPause(ctx context.Context, namespace, name string) (bool, error) {
	dep, err := c.clientset.AppsV1().Deployments(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return false, err
	}
	next := !dep.Spec.Paused
	patch := []byte(fmt.Sprintf(`{"spec":{"paused":%t}}`, next))
	_, err = c.clientset.AppsV1().Deployments(namespace).Patch(ctx, name, types.StrategicMergePatchType, patch, metav1.PatchOptions{})
	if err != nil {
		return false, err
	}
	return next, nil
}

// DeploymentRevisions lists the ReplicaSet revisions owned by a Deployment,
// sorted newest revision first.
func (c *Client) DeploymentRevisions(ctx context.Context, namespace, name string) ([]RolloutRevision, error) {
	dep, err := c.clientset.AppsV1().Deployments(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	sel, err := metav1.LabelSelectorAsSelector(dep.Spec.Selector)
	if err != nil {
		return nil, err
	}
	rsList, err := c.clientset.AppsV1().ReplicaSets(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: sel.String(),
	})
	if err != nil {
		return nil, err
	}
	curRev, _ := strconv.ParseInt(dep.Annotations["deployment.kubernetes.io/revision"], 10, 64)
	var out []RolloutRevision
	for i := range rsList.Items {
		rs := &rsList.Items[i]
		if !ownedByDeployment(rs, dep) {
			continue
		}
		rev, err := strconv.ParseInt(rs.Annotations["deployment.kubernetes.io/revision"], 10, 64)
		if err != nil || rev <= 0 {
			continue
		}
		var imgs []string
		for _, ct := range rs.Spec.Template.Spec.Containers {
			imgs = append(imgs, ct.Image)
		}
		out = append(out, RolloutRevision{
			Revision:    rev,
			ReplicaSet:  rs.Name,
			Images:      strings.Join(imgs, ", "),
			ChangeCause: rs.Annotations["kubernetes.io/change-cause"],
			Age:         ageString(rs.CreationTimestamp.Time),
			Current:     rev == curRev,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Revision > out[j].Revision })
	return out, nil
}

// RollbackDeployment copies the pod template from the chosen ReplicaSet
// revision back onto the Deployment, matching kubectl rollout undo.
func (c *Client) RollbackDeployment(ctx context.Context, namespace, name string, revision int64) error {
	dep, err := c.clientset.AppsV1().Deployments(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	sel, err := metav1.LabelSelectorAsSelector(dep.Spec.Selector)
	if err != nil {
		return err
	}
	rsList, err := c.clientset.AppsV1().ReplicaSets(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: sel.String(),
	})
	if err != nil {
		return err
	}
	var target *appsv1.ReplicaSet
	for i := range rsList.Items {
		rs := &rsList.Items[i]
		if !ownedByDeployment(rs, dep) {
			continue
		}
		rev, err := strconv.ParseInt(rs.Annotations["deployment.kubernetes.io/revision"], 10, 64)
		if err == nil && rev == revision {
			target = rs
			break
		}
	}
	if target == nil {
		return fmt.Errorf("revision %d not found for deployment %s", revision, name)
	}
	tmpl := target.Spec.Template.DeepCopy()
	delete(tmpl.Labels, appsv1.DefaultDeploymentUniqueLabelKey)
	dep.Spec.Template = *tmpl
	if cause := target.Annotations["kubernetes.io/change-cause"]; cause != "" {
		if dep.Annotations == nil {
			dep.Annotations = map[string]string{}
		}
		dep.Annotations["kubernetes.io/change-cause"] = cause
	}
	_, err = c.clientset.AppsV1().Deployments(namespace).Update(ctx, dep, metav1.UpdateOptions{})
	return err
}

func ownedByDeployment(rs *appsv1.ReplicaSet, dep *appsv1.Deployment) bool {
	for _, o := range rs.OwnerReferences {
		if o.Kind == "Deployment" && o.Name == dep.Name {
			if dep.UID == "" || o.UID == "" || o.UID == dep.UID {
				return true
			}
		}
	}
	// Fallback for tests or clusters where ownerReferences are omitted but labels match.
	if len(rs.OwnerReferences) == 0 && dep.Spec.Selector != nil {
		if sel, err := metav1.LabelSelectorAsSelector(dep.Spec.Selector); err == nil {
			return sel.Matches(labels.Set(rs.Labels))
		}
	}
	return false
}
