package k8s

import (
	"context"
	"encoding/base64"
	"fmt"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"
)

// Describe fetches an object along with its recent events (and live usage for
// pods) and formats a kubectl-describe-style text summary.
func (c *Client) Describe(ctx context.Context, res ResourceInfo, namespace, name string) (string, error) {
	var (
		obj    map[string]any
		err    error
		events []ObjectEvent
		usage  *PodUsage
		wg     sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		obj, err = c.GetObject(ctx, res, namespace, name)
	}()
	go func() {
		defer wg.Done()
		if evs, eerr := c.ObjectEvents(ctx, res, namespace, name); eerr == nil {
			events = evs
		}
	}()
	if res.IsPod() && namespace != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if u, uerr := c.PodUsage(ctx, namespace, name); uerr == nil {
				usage = &u
			}
		}()
	}
	wg.Wait()
	if err != nil {
		return "", err
	}
	return FormatDescribe(res, obj, events, usage), nil
}

// FormatDescribe renders a structured kubectl-describe-style report from an
// unstructured Kubernetes object, its recent events, and optional pod metrics.
func FormatDescribe(res ResourceInfo, obj map[string]any, events []ObjectEvent, usage *PodUsage) string {
	var b strings.Builder
	meta := descMap(obj, "metadata")
	spec := descMap(obj, "spec")
	status := descMap(obj, "status")

	writeKV(&b, "Name", descStr(meta, "name"))
	if ns := descStr(meta, "namespace"); ns != "" {
		writeKV(&b, "Namespace", ns)
	}
	if kind := descStr(obj, "kind"); kind != "" {
		writeKV(&b, "Kind", kind)
	} else if res.Kind != "" {
		writeKV(&b, "Kind", res.Kind)
	}
	if ts := descStr(meta, "creationTimestamp"); ts != "" {
		writeKV(&b, "Created", ts)
	}
	if del := descStr(meta, "deletionTimestamp"); del != "" {
		writeKV(&b, "Deleting", del)
	}

	writeMapSection(&b, "Labels", descMap(meta, "labels"), nil)
	writeMapSection(&b, "Annotations", descMap(meta, "annotations"), func(k string) bool {
		return k == "kubectl.kubernetes.io/last-applied-configuration"
	})

	if owners := descSlice(meta, "ownerReferences"); len(owners) > 0 {
		var parts []string
		for _, o := range owners {
			if om, ok := o.(map[string]any); ok {
				parts = append(parts, descStr(om, "kind")+"/"+descStr(om, "name"))
			}
		}
		if len(parts) > 0 {
			writeKV(&b, "Controlled By", strings.Join(parts, ", "))
		}
	}
	if fins := descStringSlice(meta, "finalizers"); len(fins) > 0 {
		writeKV(&b, "Finalizers", strings.Join(fins, ", "))
	}

	kind := res.Kind
	if kind == "" {
		kind = descStr(obj, "kind")
	}
	switch kind {
	case "Pod":
		describePod(&b, spec, status, usage)
	case "Deployment", "StatefulSet", "DaemonSet", "ReplicaSet":
		describeWorkload(&b, spec, status)
	case "Service":
		describeService(&b, spec, status)
	case "Node":
		describeNode(&b, spec, status)
	case "Job":
		describeJob(&b, spec, status)
	case "CronJob":
		describeCronJob(&b, spec, status)
	case "ConfigMap":
		describeConfigMap(&b, obj)
	case "Secret":
		describeSecret(&b, obj)
	default:
		describeGeneric(&b, spec, status)
	}

	writeEventsSection(&b, events)
	return strings.TrimRight(b.String(), "\n") + "\n"
}

func describePod(b *strings.Builder, spec, status map[string]any, usage *PodUsage) {
	if node := descStr(spec, "nodeName"); node != "" {
		writeKV(b, "Node", node)
	}
	if phase := descStr(status, "phase"); phase != "" {
		writeKV(b, "Status", phase)
	}
	if ip := descStr(status, "podIP"); ip != "" {
		writeKV(b, "IP", ip)
	}
	if qos := descStr(status, "qosClass"); qos != "" {
		writeKV(b, "QoS Class", qos)
	}
	if sa := descStr(spec, "serviceAccountName"); sa != "" {
		writeKV(b, "Service Account", sa)
	}
	if usage != nil {
		writeKV(b, "Live Usage", fmt.Sprintf("cpu=%s  memory=%s", fmtDescCPU(usage.CPUUsedMilli), fmtDescMem(usage.MemUsedBytes)))
	}

	if initConts := descSlice(spec, "initContainers"); len(initConts) > 0 {
		b.WriteString("\nInit Containers:\n")
		writeContainers(b, initConts, indexContainerStatuses(descSlice(status, "initContainerStatuses")))
	}
	if conts := descSlice(spec, "containers"); len(conts) > 0 {
		b.WriteString("\nContainers:\n")
		writeContainers(b, conts, indexContainerStatuses(descSlice(status, "containerStatuses")))
	}
	writeConditions(b, descSlice(status, "conditions"))
	if vols := descSlice(spec, "volumes"); len(vols) > 0 {
		b.WriteString("\nVolumes:\n")
		for _, raw := range vols {
			vm, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			vname := descStr(vm, "name")
			vtype := volumeSourceSummary(vm)
			fmt.Fprintf(b, "  %s: %s\n", vname, vtype)
		}
	}
	writeMapSection(b, "Node-Selectors", descMap(spec, "nodeSelector"), nil)
	if tols := descSlice(spec, "tolerations"); len(tols) > 0 {
		b.WriteString("\nTolerations:\n")
		for _, raw := range tols {
			tm, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			fmt.Fprintf(b, "  %s\n", formatToleration(tm))
		}
	}
}

func indexContainerStatuses(list []any) map[string]map[string]any {
	out := make(map[string]map[string]any, len(list))
	for _, raw := range list {
		if m, ok := raw.(map[string]any); ok {
			out[descStr(m, "name")] = m
		}
	}
	return out
}

func writeContainers(b *strings.Builder, conts []any, statuses map[string]map[string]any) {
	for _, raw := range conts {
		cm, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		name := descStr(cm, "name")
		fmt.Fprintf(b, "  %s:\n", name)
		fmt.Fprintf(b, "    Image:          %s\n", descStr(cm, "image"))
		if ports := descSlice(cm, "ports"); len(ports) > 0 {
			var ps []string
			for _, p := range ports {
				if pm, ok := p.(map[string]any); ok {
					proto := descStr(pm, "protocol")
					if proto == "" {
						proto = "TCP"
					}
					ps = append(ps, fmt.Sprintf("%v/%s", pm["containerPort"], proto))
				}
			}
			fmt.Fprintf(b, "    Ports:          %s\n", strings.Join(ps, ", "))
		}
		if st, ok := statuses[name]; ok {
			if state := formatContainerState(descMap(st, "state")); state != "" {
				fmt.Fprintf(b, "    State:          %s\n", state)
			}
			if last := formatContainerState(descMap(st, "lastState")); last != "" {
				fmt.Fprintf(b, "    Last State:     %s\n", last)
			}
			fmt.Fprintf(b, "    Ready:          %v\n", st["ready"])
			fmt.Fprintf(b, "    Restart Count:  %v\n", st["restartCount"])
		}
		if res := descMap(cm, "resources"); len(res) > 0 {
			if lim := descMap(res, "limits"); len(lim) > 0 {
				fmt.Fprintf(b, "    Limits:         %s\n", formatInlineMap(lim))
			}
			if req := descMap(res, "requests"); len(req) > 0 {
				fmt.Fprintf(b, "    Requests:       %s\n", formatInlineMap(req))
			}
		}
		if mounts := descSlice(cm, "volumeMounts"); len(mounts) > 0 {
			fmt.Fprintf(b, "    Mounts:\n")
			for _, m := range mounts {
				if mm, ok := m.(map[string]any); ok {
					ro := "rw"
					if b, ok := mm["readOnly"].(bool); ok && b {
						ro = "ro"
					}
					fmt.Fprintf(b, "      %s from %s (%s)\n", descStr(mm, "mountPath"), descStr(mm, "name"), ro)
				}
			}
		}
	}
}

func formatContainerState(state map[string]any) string {
	if len(state) == 0 {
		return ""
	}
	if r := descMap(state, "running"); len(r) > 0 {
		return "Running (started " + descStr(r, "startedAt") + ")"
	}
	if w := descMap(state, "waiting"); len(w) > 0 {
		s := "Waiting: " + descStr(w, "reason")
		if msg := descStr(w, "message"); msg != "" {
			s += " - " + msg
		}
		return s
	}
	if t := descMap(state, "terminated"); len(t) > 0 {
		return fmt.Sprintf("Terminated: %s (exit %v)", descStr(t, "reason"), t["exitCode"])
	}
	return ""
}

func volumeSourceSummary(vm map[string]any) string {
	for _, k := range sortedKeys(vm) {
		if k == "name" {
			continue
		}
		if sub, ok := vm[k].(map[string]any); ok {
			if len(sub) == 0 {
				return k
			}
			return k + " (" + formatInlineMap(sub) + ")"
		}
		return k
	}
	return "<unknown>"
}

func formatToleration(tm map[string]any) string {
	key := descStr(tm, "key")
	op := descStr(tm, "operator")
	val := descStr(tm, "value")
	eff := descStr(tm, "effect")
	s := key
	if op == "Exists" {
		s += " op=Exists"
	} else if val != "" {
		s += "=" + val
	}
	if eff != "" {
		s += ":" + eff
	}
	if sec, ok := tm["tolerationSeconds"]; ok {
		s += fmt.Sprintf(" for %vs", sec)
	}
	return strings.TrimSpace(s)
}

func describeWorkload(b *strings.Builder, spec, status map[string]any) {
	if sel := descMap(spec, "selector"); len(sel) > 0 {
		if ml := descMap(sel, "matchLabels"); len(ml) > 0 {
			writeKV(b, "Selector", formatInlineMap(ml))
		}
	}
	if rep, ok := spec["replicas"]; ok {
		writeKV(b, "Replicas", fmt.Sprintf("desired=%v  ready=%v  updated=%v  available=%v",
			rep, status["readyReplicas"], status["updatedReplicas"], status["availableReplicas"]))
	}
	if paused, ok := spec["paused"].(bool); ok && paused {
		writeKV(b, "Paused", "true")
	}
	if strat := descMap(spec, "strategy"); len(strat) > 0 {
		writeKV(b, "Strategy", descStr(strat, "type"))
	}
	if tmpl := descMap(spec, "template"); len(tmpl) > 0 {
		if pspec := descMap(tmpl, "spec"); len(pspec) > 0 {
			if conts := descSlice(pspec, "containers"); len(conts) > 0 {
				b.WriteString("\nPod Template Containers:\n")
				writeContainers(b, conts, nil)
			}
		}
	}
	writeConditions(b, descSlice(status, "conditions"))
}

func describeService(b *strings.Builder, spec, status map[string]any) {
	writeKV(b, "Type", descStr(spec, "type"))
	writeKV(b, "ClusterIP", descStr(spec, "clusterIP"))
	if sa := descStr(spec, "sessionAffinity"); sa != "" {
		writeKV(b, "Session Affinity", sa)
	}
	if sel := descMap(spec, "selector"); len(sel) > 0 {
		writeKV(b, "Selector", formatInlineMap(sel))
	}
	if ports := descSlice(spec, "ports"); len(ports) > 0 {
		b.WriteString("\nPorts:\n")
		for _, raw := range ports {
			pm, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			fmt.Fprintf(b, "  %s  %v -> %v/%s\n", descStr(pm, "name"), pm["port"], pm["targetPort"], descStr(pm, "protocol"))
		}
	}
	if lb := descMap(status, "loadBalancer"); len(lb) > 0 {
		if ing := descSlice(lb, "ingress"); len(ing) > 0 {
			var eps []string
			for _, raw := range ing {
				if im, ok := raw.(map[string]any); ok {
					if ip := descStr(im, "ip"); ip != "" {
						eps = append(eps, ip)
					} else if hn := descStr(im, "hostname"); hn != "" {
						eps = append(eps, hn)
					}
				}
			}
			if len(eps) > 0 {
				writeKV(b, "LoadBalancer", strings.Join(eps, ", "))
			}
		}
	}
}

func describeNode(b *strings.Builder, spec, status map[string]any) {
	if unsched, ok := spec["unschedulable"].(bool); ok {
		writeKV(b, "Unschedulable", fmt.Sprintf("%v", unsched))
	}
	if taints := descSlice(spec, "taints"); len(taints) > 0 {
		b.WriteString("\nTaints:\n")
		for _, raw := range taints {
			if tm, ok := raw.(map[string]any); ok {
				fmt.Fprintf(b, "  %s=%s:%s\n", descStr(tm, "key"), descStr(tm, "value"), descStr(tm, "effect"))
			}
		}
	}
	if addrs := descSlice(status, "addresses"); len(addrs) > 0 {
		b.WriteString("\nAddresses:\n")
		for _, raw := range addrs {
			if am, ok := raw.(map[string]any); ok {
				fmt.Fprintf(b, "  %s: %s\n", descStr(am, "type"), descStr(am, "address"))
			}
		}
	}
	writeMapSection(b, "Capacity", descMap(status, "capacity"), nil)
	writeMapSection(b, "Allocatable", descMap(status, "allocatable"), nil)
	writeMapSection(b, "System Info", descMap(status, "nodeInfo"), nil)
	writeConditions(b, descSlice(status, "conditions"))
}

func describeJob(b *strings.Builder, spec, status map[string]any) {
	writeKV(b, "Parallelism", fmt.Sprintf("%v", spec["parallelism"]))
	writeKV(b, "Completions", fmt.Sprintf("%v", spec["completions"]))
	writeKV(b, "Pods Statuses", fmt.Sprintf("active=%v  succeeded=%v  failed=%v",
		status["active"], status["succeeded"], status["failed"]))
	writeConditions(b, descSlice(status, "conditions"))
}

func describeCronJob(b *strings.Builder, spec, status map[string]any) {
	writeKV(b, "Schedule", descStr(spec, "schedule"))
	writeKV(b, "Suspend", fmt.Sprintf("%v", spec["suspend"]))
	writeKV(b, "Concurrency Policy", descStr(spec, "concurrencyPolicy"))
	if last := descStr(status, "lastScheduleTime"); last != "" {
		writeKV(b, "Last Schedule Time", last)
	}
}

func describeConfigMap(b *strings.Builder, obj map[string]any) {
	data := descMap(obj, "data")
	b.WriteString("\nData:\n")
	if len(data) == 0 {
		b.WriteString("  <none>\n")
		return
	}
	for _, k := range sortedKeys(data) {
		val := fmt.Sprintf("%v", data[k])
		fmt.Fprintf(b, "  %s: (%d bytes)\n", k, len(val))
		for _, ln := range strings.Split(strings.TrimRight(val, "\n"), "\n") {
			fmt.Fprintf(b, "    %s\n", ln)
		}
	}
}

func describeSecret(b *strings.Builder, obj map[string]any) {
	if typ := descStr(obj, "type"); typ != "" {
		writeKV(b, "Type", typ)
	}
	data := descMap(obj, "data")
	b.WriteString("\nData:\n")
	if len(data) == 0 {
		b.WriteString("  <none>\n")
		return
	}
	for _, k := range sortedKeys(data) {
		raw, _ := data[k].(string)
		dec, err := base64.StdEncoding.DecodeString(raw)
		if err == nil && utf8.Valid(dec) {
			fmt.Fprintf(b, "  %s: %d bytes\n", k, len(dec))
		} else {
			fmt.Fprintf(b, "  %s: %d bytes (binary)\n", k, len(raw))
		}
	}
}

func describeGeneric(b *strings.Builder, spec, status map[string]any) {
	if len(spec) > 0 {
		b.WriteString("\nSpec:\n")
		for _, k := range sortedKeys(spec) {
			fmt.Fprintf(b, "  %s: %v\n", k, summarizeDescVal(spec[k]))
		}
	}
	if len(status) > 0 {
		b.WriteString("\nStatus:\n")
		for _, k := range sortedKeys(status) {
			if k == "conditions" {
				continue
			}
			fmt.Fprintf(b, "  %s: %v\n", k, summarizeDescVal(status[k]))
		}
	}
	writeConditions(b, descSlice(status, "conditions"))
}

func summarizeDescVal(v any) string {
	switch x := v.(type) {
	case map[string]any:
		return "{" + formatInlineMap(x) + "}"
	case []any:
		return fmt.Sprintf("[%d items]", len(x))
	default:
		return fmt.Sprintf("%v", x)
	}
}

func writeConditions(b *strings.Builder, conds []any) {
	if len(conds) == 0 {
		return
	}
	b.WriteString("\nConditions:\n")
	for _, raw := range conds {
		cm, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		line := fmt.Sprintf("  %-22s %-6s", descStr(cm, "type"), descStr(cm, "status"))
		if r := descStr(cm, "reason"); r != "" {
			line += " " + r
		}
		if msg := descStr(cm, "message"); msg != "" {
			line += " — " + msg
		}
		b.WriteString(line + "\n")
	}
}

func writeEventsSection(b *strings.Builder, events []ObjectEvent) {
	b.WriteString("\nEvents:\n")
	if len(events) == 0 {
		b.WriteString("  <none>\n")
		return
	}
	for _, ev := range events {
		cnt := ""
		if ev.Count > 1 {
			cnt = fmt.Sprintf(" (x%d)", ev.Count)
		}
		fmt.Fprintf(b, "  %-8s %-20s %-6s %s%s\n", ev.Type, ev.Reason, ev.Age, ev.Message, cnt)
	}
}

func fmtDescCPU(milli int64) string {
	return fmt.Sprintf("%dm", milli)
}

func fmtDescMem(bytes int64) string {
	const mib = 1024 * 1024
	const gib = 1024 * mib
	if bytes >= gib && bytes%gib == 0 {
		return fmt.Sprintf("%dGi", bytes/gib)
	}
	return fmt.Sprintf("%dMi", bytes/mib)
}

func writeKV(b *strings.Builder, k, v string) {
	if v == "" {
		return
	}
	fmt.Fprintf(b, "%-16s %s\n", k+":", v)
}

func writeMapSection(b *strings.Builder, title string, m map[string]any, skip func(string) bool) {
	if len(m) == 0 {
		return
	}
	keys := sortedKeys(m)
	var kept []string
	for _, k := range keys {
		if skip != nil && skip(k) {
			continue
		}
		kept = append(kept, k)
	}
	if len(kept) == 0 {
		return
	}
	fmt.Fprintf(b, "%s:\n", title)
	for _, k := range kept {
		fmt.Fprintf(b, "  %s=%v\n", k, m[k])
	}
}

func formatInlineMap(m map[string]any) string {
	keys := sortedKeys(m)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%v", k, m[k]))
	}
	return strings.Join(parts, ", ")
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func descMap(m map[string]any, key string) map[string]any {
	if m == nil {
		return nil
	}
	sub, _ := m[key].(map[string]any)
	return sub
}

func descSlice(m map[string]any, key string) []any {
	if m == nil {
		return nil
	}
	sub, _ := m[key].([]any)
	return sub
}

func descStr(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	s, _ := m[key].(string)
	return s
}

func descStringSlice(m map[string]any, key string) []string {
	raw := descSlice(m, key)
	if len(raw) == 0 {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, v := range raw {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}
