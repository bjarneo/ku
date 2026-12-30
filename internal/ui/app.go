package ui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/spinner"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/vt"
	"github.com/creack/pty"

	"github.com/bjarneo/ku/internal/k8s"
)

type screen int

const (
	screenTable screen = iota
	screenConfig
	screenDetail
	screenLogs
	screenCockpit
)

type overlayKind int

const (
	overlayNone overlayKind = iota
	overlaySelector
	overlayHelp
	overlayConfirm
	overlayTerm
	overlayCommand
)

type focusKind int

const (
	focusMain focusKind = iota
	focusSidebar
)

const (
	headerHeight = 1
	footerHeight = 1
	minSidebar   = 60 // hide the sidebar below this terminal width
)

// target identifies a single object an action operates on.
type target struct {
	res  k8s.ResourceInfo
	ns   string
	name string
}

// rowRef names a table row by namespace and name. An empty namespace matches
// on name alone (cluster-scoped resources).
type rowRef struct {
	ns   string
	name string
}

// navSnapshot records a previous screen/resource/scope so Backspace can return
// to it after following links like N, P, u, or :.
type navSnapshot struct {
	screen          screen
	res             k8s.ResourceInfo
	namespace       string
	nodeScope       string
	labelScope      string
	labelScopeOwner string
	selected        rowRef
}

// App is the root Bubble Tea model.
type App struct {
	client  *k8s.Client
	theme   Theme
	keys    keyMap
	navCat  []navCatGroup // sidebar catalog (from config or built-in defaults)
	plugins []plugin      // user shortcuts from config, matched against the current resource

	crds     []k8s.ResourceInfo // CRDs surfaced by the sidebar discovery button
	crdState crdState

	// Startup splash: the program shows the logo + spinner while the cluster
	// connection and config load run in the background (startupCmd). opts/saved
	// are kept so the load result can be applied; startErr surfaces a fatal
	// connection error to Run after the program exits.
	splash               bool
	pickedStartupContext bool
	opts                 Options
	saved                savedState
	hasSaved             bool
	startErr             error

	width, height int // usable area, inside the outer gutter
	gutter        int // equal padding (cells) on every side

	res        k8s.ResourceInfo
	namespace  string // "" means all namespaces
	lastNS     string // remembered specific namespace for the all-ns toggle
	pinnedNS   []string
	navHistory []navSnapshot

	screen  screen
	focus   focusKind
	sidebar sidebar
	cockpit cockpitView
	table   tableView
	config  configView
	detail  detailView
	logs    logView

	cockpitAt time.Time // last cockpit refresh, for throttling

	overlay overlayKind
	sel     selector
	help    helpView
	confirm confirmView
	term    termView
	command commandView

	termSession int

	// pending action context
	scaleTarget       target
	rollbackTarget    target
	configTarget      target
	detailTarget      target
	logTarget         target
	logPrevious       map[string]bool
	execTarget        target
	pendingSelect     rowRef // row to highlight after the next successful table load
	nodeScope         string // non-empty: the pods list is scoped to this node's pods
	labelScope        string // non-empty: the pods list is scoped by this label selector
	labelScopeOwner   string // human label for labelScope, e.g. "deployment/api"
	portForwardTarget target
	portForwardPorts  []k8s.ServicePort
	portForwards      []portForward
	nextPortForwardID int
	helmReleases      []k8s.HelmRelease
	themeBase         Theme // theme to restore on theme-picker cancel

	logSession       int
	loadSeq          int
	lookupSeq        int
	watchSession     int
	watchCancel      context.CancelFunc
	watchCh          <-chan struct{}
	watchActive      bool
	tableRefreshedAt time.Time

	spin      spinner.Model
	loading   bool
	status    string
	statusErr bool

	updateVersion string // newer release found by the background check ("" = none)

	// Access mode. dev scopes the sidebar to app-level resources and disables node
	// operations; it is set once at startup. readOnly blocks every mutating action
	// and starts true (read-only) unless --edit is passed; it can be toggled at
	// runtime from the command palette.
	dev      bool
	readOnly bool

	// impersonate is the identity every cluster call acts as, from
	// --as/--as-group/--as-uid. Set once at startup and never persisted; it
	// changes who you are, not what edit mode allows.
	impersonate k8s.Impersonation
}

func newSpinner(th Theme) spinner.Model {
	sp := spinner.New()
	sp.Spinner = spinner.MiniDot
	sp.Style = th.Spinner
	return sp
}

// NewApp builds the root model for a connected client.
func NewApp(cl *k8s.Client, th Theme, navCat []navCatGroup) App {
	a := App{theme: th, keys: defaultKeys()}
	a.spin = newSpinner(th)
	a.connect(cl, navCat)
	return a
}

// connect wires up the views and initial state for a freshly connected client.
// It is used both by NewApp and by the splash screen once startup finishes; the
// spinner is left untouched so its tick loop carries over.
func (a *App) connect(cl *k8s.Client, navCat []navCatGroup) {
	a.client = cl
	a.navCat = navCat
	a.sidebar = newSidebar(a.theme, cl.Registry(), navCat, a.crds, a.crdState, a.dev)
	a.cockpit = newCockpitView(a.theme)
	a.table = newTableView(a.theme)
	a.config = newConfigView(a.theme)
	a.detail = newDetailView(a.theme)
	a.logs = newLogView(a.theme)
	a.sel = newSelector(a.theme)
	a.help = newHelpView(a.theme, a.keys)
	a.help.note = a.modeNote()
	a.term = newTermView(a.theme)
	a.command = newCommandView(a.theme)

	if ri, ok := cl.Registry().Resolve("pods"); ok {
		a.res = ri
	} else if all := cl.Registry().All(); len(all) > 0 {
		a.res = all[0]
	}
	// The cluster overview (cockpit) is the default landing screen.
	a.screen = screenCockpit
	a.sidebar.syncTo(overviewKey)
	a.namespace = cl.Namespace
	a.lastNS = cl.Namespace
	if a.lastNS == "" {
		a.lastNS = "default"
	}
	if cl.DiscoveryWarning != "" {
		a.setStatus(cl.DiscoveryWarning, true)
	}
}

// adoptStartup applies the background startup result, leaving the splash for the
// cockpit. A fatal connection error is surfaced to Run via startErr and quits.
func (a App) adoptStartup(m startupReadyMsg) (tea.Model, tea.Cmd) {
	if m.err != nil {
		a.startErr = m.err
		return a, tea.Quit
	}
	a.splash = false
	a.connect(m.client, m.catalog)
	// A fresh session starts with the sidebar focused, so the menu is one key
	// away without pressing tab first. A terminal too narrow for the sidebar
	// keeps focus on the main pane, and a --resource start lands on its table.
	a.focus = focusSidebar
	// connect rebuilds the help view, so the plugin column must be set after it.
	a.plugins = m.plugins
	a.help.extra = pluginHelpGroups(a.plugins)
	if m.cfgErr != nil {
		a.setStatus("config: "+m.cfgErr.Error()+"; using defaults", true)
	}
	if len(m.pluginWarnings) > 0 {
		a.setStatus("config: "+strings.Join(m.pluginWarnings, "; "), true)
	}
	switch {
	case a.opts.Namespace != "":
		a.namespace = a.opts.Namespace
		a.lastNS = a.opts.Namespace
	case a.hasSaved && a.saved.Context == m.client.ContextName:
		// Only restore the namespace if we connected to the saved context.
		a.namespace = a.saved.Namespace
		if a.saved.Namespace != "" {
			a.lastNS = a.saved.Namespace
		}
	}
	if a.hasSaved && len(a.saved.PinnedNamespaces) > 0 {
		a.pinnedNS = append([]string(nil), a.saved.PinnedNamespaces...)
	}
	if a.opts.Resource != "" {
		if ri, ok := m.client.Registry().Resolve(a.opts.Resource); ok {
			a.useResource(ri)
		}
	}
	if a.pickedStartupContext {
		a.pickedStartupContext = false
		a.persist()
	}
	a.relayout()
	if !a.sidebarVisible() {
		a.focus = focusMain
	}
	a.loading = true // keep the spinner running through the first load
	if a.screen == screenCockpit {
		a.cockpitAt = time.Now()
	}
	return a, tea.Batch(tickCmd(), a.loadCmd())
}

func (a App) Init() tea.Cmd {
	if a.splash {
		if a.overlay == overlaySelector {
			// Waiting for the user to choose a context before connecting.
			return checkUpdateCmd(a.opts.Version)
		}
		// Animate the spinner while the cluster connection and config load run in
		// the background. The update check runs alongside and never blocks startup.
		return tea.Batch(a.spin.Tick, startupCmd(a.opts, a.saved, a.hasSaved, a.keys), checkUpdateCmd(a.opts.Version))
	}
	return tea.Batch(a.spin.Tick, tickCmd(), a.loadCmd())
}

// loadCmd fetches the data for the current screen: the cockpit overview, or the
// active resource's table.
func (a App) loadCmd() tea.Cmd {
	if a.screen == screenCockpit {
		return loadCockpitCmd(a.client, a.loadSeq)
	}
	return loadResourceCmd(a.client, a.loadSeq, a.res, a.namespace, a.scopeSelector(), a.scopeLabelSelector())
}

func (a App) bodyH() int {
	h := a.height - headerHeight - footerHeight
	if h < 1 {
		return 1
	}
	return h
}

func (a App) sidebarVisible() bool {
	return a.width >= minSidebar && len(a.sidebar.selectable) > 0
}

func (a App) sidebarWidth() int {
	return clamp(a.width/5, 18, 28)
}

func (a *App) relayout() {
	bh := a.bodyH()
	if a.sidebarVisible() {
		sw := a.sidebarWidth()
		a.sidebar.setSize(paneContentWidth(sw), paneContentHeight(bh))
		mainW := a.width - sw - paneGap
		a.table.setSize(paneContentWidth(mainW), paneContentHeight(bh))
	} else {
		a.table.setSize(paneContentWidth(a.width), paneContentHeight(bh))
	}
	a.config.setSize(paneContentWidth(a.width), paneContentHeight(bh))
	a.detail.setSize(paneContentWidth(a.width), paneContentHeight(bh))
	a.logs.setSize(paneContentWidth(a.width), paneContentHeight(bh))
}

func (a *App) setStatus(text string, isErr bool) {
	a.status = text
	a.statusErr = isErr
}

func (a *App) clearStatus() {
	a.status = ""
	a.statusErr = false
}

// --- Update -----------------------------------------------------------------

func (a App) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch m := msg.(type) {
	case tea.WindowSizeMsg:
		// Reserve an equal gutter on every side, then let all layout work against
		// the reduced area; View pads it back. Skipped on small terminals where
		// the space is too precious.
		a.gutter = 1
		if m.Width < 24 || m.Height < 10 {
			a.gutter = 0
		}
		a.width = m.Width - 2*a.gutter
		a.height = m.Height - 2*a.gutter
		if a.splash {
			return a, nil // no panes to lay out yet
		}
		if !a.sidebarVisible() {
			a.focus = focusMain
		}
		a.relayout()
		if a.overlay == overlayTerm {
			a.term.setSize(a.width, a.bodyH())
		}
		return a, nil

	case tea.KeyMsg:
		// Ignore input until the cluster is connected, except ctrl+c or the
		// startup context picker when no current-context is configured.
		if a.splash && a.overlay != overlaySelector && m.String() != "ctrl+c" {
			return a, nil
		}
		return a.handleKey(m)

	case tea.PasteMsg:
		return a.pasteTermText(m.Content)

	case tea.ClipboardMsg:
		return a.pasteTermText(m.Content)

	case tea.MouseMsg:
		return a.handleTermMouse(m)

	case startupReadyMsg:
		return a.adoptStartup(m)

	case updateAvailableMsg:
		// Persistent, unobtrusive: the footer shows the notice until the binary is
		// upgraded. Sent only when a newer release exists (see checkUpdateCmd).
		a.updateVersion = m.latest
		return a, nil

	case spinner.TickMsg:
		var cmd tea.Cmd
		a.spin, cmd = a.spin.Update(m)
		// Keep the tick loop alive during the startup splash and any data load.
		if (a.splash && a.overlay == overlayNone) || a.loading {
			return a, cmd
		}
		return a, nil

	case tickMsg:
		cmds := []tea.Cmd{tickCmd()}
		switch {
		case a.screen == screenTable && a.overlay == overlayNone && !a.loading &&
			(!a.watchActive || time.Time(m).Sub(a.tableRefreshedAt) >= watchResyncInterval):
			a.loading = true
			a.loadSeq++
			cmds = append(cmds, loadResourceCmd(a.client, a.loadSeq, a.res, a.namespace, a.scopeSelector(), a.scopeLabelSelector()), a.spin.Tick)
		case a.screen == screenCockpit && a.overlay == overlayNone && !a.loading &&
			time.Time(m).Sub(a.cockpitAt) >= 5*time.Second:
			// The cockpit aggregates many lists, so refresh it less often.
			a.loading = true
			a.cockpitAt = time.Time(m)
			a.loadSeq++
			cmds = append(cmds, loadCockpitCmd(a.client, a.loadSeq), a.spin.Tick)
		}
		return a, tea.Batch(cmds...)

	case watchStartedMsg:
		if m.session != a.watchSession || a.screen != screenTable {
			if m.cancel != nil {
				m.cancel()
			}
			return a, nil
		}
		if m.err != nil {
			a.watchActive = false
			return a, nil
		}
		a.watchCancel = m.cancel
		a.watchCh = m.ch
		a.watchActive = true
		return a, waitWatchEventCmd(m.session, m.ch)

	case watchEventMsg:
		if m.session != a.watchSession {
			return a, nil
		}
		if m.closed {
			a.watchActive = false
			a.watchCancel = nil
			a.watchCh = nil
			return a, nil
		}
		cmds := []tea.Cmd{waitWatchEventCmd(m.session, a.watchCh)}
		if a.screen == screenTable && a.overlay == overlayNone && !a.loading {
			a.loading = true
			a.loadSeq++
			cmds = append(cmds, loadResourceCmd(a.client, a.loadSeq, a.res, a.namespace, a.scopeSelector(), a.scopeLabelSelector()), a.spin.Tick)
		}
		return a, tea.Batch(cmds...)

	case cockpitLoadedMsg:
		if m.client != a.client || m.seq != a.loadSeq {
			return a, nil
		}
		a.loading = false
		if m.err != nil {
			a.setStatus(trimErr(m.err), true)
		} else {
			a.cockpit.setData(m.overview)
			a.clearStatus()
		}
		return a, nil

	case resourcesLoadedMsg:
		if m.client == a.client && m.seq == a.loadSeq && m.res.Key() == a.res.Key() && m.ns == a.namespace {
			a.loading = false
			a.tableRefreshedAt = time.Now()
			if m.err != nil {
				a.setStatus(trimErr(m.err), true)
			} else {
				a.table.setData(m.tbl)
				if a.pendingSelect.name != "" {
					a.table.selectRow(a.pendingSelect.ns, a.pendingSelect.name)
					a.pendingSelect = rowRef{}
				}
				a.clearStatus()
				if !a.watchActive && a.screen == screenTable && m.tbl != nil && m.tbl.ResourceVersion != "" {
					return a, a.startWatch(m.tbl.ResourceVersion)
				}
			}
		}
		return a, nil

	case detailLoadedMsg:
		// Ignore a stale fetch: only apply if it matches the object currently
		// being viewed (the user may have navigated away and back to another).
		if m.client == a.client && m.seq == a.loadSeq && a.screen == screenDetail &&
			m.res.Key() == a.detailTarget.res.Key() &&
			m.ns == a.detailTarget.ns && m.name == a.detailTarget.name {
			if m.err != nil {
				a.detail.setMessage(m.title, "Error: "+m.err.Error())
			} else if m.describe {
				a.detail.setDescribe(m.title, m.yaml)
			} else {
				a.detail.setYAML(m.title, m.yaml)
			}
		}
		return a, nil

	case configLoadedMsg:
		// Ignore stale fetches if the user moved to another object before this
		// response arrived.
		if m.client == a.client && m.seq == a.loadSeq && a.screen == screenConfig &&
			m.res.Key() == a.configTarget.res.Key() &&
			m.ns == a.configTarget.ns && m.name == a.configTarget.name {
			if m.err != nil {
				a.config.setMessage(m.title, "Error: "+m.err.Error())
			} else {
				a.config.setObject(m.res, m.title, m.obj, m.usage, m.events)
			}
		}
		return a, nil

	case namespacesMsg:
		if m.client != a.client {
			return a, nil
		}
		if a.overlay == overlaySelector && a.sel.kind == selNamespace {
			if m.err != nil {
				a.setStatus(trimErr(m.err), true)
				a.overlay = overlayNone
				return a, nil
			}
			items := []selItem{{title: "all namespaces", desc: "0 · *", id: "*"}}
			pinnedSet := make(map[string]bool, len(a.pinnedNS))
			for idx, pn := range a.pinnedNS {
				pinnedSet[pn] = true
				desc := "★ pinned"
				if idx < 9 {
					desc = itoa(idx+1) + " · ★ pinned"
				}
				items = append(items, selItem{title: pn, desc: desc, id: pn})
			}
			for _, n := range m.names {
				if pinnedSet[n] {
					continue
				}
				items = append(items, selItem{title: n, id: n})
			}
			a.sel.setItems(items)
		}
		return a, nil

	case containersMsg:
		return a.handleContainers(m)

	case servicePortsMsg:
		return a.handleServicePorts(m)

	case revisionsMsg:
		return a.handleRevisions(m)

	case helmReleasesMsg:
		return a.handleHelmReleases(m)

	case accessCheckMsg:
		return a.handleAccessCheck(m)

	case portForwardReadyMsg:
		return a.handlePortForwardReady(m)

	case portForwardDoneMsg:
		return a.handlePortForwardDone(m)

	case nodeDebugReadyMsg:
		if m.client != a.client {
			if m.pod != "" {
				a.setStatus("node shell cancelled after context switch", false)
				return a, deletePodCmd(m.client, m.ns, m.pod)
			}
			return a, nil
		}
		if m.err != nil {
			a.setStatus("node shell: "+trimErr(m.err), true)
			return a, nil
		}
		return a.startNodeExec(m)

	case ephemeralDebugReadyMsg:
		if m.client != a.client {
			return a, nil
		}
		if m.err != nil {
			a.setStatus("debug: "+trimErr(m.err), true)
			return a, nil
		}
		title := "debug " + m.pod + " › " + m.container
		return a.startExec(m.client, m.ns, m.pod, m.container, title, []string{"sh"}, nil)

	case actionDoneMsg:
		if m.err != nil {
			a.setStatus(trimErr(m.err), true)
			return a, nil
		}
		a.setStatus(m.text, false)
		if m.reload {
			return a.reload()
		}
		return a, nil

	case clientReadyMsg:
		if m.seq != 0 && m.seq != a.lookupSeq {
			return a, nil
		}
		if m.err != nil {
			a.setStatus(trimErr(m.err), true)
			return a, nil
		}
		return a.adoptClient(m.client)

	case nodeCordonStateMsg:
		if m.client != a.client {
			return a, nil
		}
		if m.err != nil {
			a.setStatus("cordon: "+trimErr(m.err), true)
			return a, nil
		}
		a.clearStatus()
		if m.cordoned {
			return a.confirmAction("Uncordon node", "Uncordon "+m.name+" (allow scheduling)?", false,
				cordonCmd(a.client, m.name, true))
		}
		return a.confirmAction("Cordon node", "Cordon "+m.name+" (stop new pods)?", false,
			cordonCmd(a.client, m.name, false))

	case crdsDiscoveredMsg:
		if m.client != a.client {
			return a, nil // a context switch landed first; ignore the stale result
		}
		a.client.Registry().Merge(m.crds) // make them searchable via the : jump
		a.crds = m.crds
		a.crdState = crdReady
		a.rebuildSidebar()
		if len(m.crds) == 0 {
			a.setStatus("no CRDs found", false)
		} else {
			a.setStatus("discovered "+itoa(len(m.crds))+" CRDs", false)
		}
		return a, nil

	case editReadyMsg:
		if m.client != a.client {
			if m.path != "" {
				os.Remove(m.path)
			}
			return a, nil
		}
		if m.err != nil {
			a.setStatus("edit: "+trimErr(m.err), true)
			return a, nil
		}
		return a.startEdit(m)

	case termTickMsg:
		if a.overlay == overlayTerm && m.session == a.termSession && !a.term.finished {
			return a, termTick(m.session)
		}
		return a, nil

	case termDoneMsg:
		return a.handleTermDone(m)

	case logEvent:
		if m.session != a.logSession || a.screen != screenLogs {
			return a, nil
		}
		// Apply this event plus any others already buffered, so a burst (notably
		// the initial tail) costs one viewport sync and render instead of one per
		// line.
		a.applyLogEvent(m)
	drain:
		for n := 0; n < logBatchMax; n++ {
			select {
			case ev := <-a.logs.ch:
				if ev.session == a.logSession {
					a.applyLogEvent(ev)
				}
			default:
				break drain
			}
		}
		a.logs.syncViewport()
		if a.logs.streams <= 0 {
			return a, nil // every stream ended; stop waiting
		}
		return a, waitForLog(a.logs.ch, a.logs.done, a.logs.session)

	case deploymentLogsMsg:
		return a.handleDeploymentLogs(m)

	case podSelectorMsg:
		return a.handlePodSelector(m)

	case ownerTargetMsg:
		return a.handleOwnerTarget(m)

	case statusMsg:
		a.setStatus(m.text, m.err)
		return a, nil

	case pluginRunMsg:
		return a.execPlugin(m.plugin, m.vars)

	case editModeMsg:
		a.readOnly = !m.edit
		a.help.note = a.modeNote()
		if m.edit {
			a.setStatus("edit mode on: mutating actions enabled", false)
		} else {
			a.setStatus("read-only mode: writes disabled", false)
		}
		return a, nil
	}

	return a.routeAux(msg)
}

// --- mouse routing ----------------------------------------------------------

func (a App) handleTermMouse(msg tea.MouseMsg) (tea.Model, tea.Cmd) {
	if a.overlay != overlayTerm || a.term.isEdit || a.term.finished || a.term.em == nil {
		return a, nil
	}
	mouse := msg.Mouse()
	mouse.X -= 1 + panePaddingX + a.gutter
	mouse.Y -= headerHeight + 1 + panePaddingY + 1 + a.gutter
	if mouse.X < 0 || mouse.Y < 0 || mouse.X >= a.term.cols || mouse.Y >= a.term.rows {
		return a, nil
	}
	a.term.em.SendMouse(termMouseEvent(msg, mouse))
	return a, nil
}

func termMouseEvent(msg tea.MouseMsg, mouse tea.Mouse) uv.MouseEvent {
	m := uv.Mouse{X: mouse.X, Y: mouse.Y, Button: mouse.Button, Mod: mouse.Mod}
	switch msg.(type) {
	case tea.MouseClickMsg:
		return uv.MouseClickEvent(m)
	case tea.MouseReleaseMsg:
		return uv.MouseReleaseEvent(m)
	case tea.MouseWheelMsg:
		return uv.MouseWheelEvent(m)
	case tea.MouseMotionMsg:
		return uv.MouseMotionEvent(m)
	default:
		return uv.MouseMotionEvent(m)
	}
}

// activePager returns the pager backing the current screen, or nil when the
// screen is not a pager (table, cockpit, overlays).
func (a *App) activePager() *pager {
	switch a.screen {
	case screenLogs:
		return &a.logs.pager
	case screenDetail:
		return &a.detail.pager
	case screenConfig:
		return &a.config.pager
	}
	return nil
}

// copyStatus is the shared "copied ..." message for log selection copies.
func copyStatus(text string, lines int) string {
	unit := "lines"
	if lines == 1 {
		unit = "line"
	}
	return fmt.Sprintf("copied %d %s (%d chars) to clipboard", lines, unit, utf8.RuneCountInString(text))
}

// routeAux forwards auxiliary messages (e.g. cursor blink) to the focused input.
func (a App) routeAux(msg tea.Msg) (tea.Model, tea.Cmd) {
	if a.overlay == overlaySelector {
		var cmd tea.Cmd
		a.sel, _, cmd = a.sel.Update(msg)
		return a, cmd
	}
	if a.screen == screenTable && a.table.filtering {
		var cmd tea.Cmd
		a.table, cmd = a.table.Update(msg)
		return a, cmd
	}
	if p := a.activePager(); p != nil && (p.filtering || p.searching) {
		cmd := p.update(msg)
		return a, cmd
	}
	return a, nil
}

// filterInput reports whether a text filter is capturing keystrokes, so global
// single-key actions (command, docs) don't fire while the user is typing.
func (a App) filterInput() bool {
	if a.screen == screenTable && a.table.filtering {
		return true
	}
	if p := a.activePager(); p != nil && (p.filtering || p.searching || p.selecting) {
		return true
	}
	return false
}

// --- key routing ------------------------------------------------------------

func (a App) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	// The embedded terminal captures every key (incl. ctrl+c) except detach.
	if a.overlay == overlayTerm {
		return a.updateTerm(msg)
	}

	if msg.String() == "ctrl+c" {
		a.stopWatch()
		a.logs.stop()
		a.stopPortForwards()
		return a, tea.Quit
	}

	switch a.overlay {
	case overlaySelector:
		return a.updateSelector(msg)
	case overlayHelp:
		if key.Matches(msg, a.keys.Help, a.keys.Back) || msg.String() == "q" {
			a.overlay = overlayNone
			return a, nil
		}
		a.help = a.help.Update(msg)
		return a, nil
	case overlayConfirm:
		return a.updateConfirm(msg)
	case overlayCommand:
		switch msg.String() {
		case "y", "c", "enter":
			a.overlay = overlayNone
			if a.command.command != "" {
				a.setStatus("copied kubectl command", false)
				return a, tea.SetClipboard(a.command.command)
			}
			return a, nil
		}
		if key.Matches(msg, a.keys.Back) || key.Matches(msg, a.keys.Command) || msg.String() == "q" {
			a.overlay = overlayNone
		}
		return a, nil
	}

	if !a.filterInput() {
		switch {
		case key.Matches(msg, a.keys.Command):
			return a.openCommand()
		case key.Matches(msg, a.keys.Docs):
			return a.openDocs()
		case key.Matches(msg, a.keys.EditMode):
			return a.toggleEditMode()
		}
	}

	switch a.screen {
	case screenConfig:
		return a.updateConfig(msg)
	case screenDetail:
		return a.updateDetail(msg)
	case screenLogs:
		return a.updateLogs(msg)
	case screenCockpit:
		return a.updateCockpit(msg)
	default:
		return a.updateTable(msg)
	}
}

func (a App) updateCockpit(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch {
	case key.Matches(msg, a.keys.Quit):
		a.logs.stop()
		a.stopPortForwards()
		return a, tea.Quit
	case key.Matches(msg, a.keys.Help):
		a.help.reset()
		a.overlay = overlayHelp
		return a, nil
	case key.Matches(msg, a.keys.Palette):
		return a.openPalette()
	case key.Matches(msg, a.keys.Jump):
		return a.openResourceJump()
	case key.Matches(msg, a.keys.Namespace):
		return a.openNamespacePicker()
	case key.Matches(msg, a.keys.Context):
		return a.openContextPicker()
	case key.Matches(msg, a.keys.Refresh):
		return a.reloadCockpit()
	case key.Matches(msg, a.keys.Focus):
		if a.sidebarVisible() {
			a.focus = toggleFocus(a.focus)
		}
		return a, nil
	}
	if a.focus == focusSidebar {
		return a.updateSidebarKeys(msg)
	}
	return a, nil
}

func (a App) updateTable(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	// Filtering captures all typing until it ends.
	if a.table.filtering {
		switch s := msg.String(); {
		case key.Matches(msg, a.keys.Back):
			a.table.stopFilter(true)
			return a, nil
		case s == "enter":
			a.table.stopFilter(false)
			return a, nil
		default:
			// Bare up/down confirm the filter and move in one press. Only the
			// bare arrows: k/j must stay typeable as filter text.
			if s == "up" || s == "down" {
				a.table.stopFilter(false)
			}
			var cmd tea.Cmd
			a.table, cmd = a.table.Update(msg)
			return a, cmd
		}
	}

	// Global keys, available regardless of which pane has focus.
	switch {
	case key.Matches(msg, a.keys.Quit):
		a.stopWatch()
		a.logs.stop()
		a.stopPortForwards()
		return a, tea.Quit
	case key.Matches(msg, a.keys.Back):
		// esc clears an applied filter, then multi-select marks, then an active
		// scope; otherwise it is a no-op on the table.
		if a.table.filterActive() {
			a.table.stopFilter(true)
			a.setStatus("filter cleared", false)
			return a, nil
		}
		if a.table.markedCount() > 0 {
			a.table.clearMarks()
			a.setStatus("selection cleared", false)
			return a, nil
		}
		if a.nodeScope != "" || a.labelScope != "" {
			a.nodeScope = ""
			a.labelScope = ""
			a.labelScopeOwner = ""
			a.stopWatch()
			a.setStatus("showing all pods", false)
			return a.reload()
		}
		return a, nil
	case key.Matches(msg, a.keys.Help):
		a.help.reset()
		a.overlay = overlayHelp
		return a, nil
	case key.Matches(msg, a.keys.Palette):
		return a.openPalette()
	case key.Matches(msg, a.keys.Jump):
		return a.openResourceJump()
	case key.Matches(msg, a.keys.Namespace):
		return a.openNamespacePicker()
	case key.Matches(msg, a.keys.Context):
		return a.openContextPicker()
	case key.Matches(msg, a.keys.AllNS):
		return a.toggleAllNS()
	case key.Matches(msg, a.keys.Refresh):
		return a.reload()
	case key.Matches(msg, a.keys.Wide):
		// Affects the always-visible table, so it works from either pane.
		a.table.toggleWide()
		return a, nil
	case key.Matches(msg, a.keys.Focus):
		if a.sidebarVisible() {
			a.focus = toggleFocus(a.focus)
		}
		return a, nil
	case key.Matches(msg, a.keys.NavBack):
		return a.popNavHistory()
	case key.Matches(msg, a.keys.Filter):
		a.focus = focusMain
		a.table.startFilter()
		return a, nil
	case key.Matches(msg, a.keys.LabelFilter):
		return a.openLabelFilter()
	default:
		if handled, model, cmd := a.handlePinnedNSKey(msg); handled {
			return model, cmd
		}
	}

	if a.focus == focusSidebar {
		return a.updateSidebarKeys(msg)
	}
	return a.updateMainKeys(msg)
}

func (a App) updateSidebarKeys(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch {
	case key.Matches(msg, a.keys.Up):
		a.sidebar.moveUp()
		return a, nil
	case key.Matches(msg, a.keys.Down):
		a.sidebar.moveDown()
		return a, nil
	case key.Matches(msg, a.keys.Top):
		a.sidebar.moveTop()
		return a, nil
	case key.Matches(msg, a.keys.Bottom):
		a.sidebar.moveBottom()
		return a, nil
	case key.Matches(msg, a.keys.PageUp, a.keys.HalfUp):
		a.sidebar.move(-5)
		return a, nil
	case key.Matches(msg, a.keys.PageDown, a.keys.HalfDown):
		a.sidebar.move(5)
		return a, nil
	case msg.String() == "enter" || msg.String() == "right" || msg.String() == "l":
		if e, ok := a.sidebar.current(); ok {
			return a.openNavEntry(e)
		}
		return a, nil
	}
	return a, nil
}

func (a App) updateMainKeys(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch {
	case msg.String() == "left":
		// Scroll the table left first; only jump to the sidebar once it is already
		// at its leftmost column, so wide tables stay reachable on small screens.
		if a.table.scrollLeft() {
			return a, nil
		}
		if a.sidebarVisible() {
			a.focus = focusSidebar
		}
		return a, nil
	case msg.String() == "h":
		// h keeps its original meaning (focus the sidebar); only the arrows scroll.
		if a.sidebarVisible() {
			a.focus = focusSidebar
		}
		return a, nil
	case msg.String() == "right":
		// `l` is the Logs shortcut, so only the right arrow scrolls columns.
		a.table.scrollRight()
		return a, nil
	case key.Matches(msg, a.keys.Enter):
		return a.openConfig()
	case key.Matches(msg, a.keys.Describe):
		return a.openDescribe()
	case key.Matches(msg, a.keys.YAML):
		return a.openDetail()
	case key.Matches(msg, a.keys.Logs):
		return a.openLogs()
	case key.Matches(msg, a.keys.DeployLogs):
		return a.openDeploymentLogs()
	case key.Matches(msg, a.keys.Node):
		return a.gotoPodNode()
	case key.Matches(msg, a.keys.NodePods):
		return a.gotoNodePods()
	case key.Matches(msg, a.keys.Owner):
		return a.gotoOwner()
	case key.Matches(msg, a.keys.PortForward):
		return a.openServicePortForward()
	case key.Matches(msg, a.keys.Edit):
		return a.openEdit()
	case key.Matches(msg, a.keys.Shell):
		return a.openShellOrScale()
	case key.Matches(msg, a.keys.Sort):
		return a.openSort()
	case key.Matches(msg, a.keys.Restart):
		return a.openRestart()
	case key.Matches(msg, a.keys.Trigger):
		return a.openTriggerJob()
	case key.Matches(msg, a.keys.MarkRow):
		a.table.toggleMark()
		return a, nil
	case key.Matches(msg, a.keys.DeleteAll):
		return a.openDeleteAll()
	case key.Matches(msg, a.keys.Delete):
		return a.openDelete()
	case key.Matches(msg, a.keys.Cordon):
		return a.openCordon()
	case key.Matches(msg, a.keys.Drain):
		return a.openDrain()
	default:
		// Plugins come last so a built-in binding always wins; the catalog
		// already refuses keys the built-ins use.
		if p, ok := a.pluginForKey(msg); ok {
			return a.runPlugin(p)
		}
		var cmd tea.Cmd
		a.table, cmd = a.table.Update(msg)
		return a, cmd
	}
}

// handlePagerKeys handles the keys shared by every pager screen (logs, YAML
// detail, config): selection mode, wrap toggle, regex filter, and copy. It
// reports handled=false for keys the screen owns (its exit/back and
// screen-specific actions), so each screen's switch handles those itself.
func (a *App) handlePagerKeys(p *pager, msg tea.KeyMsg) (tea.Cmd, bool) {
	// Selection mode captures movement and copy keys until it ends.
	if p.selecting {
		switch {
		case key.Matches(msg, a.keys.Back):
			p.stopSelect()
		case key.Matches(msg, a.keys.Mark):
			p.mark()
		case key.Matches(msg, a.keys.Copy) || msg.String() == "enter":
			text, n := p.copySelection(), p.selCount()
			p.stopSelect()
			if text == "" {
				return nil, true
			}
			a.setStatus(copyStatus(text, n), false)
			return tea.SetClipboard(text), true
		case key.Matches(msg, a.keys.Up):
			p.moveSel(-1)
		case key.Matches(msg, a.keys.Down):
			p.moveSel(1)
		case key.Matches(msg, a.keys.PageUp):
			p.moveSel(-p.vp.Height())
		case key.Matches(msg, a.keys.PageDown):
			p.moveSel(p.vp.Height())
		case key.Matches(msg, a.keys.HalfUp):
			p.moveSel(-p.vp.Height() / 2)
		case key.Matches(msg, a.keys.HalfDown):
			p.moveSel(p.vp.Height() / 2)
		case key.Matches(msg, a.keys.Top):
			p.setSelCursor(0)
		case key.Matches(msg, a.keys.Bottom):
			p.setSelCursor(len(p.selLines) - 1)
		}
		return nil, true
	}
	// ctrl+w toggles wrap in any state, including while filtering where plain w
	// is filter text.
	if msg.String() == "ctrl+w" {
		p.toggleWrap()
		return nil, true
	}
	// Filtering captures all typing until it ends.
	if p.filtering {
		switch s := msg.String(); {
		case key.Matches(msg, a.keys.Back):
			p.stopFilter(true)
		case s == "enter":
			p.stopFilter(false)
		default:
			// Bare up/down confirm the filter and scroll in one press. Only the
			// bare arrows: k/j must stay typeable as filter text.
			if s == "up" || s == "down" {
				p.stopFilter(false)
			}
			return p.update(msg), true
		}
		return nil, true
	}
	// In-context search captures all typing until confirmed or canceled.
	if p.searching {
		switch s := msg.String(); {
		case key.Matches(msg, a.keys.Back):
			p.stopSearch(true)
		case s == "enter":
			p.stopSearch(false)
		default:
			return p.update(msg), true
		}
		return nil, true
	}
	switch {
	case key.Matches(msg, a.keys.Back) && p.searchActive():
		p.stopSearch(true) // esc clears an active search highlight first
		return nil, true
	case key.Matches(msg, a.keys.Back) && p.filterActive():
		p.stopFilter(true) // esc clears an applied filter before leaving the screen
		return nil, true
	case msg.String() == "ctrl+f":
		p.startSearch()
		return nil, true
	case msg.String() == "n" && p.searchActive():
		p.nextSearchHit(1)
		return nil, true
	case msg.String() == "N" && p.searchActive():
		p.nextSearchHit(-1)
		return nil, true
	case msg.String() == "S":
		ext := "txt"
		switch a.screen {
		case screenLogs:
			ext = "log"
		case screenDetail:
			if !a.detail.describe {
				ext = "yaml"
			}
		}
		path, err := exportPagerContent("", p.title, ext, p.copyAll())
		if err != nil {
			a.setStatus("export: "+trimErr(err), true)
		} else {
			a.setStatus("saved "+path, false)
		}
		return nil, true
	case key.Matches(msg, a.keys.Filter):
		p.startFilter()
		return nil, true
	case key.Matches(msg, a.keys.Wrap):
		p.toggleWrap()
		return nil, true
	case key.Matches(msg, a.keys.CopyAll):
		if text := p.copyAll(); text != "" {
			a.setStatus(copyStatus(text, len(p.lines)), false)
			return tea.SetClipboard(text), true
		}
		return nil, true
	case key.Matches(msg, a.keys.Select):
		p.startSelect()
		return nil, true
	}
	return nil, false
}

func (a App) updateConfig(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if cmd, done := a.handlePagerKeys(&a.config.pager, msg); done {
		return a, cmd
	}
	switch {
	case key.Matches(msg, a.keys.Back) || msg.String() == "q":
		a.screen = screenTable
		return a, nil
	case key.Matches(msg, a.keys.Describe):
		return a.openDescribeTarget(a.configTarget)
	case key.Matches(msg, a.keys.YAML):
		return a.openDetailTarget(a.configTarget)
	case key.Matches(msg, a.keys.Edit):
		return a.editTarget(a.configTarget)
	case key.Matches(msg, a.keys.DeployLogs):
		return a.openDeploymentLogsTarget(a.configTarget)
	case key.Matches(msg, a.keys.PortForward):
		return a.openServicePortForwardTarget(a.configTarget)
	case key.Matches(msg, a.keys.Trigger):
		return a.openTriggerJobTarget(a.configTarget)
	case key.Matches(msg, a.keys.Top):
		a.config.vp.GotoTop()
		return a, nil
	case key.Matches(msg, a.keys.Bottom):
		a.config.vp.GotoBottom()
		return a, nil
	default:
		return a, a.config.update(msg)
	}
}

func (a App) updateDetail(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if cmd, done := a.handlePagerKeys(&a.detail.pager, msg); done {
		return a, cmd
	}
	switch {
	case key.Matches(msg, a.keys.Back) || msg.String() == "q":
		a.screen = screenTable
		return a, nil
	case key.Matches(msg, a.keys.Enter):
		return a.openConfigTarget(a.detailTarget)
	case key.Matches(msg, a.keys.Describe) && !a.detail.describe:
		return a.openDescribeTarget(a.detailTarget)
	case key.Matches(msg, a.keys.YAML) && a.detail.describe:
		return a.openDetailTarget(a.detailTarget)
	case key.Matches(msg, a.keys.Edit):
		return a.editTarget(a.detailTarget)
	case key.Matches(msg, a.keys.DeployLogs):
		return a.openDeploymentLogsTarget(a.detailTarget)
	case key.Matches(msg, a.keys.PortForward):
		return a.openServicePortForwardTarget(a.detailTarget)
	case key.Matches(msg, a.keys.Trigger):
		return a.openTriggerJobTarget(a.detailTarget)
	case key.Matches(msg, a.keys.Top):
		a.detail.vp.GotoTop()
		return a, nil
	case key.Matches(msg, a.keys.Bottom):
		a.detail.vp.GotoBottom()
		return a, nil
	default:
		return a, a.detail.update(msg)
	}
}

func (a App) updateLogs(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if cmd, done := a.handlePagerKeys(&a.logs.pager, msg); done {
		return a, cmd
	}
	switch {
	case key.Matches(msg, a.keys.Back) || msg.String() == "q":
		a.logs.stop()
		a.logSession++
		a.screen = screenTable
		return a, nil
	case key.Matches(msg, a.keys.Clear):
		a.logs.clearLogs()
		a.setStatus("cleared logs", false)
		return a, nil
	case msg.String() == "J":
		a.logs.toggleJSON()
		if a.logs.jsonPretty {
			a.setStatus("json log formatting on", false)
		} else {
			a.setStatus("json log formatting off", false)
		}
		return a, nil
	case msg.String() == "t":
		return a.openLogWindowPicker()
	case key.Matches(msg, a.keys.Previous) && a.logs.previousAvailable && a.logs.deploy == "":
		mode := k8s.LogPrevious
		if a.logs.isPrevious() {
			mode = k8s.LogCurrent
		}
		return a.startPodLogsOpts(a.logs.ns, a.logs.pod, a.logs.cont, true, k8s.LogOptions{
			TailLines:    a.logs.tailLines,
			SinceSeconds: a.logs.sinceSeconds,
			Mode:         mode,
			Timestamps:   a.logs.timestamps,
		})
	case key.Matches(msg, a.keys.Timestamps):
		ts := !a.logs.timestamps
		opts := k8s.LogOptions{
			TailLines:    a.logs.tailLines,
			SinceSeconds: a.logs.sinceSeconds,
			Mode:         a.logs.mode,
			Timestamps:   ts,
		}
		if a.logs.deploy != "" {
			return a.startDeploymentLogsOpts(a.logs.workloadKind, a.logs.ns, a.logs.deploy, a.logs.targets, opts)
		}
		if a.logs.pod != "" {
			return a.startPodLogsOpts(a.logs.ns, a.logs.pod, a.logs.cont, a.logs.previousAvailable, opts)
		}
		return a, nil
	case key.Matches(msg, a.keys.Follow) && !a.logs.isPrevious():
		a.logs.follow = !a.logs.follow
		a.logs.stickToBottom()
		return a, nil
	case key.Matches(msg, a.keys.Top):
		a.logs.follow = false
		a.logs.vp.GotoTop()
		return a, nil
	case key.Matches(msg, a.keys.Bottom):
		a.logs.vp.GotoBottom()
		return a, nil
	default:
		return a, a.logs.update(msg)
	}
}

func (a App) updateSelector(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	previewing := a.sel.kind == selTheme
	var res selResult
	var cmd tea.Cmd
	a.sel, res, cmd = a.sel.Update(msg)
	switch {
	case res.canceled:
		a.overlay = overlayNone
		if previewing {
			a.applyTheme(a.themeBase)
		}
		if a.splash && a.client == nil {
			return a, tea.Quit
		}
		return a, nil
	case res.accepted:
		a.overlay = overlayNone
		return a.applySelection(res)
	}
	if previewing {
		a.previewTheme()
	}
	return a, cmd
}

func (a App) updateTerm(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	// After the shell exits, any key dismisses the panel.
	if a.term.finished {
		a.term.stop()
		a.overlay = overlayNone
		a.screen = screenTable
		return a, nil
	}
	// ctrl+\ detaches/cancels without killing ku.
	if msg.String() == "ctrl+\\" {
		note := "shell detached"
		if a.term.isEdit {
			os.Remove(a.term.editPath) // cancelled: discard the unsaved edit
			note = "edit cancelled"
		}
		cleanup := a.term.onClose // e.g. delete the node debug pod
		a.term.stop()
		a.termSession++
		a.overlay = overlayNone
		a.screen = screenTable
		a.setStatus(note, false)
		return a, cleanup
	}
	if isPasteKey(msg) {
		return a, tea.ReadClipboard
	}
	if ti, ok := translateKey(msg); ok && a.term.input != nil {
		select {
		case a.term.input <- ti:
		default: // drop if the input buffer is somehow saturated
		}
	}
	return a, nil
}

func (a App) pasteTermText(text string) (tea.Model, tea.Cmd) {
	if a.overlay != overlayTerm || a.term.finished || a.term.input == nil || text == "" {
		return a, nil
	}
	select {
	case a.term.input <- termInput{text: text}:
	default:
	}
	return a, nil
}

func isPasteKey(msg tea.KeyMsg) bool {
	key := msg.Key()
	if key.Mod != tea.ModCtrl|tea.ModShift {
		return false
	}
	code := key.Code
	if key.BaseCode != 0 {
		code = key.BaseCode
	}
	return code == 'v' || code == 'V'
}

func (a App) updateConfirm(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "y", "Y", "enter":
		a.overlay = overlayNone
		return a, a.confirm.action
	case "n", "N", "esc":
		a.overlay = overlayNone
		return a, a.confirm.cancel
	}
	return a, nil
}

// --- actions ----------------------------------------------------------------

func (a *App) stopWatch() {
	if a.watchCancel != nil {
		a.watchCancel()
		a.watchCancel = nil
	}
	a.watchCh = nil
	a.watchActive = false
	a.watchSession++
}

func (a *App) startWatch(rv string) tea.Cmd {
	a.stopWatch()
	if a.client == nil || a.screen != screenTable || a.res.Resource == "" {
		return nil
	}
	return startWatchCmd(a.client, a.watchSession, a.res, a.namespace, a.scopeSelector(), a.scopeLabelSelector(), rv)
}

func (a App) reload() (tea.Model, tea.Cmd) {
	a.loading = true
	a.loadSeq++
	return a, tea.Batch(loadResourceCmd(a.client, a.loadSeq, a.res, a.namespace, a.scopeSelector(), a.scopeLabelSelector()), a.spin.Tick)
}

func (a App) switchResource(ri k8s.ResourceInfo) (tea.Model, tea.Cmd) {
	a.pushNavHistory()
	a.useResource(ri)
	return a.reload()
}

func (a *App) pushNavHistory() {
	if a.screen != screenTable && a.screen != screenCockpit {
		return
	}
	var sel rowRef
	if a.screen == screenTable {
		if r, ok := a.table.selected(); ok {
			sel = rowRef{ns: r.Namespace, name: r.Name}
		}
	}
	snap := navSnapshot{
		screen:          a.screen,
		res:             a.res,
		namespace:       a.namespace,
		nodeScope:       a.nodeScope,
		labelScope:      a.labelScope,
		labelScopeOwner: a.labelScopeOwner,
		selected:        sel,
	}
	if len(a.navHistory) >= 32 {
		a.navHistory = append(a.navHistory[:0], a.navHistory[1:]...)
	}
	a.navHistory = append(a.navHistory, snap)
}

func (a App) popNavHistory() (tea.Model, tea.Cmd) {
	if len(a.navHistory) == 0 {
		a.setStatus("no previous view", false)
		return a, nil
	}
	snap := a.navHistory[len(a.navHistory)-1]
	a.navHistory = a.navHistory[:len(a.navHistory)-1]
	a.stopWatch()
	a.lookupSeq++
	if snap.screen == screenCockpit {
		a.screen = screenCockpit
		a.focus = focusMain
		a.sidebar.syncTo(overviewKey)
		return a.reloadCockpit()
	}
	a.useResource(snap.res)
	a.namespace = snap.namespace
	if snap.namespace != "" {
		a.lastNS = snap.namespace
	}
	a.nodeScope = snap.nodeScope
	a.labelScope = snap.labelScope
	a.labelScopeOwner = snap.labelScopeOwner
	a.pendingSelect = snap.selected
	return a.reload()
}

func (a *App) useResource(ri k8s.ResourceInfo) {
	a.stopWatch()
	a.lookupSeq++
	a.res = ri
	a.screen = screenTable
	a.focus = focusMain
	a.pendingSelect = rowRef{}
	a.nodeScope = ""
	a.labelScope = ""
	a.labelScopeOwner = ""
	a.sidebar.syncTo(ri.Key())
	a.table.stopFilter(true)
	a.table.clearMarks()
	a.table.resetSort()    // columns differ per resource
	a.table.resetHScroll() // restart horizontal scroll from the left
	a.table.setData(nil)
}

func (a App) switchToCockpit() (tea.Model, tea.Cmd) {
	a.pushNavHistory()
	a.stopWatch()
	a.lookupSeq++
	a.screen = screenCockpit
	a.focus = focusMain
	a.sidebar.syncTo(overviewKey)
	return a.reloadCockpit()
}

func (a App) reloadCockpit() (tea.Model, tea.Cmd) {
	a.loading = true
	a.cockpitAt = time.Now()
	a.loadSeq++
	return a, tea.Batch(loadCockpitCmd(a.client, a.loadSeq), a.spin.Tick)
}

func (a App) openNavEntry(e navEntry) (tea.Model, tea.Cmd) {
	switch {
	case e.overview:
		return a.switchToCockpit()
	case e.discover:
		return a.discoverCRDs()
	default:
		return a.switchResource(e.res)
	}
}

// discoverCRDs kicks off CRD discovery for the current cluster. The button
// shows progress while the list call runs; the result arrives as a
// crdsDiscoveredMsg.
func (a App) discoverCRDs() (tea.Model, tea.Cmd) {
	if a.dev {
		return a, nil // developer mode does not surface CRD discovery
	}
	if a.crdState == crdLoading {
		return a, nil // already in flight
	}
	a.crdState = crdLoading
	a.rebuildSidebar()
	a.setStatus("discovering CRDs…", false)
	return a, discoverCRDsCmd(a.client)
}

// rebuildSidebar rebuilds the left nav from current state, keeping the cursor on
// whatever entry was selected.
func (a *App) rebuildSidebar() {
	key := ""
	if e, ok := a.sidebar.current(); ok {
		key = e.key
	}
	a.sidebar = newSidebar(a.theme, a.client.Registry(), a.navCat, a.crds, a.crdState, a.dev)
	if key != "" {
		a.sidebar.syncTo(key)
	}
	a.relayout() // a fresh sidebar starts at size 0; re-apply pane sizes
}

func (a App) openDetail() (tea.Model, tea.Cmd) {
	row, ok := a.table.selected()
	if !ok {
		return a, nil
	}
	return a.openDetailTarget(target{res: a.res, ns: row.Namespace, name: row.Name})
}

func (a App) openDescribe() (tea.Model, tea.Cmd) {
	row, ok := a.table.selected()
	if !ok {
		return a, nil
	}
	return a.openDescribeTarget(target{res: a.res, ns: row.Namespace, name: row.Name})
}

func (a App) openDescribeTarget(t target) (tea.Model, tea.Cmd) {
	if t.name == "" {
		return a, nil
	}
	a.lookupSeq++
	a.detailTarget = t
	a.screen = screenDetail
	a.detail.describe = true
	a.detail.setMessage("describe "+t.name, "loading…")
	a.loading = false
	a.loadSeq++
	return a, loadDescribeCmd(a.client, a.loadSeq, t.res, t.ns, t.name)
}

func (a App) openDetailTarget(t target) (tea.Model, tea.Cmd) {
	if t.name == "" {
		return a, nil
	}
	a.lookupSeq++
	a.detailTarget = t
	a.screen = screenDetail
	a.detail.describe = false
	a.detail.setMessage(t.name, "loading…")
	// Bumping loadSeq abandons any in-flight table/cockpit refresh: its response
	// will now fail the seq guard and never clear a.loading. Clear it here so the
	// list auto-refresh isn't stranded off when we return to the table. The
	// detail load has its own stale guard and does not use this flag.
	a.loading = false
	a.loadSeq++
	return a, loadDetailCmd(a.client, a.loadSeq, t.res, t.ns, t.name)
}

func (a App) openConfig() (tea.Model, tea.Cmd) {
	row, ok := a.table.selected()
	if !ok {
		return a, nil
	}
	return a.openConfigTarget(target{res: a.res, ns: row.Namespace, name: row.Name})
}

func (a App) openConfigTarget(t target) (tea.Model, tea.Cmd) {
	if t.name == "" {
		return a, nil
	}
	a.lookupSeq++
	a.configTarget = t
	a.screen = screenConfig
	a.config.setMessage(t.name, "loading…")
	// See openDetailTarget: clear the in-flight list-load flag so navigating to a
	// config view mid-refresh doesn't strand a.loading true and freeze the table
	// auto-refresh once we go back.
	a.loading = false
	a.loadSeq++
	return a, loadConfigCmd(a.client, a.loadSeq, t.res, t.ns, t.name)
}

func (a App) openLogs() (tea.Model, tea.Cmd) {
	if !a.res.IsPod() {
		a.setStatus("logs: switch to pods first", true)
		return a, nil
	}
	row, ok := a.table.selected()
	if !ok {
		return a, nil
	}
	a.logTarget = target{ns: row.Namespace, name: row.Name}
	a.logPrevious = nil
	a.lookupSeq++
	return a, containersCmd(a.client, a.lookupSeq, a.screen, row.Namespace, row.Name, false)
}

// gotoPodNode jumps from a pod to the nodes view with the pod's node selected.
// Navigation only, so it needs no write access; it is off in developer mode,
// where nodes are out of scope.
func (a App) gotoPodNode() (tea.Model, tea.Cmd) {
	if !a.res.IsPod() {
		a.setStatus("node: switch to pods first", true)
		return a, nil
	}
	if a.dev {
		a.setStatus("node: disabled in developer mode", true)
		return a, nil
	}
	row, ok := a.table.selected()
	if !ok {
		return a, nil
	}
	node := a.table.rowCell(row, "Node")
	if node == "" || node == "<none>" {
		a.setStatus("node: pod "+row.Name+" is not scheduled yet", true)
		return a, nil
	}
	ri, ok := a.client.Registry().Resolve("nodes")
	if !ok {
		a.setStatus("node: nodes view unavailable", true)
		return a, nil
	}
	return a.jumpToRow(ri, "", node)
}

// jumpToRow switches to a resource and highlights one row once it loads.
func (a App) jumpToRow(ri k8s.ResourceInfo, ns, name string) (tea.Model, tea.Cmd) {
	a.pushNavHistory()
	a.useResource(ri)
	a.pendingSelect = rowRef{ns: ns, name: name} // after useResource, which clears it
	return a.reload()
}

// gotoNodePods jumps from a node, workload, Job, or Service to the pods view
// scoped to its pods. Navigation only, so it needs no write access.
func (a App) gotoNodePods() (tea.Model, tea.Cmd) {
	if !a.res.IsNodes() && !a.res.HasPodSelector() {
		a.setStatus("pods: switch to nodes, workloads, or services first", true)
		return a, nil
	}
	row, ok := a.table.selected()
	if !ok {
		return a, nil
	}
	ri, ok := a.client.Registry().Resolve("pods")
	if !ok {
		a.setStatus("pods: pods view unavailable", true)
		return a, nil
	}
	if a.res.IsNodes() {
		return a.scopeToNodePods(ri, row.Name)
	}
	ns := row.Namespace
	if ns == "" {
		ns = a.namespace
	}
	if ns == "" {
		a.setStatus("pods: namespace unavailable", true)
		return a, nil
	}
	a.lookupSeq++
	a.setStatus("loading pods for "+qualified(ns, row.Name), false)
	return a, podSelectorCmd(a.client, a.lookupSeq, a.res, ns, row.Name)
}

func (a App) handlePodSelector(m podSelectorMsg) (tea.Model, tea.Cmd) {
	if m.client != a.client || m.seq != a.lookupSeq || a.overlay != overlayNone {
		return a, nil
	}
	a.lookupSeq++
	if m.err != nil {
		a.setStatus("pods: "+trimErr(m.err), true)
		return a, nil
	}
	ri, ok := a.client.Registry().Resolve("pods")
	if !ok {
		a.setStatus("pods: pods view unavailable", true)
		return a, nil
	}
	return a.scopeToLabelPods(ri, m.owner, m.ns, m.selector)
}

// scopeToLabelPods switches to the pods view narrowed to a workload or service
// label selector in its namespace.
func (a App) scopeToLabelPods(ri k8s.ResourceInfo, owner, ns, selector string) (tea.Model, tea.Cmd) {
	a.pushNavHistory()
	a.useResource(ri)
	if ns != "" && a.namespace != ns {
		if a.namespace != "" {
			a.lastNS = a.namespace
		}
		a.namespace = ns
	}
	a.labelScope = selector
	a.labelScopeOwner = owner
	return a.reload()
}

// scopeToNodePods switches to the pods view narrowed to one node's pods.
func (a App) scopeToNodePods(ri k8s.ResourceInfo, node string) (tea.Model, tea.Cmd) {
	a.pushNavHistory()
	a.useResource(ri)
	// A node's pods span every namespace, so widen the list cluster-wide.
	// Not persisted: the change is a navigation side effect, not a namespace
	// choice like the all-namespaces toggle; `a` flips back.
	if a.namespace != "" {
		a.lastNS = a.namespace
		a.namespace = ""
	}
	a.nodeScope = node // after useResource, which clears it
	return a.reload()
}

// scopeSelector returns the server-side field selector for the current view
// scope: the selected node's pods while the node scope is active.
func (a App) scopeSelector() string {
	if a.nodeScope != "" && a.res.IsPod() {
		return k8s.PodsOnNodeSelector(a.nodeScope)
	}
	return ""
}

// scopeLabelSelector returns the server-side label selector when active. When
// labelScopeOwner is set (from P on a workload/Service), it applies only to
// pods; otherwise it is a user-entered -l filter for the current resource.
func (a App) scopeLabelSelector() string {
	if a.labelScope == "" {
		return ""
	}
	if a.labelScopeOwner != "" && !a.res.IsPod() {
		return ""
	}
	return a.labelScope
}

func (a App) openLabelFilter() (tea.Model, tea.Cmd) {
	items := []selItem{}
	if a.labelScope != "" && a.labelScopeOwner == "" {
		items = append(items, selItem{title: "Clear label selector", desc: a.labelScope, id: "__clear__"})
	}
	a.sel.open(selLabelFilter, "Label selector (-l)", "e.g. app=api,env=prod", items, true)
	a.overlay = overlaySelector
	return a, nil
}

func (a App) gotoOwner() (tea.Model, tea.Cmd) {
	row, ok := a.table.selected()
	if !ok {
		return a, nil
	}
	a.lookupSeq++
	a.setStatus("finding owner for "+row.Name+"…", false)
	return a, ownerTargetCmd(a.client, a.lookupSeq, a.res, row.Namespace, row.Name)
}

func (a App) handleOwnerTarget(m ownerTargetMsg) (tea.Model, tea.Cmd) {
	if m.client != a.client || m.seq != a.lookupSeq {
		return a, nil
	}
	if m.err != nil {
		a.setStatus(trimErr(m.err), true)
		return a, nil
	}
	ri, ok := a.client.Registry().Resolve(m.target.ResourceQuery)
	if !ok {
		a.setStatus("owner resource "+m.target.ResourceQuery+" not in catalog", true)
		return a, nil
	}
	a.pushNavHistory()
	a.useResource(ri)
	if ri.Namespaced && m.target.Namespace != "" {
		a.namespace = m.target.Namespace
		a.lastNS = m.target.Namespace
	}
	a.pendingSelect = rowRef{ns: m.target.Namespace, name: m.target.Name}
	a.setStatus("→ "+ri.Resource+"/"+m.target.Name, false)
	return a.reload()
}

func (a App) isPinnedNS(ns string) bool {
	for _, p := range a.pinnedNS {
		if p == ns {
			return true
		}
	}
	return false
}

func (a App) togglePinNamespace() (tea.Model, tea.Cmd) {
	if a.namespace == "" {
		a.setStatus("select a specific namespace first to pin it", true)
		return a, nil
	}
	for i, p := range a.pinnedNS {
		if p == a.namespace {
			a.pinnedNS = append(a.pinnedNS[:i], a.pinnedNS[i+1:]...)
			a.persist()
			a.setStatus("unpinned namespace "+a.namespace, false)
			return a, nil
		}
	}
	a.pinnedNS = append(a.pinnedNS, a.namespace)
	a.persist()
	a.setStatus("pinned namespace "+a.namespace, false)
	return a, nil
}

func (a App) handlePinnedNSKey(msg tea.KeyMsg) (bool, tea.Model, tea.Cmd) {
	s := msg.String()
	if len(s) != 1 || s[0] < '0' || s[0] > '9' {
		return false, a, nil
	}
	if s[0] == '0' {
		if a.namespace == "" {
			return true, a, nil
		}
		a.stopWatch()
		a.table.clearMarks()
		a.lastNS = a.namespace
		a.namespace = ""
		a.persist()
		a.setStatus("all namespaces", false)
		m, cmd := a.reload()
		return true, m, cmd
	}
	idx := int(s[0] - '1')
	if idx >= len(a.pinnedNS) {
		return false, a, nil
	}
	targetNS := a.pinnedNS[idx]
	a.stopWatch()
	a.table.clearMarks()
	a.namespace = targetNS
	a.lastNS = targetNS
	a.persist()
	a.setStatus("namespace "+targetNS, false)
	m, cmd := a.reload()
	return true, m, cmd
}

func (a App) openDeploymentLogs() (tea.Model, tea.Cmd) {
	row, ok := a.table.selected()
	if !ok {
		return a, nil
	}
	return a.openDeploymentLogsTarget(target{res: a.res, ns: row.Namespace, name: row.Name})
}

func (a App) openDeploymentLogsTarget(t target) (tea.Model, tea.Cmd) {
	if t.name == "" {
		return a, nil
	}
	if !t.res.SupportsWorkloadLogs() {
		a.setStatus("logs: switch to deployments, statefulsets, daemonsets, or jobs first", true)
		return a, nil
	}
	ns := t.ns
	if ns == "" {
		ns = a.namespace
	}
	if ns == "" {
		a.setStatus("logs: workload namespace unavailable", true)
		return a, nil
	}
	a.logTarget = target{res: t.res, ns: ns, name: t.name}
	a.setStatus("loading logs for "+qualified(ns, t.name), false)
	a.lookupSeq++
	return a, deploymentLogsCmd(a.client, a.lookupSeq, a.screen, t.res, ns, t.name)
}

func (a App) openShellOrScale() (tea.Model, tea.Cmd) {
	switch {
	case a.res.IsPod():
		return a.openShell()
	case a.res.IsNodes():
		return a.openNodeShell()
	case a.res.Scalable():
		return a.openScale()
	default:
		a.setStatus("s: shell needs a pod or node, scale needs a workload", true)
		return a, nil
	}
}

func (a App) openShell() (tea.Model, tea.Cmd) {
	if a.denyReadOnly("shell") {
		return a, nil
	}
	row, ok := a.table.selected()
	if !ok {
		return a, nil
	}
	a.execTarget = target{ns: row.Namespace, name: row.Name}
	a.lookupSeq++
	return a, containersCmd(a.client, a.lookupSeq, a.screen, row.Namespace, row.Name, true)
}

// openNodeShell starts a node shell by spawning a privileged debug pod on the
// node (the host filesystem is mounted at /host), then exec'ing into it.
func (a App) openNodeShell() (tea.Model, tea.Cmd) {
	if a.denyNodeOps("node shell") {
		return a, nil
	}
	row, ok := a.table.selected()
	if !ok {
		return a, nil
	}
	ns := a.namespace
	if ns == "" {
		ns = "default"
	}
	a.setStatus("starting node shell on "+row.Name+" (creating debug pod)…", false)
	return a, createNodeDebugCmd(a.client, ns, row.Name)
}

// startNodeExec opens the terminal in the node debug pod and deletes the pod
// when the session ends.
func (a App) startNodeExec(m nodeDebugReadyMsg) (tea.Model, tea.Cmd) {
	cleanup := deletePodCmd(m.client, m.ns, m.pod)
	return a.startExec(m.client, m.ns, m.pod, m.container, "node "+m.node, k8s.NodeShellCommand, cleanup)
}

func (a App) handleContainers(m containersMsg) (tea.Model, tea.Cmd) {
	if m.client != a.client || m.seq != a.lookupSeq || m.source != a.screen || a.overlay != overlayNone {
		return a, nil
	}
	wantNS, wantPod := a.logTarget.ns, a.logTarget.name
	if m.forExec {
		wantNS, wantPod = a.execTarget.ns, a.execTarget.name
	}
	if m.ns != wantNS || m.pod != wantPod {
		return a, nil
	}
	a.lookupSeq++
	if m.forExec && a.denyReadOnly("shell") {
		return a, nil
	}
	if m.err != nil {
		a.setStatus(trimErr(m.err), true)
		return a, nil
	}
	if len(m.containers) == 0 {
		a.setStatus("no containers found", true)
		return a, nil
	}
	if len(m.containers) == 1 {
		container := m.containers[0]
		if m.forExec {
			return a.startExec(a.client, m.ns, m.pod, container.Name, "", nil, nil)
		}
		return a.startLogs(m.ns, m.pod, container.Name, container.PreviousAvailable)
	}

	items := make([]selItem, len(m.containers))
	if !m.forExec {
		a.logPrevious = make(map[string]bool, len(m.containers))
	}
	for i, container := range m.containers {
		items[i] = selItem{title: container.Name, id: container.Name}
		if !m.forExec && container.PreviousAvailable {
			items[i].desc = "previous available"
			a.logPrevious[container.Name] = true
		}
	}
	kind := selContainer
	title := "Logs — " + m.pod
	if m.forExec {
		kind = selExecContainer
		title = "Shell — " + m.pod
	}
	a.sel.open(kind, title, "container", items, false)
	a.overlay = overlaySelector
	return a, nil
}

func (a App) handleServicePorts(m servicePortsMsg) (tea.Model, tea.Cmd) {
	t := a.portForwardTarget
	if m.client != a.client || m.ns != t.ns || m.name != t.name || (!t.res.IsService() && !t.res.IsPod()) {
		return a, nil
	}
	if m.err != nil {
		a.setStatus("port-forward: "+trimErr(m.err), true)
		return a, nil
	}
	if len(m.ports) == 0 && t.res.IsService() {
		a.setStatus("port-forward: service has no ports", true)
		return a, nil
	}
	items := make([]selItem, 0, len(m.ports))
	for _, p := range m.ports {
		desc := servicePortDesc(p)
		if t.res.IsPod() {
			desc = strings.TrimSpace(p.Protocol + " container " + p.TargetPort)
		}
		items = append(items, selItem{title: servicePortTitle(p), desc: desc, id: p.ID()})
	}
	placeholder := "local:service-port"
	if t.res.IsPod() {
		placeholder = "local:pod-port or port"
	}
	a.portForwardPorts = append([]k8s.ServicePort(nil), m.ports...)
	a.sel.open(selServicePort, "Port-forward "+qualified(m.ns, m.name), placeholder, items, true)
	a.overlay = overlaySelector
	return a, nil
}

func (a App) handleDeploymentLogs(m deploymentLogsMsg) (tea.Model, tea.Cmd) {
	if m.client != a.client || m.seq != a.lookupSeq || m.source != a.screen || a.overlay != overlayNone ||
		m.ns != a.logTarget.ns || m.name != a.logTarget.name || !a.logTarget.res.SupportsWorkloadLogs() {
		return a, nil
	}
	a.lookupSeq++
	if m.err != nil {
		a.setStatus("logs: "+trimErr(m.err), true)
		return a, nil
	}
	if len(m.targets) == 0 {
		a.setStatus("logs: no pods found for "+m.name, true)
		return a, nil
	}
	kind := workloadKindLabel(a.logTarget.res)
	return a.startDeploymentLogs(kind, m.ns, m.name, m.targets, false)
}

func workloadKindLabel(res k8s.ResourceInfo) string {
	if res.Singular != "" {
		return strings.ToLower(res.Singular)
	}
	if res.Kind != "" {
		return strings.ToLower(res.Kind)
	}
	return strings.TrimSuffix(res.Resource, "s")
}

// applyLogEvent folds one stream event into the log view without syncing the
// viewport, so a batch of events can sync once. A line is stored, a stream error
// is surfaced, and a done event retires one stream.
func (a *App) applyLogEvent(ev logEvent) {
	switch {
	case ev.err != nil:
		message := trimErr(ev.err)
		a.setStatus("logs: "+message, true)
		if a.logs.isPrevious() {
			a.logs.storeLine("Error: " + message)
		}
	case ev.done:
		a.logs.streams--
	default:
		a.logs.storeLogLine(ev.line)
	}
}

func (a App) startLogs(ns, pod, container string, previousAvailable bool) (tea.Model, tea.Cmd) {
	return a.startPodLogs(ns, pod, container, previousAvailable, k8s.LogCurrent, false)
}

func (a App) startPodLogs(ns, pod, container string, previousAvailable bool, mode k8s.LogMode, timestamps bool) (tea.Model, tea.Cmd) {
	return a.startPodLogsOpts(ns, pod, container, previousAvailable, k8s.LogOptions{
		TailLines:  logTailLines,
		Mode:       mode,
		Timestamps: timestamps,
	})
}

func (a App) startPodLogsOpts(ns, pod, container string, previousAvailable bool, opts k8s.LogOptions) (tea.Model, tea.Cmd) {
	a.logs.stop()
	a.clearStatus()
	a.logSession++
	sess := a.logSession
	jsonPretty := a.logs.jsonPretty

	a.logs = newLogView(a.theme)
	a.logs.session = sess
	a.logs.streams = 1
	a.logs.ns, a.logs.pod, a.logs.cont = ns, pod, container
	a.logs.previousAvailable = previousAvailable
	a.logs.mode = opts.Mode
	a.logs.timestamps = opts.Timestamps
	a.logs.tailLines = opts.TailLines
	a.logs.sinceSeconds = opts.SinceSeconds
	a.logs.jsonPretty = jsonPretty
	a.logs.title = pod + " › " + container
	if a.logs.isPrevious() {
		a.logs.title += " (previous)"
	}
	a.logs.setSize(paneContentWidth(a.width), paneContentHeight(a.bodyH()))

	ch := make(chan logEvent, 256)
	a.logs.ch = ch
	ctx, cancel := context.WithCancel(context.Background())
	a.logs.cancel = cancel
	a.logs.done = ctx.Done()

	a.screen = screenLogs
	go streamLogs(ctx, a.client, ns, pod, container, "", opts, sess, ch)
	return a, waitForLog(ch, a.logs.done, sess)
}

func (a App) startDeploymentLogs(kind, ns, deployment string, targets []k8s.LogTarget, timestamps bool) (tea.Model, tea.Cmd) {
	return a.startDeploymentLogsOpts(kind, ns, deployment, targets, k8s.LogOptions{
		TailLines:  logTailLines,
		Mode:       k8s.LogCurrent,
		Timestamps: timestamps,
	})
}

func (a App) startDeploymentLogsOpts(kind, ns, deployment string, targets []k8s.LogTarget, opts k8s.LogOptions) (tea.Model, tea.Cmd) {
	a.logs.stop()
	a.logSession++
	sess := a.logSession
	jsonPretty := a.logs.jsonPretty
	if kind == "" {
		kind = "deployment"
	}

	a.logs = newLogView(a.theme)
	a.logs.session = sess
	a.logs.streams = len(targets)
	a.logs.ns, a.logs.deploy = ns, deployment
	a.logs.workloadKind = kind
	a.logs.targets = append([]k8s.LogTarget(nil), targets...)
	a.logs.timestamps = opts.Timestamps
	a.logs.tailLines = opts.TailLines
	a.logs.sinceSeconds = opts.SinceSeconds
	a.logs.jsonPretty = jsonPretty
	a.logs.title = kind + "/" + deployment + " › all logs"
	a.logs.setSize(paneContentWidth(a.width), paneContentHeight(a.bodyH()))

	ch := make(chan logEvent, 256)
	a.logs.ch = ch
	ctx, cancel := context.WithCancel(context.Background())
	a.logs.cancel = cancel
	a.logs.done = ctx.Done()

	a.screen = screenLogs
	if !a.statusErr {
		a.status = ""
	}
	for _, t := range targets {
		prefix := t.Pod + "/" + t.Container
		go streamLogs(ctx, a.client, t.Namespace, t.Pod, t.Container, prefix, opts, sess, ch)
	}
	return a, waitForLog(ch, a.logs.done, sess)
}

func (a App) openLogWindowPicker() (tea.Model, tea.Cmd) {
	items := []selItem{
		{title: "Tail 200 lines", desc: "--tail 200", id: "tail:200"},
		{title: "Tail 1000 lines", desc: "default", id: "tail:1000"},
		{title: "Tail 5000 lines", desc: "--tail 5000", id: "tail:5000"},
		{title: "Since 5 minutes", desc: "--since 5m", id: "since:300"},
		{title: "Since 15 minutes", desc: "--since 15m", id: "since:900"},
		{title: "Since 1 hour", desc: "--since 1h", id: "since:3600"},
		{title: "Since 24 hours", desc: "--since 24h", id: "since:86400"},
	}
	a.sel.open(selLogWindow, "Log range", "tail lines or duration", items, false)
	a.overlay = overlaySelector
	return a, nil
}

// startExec opens the embedded-terminal overlay running command (nil = default
// shell) in a pod container. title labels the panel; onClose, if set, runs when
// the session ends (e.g. to delete a debug pod).
func (a App) startExec(cl *k8s.Client, ns, pod, container, title string, command []string, onClose tea.Cmd) (tea.Model, tea.Cmd) {
	if cl == nil {
		cl = a.client
	}
	a.term.stop()
	a.termSession++
	sess := a.termSession

	cols, rows := termDims(a.width, a.bodyH())
	em := vt.NewSafeEmulator(cols, rows)
	q := k8s.NewResizeQueue()
	q.Set(cols, rows)
	ctx, cancel := context.WithCancel(context.Background())
	result := &termResult{done: make(chan struct{})}
	input := make(chan termInput, 256)

	t := newTermView(a.theme)
	t.em = em
	t.cancel = cancel
	t.closeFn = q.Close
	t.resize = q.Set
	t.onClose = onClose
	t.result = result
	t.input = input
	t.session = sess
	t.cols, t.rows = cols, rows
	if title == "" {
		title = pod + " › " + container
	}
	t.title = title
	a.term = t
	a.overlay = overlayTerm

	go runTermInput(ctx, em, input)
	go func() {
		err := cl.ExecStream(ctx, ns, pod, container, command, em, em, q)
		em.Close() // unblock the stream's stdin reader and the input goroutine
		q.Close()
		result.err = err
		close(result.done)
	}()

	return a, tea.Batch(termTick(sess), waitTermDone(sess, result))
}

// editModeMsg flips the session between read-only and edit mode. Entering edit
// mode goes through a confirm first (see toggleEditMode); leaving it is the safe
// direction and is immediate.
type editModeMsg struct{ edit bool }

func enterEditMode() tea.Msg { return editModeMsg{edit: true} }
func leaveEditMode() tea.Msg { return editModeMsg{edit: false} }

// toggleEditMode switches between read-only and edit mode. Turning writes on asks
// for confirmation, since that is the action that can change the cluster; turning
// them back off is immediate.
func (a App) toggleEditMode() (tea.Model, tea.Cmd) {
	if a.readOnly {
		return a.confirmAction("Enter edit mode",
			"Enable edit mode? This turns on edit, delete, restart, scale, and the other mutating actions.",
			true, enterEditMode)
	}
	return a, leaveEditMode
}

// denyReadOnly reports whether a mutating action is blocked by read-only mode,
// emitting a status message when it is. verb is the action name shown.
func (a *App) denyReadOnly(verb string) bool {
	if a.readOnly {
		a.setStatus(verb+": disabled in read-only mode", true)
		return true
	}
	return false
}

// denyNodeOps reports whether a node operation is blocked. Node ops need write
// access and are also off in developer mode, where nodes are out of scope.
func (a *App) denyNodeOps(verb string) bool {
	if a.denyReadOnly(verb) {
		return true
	}
	if a.dev {
		a.setStatus(verb+": disabled in developer mode", true)
		return true
	}
	return false
}

func (a App) openEdit() (tea.Model, tea.Cmd) {
	row, ok := a.table.selected()
	if !ok {
		return a, nil
	}
	return a.editTarget(target{res: a.res, ns: row.Namespace, name: row.Name})
}

func (a App) editTarget(t target) (tea.Model, tea.Cmd) {
	if t.name == "" {
		return a, nil
	}
	if a.denyReadOnly("edit") {
		return a, nil
	}
	a.setStatus("opening editor…", false)
	return a, prepareEditCmd(a.client, t.res, t.ns, t.name)
}

// startEdit opens the object's YAML in $EDITOR (nvim) inside an embedded
// terminal overlay. When the editor exits, the file is applied automatically.
func (a App) startEdit(m editReadyMsg) (tea.Model, tea.Cmd) {
	bin, args := editorCommand(m.path)
	batch, err := a.startPTY("edit "+m.name, bin, args, append(os.Environ(), "TERM=xterm-256color"))
	if err != nil {
		os.Remove(m.path)
		a.setStatus("edit: "+trimErr(err), true)
		return a, nil
	}
	a.term.isEdit = true
	a.term.editPath, a.term.editOriginal = m.path, m.original
	a.term.editRes, a.term.editNs, a.term.editName = m.res, m.ns, m.name
	a.term.editCl = m.client // capture: applying targets the cluster we read from
	return a, batch
}

// startPTY runs a local program in a pseudo-terminal rendered by the terminal
// overlay. It owns the emulator, the pty and the streaming goroutines shared by
// the editor and plugin sessions; callers set any session-specific fields on
// a.term afterwards. On error the previous session is already stopped and the
// overlay is untouched.
func (a *App) startPTY(title, bin string, args, env []string) (tea.Cmd, error) {
	a.term.stop()
	a.termSession++
	sess := a.termSession

	cols, rows := termDims(a.width, a.bodyH())
	em := vt.NewSafeEmulator(cols, rows)
	result := &termResult{done: make(chan struct{})}
	input := make(chan termInput, 256)

	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = env
	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: uint16(rows), Cols: uint16(cols)})
	if err != nil {
		cancel()
		return nil, err
	}

	t := newTermView(a.theme)
	t.em = em
	t.cancel = cancel
	t.closeFn = func() { _ = ptmx.Close() }
	t.resize = func(c, r int) { _ = pty.Setsize(ptmx, &pty.Winsize{Rows: uint16(r), Cols: uint16(c)}) }
	t.result = result
	t.input = input
	t.session = sess
	t.cols, t.rows = cols, rows
	t.title = title
	a.term = t
	a.overlay = overlayTerm

	go runTermInput(ctx, em, input)
	go func() { _, _ = io.Copy(ptmx, em) }() // keystrokes -> program stdin
	go func() { _, _ = io.Copy(em, ptmx) }() // program output -> screen
	go func() {
		err := cmd.Wait()
		em.Close()
		_ = ptmx.Close()
		result.err = err
		close(result.done)
	}()

	return tea.Batch(termTick(sess), waitTermDone(sess, result)), nil
}

// handleTermDone processes the end of an embedded session. Exec sessions show a
// "press any key" state; edit sessions tear down and apply the file.
func (a App) handleTermDone(m termDoneMsg) (tea.Model, tea.Cmd) {
	if m.session != a.termSession {
		return a, nil
	}
	if a.term.isEdit {
		path, orig := a.term.editPath, a.term.editOriginal
		res, ns, name, cl := a.term.editRes, a.term.editNs, a.term.editName, a.term.editCl
		a.term.stop()
		a.overlay = overlayNone
		a.screen = screenTable
		return a.applyEditedFile(cl, res, ns, name, path, orig)
	}
	a.term.finished = true
	a.term.status = "session ended — press any key"
	if m.err != nil {
		a.term.status = "ended: " + trimErr(m.err)
	}
	// Run any cleanup (e.g. delete the node debug pod) now that the shell exited.
	cleanup := a.term.onClose
	a.term.onClose = nil
	return a, cleanup
}

// applyEditedFile reads the edited temp file and prompts before applying it.
func (a App) applyEditedFile(cl *k8s.Client, res k8s.ResourceInfo, ns, name, path, original string) (tea.Model, tea.Cmd) {
	data, err := os.ReadFile(path)
	if err != nil {
		os.Remove(path)
		a.setStatus(trimErr(err), true)
		return a, nil
	}
	if string(data) == original {
		os.Remove(path)
		a.setStatus("edit cancelled: no changes", false)
		return a, nil
	}
	if cl == nil {
		cl = a.client
	}
	loc := qualified(ns, name)
	a.confirm = confirmView{
		th:      a.theme,
		title:   "Apply edit",
		message: "Apply changes to " + loc + " ?",
		action:  applyEditCmd(cl, res, ns, name, path),
		cancel:  cancelEditCmd(path),
	}
	a.overlay = overlayConfirm
	a.setStatus("review edit confirmation", false)
	return a, nil
}

func (a App) openSort() (tea.Model, tea.Cmd) {
	vis := a.table.visibleCols()
	if len(vis) == 0 {
		a.setStatus("nothing to sort yet", true)
		return a, nil
	}
	items := make([]selItem, 0, len(vis)+1)
	for _, ci := range vis {
		desc := ""
		if ci == a.table.sortCol {
			desc = "active ▲"
			if a.table.sortDesc {
				desc = "active ▼"
			}
		}
		items = append(items, selItem{title: a.table.cols[ci].Name, desc: desc, id: itoa(ci)})
	}
	items = append(items, selItem{title: "Default order", id: "-1"})
	a.sel.open(selSort, "Sort by column", "column (re-pick to flip direction)", items, false)
	a.overlay = overlaySelector
	return a, nil
}

func (a App) openScale() (tea.Model, tea.Cmd) {
	if a.denyReadOnly("scale") {
		return a, nil
	}
	row, ok := a.table.selected()
	if !ok {
		return a, nil
	}
	a.scaleTarget = target{res: a.res, ns: row.Namespace, name: row.Name}
	a.sel.open(selScale, "Scale "+row.Name, "replicas (number)", nil, true)
	a.overlay = overlaySelector
	return a, nil
}

func (a App) openDelete() (tea.Model, tea.Cmd) {
	if a.denyReadOnly("delete") {
		return a, nil
	}
	if marked := a.table.markedRows(); len(marked) > 0 {
		rows := append([]k8s.Row(nil), marked...)
		a.table.clearMarks()
		return a.confirmAction("Delete "+a.res.Resource,
			fmt.Sprintf("Delete %d selected %s?", len(rows), a.res.Resource), true,
			bulkDeleteCmd(a.client, a.res, rows))
	}
	row, ok := a.table.selected()
	if !ok {
		return a, nil
	}
	loc := qualified(row.Namespace, row.Name)
	return a.confirmAction("Delete "+a.res.Kind, "Delete "+loc+" ?", true,
		deleteCmd(a.client, a.res, row.Namespace, row.Name))
}

// openDeleteAll deletes every row currently displayed (respecting any active
// filter or scope) after one danger confirmation.
func (a App) openDeleteAll() (tea.Model, tea.Cmd) {
	if a.denyReadOnly("delete") {
		return a, nil
	}
	if a.screen != screenTable {
		return a, nil
	}
	rows := append([]k8s.Row(nil), a.table.rows...)
	if len(rows) == 0 {
		return a, nil
	}
	scope := ""
	if a.res.Namespaced {
		if a.namespace == "" {
			scope = " across all namespaces"
		} else {
			scope = " in " + a.namespace
		}
	}
	msg := fmt.Sprintf("Delete all %d %s%s?", len(rows), a.res.Resource, scope)
	if a.table.filterActive() {
		msg = fmt.Sprintf("Delete %d filtered %s%s?", len(rows), a.res.Resource, scope)
	}
	return a.confirmAction("Delete "+a.res.Resource, msg, true,
		bulkDeleteCmd(a.client, a.res, rows))
}

func (a App) openRestart() (tea.Model, tea.Cmd) {
	if a.denyReadOnly("restart") {
		return a, nil
	}
	if !a.res.Restartable() {
		a.setStatus("restart: deployments, statefulsets, daemonsets only", true)
		return a, nil
	}
	row, ok := a.table.selected()
	if !ok {
		return a, nil
	}
	loc := qualified(row.Namespace, row.Name)
	return a.confirmAction("Restart "+a.res.Kind, "Rollout restart "+loc+" ?", false,
		restartCmd(a.client, a.res, row.Namespace, row.Name))
}

func (a App) openTriggerJob() (tea.Model, tea.Cmd) {
	row, ok := a.table.selected()
	if !ok {
		return a, nil
	}
	return a.openTriggerJobTarget(target{res: a.res, ns: row.Namespace, name: row.Name})
}

func (a App) openForceDelete() (tea.Model, tea.Cmd) {
	if a.denyReadOnly("force delete") {
		return a, nil
	}
	row, ok := a.table.selected()
	if !ok {
		return a, nil
	}
	loc := qualified(row.Namespace, row.Name)
	return a.confirmAction("Force delete "+a.res.Kind, "Force delete "+loc+" (grace=0)?", true,
		forceDeleteCmd(a.client, a.res, row.Namespace, row.Name))
}

func (a App) openEvictPod() (tea.Model, tea.Cmd) {
	if a.denyReadOnly("evict") {
		return a, nil
	}
	if !a.res.IsPod() {
		a.setStatus("evict: pods only", true)
		return a, nil
	}
	row, ok := a.table.selected()
	if !ok {
		return a, nil
	}
	loc := qualified(row.Namespace, row.Name)
	return a.confirmAction("Evict Pod", "Evict "+loc+" (honors PDBs)?", false,
		evictPodCmd(a.client, row.Namespace, row.Name))
}

func (a App) openDebugPod() (tea.Model, tea.Cmd) {
	if a.denyReadOnly("debug") {
		return a, nil
	}
	if !a.res.IsPod() {
		a.setStatus("debug: pods only", true)
		return a, nil
	}
	row, ok := a.table.selected()
	if !ok {
		return a, nil
	}
	a.execTarget = target{res: a.res, ns: row.Namespace, name: row.Name}
	items := []selItem{
		{title: "busybox", desc: "minimal shell", id: "busybox"},
		{title: "nicolaka/netshoot", desc: "network tools", id: "nicolaka/netshoot"},
		{title: "alpine", desc: "apk + sh", id: "alpine"},
		{title: "ubuntu", desc: "full userland", id: "ubuntu"},
	}
	a.sel.open(selDebugImage, "Debug "+row.Name, "pick or type container image", items, true)
	a.overlay = overlaySelector
	return a, nil
}

func (a App) openCopyFromPod() (tea.Model, tea.Cmd) {
	if a.denyReadOnly("copy") {
		return a, nil
	}
	if !a.res.IsPod() {
		a.setStatus("copy: pods only", true)
		return a, nil
	}
	row, ok := a.table.selected()
	if !ok {
		return a, nil
	}
	a.execTarget = target{res: a.res, ns: row.Namespace, name: row.Name}
	a.sel.open(selCopyFrom, "Copy from "+row.Name, "<remote-path> [local-path]", nil, true)
	a.overlay = overlaySelector
	return a, nil
}

func (a App) openCopyToPod() (tea.Model, tea.Cmd) {
	if a.denyReadOnly("copy") {
		return a, nil
	}
	if !a.res.IsPod() {
		a.setStatus("copy: pods only", true)
		return a, nil
	}
	row, ok := a.table.selected()
	if !ok {
		return a, nil
	}
	a.execTarget = target{res: a.res, ns: row.Namespace, name: row.Name}
	a.sel.open(selCopyTo, "Copy to "+row.Name, "<local-path> <remote-dir>", nil, true)
	a.overlay = overlaySelector
	return a, nil
}

func (a App) openHelmReleases() (tea.Model, tea.Cmd) {
	a.lookupSeq++
	a.sel.openLoading(selHelm, "Helm releases", "release or chart")
	a.overlay = overlaySelector
	return a, helmReleasesCmd(a.client, a.lookupSeq, a.namespace)
}

func (a App) handleHelmReleases(m helmReleasesMsg) (tea.Model, tea.Cmd) {
	if m.client != a.client || m.seq != a.lookupSeq {
		return a, nil
	}
	if a.overlay != overlaySelector || a.sel.kind != selHelm {
		return a, nil
	}
	if m.err != nil {
		a.overlay = overlayNone
		a.setStatus("helm: "+trimErr(m.err), true)
		return a, nil
	}
	a.helmReleases = m.releases
	items := make([]selItem, 0, len(m.releases))
	for i, r := range m.releases {
		title := qualified(r.Namespace, r.Name)
		desc := fmt.Sprintf("%s-%s · rev %d · %s", r.Chart, r.ChartVersion, r.Revision, r.Status)
		items = append(items, selItem{title: title, desc: desc, id: itoa(i)})
	}
	a.sel.setItems(items)
	return a, nil
}

func (a App) openAccessCheck() (tea.Model, tea.Cmd) {
	ns := a.namespace
	name := ""
	if a.screen == screenTable {
		if row, ok := a.table.selected(); ok {
			if row.Namespace != "" {
				ns = row.Namespace
			}
			name = row.Name
		}
	}
	identity := "current kubeconfig user"
	if a.impersonate.Active() {
		identity = impersonationLabel(a.impersonate)
	}
	a.lookupSeq++
	a.setStatus("checking RBAC permissions…", false)
	return a, checkAccessCmd(a.client, a.lookupSeq, a.res, ns, name, identity)
}

func (a App) handleAccessCheck(m accessCheckMsg) (tea.Model, tea.Cmd) {
	if m.client != a.client || m.seq != a.lookupSeq {
		return a, nil
	}
	if m.err != nil {
		a.setStatus("rbac: "+trimErr(m.err), true)
		return a, nil
	}
	a.clearStatus()
	a.screen = screenDetail
	a.detailTarget = target{}
	a.detail.setDescribe(m.title, m.body)
	return a, nil
}

func (a App) openApplyFile() (tea.Model, tea.Cmd) {
	if a.denyReadOnly("apply") {
		return a, nil
	}
	a.sel.open(selApplyFile, "Apply YAML manifest", "path to .yaml file", nil, true)
	a.overlay = overlaySelector
	return a, nil
}

func (a App) confirmApplyFile(rawPath string) (tea.Model, tea.Cmd) {
	if a.denyReadOnly("apply") {
		return a, nil
	}
	p := strings.TrimSpace(rawPath)
	if p == "" {
		a.setStatus("apply: enter a file path", true)
		return a, nil
	}
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			p = home + strings.TrimPrefix(p, "~")
		}
	}
	data, err := os.ReadFile(p)
	if err != nil {
		a.setStatus("apply: "+trimErr(err), true)
		return a, nil
	}
	docs, err := k8s.ParseManifestDocs(data)
	if err != nil {
		a.setStatus("apply: "+trimErr(err), true)
		return a, nil
	}
	msg := fmt.Sprintf("Apply %d object(s) from %s?", len(docs), p)
	return a.confirmAction("Apply manifest", msg, false,
		applyManifestCmd(a.client, a.namespace, data))
}

func (a App) openToggleSuspend() (tea.Model, tea.Cmd) {
	if a.denyReadOnly("suspend") {
		return a, nil
	}
	if !a.res.IsCronJob() {
		a.setStatus("suspend: cronjobs only", true)
		return a, nil
	}
	row, ok := a.table.selected()
	if !ok {
		return a, nil
	}
	loc := qualified(row.Namespace, row.Name)
	return a.confirmAction("Toggle CronJob suspend", "Toggle suspend on "+loc+"?", false,
		toggleCronJobSuspendCmd(a.client, row.Namespace, row.Name))
}

func (a App) openTogglePause() (tea.Model, tea.Cmd) {
	if a.denyReadOnly("pause rollout") {
		return a, nil
	}
	if !a.res.IsDeployment() {
		a.setStatus("pause rollout: deployments only", true)
		return a, nil
	}
	row, ok := a.table.selected()
	if !ok {
		return a, nil
	}
	loc := qualified(row.Namespace, row.Name)
	return a.confirmAction("Toggle rollout pause", "Toggle rollout pause on "+loc+"?", false,
		toggleDeploymentPauseCmd(a.client, row.Namespace, row.Name))
}

func (a App) openRolloutHistory() (tea.Model, tea.Cmd) {
	if a.denyReadOnly("rollback") {
		return a, nil
	}
	if !a.res.IsDeployment() {
		a.setStatus("rollback: deployments only", true)
		return a, nil
	}
	row, ok := a.table.selected()
	if !ok {
		return a, nil
	}
	a.lookupSeq++
	a.rollbackTarget = target{res: a.res, ns: row.Namespace, name: row.Name}
	a.setStatus("loading revisions for "+row.Name+"…", false)
	return a, revisionsCmd(a.client, a.lookupSeq, row.Namespace, row.Name)
}

func (a App) handleRevisions(m revisionsMsg) (tea.Model, tea.Cmd) {
	if m.client != a.client || m.seq != a.lookupSeq {
		return a, nil
	}
	if m.err != nil {
		a.setStatus("rollback: "+trimErr(m.err), true)
		return a, nil
	}
	if len(m.revisions) == 0 {
		a.setStatus("rollback: no revisions found", true)
		return a, nil
	}
	items := make([]selItem, 0, len(m.revisions))
	for _, r := range m.revisions {
		title := fmt.Sprintf("rev %d  %s", r.Revision, r.Images)
		desc := r.Age
		if r.ChangeCause != "" {
			desc = r.ChangeCause + " · " + desc
		}
		if r.Current {
			desc = "current · " + desc
		}
		items = append(items, selItem{title: title, desc: desc, id: strconv.FormatInt(r.Revision, 10)})
	}
	a.clearStatus()
	a.sel.open(selRevision, "Rollback "+m.name, "pick revision to restore", items, false)
	a.overlay = overlaySelector
	return a, nil
}

func (a App) openServicePortForward() (tea.Model, tea.Cmd) {
	row, ok := a.table.selected()
	if !ok {
		return a, nil
	}
	return a.openServicePortForwardTarget(target{res: a.res, ns: row.Namespace, name: row.Name})
}

func (a App) openServicePortForwardTarget(t target) (tea.Model, tea.Cmd) {
	if a.denyReadOnly("port-forward") {
		return a, nil
	}
	if t.name == "" {
		return a, nil
	}
	if !t.res.IsService() && !t.res.IsPod() {
		a.setStatus("port-forward: switch to pods or services first", true)
		return a, nil
	}
	ns := t.ns
	if ns == "" {
		ns = a.namespace
	}
	if ns == "" {
		a.setStatus("port-forward: namespace unavailable", true)
		return a, nil
	}
	a.portForwardTarget = target{res: t.res, ns: ns, name: t.name}
	if t.res.IsPod() {
		a.setStatus("loading pod ports for "+qualified(ns, t.name), false)
		return a, podPortsCmd(a.client, ns, t.name)
	}
	a.setStatus("loading service ports for "+qualified(ns, t.name), false)
	return a, servicePortsCmd(a.client, ns, t.name)
}

// openCordon toggles a node between schedulable and cordoned. It first reads the
// current state so the confirm names the right direction.
func (a App) openCordon() (tea.Model, tea.Cmd) {
	if !a.res.IsNodes() {
		a.setStatus("cordon: switch to nodes first", true)
		return a, nil
	}
	if a.denyNodeOps("cordon") {
		return a, nil
	}
	row, ok := a.table.selected()
	if !ok {
		return a, nil
	}
	a.setStatus("checking "+row.Name+"…", false)
	return a, nodeCordonStateCmd(a.client, row.Name)
}

// openDrain cordons a node and evicts its pods after a danger confirm.
func (a App) openDrain() (tea.Model, tea.Cmd) {
	if !a.res.IsNodes() {
		a.setStatus("drain: switch to nodes first", true)
		return a, nil
	}
	if a.denyNodeOps("drain") {
		return a, nil
	}
	row, ok := a.table.selected()
	if !ok {
		return a, nil
	}
	return a.confirmAction("Drain node", "Drain "+row.Name+"? Cordons it and evicts all pods.", true,
		drainCmd(a.client, row.Name))
}

func (a App) openTriggerJobTarget(t target) (tea.Model, tea.Cmd) {
	if a.denyReadOnly("trigger") {
		return a, nil
	}
	if !t.res.IsCronJob() {
		a.setStatus("trigger: switch to cronjobs first", true)
		return a, nil
	}
	ns := t.ns
	if ns == "" {
		ns = a.namespace
	}
	if ns == "" {
		a.setStatus("trigger: cronjob namespace unavailable", true)
		return a, nil
	}
	loc := qualified(ns, t.name)
	return a.confirmAction("Trigger Job", "Create one-off Job from "+loc+" ?", false,
		triggerJobCmd(a.client, ns, t.name))
}

func parseServicePortForwardSpec(id, value string) (k8s.PortForwardSpec, error) {
	if id != "" {
		return k8s.PortForwardSpec{ServicePort: id}, nil
	}
	value = strings.TrimSpace(value)
	if value == "" {
		return k8s.PortForwardSpec{}, fmt.Errorf("enter a service port or local:service-port")
	}
	parts := strings.Split(value, ":")
	if len(parts) > 2 {
		return k8s.PortForwardSpec{}, fmt.Errorf("use local:service-port")
	}
	if len(parts) == 1 {
		return k8s.PortForwardSpec{ServicePort: strings.TrimSpace(parts[0])}, nil
	}
	local, err := parseTCPPort(parts[0])
	if err != nil {
		return k8s.PortForwardSpec{}, err
	}
	servicePort := strings.TrimSpace(parts[1])
	if servicePort == "" {
		return k8s.PortForwardSpec{}, fmt.Errorf("service port required")
	}
	return k8s.PortForwardSpec{LocalPort: local, ServicePort: servicePort}, nil
}

func parseTCPPort(s string) (int32, error) {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || n < 1 || n > 65535 {
		return 0, fmt.Errorf("local port must be 1-65535")
	}
	return int32(n), nil
}

func servicePortTitle(p k8s.ServicePort) string {
	if p.Name != "" {
		return p.Name + " (" + itoa(int(p.Port)) + ")"
	}
	return itoa(int(p.Port))
}

func servicePortDesc(p k8s.ServicePort) string {
	return strings.TrimSpace(p.Protocol + " target " + p.TargetPort)
}

// confirmAction opens the confirm overlay for a command to run on yes.
func (a App) confirmAction(title, message string, danger bool, action tea.Cmd) (tea.Model, tea.Cmd) {
	a.confirm = confirmView{th: a.theme, title: title, message: message, danger: danger, action: action}
	a.overlay = overlayConfirm
	return a, nil
}

func (a App) openCommand() (tea.Model, tea.Cmd) {
	a.command.setCommand(a.kubectlCommand())
	a.overlay = overlayCommand
	return a, nil
}

func (a App) toggleAllNS() (tea.Model, tea.Cmd) {
	a.stopWatch()
	a.table.clearMarks()
	a.lookupSeq++
	if a.namespace == "" {
		a.namespace = a.lastNS
	} else {
		a.lastNS = a.namespace
		a.namespace = ""
	}
	a.persist()
	return a.reload()
}

func (a App) adoptClient(cl *k8s.Client) (tea.Model, tea.Cmd) {
	a.stopWatch()
	a.logs.stop()
	a.stopPortForwards()
	a.logSession++
	a.client = cl
	// Rebuild the left nav from the new cluster's catalog: available resource
	// kinds differ between clusters, so the previous sidebar (and any CRDs
	// discovered on the old cluster) may be stale.
	a.crds = nil
	a.crdState = crdNone
	a.sidebar = newSidebar(a.theme, cl.Registry(), a.navCat, a.crds, a.crdState, a.dev)
	a.namespace = cl.Namespace
	a.lastNS = cl.Namespace
	if a.lastNS == "" {
		a.lastNS = "default"
	}
	a.nodeScope = "" // node names and selectors are cluster-specific
	a.labelScope = ""
	a.labelScopeOwner = ""
	a.navHistory = nil
	// Land on the cluster overview after a switch, the same fresh start as a cold
	// launch, rather than carrying the old screen into a different cluster.
	a.screen = screenCockpit
	a.focus = focusMain
	a.overlay = overlayNone
	a.table.stopFilter(true)
	a.table.setData(nil)
	if ri, ok := cl.Registry().Resolve(a.res.Resource); ok {
		a.res = ri
	} else if ri, ok := cl.Registry().Resolve("pods"); ok {
		a.res = ri
	}
	a.sidebar.syncTo(overviewKey)
	// Size the freshly built sidebar/table now; otherwise it stays 0-sized and
	// renders blank until the next window resize.
	a.relayout()
	a.persist()
	a.setStatus("switched to "+shortContext(cl.ContextName), false)
	return a.reloadCockpit()
}

// --- selector openers -------------------------------------------------------

func (a App) openPalette() (tea.Model, tea.Cmd) {
	var items []selItem

	// Actions on the selected row come first, so the palette is a real
	// discovery surface for what you can do right now.
	if row, ok := a.table.selected(); ok {
		// Mirror the footer hints: the palette only offers actions the current
		// mode permits, so it never lists a command that fires a "disabled" toast.
		writes := !a.readOnly
		nodeOps := !a.readOnly && !a.dev
		items = append(items,
			selItem{title: "Open config for " + row.Name, desc: "enter", id: "act:config"},
			selItem{title: "Describe " + row.Name, desc: "d", id: "act:describe"},
			selItem{title: "View YAML", desc: "y", id: "act:yaml"},
			selItem{title: "Go to owner", desc: "u", id: "act:owner"},
		)
		if writes {
			delTitle := "Delete " + row.Name
			if n := len(a.table.markedRows()); n > 0 {
				delTitle = fmt.Sprintf("Delete %d selected %s", n, a.res.Resource)
			}
			items = append(items,
				selItem{title: "Edit in editor", desc: "e", id: "act:edit"},
				selItem{title: delTitle, desc: "x", id: "act:delete"},
				selItem{title: "Force delete " + row.Name + " (grace=0)", desc: "", id: "act:forcedelete"},
			)
			if a.screen == screenTable && len(a.table.rows) > 0 {
				items = append(items, selItem{
					title: fmt.Sprintf("Delete all %d %s", len(a.table.rows), a.res.Resource),
					desc:  "X",
					id:    "act:deleteall",
				})
			}
		}
		if a.table.markedCount() > 0 {
			items = append(items, selItem{title: "Clear row selection", desc: "esc", id: "act:clearmarks"})
		}
		if a.res.IsPod() {
			items = append(items, selItem{title: "Logs", desc: "l", id: "act:logs"})
			if !a.dev {
				items = append(items, selItem{title: "Go to pod's node", desc: "N", id: "act:node"})
			}
			if writes {
				items = append(items,
					selItem{title: "Shell into pod", desc: "s", id: "act:shell"},
					selItem{title: "Debug pod (ephemeral container)", desc: "", id: "act:debug"},
					selItem{title: "Port-forward pod", desc: "p", id: "act:portforward"},
					selItem{title: "Copy file from pod", desc: "", id: "act:copyfrom"},
					selItem{title: "Copy file to pod", desc: "", id: "act:copyto"},
					selItem{title: "Evict pod (honors PDB)", desc: "", id: "act:evict"},
				)
			}
		}
		if writes && a.res.IsService() {
			items = append(items, selItem{title: "Port-forward service", desc: "p", id: "act:portforward"})
		}
		if a.res.SupportsWorkloadLogs() {
			items = append(items, selItem{title: "Follow " + workloadKindLabel(a.res) + " logs", desc: "L", id: "act:deploylogs"})
		}
		if a.res.IsNodes() {
			items = append(items, selItem{title: "Pods on node", desc: "P", id: "act:nodepods"})
		} else if a.res.HasPodSelector() {
			items = append(items, selItem{title: "Pods for " + strings.ToLower(a.res.Kind), desc: "P", id: "act:nodepods"})
		}
		if nodeOps && a.res.IsNodes() {
			items = append(items,
				selItem{title: "Cordon / uncordon node", desc: "K", id: "act:cordon"},
				selItem{title: "Drain node", desc: "D", id: "act:drain"},
				selItem{title: "Node shell (debug pod)", desc: "s", id: "act:nodeshell"})
		}
		if writes && a.res.Scalable() {
			items = append(items, selItem{title: "Scale", desc: "s", id: "act:scale"})
		}
		if writes && a.res.Restartable() {
			items = append(items, selItem{title: "Rollout restart", desc: "R", id: "act:restart"})
		}
		if writes && a.res.IsDeployment() {
			items = append(items,
				selItem{title: "Pause / resume rollout", desc: "", id: "act:pause"},
				selItem{title: "Rollout history / rollback", desc: "", id: "act:rollback"},
			)
		}
		if writes && a.res.IsCronJob() {
			items = append(items,
				selItem{title: "Trigger job now", desc: "t", id: "act:trigger"},
				selItem{title: "Suspend / resume CronJob", desc: "", id: "act:suspend"},
			)
		}
		reg := a.pluginRegistry()
		for i, p := range a.plugins {
			if p.matches(a.res, reg) {
				items = append(items, selItem{title: p.desc, desc: p.key, id: "plugin:" + itoa(i)})
			}
		}
	}

	editModeItem := selItem{title: "Enter edit mode", desc: "read-only", id: "cmd:editmode"}
	if !a.readOnly {
		editModeItem = selItem{title: "Return to read-only", desc: "edit mode", id: "cmd:editmode"}
	}
	portForwardDesc := "none"
	if n := len(a.portForwards); n > 0 {
		portForwardDesc = itoa(n) + " active"
	}
	pinNSItem := selItem{title: "Pin current namespace", desc: a.namespace, id: "cmd:pinns"}
	if a.namespace != "" && a.isPinnedNS(a.namespace) {
		pinNSItem = selItem{title: "Unpin current namespace", desc: a.namespace, id: "cmd:pinns"}
	}
	items = append(items,
		editModeItem,
		selItem{title: "Port-forwards", desc: portForwardDesc, id: "cmd:portforwards"},
		selItem{title: "Helm releases", desc: "v3 secrets", id: "cmd:helm"},
		selItem{title: "Check RBAC permissions", desc: "who can", id: "cmd:rbac"},
		selItem{title: "Open Kubernetes docs", desc: "O", id: "cmd:docs"},
		selItem{title: "Jump to resource", desc: ":", id: "cmd:jump"},
		selItem{title: "Filter list", desc: "/", id: "cmd:filter"},
		selItem{title: "Filter by label selector", desc: "F", id: "cmd:labelfilter"},
		selItem{title: "Previous view", desc: "bksp", id: "cmd:navback"},
		selItem{title: "Show kubectl command", desc: "C", id: "cmd:kubectl"},
		selItem{title: "Refresh", desc: "r", id: "cmd:refresh"},
		selItem{title: "Switch namespace", desc: "n", id: "cmd:namespace"},
		pinNSItem,
		selItem{title: "All namespaces", desc: "a", id: "cmd:allns"},
		selItem{title: "Switch context", desc: "c", id: "cmd:context"},
		selItem{title: "Toggle wide columns", desc: "w", id: "cmd:wide"},
		selItem{title: "Switch theme", desc: "", id: "cmd:theme"},
		selItem{title: "Help", desc: "?", id: "cmd:help"},
		selItem{title: "Quit", desc: "q", id: "cmd:quit"},
	)
	if !a.readOnly {
		items = append(items, selItem{title: "Apply YAML file", desc: "edit mode", id: "cmd:apply"})
	}
	for _, ri := range a.client.Registry().All() {
		if a.dev && devHiddenResource(ri) {
			continue
		}
		items = append(items, selItem{title: ri.Resource, desc: resourceDesc(ri), id: "res:" + ri.Key(), aliases: ri.ShortNames})
	}
	a.sel.open(selPalette, "Command palette", "type a command or resource", items, false)
	a.overlay = overlaySelector
	return a, nil
}

func (a App) openResourceJump() (tea.Model, tea.Cmd) {
	var items []selItem
	for _, ri := range a.client.Registry().All() {
		if a.dev && devHiddenResource(ri) {
			continue
		}
		items = append(items, selItem{title: ri.Resource, desc: resourceDesc(ri), id: ri.Key(), aliases: ri.ShortNames})
	}
	a.sel.open(selResource, "Jump to resource", "pods, deploy, svc…", items, false)
	a.overlay = overlaySelector
	return a, nil
}

func (a App) openNamespacePicker() (tea.Model, tea.Cmd) {
	a.sel.openLoading(selNamespace, "Switch namespace", "namespace")
	a.overlay = overlaySelector
	return a, namespacesCmd(a.client)
}

func (a App) openContextPicker() (tea.Model, tea.Cmd) {
	items := make([]selItem, 0, len(a.client.Contexts()))
	for _, c := range a.client.Contexts() {
		desc := ""
		if c == a.client.ContextName {
			desc = "current"
		}
		items = append(items, selItem{title: c, desc: desc, id: c})
	}
	a.sel.open(selContext, "Switch context", "context", items, false)
	a.overlay = overlaySelector
	return a, nil
}

// openStartupContextPicker opens the context selector on the splash screen when
// the kubeconfig defines contexts but has no current-context selected.
func (a *App) openStartupContextPicker(contexts []string) {
	a.sel = newSelector(a.theme)
	items := make([]selItem, 0, len(contexts))
	for _, c := range contexts {
		items = append(items, selItem{title: c, id: c})
	}
	a.sel.open(selContext, "Select context", "context", items, false)
	a.overlay = overlaySelector
}

func (a App) openThemePicker() (tea.Model, tea.Cmd) {
	a.themeBase = a.theme
	items := make([]selItem, 0, len(ocThemeList)+1)
	add := func(id, title string) {
		desc := ""
		if id == a.theme.Name {
			desc = "current"
		}
		items = append(items, selItem{title: title, desc: desc, id: id})
	}
	add("ansi", "ANSI")
	for _, t := range ocThemeList {
		add(t.id, t.title)
	}
	a.sel.open(selTheme, "Switch theme", "theme", items, false)
	a.sel.focusID(a.theme.Name)
	a.overlay = overlaySelector
	return a, nil
}

// applyTheme restyles every view in place, preserving their state. The spinner
// style and selector prompt are the only styles baked at construction.
func (a *App) applyTheme(th Theme) {
	a.theme = th
	a.spin.Style = th.Spinner
	a.sel.th = th
	a.sel.input.Prompt = th.Prompt.Render("❯ ")
	a.sidebar.th = th
	a.cockpit.th = th
	a.table.th = th
	a.config.th = th
	a.detail.th = th
	a.logs.th = th
	a.help.th = th
	a.term.th = th
	a.command.th = th
	a.confirm.th = th
}

// previewTheme live-applies the highlighted theme without persisting it.
func (a *App) previewTheme() {
	if it, ok := a.sel.current(); ok && it.id != a.theme.Name {
		a.applyTheme(buildTheme(it.id, a.theme.Dark))
	}
}

func (a App) applySelection(res selResult) (tea.Model, tea.Cmd) {
	switch a.sel.kind {
	case selPalette:
		return a.applyPalette(res.id)
	case selResource:
		if ri, ok := a.client.Registry().Resolve(res.id); ok {
			return a.switchResource(ri)
		}
		a.setStatus("unknown resource", true)
		return a, nil
	case selNamespace:
		a.stopWatch()
		a.table.clearMarks()
		a.lookupSeq++
		if res.id == "*" {
			a.namespace = ""
		} else {
			a.namespace = res.id
			a.lastNS = res.id
		}
		a.persist()
		return a.reload()
	case selContext:
		if a.client == nil {
			a.opts.Context = res.id
			a.pickedStartupContext = true
			return a, tea.Batch(a.spin.Tick, startupCmd(a.opts, a.saved, a.hasSaved, a.keys))
		}
		if res.id == a.client.ContextName {
			return a, nil
		}
		a.lookupSeq++
		a.setStatus("switching context…", false)
		return a, switchContextCmd(a.lookupSeq, res.id, a.client.Kubeconfig(), a.impersonate)
	case selContainer:
		return a.startLogs(a.logTarget.ns, a.logTarget.name, res.id, a.logPrevious[res.id])
	case selExecContainer:
		if a.denyReadOnly("shell") {
			return a, nil
		}
		return a.startExec(a.client, a.execTarget.ns, a.execTarget.name, res.id, "", nil, nil)
	case selScale:
		n, err := strconv.Atoi(strings.TrimSpace(res.value))
		if err != nil || n < 0 {
			a.setStatus("scale: enter a non-negative number", true)
			return a, nil
		}
		t := a.scaleTarget
		return a, scaleCmd(a.client, t.res, t.ns, t.name, n)
	case selSort:
		idx, _ := strconv.Atoi(res.id)
		a.table.setSort(idx)
		return a, nil
	case selTheme:
		a.applyTheme(buildTheme(res.id, a.theme.Dark))
		a.persist()
		return a, nil
	case selServicePort:
		id := res.id
		if strings.Contains(res.value, ":") {
			id = ""
		}
		spec, err := parseServicePortForwardSpec(id, res.value)
		if err != nil {
			a.setStatus("port-forward: "+err.Error(), true)
			return a, nil
		}
		return a.startServicePortForward(spec)
	case selPortForward:
		id, err := strconv.Atoi(res.id)
		if err != nil {
			return a, nil
		}
		return a.stopPortForward(id)
	case selRevision:
		if a.denyReadOnly("rollback") {
			return a, nil
		}
		rev, err := strconv.ParseInt(res.id, 10, 64)
		if err != nil || rev <= 0 {
			return a, nil
		}
		t := a.rollbackTarget
		return a.confirmAction("Rollback Deployment",
			fmt.Sprintf("Roll back %s to revision %d?", qualified(t.ns, t.name), rev), false,
			rollbackDeploymentCmd(a.client, t.ns, t.name, rev))
	case selLogWindow:
		opts := k8s.LogOptions{Mode: a.logs.mode, Timestamps: a.logs.timestamps, TailLines: logTailLines}
		if v, ok := strings.CutPrefix(res.id, "tail:"); ok {
			if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
				opts.TailLines = n
				opts.SinceSeconds = 0
			}
		} else if v, ok := strings.CutPrefix(res.id, "since:"); ok {
			if s, err := strconv.ParseInt(v, 10, 64); err == nil && s > 0 {
				opts.SinceSeconds = s
				opts.TailLines = -1
			}
		}
		if a.logs.deploy != "" {
			return a.startDeploymentLogsOpts(a.logs.workloadKind, a.logs.ns, a.logs.deploy, a.logs.targets, opts)
		}
		if a.logs.pod != "" {
			return a.startPodLogsOpts(a.logs.ns, a.logs.pod, a.logs.cont, a.logs.previousAvailable, opts)
		}
		return a, nil
	case selLabelFilter:
		sel := strings.TrimSpace(res.value)
		if res.id == "__clear__" || sel == "" {
			a.labelScope = ""
			a.labelScopeOwner = ""
			a.stopWatch()
			a.setStatus("label filter cleared", false)
			return a.reload()
		}
		a.labelScope = sel
		a.labelScopeOwner = ""
		a.stopWatch()
		a.setStatus("label selector: "+sel, false)
		return a.reload()
	case selDebugImage:
		if a.denyReadOnly("debug") {
			return a, nil
		}
		image := strings.TrimSpace(res.value)
		if res.id != "" {
			image = res.id
		}
		if image == "" {
			image = "busybox"
		}
		t := a.execTarget
		a.setStatus("attaching debug container ("+image+") to "+t.name+"…", false)
		return a, attachEphemeralDebugCmd(a.client, t.ns, t.name, image)
	case selCopyFrom:
		if a.denyReadOnly("copy") {
			return a, nil
		}
		fields := strings.Fields(res.value)
		if len(fields) == 0 {
			a.setStatus("copy: enter <remote-path> [local-path]", true)
			return a, nil
		}
		remote := fields[0]
		local := ""
		if len(fields) > 1 {
			local = fields[1]
		}
		t := a.execTarget
		a.setStatus("copying "+remote+" from "+t.name+"…", false)
		return a, copyFromPodCmd(a.client, t.ns, t.name, remote, local)
	case selCopyTo:
		if a.denyReadOnly("copy") {
			return a, nil
		}
		fields := strings.Fields(res.value)
		if len(fields) < 2 {
			a.setStatus("copy: enter <local-path> <remote-dir>", true)
			return a, nil
		}
		t := a.execTarget
		a.setStatus("copying "+fields[0]+" to "+t.name+":"+fields[1]+"…", false)
		return a, copyToPodCmd(a.client, t.ns, t.name, fields[0], fields[1])
	case selHelm:
		idx, err := strconv.Atoi(res.id)
		if err != nil || idx < 0 || idx >= len(a.helmReleases) {
			return a, nil
		}
		rel := a.helmReleases[idx]
		a.screen = screenDetail
		a.detailTarget = target{}
		a.detail.setDescribe("helm "+qualified(rel.Namespace, rel.Name), k8s.FormatHelmRelease(rel))
		return a, nil
	case selApplyFile:
		return a.confirmApplyFile(res.value)
	}
	return a, nil
}

func (a App) applyPalette(id string) (tea.Model, tea.Cmd) {
	if res, ok := strings.CutPrefix(id, "res:"); ok {
		if ri, ok := a.client.Registry().Resolve(res); ok {
			return a.switchResource(ri)
		}
		return a, nil
	}
	if s, ok := strings.CutPrefix(id, "plugin:"); ok {
		if i, err := strconv.Atoi(s); err == nil && i >= 0 && i < len(a.plugins) {
			return a.runPlugin(a.plugins[i])
		}
		return a, nil
	}
	switch id {
	case "act:config":
		return a.openConfig()
	case "act:describe":
		return a.openDescribe()
	case "act:yaml":
		return a.openDetail()
	case "act:edit":
		return a.openEdit()
	case "act:delete":
		return a.openDelete()
	case "act:deleteall":
		return a.openDeleteAll()
	case "act:forcedelete":
		return a.openForceDelete()
	case "act:evict":
		return a.openEvictPod()
	case "act:suspend":
		return a.openToggleSuspend()
	case "act:pause":
		return a.openTogglePause()
	case "act:rollback":
		return a.openRolloutHistory()
	case "act:clearmarks":
		a.table.clearMarks()
		a.setStatus("selection cleared", false)
		return a, nil
	case "act:logs":
		return a.openLogs()
	case "act:node":
		return a.gotoPodNode()
	case "act:nodepods":
		return a.gotoNodePods()
	case "act:owner":
		return a.gotoOwner()
	case "act:deploylogs":
		return a.openDeploymentLogs()
	case "act:shell":
		return a.openShell()
	case "act:debug":
		return a.openDebugPod()
	case "act:copyfrom":
		return a.openCopyFromPod()
	case "act:copyto":
		return a.openCopyToPod()
	case "act:portforward":
		return a.openServicePortForward()
	case "act:nodeshell":
		return a.openNodeShell()
	case "act:cordon":
		return a.openCordon()
	case "act:drain":
		return a.openDrain()
	case "act:scale":
		return a.openScale()
	case "act:restart":
		return a.openRestart()
	case "act:trigger":
		return a.openTriggerJob()
	case "cmd:jump":
		return a.openResourceJump()
	case "cmd:filter":
		a.focus = focusMain
		a.table.startFilter()
		return a, nil
	case "cmd:labelfilter":
		return a.openLabelFilter()
	case "cmd:navback":
		return a.popNavHistory()
	case "cmd:pinns":
		return a.togglePinNamespace()
	case "cmd:editmode":
		return a.toggleEditMode()
	case "cmd:kubectl":
		return a.openCommand()
	case "cmd:portforwards":
		return a.openPortForwards()
	case "cmd:helm":
		return a.openHelmReleases()
	case "cmd:rbac":
		return a.openAccessCheck()
	case "cmd:apply":
		return a.openApplyFile()
	case "cmd:docs":
		return a.openDocs()
	case "cmd:refresh":
		if a.screen == screenCockpit {
			return a.reloadCockpit()
		}
		return a.reload()
	case "cmd:namespace":
		return a.openNamespacePicker()
	case "cmd:allns":
		return a.toggleAllNS()
	case "cmd:context":
		return a.openContextPicker()
	case "cmd:wide":
		a.table.toggleWide()
		return a, nil
	case "cmd:theme":
		return a.openThemePicker()
	case "cmd:help":
		a.help.reset()
		a.overlay = overlayHelp
		return a, nil
	case "cmd:quit":
		a.stopWatch()
		a.logs.stop()
		a.stopPortForwards()
		return a, tea.Quit
	}
	return a, nil
}

// --- View -------------------------------------------------------------------

func (a App) View() tea.View {
	v := tea.NewView(a.render())
	v.AltScreen = true
	v.MouseMode = a.mouseMode()
	return v
}

func (a App) mouseMode() tea.MouseMode {
	// ku is keyboard-first. Mouse events are only captured for embedded shell
	// programs that explicitly enable terminal mouse tracking.
	if a.overlay == overlayTerm && !a.term.isEdit && !a.term.finished {
		return tea.MouseModeCellMotion
	}
	return tea.MouseModeNone
}

func (a App) render() string {
	if a.width == 0 || a.height == 0 {
		return "starting ku…"
	}
	if a.splash {
		bg := a.splashView()
		if a.overlay == overlaySelector {
			bg = overlayCenter(bg, a.sel.View(a.width, a.height), a.width, a.height)
		}
		return lipgloss.NewStyle().Padding(a.gutter, a.gutter).Render(bg)
	}

	body := a.screenBody()

	// Modal overlays float on top of the current screen rather than replacing it,
	// so the view you came from stays visible behind them. The embedded terminal
	// is the exception: it takes over the body fully.
	switch a.overlay {
	case overlayTerm:
		body = a.term.View(a.width, a.bodyH())
	case overlayHelp:
		body = overlayCenter(body, a.help.View(a.width, a.bodyH()), a.width, a.bodyH())
	case overlaySelector:
		body = overlayCenter(body, a.sel.View(a.width, a.bodyH()), a.width, a.bodyH())
	case overlayConfirm:
		body = overlayCenter(body, a.confirm.View(a.width, a.bodyH()), a.width, a.bodyH())
	case overlayCommand:
		body = overlayCenter(body, a.command.View(a.width, a.bodyH()), a.width, a.bodyH())
	}

	// Guarantee the body is exactly bodyH lines, then width-clamp the whole
	// frame so no line (header, body, or footer) can wrap and break the fixed
	// header/body/footer layout.
	body = lipgloss.NewStyle().MaxHeight(a.bodyH()).Render(body)
	frame := a.headerView() + "\n" + body + "\n" + a.footerView()
	frame = a.renderNotification(frame)
	frame = lipgloss.NewStyle().MaxWidth(a.width).Render(frame)
	// Equal gutter on every side. Padding adds 2*gutter cols and rows back, so
	// the result is exactly the full terminal size.
	return lipgloss.NewStyle().Padding(a.gutter, a.gutter).Render(frame)
}

const kuLogo = `██   ██ ██    ██
██  ██  ██    ██
█████   ██    ██
██  ██  ██    ██
██   ██  ██████  `

// splashView centers the logo, a spinner, and the creator credit while the
// cluster connection and config load in the background.
func (a App) splashView() string {
	logo := a.theme.HeaderVal.Render(kuLogo)
	w := lipgloss.Width(logo)
	credit := lipgloss.PlaceHorizontal(w, lipgloss.Center, a.theme.Dim.Render(creatorHandle))
	if a.overlay == overlaySelector {
		block := lipgloss.JoinVertical(lipgloss.Left, logo, "", credit)
		return lipgloss.Place(a.width, a.height, lipgloss.Center, lipgloss.Center, block)
	}
	spin := lipgloss.PlaceHorizontal(w, lipgloss.Center, a.spin.View())
	block := lipgloss.JoinVertical(lipgloss.Left, logo, "", spin, "", credit)
	return lipgloss.Place(a.width, a.height, lipgloss.Center, lipgloss.Center, block)
}

// screenBody renders the active screen's body with no overlay. Overlays
// composite on top of this so the current view stays visible behind them.
func (a App) screenBody() string {
	switch a.screen {
	case screenConfig:
		return a.renderPane(a.theme.PaneActive, a.config.View(), a.width, a.bodyH())
	case screenDetail:
		return a.renderPane(a.theme.PaneActive, a.detail.View(), a.width, a.bodyH())
	case screenLogs:
		return a.renderPane(a.theme.PaneActive, a.logs.View(), a.width, a.bodyH())
	case screenCockpit:
		return a.cockpitScreen()
	default:
		return a.tableScreen()
	}
}

func (a App) activeNavKey() string {
	if a.screen == screenCockpit {
		return overviewKey
	}
	return a.res.Key()
}

// renderSidebar renders the left nav pane with a focus-aware border.
func (a App) renderSidebar() string {
	style := a.theme.PaneInactive
	if a.focus == focusSidebar {
		style = a.theme.PaneActive
	}
	return a.renderPane(style, a.sidebar.View(a.activeNavKey(), a.focus == focusSidebar), a.sidebarWidth(), a.bodyH())
}

// paneScreen renders [sidebar gap main], wrapping main in a focus-aware border.
func (a App) paneScreen(main string) string {
	mainStyle := a.theme.PaneActive
	if a.focus == focusSidebar {
		mainStyle = a.theme.PaneInactive
	}
	mainW := a.width - a.sidebarWidth() - paneGap
	box := a.renderPane(mainStyle, main, mainW, a.bodyH())
	return lipgloss.JoinHorizontal(
		lipgloss.Top,
		a.renderSidebar(),
		strings.Repeat(" ", paneGap),
		box,
	)
}

func (a App) renderPane(style lipgloss.Style, content string, outerW, outerH int) string {
	if outerW < 5 || outerH < 3 {
		return clampBlock(content, outerW, outerH)
	}
	content = clampBlock(content, paneContentWidth(outerW), paneContentHeight(outerH))
	return style.Width(paneStyleWidth(outerW)).Height(paneStyleHeight(outerH)).MaxHeight(outerH).Render(content)
}

func (a App) tableScreen() string {
	if !a.sidebarVisible() {
		return a.renderPane(a.theme.PaneActive, a.table.View(), a.width, a.bodyH())
	}
	return a.paneScreen(a.table.View())
}

func (a App) cockpitScreen() string {
	if !a.sidebarVisible() {
		return a.cockpit.View(a.width, a.bodyH())
	}
	// The cockpit's own panels already have borders, so render them directly
	// beside the nav rather than inside another bordered pane.
	mainW := a.width - a.sidebarWidth() - paneGap
	return lipgloss.JoinHorizontal(
		lipgloss.Top,
		a.renderSidebar(),
		strings.Repeat(" ", paneGap),
		a.cockpit.View(mainW, a.bodyH()),
	)
}

func (a App) headerView() string {
	th := a.theme
	logo := th.Logo.Render("KU")

	chip := func(k, v string) string {
		return th.HeaderKey.Render(k+" ") + th.HeaderVal.Render(v)
	}
	resLabel := a.res.Title()
	if a.screen == screenCockpit {
		resLabel = "overview"
	}
	chips := []string{
		chip("ctx", shortContext(a.client.ContextName)),
		chip("ns", a.nsLabel()),
		chip("res", resLabel),
	}
	// Developer scope is shown as a plain chip; the read/write state is the
	// colored indicator on the right.
	if a.dev {
		chips = append(chips, chip("mode", "dev"))
	}
	// Warn-styled rather than a plain chip: every call in the session runs as
	// someone else, which should never be easy to miss.
	if a.impersonate.Active() {
		chips = append(chips, th.HeaderKey.Render("as ")+th.Warn.Render(truncate(impersonationLabel(a.impersonate), 28)))
	}
	if n := len(a.portForwards); n > 0 {
		chips = append(chips, chip("pf", itoa(n)))
	}
	// Surface an active node or label scope so a narrowed list never looks like
	// the whole set.
	if a.nodeScope != "" && a.screen != screenCockpit {
		chips = append(chips, th.HeaderKey.Render("node ")+th.Warn.Render(truncate(a.nodeScope, 24)))
	}
	if a.labelScope != "" && a.screen != screenCockpit {
		if a.labelScopeOwner != "" {
			chips = append(chips, th.HeaderKey.Render("pods ")+th.Warn.Render(truncate(a.labelScopeOwner, 28)))
		} else {
			chips = append(chips, th.HeaderKey.Render("label ")+th.Warn.Render(truncate(a.labelScope, 28)))
		}
	}
	// Surface an applied filter so a narrowed list never looks like the whole set.
	if a.table.filterActive() && !a.table.filtering {
		chips = append(chips, th.HeaderKey.Render("filter ")+th.Warn.Render("/"+truncate(a.table.filterValue(), 24)))
	}
	if a.screen == screenTable && a.table.markedCount() > 0 {
		chips = append(chips, th.HeaderKey.Render("sel ")+th.Warn.Render(itoa(a.table.markedCount())))
	}

	right := ""
	if a.screen != screenCockpit {
		label := itoa(a.table.count()) + " items"
		if a.res.Namespaced && a.namespace == "" {
			label += " · all ns"
		}
		right = th.Dim.Render(label)
	}
	// Access-mode indicator: red when writes are enabled, green when read-only.
	right = strings.Join(nonEmpty([]string{a.modeChip(), right}), "  ")

	avail := a.width - lipgloss.Width(right) - 2
	left := logo
	// Skip a chip that does not fit instead of stopping at it. The chips at the
	// end (node scope, active filter) are the ones that keep a narrowed list from
	// looking like the whole set, so a wide chip ahead of them must not take them
	// down with it.
	for _, c := range chips {
		if lipgloss.Width(left)+2+lipgloss.Width(c) > avail {
			continue
		}
		left += "  " + c
	}

	// A small spinner blinks in place at the right edge while a load runs. Added
	// after the chip layout (so it never reflows the chips) and with no label, so
	// a routine 2s refresh is a quiet in-place blink, not a banner that comes and
	// goes.
	if a.loading {
		sp := th.Spinner.Render(a.spin.View())
		right = strings.Join(nonEmpty([]string{sp, right}), "  ")
	}

	gap := a.width - lipgloss.Width(left) - lipgloss.Width(right)
	if gap < 1 {
		return left
	}
	return left + strings.Repeat(" ", gap) + right
}

// modeChip renders the access-mode indicator shown in the header: red "● EDIT"
// when mutating actions are enabled, green "● READ-ONLY" when they are blocked.
func (a App) modeChip() string {
	if a.readOnly {
		return a.theme.StatusOK.Render("● READ-ONLY")
	}
	return a.theme.StatusErr.Render("● EDIT")
}

// modeNote is a one-line summary of the active mode for the help screen. It is
// empty in the default full read/write mode, which needs no callout.
func (a App) modeNote() string {
	switch {
	case a.dev && a.readOnly:
		return "Developer + read-only mode: nav scoped to app resources; all writes disabled"
	case a.dev:
		return "Developer mode: nav scoped to app resources; node ops disabled"
	case a.readOnly:
		return "Read-only mode: writes are disabled. Fat-fingers, your cluster is safe."
	}
	return ""
}

type hint struct{ key, desc string }

func (a App) footerView() string {
	th := a.theme

	// The creator credit lives at the far bottom-right; a transient status message
	// shows just to its left. Dropped on very narrow terminals to keep hints
	// usable. (Load activity is shown by the header spinner, not here.)
	credit := ""
	if a.width >= 40 {
		credit = th.Dim.Render(creatorHandle)
	}

	// Cap the status so a long message (e.g. a discovery warning) cannot make
	// the footer wider than the terminal.
	statusMax := a.width - lipgloss.Width(credit) - 4
	if statusMax < 8 {
		statusMax = 8
	}
	showStatus := a.status != "" && !a.notificationVisible()
	statusSeg := ""
	switch {
	case showStatus && a.statusErr:
		statusSeg = th.StatusErr.Render("✘ " + truncate(a.status, statusMax-2))
	case showStatus:
		statusSeg = th.StatusOK.Render(truncate(a.status, statusMax))
	}

	// A newer release nags from the footer until the user upgrades. Hidden while a
	// transient status message owns the slot, and on narrow widths.
	updateSeg := ""
	if a.updateVersion != "" && statusSeg == "" && a.width >= 60 {
		updateSeg = th.HeaderVal.Render("↑ "+a.updateVersion) + th.Dim.Render(" · ku upgrade")
	}

	right := strings.Join(nonEmpty([]string{statusSeg, updateSeg, credit}), "  ")

	if a.screen == screenTable && a.table.filtering && a.overlay == overlayNone {
		left := th.FooterKey.Render(a.table.filter.View())
		hint := "  esc clear · enter apply"
		if lipgloss.Width(left)+len(hint)+lipgloss.Width(right) <= a.width {
			left += th.FooterDesc.Render(hint)
		}
		return spread(left, right, a.width)
	}

	avail := a.width - lipgloss.Width(right) - 2
	return spread(renderHints(th, a.hints(), avail), right, a.width)
}

// creatorHandle is shown in the footer's bottom-right strip.
const creatorHandle = "x.com/iamdothash"

func (a App) hints() []hint {
	switch a.overlay {
	case overlayTerm:
		return []hint{{"keys", "session"}, {"ctrl+\\", "detach"}}
	case overlaySelector:
		return []hint{{"↑↓", "move"}, {"enter", "select"}, {"esc", "cancel"}}
	case overlayHelp:
		return []hint{{"esc", "close"}}
	case overlayConfirm:
		return []hint{{"y", "confirm"}, {"n", "cancel"}}
	case overlayCommand:
		return []hint{{"y/enter", "copy"}, {"esc", "close"}}
	}
	editModeHint := hint{"E", "edit mode"}
	if !a.readOnly {
		editModeHint = hint{"E", "read-only"}
	}
	// Every pager screen shares the same selection-mode hints.
	if p := a.activePager(); p != nil && p.selecting {
		if p.marking {
			return []hint{{"↑↓", "extend"}, {"y", "copy"}, {"esc", "cancel"}}
		}
		return []hint{{"↑↓", "move"}, {"m", "mark"}, {"y", "copy"}, {"esc", "cancel"}}
	}
	switch a.screen {
	case screenConfig:
		h := []hint{{"↑↓", "scroll"}, {"d", "describe"}}
		if a.configTarget.res.SupportsWorkloadLogs() {
			h = append(h, hint{"L", "all logs"})
		}
		if !a.readOnly && (a.configTarget.res.IsService() || a.configTarget.res.IsPod()) {
			h = append(h, hint{"p", "port-forward"})
		}
		if !a.readOnly && a.configTarget.res.IsCronJob() {
			h = append(h, hint{"t", "trigger"})
		}
		if !a.readOnly {
			h = append(h, hint{"e", "edit"})
		}
		h = append(h, hint{"/", "filter"}, hint{"v", "select"}, hint{"c", "copy"})
		return append(h, editModeHint, hint{"O", "docs"}, hint{"esc", "back"})
	case screenDetail:
		h := []hint{{"↑↓", "scroll"}, {"enter", "config"}}
		if a.detail.describe {
			h = append(h, hint{"y", "yaml"})
		} else {
			h = append(h, hint{"d", "describe"})
		}
		if a.detailTarget.res.SupportsWorkloadLogs() {
			h = append(h, hint{"L", "all logs"})
		}
		if !a.readOnly && (a.detailTarget.res.IsService() || a.detailTarget.res.IsPod()) {
			h = append(h, hint{"p", "port-forward"})
		}
		if !a.readOnly && a.detailTarget.res.IsCronJob() {
			h = append(h, hint{"t", "trigger"})
		}
		if !a.readOnly {
			h = append(h, hint{"e", "edit"})
		}
		h = append(h, hint{"/", "filter"}, hint{"v", "select"}, hint{"c", "copy"})
		return append(h, editModeHint, hint{"O", "docs"}, hint{"esc", "back"})
	case screenLogs:
		h := []hint{{"↑↓", "scroll"}}
		if a.logs.previousAvailable && a.logs.deploy == "" {
			if a.logs.isPrevious() {
				h = append(h, hint{"p", "current"})
			} else {
				h = append(h, hint{"p", "previous"})
			}
		}
		if !a.logs.isPrevious() {
			h = append(h, hint{"f", "follow"})
		}
		return append(h, hint{"T", "timestamps"}, hint{"J", "json"}, hint{"t", "range"}, hint{"/", "filter"}, hint{"^f", "search"}, hint{"w", "wrap"}, hint{"v", "select"}, hint{"c", "copy"}, hint{"S", "save"}, hint{"^l", "clear"}, editModeHint, hint{"O", "docs"}, hint{"esc", "back"})
	case screenCockpit:
		if a.focus == focusSidebar {
			return []hint{{"↑↓", "pick"}, {"enter", "open"}, {"tab", "table"}, {":", "jump"}, editModeHint, {"C", "cmd"}, {"?", "help"}}
		}
		return []hint{{"tab", "nav"}, {":", "jump"}, editModeHint, {"^k", "palette"}, {"C", "cmd"}, {"r", "refresh"}, {"n", "ns"}, {"c", "ctx"}, {"?", "help"}, {"q", "quit"}}
	}
	if a.focus == focusSidebar {
		return []hint{{"↑↓", "pick"}, {"enter", "open"}, {"tab", "table"}, {":", "jump"}, editModeHint, {"C", "cmd"}, {"?", "help"}}
	}

	// Context-aware: surface the actions that apply to the current resource.
	// Mutating actions are hidden when the mode disables them, so the footer
	// never advertises a key that does nothing.
	writes := !a.readOnly
	nodeOps := !a.readOnly && !a.dev
	h := []hint{{"enter", "config"}, {"d", "describe"}}
	switch {
	case a.res.IsPod():
		h = append(h, hint{"l", "logs"})
		if !a.dev {
			h = append(h, hint{"N", "node"})
		}
		if writes {
			h = append(h, hint{"s", "shell"}, hint{"p", "port-forward"})
		}
	case a.res.IsService():
		if writes {
			h = append(h, hint{"p", "port-forward"})
		}
	case a.res.IsNodes():
		h = append(h, hint{"P", "pods"})
		if nodeOps {
			h = append(h, hint{"s", "node shell"}, hint{"K", "cordon"}, hint{"D", "drain"})
		}
	case a.res.Scalable():
		if writes {
			h = append(h, hint{"s", "scale"})
		}
	}
	if a.res.SupportsWorkloadLogs() {
		h = append(h, hint{"L", "all logs"})
	}
	if a.res.HasPodSelector() {
		h = append(h, hint{"P", "pods"})
	}
	if writes && a.res.Restartable() {
		h = append(h, hint{"R", "restart"})
	}
	if writes && a.res.IsCronJob() {
		h = append(h, hint{"t", "trigger"})
	}
	if writes {
		h = append(h, hint{"e", "edit"}, hint{"x", "del"}, hint{"X", "del all"})
	}
	for _, p := range a.activePlugins() {
		h = append(h, hint{p.key, p.desc})
	}
	h = append(h,
		editModeHint, hint{"/", "filter"}, hint{"S", "sort"}, hint{"O", "docs"}, hint{"C", "cmd"},
		hint{"tab", "nav"}, hint{"^k", "palette"}, hint{"?", "help"}, hint{"q", "quit"})
	if a.table.filterActive() {
		h = append([]hint{{"esc", "clear filter"}}, h...)
	}
	return h
}

func renderHints(th Theme, hints []hint, avail int) string {
	var parts []string
	used := 0
	for _, h := range hints {
		add := lipgloss.Width(h.key) + 1 + lipgloss.Width(h.desc)
		if len(parts) > 0 {
			add += 3
		}
		if used+add > avail {
			break
		}
		used += add
		parts = append(parts, th.FooterKey.Render(h.key)+" "+th.FooterDesc.Render(h.desc))
	}
	return strings.Join(parts, th.FooterDesc.Render(" · "))
}

func (a App) nsLabel() string {
	if !a.res.Namespaced {
		return "cluster"
	}
	if a.namespace == "" {
		return "all"
	}
	return a.namespace
}

// --- helpers ----------------------------------------------------------------

func toggleFocus(f focusKind) focusKind {
	if f == focusMain {
		return focusSidebar
	}
	return focusMain
}

// qualified renders "namespace/name", or just name for cluster-scoped objects.
func qualified(ns, name string) string {
	if ns == "" {
		return name
	}
	return ns + "/" + name
}

func resourceDesc(ri k8s.ResourceInfo) string {
	if ri.Group == "" {
		return ri.Kind
	}
	return ri.Kind + " · " + ri.Group
}

func shortContext(name string) string {
	if i := strings.Index(name, "/cluster/"); i >= 0 {
		return name[i+len("/cluster/"):]
	}
	if i := strings.LastIndex(name, "/"); i >= 0 {
		return name[i+1:]
	}
	return name
}

func trimErr(err error) string {
	s := strings.ReplaceAll(k8s.FormatError(err), "\n", " ")
	limit := 120
	var authErr *k8s.ExecAuthError
	if errors.As(err, &authErr) {
		limit = 180
	}
	return truncate(s, limit)
}

// persist remembers the current context, namespace, pinned namespaces, and theme.
func (a App) persist() {
	if a.client == nil {
		return
	}
	saveState(savedState{
		Context:          a.client.ContextName,
		Namespace:        a.namespace,
		Theme:            a.theme.Name,
		PinnedNamespaces: a.pinnedNS,
	})
}
