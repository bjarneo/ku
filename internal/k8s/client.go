// Package k8s wraps client-go to provide a small, generic interface the TUI
// uses to talk to any Kubernetes cluster: resource discovery, server-side
// table listing, YAML get, edit/apply, delete, scale and pod logs.
package k8s

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

// Client holds the connection to a single cluster/context. It is rebuilt from
// scratch when the user switches context.
type Client struct {
	// ContextName is the kubeconfig context currently in use.
	ContextName string
	// ClusterName is the kubeconfig cluster the context points at. Plugins
	// expose it as $CLUSTER, since contexts are often named differently from
	// the clusters they target.
	ClusterName string
	// Host is the API server URL, shown in the header.
	Host string
	// Namespace is the default namespace declared by the context ("" if none).
	Namespace string
	// DiscoveryWarning is set when resource discovery was only partial (e.g. an
	// aggregated API is down), so the UI can warn that the catalog is incomplete.
	DiscoveryWarning string

	restConfig *rest.Config
	httpClient *http.Client
	execAuth   *execAuthenticator
	clientset  kubernetes.Interface
	dynamic    dynamic.Interface
	disco      discovery.DiscoveryInterface

	restMu      sync.RWMutex
	restClients map[schema.GroupVersion]rest.Interface

	versionMu     sync.Mutex
	serverVersion string

	metricsMu        sync.Mutex
	metricsDownUntil time.Time

	registry   *Registry
	contexts   []string
	kubeconfig string // explicit kubeconfig path, reused when switching context
}

// NewClient builds a client from the kubeconfig. kubeconfigPath, if non-empty,
// overrides the default lookup ($KUBECONFIG, then ~/.kube/config). If
// contextOverride is non-empty it selects that context instead of the
// kubeconfig's current-context. A non-zero imp makes every call act as that
// identity.
func NewClient(contextOverride, kubeconfigPath string, imp Impersonation) (*Client, error) {
	cc, restCfg, err := loadClientConfig(contextOverride, kubeconfigPath, imp)
	if err != nil {
		return nil, err
	}

	// Be responsive: the TUI fires frequent list calls on refresh.
	restCfg.QPS = 50
	restCfg.Burst = 100
	if restCfg.UserAgent == "" {
		restCfg.UserAgent = "ku"
	}
	// API warning headers are useful in logs but corrupt the terminal UI when the
	// default client-go handler writes them directly to stderr.
	restCfg.WarningHandlerWithContext = rest.NoWarnings{}

	execAuth, err := installExecAuth(restCfg)
	if err != nil {
		return nil, err
	}
	httpClient, err := newSharedHTTPClient(restCfg, execAuth)
	if err != nil {
		return nil, fmt.Errorf("build http client: %w", err)
	}

	ns, _, err := cc.Namespace()
	if err != nil {
		ns = ""
	}

	raw, err := cc.RawConfig()
	if err != nil {
		return nil, fmt.Errorf("read kubeconfig: %w", err)
	}
	ctxName := raw.CurrentContext
	if contextOverride != "" {
		ctxName = contextOverride
	}
	contexts := make([]string, 0, len(raw.Contexts))
	for name := range raw.Contexts {
		contexts = append(contexts, name)
	}
	sort.Strings(contexts)

	clientset, err := kubernetes.NewForConfigAndClient(restCfg, httpClient)
	if err != nil {
		return nil, fmt.Errorf("build clientset: %w", err)
	}
	dyn, err := dynamic.NewForConfigAndClient(restCfg, httpClient)
	if err != nil {
		return nil, fmt.Errorf("build dynamic client: %w", err)
	}
	disco, err := discovery.NewDiscoveryClientForConfigAndClient(restCfg, httpClient)
	if err != nil {
		return nil, fmt.Errorf("build discovery client: %w", err)
	}

	c := &Client{
		ContextName: ctxName,
		ClusterName: clusterNameFor(raw, ctxName),
		Host:        restCfg.Host,
		Namespace:   ns,
		restConfig:  restCfg,
		httpClient:  httpClient,
		execAuth:    execAuth,
		clientset:   clientset,
		dynamic:     dyn,
		disco:       disco,
		restClients: make(map[schema.GroupVersion]rest.Interface),
		contexts:    contexts,
		kubeconfig:  kubeconfigPath,
	}

	// Discovery may be partial (an aggregated API can be down) but should not
	// stop the app; we keep whatever resolved and surface a warning.
	if err := c.loadRegistry(); err != nil {
		if c.registry == nil {
			return nil, discoveryError(restCfg.Host, err)
		}
		c.DiscoveryWarning = discoveryWarning(err)
	}
	return c, nil
}

// ValidateKubeconfig checks local kubeconfig loading without connecting to the
// API server. It lets startup fail before the terminal UI sends feature probes.
func ValidateKubeconfig(contextOverride, kubeconfigPath string, imp Impersonation) error {
	_, _, err := loadClientConfig(contextOverride, kubeconfigPath, imp)
	return err
}

func loadClientConfig(contextOverride, kubeconfigPath string, imp Impersonation) (clientcmd.ClientConfig, *rest.Config, error) {
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	if kubeconfigPath != "" {
		rules.ExplicitPath = kubeconfigPath
	}
	overrides := &clientcmd.ConfigOverrides{}
	if contextOverride != "" {
		overrides.CurrentContext = contextOverride
	}
	// The same overrides kubectl binds --as, --as-group and --as-uid to. They
	// become restCfg.Impersonate, which every client and transport built below
	// inherits, so no call site needs to know about impersonation.
	if imp.Active() {
		overrides.AuthInfo.Impersonate = imp.User
		overrides.AuthInfo.ImpersonateGroups = imp.Groups
		overrides.AuthInfo.ImpersonateUID = imp.UID
	}
	cc := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, overrides)

	restCfg, err := cc.ClientConfig()
	if err != nil {
		return nil, nil, kubeconfigError(err, cc, contextOverride)
	}
	return cc, restCfg, nil
}

// NoCurrentContextError reports that the kubeconfig defines one or more
// contexts, but current-context is empty and no explicit context was passed.
type NoCurrentContextError struct {
	Contexts []string
}

func (e *NoCurrentContextError) Error() string {
	return "kubeconfig has contexts but no current-context; pass --context <name> or set current-context in this kubeconfig"
}

func kubeconfigError(err error, cc clientcmd.ClientConfig, contextOverride string) error {
	if clientcmd.IsEmptyConfig(err) {
		if contextOverride == "" {
			raw, rawErr := cc.RawConfig()
			if rawErr == nil && raw.CurrentContext == "" && len(raw.Contexts) > 0 {
				contexts := make([]string, 0, len(raw.Contexts))
				for name := range raw.Contexts {
					contexts = append(contexts, name)
				}
				sort.Strings(contexts)
				return &NoCurrentContextError{Contexts: contexts}
			}
		}
		return errors.New("kubeconfig is empty or missing; set KUBECONFIG, pass --kubeconfig, or create ~/.kube/config")
	}
	return fmt.Errorf("load kubeconfig: %w", err)
}

func discoveryError(host string, err error) error {
	var authErr *ExecAuthError
	if errors.As(err, &authErr) {
		return authErr
	}
	var uerr *url.Error
	if errors.As(err, &uerr) && uerr.Err != nil {
		target := "Kubernetes API"
		if host != "" {
			target += " " + host
		}
		return fmt.Errorf("connect to %s: %w", target, uerr.Err)
	}
	return fmt.Errorf("discover resources: %w", err)
}

// streamingConfig returns a copy of the REST config ready for SPDY/WebSocket
// connections, populating client cert PEM data if an exec plugin provides it.
func (c *Client) streamingConfig(ctx context.Context) (*rest.Config, error) {
	cfg := rest.CopyConfig(c.restConfig)
	if c.execAuth != nil {
		certPEM, keyPEM, ok, err := c.execAuth.currentCertPEM(ctx)
		if err != nil {
			return nil, err
		}
		if ok {
			cfg.CertData = certPEM
			cfg.KeyData = keyPEM
		}
	}
	return cfg, nil
}

// discoveryWarning summarizes a partial-discovery error for the status line.
func discoveryWarning(err error) string {
	if groups, ok := failedGroups(err); ok {
		if len(groups) == 1 {
			return "partial discovery: " + groups[0] + " unavailable"
		}
		return fmt.Sprintf("partial discovery: %d API groups unavailable", len(groups))
	}
	return "partial discovery: some resources unavailable"
}

func failedGroups(err error) ([]string, bool) {
	var gd *discovery.ErrGroupDiscoveryFailed
	if !errors.As(err, &gd) {
		return nil, false
	}
	groups := make([]string, 0, len(gd.Groups))
	for gv := range gd.Groups {
		groups = append(groups, gv.String())
	}
	sort.Strings(groups)
	return groups, true
}

// Registry exposes the discovered resource catalog.
func (c *Client) Registry() *Registry { return c.registry }

// Contexts returns the sorted list of context names in the kubeconfig.
func (c *Client) Contexts() []string { return c.contexts }

// Kubeconfig returns the explicit kubeconfig path in use ("" for the default),
// so a context switch can reuse it.
func (c *Client) Kubeconfig() string { return c.kubeconfig }

// clusterNameFor returns the cluster the named context points at, or "" when
// the kubeconfig has no such context.
func clusterNameFor(raw clientcmdapi.Config, ctxName string) string {
	ctx, ok := raw.Contexts[ctxName]
	if !ok || ctx == nil {
		return ""
	}
	return ctx.Cluster
}
