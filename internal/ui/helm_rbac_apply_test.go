package ui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bjarneo/ku/internal/k8s"
)

func TestHelmRBACAndApplyManifestFlows(t *testing.T) {
	app := deleteAllTestApp(podsRes, "default", []k8s.Row{{Name: "api-0", Namespace: "default", Cells: []string{"api-0"}}})
	app.detail = newDetailView(app.theme)
	app.detail.setSize(80, 20)

	t.Run("helm releases picker renders release detail", func(t *testing.T) {
		m, cmd := app.openHelmReleases()
		got := m.(App)
		if cmd == nil || got.overlay != overlaySelector || got.sel.kind != selHelm {
			t.Fatalf("expected loading helm selector, overlay=%v kind=%v", got.overlay, got.sel.kind)
		}
		m, _ = got.Update(helmReleasesMsg{
			client: got.client,
			seq:    got.lookupSeq,
			releases: []k8s.HelmRelease{
				{Name: "web", Namespace: "default", Revision: 3, Status: "deployed", Chart: "nginx", ChartVersion: "1.2.0"},
			},
		})
		got = m.(App)
		if len(got.sel.items) != 1 || !strings.Contains(got.sel.items[0].desc, "nginx-1.2.0") {
			t.Fatalf("unexpected helm selector items: %+v", got.sel.items)
		}
		m, _ = got.applySelection(selResult{accepted: true, id: "0"})
		got = m.(App)
		if got.screen != screenDetail || !strings.Contains(got.detail.copyAll(), "nginx-1.2.0") {
			t.Fatalf("selecting helm release did not open detail view")
		}
	})

	t.Run("RBAC check opens detail summary", func(t *testing.T) {
		m, cmd := app.openAccessCheck()
		got := m.(App)
		if cmd == nil {
			t.Fatal("openAccessCheck should emit checkAccessCmd")
		}
		m, _ = got.Update(accessCheckMsg{
			client: got.client,
			seq:    got.lookupSeq,
			title:  "RBAC default/api-0",
			body:   "Permissions:\n  ✓ get ALLOWED\n",
		})
		got = m.(App)
		if got.screen != screenDetail || !strings.Contains(got.detail.copyAll(), "ALLOWED") {
			t.Fatalf("accessCheckMsg did not render detail view")
		}
	})

	t.Run("apply manifest validates YAML file and opens confirm", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "cm.yaml")
		if err := os.WriteFile(path, []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: demo\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		m, _ := app.confirmApplyFile(path)
		got := m.(App)
		if got.overlay != overlayConfirm || !strings.Contains(got.confirm.message, "Apply 1 object(s)") {
			t.Fatalf("expected apply confirm, got overlay=%v msg=%q status=%q", got.overlay, got.confirm.message, got.status)
		}
	})
}
