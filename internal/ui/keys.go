package ui

import "charm.land/bubbles/v2/key"

// keyMap holds every binding in the app. Navigation keys are kept disjoint
// from action keys so the table's own movement keys never shadow an action.
type keyMap struct {
	// movement (handled by the table)
	Up       key.Binding
	Down     key.Binding
	PageUp   key.Binding
	PageDown key.Binding
	HalfUp   key.Binding
	HalfDown key.Binding
	Top      key.Binding
	Bottom   key.Binding
	HScroll  key.Binding

	// row actions
	Enter       key.Binding
	Describe    key.Binding
	YAML        key.Binding
	Logs        key.Binding
	Edit        key.Binding
	Shell       key.Binding
	PortForward key.Binding
	Restart     key.Binding
	Trigger     key.Binding
	Delete      key.Binding
	DeleteAll   key.Binding
	MarkRow     key.Binding
	Cordon      key.Binding
	Drain       key.Binding
	Docs        key.Binding
	DeployLogs  key.Binding
	Node        key.Binding
	NodePods    key.Binding
	Owner       key.Binding
	LabelFilter key.Binding
	NavBack     key.Binding

	// views / navigation
	Focus     key.Binding
	Filter    key.Binding
	Sort      key.Binding
	Refresh   key.Binding
	Jump      key.Binding
	Palette   key.Binding
	EditMode  key.Binding
	Namespace key.Binding
	Context   key.Binding
	Command   key.Binding
	AllNS     key.Binding
	Wide      key.Binding

	// logs
	Follow     key.Binding
	Previous   key.Binding
	Timestamps key.Binding
	Wrap       key.Binding
	Select     key.Binding
	Mark       key.Binding
	Copy       key.Binding
	CopyAll    key.Binding
	Clear      key.Binding

	// global
	Help key.Binding
	Back key.Binding
	Quit key.Binding
}

func defaultKeys() keyMap {
	return keyMap{
		Up:       key.NewBinding(key.WithKeys("up", "k"), key.WithHelp("↑/k", "up")),
		Down:     key.NewBinding(key.WithKeys("down", "j"), key.WithHelp("↓/j", "down")),
		PageUp:   key.NewBinding(key.WithKeys("pgup"), key.WithHelp("pgup", "page up")),
		PageDown: key.NewBinding(key.WithKeys("pgdown"), key.WithHelp("pgdn", "page down")),
		HalfUp:   key.NewBinding(key.WithKeys("ctrl+u"), key.WithHelp("^u", "½ page up")),
		HalfDown: key.NewBinding(key.WithKeys("ctrl+d"), key.WithHelp("^d", "½ page down")),
		Top:      key.NewBinding(key.WithKeys("g", "home"), key.WithHelp("g", "top")),
		Bottom:   key.NewBinding(key.WithKeys("G", "end"), key.WithHelp("G", "bottom")),
		HScroll:  key.NewBinding(key.WithKeys("left", "right"), key.WithHelp("←/→", "scroll columns")),

		Enter:       key.NewBinding(key.WithKeys("enter"), key.WithHelp("enter", "config")),
		Describe:    key.NewBinding(key.WithKeys("d"), key.WithHelp("d", "describe")),
		YAML:        key.NewBinding(key.WithKeys("y"), key.WithHelp("y", "yaml")),
		Logs:        key.NewBinding(key.WithKeys("l"), key.WithHelp("l", "logs")),
		Edit:        key.NewBinding(key.WithKeys("e"), key.WithHelp("e", "edit (nvim)")),
		Shell:       key.NewBinding(key.WithKeys("s"), key.WithHelp("s", "shell / scale")),
		PortForward: key.NewBinding(key.WithKeys("p"), key.WithHelp("p", "port-forward")),
		Restart:     key.NewBinding(key.WithKeys("R"), key.WithHelp("R", "rollout restart")),
		Trigger:     key.NewBinding(key.WithKeys("t"), key.WithHelp("t", "trigger job")),
		Delete:      key.NewBinding(key.WithKeys("x", "delete"), key.WithHelp("x", "delete")),
		DeleteAll:   key.NewBinding(key.WithKeys("X"), key.WithHelp("X", "delete all")),
		MarkRow:     key.NewBinding(key.WithKeys("space"), key.WithHelp("space", "select row")),
		Cordon:      key.NewBinding(key.WithKeys("K"), key.WithHelp("K", "cordon node")),
		Drain:       key.NewBinding(key.WithKeys("D"), key.WithHelp("D", "drain node")),
		Docs:        key.NewBinding(key.WithKeys("O"), key.WithHelp("O", "open docs")),
		DeployLogs:  key.NewBinding(key.WithKeys("L"), key.WithHelp("L", "workload logs")),
		Node:        key.NewBinding(key.WithKeys("N"), key.WithHelp("N", "pod's node")),
		NodePods:    key.NewBinding(key.WithKeys("P"), key.WithHelp("P", "related pods")),
		Owner:       key.NewBinding(key.WithKeys("u"), key.WithHelp("u", "go to owner")),
		LabelFilter: key.NewBinding(key.WithKeys("F"), key.WithHelp("F", "label selector")),
		NavBack:     key.NewBinding(key.WithKeys("backspace"), key.WithHelp("bksp", "previous view")),

		Focus:     key.NewBinding(key.WithKeys("tab"), key.WithHelp("tab ←→", "switch pane")),
		Filter:    key.NewBinding(key.WithKeys("/"), key.WithHelp("/", "filter")),
		Sort:      key.NewBinding(key.WithKeys("S"), key.WithHelp("S", "sort by column")),
		Refresh:   key.NewBinding(key.WithKeys("r", "ctrl+r"), key.WithHelp("r", "refresh")),
		Jump:      key.NewBinding(key.WithKeys(":"), key.WithHelp(":", "jump to resource")),
		Palette:   key.NewBinding(key.WithKeys("ctrl+k"), key.WithHelp("^k", "command palette")),
		EditMode:  key.NewBinding(key.WithKeys("E"), key.WithHelp("E", "edit mode")),
		Namespace: key.NewBinding(key.WithKeys("n"), key.WithHelp("n", "namespace")),
		Context:   key.NewBinding(key.WithKeys("c"), key.WithHelp("c", "context")),
		Command:   key.NewBinding(key.WithKeys("C"), key.WithHelp("C", "kubectl command")),
		AllNS:     key.NewBinding(key.WithKeys("a"), key.WithHelp("a", "all namespaces")),
		Wide:      key.NewBinding(key.WithKeys("w"), key.WithHelp("w", "wide columns")),

		Follow:     key.NewBinding(key.WithKeys("f"), key.WithHelp("f", "follow")),
		Previous:   key.NewBinding(key.WithKeys("p"), key.WithHelp("p", "previous logs")),
		Timestamps: key.NewBinding(key.WithKeys("T"), key.WithHelp("T", "timestamps")),
		Wrap:       key.NewBinding(key.WithKeys("w", "ctrl+w"), key.WithHelp("w/^w", "wrap lines")),
		Select:     key.NewBinding(key.WithKeys("v"), key.WithHelp("v", "select lines")),
		Mark:       key.NewBinding(key.WithKeys("m"), key.WithHelp("m", "mark")),
		Copy:       key.NewBinding(key.WithKeys("y"), key.WithHelp("y", "copy selection")),
		CopyAll:    key.NewBinding(key.WithKeys("c"), key.WithHelp("c", "copy all")),
		Clear:      key.NewBinding(key.WithKeys("ctrl+l"), key.WithHelp("^l", "clear")),

		Help: key.NewBinding(key.WithKeys("?"), key.WithHelp("?", "help")),
		Back: key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "back")),
		Quit: key.NewBinding(key.WithKeys("q", "ctrl+c"), key.WithHelp("q", "quit")),
	}
}

// helpGroup is a labeled column of bindings in the full-screen help.
type helpGroup struct {
	title string
	keys  []key.Binding
}

func (k keyMap) groups() []helpGroup {
	return []helpGroup{
		{"Navigation", []key.Binding{k.Up, k.Down, k.HalfUp, k.HalfDown, k.PageUp, k.PageDown, k.Top, k.Bottom, k.HScroll}},
		{"Actions", []key.Binding{k.Enter, k.Describe, k.YAML, k.Logs, k.DeployLogs, k.Node, k.NodePods, k.Owner, k.Edit, k.Shell, k.PortForward, k.Restart, k.Trigger, k.MarkRow, k.Delete, k.DeleteAll, k.Cordon, k.Drain, k.Docs}},
		{"Views", []key.Binding{k.Focus, k.Jump, k.Palette, k.EditMode, k.Filter, k.LabelFilter, k.NavBack, k.Sort, k.Refresh, k.Wide, k.Command}},
		{"Cluster", []key.Binding{k.Namespace, k.AllNS, k.Context}},
		{"Logs", []key.Binding{k.Follow, k.Previous, k.Timestamps, k.Filter, k.Wrap, k.Select, k.Mark, k.Copy, k.CopyAll, k.Clear}},
		{"General", []key.Binding{k.Help, k.Back, k.Quit}},
	}
}
