package ui

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/bjarneo/ku/internal/k8s"
)

func deleteAllTestApp(res k8s.ResourceInfo, ns string, rows []k8s.Row) App {
	th := PickTheme("ansi")
	app := App{
		theme:     th,
		keys:      defaultKeys(),
		width:     120,
		height:    30,
		screen:    screenTable,
		focus:     focusMain,
		client:    &k8s.Client{},
		res:       res,
		namespace: ns,
		readOnly:  false,
	}
	app.table = newTableView(th)
	app.sel = newSelector(th)
	app.relayout()
	app.table.setData(&k8s.Table{
		Columns: []k8s.Column{{Name: "NAME"}},
		Rows:    rows,
	})
	return app
}

func TestOpenDeleteAllConfirmAndGuards(t *testing.T) {
	rows := []k8s.Row{
		{Name: "api-1", Namespace: "default", Cells: []string{"api-1"}},
		{Name: "api-2", Namespace: "default", Cells: []string{"api-2"}},
		{Name: "worker-1", Namespace: "default", Cells: []string{"worker-1"}},
	}

	t.Run("unfiltered namespaced table", func(t *testing.T) {
		app := deleteAllTestApp(podsRes, "default", rows)
		m, _ := app.updateMainKeys(mkKey("X"))
		got := m.(App)
		if got.overlay != overlayConfirm || !got.confirm.danger {
			t.Fatalf("expected danger confirm overlay, got overlay=%v danger=%v", got.overlay, got.confirm.danger)
		}
		if got.confirm.title != "Delete pods" {
			t.Fatalf("title = %q, want %q", got.confirm.title, "Delete pods")
		}
		if got.confirm.message != "Delete all 3 pods in default?" {
			t.Fatalf("message = %q", got.confirm.message)
		}
	})

	t.Run("all namespaces scope", func(t *testing.T) {
		app := deleteAllTestApp(podsRes, "", rows)
		m, _ := app.openDeleteAll()
		got := m.(App)
		if got.confirm.message != "Delete all 3 pods across all namespaces?" {
			t.Fatalf("message = %q", got.confirm.message)
		}
	})

	t.Run("filtered table only counts visible rows", func(t *testing.T) {
		app := deleteAllTestApp(podsRes, "default", rows)
		app.table.filter.SetValue("api")
		app.table.rebuild()
		m, _ := app.openDeleteAll()
		got := m.(App)
		if got.confirm.message != "Delete 2 filtered pods in default?" {
			t.Fatalf("message = %q", got.confirm.message)
		}
	})

	t.Run("cluster-scoped resource omits namespace", func(t *testing.T) {
		nodeRows := []k8s.Row{
			{Name: "node-a", Cells: []string{"node-a"}},
			{Name: "node-b", Cells: []string{"node-b"}},
		}
		app := deleteAllTestApp(nodesRes, "default", nodeRows)
		m, _ := app.openDeleteAll()
		got := m.(App)
		if got.confirm.message != "Delete all 2 nodes?" {
			t.Fatalf("message = %q", got.confirm.message)
		}
	})

	t.Run("empty table is a no-op", func(t *testing.T) {
		app := deleteAllTestApp(podsRes, "default", nil)
		m, cmd := app.openDeleteAll()
		got := m.(App)
		if got.overlay != overlayNone || cmd != nil {
			t.Fatalf("empty table should not open confirm: overlay=%v cmd=%v", got.overlay, cmd != nil)
		}
	})

	t.Run("cockpit screen is guarded", func(t *testing.T) {
		app := deleteAllTestApp(podsRes, "default", rows)
		app.screen = screenCockpit
		m, cmd := app.openDeleteAll()
		got := m.(App)
		if got.overlay != overlayNone || cmd != nil {
			t.Fatalf("cockpit screen should not open confirm: overlay=%v cmd=%v", got.overlay, cmd != nil)
		}
	})

	t.Run("hints show X only in edit mode", func(t *testing.T) {
		editApp := deleteAllTestApp(podsRes, "default", rows)
		found := false
		for _, h := range editApp.hints() {
			if h.key == "X" && h.desc == "del all" {
				found = true
			}
		}
		if !found {
			t.Fatalf("edit mode hints missing X del all: %+v", editApp.hints())
		}

		roApp := deleteAllTestApp(podsRes, "default", rows)
		roApp.readOnly = true
		for _, h := range roApp.hints() {
			if h.key == "X" {
				t.Fatalf("read-only hints must not show X: %+v", roApp.hints())
			}
		}
	})
}

func TestRunBulkDelete(t *testing.T) {
	rows := []k8s.Row{
		{Name: "api-1", Namespace: "default"},
		{Name: "api-2", Namespace: "default"},
		{Name: "api-3", Namespace: "other"},
	}

	t.Run("all succeed", func(t *testing.T) {
		var deleted []string
		msg := runBulkDelete(podsRes, rows, func(_ context.Context, _ k8s.ResourceInfo, ns, name string) error {
			deleted = append(deleted, ns+"/"+name)
			return nil
		})
		want := []string{"default/api-1", "default/api-2", "other/api-3"}
		if !reflect.DeepEqual(deleted, want) {
			t.Fatalf("deleted = %v, want %v", deleted, want)
		}
		if msg.err != nil || !msg.reload || msg.text != "deleted 3 pods" {
			t.Fatalf("msg = %+v", msg)
		}
	})

	t.Run("partial failure continues remaining rows", func(t *testing.T) {
		var deleted []string
		msg := runBulkDelete(podsRes, rows, func(_ context.Context, _ k8s.ResourceInfo, ns, name string) error {
			deleted = append(deleted, ns+"/"+name)
			if name == "api-2" {
				return errors.New("forbidden")
			}
			return nil
		})
		if len(deleted) != 3 {
			t.Fatalf("partial failure stopped early: %v", deleted)
		}
		if msg.err == nil || !strings.Contains(msg.err.Error(), "deleted 2 pods, 1 failed") || !strings.Contains(msg.err.Error(), "forbidden") {
			t.Fatalf("msg = %+v", msg)
		}
	})

	t.Run("all fail returns last error", func(t *testing.T) {
		msg := runBulkDelete(podsRes, rows, func(_ context.Context, _ k8s.ResourceInfo, _, _ string) error {
			return errors.New("api unreachable")
		})
		if msg.err == nil || msg.err.Error() != "api unreachable" {
			t.Fatalf("msg = %+v", msg)
		}
	})
}
