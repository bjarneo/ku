package k8s

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/client-go/pkg/apis/clientauthentication"
	"k8s.io/client-go/pkg/apis/clientauthentication/install"
	clientauthenticationv1 "k8s.io/client-go/pkg/apis/clientauthentication/v1"
	clientauthenticationv1beta1 "k8s.io/client-go/pkg/apis/clientauthentication/v1beta1"
	"k8s.io/client-go/rest"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"k8s.io/klog/v2"
)

const (
	execInfoEnv       = "KUBERNETES_EXEC_INFO"
	execPluginTimeout = 30 * time.Second
	execStderrLimit   = 16 << 10
)

var (
	execAuthScheme  = runtime.NewScheme()
	execAuthCodecs  = serializer.NewCodecFactory(execAuthScheme)
	execAPIVersions = map[string]schema.GroupVersion{
		clientauthenticationv1beta1.SchemeGroupVersion.String(): clientauthenticationv1beta1.SchemeGroupVersion,
		clientauthenticationv1.SchemeGroupVersion.String():      clientauthenticationv1.SchemeGroupVersion,
	}
)

func init() {
	install.Install(execAuthScheme)
}

// SilenceLogs suppresses client-go's klog stderr output so background transport
// or streaming errors cannot corrupt the active TUI.
func SilenceLogs() {
	klog.LogToStderr(false)
	klog.SetOutput(io.Discard)
}

// ExecAuthError reports a kubeconfig exec credential plugin failure with its
// captured stderr diagnostic and an optional recovery hint.
type ExecAuthError struct {
	Command string
	Detail  string
	Hint    string
	Err     error
}

func (e *ExecAuthError) Error() string {
	cmd := filepath.Base(e.Command)
	if cmd == "" || cmd == "." {
		cmd = "exec plugin"
	}
	msg := e.Detail
	if msg == "" && e.Err != nil {
		msg = e.Err.Error()
	}
	if msg == "" {
		msg = "authentication failed"
	}
	if e.Hint != "" {
		return fmt.Sprintf("auth (%s): %s; %s", cmd, msg, e.Hint)
	}
	return fmt.Sprintf("auth (%s): %s", cmd, msg)
}

func (e *ExecAuthError) Unwrap() error { return e.Err }

// FormatError returns a concise user-facing message for cluster errors,
// unwrapping ExecAuthError so transport URL prefixes do not obscure plugin
// diagnostics.
func FormatError(err error) string {
	if err == nil {
		return ""
	}
	var authErr *ExecAuthError
	if errors.As(err, &authErr) {
		return authErr.Error()
	}
	return err.Error()
}

type execCreds struct {
	token   string
	cert    *tls.Certificate
	certPEM []byte
	keyPEM  []byte
}

type execAuthenticator struct {
	cmd                string
	args               []string
	env                []string
	group              schema.GroupVersion
	cluster            *clientauthentication.Cluster
	provideClusterInfo bool
	interactiveMode    clientcmdapi.ExecInteractiveMode
	installHint        string

	now func() time.Time

	mu     sync.Mutex
	cached *execCreds
	exp    time.Time
}

// installExecAuth replaces client-go's default exec credential provider with a
// TUI-safe authenticator that captures plugin stderr instead of letting the
// child process write directly to os.Stderr.
func installExecAuth(restCfg *rest.Config) (*execAuthenticator, error) {
	if restCfg == nil || restCfg.ExecProvider == nil {
		return nil, nil
	}
	// Match client-go: explicit static credentials take precedence over exec.
	if hasStaticAuth(restCfg) {
		return nil, nil
	}
	cfg := restCfg.ExecProvider
	gv, ok := execAPIVersions[cfg.APIVersion]
	if !ok {
		return nil, fmt.Errorf("exec plugin: invalid apiVersion %q", cfg.APIVersion)
	}

	var cluster *clientauthentication.Cluster
	if cfg.ProvideClusterInfo {
		var err error
		cluster, err = rest.ConfigToExecCluster(restCfg)
		if err != nil {
			return nil, err
		}
	}

	auth := &execAuthenticator{
		cmd:                cfg.Command,
		args:               append([]string(nil), cfg.Args...),
		group:              gv,
		cluster:            cluster,
		provideClusterInfo: cfg.ProvideClusterInfo,
		interactiveMode:    cfg.InteractiveMode,
		installHint:        cfg.InstallHint,
		now:                time.Now,
	}
	for _, kv := range cfg.Env {
		auth.env = append(auth.env, kv.Name+"="+kv.Value)
	}

	// Clear ExecProvider so client-go does not construct its os.Stderr-bound
	// authenticator when building transports.
	restCfg.ExecProvider = nil
	restCfg.Wrap(auth.wrapRoundTripper)
	return auth, nil
}

func hasStaticAuth(cfg *rest.Config) bool {
	return cfg.BearerToken != "" || cfg.BearerTokenFile != "" ||
		cfg.Username != "" || cfg.Password != "" ||
		cfg.CertFile != "" || len(cfg.CertData) > 0
}

func (a *execAuthenticator) wrapRoundTripper(base http.RoundTripper) http.RoundTripper {
	return &execAuthRoundTripper{auth: a, base: base}
}

type execAuthRoundTripper struct {
	auth *execAuthenticator
	base http.RoundTripper
}

func (r *execAuthRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Header.Get("Authorization") != "" {
		return r.base.RoundTrip(req)
	}
	creds, err := r.auth.getCreds(req.Context())
	if err != nil {
		return nil, err
	}
	if creds.token != "" {
		req = req.Clone(req.Context())
		req.Header.Set("Authorization", "Bearer "+creds.token)
	}
	resp, err := r.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		// Force rotation for subsequent requests without writing to stderr.
		_ = r.auth.maybeRefreshCreds(req.Context(), creds)
	}
	return resp, nil
}

func (a *execAuthenticator) getClientCertificate(info *tls.CertificateRequestInfo) (*tls.Certificate, error) {
	ctx := context.Background()
	if info != nil && info.Context() != nil {
		ctx = info.Context()
	}
	creds, err := a.getCreds(ctx)
	if err != nil {
		return nil, err
	}
	if creds.cert == nil {
		return &tls.Certificate{}, nil
	}
	return creds.cert, nil
}

func (a *execAuthenticator) currentCertPEM(ctx context.Context) (certPEM, keyPEM []byte, ok bool, err error) {
	creds, err := a.getCreds(ctx)
	if err != nil {
		return nil, nil, false, err
	}
	if len(creds.certPEM) == 0 || len(creds.keyPEM) == 0 {
		return nil, nil, false, nil
	}
	return creds.certPEM, creds.keyPEM, true, nil
}

func (a *execAuthenticator) credsExpired() bool {
	if a.exp.IsZero() {
		return false
	}
	return a.now().After(a.exp)
}

func (a *execAuthenticator) getCreds(ctx context.Context) (*execCreds, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.cached != nil && !a.credsExpired() {
		return a.cached, nil
	}
	if err := a.refreshCredsLocked(ctx); err != nil {
		return nil, err
	}
	return a.cached, nil
}

func (a *execAuthenticator) maybeRefreshCreds(ctx context.Context, prev *execCreds) error {
	a.mu.Lock()
	defer a.mu.Unlock()

	if prev != a.cached {
		return nil
	}
	return a.refreshCredsLocked(ctx)
}

func (a *execAuthenticator) refreshCredsLocked(ctx context.Context) error {
	if a.interactiveMode == clientcmdapi.AlwaysExecInteractiveMode {
		return &ExecAuthError{
			Command: a.cmd,
			Detail:  "interactive credential plugins are not supported inside the TUI",
		}
	}

	cred := &clientauthentication.ExecCredential{
		Spec: clientauthentication.ExecCredentialSpec{
			Interactive: false,
		},
	}
	if a.provideClusterInfo {
		cred.Spec.Cluster = a.cluster
	}

	execInfo, err := runtime.Encode(execAuthCodecs.LegacyCodec(a.group), cred)
	if err != nil {
		return &ExecAuthError{Command: a.cmd, Detail: "encode exec credential request", Err: err}
	}

	if ctx == nil {
		ctx = context.Background()
	}
	runCtx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		runCtx, cancel = context.WithTimeout(ctx, execPluginTimeout)
		defer cancel()
	}

	var stdout bytes.Buffer
	stderr := &limitedBuffer{max: execStderrLimit}
	cmd := exec.CommandContext(runCtx, a.cmd, a.args...)
	env := make([]string, 0, len(os.Environ())+len(a.env)+1)
	env = append(env, os.Environ()...)
	env = append(env, a.env...)
	env = append(env, fmt.Sprintf("%s=%s", execInfoEnv, execInfo))
	cmd.Env = env
	cmd.Stdout = &stdout
	cmd.Stderr = stderr
	cmd.Stdin = nil

	if err := cmd.Run(); err != nil {
		detail := extractStderrDetail(stderr.String())
		return &ExecAuthError{
			Command: a.cmd,
			Detail:  detail,
			Hint:    authRecoveryHint(a.cmd, detail, err, a.installHint),
			Err:     err,
		}
	}

	out := &clientauthentication.ExecCredential{}
	_, gvk, err := execAuthCodecs.UniversalDecoder(a.group).Decode(stdout.Bytes(), nil, out)
	if err != nil {
		return &ExecAuthError{Command: a.cmd, Detail: fmt.Sprintf("decode credentials: %v", err), Err: err}
	}
	if gvk.Group != a.group.Group || gvk.Version != a.group.Version {
		return &ExecAuthError{
			Command: a.cmd,
			Detail:  fmt.Sprintf("returned API version %s, expected %s", schema.GroupVersion{Group: gvk.Group, Version: gvk.Version}, a.group),
		}
	}
	if out.Status == nil {
		return &ExecAuthError{Command: a.cmd, Detail: "plugin returned empty status"}
	}
	if out.Status.Token == "" && out.Status.ClientCertificateData == "" && out.Status.ClientKeyData == "" {
		return &ExecAuthError{Command: a.cmd, Detail: "plugin returned no token or client certificate"}
	}
	if (out.Status.ClientCertificateData == "") != (out.Status.ClientKeyData == "") {
		return &ExecAuthError{Command: a.cmd, Detail: "plugin returned only certificate or key, not both"}
	}

	creds := &execCreds{token: out.Status.Token}
	if out.Status.ClientCertificateData != "" && out.Status.ClientKeyData != "" {
		certPEM := []byte(out.Status.ClientCertificateData)
		keyPEM := []byte(out.Status.ClientKeyData)
		cert, err := tls.X509KeyPair(certPEM, keyPEM)
		if err != nil {
			return &ExecAuthError{Command: a.cmd, Detail: fmt.Sprintf("parse client certificate: %v", err), Err: err}
		}
		if len(cert.Certificate) > 0 {
			leaf, err := x509.ParseCertificate(cert.Certificate[0])
			if err != nil {
				return &ExecAuthError{Command: a.cmd, Detail: fmt.Sprintf("parse leaf certificate: %v", err), Err: err}
			}
			cert.Leaf = leaf
		}
		creds.cert = &cert
		creds.certPEM = certPEM
		creds.keyPEM = keyPEM
	}

	if out.Status.ExpirationTimestamp != nil {
		a.exp = out.Status.ExpirationTimestamp.Time
	} else {
		a.exp = time.Time{}
	}
	a.cached = creds
	return nil
}

// newSharedHTTPClient creates one http.Client reused across every Kubernetes
// API group and client so connections and TLS sessions stay pooled.
func newSharedHTTPClient(restCfg *rest.Config, auth *execAuthenticator) (*http.Client, error) {
	if auth == nil {
		return rest.HTTPClientFor(restCfg)
	}
	tlsCfg, err := rest.TLSConfigFor(restCfg)
	if err != nil {
		return nil, err
	}
	if tlsCfg == nil {
		tlsCfg = &tls.Config{}
	}
	tlsCfg.GetClientCertificate = auth.getClientCertificate

	proxy := restCfg.Proxy
	if proxy == nil {
		proxy = http.ProxyFromEnvironment
	}
	dialer := restCfg.Dial
	if dialer == nil {
		dialer = (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	}
	base := &http.Transport{
		Proxy:                 proxy,
		DialContext:           dialer,
		TLSClientConfig:       tlsCfg,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	rt, err := rest.HTTPWrappersForConfig(restCfg, base)
	if err != nil {
		return nil, err
	}
	return &http.Client{
		Transport: rt,
		Timeout:   restCfg.Timeout,
	}, nil
}

type limitedBuffer struct {
	buf bytes.Buffer
	max int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	orig := len(p)
	if rem := b.max - b.buf.Len(); rem > 0 {
		if len(p) > rem {
			p = p[:rem]
		}
		_, _ = b.buf.Write(p)
	}
	return orig, nil
}

func (b *limitedBuffer) String() string { return b.buf.String() }

func extractStderrDetail(raw string) string {
	first := ""
	for _, line := range strings.Split(raw, "\n") {
		line = strings.Join(strings.Fields(line), " ")
		if line == "" {
			continue
		}
		if first == "" {
			first = line
		}
		lc := strings.ToLower(line)
		if strings.Contains(lc, "error") || strings.Contains(lc, "expired") || strings.Contains(lc, "failed") || strings.Contains(lc, "denied") {
			return line
		}
	}
	return first
}

func authRecoveryHint(command, detail string, err error, installHint string) string {
	if errors.Is(err, exec.ErrNotFound) && installHint != "" {
		return extractStderrDetail(installHint)
	}
	lc := strings.ToLower(detail)
	if strings.Contains(lc, "aws sso login") {
		return ""
	}
	if strings.Contains(lc, "sso") && (strings.Contains(lc, "expired") || strings.Contains(lc, "refresh failed") || strings.Contains(lc, "token")) {
		return "run 'aws sso login' to renew"
	}
	if strings.EqualFold(filepath.Base(command), "aws") && (strings.Contains(lc, "expired") || strings.Contains(lc, "unauthorized")) {
		return "renew AWS credentials and refresh"
	}
	return ""
}
