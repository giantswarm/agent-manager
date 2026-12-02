package agents

import (
	"context"
	"errors"
	"fmt"
	"slices"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/giantswarm/agent-manager/internal/tags"
)

// An organization's public namespace, public-agents-<name>, is where it
// shares agents and MCP servers with every person on the installation.
// agent-platform-operator labels it with the organization like the
// organization namespace, so it is one of the managed namespaces
// (TenantSet), and binds every person there to agent-platform:platform-user.

// musterServersGVR is muster's MCPServer: an MCP server muster serves from a
// namespace.
var musterServersGVR = schema.GroupVersionResource{Group: MusterServersGroup, Version: "v1alpha1", Resource: MCPServersResource}

// PublicNamespace is a public namespace with the organization it is of.
type PublicNamespace struct {
	Namespace    string `json:"namespace"`
	Organization string `json:"organization"`
}

// PublicAgents is what list_agents with public and no organization answers:
// the agents of every public namespace the caller may list.
type PublicAgents struct {
	// Agents are the agents of those namespaces that carry a tag of the
	// filter, sorted by namespace and name.
	Agents []Agent
	// Namespaces are the public namespaces the caller may list that hold an
	// agent or a muster MCPServer, sorted. An empty one is named nowhere: a
	// person learns an organization from what it shares, never from a list of
	// every organization.
	Namespaces []PublicNamespace
	// UnreadableCount counts the public namespaces that could not be read
	// for another reason than a refusal; they are not named.
	UnreadableCount int
}

// ListPublic lists, as the caller, the agents of every public namespace:
// the public namespaces from agent-manager's own cached list of labelled
// namespaces (TenantSet.PublicOwners), then the Agents of each one as the
// caller, as list_agents lists one namespace, and its muster MCPServers. A
// namespace whose Agents the caller may not list is neither listed nor
// named; a refused token fails the whole answer.
func (s *Service) ListPublic(ctx context.Context, filter tags.Filter) (*PublicAgents, error) {
	out := &PublicAgents{Agents: []Agent{}, Namespaces: []PublicNamespace{}}
	if s.cfg.Tenants == nil {
		return nil, fmt.Errorf("%w: this installation serves no organizations (tenants.enabled), so it has no public namespaces", ErrUnsupported)
	}
	owners, err := s.cfg.Tenants.PublicOwners(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: the public namespaces could not be listed: %v", ErrUnsupported, err)
	}
	for _, ns := range sortedKeys(owners) {
		list, err := s.List(ctx, In(ns), nil)
		switch {
		case errors.Is(err, ErrUnauthenticated):
			return nil, fmt.Errorf("%w: the API server refused your token (401): sign in again", ErrUnauthenticated)
		case errors.Is(err, ErrForbidden):
			continue
		case err != nil:
			s.log.Debug("a public namespace could not be read; it is left out", UserAttr(ctx), "namespace", ns, "error", err)
			out.UnreadableCount++
			continue
		}
		servers, err := s.holdsMusterServer(ctx, ns)
		if err != nil {
			return nil, err
		}
		if len(list) == 0 && !servers {
			continue
		}
		out.Namespaces = append(out.Namespaces, PublicNamespace{Namespace: ns, Organization: owners[ns]})
		for _, a := range list {
			if filter.Matches(a.Tags) {
				out.Agents = append(out.Agents, a)
			}
		}
	}
	return out, nil
}

// holdsMusterServer reports whether the caller may list a muster MCPServer
// in ns. A refused list holds none; a refused token is an error.
func (s *Service) holdsMusterServer(ctx context.Context, ns string) (bool, error) {
	dyn, _, err := s.dyn(ctx)
	if err != nil {
		return false, err
	}
	list, err := dyn.Resource(musterServersGVR).Namespace(ns).List(ctx, metav1.ListOptions{})
	err = wrapKube(err, "list muster MCPServers in "+ns)
	switch {
	case err == nil:
		return len(list.Items) > 0, nil
	case errors.Is(err, ErrUnauthenticated):
		return false, fmt.Errorf("%w: the API server refused your token (401): sign in again", ErrUnauthenticated)
	default:
		s.log.Debug("muster MCPServers of a public namespace could not be listed; none are counted", UserAttr(ctx), "namespace", ns, "error", err)
		return false, nil
	}
}

// publicOwners names the organization of each public namespace; none when
// they cannot be listed, which is logged.
func (s *Service) publicOwners(ctx context.Context) map[string]string {
	if s.cfg.Tenants == nil {
		return nil
	}
	owners, err := s.cfg.Tenants.PublicOwners(ctx)
	if err != nil {
		s.log.Warn("the public namespaces could not be listed", "error", err)
		return nil
	}
	return owners
}

// namespaceOrganization names the organization whose namespace ns is, and whether it is
// its public namespace, by the labels agent-platform-operator puts on it;
// empty for any other namespace.
func (s *Service) namespaceOrganization(ctx context.Context, ns string) (organization string, public bool) {
	organization = s.owners(ctx)[ns]
	if organization == "" {
		return "", false
	}
	_, public = s.publicOwners(ctx)[ns]
	return organization, public
}

// privateManaged is Managed without the public namespaces: what a tool that
// takes public answers without it, as before public namespaces existed.
func (s *Service) privateManaged(ctx context.Context) []string {
	public := s.publicOwners(ctx)
	return slices.DeleteFunc(s.Managed(ctx), func(ns string) bool {
		_, ok := public[ns]
		return ok
	})
}

// refusePublicCommit refuses mode commit for an agent of a public namespace:
// its files have no place in git yet, and the organization's content path,
// where an organization's first agent goes, is the organization
// namespace's. The namespace is read by its name now, so one created since
// the list was read is refused too.
func (s *Service) refusePublicCommit(ctx context.Context, st *site, mode string) error {
	if mode != ModeCommit || st.loc.IsSet() || s.cfg.Tenants == nil || slices.Contains(s.cfg.ManagedNamespaces, st.fluxNS) {
		return nil
	}
	public, err := s.cfg.Tenants.Public(ctx, st.fluxNS)
	if err != nil {
		return fmt.Errorf("%w: whether %s is a public namespace: %v; nothing was written", ErrUnsupported, st.fluxNS, err)
	}
	if public {
		return fmt.Errorf("%w: mode commit does not write the public namespace %s yet (a later release adds it): use mode apply; nothing was written", ErrUnsupported, st.fluxNS)
	}
	return nil
}
