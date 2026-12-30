package ui

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

func writeMultiContextKubeconfig(t *testing.T, current string) string {
	t.Helper()
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("KUBERNETES_SERVICE_PORT", "")
	t.Setenv("KUBERNETES_MASTER", "")

	cfg := clientcmdapi.NewConfig()
	cfg.Clusters["c1"] = &clientcmdapi.Cluster{Server: "https://127.0.0.1:6443"}
	cfg.AuthInfos["u1"] = &clientcmdapi.AuthInfo{Token: "test"}
	cfg.Contexts["prod"] = &clientcmdapi.Context{Cluster: "c1", AuthInfo: "u1"}
	cfg.Contexts["dev"] = &clientcmdapi.Context{Cluster: "c1", AuthInfo: "u1"}
	cfg.CurrentContext = current

	path := filepath.Join(t.TempDir(), "config")
	if err := clientcmd.WriteToFile(*cfg, path); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestValidateStartupKubeconfig(t *testing.T) {
	t.Run("no current context returns sorted contexts", func(t *testing.T) {
		path := writeMultiContextKubeconfig(t, "")
		ctxs, err := validateStartupKubeconfig(Options{Kubeconfig: path}, savedState{}, false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := []string{"dev", "prod"}
		if !reflect.DeepEqual(ctxs, want) {
			t.Fatalf("contexts = %v, want %v", ctxs, want)
		}
	})

	t.Run("stale saved context falls back to startup context picker", func(t *testing.T) {
		path := writeMultiContextKubeconfig(t, "")
		ctxs, err := validateStartupKubeconfig(Options{Kubeconfig: path}, savedState{Context: "deleted-ctx"}, true)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := []string{"dev", "prod"}
		if !reflect.DeepEqual(ctxs, want) {
			t.Fatalf("contexts = %v, want %v", ctxs, want)
		}
	})

	t.Run("valid saved context connects directly without picker", func(t *testing.T) {
		path := writeMultiContextKubeconfig(t, "")
		ctxs, err := validateStartupKubeconfig(Options{Kubeconfig: path}, savedState{Context: "prod"}, true)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(ctxs) != 0 {
			t.Fatalf("expected no picker contexts, got %v", ctxs)
		}
	})

	t.Run("explicit invalid --context returns error", func(t *testing.T) {
		path := writeMultiContextKubeconfig(t, "")
		_, err := validateStartupKubeconfig(Options{Kubeconfig: path, Context: "missing"}, savedState{}, false)
		if err == nil || !strings.Contains(err.Error(), `context "missing" does not exist`) {
			t.Fatalf("error = %v, want missing context error", err)
		}
	})

	t.Run("empty file still returns empty kubeconfig error", func(t *testing.T) {
		t.Setenv("KUBERNETES_SERVICE_HOST", "")
		t.Setenv("KUBERNETES_SERVICE_PORT", "")
		t.Setenv("KUBERNETES_MASTER", "")
		path := filepath.Join(t.TempDir(), "empty")
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
		_, err := validateStartupKubeconfig(Options{Kubeconfig: path}, savedState{}, false)
		if err == nil || !strings.Contains(err.Error(), "kubeconfig is empty or missing") {
			t.Fatalf("error = %v, want empty kubeconfig error", err)
		}
	})
}

func TestStartupContextPickerSelectAndCancel(t *testing.T) {
	th := PickTheme("ansi")

	t.Run("select context starts connection", func(t *testing.T) {
		app := App{
			theme:  th,
			keys:   defaultKeys(),
			splash: true,
			width:  100,
			height: 30,
			spin:   newSpinner(th),
		}
		app.openStartupContextPicker([]string{"dev", "prod"})

		// Render on splash with nil client must not panic and must show picker title.
		rendered := app.render()
		if !strings.Contains(rendered, "Select context") || !strings.Contains(rendered, "prod") {
			t.Fatalf("rendered startup picker missing expected content:\n%s", rendered)
		}

		// Move down to "prod" and press enter.
		m, _ := app.Update(mkKey("down"))
		app = m.(App)
		m, cmd := app.Update(mkKey("enter"))
		app = m.(App)
		if cmd == nil {
			t.Fatal("selecting startup context did not return startup command")
		}
		if app.overlay != overlayNone {
			t.Fatalf("overlay = %v, want overlayNone", app.overlay)
		}
		if app.opts.Context != "prod" {
			t.Fatalf("opts.Context = %q, want %q", app.opts.Context, "prod")
		}
		if !app.pickedStartupContext {
			t.Fatal("pickedStartupContext should be true after selection")
		}
	})

	t.Run("esc quits cleanly", func(t *testing.T) {
		app := App{
			theme:  th,
			keys:   defaultKeys(),
			splash: true,
			width:  100,
			height: 30,
			spin:   newSpinner(th),
		}
		app.openStartupContextPicker([]string{"dev", "prod"})

		m, cmd := app.Update(mkKey("esc"))
		app = m.(App)
		if app.startErr != nil {
			t.Fatalf("unexpected startErr: %v", app.startErr)
		}
		if cmd == nil {
			t.Fatal("esc on startup context picker did not return tea.Quit")
		}
		if _, isQuit := cmd().(tea.QuitMsg); !isQuit {
			t.Fatalf("cmd() = %T, want tea.QuitMsg", cmd())
		}
	})
}
