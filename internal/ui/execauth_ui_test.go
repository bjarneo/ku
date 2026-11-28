package ui

import (
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/bjarneo/ku/internal/k8s"
)

func TestTrimErrUnwrapsExecAuthError(t *testing.T) {
	authErr := &k8s.ExecAuthError{
		Command: "/usr/local/bin/aws",
		Detail:  "Error when retrieving token from sso: Token has expired and refresh failed",
		Hint:    "run 'aws sso login' to renew",
	}
	wrapped := &url.Error{
		Op:  "Get",
		URL: "https://very-long-cluster-endpoint.us-east-1.eks.amazonaws.com/api/v1/pods?includeObject=Metadata",
		Err: fmt.Errorf("getting credentials: %w", authErr),
	}

	got := trimErr(wrapped)
	if strings.Contains(got, "https://") {
		t.Fatalf("trimErr kept transport URL prefix ahead of auth error: %q", got)
	}
	if !strings.Contains(got, "Token has expired and refresh failed") {
		t.Fatalf("trimErr dropped plugin stderr detail: %q", got)
	}
	if !strings.Contains(got, "aws sso login") {
		t.Fatalf("trimErr dropped recovery hint: %q", got)
	}
}

func TestResourcesLoadedRecoversAfterExecAuthError(t *testing.T) {
	th := PickTheme("ansi")
	cl := &k8s.Client{}
	res := k8s.ResourceInfo{Resource: "pods", Kind: "Pod", Namespaced: true}
	app := App{
		client:  cl,
		theme:   th,
		keys:    defaultKeys(),
		res:     res,
		screen:  screenTable,
		table:   newTableView(th),
		loading: true,
		loadSeq: 1,
	}
	app.table.setSize(80, 20)

	authErr := &k8s.ExecAuthError{
		Command: "aws",
		Detail:  "Error when retrieving token from sso: Token has expired and refresh failed",
		Hint:    "run 'aws sso login' to renew",
	}
	m, _ := app.Update(resourcesLoadedMsg{client: cl, seq: 1, res: res, err: authErr})
	got := m.(App)
	if got.loading {
		t.Fatal("loading should be cleared after auth error")
	}
	if !got.statusErr || !strings.Contains(got.status, "aws sso login") {
		t.Fatalf("expected actionable auth error status, got statusErr=%v status=%q", got.statusErr, got.status)
	}

	// Next refresh succeeds once credentials are restored.
	got.loading = true
	got.loadSeq = 2
	tbl := &k8s.Table{
		Columns: []k8s.Column{{Name: "Name"}},
		Rows:    []k8s.Row{{Name: "api-0", Cells: []string{"api-0"}}},
	}
	m, _ = got.Update(resourcesLoadedMsg{client: cl, seq: 2, res: res, tbl: tbl})
	got = m.(App)
	if got.statusErr || got.status != "" {
		t.Fatalf("expected error status cleared on recovery, got statusErr=%v status=%q", got.statusErr, got.status)
	}
	if got.table.count() != 1 {
		t.Fatalf("table row count = %d, want 1", got.table.count())
	}
}

func TestStaleClientResponsesAreIgnored(t *testing.T) {
	th := PickTheme("ansi")
	cur := &k8s.Client{ContextName: "new-ctx"}
	old := &k8s.Client{ContextName: "old-ctx"}

	app := App{
		client:    cur,
		theme:     th,
		keys:      defaultKeys(),
		sel:       newSelector(th),
		overlay:   overlaySelector,
		lookupSeq: 5,
	}
	app.sel.openLoading(selNamespace, "Switch namespace", "namespace")

	// Stale namespacesMsg from old client must not populate the active selector.
	m, _ := app.Update(namespacesMsg{client: old, names: []string{"stale-ns"}})
	got := m.(App)
	if !got.sel.loading || len(got.sel.items) != 0 {
		t.Fatalf("stale namespacesMsg mutated selector: loading=%v items=%v", got.sel.loading, got.sel.items)
	}

	// Stale nodeCordonStateMsg from old client must not open a confirm modal.
	got.overlay = overlayNone
	m, _ = got.Update(nodeCordonStateMsg{client: old, name: "old-node", cordoned: false})
	got = m.(App)
	if got.overlay != overlayNone {
		t.Fatalf("stale nodeCordonStateMsg opened overlay %v", got.overlay)
	}

	// Stale clientReadyMsg with older sequence must not replace active client.
	m, _ = got.Update(clientReadyMsg{seq: 4, client: old})
	got = m.(App)
	if got.client != cur {
		t.Fatalf("stale clientReadyMsg replaced active client")
	}
}
