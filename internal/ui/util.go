package ui

import (
	"strconv"
	"strings"

	"charm.land/bubbles/v2/textinput"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/bjarneo/ku/internal/k8s"
)

func itoa(n int) string { return strconv.Itoa(n) }

const tabWidth = 8

// expandTabs replaces tab characters with spaces up to the next 8-column tab
// stop. Terminals draw a tab as a jump to the next stop, but width measuring
// (ansi.StringWidth) counts it as zero, so an untreated tab makes a line measure
// narrower than it renders and spill past its pane. Existing escape sequences
// are preserved; only the column count is approximate for them, which at worst
// shifts a tab stop but never causes overflow.
func expandTabs(s string) string {
	if !strings.Contains(s, "\t") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + tabWidth)
	col := 0
	for _, r := range s {
		if r == '\t' {
			n := tabWidth - col%tabWidth
			b.WriteString(strings.Repeat(" ", n))
			col += n
			continue
		}
		b.WriteRune(r)
		col++
	}
	return b.String()
}

// newFilterInput builds the "/"-prompted text input shared by the table and
// logs filters: same prompt and styling, only the placeholder differs.
func newFilterInput(placeholder string) textinput.Model {
	fi := textinput.New()
	fi.Prompt = "/"
	fi.Placeholder = placeholder
	styles := fi.Styles()
	styles.Cursor.Blink = false
	fi.SetStyles(styles)
	return fi
}

// isPrintableASCII reports whether s contains only printable single-column
// ASCII bytes (0x20..0x7e), with no ANSI escapes, control chars, or multibyte
// runes. Such strings have display width equal to len(s) and can be sliced by
// byte index directly.
func isPrintableASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] >= 0x7f {
			return false
		}
	}
	return true
}

// displayWidth returns the terminal cell width of s with a zero-allocation
// fast path for printable ASCII.
func displayWidth(s string) int {
	if isPrintableASCII(s) {
		return len(s)
	}
	return ansi.StringWidth(s)
}

// stripANSI removes ANSI escape sequences from s, returning s directly when no
// ESC byte is present.
func stripANSI(s string) string {
	if strings.IndexByte(s, 0x1b) < 0 {
		return s
	}
	return ansi.Strip(s)
}

// cutLine returns the cells of s in [left, right) with a zero-allocation fast
// path for printable ASCII.
func cutLine(s string, left, right int) string {
	if isPrintableASCII(s) {
		if left < 0 {
			left = 0
		}
		if right > len(s) {
			right = len(s)
		}
		if left >= right {
			return ""
		}
		return s[left:right]
	}
	return ansi.Cut(s, left, right)
}

// truncate shortens s to at most w display columns, adding an ellipsis when
// cut. It is display-width and ANSI aware (the same engine used everywhere else
// in the package).
func truncate(s string, w int) string {
	if w <= 0 {
		return ""
	}
	if isPrintableASCII(s) {
		if len(s) <= w {
			return s
		}
		if w == 1 {
			return "…"
		}
		return s[:w-1] + "…"
	}
	return ansi.Truncate(s, w, "…")
}

// spread lays out left and right text on one line of the given width, padding
// the gap between them (minimum one space).
func spread(left, right string, width int) string {
	if width <= 0 {
		return ""
	}
	rw := lipgloss.Width(right)
	if rw >= width {
		return ansi.Truncate(right, width, "")
	}
	if lipgloss.Width(left)+1+rw > width {
		budget := width - rw - 1
		if budget <= 0 {
			left = ""
		} else {
			left = ansi.Truncate(left, budget, "…")
		}
	}
	gap := width - lipgloss.Width(left) - lipgloss.Width(right)
	if gap < 1 {
		gap = 1
	}
	return left + strings.Repeat(" ", gap) + right
}

func clamp(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

const (
	// paneGap separates the sidebar from the active content pane.
	paneGap      = 1
	panePaddingY = 0
	panePaddingX = 1
)

// paneStyleWidth/paneStyleHeight are the values to pass to a bordered pane
// style's Width/Height. In lipgloss v2 those set the box's total size (border
// and padding included), so they are simply the outer size; the content area
// then works out to paneContentWidth/paneContentHeight. Returning outer-2 here
// (a pre-v2 habit) shrank the box and squeezed the content area, which wrapped
// full-width lines and pushed the bottom border out of view.
func paneStyleWidth(outer int) int {
	return outer
}

func paneStyleHeight(outer int) int {
	return outer
}

func paneContentWidth(outer int) int {
	return paneInnerSize(outer, 2+2*panePaddingX)
}

func paneContentHeight(outer int) int {
	return paneInnerSize(outer, 2+2*panePaddingY)
}

func paneInnerSize(outer, frame int) int {
	if n := outer - frame; n > 0 {
		return n
	}
	return 1
}

// impersonationLabel renders an impersonated identity for the header chip: the
// user name, plus a group count when groups are set. Kept short on purpose; the
// flags in full are in the `C` command preview.
func impersonationLabel(imp k8s.Impersonation) string {
	s := imp.User
	if s == "" {
		// Only reachable if an unvalidated identity gets this far; a bare "as "
		// with no name reads as a rendering bug rather than a warning.
		s = "(no user)"
	}
	if n := len(imp.Groups); n > 0 {
		s += " +" + itoa(n) + "g"
	}
	return s
}
