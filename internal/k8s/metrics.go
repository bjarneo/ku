package k8s

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

const metricsUnavailableTTL = 60 * time.Second

var errMetricsUnavailable = errors.New("metrics API unavailable")

type nodeUsage struct {
	cpuMilli int64
	memBytes int64
}

// PodUsage is a live CPU and memory sample for a single pod.
type PodUsage struct {
	CPUUsedMilli int64
	MemUsedBytes int64
}

func (c *Client) metricsSkipped() bool {
	c.metricsMu.Lock()
	until := c.metricsDownUntil
	c.metricsMu.Unlock()
	return !until.IsZero() && time.Now().Before(until)
}

func (c *Client) recordMetricsErr(err error) {
	if err == nil {
		c.metricsMu.Lock()
		c.metricsDownUntil = time.Time{}
		c.metricsMu.Unlock()
		return
	}
	if apierrors.IsNotFound(err) || apierrors.IsServiceUnavailable(err) {
		c.metricsMu.Lock()
		c.metricsDownUntil = time.Now().Add(metricsUnavailableTTL)
		c.metricsMu.Unlock()
	}
}

// ListTableWithMetrics fetches a resource table and, for pods and nodes,
// fetches live metrics concurrently so refresh latency is one round-trip
// instead of two or three sequential ones. Metrics remain best-effort.
func (c *Client) ListTableWithMetrics(ctx context.Context, res ResourceInfo, namespace, fieldSelector, labelSelector string) (*Table, error) {
	if (!res.IsPod() && !res.IsNodes()) || c.metricsSkipped() {
		return c.ListTableFiltered(ctx, res, namespace, fieldSelector, labelSelector)
	}

	var (
		tbl    *Table
		tblErr error
		pUsage map[string]nodeUsage
		pErr   error
		nUsage map[string]nodeUsage
		nErr   error
		nAlloc map[string]nodeUsage
		wg     sync.WaitGroup
	)

	wg.Add(1)
	go func() {
		defer wg.Done()
		tbl, tblErr = c.ListTableFiltered(ctx, res, namespace, fieldSelector, labelSelector)
	}()

	if res.IsPod() {
		wg.Add(1)
		go func() {
			defer wg.Done()
			pUsage, pErr = c.podUsage(ctx, namespace)
		}()
	} else {
		wg.Add(2)
		go func() {
			defer wg.Done()
			nUsage, nErr = c.nodeUsage(ctx)
		}()
		go func() {
			defer wg.Done()
			nAlloc = c.nodeAllocatable(ctx)
		}()
	}

	wg.Wait()
	if tblErr != nil {
		return nil, tblErr
	}
	if res.IsPod() {
		if pErr == nil && len(pUsage) > 0 {
			appendPodUsage(tbl, pUsage)
		}
	} else if nErr == nil && len(nUsage) > 0 {
		appendNodeUsage(tbl, nUsage, nAlloc)
	}
	return tbl, nil
}

// AppendNodeStats augments a nodes table with live CPU and memory usage from
// the metrics API (metrics.k8s.io). It is best-effort: if metrics are
// unavailable it returns an error and leaves the table unchanged.
func (c *Client) AppendNodeStats(ctx context.Context, t *Table) error {
	var (
		usage map[string]nodeUsage
		err   error
		alloc map[string]nodeUsage
		wg    sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		usage, err = c.nodeUsage(ctx)
	}()
	go func() {
		defer wg.Done()
		alloc = c.nodeAllocatable(ctx)
	}()
	wg.Wait()
	if err != nil {
		return err
	}
	if len(usage) == 0 {
		return fmt.Errorf("no node metrics")
	}
	appendNodeUsage(t, usage, alloc)
	return nil
}

func appendNodeUsage(t *Table, usage, alloc map[string]nodeUsage) {
	t.Columns = append(t.Columns,
		Column{Name: "CPU"}, Column{Name: "CPU%"},
		Column{Name: "MEM"}, Column{Name: "MEM%"})

	for i := range t.Rows {
		u, ok := usage[t.Rows[i].Name]
		if !ok {
			t.Rows[i].Cells = append(t.Rows[i].Cells, "-", "-", "-", "-")
			continue
		}
		cpuPct, memPct := "-", "-"
		if a, ok := alloc[t.Rows[i].Name]; ok {
			if a.cpuMilli > 0 {
				cpuPct = fmt.Sprintf("%d%%", u.cpuMilli*100/a.cpuMilli)
			}
			if a.memBytes > 0 {
				memPct = fmt.Sprintf("%d%%", u.memBytes*100/a.memBytes)
			}
		}
		t.Rows[i].Cells = append(t.Rows[i].Cells,
			fmt.Sprintf("%dm", u.cpuMilli),
			cpuPct,
			fmt.Sprintf("%dMi", u.memBytes/(1024*1024)),
			memPct)
	}
}

// AppendPodStats augments a pods table with live CPU and memory usage (summed
// across containers) from the metrics API. Best-effort: returns an error and
// leaves the table unchanged when metrics are unavailable. namespace is "" to
// match an all-namespaces listing.
func (c *Client) AppendPodStats(ctx context.Context, t *Table, namespace string) error {
	usage, err := c.podUsage(ctx, namespace)
	if err != nil {
		return err
	}
	if len(usage) == 0 {
		return fmt.Errorf("no pod metrics")
	}
	appendPodUsage(t, usage)
	return nil
}

func appendPodUsage(t *Table, usage map[string]nodeUsage) {
	t.Columns = append(t.Columns, Column{Name: "CPU"}, Column{Name: "MEM"})
	for i := range t.Rows {
		u, ok := usage[t.Rows[i].Namespace+"/"+t.Rows[i].Name]
		if !ok {
			t.Rows[i].Cells = append(t.Rows[i].Cells, "-", "-")
			continue
		}
		t.Rows[i].Cells = append(t.Rows[i].Cells,
			fmt.Sprintf("%dm", u.cpuMilli),
			fmt.Sprintf("%dMi", u.memBytes/(1024*1024)))
	}
}

// PodUsage fetches live CPU and memory usage for one pod from metrics.k8s.io.
func (c *Client) PodUsage(ctx context.Context, namespace, pod string) (PodUsage, error) {
	if c.metricsSkipped() {
		return PodUsage{}, errMetricsUnavailable
	}
	gv := schema.GroupVersion{Group: "metrics.k8s.io", Version: "v1beta1"}
	rc, err := c.restClientFor(gv)
	if err != nil {
		return PodUsage{}, err
	}
	raw, err := rc.Get().Resource("pods").Namespace(namespace).Name(pod).Do(ctx).Raw()
	if err != nil {
		if apierrors.IsServiceUnavailable(err) {
			c.recordMetricsErr(err)
		}
		return PodUsage{}, err
	}
	var item struct {
		Containers []struct {
			Usage struct {
				CPU    string `json:"cpu"`
				Memory string `json:"memory"`
			} `json:"usage"`
		} `json:"containers"`
	}
	if err := json.Unmarshal(raw, &item); err != nil {
		return PodUsage{}, err
	}
	var u PodUsage
	for _, ct := range item.Containers {
		if q, err := resource.ParseQuantity(ct.Usage.CPU); err == nil {
			u.CPUUsedMilli += q.MilliValue()
		}
		if q, err := resource.ParseQuantity(ct.Usage.Memory); err == nil {
			u.MemUsedBytes += q.Value()
		}
	}
	return u, nil
}

func (c *Client) podUsage(ctx context.Context, namespace string) (map[string]nodeUsage, error) {
	if c.metricsSkipped() {
		return nil, errMetricsUnavailable
	}
	gv := schema.GroupVersion{Group: "metrics.k8s.io", Version: "v1beta1"}
	rc, err := c.restClientFor(gv)
	if err != nil {
		return nil, err
	}
	req := rc.Get().Resource("pods")
	if namespace != "" {
		req = req.Namespace(namespace)
	}
	raw, err := req.Do(ctx).Raw()
	if err != nil {
		c.recordMetricsErr(err)
		return nil, err
	}
	c.recordMetricsErr(nil)
	var list struct {
		Items []struct {
			Metadata struct {
				Name      string `json:"name"`
				Namespace string `json:"namespace"`
			} `json:"metadata"`
			Containers []struct {
				Usage struct {
					CPU    string `json:"cpu"`
					Memory string `json:"memory"`
				} `json:"usage"`
			} `json:"containers"`
		} `json:"items"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, err
	}
	out := make(map[string]nodeUsage, len(list.Items))
	for _, it := range list.Items {
		var u nodeUsage
		for _, ct := range it.Containers {
			if q, err := resource.ParseQuantity(ct.Usage.CPU); err == nil {
				u.cpuMilli += q.MilliValue()
			}
			if q, err := resource.ParseQuantity(ct.Usage.Memory); err == nil {
				u.memBytes += q.Value()
			}
		}
		out[it.Metadata.Namespace+"/"+it.Metadata.Name] = u
	}
	return out, nil
}

func (c *Client) nodeUsage(ctx context.Context) (map[string]nodeUsage, error) {
	if c.metricsSkipped() {
		return nil, errMetricsUnavailable
	}
	gv := schema.GroupVersion{Group: "metrics.k8s.io", Version: "v1beta1"}
	rc, err := c.restClientFor(gv)
	if err != nil {
		return nil, err
	}
	raw, err := rc.Get().Resource("nodes").Do(ctx).Raw()
	if err != nil {
		c.recordMetricsErr(err)
		return nil, err
	}
	c.recordMetricsErr(nil)
	var list struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Usage struct {
				CPU    string `json:"cpu"`
				Memory string `json:"memory"`
			} `json:"usage"`
		} `json:"items"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, err
	}
	out := make(map[string]nodeUsage, len(list.Items))
	for _, it := range list.Items {
		var u nodeUsage
		if q, err := resource.ParseQuantity(it.Usage.CPU); err == nil {
			u.cpuMilli = q.MilliValue()
		}
		if q, err := resource.ParseQuantity(it.Usage.Memory); err == nil {
			u.memBytes = q.Value()
		}
		out[it.Metadata.Name] = u
	}
	return out, nil
}

func (c *Client) nodeAllocatable(ctx context.Context) map[string]nodeUsage {
	out := map[string]nodeUsage{}
	list, err := c.clientset.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return out
	}
	for i := range list.Items {
		n := &list.Items[i]
		var u nodeUsage
		if q, ok := n.Status.Allocatable[corev1.ResourceCPU]; ok {
			u.cpuMilli = q.MilliValue()
		}
		if q, ok := n.Status.Allocatable[corev1.ResourceMemory]; ok {
			u.memBytes = q.Value()
		}
		out[n.Name] = u
	}
	return out
}
