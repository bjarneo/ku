package ui

import (
	"os"
	"strings"
	"testing"

	"github.com/bjarneo/ku/internal/k8s"
)

func TestPagerInContextSearchKeepsSurroundingLines(t *testing.T) {
	p := newPager(PickTheme("ansi"))
	p.setSize(80, 10)
	p.SetLines([]string{
		"line 0 context",
		"line 1 ERROR boom",
		"line 2 context",
		"line 3 error again",
		"line 4 tail",
	})

	p.startSearch()
	p.search.SetValue("error")
	p.applySearch()

	if len(p.filtered) != 5 {
		t.Fatalf("search hid surrounding lines: len(filtered)=%d, want 5", len(p.filtered))
	}
	if len(p.searchHits) != 2 || p.searchHits[0] != 1 || p.searchHits[1] != 3 {
		t.Fatalf("searchHits = %v, want [1 3]", p.searchHits)
	}
	if p.searchIdx != 0 {
		t.Fatalf("searchIdx = %d, want 0", p.searchIdx)
	}

	p.nextSearchHit(1)
	if p.searchIdx != 1 {
		t.Fatalf("after next: searchIdx = %d, want 1", p.searchIdx)
	}
	p.nextSearchHit(1) // wraps around
	if p.searchIdx != 0 {
		t.Fatalf("after wrap: searchIdx = %d, want 0", p.searchIdx)
	}
	p.nextSearchHit(-1) // wraps backward
	if p.searchIdx != 1 {
		t.Fatalf("after prev: searchIdx = %d, want 1", p.searchIdx)
	}

	p.stopSearch(true)
	if p.searchActive() || len(p.searchHits) != 0 {
		t.Fatalf("stopSearch(true) did not clear search state")
	}
}

func TestFormatJSONLogLineAndToggle(t *testing.T) {
	raw := `pod/app | 2026-01-01T00:00:00Z {"level":"info","msg":"started","port":8080,"env":"prod"}`
	got := formatJSONLogLine(raw)
	if !strings.HasPrefix(got, "pod/app | 2026-01-01T00:00:00Z ") {
		t.Fatalf("prefix lost: %q", got)
	}
	for _, want := range []string{`level="info"`, `msg="started"`, `env=prod`, `port=8080`} {
		if !strings.Contains(got, want) {
			t.Fatalf("formatted JSON %q missing %q", got, want)
		}
	}

	plain := "not a json log line"
	if formatJSONLogLine(plain) != plain {
		t.Fatalf("non-JSON line should stay unchanged")
	}

	lv := newLogView(PickTheme("ansi"))
	lv.setSize(80, 10)
	lv.storeLogLine(`{"level":"warn","msg":"slow"}`)
	lv.toggleJSON()
	if !lv.jsonPretty || !strings.Contains(lv.lines[0], `level="warn"`) {
		t.Fatalf("toggleJSON on failed: pretty=%v lines=%v", lv.jsonPretty, lv.lines)
	}
	lv.toggleJSON()
	if lv.jsonPretty || !strings.Contains(lv.lines[0], `"level":"warn"`) {
		t.Fatalf("toggleJSON off failed: pretty=%v lines=%v", lv.jsonPretty, lv.lines)
	}
}

func TestExportPagerContent(t *testing.T) {
	dir := t.TempDir()
	path, err := exportPagerContent(dir, "default/api › web", "log", "line1\nline2")
	if err != nil {
		t.Fatalf("exportPagerContent: %v", err)
	}
	if !strings.HasSuffix(path, ".log") || !strings.Contains(path, "ku-default-api-web-") {
		t.Fatalf("unexpected export path: %q", path)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "line1\nline2\n" {
		t.Fatalf("exported content = %q", string(b))
	}
}

func TestKubectlLogsCommandSinceAndTail(t *testing.T) {
	app := App{
		client: &k8s.Client{ContextName: "prod"},
		logs:   logView{ns: "default", pod: "api", sinceSeconds: 900},
	}
	got := app.kubectlLogsCommand()
	if !strings.Contains(got, "--since 900s") || strings.Contains(got, "--tail") {
		t.Fatalf("kubectlLogsCommand with since = %q", got)
	}
	app.logs.sinceSeconds = 0
	app.logs.tailLines = 200
	got = app.kubectlLogsCommand()
	if !strings.Contains(got, "--tail 200") {
		t.Fatalf("kubectlLogsCommand with tail 200 = %q", got)
	}
}
