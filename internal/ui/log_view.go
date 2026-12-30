package ui

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/bjarneo/ku/internal/k8s"
)

// logView streams a pod container's logs into a pager. The pager's follow flag
// controls whether arriving lines auto-scroll to the bottom.
type logView struct {
	pager

	ns                string
	pod               string
	cont              string
	deploy            string
	workloadKind      string
	targets           []k8s.LogTarget
	mode              k8s.LogMode
	timestamps        bool
	jsonPretty        bool
	tailLines         int64
	sinceSeconds      int64
	rawLines          []string
	previousAvailable bool

	session int
	streams int
	cancel  context.CancelFunc
	ch      chan logEvent
	done    <-chan struct{}
}

func newLogView(th Theme) logView {
	return logView{pager: newPager(th), tailLines: logTailLines}
}

func (l *logView) effectiveTail() int64 {
	if l.tailLines > 0 {
		return l.tailLines
	}
	return logTailLines
}

func (l *logView) storeLogLine(raw string) {
	l.rawLines = append(l.rawLines, raw)
	if len(l.rawLines) > maxLogLines {
		keep := len(l.rawLines) - logTrimChunk
		copy(l.rawLines, l.rawLines[logTrimChunk:])
		clear(l.rawLines[keep:])
		l.rawLines = l.rawLines[:keep]
	}
	if l.jsonPretty {
		l.storeLine(formatJSONLogLine(raw))
		return
	}
	l.storeLine(raw)
}

func (l *logView) toggleJSON() {
	l.jsonPretty = !l.jsonPretty
	lines := make([]string, len(l.rawLines))
	for i, raw := range l.rawLines {
		if l.jsonPretty {
			lines[i] = expandTabs(formatJSONLogLine(raw))
		} else {
			lines[i] = expandTabs(raw)
		}
	}
	l.lines = lines
	l.rebuildContent()
	l.syncViewport()
}

func (l *logView) clearLogs() {
	l.rawLines = nil
	l.clear()
}

// formatJSONLogLine formats a JSON object log line into readable key=value
// output, preserving any pod/container or timestamp prefix before the JSON object.
func formatJSONLogLine(line string) string {
	idx := strings.IndexByte(line, '{')
	if idx < 0 {
		return line
	}
	prefix := line[:idx]
	payload := strings.TrimSpace(line[idx:])
	if !strings.HasSuffix(payload, "}") {
		return line
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(payload), &obj); err != nil || len(obj) == 0 {
		return line
	}
	priority := []string{"time", "ts", "timestamp", "level", "lvl", "severity", "msg", "message", "error", "err"}
	seen := make(map[string]bool, len(priority))
	var parts []string
	appendField := func(k string) {
		v, ok := obj[k]
		if !ok {
			return
		}
		seen[k] = true
		switch x := v.(type) {
		case string:
			if k == "msg" || k == "message" || k == "level" || k == "lvl" || k == "severity" || k == "time" || k == "ts" || k == "timestamp" {
				parts = append(parts, fmt.Sprintf("%s=%q", k, x))
			} else {
				parts = append(parts, fmt.Sprintf("%s=%s", k, x))
			}
		case map[string]any, []any:
			b, err := json.Marshal(x)
			if err == nil {
				parts = append(parts, fmt.Sprintf("%s=%s", k, string(b)))
			}
		default:
			parts = append(parts, fmt.Sprintf("%s=%v", k, x))
		}
	}
	for _, k := range priority {
		appendField(k)
	}
	var rest []string
	for k := range obj {
		if !seen[k] {
			rest = append(rest, k)
		}
	}
	sort.Strings(rest)
	for _, k := range rest {
		appendField(k)
	}
	return prefix + strings.Join(parts, " ")
}

func (l *logView) stop() {
	if l.cancel != nil {
		l.cancel()
		l.cancel = nil
	}
}

func (l logView) isPrevious() bool {
	return l.mode == k8s.LogPrevious
}

func (l logView) View() string {
	right, ok := l.selStatus()
	if !ok {
		mode := "wrap"
		if !l.vp.SoftWrap {
			mode = "nowrap"
		}
		if l.timestamps {
			mode = "ts · " + mode
		}
		if l.jsonPretty {
			mode = "json · " + mode
		}
		if l.sinceSeconds > 0 {
			mode = fmt.Sprintf("since %ds · %s", l.sinceSeconds, mode)
		} else if l.tailLines > 0 && l.tailLines != logTailLines {
			mode = fmt.Sprintf("tail %d · %s", l.tailLines, mode)
		}
		state, style := "following", l.th.Good
		switch {
		case l.isPrevious():
			state, style = "static", l.th.Dim
		case !l.follow:
			state, style = "paused", l.th.Warn
		}
		right = l.th.Dim.Render(mode) + "  " + style.Render("● "+state)
	}
	return l.view(right)
}

// streamLogs opens the log stream and feeds lines onto ch until the context is
// canceled or the stream ends. It sends a done event unless cancellation already
// made that event irrelevant.
func streamLogs(ctx context.Context, cl *k8s.Client, ns, pod, cont, prefix string, opts k8s.LogOptions, session int, ch chan logEvent) {
	defer func() {
		sendLogEvent(ctx, ch, logEvent{session: session, done: true})
	}()

	rc, err := cl.LogStreamWithOptions(ctx, ns, pod, cont, opts)
	if err != nil {
		sendLogEvent(ctx, ch, logEvent{session: session, err: err})
		return
	}
	defer rc.Close()

	// A bufio.Reader (not Scanner) keeps lines intact at any length: ReadString
	// grows past the 64KB read buffer until it hits the newline, where a Scanner
	// would error out and drop the line once it crossed its token cap.
	br := bufio.NewReaderSize(rc, 64*1024)
	for {
		line, err := br.ReadString('\n')
		if len(line) > 0 {
			line = strings.TrimRight(line, "\r\n")
			if prefix != "" {
				line = prefix + " | " + line
			}
			select {
			case <-ctx.Done():
				return
			case ch <- logEvent{session: session, line: line}:
			}
		}
		if err != nil {
			if err != io.EOF && ctx.Err() == nil {
				sendLogEvent(ctx, ch, logEvent{session: session, err: err})
			}
			return
		}
	}
}

func sendLogEvent(ctx context.Context, ch chan<- logEvent, ev logEvent) {
	select {
	case ch <- ev:
	case <-ctx.Done():
	}
}

func waitForLog(ch <-chan logEvent, done <-chan struct{}, session int) tea.Cmd {
	return func() tea.Msg {
		select {
		case ev := <-ch:
			return ev
		case <-done:
			return logEvent{session: session, done: true}
		}
	}
}
