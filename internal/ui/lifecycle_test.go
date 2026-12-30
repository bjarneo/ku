package ui

import (
	"strings"
	"testing"

	"github.com/bjarneo/ku/internal/k8s"
)

func TestLifecycleActionsOpenConfirmsAndRevisionPicker(t *testing.T) {
	depRes := k8s.ResourceInfo{Group: "apps", Resource: "deployments", Kind: "Deployment", Namespaced: true}
	cjRes := k8s.ResourceInfo{Group: "batch", Resource: "cronjobs", Kind: "CronJob", Namespaced: true}

	t.Run("force delete opens danger confirm", func(t *testing.T) {
		app := deleteAllTestApp(podsRes, "default", []k8s.Row{{Name: "api-1", Namespace: "default", Cells: []string{"api-1"}}})
		m, _ := app.openForceDelete()
		got := m.(App)
		if got.overlay != overlayConfirm || !got.confirm.danger || !strings.Contains(got.confirm.message, "grace=0") {
			t.Fatalf("unexpected force delete confirm: overlay=%v danger=%v msg=%q", got.overlay, got.confirm.danger, got.confirm.message)
		}
	})

	t.Run("evict pod opens confirm", func(t *testing.T) {
		app := deleteAllTestApp(podsRes, "default", []k8s.Row{{Name: "api-1", Namespace: "default", Cells: []string{"api-1"}}})
		m, _ := app.openEvictPod()
		got := m.(App)
		if got.overlay != overlayConfirm || !strings.Contains(got.confirm.message, "Evict default/api-1") {
			t.Fatalf("unexpected evict confirm: overlay=%v msg=%q", got.overlay, got.confirm.message)
		}
	})

	t.Run("cronjob suspend opens confirm", func(t *testing.T) {
		app := deleteAllTestApp(cjRes, "default", []k8s.Row{{Name: "nightly", Namespace: "default", Cells: []string{"nightly"}}})
		m, _ := app.openToggleSuspend()
		got := m.(App)
		if got.overlay != overlayConfirm || !strings.Contains(got.confirm.message, "default/nightly") {
			t.Fatalf("unexpected suspend confirm: overlay=%v msg=%q", got.overlay, got.confirm.message)
		}
	})

	t.Run("deployment pause and rollback revision flow", func(t *testing.T) {
		app := deleteAllTestApp(depRes, "default", []k8s.Row{{Name: "api", Namespace: "default", Cells: []string{"api"}}})
		m, _ := app.openTogglePause()
		if got := m.(App); got.overlay != overlayConfirm || !strings.Contains(got.confirm.message, "default/api") {
			t.Fatalf("unexpected pause confirm: overlay=%v msg=%q", got.overlay, got.confirm.message)
		}

		m, cmd := app.openRolloutHistory()
		app = m.(App)
		if cmd == nil {
			t.Fatal("openRolloutHistory should emit revisionsCmd")
		}
		m, _ = app.Update(revisionsMsg{
			client: app.client,
			seq:    app.lookupSeq,
			ns:     "default",
			name:   "api",
			revisions: []k8s.RolloutRevision{
				{Revision: 2, Images: "api:v2", Age: "2m", Current: true},
				{Revision: 1, Images: "api:v1", Age: "10m", ChangeCause: "init"},
			},
		})
		app = m.(App)
		if app.overlay != overlaySelector || app.sel.kind != selRevision || len(app.sel.items) != 2 {
			t.Fatalf("expected revision selector with 2 items, got overlay=%v kind=%v items=%d", app.overlay, app.sel.kind, len(app.sel.items))
		}
		m, _ = app.applySelection(selResult{accepted: true, id: "1"})
		got := m.(App)
		if got.overlay != overlayConfirm || !strings.Contains(got.confirm.message, "revision 1") {
			t.Fatalf("expected rollback confirm for rev 1, got overlay=%v msg=%q", got.overlay, got.confirm.message)
		}
	})
}
