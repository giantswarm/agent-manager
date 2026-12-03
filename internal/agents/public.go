package agents

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"golang.org/x/sync/errgroup"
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

// publicListLimit bounds the public namespaces ListPublic reads at once.
const publicListLimit = 8

// ListPublic lists, as the caller, the agents of every public namespace:
// the public namespaces from agent-manager's own cached list of labelled
// namespaces (TenantSet.PublicOwners), then each one as the caller, as
// list_agents lists one namespace (its Agents, RemoteMCPServers and
// HelmReleases), and its muster MCPServers; up to publicListLimit
// namespaces at once. A namespace whose Agents the caller may not list is
// neither listed nor named; a refused token fails the whole answer.
func (s *Service) ListPublic(ctx context.Context, filter tags.Filter) (*PublicAgents, error) {
	if s.cfg.Tenants == nil {
		return nil, fmt.Errorf("%w: this installation serves no organizations (tenants.enabled), so it has no public namespaces", ErrUnsupported)
	}
	owners, err := s.cfg.Tenants.PublicOwners(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: the public namespaces could not be listed: %v", ErrUnsupported, err)
	}
	type read struct {
		agents     []Agent
		named      bool
		unreadable bool
	}
	names := sortedKeys(owners)
	reads := make([]read, len(names))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(publicListLimit)
	for i, ns := range names {
		g.Go(func() error {
			list, err := s.List(gctx, In(ns), nil)
			switch {
			case errors.Is(err, ErrUnauthenticated):
				return fmt.Errorf("%w: the API server refused your token (401): sign in again", ErrUnauthenticated)
			case errors.Is(err, ErrForbidden):
				return nil
			case err != nil:
				s.log.Debug("a public namespace could not be read; it is left out", UserAttr(ctx), "namespace", ns, "error", err)
				reads[i].unreadable = true
				return nil
			}
			servers, err := s.holdsMusterServer(gctx, ns)
			if err != nil {
				return err
			}
			reads[i] = read{agents: list, named: len(list) > 0 || servers}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	out := &PublicAgents{Agents: []Agent{}, Namespaces: []PublicNamespace{}}
	for i, ns := range names {
		if reads[i].unreadable {
			out.UnreadableCount++
		}
		if !reads[i].named {
			continue
		}
		out.Namespaces = append(out.Namespaces, PublicNamespace{Namespace: ns, Organization: owners[ns]})
		for _, a := range reads[i].agents {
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

// namespaceOrganization names the organization whose namespace ns is, and
// whether it is its public namespace, by the labels agent-platform-operator
// puts on it; empty for any other namespace.
func (s *Service) namespaceOrganization(ctx context.Context, ns string) (organization string, public bool) {
	organization = s.owners(ctx)[ns]
	if organization == "" {
		return "", false
	}
	_, public = s.publicOwners(ctx)[ns]
	return organization, public
}

// privateManaged is Managed without the public namespaces: the namespaces a
// tool that takes public reaches without it. The public namespaces are read
// after the managed ones, so a namespace the first list holds is in the
// second too; when they cannot be read, only the configured namespaces are
// answered, never a public namespace.
func (s *Service) privateManaged(ctx context.Context) []string {
	managed := s.Managed(ctx)
	if s.cfg.Tenants == nil {
		return managed
	}
	public, err := s.cfg.Tenants.PublicOwners(ctx)
	if err != nil {
		s.log.Warn("the public namespaces could not be listed; only the configured namespaces are read for this request", "error", err)
		return slices.Clone(s.cfg.ManagedNamespaces)
	}
	return slices.DeleteFunc(managed, func(ns string) bool {
		_, ok := public[ns]
		return ok
	})
}

// organizationPath is the organization's path of the site in mode commit
// (requireOrganizationPath), with the namespace it is of: the content path
// when the site is an organization namespace, and the public path,
// <content path>/public, when it is an organization's public namespace, the
// only target of its agents' files, which the Kustomization named after the
// namespace applies into it. Nil for any other site. The namespace is read by
// its name now, so one created since the list was read counts too, and so
// does one the configuration names.
//
// Without the organizations commit mode no path is known (Config.Tenants
// finds the namespace, Config.OrganizationContent names no path for it). A
// public namespace is then refused: no target would keep its files out of
// the content path. An organization namespace is an OrganizationNamespace
// without Content (pathless): a target that agent-manager finds stays, and
// one that the caller names is refused, as the public namespace is
// (noOrganizationsCommit), so that no pull request of an organization's agent
// opens where the organization's own Kustomization does not apply it.
func (s *Service) organizationPath(ctx context.Context, st *site) (*OrganizationNamespace, error) {
	if st.loc.IsSet() {
		return nil, nil
	}
	org, ok, err := s.organizationNamespace(ctx, st)
	if err != nil {
		return nil, err
	}
	if ok && org.Public {
		return &org, nil
	}
	if s.cfg.Tenants != nil {
		public, err := s.cfg.Tenants.Public(ctx, st.fluxNS)
		if err != nil {
			return nil, fmt.Errorf("%w: whether %s is a public namespace: %v; nothing was written", ErrUnsupported, st.fluxNS, err)
		}
		if public {
			return nil, noOrganizationsCommit(fmt.Sprintf("mode commit writes the public namespace %s into its organization's public path", st.fluxNS))
		}
		if !ok {
			held, err := s.cfg.Tenants.Holds(ctx, st.fluxNS)
			if err != nil {
				return nil, fmt.Errorf("%w: whether %s is an organization namespace: %v; nothing was written", ErrUnsupported, st.fluxNS, err)
			}
			if held {
				return &OrganizationNamespace{}, nil
			}
		}
	}
	if ok {
		return &org, nil
	}
	return nil, nil
}

// noOrganizationsCommit refuses, as unsupported, a write in mode commit whose
// target only the organizations commit mode names (tenants.commit.repository,
// --organizations-repository), on an installation without it. what states
// what the write needs, and ends with that path.
func noOrganizationsCommit(what string) error {
	return fmt.Errorf("%w: %s, which only the organizations commit mode names (tenants.commit.repository), and this installation has none: use mode apply; nothing was written", ErrUnsupported, what)
}
