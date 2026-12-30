package ui

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/bjarneo/ku/internal/k8s"
)

func TestTableMultiSelectToggleDeleteAndClear(t *testing.T) {
	rows := []k8s.Row{
		{Name: "api-1", Namespace: "default", Cells: []string{"api-1"}},
		{Name: "api-2", Namespace: "default", Cells: []string{"api-2"}},
		{Name: "api-3", Namespace: "default", Cells: []string{"api-3"}},
	}
	app := deleteAllTestApp(podsRes, "default", rows)

	// Press space twice to select api-1 and api-2 (cursor advances after each).
	m, _ := app.updateMainKeys(mkKey("space"))
	app = m.(App)
	m, _ = app.updateMainKeys(mkKey("space"))
	app = m.(App)
	if app.table.markedCount() != 2 {
		t.Fatalf("markedCount = %d, want 2", app.table.markedCount())
	}
	if app.table.cursor != 2 {
		t.Fatalf("cursor = %d, want 2", app.table.cursor)
	}
	if !strings.Contains(app.table.View(), "●") {
		t.Fatal("marked rows should show marker in table view")
	}
	if !strings.Contains(app.headerView(), "sel") {
		t.Fatal("header should show sel chip when rows are marked")
	}

	// Pressing x deletes only the 2 selected rows with danger confirm.
	m, _ = app.updateMainKeys(mkKey("x"))
	got := m.(App)
	if got.overlay != overlayConfirm || !got.confirm.danger {
		t.Fatalf("expected danger confirm, got overlay=%v danger=%v", got.overlay, got.confirm.danger)
	}
	if got.confirm.message != "Delete 2 selected pods?" {
		t.Fatalf("confirm message = %q", got.confirm.message)
	}
	if got.table.markedCount() != 0 {
		t.Fatalf("marks should be cleared when delete confirm opens, got %d", got.table.markedCount())
	}

	// Esc clears marks without touching filter or scope.
	m, _ = app.updateTable(mkKey("esc"))
	cleared := m.(App)
	if cleared.table.markedCount() != 0 {
		t.Fatalf("esc should clear marks, got %d", cleared.table.markedCount())
	}
}

func TestWatchLifecycleAndResyncThrottle(t *testing.T) {
	rows := []k8s.Row{{Name: "api-1", Namespace: "default", Cells: []string{"api-1"}}}
	app := deleteAllTestApp(podsRes, "default", rows)
	app.tableRefreshedAt = time.Now()

	ch := make(chan struct{}, 1)
	canceled := false
	_, cancel := context.WithCancel(context.Background())
	wrappedCancel := func() {
		canceled = true
		cancel()
	}

	m, cmd := app.Update(watchStartedMsg{session: app.watchSession, ch: ch, cancel: wrappedCancel})
	app = m.(App)
	if !app.watchActive || cmd == nil {
		t.Fatalf("watch should be active with wait cmd, active=%v cmd=%v", app.watchActive, cmd != nil)
	}

	// Tick within watchResyncInterval must not trigger a polling reload.
	m, _ = app.Update(tickMsg(time.Now().Add(2 * time.Second)))
	app = m.(App)
	if app.loading {
		t.Fatal("tick within watchResyncInterval should not trigger poll while watch is active")
	}

	// Watch event triggers immediate reload.
	m, _ = app.Update(watchEventMsg{session: app.watchSession})
	app = m.(App)
	if !app.loading {
		t.Fatal("watchEventMsg should trigger immediate reload")
	}

	// Stale watchStartedMsg must cancel immediately and not replace active watch.
	staleCanceled := false
	m, _ = app.Update(watchStartedMsg{session: app.watchSession + 99, ch: ch, cancel: func() { staleCanceled = true }})
	app = m.(App)
	if !staleCanceled {
		t.Fatal("stale watchStartedMsg must invoke cancel")
	}

	// Closing watch falls back to polling.
	m, _ = app.Update(watchEventMsg{session: app.watchSession, closed: true})
	app = m.(App)
	if app.watchActive {
		t.Fatal("watchActive should be false after watch closes")
	}

	// stopWatch cancels context on resource switch.
	app.watchCancel = wrappedCancel
	app.useResource(nodesRes)
	if !canceled {
		t.Fatal("useResource must cancel previous watch")
	}
}
