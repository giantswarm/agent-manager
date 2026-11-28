package kube

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"k8s.io/client-go/rest"

	"github.com/giantswarm/agent-manager/internal/principal"
)

// ErrPrincipalRemote refuses a workload cluster to an organization's
// principal: it reads only on the installation, as its Kubernetes user.
var ErrPrincipalRemote = errors.New("an organization's principal reaches no workload cluster")

// PrincipalProvider runs every Kubernetes call of an organization's
// principal's request as agent-manager's ServiceAccount impersonating the
// principal's Kubernetes user, client:<client ID>: the RBAC of the
// organization's namespace decides what it reads there, and the API server's
// audit log names the principal. The ServiceAccount may impersonate exactly
// those users (the chart's principals ClusterRole) and nobody else. Every
// other request goes to the wrapped provider unchanged.
type PrincipalProvider struct {
	Provider
	base *Clients

	mu     sync.Mutex
	byUser map[string]*Clients
}

// WithPrincipals wraps next; base is the ServiceAccount's own clients, whose
// credential impersonates.
func WithPrincipals(next Provider, base *Clients) *PrincipalProvider {
	return &PrincipalProvider{Provider: next, base: base, byUser: map[string]*Clients{}}
}

// Client implements Provider.
func (p *PrincipalProvider) Client(ctx context.Context) (Client, error) {
	who, ok := principal.FromContext(ctx)
	if !ok {
		return p.Provider.Client(ctx)
	}
	return p.impersonating(who.Subject())
}

// Remote implements Provider: refused to a principal.
func (p *PrincipalProvider) Remote(ctx context.Context, kubeconfig []byte) (Client, error) {
	if _, ok := principal.FromContext(ctx); ok {
		return nil, ErrPrincipalRemote
	}
	return p.Provider.Remote(ctx, kubeconfig)
}

// impersonating returns the clients impersonating user, built once per
// user: only configured principals reach here, so the cache stays small.
func (p *PrincipalProvider) impersonating(user string) (*Clients, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if c, ok := p.byUser[user]; ok {
		return c, nil
	}
	if p.base == nil || p.base.restCfg == nil {
		return nil, fmt.Errorf("principal clients need a REST config (built with New)")
	}
	cfg := rest.CopyConfig(p.base.restCfg)
	cfg.Impersonate = rest.ImpersonationConfig{UserName: user}
	c, err := fromRESTConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("principal clients: %w", err)
	}
	p.byUser[user] = c
	return c, nil
}
