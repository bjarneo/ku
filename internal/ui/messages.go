package ui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/bjarneo/ku/internal/k8s"
	"github.com/bjarneo/ku/internal/upgrade"
)

const (
	opTimeout           = 15 * time.Second
	refreshInterval     = 2 * time.Second
	watchResyncInterval = 30 * time.Second
	logTailLines        = 1000 // initial server-side tail, so we never fetch the whole log
	logBatchMax         = 2048 // lines drained per update, so a burst renders at once
)

// --- messages ---------------------------------------------------------------

type statusMsg struct {
	text string
	err  bool
}

type resourcesLoadedMsg struct {
	client *k8s.Client
	seq    int
	res    k8s.ResourceInfo
	ns     string
	tbl    *k8s.Table
	err    error
}

type detailLoadedMsg struct {
	client   *k8s.Client
	seq      int
	res      k8s.ResourceInfo
	ns, name string
	title    string
	yaml     string
	describe bool
	err      error
}

type configLoadedMsg struct {
	client   *k8s.Client
	seq      int
	res      k8s.ResourceInfo
	ns, name string
	title    string
	obj      map[string]interface{}
	usage    *k8s.PodUsage
	events   []k8s.ObjectEvent
	err      error
}

type namespacesMsg struct {
	client *k8s.Client
	names  []string
	err    error
}

type containersMsg struct {
	client     *k8s.Client
	seq        int
	source     screen
	ns, pod    string
	containers []k8s.PodContainer
	forExec    bool // true: open a shell; false: stream logs
	err        error
}

type deploymentLogsMsg struct {
	client   *k8s.Client
	seq      int
	source   screen
	res      k8s.ResourceInfo
	ns, name string
	targets  []k8s.LogTarget
	err      error
}

type podSelectorMsg struct {
	client   *k8s.Client
	seq      int
	owner    string
	ns       string
	selector string
	err      error
}

type ownerTargetMsg struct {
	client *k8s.Client
	seq    int
	target k8s.OwnerTarget
	err    error
}

type servicePortsMsg struct {
	client   *k8s.Client
	ns, name string
	ports    []k8s.ServicePort
	err      error
}

type revisionsMsg struct {
	client    *k8s.Client
	seq       int
	ns, name  string
	revisions []k8s.RolloutRevision
	err       error
}

type helmReleasesMsg struct {
	client   *k8s.Client
	seq      int
	releases []k8s.HelmRelease
	err      error
}

type accessCheckMsg struct {
	client *k8s.Client
	seq    int
	title  string
	body   string
	err    error
}

type actionDoneMsg struct {
	text   string
	err    error
	reload bool
}

type clientReadyMsg struct {
	seq    int
	client *k8s.Client
	err    error
}

// nodeCordonStateMsg reports whether a node is currently cordoned, so the UI can
// open the right confirm (cordon vs uncordon) for the toggle.
type nodeCordonStateMsg struct {
	client   *k8s.Client
	name     string
	cordoned bool
	err      error
}

type cockpitLoadedMsg struct {
	client   *k8s.Client
	seq      int
	overview *k8s.ClusterOverview
	err      error
}

type editReadyMsg struct {
	client   *k8s.Client
	path     string
	original string
	res      k8s.ResourceInfo
	ns, name string
	err      error
}

type tickMsg time.Time

type watchStartedMsg struct {
	session int
	ch      <-chan struct{}
	cancel  context.CancelFunc
	err     error
}

type watchEventMsg struct {
	session int
	closed  bool
}

// termTickMsg drives the embedded terminal's repaint loop.
type termTickMsg struct{ session int }

// termDoneMsg signals that an exec session ended.
type termDoneMsg struct {
	session int
	err     error
}

// logEvent carries one streamed log line, or signals end/error of a stream.
// session distinguishes the active stream from a stale one left behind.
type logEvent struct {
	session int
	line    string
	err     error
	done    bool
}

// crdsDiscoveredMsg carries the result of the sidebar's CRD discovery button.
// client guards against a context switch landing a stale result.
type crdsDiscoveredMsg struct {
	client *k8s.Client
	crds   []k8s.ResourceInfo
}

// startupReadyMsg carries the result of connecting to the cluster and loading
// the config in the background while the splash screen shows.
type startupReadyMsg struct {
	client         *k8s.Client
	catalog        []navCatGroup
	plugins        []plugin
	pluginWarnings []string
	cfgErr         error
	err            error
}

// updateAvailableMsg carries a newer release tag found by the background update
// check. It is sent only when a strictly newer release exists.
type updateAvailableMsg struct{ latest string }

// --- commands ---------------------------------------------------------------

func opCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), opTimeout)
}

// startupCmd connects to the cluster and resolves the sidebar catalog off the
// UI thread so the splash can animate. Flags take precedence over the
// remembered context; a stale remembered context falls back to the default.
func startupCmd(opts Options, saved savedState, hasSaved bool, keys keyMap) tea.Cmd {
	return func() tea.Msg {
		ctxName := opts.Context
		if ctxName == "" && hasSaved {
			ctxName = saved.Context
		}
		cl, err := k8s.NewClient(ctxName, opts.Kubeconfig, opts.Impersonate)
		var authErr *k8s.ExecAuthError
		if err != nil && opts.Context == "" && ctxName != "" && !errors.As(err, &authErr) {
			cl, err = k8s.NewClient("", opts.Kubeconfig, opts.Impersonate)
		}
		if err != nil {
			return startupReadyMsg{err: err}
		}
		catalog := defaultNavCatalog()
		var plugins []plugin
		var warnings []string
		cfg, found, cfgErr := loadConfig()
		if found {
			if c := cfg.sidebarCatalog(); len(c) > 0 {
				catalog = c
			}
			plugins, warnings = cfg.pluginCatalog(keys)
		}
		return startupReadyMsg{client: cl, catalog: catalog, plugins: plugins, pluginWarnings: warnings, cfgErr: cfgErr}
	}
}

// checkUpdateCmd asks GitHub for the latest release off the UI thread, so the
// network call never delays startup. It reports a version only when one is
// strictly newer than current; on any error (offline, rate-limited) or when up
// to date, latest is empty and the UI stays quiet.
func checkUpdateCmd(current string) tea.Cmd {
	return func() tea.Msg {
		latest, err := upgrade.Latest()
		if err != nil || !upgrade.IsNewer(current, latest) {
			return nil // no update, offline, or rate-limited: stay quiet
		}
		return updateAvailableMsg{latest: latest}
	}
}

func discoverCRDsCmd(cl *k8s.Client) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := opCtx()
		defer cancel()
		return crdsDiscoveredMsg{client: cl, crds: cl.DiscoverCRDs(ctx)}
	}
}

func loadResourceCmd(cl *k8s.Client, seq int, res k8s.ResourceInfo, ns, fieldSelector, labelSelector string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := opCtx()
		defer cancel()
		tbl, err := cl.ListTableWithMetrics(ctx, res, ns, fieldSelector, labelSelector)
		return resourcesLoadedMsg{client: cl, seq: seq, res: res, ns: ns, tbl: tbl, err: err}
	}
}

func startWatchCmd(cl *k8s.Client, session int, res k8s.ResourceInfo, ns, fieldSelector, labelSelector, resourceVersion string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithCancel(context.Background())
		ch, err := cl.WatchChanges(ctx, res, ns, fieldSelector, labelSelector, resourceVersion)
		if err != nil {
			cancel()
			return watchStartedMsg{session: session, err: err}
		}
		return watchStartedMsg{session: session, ch: ch, cancel: cancel}
	}
}

func waitWatchEventCmd(session int, ch <-chan struct{}) tea.Cmd {
	return func() tea.Msg {
		_, ok := <-ch
		return watchEventMsg{session: session, closed: !ok}
	}
}

func podSelectorCmd(cl *k8s.Client, seq int, res k8s.ResourceInfo, ns, name string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := opCtx()
		defer cancel()
		sel, err := cl.PodSelector(ctx, res, ns, name)
		owner := res.Resource + "/" + name
		if res.Singular != "" {
			owner = res.Singular + "/" + name
		}
		return podSelectorMsg{client: cl, seq: seq, owner: owner, ns: ns, selector: sel, err: err}
	}
}

func ownerTargetCmd(cl *k8s.Client, seq int, res k8s.ResourceInfo, ns, name string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := opCtx()
		defer cancel()
		target, err := cl.ResolveOwnerTarget(ctx, res, ns, name)
		return ownerTargetMsg{client: cl, seq: seq, target: target, err: err}
	}
}

func loadDetailCmd(cl *k8s.Client, seq int, res k8s.ResourceInfo, ns, name string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := opCtx()
		defer cancel()
		y, err := cl.GetYAML(ctx, res, ns, name, true) // decode secrets for viewing
		title := res.Resource + "/" + name
		if ns != "" {
			title = ns + "/" + name
		}
		return detailLoadedMsg{client: cl, seq: seq, res: res, ns: ns, name: name, title: title, yaml: y, err: err}
	}
}

func loadDescribeCmd(cl *k8s.Client, seq int, res k8s.ResourceInfo, ns, name string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := opCtx()
		defer cancel()
		body, err := cl.Describe(ctx, res, ns, name)
		title := "describe " + res.Resource + "/" + name
		if ns != "" {
			title = "describe " + ns + "/" + name
		}
		return detailLoadedMsg{client: cl, seq: seq, res: res, ns: ns, name: name, title: title, yaml: body, describe: true, err: err}
	}
}

func loadConfigCmd(cl *k8s.Client, seq int, res k8s.ResourceInfo, ns, name string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := opCtx()
		defer cancel()
		var (
			obj    map[string]interface{}
			err    error
			usage  *k8s.PodUsage
			events []k8s.ObjectEvent
			wg     sync.WaitGroup
		)
		wg.Add(2)
		go func() {
			defer wg.Done()
			obj, err = cl.GetObject(ctx, res, ns, name)
		}()
		go func() {
			defer wg.Done()
			if evs, eerr := cl.ObjectEvents(ctx, res, ns, name); eerr == nil {
				events = evs
			}
		}()
		if res.IsPod() && ns != "" {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if u, uerr := cl.PodUsage(ctx, ns, name); uerr == nil {
					usage = &u
				}
			}()
		}
		wg.Wait()
		title := res.Resource + "/" + name
		if ns != "" {
			title = ns + "/" + name
		}
		return configLoadedMsg{client: cl, seq: seq, res: res, ns: ns, name: name, title: title, obj: obj, usage: usage, events: events, err: err}
	}
}

type nodeDebugReadyMsg struct {
	client    *k8s.Client
	ns        string
	pod       string
	container string
	node      string
	err       error
}

type ephemeralDebugReadyMsg struct {
	client    *k8s.Client
	ns        string
	pod       string
	container string
	err       error
}

// createNodeDebugCmd spawns a debug pod on the node and waits for it to run.
// It uses a longer timeout than opCtx because the image may need pulling.
func createNodeDebugCmd(cl *k8s.Client, ns, node string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		pod, container, err := cl.CreateNodeDebugPod(ctx, ns, node)
		return nodeDebugReadyMsg{client: cl, ns: ns, pod: pod, container: container, node: node, err: err}
	}
}

func attachEphemeralDebugCmd(cl *k8s.Client, ns, pod, image string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		cont, err := cl.AttachEphemeralContainer(ctx, ns, pod, "", image)
		return ephemeralDebugReadyMsg{client: cl, ns: ns, pod: pod, container: cont, err: err}
	}
}

func copyFromPodCmd(cl *k8s.Client, ns, pod, remotePath, localPath string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if err := cl.CopyFromPod(ctx, ns, pod, "", remotePath, localPath); err != nil {
			return actionDoneMsg{err: err}
		}
		dst := localPath
		if dst == "" {
			dst = remotePath
		}
		return actionDoneMsg{text: "copied from " + pod + " -> " + dst}
	}
}

func copyToPodCmd(cl *k8s.Client, ns, pod, localPath, remoteDir string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if err := cl.CopyToPod(ctx, ns, pod, "", localPath, remoteDir); err != nil {
			return actionDoneMsg{err: err}
		}
		return actionDoneMsg{text: "copied " + localPath + " -> " + pod + ":" + remoteDir}
	}
}

// deletePodCmd removes a pod without surfacing a status message (used to clean
// up node debug pods).
func deletePodCmd(cl *k8s.Client, ns, pod string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := opCtx()
		defer cancel()
		_ = cl.DeletePod(ctx, ns, pod)
		return nil
	}
}

func loadCockpitCmd(cl *k8s.Client, seq int) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := opCtx()
		defer cancel()
		o, err := cl.ClusterStats(ctx)
		return cockpitLoadedMsg{client: cl, seq: seq, overview: o, err: err}
	}
}

func namespacesCmd(cl *k8s.Client) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := opCtx()
		defer cancel()
		names, err := cl.Namespaces(ctx)
		return namespacesMsg{client: cl, names: names, err: err}
	}
}

func containersCmd(cl *k8s.Client, seq int, source screen, ns, pod string, forExec bool) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := opCtx()
		defer cancel()
		containers, err := cl.PodContainers(ctx, ns, pod)
		return containersMsg{client: cl, seq: seq, source: source, ns: ns, pod: pod, containers: containers, forExec: forExec, err: err}
	}
}

func deploymentLogsCmd(cl *k8s.Client, seq int, source screen, res k8s.ResourceInfo, ns, name string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := opCtx()
		defer cancel()
		targets, err := cl.WorkloadLogTargets(ctx, res, ns, name)
		return deploymentLogsMsg{client: cl, seq: seq, source: source, res: res, ns: ns, name: name, targets: targets, err: err}
	}
}

func servicePortsCmd(cl *k8s.Client, ns, name string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := opCtx()
		defer cancel()
		ports, err := cl.ServicePorts(ctx, ns, name)
		return servicePortsMsg{client: cl, ns: ns, name: name, ports: ports, err: err}
	}
}

func podPortsCmd(cl *k8s.Client, ns, name string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := opCtx()
		defer cancel()
		ports, err := cl.PodPorts(ctx, ns, name)
		return servicePortsMsg{client: cl, ns: ns, name: name, ports: ports, err: err}
	}
}

func deleteCmd(cl *k8s.Client, res k8s.ResourceInfo, ns, name string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := opCtx()
		defer cancel()
		err := cl.Delete(ctx, res, ns, name)
		if err != nil {
			return actionDoneMsg{err: err}
		}
		return actionDoneMsg{text: "deleted " + name, reload: true}
	}
}

// bulkDeleteCmd deletes each row in turn with its own request timeout so one
// failure or slow deletion does not block removing the remaining rows.
func bulkDeleteCmd(cl *k8s.Client, res k8s.ResourceInfo, rows []k8s.Row) tea.Cmd {
	return func() tea.Msg {
		return runBulkDelete(res, rows, cl.Delete)
	}
}

func runBulkDelete(res k8s.ResourceInfo, rows []k8s.Row, del func(context.Context, k8s.ResourceInfo, string, string) error) actionDoneMsg {
	var failed int
	var lastErr error
	for _, r := range rows {
		ctx, cancel := opCtx()
		err := del(ctx, res, r.Namespace, r.Name)
		cancel()
		if err != nil {
			failed++
			lastErr = err
		}
	}
	ok := len(rows) - failed
	if ok == 0 {
		return actionDoneMsg{err: lastErr}
	}
	if failed > 0 {
		return actionDoneMsg{err: fmt.Errorf("deleted %d %s, %d failed: %w", ok, res.Resource, failed, lastErr)}
	}
	return actionDoneMsg{text: fmt.Sprintf("deleted %d %s", ok, res.Resource), reload: true}
}

func scaleCmd(cl *k8s.Client, res k8s.ResourceInfo, ns, name string, n int) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := opCtx()
		defer cancel()
		err := cl.Scale(ctx, res, ns, name, n)
		if err != nil {
			return actionDoneMsg{err: err}
		}
		return actionDoneMsg{text: "scaled " + name, reload: true}
	}
}

func restartCmd(cl *k8s.Client, res k8s.ResourceInfo, ns, name string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := opCtx()
		defer cancel()
		if err := cl.RolloutRestart(ctx, res, ns, name); err != nil {
			return actionDoneMsg{err: err}
		}
		return actionDoneMsg{text: "restarted " + name, reload: true}
	}
}

func triggerJobCmd(cl *k8s.Client, ns, name string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := opCtx()
		defer cancel()
		job, err := cl.TriggerCronJob(ctx, ns, name)
		if err != nil {
			return actionDoneMsg{err: err}
		}
		return actionDoneMsg{text: "triggered job " + job}
	}
}

func forceDeleteCmd(cl *k8s.Client, res k8s.ResourceInfo, ns, name string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := opCtx()
		defer cancel()
		if err := cl.ForceDelete(ctx, res, ns, name); err != nil {
			return actionDoneMsg{err: err}
		}
		return actionDoneMsg{text: "force deleted " + name, reload: true}
	}
}

func evictPodCmd(cl *k8s.Client, ns, name string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := opCtx()
		defer cancel()
		if err := cl.EvictPod(ctx, ns, name); err != nil {
			return actionDoneMsg{err: err}
		}
		return actionDoneMsg{text: "evicted " + name, reload: true}
	}
}

func toggleCronJobSuspendCmd(cl *k8s.Client, ns, name string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := opCtx()
		defer cancel()
		suspended, err := cl.ToggleCronJobSuspend(ctx, ns, name)
		if err != nil {
			return actionDoneMsg{err: err}
		}
		verb := "resumed"
		if suspended {
			verb = "suspended"
		}
		return actionDoneMsg{text: verb + " " + name, reload: true}
	}
}

func toggleDeploymentPauseCmd(cl *k8s.Client, ns, name string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := opCtx()
		defer cancel()
		paused, err := cl.ToggleDeploymentPause(ctx, ns, name)
		if err != nil {
			return actionDoneMsg{err: err}
		}
		verb := "resumed rollout for"
		if paused {
			verb = "paused rollout for"
		}
		return actionDoneMsg{text: verb + " " + name, reload: true}
	}
}

func revisionsCmd(cl *k8s.Client, seq int, ns, name string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := opCtx()
		defer cancel()
		revs, err := cl.DeploymentRevisions(ctx, ns, name)
		return revisionsMsg{client: cl, seq: seq, ns: ns, name: name, revisions: revs, err: err}
	}
}

func rollbackDeploymentCmd(cl *k8s.Client, ns, name string, revision int64) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := opCtx()
		defer cancel()
		if err := cl.RollbackDeployment(ctx, ns, name, revision); err != nil {
			return actionDoneMsg{err: err}
		}
		return actionDoneMsg{text: fmt.Sprintf("rolled back %s to rev %d", name, revision), reload: true}
	}
}

func helmReleasesCmd(cl *k8s.Client, seq int, ns string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := opCtx()
		defer cancel()
		rels, err := cl.ListHelmReleases(ctx, ns)
		return helmReleasesMsg{client: cl, seq: seq, releases: rels, err: err}
	}
}

func checkAccessCmd(cl *k8s.Client, seq int, res k8s.ResourceInfo, ns, name, identity string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := opCtx()
		defer cancel()
		results, err := cl.CheckAccess(ctx, res, ns, name)
		if err != nil {
			return accessCheckMsg{client: cl, seq: seq, err: err}
		}
		title := "RBAC " + res.Key()
		if name != "" {
			title = "RBAC " + qualified(ns, name)
		}
		return accessCheckMsg{
			client: cl,
			seq:    seq,
			title:  title,
			body:   k8s.FormatAccessCheck(res, ns, name, identity, results),
		}
	}
}

func applyManifestCmd(cl *k8s.Client, defaultNS string, yamlBytes []byte) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := opCtx()
		defer cancel()
		applied, err := cl.ApplyManifest(ctx, defaultNS, yamlBytes)
		if err != nil {
			return actionDoneMsg{err: err}
		}
		return actionDoneMsg{text: fmt.Sprintf("applied %d objects (%s)", len(applied), strings.Join(applied, ", ")), reload: true}
	}
}

// nodeCordonStateCmd reads a node's current schedulable state so the toggle can
// pick cordon vs uncordon.
func nodeCordonStateCmd(cl *k8s.Client, name string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := opCtx()
		defer cancel()
		cordoned, err := cl.NodeCordoned(ctx, name)
		return nodeCordonStateMsg{client: cl, name: name, cordoned: cordoned, err: err}
	}
}

func cordonCmd(cl *k8s.Client, name string, uncordon bool) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := opCtx()
		defer cancel()
		verb, err := "cordoned", cl.Cordon(ctx, name)
		if uncordon {
			verb, err = "uncordoned", cl.Uncordon(ctx, name)
		}
		if err != nil {
			return actionDoneMsg{err: err}
		}
		return actionDoneMsg{text: verb + " " + name, reload: true}
	}
}

// drainCmd cordons a node and evicts its pods. Drain can take minutes (the
// Eviction API waits on PodDisruptionBudgets), so it runs under its own generous
// timeout rather than the short opCtx used by quick mutations.
func drainCmd(cl *k8s.Client, name string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		res, err := cl.Drain(ctx, name)
		if err != nil {
			return actionDoneMsg{err: fmt.Errorf("drain %s: %w (evicted %d)", name, err, res.Evicted), reload: true}
		}
		text := fmt.Sprintf("drained %s: evicted %d", name, res.Evicted)
		if len(res.Skipped) > 0 {
			text += fmt.Sprintf(", skipped %d", len(res.Skipped))
		}
		return actionDoneMsg{text: text, reload: true}
	}
}

// switchContextCmd rebuilds the client for another context. It carries the
// impersonation forward, so switching context does not silently drop the
// identity the session was started with.
func switchContextCmd(seq int, name, kubeconfig string, imp k8s.Impersonation) tea.Cmd {
	return func() tea.Msg {
		cl, err := k8s.NewClient(name, kubeconfig, imp)
		return clientReadyMsg{seq: seq, client: cl, err: err}
	}
}

func prepareEditCmd(cl *k8s.Client, res k8s.ResourceInfo, ns, name string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := opCtx()
		defer cancel()
		y, err := cl.GetYAML(ctx, res, ns, name, false) // raw base64 for round-trip edits
		if err != nil {
			return editReadyMsg{client: cl, err: err}
		}
		safe := strings.NewReplacer("/", "_", " ", "_").Replace(name)
		f, err := os.CreateTemp("", "ku-"+safe+"-*.yaml")
		if err != nil {
			return editReadyMsg{client: cl, err: err}
		}
		if _, err := f.WriteString(y); err != nil {
			f.Close()
			os.Remove(f.Name())
			return editReadyMsg{client: cl, err: err}
		}
		f.Close()
		return editReadyMsg{client: cl, path: f.Name(), original: y, res: res, ns: ns, name: name}
	}
}

func applyEditCmd(cl *k8s.Client, res k8s.ResourceInfo, ns, name, path string) tea.Cmd {
	return func() tea.Msg {
		defer os.Remove(path)
		data, err := os.ReadFile(path)
		if err != nil {
			return actionDoneMsg{err: err}
		}
		ctx, cancel := opCtx()
		defer cancel()
		if err := cl.Apply(ctx, res, ns, name, data); err != nil {
			return actionDoneMsg{err: err}
		}
		return actionDoneMsg{text: "applied " + name, reload: true}
	}
}

func cancelEditCmd(path string) tea.Cmd {
	return func() tea.Msg {
		os.Remove(path)
		return statusMsg{text: "edit cancelled", err: false}
	}
}

func tickCmd() tea.Cmd {
	return tea.Tick(refreshInterval, func(t time.Time) tea.Msg { return tickMsg(t) })
}

// editorCommand returns the program and args to open path. It honors $EDITOR
// then $VISUAL (which may include flags), then falls back to whatever is
// installed, preferring nvim, then vim, nano, and finally vi.
func editorCommand(path string) (string, []string) {
	ed := strings.TrimSpace(os.Getenv("EDITOR"))
	if ed == "" {
		ed = strings.TrimSpace(os.Getenv("VISUAL"))
	}
	if ed == "" {
		for _, cand := range []string{"nvim", "vim", "nano", "vi"} {
			if _, err := exec.LookPath(cand); err == nil {
				ed = cand
				break
			}
		}
	}
	if ed == "" {
		ed = "vi"
	}
	fields := strings.Fields(ed)
	args := append(fields[1:], path)
	return fields[0], args
}
