package ui

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
)

// maxLogLines caps the streamed buffer so an endless log can't grow without
// bound. It only applies to the append path (storeLine); content set in one shot
// (SetContent) is not trimmed. When the cap is hit, logTrimChunk lines drop at
// once: filtering and the viewport rebuild then run once per chunk instead of
// once per line.
const (
	maxLogLines  = 5000
	logTrimChunk = maxLogLines / 10
)

// pager is a scrollable text viewport with regex filtering, wrap toggling, and
// whole-line selection/copy. It backs every read-only text screen (logs, YAML
// detail, config summary); each embeds a pager and only supplies its content and
// screen-specific keys. Content is held as a []string and pushed to the
// viewport in batches: appends go through AppendLines, wholesale changes through
// SetContentLines.
type pager struct {
	th     Theme
	vp     pagerViewport
	title  string
	follow bool
	height int // pane content height, retained so chrome changes can relayout

	lines    []string // raw buffer
	filtered []string // lines currently shown (all of them when no filter is active)

	// Viewport sync. Streaming appends are pushed to the viewport in one call
	// per batch; trimmed counts front-dropped lines to remove without a full
	// remeasure; dirty marks a wholesale change (filter, selection) that needs a
	// full replace instead.
	dirty    bool
	trimmed  int
	appended []string

	// Filtering. The filter is a regular expression matched against each line;
	// an empty filter shows everything and an invalid pattern shows everything
	// (re stays nil) so results update as the user types.
	filtering bool
	filter    textinput.Model
	re        *regexp.Regexp
	matched   int // lines currently shown

	// In-context search: highlights matching lines without hiding surrounding
	// lines, and jumps between hits with n / N.
	searching  bool
	search     textinput.Model
	searchRe   *regexp.Regexp
	searchHits []int
	searchIdx  int

	// Visual line selection: v enters selection mode with a movable cursor; m drops
	// the anchor (marking) and further movement extends the range to copy. While
	// selecting, the view is frozen on a snapshot (selLines). The wrap mode is left
	// untouched so entering selection never reflows or scrolls the view; rows map
	// to lines with soft-wrap-aware math.
	selecting bool
	marking   bool
	selAnchor int
	selCursor int
	selLines  []string
}

func newPager(th Theme) pager {
	vp := newPagerViewport()
	vp.SoftWrap = true // wrap long lines so the full line is visible, not truncated
	si := newFilterInput("search (regex)")
	si.Prompt = "? "
	return pager{th: th, vp: vp, follow: true, filter: newFilterInput("filter (regex)"), search: si}
}

func (p *pager) setSize(w, h int) {
	if h < 1 {
		h = 1
	}
	p.height = h
	p.vp.SetWidth(w)
	if fw := w - 8; fw > 4 {
		p.filter.SetWidth(fw) // bound the filter input so it can't overflow
		p.search.SetWidth(fw)
	}
	p.relayout()
}

// chromeLines counts the non-viewport rows the pane draws: the title, plus the
// filter or search row when active.
func (p *pager) chromeLines() int {
	n := 1
	if p.filtering || p.filterActive() {
		n++
	}
	if p.searching || p.searchActive() {
		n++
	}
	return n
}

// relayout sizes the viewport to the height left after the chrome, keeping the
// tail in view when following.
func (p *pager) relayout() {
	h := p.height - p.chromeLines()
	if h < 1 {
		h = 1
	}
	p.vp.SetHeight(h)
	p.stickToBottom()
}

// stickToBottom keeps the newest lines in view while following.
func (p *pager) stickToBottom() {
	if p.follow {
		p.vp.GotoBottom()
	}
}

// SetContent replaces the buffer with a single string (split on newlines) and
// scrolls to the top. For one-shot content such as YAML or a config summary.
func (p *pager) SetContent(s string) { p.SetLines(strings.Split(s, "\n")) }

// SetLines replaces the buffer with lines and scrolls to the top, applying any
// active filter.
func (p *pager) SetLines(lines []string) {
	p.clearSelection()
	p.lines = lines
	p.rebuildContent()
	p.pushContent()
	p.vp.GotoTop()
}

func (p *pager) appendLine(s string) {
	p.storeLine(s)
	p.syncViewport()
}

// storeLine adds a line to the buffer and the filtered view without touching
// the viewport, so a burst of lines can be stored and then synced once.
func (p *pager) storeLine(s string) {
	s = expandTabs(s) // tabs measure as zero width and would spill past the pane
	p.lines = append(p.lines, s)
	if len(p.lines) > maxLogLines {
		// Drop a chunk in place so the backing array is reused and dropped
		// strings become eligible for GC immediately.
		keep := len(p.lines) - logTrimChunk
		copy(p.lines, p.lines[logTrimChunk:])
		clear(p.lines[keep:])
		p.lines = p.lines[:keep]
		if p.re != nil {
			p.rebuildContent()
			return
		}
		// Without an active filter, mirror the front trim incrementally so the
		// viewport reuses cached line widths instead of remeasuring the buffer.
		if len(p.filtered) >= logTrimChunk {
			fkeep := len(p.filtered) - logTrimChunk
			copy(p.filtered, p.filtered[logTrimChunk:])
			clear(p.filtered[fkeep:])
			p.filtered = append(p.filtered[:fkeep], s)
			p.matched = len(p.filtered)
			if !p.selecting && !p.dirty {
				p.trimmed += logTrimChunk
				p.appended = append(p.appended, s)
				if p.trimmed > len(p.vp.lines) {
					p.dirty = true
					p.trimmed = 0
					p.appended = nil
				}
			}
			return
		}
		p.rebuildContent()
		return
	}
	if p.re != nil && !p.re.MatchString(stripANSI(s)) {
		return // filtered out: nothing changed on screen
	}
	p.filtered = append(p.filtered, s)
	p.matched = len(p.filtered)
	if !p.selecting {
		p.appended = append(p.appended, s)
	}
}

// syncViewport pushes the current content into the viewport, sticking to the
// tail while following. It is a no-op while selecting, so the view stays frozen
// on the selection snapshot as new lines keep arriving.
func (p *pager) syncViewport() {
	if p.selecting {
		return
	}
	if p.dirty {
		p.pushContent()
	} else {
		if p.trimmed > 0 {
			p.vp.TrimFront(p.trimmed)
			p.trimmed = 0
		}
		if len(p.appended) > 0 {
			p.vp.AppendLines(p.appended)
			p.appended = nil
		}
	}
	p.stickToBottom()
}

// pushContent replaces the viewport's content with the filtered view.
func (p *pager) pushContent() {
	p.vp.SetContentLines(p.filtered)
	p.dirty = false
	p.trimmed = 0
	p.appended = nil
}

// --- visual selection -------------------------------------------------------

// viewLines is the slice currently shown in the viewport: the frozen snapshot
// while selecting, otherwise the live filtered lines.
func (p *pager) viewLines() []string {
	if p.selecting {
		return p.selLines
	}
	return p.filtered
}

// lineAtRow maps a viewport screen row (0-based from the top of the visible
// area) to a logical line index in the current view. It honors the soft-wrap
// state, so it reads the view as displayed and never has to reflow it.
func (p *pager) lineAtRow(row int) int {
	lines := p.viewLines()
	n := len(lines)
	if n == 0 {
		return 0
	}
	off := p.vp.YOffset()
	if !p.vp.SoftWrap {
		return clamp(off+row, 0, n-1)
	}
	_, idx, _ := p.vp.lineAtRow(max(0, off+row))
	return clamp(idx, 0, n-1)
}

// wrappedRowOf returns the wrapped-row offset of a logical line's first row in
// the current view, i.e. the YOffset that puts that line at the top.
func (p *pager) wrappedRowOf(line int) int {
	return p.vp.rowOfLine(line)
}

// beginSelect freezes the view on a snapshot. The wrap mode and scroll offset
// are left as they are, so entering selection never reflows or moves the view.
func (p *pager) beginSelect() {
	// Clone the view so lines streaming in while selecting (which keep appending
	// to p.filtered) can't mutate the frozen snapshot.
	p.selLines = slices.Clone(p.filtered)
	p.selecting = true
	p.follow = false
}

// startSelect enters visual line selection, anchored at the top visible line.
func (p *pager) startSelect() {
	if len(p.filtered) == 0 {
		return
	}
	p.beginSelect()
	p.marking = false
	p.selAnchor = p.lineAtRow(0)
	p.selCursor = p.selAnchor
	p.renderSelection()
}

// mark drops the selection anchor at the cursor; further movement extends the
// marked range from here.
func (p *pager) mark() {
	p.marking = true
	p.selAnchor = p.selCursor
	p.renderSelection()
}

// stopSelect leaves selection and restores the live view.
func (p *pager) stopSelect() {
	p.clearSelection()
	p.syncViewport()
}

func (p *pager) clearSelection() {
	p.selecting = false
	p.marking = false
	p.selLines = nil
	p.dirty = true // the viewport holds the styled snapshot; restore the live view
}

func (p *pager) moveSel(d int) { p.setSelCursor(p.selCursor + d) }
func (p *pager) setSelCursor(i int) {
	p.selCursor = clamp(i, 0, len(p.selLines)-1)
	p.renderSelection()
	p.keepCursorVisible()
}

// keepCursorVisible scrolls the viewport just enough to show the cursor line,
// used while moving/dragging. It is not called on selection start, so pressing
// to begin a selection never shifts the view.
func (p *pager) keepCursorVisible() {
	row := p.wrappedRowOf(p.selCursor)
	off, h := p.vp.YOffset(), p.vp.Height()
	switch {
	case row < off:
		p.vp.SetYOffset(row)
	case row >= off+h:
		p.vp.SetYOffset(row - h + 1)
	}
}

// selRange is the inclusive [lo, hi] line range to copy: just the cursor line
// until the anchor is marked, then the span between anchor and cursor.
func (p *pager) selRange() (int, int) {
	if !p.marking {
		return p.selCursor, p.selCursor
	}
	if p.selAnchor <= p.selCursor {
		return p.selAnchor, p.selCursor
	}
	return p.selCursor, p.selAnchor
}

func (p *pager) selCount() int { lo, hi := p.selRange(); return hi - lo + 1 }

// renderSelection redraws the frozen snapshot with the marked range highlighted.
// It does not touch the scroll offset, so the view only moves when movement calls
// keepCursorVisible. Selected lines stay full-length so the viewport owns all
// wrapping and horizontal scrolling.
func (p *pager) renderSelection() {
	lo, hi := p.selRange()
	rows := make([]string, len(p.selLines))
	for i, ln := range p.selLines {
		if i < lo || i > hi {
			rows[i] = ln
			continue
		}
		rows[i] = p.th.SelItemSel.Render(ln) // no fixed Width: avoids injected newlines
	}
	p.vp.SetStyledLines(rows)
}

// copySelection returns the marked lines as plain text (ANSI stripped).
func (p *pager) copySelection() string {
	lo, hi := p.selRange()
	rows := make([]string, 0, hi-lo+1)
	for i := lo; i <= hi && i < len(p.selLines); i++ {
		rows = append(rows, stripANSI(p.selLines[i]))
	}
	return strings.Join(rows, "\n")
}

// copyAll returns the entire buffer as plain text (ANSI stripped). It copies the
// raw line set, not the filtered view, so an active filter never hides lines from
// the clipboard.
func (p *pager) copyAll() string {
	rows := make([]string, len(p.lines))
	for i, ln := range p.lines {
		rows[i] = stripANSI(ln)
	}
	return strings.Join(rows, "\n")
}

// clear empties the buffer and the viewport, re-enabling follow so a cleared
// view tracks whatever streams back in next. The filter is left intact.
func (p *pager) clear() {
	p.lines = nil
	p.filtered = nil
	p.matched = 0
	p.follow = true
	p.dirty = true
	p.pushContent()
	p.stickToBottom()
}

// rebuildContent recomputes the filtered view from scratch, applying the active
// filter. Used when the line set or the filter changes.
func (p *pager) rebuildContent() {
	p.dirty = true
	p.trimmed = 0
	p.appended = nil
	if p.re == nil {
		// Clone so filtered doesn't alias the lines backing array; storeLine
		// appends to each independently and a front-trim reslices lines.
		p.filtered = slices.Clone(p.lines)
		p.matched = len(p.filtered)
		return
	}
	p.filtered = p.filtered[:0]
	for _, ln := range p.lines {
		if p.re.MatchString(stripANSI(ln)) {
			p.filtered = append(p.filtered, ln)
		}
	}
	p.matched = len(p.filtered)
}

func (p *pager) filterActive() bool { return p.filter.Value() != "" }

func (p *pager) clearFilter() {
	p.filtering = false
	p.filter.Blur()
	p.filter.SetValue("")
	p.re = nil
	p.searching = false
	p.search.Blur()
	p.search.SetValue("")
	p.searchRe = nil
	p.searchHits = nil
	p.searchIdx = 0
	p.relayout()
}

func (p *pager) searchActive() bool { return p.search.Value() != "" }

func (p *pager) startSearch() {
	p.searching = true
	p.search.Focus()
	p.relayout()
}

func (p *pager) stopSearch(clear bool) {
	p.searching = false
	p.search.Blur()
	if clear {
		p.search.SetValue("")
		p.searchRe = nil
		p.searchHits = nil
		p.searchIdx = 0
		p.dirty = true
		p.syncViewport()
	}
	p.relayout()
}

func (p *pager) applySearch() {
	p.searchRe = nil
	p.searchHits = nil
	p.searchIdx = 0
	if val := p.search.Value(); val != "" {
		if re, err := regexp.Compile("(?i)" + val); err == nil {
			p.searchRe = re
			for i, ln := range p.filtered {
				if re.MatchString(stripANSI(ln)) {
					p.searchHits = append(p.searchHits, i)
				}
			}
		}
	}
	p.renderSearchHighlights()
	if len(p.searchHits) > 0 {
		p.jumpToSearchHit()
	}
}

func (p *pager) nextSearchHit(delta int) {
	if len(p.searchHits) == 0 {
		return
	}
	p.searchIdx = (p.searchIdx + delta) % len(p.searchHits)
	if p.searchIdx < 0 {
		p.searchIdx += len(p.searchHits)
	}
	p.renderSearchHighlights()
	p.jumpToSearchHit()
}

func (p *pager) jumpToSearchHit() {
	if p.searchIdx < 0 || p.searchIdx >= len(p.searchHits) {
		return
	}
	p.follow = false
	line := p.searchHits[p.searchIdx]
	row := p.wrappedRowOf(line)
	p.vp.SetYOffset(row)
}

func (p *pager) renderSearchHighlights() {
	if p.selecting {
		return
	}
	if p.searchRe == nil || len(p.searchHits) == 0 {
		p.dirty = true
		p.syncViewport()
		return
	}
	hitSet := make(map[int]bool, len(p.searchHits))
	for _, idx := range p.searchHits {
		hitSet[idx] = true
	}
	curLine := p.searchHits[p.searchIdx]
	rows := make([]string, len(p.filtered))
	for i, ln := range p.filtered {
		switch {
		case i == curLine:
			rows[i] = p.th.SelItemSel.Render(ln)
		case hitSet[i]:
			rows[i] = p.th.Warn.Render(stripANSI(ln))
		default:
			rows[i] = ln
		}
	}
	p.vp.SetStyledLines(rows)
}

func (p *pager) startFilter() {
	p.filtering = true
	p.filter.Focus()
	p.relayout()
}

// stopFilter exits filter mode. If clear is true the pattern is dropped and the
// full content restored.
func (p *pager) stopFilter(clear bool) {
	p.filtering = false
	p.filter.Blur()
	if clear {
		p.filter.SetValue("")
		p.applyFilter()
	}
	p.relayout()
}

// applyFilter compiles the current pattern and rebuilds the view. An empty or
// invalid pattern leaves re nil, so everything shows while the user keeps
// typing; filterLine flags the invalid case.
func (p *pager) applyFilter() {
	p.re = nil
	if val := p.filter.Value(); val != "" {
		if re, err := regexp.Compile(val); err == nil {
			p.re = re
		}
	}
	p.rebuildContent()
	p.syncViewport()
}

// toggleWrap switches between wrapping long lines (full line visible) and
// truncating them (one row per entry, scrollable left/right).
//
// YOffset means different things per mode: wrapped rows when wrapping, logical
// lines when not. Flipping the flag alone leaves a stale offset that can point
// past the content in the new mode, which renders a blank view until the next
// scroll re-clamps it. So pin the top visible line across the switch and set a
// valid offset for it in the new mode.
func (p *pager) toggleWrap() {
	top := p.lineAtRow(0)
	p.vp.SoftWrap = !p.vp.SoftWrap
	p.vp.SetYOffset(p.wrappedRowOf(top))
	p.stickToBottom()
}

// update feeds a message to the filter input while filtering (re-applying the
// pattern on change) or to the viewport otherwise. It mutates in place and
// returns any command the child produced.
func (p *pager) update(msg tea.Msg) tea.Cmd {
	if p.filtering {
		prev := p.filter.Value()
		var cmd tea.Cmd
		p.filter, cmd = p.filter.Update(msg)
		if p.filter.Value() != prev {
			p.applyFilter()
		}
		return cmd
	}
	if p.searching {
		prev := p.search.Value()
		var cmd tea.Cmd
		p.search, cmd = p.search.Update(msg)
		if p.search.Value() != prev {
			p.applySearch()
		}
		return cmd
	}
	var cmd tea.Cmd
	p.vp, cmd = p.vp.Update(msg)
	return cmd
}

// view renders the title (with right, a caller-supplied status), any active
// filter or search row, and the viewport.
func (p pager) view(right string) string {
	title := p.th.ModalTitle.Render(p.title)
	parts := []string{spread(title, right, p.vp.Width())}
	if p.filtering || p.filterActive() {
		parts = append(parts, p.filterLine())
	}
	if p.searching || p.searchActive() {
		parts = append(parts, p.searchLine())
	}
	parts = append(parts, p.vp.View())
	return strings.Join(parts, "\n")
}

func (p pager) searchLine() string {
	var meta string
	switch {
	case p.searchRe != nil && len(p.searchHits) > 0:
		meta = p.th.Dim.Render(fmt.Sprintf("%d/%d (n/N)", p.searchIdx+1, len(p.searchHits)))
	case p.searchRe != nil:
		meta = p.th.Dim.Render("0 matches")
	case p.searchActive():
		meta = p.th.Warn.Render("invalid regex")
	}
	return spread(p.search.View(), meta, p.vp.Width())
}

// selStatus is the right-hand header label while selecting, shared by every
// pager screen. ok is false when not selecting, so callers show their own status.
func (p pager) selStatus() (string, bool) {
	if !p.selecting {
		return "", false
	}
	if p.marking {
		return p.th.HeaderVal.Render(fmt.Sprintf("● mark %d", p.selCount())), true
	}
	return p.th.HeaderVal.Render("● select"), true
}

// filterLine renders the filter input with a match count, or an error marker
// when the pattern doesn't compile.
func (p pager) filterLine() string {
	var meta string
	switch {
	case p.re != nil:
		meta = p.th.Dim.Render(fmt.Sprintf("%d/%d", p.matched, len(p.lines)))
	case p.filterActive(): // text present but it didn't compile
		meta = p.th.Warn.Render("invalid regex")
	}
	return spread(p.filter.View(), meta, p.vp.Width())
}
