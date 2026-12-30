package ui

import (
	"sort"
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

type selKind int

const (
	selPalette selKind = iota
	selResource
	selNamespace
	selContext
	selContainer
	selExecContainer
	selScale
	selSort
	selTheme
	selServicePort
	selPortForward
	selRevision
	selLogWindow
	selLabelFilter
	selDebugImage
	selCopyFrom
	selCopyTo
	selHelm
	selApplyFile
)

const selMaxVisible = 12

func selectorVisibleRows(height int) int {
	visible := height - 7 // normal modal frame plus title, input, and rule
	if height < 8 {
		visible = height - 4 // compact frame plus title and input
	}
	if visible < 0 {
		return 0
	}
	if visible < 1 {
		return 1
	}
	if visible > selMaxVisible {
		return selMaxVisible
	}
	return visible
}

// selItem is one selectable entry. id is the stable value passed back to the
// app when chosen; title/desc are shown and matched against.
// aliases are matched but not shown; an exact alias match ranks first.
type selItem struct {
	title   string
	desc    string
	id      string
	aliases []string
}

func (it selItem) hasAlias(q string) bool {
	for _, a := range it.aliases {
		if strings.EqualFold(a, q) {
			return true
		}
	}
	return false
}

// selResult is returned from the selector's Update when the user acts.
type selResult struct {
	accepted bool
	canceled bool
	id       string // chosen item id ("" for a freeform value)
	value    string // raw typed text (for freeform inputs like scale)
}

// selector is a fuzzy-filtered list used for the palette and all pickers.
type selector struct {
	th       Theme
	kind     selKind
	title    string
	input    textinput.Model
	items    []selItem
	match    []int // indices into items, best first
	cursor   int
	offset   int
	freeform bool // accept the typed value even when nothing matches
	loading  bool
}

func newSelector(th Theme) selector {
	ti := textinput.New()
	ti.Prompt = th.Prompt.Render("❯ ")
	styles := ti.Styles()
	styles.Cursor.Blink = false
	ti.SetStyles(styles)
	return selector{th: th, input: ti}
}

func (s *selector) open(kind selKind, title, placeholder string, items []selItem, freeform bool) {
	s.kind = kind
	s.title = title
	s.items = items
	s.freeform = freeform
	s.loading = false
	s.cursor = 0
	s.offset = 0
	s.input.SetValue("")
	s.input.Placeholder = placeholder
	s.input.Focus()
	s.refilter()
}

// openLoading opens an empty selector waiting for items to arrive async.
func (s *selector) openLoading(kind selKind, title, placeholder string) {
	s.open(kind, title, placeholder, nil, false)
	s.loading = true
}

func (s *selector) setItems(items []selItem) {
	s.items = items
	s.loading = false
	s.cursor = 0
	s.offset = 0
	s.refilter()
}

func (s *selector) refilter() {
	idx := make([]int, len(s.items))
	for i := range idx {
		idx[i] = i
	}
	q := s.input.Value()
	s.match = fuzzyRank(idx, q, func(i int) string {
		it := s.items[i]
		hay := it.title + " " + it.desc + " " + it.id
		if len(it.aliases) > 0 {
			hay += " " + strings.Join(it.aliases, " ")
		}
		return hay
	})
	if q = strings.TrimSpace(q); q != "" {
		sort.SliceStable(s.match, func(i, j int) bool {
			return s.items[s.match[i]].hasAlias(q) && !s.items[s.match[j]].hasAlias(q)
		})
	}
	s.clampCursor()
}

func (s *selector) clampCursor() {
	if s.cursor < 0 {
		s.cursor = 0
	}
	if s.cursor >= len(s.match) {
		s.cursor = len(s.match) - 1
	}
	if s.cursor < 0 {
		s.cursor = 0
	}
	// Keep the cursor within the visible window.
	if s.cursor < s.offset {
		s.offset = s.cursor
	}
	if s.cursor >= s.offset+selMaxVisible {
		s.offset = s.cursor - selMaxVisible + 1
	}
	if s.offset < 0 {
		s.offset = 0
	}
}

func (s selector) current() (selItem, bool) {
	if s.cursor < 0 || s.cursor >= len(s.match) {
		return selItem{}, false
	}
	return s.items[s.match[s.cursor]], true
}

// focusID moves the cursor onto the item with the given id, so the list can open
// with a specific entry highlighted instead of the first.
func (s *selector) focusID(id string) {
	for i, m := range s.match {
		if s.items[m].id == id {
			s.cursor = i
			s.clampCursor()
			return
		}
	}
}

func (s selector) Update(msg tea.Msg) (selector, selResult, tea.Cmd) {
	if k, ok := msg.(tea.KeyMsg); ok {
		switch k.String() {
		case "esc":
			return s, selResult{canceled: true}, nil
		case "enter":
			if it, ok := s.current(); ok {
				return s, selResult{accepted: true, id: it.id, value: s.input.Value()}, nil
			}
			if s.freeform {
				return s, selResult{accepted: true, value: s.input.Value()}, nil
			}
			return s, selResult{}, nil
		case "up", "ctrl+p", "ctrl+k":
			s.cursor--
			s.clampCursor()
			return s, selResult{}, nil
		case "down", "ctrl+n", "ctrl+j", "tab":
			s.cursor++
			s.clampCursor()
			return s, selResult{}, nil
		}
	}
	prev := s.input.Value()
	var cmd tea.Cmd
	s.input, cmd = s.input.Update(msg)
	if s.input.Value() != prev {
		s.cursor = 0
		s.offset = 0
		s.refilter()
	}
	return s, selResult{}, cmd
}

func (s selector) View(width, height int) string {
	if height < 4 {
		return clampBlock(s.th.ModalTitle.Render(s.title)+"\n"+s.input.View(), width, height)
	}
	compact := height < 8
	boxW := width * 2 / 3
	if boxW > 84 {
		boxW = 84
	}
	if boxW < 40 {
		boxW = 40
	}
	// Never exceed the terminal; clamp so the modal can't wrap and break layout.
	if boxW > width-2 {
		boxW = width - 2
	}
	if boxW < 8 {
		boxW = 8
	}
	frameW := 6 // border (2) + padding (4)
	border := s.th.ModalBorder
	if compact {
		frameW = 4 // border (2) + compact padding (2)
		border = border.Padding(0, 1)
	}
	inner := boxW - frameW
	if inner < 1 {
		inner = 1
	}

	var b strings.Builder
	b.WriteString(s.th.ModalTitle.Render(s.title))
	b.WriteString("\n")
	b.WriteString(s.input.View())
	if !compact {
		b.WriteString("\n")
		b.WriteString(s.th.Rule.Render(strings.Repeat("─", inner)))
	}

	visible := selectorVisibleRows(height)
	if visible > 0 {
		b.WriteString("\n")
	}
	switch {
	case visible == 0:
	case s.loading:
		b.WriteString(s.th.Dim.Render("  loading…"))
	case len(s.match) == 0:
		if s.freeform && s.input.Value() != "" {
			b.WriteString(s.th.Dim.Render("  press enter to use “" + s.input.Value() + "”"))
		} else {
			b.WriteString(s.th.Dim.Render("  no matches"))
		}
	default:
		offset := s.offset
		if s.cursor < offset {
			offset = s.cursor
		}
		if s.cursor >= offset+visible {
			offset = s.cursor - visible + 1
		}
		if offset < 0 {
			offset = 0
		}
		end := offset + visible
		if end > len(s.match) {
			end = len(s.match)
		}
		for i := offset; i < end; i++ {
			it := s.items[s.match[i]]
			line := s.renderItem(it, inner, i == s.cursor)
			b.WriteString(line)
			if i < end-1 {
				b.WriteString("\n")
			}
		}
	}

	box := border.Width(boxW).Render(b.String())
	return box
}

func (s selector) renderItem(it selItem, width int, selected bool) string {
	title := it.title
	desc := it.desc
	// Reserve space for the description on the right.
	titleMax := width
	if desc != "" {
		titleMax = width - lipgloss.Width(desc) - 2
	}
	if titleMax < 4 {
		titleMax = 4
	}
	title = truncate(title, titleMax)

	left := "  " + title
	pad := width - lipgloss.Width(left) - lipgloss.Width(desc)
	if pad < 1 {
		pad = 1
	}
	line := left + strings.Repeat(" ", pad) + s.th.SelDesc.Render(desc)
	if selected {
		return s.th.SelItemSel.Width(width).Render(line)
	}
	return s.th.SelItem.Render(line)
}
