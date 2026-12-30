package ui

import "strings"

// detailView shows a single object's YAML or describe report in a pager.
// highlighting. It inherits scroll, wrap toggle, regex filter, and whole-line
// selection/copy from the embedded pager.
type detailView struct {
	pager
	describe bool
}

func newDetailView(th Theme) detailView {
	d := detailView{pager: newPager(th)}
	d.follow = false // static content: load at the top, don't chase a tail
	return d
}

// setMessage shows plain (unhighlighted) text such as "loading…" or an error.
func (d *detailView) setMessage(title, body string) {
	d.title = title
	d.clearFilter()
	d.SetContent(body)
}

// setYAML renders highlighted YAML.
func (d *detailView) setYAML(title, yaml string) {
	d.describe = false
	d.title = title
	d.clearFilter()
	d.SetContent(highlightYAML(yaml, d.th))
}

// setDescribe renders kubectl-describe-style text with readable section styling.
func (d *detailView) setDescribe(title, text string) {
	d.describe = true
	d.title = title
	d.clearFilter()
	d.SetContent(highlightDescribe(text, d.th))
}

func highlightDescribe(text string, th Theme) string {
	lines := strings.Split(text, "\n")
	for i, ln := range lines {
		switch {
		case ln == "":
		case !strings.HasPrefix(ln, " ") && strings.HasSuffix(ln, ":"):
			lines[i] = th.HeaderVal.Render(ln)
		case !strings.HasPrefix(ln, " "):
			if idx := strings.IndexByte(ln, ':'); idx > 0 {
				lines[i] = th.HeaderKey.Render(ln[:idx+1]) + ln[idx+1:]
			}
		case strings.HasPrefix(strings.TrimSpace(ln), "Warning "):
			lines[i] = th.Warn.Render(ln)
		}
	}
	return strings.Join(lines, "\n")
}

func (d detailView) View() string {
	right, ok := d.selStatus()
	if !ok {
		right = d.th.Dim.Render(scrollPercent(d.vp.ScrollPercent()))
	}
	return d.view(right)
}

func scrollPercent(f float64) string {
	return itoa(clamp(int(f*100), 0, 100)) + "%"
}
