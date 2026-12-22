// Package kube builds the Kubernetes clients agent-manager reads and writes
// with, and hides them behind an interface so the identity a call runs under
// is a deployment choice: one shared client authenticated as the pod's
// ServiceAccount (a server nothing but a trusted proxy can reach), or — with
// OAuth and downstream OAuth on — a client per caller that presents the
// caller's own IdP token, so the apiserver authenticates the real user and the
// user's RBAC decides. In that mode the ServiceAccount holds no permissions
// (the chart renders no RBAC for it) and nothing runs without a caller.
package kube

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/giantswarm/mcp-oauth/handler"
	toolkitk8s "github.com/giantswarm/mcp-toolkit/k8s"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/giantswarm/agent-manager/internal/idtoken"
)

// Identities a Provider reports through GET /info.
const (
	// IdentityServiceAccount: every call is the pod's ServiceAccount.
	IdentityServiceAccount = "serviceAccount"
	// IdentityCaller: every call presents the caller's IdP token.
	IdentityCaller = "caller"
)

// ErrNoCallerToken is returned by the caller provider when the request
// carries no IdP token: the server runs as the caller only, and there is no
// other credential to fall back to.
var ErrNoCallerToken = errors.New("no caller token on the request")

// ErrRemoteTokenRefused is a workload cluster's API server refusing the
// token, which the installation has accepted already. It is no
// apierrors.IsUnauthorized: a new token would be refused too.
var ErrRemoteTokenRefused = errors.New("the workload cluster's API server refused the token (401): it must trust the installation's identity provider (OIDC issuer and client id set when the cluster is created)")

// remoteTransport answers a workload cluster's 401 as ErrRemoteTokenRefused.
type remoteTransport struct{ base http.RoundTripper }

func newRemoteTransport(base http.RoundTripper) http.RoundTripper { return remoteTransport{base} }

func (t remoteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		return resp, err
	}
	_ = resp.Body.Close()
	return nil, ErrRemoteTokenRefused
}

// Client is what the service needs from Kubernetes: the dynamic client for the
// custom resources (HelmRelease, OCIRepository, Agent, ModelConfig), the typed
// client for the namespace events get_agent_status reports and discovery for the
// served API versions.
type Client interface {
	Dynamic() dynamic.Interface
	Typed() kubernetes.Interface
	Discovery() discovery.DiscoveryInterface
}

// Provider resolves the client a request runs with. The ServiceAccount
// provider always hands out the same shared client; the caller provider
// derives one per call from the IdP token on ctx.
type Provider interface {
	// Client returns the client for this request.
	Client(ctx context.Context) (Client, error)
	// Identity names how calls are authenticated, reported by GET /info:
	// IdentityServiceAccount or IdentityCaller.
	Identity() string
	// Remote returns the client for this request on the cluster a kubeconfig
	// describes (a workload cluster's, from its Cluster API Secret): the
	// caller provider presents the caller's token there and nothing of the
	// kubeconfig but the server address and CA; the ServiceAccount provider
	// uses the kubeconfig as it is.
	Remote(ctx context.Context, kubeconfig []byte) (Client, error)
}

// RemoteFunc builds the client of a remote cluster from its kubeconfig.
type RemoteFunc func(ctx context.Context, kubeconfig []byte) (Client, error)

// Clients is the concrete client set built from a rest.Config.
type Clients struct {
	dynamic   dynamic.Interface
	typed     kubernetes.Interface
	discovery discovery.DiscoveryInterface
	restCfg   *rest.Config
}

// Dynamic implements Client.
func (c *Clients) Dynamic() dynamic.Interface { return c.dynamic }

// Typed implements Client.
func (c *Clients) Typed() kubernetes.Interface { return c.typed }

// Discovery implements Client.
func (c *Clients) Discovery() discovery.DiscoveryInterface { return c.discovery }

// FromInterfaces wraps existing clients (tests use the fakes).
func FromInterfaces(dyn dynamic.Interface, typed kubernetes.Interface, disc discovery.DiscoveryInterface) *Clients {
	return &Clients{dynamic: dyn, typed: typed, discovery: disc}
}

// Config selects how to reach the API server.
type Config struct {
	// Kubeconfig is an explicit kubeconfig path; empty uses the default
	// loading rules ($KUBECONFIG, ~/.kube/config).
	Kubeconfig string
	// Context overrides the kubeconfig's current context.
	Context string
	// InCluster forces in-cluster auth. When false and no kubeconfig is
	// found, in-cluster auth is still tried if the pod environment is present.
	InCluster bool
}

// New builds the clients.
func New(cfg Config) (*Clients, error) {
	restCfg, err := restConfig(cfg)
	if err != nil {
		return nil, err
	}
	restCfg.UserAgent = "agent-manager"
	return fromRESTConfig(restCfg)
}

// clientQPS and clientBurst replace client-go's default limit of 5 requests
// a second, burst 10, which every client gets when its config sets none.
// One tool call can need dozens of requests: list_organizations asks up to
// three SelfSubjectAccessReviews per organization, the public list_agents
// reads every public namespace, and the calls of one person share the cached
// clients of their token. Under the default, 60 reviews wait 10 s in the
// client. The API server's Priority and Fairness protects it instead.
const (
	clientQPS   = 50
	clientBurst = 100
)

func withDefaultRateLimit(config *rest.Config) *rest.Config {
	if config.QPS != 0 || config.Burst != 0 || config.RateLimiter != nil {
		return config
	}
	config = rest.CopyConfig(config)
	config.QPS, config.Burst = clientQPS, clientBurst
	return config
}

func fromRESTConfig(restCfg *rest.Config) (*Clients, error) {
	restCfg = withDefaultRateLimit(restCfg)
	clientConfig := rest.CopyConfig(restCfg)
	clientConfig.Wrap(func(transport http.RoundTripper) http.RoundTripper { return otelhttp.NewTransport(transport) })
	dyn, err := dynamic.NewForConfig(clientConfig)
	if err != nil {
		return nil, fmt.Errorf("dynamic client: %w", err)
	}
	disc, err := discovery.NewDiscoveryClientForConfig(clientConfig)
	if err != nil {
		return nil, fmt.Errorf("discovery client: %w", err)
	}
	cs, err := kubernetes.NewForConfig(clientConfig)
	if err != nil {
		return nil, fmt.Errorf("clientset: %w", err)
	}
	return &Clients{dynamic: dyn, typed: cs, discovery: disc, restCfg: restCfg}, nil
}

// remoteRESTConfig reads a kubeconfig's current context into a REST config.
func remoteRESTConfig(kubeconfig []byte) (*rest.Config, error) {
	cfg, err := clientcmd.RESTConfigFromKubeConfig(kubeconfig)
	if err != nil {
		return nil, fmt.Errorf("parse kubeconfig: %w", err)
	}
	cfg.UserAgent = "agent-manager"
	return cfg, nil
}

// FromKubeconfig builds the clients of the cluster a kubeconfig describes,
// with the kubeconfig's own credentials.
func FromKubeconfig(kubeconfig []byte) (*Clients, error) {
	cfg, err := remoteRESTConfig(kubeconfig)
	if err != nil {
		return nil, err
	}
	cfg.Wrap(newRemoteTransport)
	return fromRESTConfig(cfg)
}

// FromKubeconfigForToken builds the clients of the cluster a kubeconfig
// describes that present token: the server address, CA and TLS settings of
// the kubeconfig are kept, every credential in it is dropped.
func FromKubeconfigForToken(kubeconfig []byte, token string) (*Clients, error) {
	if token == "" {
		return nil, ErrNoCallerToken
	}
	cfg, err := remoteRESTConfig(kubeconfig)
	if err != nil {
		return nil, err
	}
	factory, err := toolkitk8s.NewUserClients(withDefaultRateLimit(cfg), newRemoteTransport)
	if err != nil {
		return nil, err
	}
	return callerClientsForToken(factory, token)
}

func restConfig(cfg Config) (*rest.Config, error) {
	if cfg.InCluster {
		c, err := rest.InClusterConfig()
		if err != nil {
			return nil, fmt.Errorf("in-cluster config: %w", err)
		}
		return c, nil
	}
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	if cfg.Kubeconfig != "" {
		rules.ExplicitPath = cfg.Kubeconfig
	}
	overrides := &clientcmd.ConfigOverrides{}
	if cfg.Context != "" {
		overrides.CurrentContext = cfg.Context
	}
	c, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, overrides).ClientConfig()
	if err == nil {
		return c, nil
	}
	if os.Getenv("KUBERNETES_SERVICE_HOST") != "" {
		if ic, icErr := rest.InClusterConfig(); icErr == nil {
			return ic, nil
		}
	}
	return nil, fmt.Errorf("kubeconfig: %w", err)
}

// ServiceAccountProvider hands out one shared client: every call is
// authenticated as agent-manager's own ServiceAccount, and the proxy in front
// of the server (the agentgateway JWT policy, muster) is the trust boundary.
type ServiceAccountProvider struct {
	client Client
	remote RemoteFunc
}

// NewServiceAccountProvider wraps c. Remote clients use the kubeconfig's own
// credentials.
func NewServiceAccountProvider(c Client) *ServiceAccountProvider {
	return &ServiceAccountProvider{client: c, remote: func(_ context.Context, kubeconfig []byte) (Client, error) {
		return FromKubeconfig(kubeconfig)
	}}
}

// WithRemote replaces how remote clients are built (tests hand out fakes).
func (p *ServiceAccountProvider) WithRemote(fn RemoteFunc) *ServiceAccountProvider {
	p.remote = fn
	return p
}

// Client implements Provider.
func (p *ServiceAccountProvider) Client(context.Context) (Client, error) { return p.client, nil }

// Remote implements Provider.
func (p *ServiceAccountProvider) Remote(ctx context.Context, kubeconfig []byte) (Client, error) {
	return p.remote(ctx, kubeconfig)
}

// Identity implements Provider.
func (p *ServiceAccountProvider) Identity() string { return IdentityServiceAccount }

// CallerProvider hands out clients that present the caller's IdP token (put on
// the context by the OAuth layer with downstream OAuth on). There is no
// fallback: a request without a token gets ErrNoCallerToken, and a token that
// expires while its request is still running keeps being presented — the
// apiserver answers 401, the request fails attributed to the caller, and the
// operation stays bounded by the caller's own credential. Clients are cached
// per token until the token's exp.
type CallerProvider struct {
	callerClients func() (*toolkitk8s.UserClients, error)
	log           *slog.Logger

	mu                  sync.Mutex
	loggedExpiredTokens map[[32]byte]struct{}
}

const maxLoggedExpiredTokens = 256

// NewCallerProvider builds per-caller clients from base (its server address,
// CA and TLS settings; never its credentials).
func NewCallerProvider(base *Clients, log *slog.Logger) *CallerProvider {
	if log == nil {
		log = slog.Default()
	}
	return &CallerProvider{
		callerClients: sync.OnceValues(func() (*toolkitk8s.UserClients, error) {
			return toolkitk8s.NewUserClients(base.restCfg, nil)
		}),
		log:                 log,
		loggedExpiredTokens: make(map[[32]byte]struct{}),
	}
}

// Client implements Provider.
func (p *CallerProvider) Client(ctx context.Context) (Client, error) {
	token, ok := idtoken.FromContext(ctx)
	if !ok {
		return nil, ErrNoCallerToken
	}
	factory, err := p.callerClients()
	if err != nil {
		return nil, fmt.Errorf("caller clients: %w", err)
	}
	clients, err := callerClientsForToken(factory, token)
	if err != nil {
		return nil, fmt.Errorf("caller clients: %w", err)
	}
	expiry := idtoken.ClaimsOf(token).Expiry
	if !expiry.IsZero() && !time.Now().Before(expiry) && p.firstExpiryWarning(token) {
		user, _ := handler.UserInfoFromContext(ctx)
		p.log.WarnContext(ctx, "caller token expired; the Kubernetes API will reject the remaining calls of this request (the ServiceAccount holds no permissions)",
			slog.Any("user", user), "expired", expiry.UTC().Format(time.RFC3339))
	}
	return clients, nil
}

func callerClientsForToken(factory *toolkitk8s.UserClients, token string) (*Clients, error) {
	clients, err := factory.ForToken(token)
	if err != nil {
		return nil, err
	}
	return FromInterfaces(clients.Dynamic, clients.Clientset, clients.Discovery), nil
}

func (p *CallerProvider) firstExpiryWarning(token string) bool {
	key := sha256.Sum256([]byte(token))
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, logged := p.loggedExpiredTokens[key]; logged {
		return false
	}
	if len(p.loggedExpiredTokens) >= maxLoggedExpiredTokens {
		clear(p.loggedExpiredTokens)
	}
	p.loggedExpiredTokens[key] = struct{}{}
	return true
}

// Identity implements Provider.
func (p *CallerProvider) Identity() string { return IdentityCaller }

// Remote implements Provider: the caller's token, presented to the cluster
// the kubeconfig names. Not cached: the kubeconfig is read per request.
func (p *CallerProvider) Remote(ctx context.Context, kubeconfig []byte) (Client, error) {
	token, ok := idtoken.FromContext(ctx)
	if !ok {
		return nil, ErrNoCallerToken
	}
	return FromKubeconfigForToken(kubeconfig, token)
}

// DiscoverVersion returns the API version of group that serves resource,
// preferring the server's preferred version. Used for api.kagent.dev (agents,
// modelconfigs) and the Flux groups (helmreleases, ocirepositories), whose
// versions differ between installations. Discovery is what every
// authenticated principal may read, so the ServiceAccount answers it even
// when it holds no other permission.
func DiscoverVersion(dc discovery.DiscoveryInterface, group, resource string) (string, error) {
	groups, err := dc.ServerGroups()
	if err != nil {
		return "", fmt.Errorf("discover API groups: %w", err)
	}
	for _, g := range groups.Groups {
		if g.Name != group {
			continue
		}
		candidates := []string{g.PreferredVersion.Version}
		for _, v := range g.Versions {
			if v.Version != g.PreferredVersion.Version {
				candidates = append(candidates, v.Version)
			}
		}
		for _, v := range candidates {
			res, err := dc.ServerResourcesForGroupVersion(group + "/" + v)
			if err != nil {
				continue
			}
			for _, r := range res.APIResources {
				if r.Name == resource {
					return v, nil
				}
			}
		}
		return "", fmt.Errorf("group %s has no %s resource", group, resource)
	}
	return "", fmt.Errorf("API group %s not found", group)
}
