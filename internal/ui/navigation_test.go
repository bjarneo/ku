package ui

import (
	"strings"
	"testing"

	"github.com/bjarneo/ku/internal/k8s"
)

func TestLabelSelectorFilterOnAnyResource(t *testing.T) {
	depRes := k8s.ResourceInfo{Group: "apps", Resource: "deployments", Kind: "Deployment", Namespaced: true}
	app := deleteAllTestApp(depRes, "default", []k8s.Row{{Name: "api", Namespace: "default", Cells: []string{"api"}}})

	m, _ := app.updateTable(mkKey("F"))
	app = m.(App)
	if app.overlay != overlaySelector || app.sel.kind != selLabelFilter {
		t.Fatalf("F should open selLabelFilter, got overlay=%v kind=%v", app.overlay, app.sel.kind)
	}

	m, cmd := app.applySelection(selResult{accepted: true, value: "app=api,tier=web"})
	app = m.(App)
	if cmd == nil {
		t.Fatal("applying label selector should trigger reload")
	}
	if app.scopeLabelSelector() != "app=api,tier=web" {
		t.Fatalf("scopeLabelSelector() = %q", app.scopeLabelSelector())
	}
	if !strings.Contains(app.kubectlGetTableCommand(), "-l app=api,tier=web") {
		t.Fatalf("kubectl command missing -l flag: %q", app.kubectlGetTableCommand())
	}
	if !strings.Contains(app.headerView(), "label") {
		t.Fatalf("header missing label chip")
	}
}

func TestNavHistoryPushAndPop(t *testing.T) {
	app := deleteAllTestApp(podsRes, "prod", []k8s.Row{{Name: "api-1", Namespace: "prod", Cells: []string{"api-1"}}})
	m, _ := app.switchResource(nodesRes)
	app = m.(App)
	if app.res.Resource != "nodes" || len(app.navHistory) != 1 {
		t.Fatalf("after switchResource: res=%q history=%d", app.res.Resource, len(app.navHistory))
	}

	m, _ = app.updateTable(mkKey("backspace"))
	app = m.(App)
	if app.res.Resource != "pods" || app.namespace != "prod" || app.pendingSelect.name != "api-1" {
		t.Fatalf("popNavHistory did not restore pods/prod/api-1: res=%q ns=%q pending=%+v", app.res.Resource, app.namespace, app.pendingSelect)
	}
}

func TestPinnedNamespacesAndQuickJump(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())

	app := deleteAllTestApp(podsRes, "kube-system", []k8s.Row{{Name: "coredns", Namespace: "kube-system", Cells: []string{"coredns"}}})
	m, _ := app.togglePinNamespace()
	app = m.(App)
	if !app.isPinnedNS("kube-system") {
		t.Fatal("kube-system should be pinned")
	}

	// Switch to all namespaces with 0.
	m, _ = app.updateTable(mkKey("0"))
	app = m.(App)
	if app.namespace != "" {
		t.Fatalf("key 0 should switch to all namespaces, got %q", app.namespace)
	}

	// Jump back to pinned namespace 1 with key 1.
	m, _ = app.updateTable(mkKey("1"))
	app = m.(App)
	if app.namespace != "kube-system" {
		t.Fatalf("key 1 should jump to kube-system, got %q", app.namespace)
	}

	// Unpin toggles off.
	m, _ = app.togglePinNamespace()
	app = m.(App)
	if app.isPinnedNS("kube-system") {
		t.Fatal("second toggle should unpin kube-system")
	}
}
