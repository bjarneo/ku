package ui

import (
	"errors"
	"fmt"
	"os"

	tea "charm.land/bubbletea/v2"

	"github.com/bjarneo/ku/internal/k8s"
)

// Options configures a ku session.
type Options struct {
	Context    string
	Namespace  string
	Resource   string
	Theme      string
	Kubeconfig string // explicit kubeconfig path ("" = default lookup)
	Version    string // running version, for the background update check ("dev" = skip)
	Dev        bool   // developer scope: hide cluster admin resources and node ops
	Edit       bool   // start in edit mode; the session is read-only by default
	// Impersonate is the identity to act as, from --as/--as-group/--as-uid. The
	// zero value uses the kubeconfig identity. It is never persisted.
	Impersonate k8s.Impersonation
}

// Run starts the interactive TUI. The cluster connection and config load run in
// the background behind a splash screen (see startupCmd / adoptStartup); flags
// take precedence over the remembered context/namespace from the last session.
func Run(opts Options) error {
	saved, hasSaved := loadState()
	startupContexts, err := validateStartupKubeconfig(opts, saved, hasSaved)
	if err != nil {
		return err
	}

	// Theme precedence: --theme flag, then $KU_THEME, then the remembered choice.
	name := opts.Theme
	if name == "" {
		name = os.Getenv("KU_THEME")
	}
	if name == "" {
		name = saved.Theme
	}
	th := PickTheme(name)

	app := App{theme: th, keys: defaultKeys(), splash: true, opts: opts, saved: saved, hasSaved: hasSaved}
	app.dev = opts.Dev
	app.impersonate = opts.Impersonate
	// Safe by default: the session starts read-only unless --edit is passed. It
	// can be toggled at runtime from the command palette.
	app.readOnly = !opts.Edit
	app.spin = newSpinner(th)
	if len(startupContexts) > 0 {
		app.openStartupContextPicker(startupContexts)
	}

	// Suppress client-go klog stderr output before Bubble Tea takes over the screen.
	k8s.SilenceLogs()

	m, err := tea.NewProgram(app).Run()
	if err != nil {
		return err
	}
	// A fatal connection error is reported here rather than from a goroutine.
	if fin, ok := m.(App); ok && fin.startErr != nil {
		return fin.startErr
	}
	// A clean farewell on the normal screen once the alt-screen is torn down.
	fmt.Printf("\n  %s\n\n", goodbye(th))
	return nil
}

// validateStartupKubeconfig verifies local kubeconfig loading before starting
// Bubble Tea. When no explicit or remembered context applies and current-context
// is empty, it returns the available context names so the TUI can open the
// context picker at startup instead of failing.
func validateStartupKubeconfig(opts Options, saved savedState, hasSaved bool) ([]string, error) {
	ctxName := opts.Context
	if ctxName == "" && hasSaved {
		ctxName = saved.Context
	}
	err := k8s.ValidateKubeconfig(ctxName, opts.Kubeconfig, opts.Impersonate)
	if err == nil {
		return nil, nil
	}
	if opts.Context != "" {
		return nil, err
	}
	if ctxName != "" {
		err = k8s.ValidateKubeconfig("", opts.Kubeconfig, opts.Impersonate)
		if err == nil {
			return nil, nil
		}
	}
	var noCtx *k8s.NoCurrentContextError
	if errors.As(err, &noCtx) {
		return noCtx.Contexts, nil
	}
	return nil, err
}

// goodbye is the farewell line printed after a clean quit.
func goodbye(th Theme) string {
	return th.HeaderVal.Render("ku") + th.Dim.Render(" · see you next time · "+creatorHandle)
}
