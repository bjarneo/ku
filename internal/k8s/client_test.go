package k8s

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

func TestValidateKubeconfigEmptyConfigError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}

	err := ValidateKubeconfig("", path, Impersonation{})
	if err == nil {
		t.Fatal("ValidateKubeconfig succeeded for empty config")
	}
	if !strings.Contains(err.Error(), "kubeconfig is empty or missing") {
		t.Fatalf("error = %q, want friendly kubeconfig message", err)
	}
	if strings.Contains(err.Error(), "KUBERNETES_MASTER") {
		t.Fatalf("error = %q, should not include client-go KUBERNETES_MASTER hint", err)
	}
}

func TestValidateKubeconfigContextSelection(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("KUBERNETES_SERVICE_PORT", "")
	t.Setenv("KUBERNETES_MASTER", "")

	cfg, err := clientcmd.LoadFromFile(writeKubeconfig(t))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Contexts["other"] = cfg.Contexts["test"].DeepCopy()

	tests := []struct {
		name, current, override, wantError string
	}{
		{
			name:      "no current context",
			wantError: "kubeconfig has contexts but no current-context. Pass -context <name> or set current-context in this kubeconfig",
		},
		{name: "valid current context", current: "test"},
		{name: "valid override without a current context", override: "other"},
		{name: "missing current context target", current: "missing", wantError: "context was not found for specified context: missing"},
		{name: "invalid override", override: "missing", wantError: `context "missing" does not exist`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fixture := cfg.DeepCopy()
			fixture.CurrentContext = tt.current
			path := filepath.Join(t.TempDir(), "config")
			if err := clientcmd.WriteToFile(*fixture, path); err != nil {
				t.Fatal(err)
			}

			err := ValidateKubeconfig(tt.override, path, Impersonation{})
			if tt.wantError == "" {
				if err != nil {
					t.Fatalf("ValidateKubeconfig: %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tt.wantError) {
				t.Fatalf("error = %v, want %q", err, tt.wantError)
			}
		})
	}
}

func TestClusterNameFor(t *testing.T) {
	raw := clientcmdapi.Config{Contexts: map[string]*clientcmdapi.Context{
		"ci":     {Cluster: "ci-eks"},
		"broken": nil,
	}}
	tests := map[string]string{"ci": "ci-eks", "broken": "", "missing": ""}
	for ctx, want := range tests {
		if got := clusterNameFor(raw, ctx); got != want {
			t.Errorf("clusterNameFor(%q) = %q; want %q", ctx, got, want)
		}
	}
}
