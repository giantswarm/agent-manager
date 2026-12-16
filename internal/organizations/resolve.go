package organizations

import (
	"context"
	"errors"
	"fmt"

	"github.com/giantswarm/mcp-toolkit/k8s/organization"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/giantswarm/agent-manager/internal/agents"
)

// Every tool takes an organization by its name, the name of its
// Organization, and never its namespace: Resolve finds the namespace with
// mcp-toolkit's organization.Resolver, from the Organization's status and
// the labels agent-platform-operator puts on the namespace.

// Space is which of an organization's two namespaces a call goes to: its
// organization namespace (Private), which its members reach, or its public
// namespace (Public), where it shares agents and MCP servers with every
// person on the installation. Resolve takes it as a required argument and
// refuses the zero value, so no call reaches the organization namespace by
// leaving the choice out.
type Space string

const (
	Private Space = "private"
	Public  Space = "public"
)

// SpaceOf is the Space of a tool's public argument.
func SpaceOf(public bool) Space {
	if public {
		return Public
	}
	return Private
}

// errOrganizationNotFound answers an organization that does not exist and
// one the caller has no right in alike, as get_organization does: the
// answer never tells the caller that an organization it may not see exists.
func errOrganizationNotFound(name string) error {
	return fmt.Errorf("%w: organization %s not found; list_organizations lists yours", agents.ErrNotFound, name)
}

// errNoSpace refuses a call that did not choose a namespace of the
// organization: a programming error, never a fallback to either.
func errNoSpace(name string) error {
	return fmt.Errorf("%w: organization %s: no namespace was chosen (private or public); nothing was read", agents.ErrInvalid, name)
}

// Resolve finds the namespace of space of the organization name with
// organization.Resolver: the one its Organization's status reports, carrying
// that Organization's name and UID labels, and SpaceLabel exactly on the
// public one. The caller is authorized when it may list the Agents there or
// update the Organization. It answers not found for an Organization that
// does not exist and for one the caller is not authorized for, and a
// conflict for one with the Agent Platform off or a namespace not ready.
func (s *Service) Resolve(ctx context.Context, name string, space Space) (Namespace, error) {
	if s.cfg.Namespaces == nil {
		return Namespace{}, fmt.Errorf("%w: organization management is disabled", agents.ErrUnsupported)
	}
	if space != Private && space != Public {
		return Namespace{}, errNoSpace(name)
	}
	found, err := s.resolve(ctx, name, space)
	if err != nil {
		return Namespace{}, resolveError(name, err)
	}
	ns, _ := s.cfg.Namespaces.of(found)
	return ns, nil
}

// resolve asks organization.Resolver as the caller, with agent-manager's own
// clients reading the Organization and the namespace.
func (s *Service) resolve(ctx context.Context, name string, space Space) (*corev1.Namespace, error) {
	c, err := s.caller(ctx)
	if err != nil {
		return nil, err
	}
	n := s.cfg.Namespaces
	resolver := organization.Resolver{
		Dynamic:            n.dyn,
		Clientset:          n.typed,
		MemberResource:     s.kagentGVR("agents").GroupResource(),
		ReservedNamespaces: []string{n.platform},
	}
	return resolver.Resolve(ctx, callerAuthorizer(c), name, space == Public)
}

// resolveError is agent-manager's answer to an error of resolve.
func resolveError(name string, err error) error {
	switch {
	case apierrors.IsUnauthorized(err):
		return errTokenRefused
	case errors.Is(err, organization.ErrNotFound):
		return errOrganizationNotFound(name)
	case errors.Is(err, organization.ErrInvalid):
		return fmt.Errorf("%w: %v; list_organizations lists yours", agents.ErrInvalid, err)
	case errors.Is(err, organization.ErrConflict):
		return fmt.Errorf("%w: %v", agents.ErrConflict, err)
	case errors.Is(err, organization.ErrUnavailable):
		return fmt.Errorf("%w: %v", agents.ErrUnsupported, err)
	default:
		return err
	}
}

// member reports whether the caller is authorized for the organization
// namespace of the organization name. organization.Resolver decides
// authorization first and answers ErrNotFound to any caller it does not
// authorize, so every other answer, a conflict included, means it does.
func (s *Service) member(ctx context.Context, name string) (bool, error) {
	_, err := s.resolve(ctx, name, Private)
	switch {
	case err == nil, errors.Is(err, organization.ErrConflict):
		return true, nil
	case errors.Is(err, organization.ErrNotFound):
		return false, nil
	default:
		return false, resolveError(name, err)
	}
}

// OrganizationOfNamespace reports whether ns is a namespace of an
// organization, by the labels agent-platform-operator puts on it, whether it
// is the organization's public namespace, and the organization's name. A
// public namespace's organization is named to every caller: every person
// reaches it. An organization namespace's is named only to a caller
// authorized for it (member): for any other caller the name is empty, so the
// answer never names an organization the caller may not see. ok is false for
// any other namespace, and when organizations are not served.
func (s *Service) OrganizationOfNamespace(ctx context.Context, ns string) (name string, public, ok bool, err error) {
	if s == nil || s.cfg.Namespaces == nil || ns == "" {
		return "", false, false, nil
	}
	found, ok, err := s.cfg.Namespaces.Get(ctx, ns)
	if err != nil {
		return "", false, false, fmt.Errorf("%w: %v", agents.ErrUnsupported, err)
	}
	if !ok {
		return "", false, false, nil
	}
	if found.Public {
		return found.Organization, true, true, nil
	}
	member, err := s.member(ctx, found.Organization)
	if err != nil {
		// The caller's right in the organization is not known yet: the
		// answer does not name it, the log does.
		s.log.Warn("the caller's right in the organization of an organization namespace could not be decided", agents.UserAttr(ctx), fieldNamespace, ns, "error", err)
		return "", false, false, fmt.Errorf("%w: the organization of namespace %s could not be read; try again shortly", agents.ErrUnsupported, ns)
	}
	if !member {
		return "", false, true, nil
	}
	return found.Organization, false, true, nil
}

// organization resolves an organization argument of a call to space: Resolve.
func (s *Service) organization(ctx context.Context, name string, space Space) (Namespace, error) {
	return s.Resolve(ctx, name, space)
}
