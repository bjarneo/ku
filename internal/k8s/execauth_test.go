package k8s

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

func captureProcessStderr(t *testing.T, fn func()) string {
	t.Helper()
	orig := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	done := make(chan string, 1)
	go func() {
		var buf bytes.Buffer
		_, _ = io.Copy(&buf, r)
		done <- buf.String()
	}()
	defer func() {
		os.Stderr = orig
	}()
	fn()
	_ = w.Close()
	os.Stderr = orig
	out := <-done
	_ = r.Close()
	return out
}

func writeExecKubeconfig(t *testing.T, serverURL string, caPEM []byte, cmd string, args []string, interactive clientcmdapi.ExecInteractiveMode) string {
	t.Helper()
	if interactive == "" {
		interactive = clientcmdapi.IfAvailableExecInteractiveMode
	}
	var argsYAML strings.Builder
	for _, a := range args {
		fmt.Fprintf(&argsYAML, "        - %q\n", a)
	}
	caB64 := base64.StdEncoding.EncodeToString(caPEM)
	content := fmt.Sprintf(`apiVersion: v1
kind: Config
current-context: test
clusters:
- name: test-cluster
  cluster:
    server: %s
    certificate-authority-data: %s
contexts:
- name: test
  context:
    cluster: test-cluster
    user: test-user
users:
- name: test-user
  user:
    exec:
      apiVersion: client.authentication.k8s.io/v1
      interactiveMode: %s
      command: %q
      args:
%s`, serverURL, caB64, interactive, cmd, argsYAML.String())

	path := filepath.Join(t.TempDir(), "kubeconfig")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func newMockK8sServer(t *testing.T, expectedToken func(string) bool) (*httptest.Server, []byte) {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api", func(w http.ResponseWriter, r *http.Request) {
		if !checkAuthHeader(r, expectedToken) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"kind":"APIVersions","versions":["v1"]}`))
	})
	mux.HandleFunc("/apis", func(w http.ResponseWriter, r *http.Request) {
		if !checkAuthHeader(r, expectedToken) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"kind":"APIGroupList","apiVersion":"v1","groups":[]}`))
	})
	mux.HandleFunc("/api/v1", func(w http.ResponseWriter, r *http.Request) {
		if !checkAuthHeader(r, expectedToken) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"kind":"APIResourceList","groupVersion":"v1","resources":[{"name":"pods","singularName":"pod","namespaced":true,"kind":"Pod","verbs":["list","get"],"shortNames":["po"]}]}`))
	})
	mux.HandleFunc("/api/v1/pods", func(w http.ResponseWriter, r *http.Request) {
		if !checkAuthHeader(r, expectedToken) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		tbl := metav1.Table{
			TypeMeta: metav1.TypeMeta{APIVersion: "meta.k8s.io/v1", Kind: "Table"},
			ColumnDefinitions: []metav1.TableColumnDefinition{
				{Name: "Name"},
				{Name: "Status"},
			},
			Rows: []metav1.TableRow{
				{Cells: []any{"api-0", "Running"}},
			},
		}
		_ = json.NewEncoder(w).Encode(tbl)
	})
	srv := httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	return srv, caPEM
}

func checkAuthHeader(r *http.Request, ok func(string) bool) bool {
	if ok == nil {
		return true
	}
	tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	return ok(tok)
}

func writeSimulatedAuthPlugin(t *testing.T, stateFile string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell exec credential script test requires POSIX /bin/sh")
	}
	script := filepath.Join(t.TempDir(), "aws")
	body := fmt.Sprintf(`#!/bin/sh
mode=$(cat %q)
case "$mode" in
  fail)
    echo "Error when retrieving token from sso: Token has expired and refresh failed" >&2
    exit 255
    ;;
  ok:*)
    rest=${mode#ok:}
    tok=${rest%%|*}
    exp=${rest#*|}
    printf '{"apiVersion":"client.authentication.k8s.io/v1","kind":"ExecCredential","status":{"token":"%%s","expirationTimestamp":"%%s"}}\n' "$tok" "$exp"
    ;;
  *)
    echo "unknown mode: $mode" >&2
    exit 1
    ;;
esac
`, stateFile)
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return script
}

func TestExecAuthStartupFailureNoStderrLeak(t *testing.T) {
	srv, caPEM := newMockK8sServer(t, func(tok string) bool { return tok != "" })
	stateFile := filepath.Join(t.TempDir(), "state")
	if err := os.WriteFile(stateFile, []byte("fail"), 0o600); err != nil {
		t.Fatal(err)
	}
	plugin := writeSimulatedAuthPlugin(t, stateFile)
	kc := writeExecKubeconfig(t, srv.URL, caPEM, plugin, []string{"eks", "get-token"}, "")

	var clientErr error
	leaked := captureProcessStderr(t, func() {
		_, clientErr = NewClient("", kc, Impersonation{})
	})

	if leaked != "" {
		t.Fatalf("exec credential plugin leaked raw stderr to terminal: %q", leaked)
	}
	if clientErr == nil {
		t.Fatal("expected NewClient to fail when exec plugin fails")
	}
	var authErr *ExecAuthError
	if !errors.As(clientErr, &authErr) {
		t.Fatalf("expected ExecAuthError, got %T: %v", clientErr, clientErr)
	}
	msg := FormatError(clientErr)
	if !strings.Contains(msg, "Token has expired and refresh failed") {
		t.Fatalf("error missing plugin stderr detail: %q", msg)
	}
	if !strings.Contains(msg, "aws sso login") {
		t.Fatalf("error missing AWS SSO recovery hint: %q", msg)
	}
}

func TestExecAuthRenewalFailureRepeatedAndRecovery(t *testing.T) {
	var validToken atomic.Value
	validToken.Store("tok-1")
	srv, caPEM := newMockK8sServer(t, func(tok string) bool {
		return tok == validToken.Load().(string)
	})

	stateFile := filepath.Join(t.TempDir(), "state")
	expSoon := time.Now().UTC().Add(150 * time.Millisecond).Format(time.RFC3339Nano)
	if err := os.WriteFile(stateFile, []byte("ok:tok-1|"+expSoon), 0o600); err != nil {
		t.Fatal(err)
	}
	plugin := writeSimulatedAuthPlugin(t, stateFile)
	kc := writeExecKubeconfig(t, srv.URL, caPEM, plugin, []string{"eks", "get-token"}, "")

	var cl *Client
	var err error
	leaked := captureProcessStderr(t, func() {
		cl, err = NewClient("", kc, Impersonation{})
	})
	if leaked != "" {
		t.Fatalf("startup leaked stderr: %q", leaked)
	}
	if err != nil {
		t.Fatalf("initial NewClient failed: %v", err)
	}

	podsRes, ok := cl.Registry().Resolve("pods")
	if !ok {
		t.Fatal("pods resource missing from registry")
	}

	// Initial table listing succeeds with cached token.
	ctx := context.Background()
	tbl, err := cl.ListTable(ctx, podsRes, "", "")
	if err != nil || len(tbl.Rows) != 1 || tbl.Rows[0].Name != "api-0" {
		t.Fatalf("initial ListTable = (%+v, %v), want 1 row api-0", tbl, err)
	}

	// Wait for token expiry and switch the plugin to fail like expired AWS SSO.
	time.Sleep(200 * time.Millisecond)
	if err := os.WriteFile(stateFile, []byte("fail"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Simulate repeated table refreshes while credentials are expired.
	leaked = captureProcessStderr(t, func() {
		for i := range 3 {
			_, listErr := cl.ListTable(ctx, podsRes, "", "")
			if listErr == nil {
				t.Fatalf("refresh %d unexpectedly succeeded with expired SSO", i)
			}
			var authErr *ExecAuthError
			if !errors.As(listErr, &authErr) {
				t.Fatalf("refresh %d expected ExecAuthError, got %T: %v", i, listErr, listErr)
			}
			if !strings.Contains(FormatError(listErr), "aws sso login") {
				t.Fatalf("refresh %d missing recovery hint: %q", i, FormatError(listErr))
			}
		}
	})
	if leaked != "" {
		t.Fatalf("repeated renewal failures leaked raw stderr: %q", leaked)
	}

	// Restore credentials and verify refresh recovers cleanly.
	validToken.Store("tok-2")
	expLater := time.Now().UTC().Add(10 * time.Minute).Format(time.RFC3339Nano)
	if err := os.WriteFile(stateFile, []byte("ok:tok-2|"+expLater), 0o600); err != nil {
		t.Fatal(err)
	}

	leaked = captureProcessStderr(t, func() {
		tbl, err = cl.ListTable(ctx, podsRes, "", "")
	})
	if leaked != "" {
		t.Fatalf("recovery leaked stderr: %q", leaked)
	}
	if err != nil {
		t.Fatalf("ListTable after credential restoration failed: %v", err)
	}
	if len(tbl.Rows) != 1 || tbl.Rows[0].Name != "api-0" {
		t.Fatalf("ListTable after recovery returned unexpected rows: %+v", tbl.Rows)
	}
}

func TestExecAuth401ForcesRotation(t *testing.T) {
	var validToken atomic.Value
	validToken.Store("tok-fresh")
	srv, caPEM := newMockK8sServer(t, func(tok string) bool {
		return tok == validToken.Load().(string)
	})

	stateFile := filepath.Join(t.TempDir(), "state")
	expLater := time.Now().UTC().Add(10 * time.Minute).Format(time.RFC3339Nano)
	// Start with a valid token for discovery.
	if err := os.WriteFile(stateFile, []byte("ok:tok-fresh|"+expLater), 0o600); err != nil {
		t.Fatal(err)
	}
	plugin := writeSimulatedAuthPlugin(t, stateFile)
	kc := writeExecKubeconfig(t, srv.URL, caPEM, plugin, nil, "")

	cl, err := NewClient("", kc, Impersonation{})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	// Rotate server-side requirement and update plugin output before token expires.
	validToken.Store("tok-rotated")
	if err := os.WriteFile(stateFile, []byte("ok:tok-rotated|"+expLater), 0o600); err != nil {
		t.Fatal(err)
	}

	podsRes, _ := cl.Registry().Resolve("pods")
	// First call gets 401 and triggers credential rotation.
	if _, err := cl.ListTable(context.Background(), podsRes, "", ""); err == nil {
		t.Fatal("expected first call with revoked token to fail with 401")
	}
	// Next call uses the rotated token and succeeds.
	tbl, err := cl.ListTable(context.Background(), podsRes, "", "")
	if err != nil || len(tbl.Rows) != 1 {
		t.Fatalf("ListTable after 401 rotation = (%+v, %v), want 1 row", tbl, err)
	}
}

func TestExecAuthAlwaysInteractiveRejected(t *testing.T) {
	srv, caPEM := newMockK8sServer(t, nil)
	kc := writeExecKubeconfig(t, srv.URL, caPEM, "/bin/true", nil, clientcmdapi.AlwaysExecInteractiveMode)

	_, err := NewClient("", kc, Impersonation{})
	if err == nil {
		t.Fatal("expected Always interactive exec plugin to be rejected")
	}
	var authErr *ExecAuthError
	if !errors.As(err, &authErr) {
		t.Fatalf("expected ExecAuthError, got %T: %v", err, err)
	}
	if !strings.Contains(authErr.Error(), "interactive") {
		t.Fatalf("unexpected error: %q", authErr.Error())
	}
}

func TestExecAuthClientCert(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell exec credential script test requires POSIX /bin/sh")
	}

	certPEM, keyPEM := generateTestClientCert(t)
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(certPEM)

	mux := http.NewServeMux()
	mux.HandleFunc("/api", func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
			http.Error(w, "client cert required", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"kind":"APIVersions","versions":["v1"]}`))
	})
	mux.HandleFunc("/apis", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"kind":"APIGroupList","apiVersion":"v1","groups":[]}`))
	})
	mux.HandleFunc("/api/v1", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"kind":"APIResourceList","groupVersion":"v1","resources":[{"name":"pods","singularName":"pod","namespaced":true,"kind":"Pod","verbs":["list","get"]}]}`))
	})

	srv := httptest.NewUnstartedServer(mux)
	srv.TLS = &tls.Config{
		ClientAuth: tls.RequireAndVerifyClientCert,
		ClientCAs:  pool,
	}
	srv.StartTLS()
	defer srv.Close()

	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})

	credJSON, err := json.Marshal(map[string]any{
		"apiVersion": "client.authentication.k8s.io/v1",
		"kind":       "ExecCredential",
		"status": map[string]any{
			"clientCertificateData": string(certPEM),
			"clientKeyData":         string(keyPEM),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	credFile := filepath.Join(t.TempDir(), "cred.json")
	if err := os.WriteFile(credFile, credJSON, 0o600); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(t.TempDir(), "cert-plugin")
	if err := os.WriteFile(script, []byte(fmt.Sprintf("#!/bin/sh\ncat %q\n", credFile)), 0o755); err != nil {
		t.Fatal(err)
	}

	kc := writeExecKubeconfig(t, srv.URL, caPEM, script, nil, "")
	cl, err := NewClient("", kc, Impersonation{})
	if err != nil {
		t.Fatalf("NewClient with cert exec plugin failed: %v", err)
	}
	if _, ok := cl.Registry().Resolve("pods"); !ok {
		t.Fatal("pods missing after client-cert auth")
	}
}

func generateTestClientCert(t *testing.T) (certPEM, keyPEM []byte) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "test-client"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
}

func TestRestClientForCachesPerGroupVersion(t *testing.T) {
	srv, caPEM := newMockK8sServer(t, nil)
	stateFile := filepath.Join(t.TempDir(), "state")
	expLater := time.Now().UTC().Add(10 * time.Minute).Format(time.RFC3339Nano)
	if err := os.WriteFile(stateFile, []byte("ok:tok|"+expLater), 0o600); err != nil {
		t.Fatal(err)
	}
	plugin := writeSimulatedAuthPlugin(t, stateFile)
	kc := writeExecKubeconfig(t, srv.URL, caPEM, plugin, nil, "")

	cl, err := NewClient("", kc, Impersonation{})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	gv := schema.GroupVersion{Version: "v1"}
	rc1, err := cl.restClientFor(gv)
	if err != nil {
		t.Fatalf("restClientFor 1: %v", err)
	}
	rc2, err := cl.restClientFor(gv)
	if err != nil {
		t.Fatalf("restClientFor 2: %v", err)
	}
	if rc1 != rc2 {
		t.Fatal("restClientFor returned a different RESTClient instance instead of the cached one")
	}
}

func TestPodUsageFetchesSinglePodEndpoint(t *testing.T) {
	var hitPath string
	mux := http.NewServeMux()
	mux.HandleFunc("/api", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"kind":"APIVersions","versions":["v1"]}`))
	})
	mux.HandleFunc("/apis", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"kind":"APIGroupList","apiVersion":"v1","groups":[]}`))
	})
	mux.HandleFunc("/api/v1", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"kind":"APIResourceList","groupVersion":"v1","resources":[{"name":"pods","singularName":"pod","namespaced":true,"kind":"Pod","verbs":["list","get"]}]}`))
	})
	mux.HandleFunc("/apis/metrics.k8s.io/v1beta1/namespaces/prod/pods/api-0", func(w http.ResponseWriter, r *http.Request) {
		hitPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"containers":[{"usage":{"cpu":"125m","memory":"64Mi"}},{"usage":{"cpu":"75m","memory":"36Mi"}}]}`))
	})
	srv := httptest.NewTLSServer(mux)
	defer srv.Close()

	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	stateFile := filepath.Join(t.TempDir(), "state")
	expLater := time.Now().UTC().Add(10 * time.Minute).Format(time.RFC3339Nano)
	if err := os.WriteFile(stateFile, []byte("ok:tok|"+expLater), 0o600); err != nil {
		t.Fatal(err)
	}
	plugin := writeSimulatedAuthPlugin(t, stateFile)
	kc := writeExecKubeconfig(t, srv.URL, caPEM, plugin, nil, "")

	cl, err := NewClient("", kc, Impersonation{})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	u, err := cl.PodUsage(context.Background(), "prod", "api-0")
	if err != nil {
		t.Fatalf("PodUsage: %v", err)
	}
	if hitPath != "/apis/metrics.k8s.io/v1beta1/namespaces/prod/pods/api-0" {
		t.Fatalf("PodUsage hit %q, want single-pod metrics endpoint", hitPath)
	}
	if u.CPUUsedMilli != 200 || u.MemUsedBytes != 100<<20 {
		t.Fatalf("PodUsage = %+v, want cpu=200m mem=100Mi", u)
	}
}
