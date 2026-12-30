package ui

import (
	"strings"
	"testing"

	"github.com/bjarneo/ku/internal/k8s"
)

func TestDebugPodAndCopyFlows(t *testing.T) {
	app := deleteAllTestApp(podsRes, "default", []k8s.Row{{Name: "api-0", Namespace: "default", Cells: []string{"api-0"}}})

	t.Run("debug pod opens image picker and dispatches attach cmd", func(t *testing.T) {
		m, _ := app.openDebugPod()
		got := m.(App)
		if got.overlay != overlaySelector || got.sel.kind != selDebugImage || len(got.sel.items) < 4 {
			t.Fatalf("expected selDebugImage picker, got overlay=%v kind=%v items=%d", got.overlay, got.sel.kind, len(got.sel.items))
		}
		m, cmd := got.applySelection(selResult{accepted: true, id: "nicolaka/netshoot"})
		got = m.(App)
		if cmd == nil || !strings.Contains(got.status, "nicolaka/netshoot") {
			t.Fatalf("expected attach command and status, cmd=%v status=%q", cmd != nil, got.status)
		}
	})

	t.Run("copy from pod validates args and dispatches command", func(t *testing.T) {
		m, _ := app.openCopyFromPod()
		got := m.(App)
		if got.overlay != overlaySelector || got.sel.kind != selCopyFrom {
			t.Fatalf("expected selCopyFrom, got overlay=%v kind=%v", got.overlay, got.sel.kind)
		}
		m, cmd := got.applySelection(selResult{accepted: true, value: "/var/log/app.log ./app.log"})
		got = m.(App)
		if cmd == nil || !strings.Contains(got.status, "/var/log/app.log") {
			t.Fatalf("expected copyFromPodCmd, cmd=%v status=%q", cmd != nil, got.status)
		}
	})

	t.Run("copy to pod requires both local and remote paths", func(t *testing.T) {
		m, _ := app.openCopyToPod()
		got := m.(App)
		m, cmd := got.applySelection(selResult{accepted: true, value: "./only-one"})
		got = m.(App)
		if cmd != nil || !got.statusErr {
			t.Fatalf("missing remote dir should report error, cmd=%v statusErr=%v", cmd != nil, got.statusErr)
		}
		m, cmd = got.applySelection(selResult{accepted: true, value: "./a.txt /tmp"})
		got = m.(App)
		if cmd == nil || !strings.Contains(got.status, "/tmp") {
			t.Fatalf("expected copyToPodCmd, cmd=%v status=%q", cmd != nil, got.status)
		}
	})
}
