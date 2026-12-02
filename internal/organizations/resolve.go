package organizations

import (
	"context"
	"fmt"

	orgv1alpha1 "github.com/giantswarm/organization-operator/api/v1alpha1"
	authorizationv1 "k8s.io/api/authorization/v1"

	"github.com/giantswarm/agent-manager/internal/agents"
)

// Every tool takes an organization by its name, the name of its
// Organization, and never its namespace: Resolve finds the namespace in the
// Organization's status, the organization namespace in the agentPlatform
// entry of status.namespaces and the public namespace in
// status.capabilities.agentPlatform.publicNamespace.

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

// SpaceLabel, set to SpacePublic, is the label agent-platform-operator puts
// on an organization's public namespace, public-agents-<name>, beside the
// organization's name and UID; the organization namespace carries no
// SpaceLabel. Only the operator sets it. They are agent-platform-operator's
// v1alpha1.SpaceLabel and v1alpha1.SpacePublic, which its v0.7.0 adds;
// agent-manager's module pins an earlier release.
const (
	SpaceLabel  = "agent-platform.giantswarm.io/space"
	SpacePublic = "public"
)

// errOrganizationNotFound answers an organization that does not exist and
// one the caller has no right in alike, as get_organization does: the
// answer never tells the caller that an organization it may not see exists.
func errOrganizationNotFound(name string) error {
	return fmt.Errorf("%w: organization %s not found; list_organizations lists yours", agents.ErrNotFound, name)
}

// errAgentPlatformNotEnabled answers an Organization whose Agent Platform
// is not enabled: one that never had the switch on, or one whose switch is
// off although the agent-platform chart's admission policy refuses a
// switch-off. No tool writes there.
func errAgentPlatformNotEnabled(name string) error {
	return fmt.Errorf("%w: the Agent Platform is not enabled for organization %s (its Organization's spec.capabilities.agentPlatform.enabled is not true); nothing was written", agents.ErrConflict, name)
}

// errOrganizationNotReady answers an organization whose namespace of space
// agent-platform-operator has not reported yet, or whose reported namespace
// does not carry the labels the operator puts on it.
func errOrganizationNotReady(name string, space Space) error {
	if space == Public {
		return fmt.Errorf("%w: organization %s is not ready yet: agent-platform-operator has not reported its public namespace (status.capabilities.agentPlatform.publicNamespace); nothing was written, try again shortly", agents.ErrConflict, name)
	}
	return fmt.Errorf("%w: organization %s is not ready yet: agent-platform-operator has not reported its namespace (the agentPlatform entry of status.namespaces); nothing was written, try again shortly", agents.ErrConflict, name)
}

// errNoSpace refuses a call that did not choose a namespace of the
// organization: a programming error, never a fallback to either.
func errNoSpace(name string) error {
	return fmt.Errorf("%w: organization %s: no namespace was chosen (private or public); nothing was read", agents.ErrInvalid, name)
}

// Resolve finds the namespace of space of the organization name, the one its
// Organization reports in its status (namespaceIn): the organization
// namespace or the public namespace, which agent-platform-operator keeps and
// labels. It answers not found for an Organization that does not exist and
// for one the caller is not admitted to (visible), a conflict for one with
// the Agent Platform switched off, and a conflict for one whose namespace of
// space is not reported yet, or does not carry that Organization's labels:
// its name and, where the label is set, its UID, and SpaceLabel exactly on
// the public one. Only the namespace the call goes to is checked: a call to
// the organization namespace answers as before the public namespace existed.
func (s *Service) Resolve(ctx context.Context, name string, space Space) (Namespace, error) {
	if s.cfg.Namespaces == nil {
		return Namespace{}, fmt.Errorf("%w: organization management is disabled", agents.ErrUnsupported)
	}
	if space != Private && space != Public {
		return Namespace{}, errNoSpace(name)
	}
	if name == "" {
		return Namespace{}, invalidf("organization (the name of its Organization) is required; list_organizations lists yours")
	}
	org, ok, err := s.cfg.Namespaces.Organization(ctx, name)
	if err != nil {
		return Namespace{}, fmt.Errorf("%w: %v", agents.ErrUnsupported, err)
	}
	if !ok {
		return Namespace{}, errOrganizationNotFound(name)
	}
	visible, err := s.visible(ctx, org, space)
	if err != nil {
		return Namespace{}, err
	}
	if !visible {
		return Namespace{}, errOrganizationNotFound(name)
	}
	if !agentPlatformEnabled(org) {
		return Namespace{}, errAgentPlatformNotEnabled(name)
	}
	reported := namespaceIn(org, space)
	if reported == "" {
		return Namespace{}, errOrganizationNotReady(name, space)
	}
	ns, ok, err := s.cfg.Namespaces.Get(ctx, reported)
	if err != nil {
		return Namespace{}, fmt.Errorf("%w: %v", agents.ErrUnsupported, err)
	}
	// The namespace must be the one the operator keeps for this very
	// Organization in this space. A namespace of an earlier organization of
	// the same name, of another one, or of the other space is not written
	// into.
	if !ok || !ns.keptFor(org, space) {
		return Namespace{}, errOrganizationNotReady(name, space)
	}
	return ns, nil
}

// keptFor reports whether ns carries the labels agent-platform-operator puts
// on org's namespace of space: org's name, its UID where both are known, and
// SpaceLabel set to SpacePublic on the public namespace and absent on the
// organization namespace.
func (ns Namespace) keptFor(org *orgv1alpha1.Organization, space Space) bool {
	if ns.Organization != org.Name || (ns.OrganizationUID != "" && org.UID != "" && ns.OrganizationUID != string(org.UID)) {
		return false
	}
	if space == Public {
		return ns.Public
	}
	return !ns.spaced
}

// visible reports whether the caller is admitted to org's namespace of
// space: it manages the Organization (update), or it may list the Agents of
// that namespace. Both are asked as the caller. For the organization
// namespace it is the rule list_organizations lists an organization by; for
// the public namespace, every person the operator binds there passes it.
func (s *Service) visible(ctx context.Context, org *orgv1alpha1.Organization, space Space) (bool, error) {
	c, err := s.caller(ctx)
	if err != nil {
		return false, err
	}
	if ns := namespaceIn(org, space); ns != "" {
		agentsGVR := s.kagentGVR("agents")
		member, _, err := s.allowed(ctx, c, authorizationv1.ResourceAttributes{Namespace: ns, Verb: "list", Group: agentsGVR.Group, Resource: agentsGVR.Resource})
		if err != nil || member {
			return member, err
		}
	}
	manage, _, err := s.allowed(ctx, c, authorizationv1.ResourceAttributes{Verb: "update", Group: GVR.Group, Resource: GVR.Resource, Name: org.Name})
	return manage, err
}

// OrganizationOfNamespace reports whether ns is a namespace of an
// organization, by the labels agent-platform-operator puts on it, whether it
// is the organization's public namespace, and the organization's name. A
// public namespace's organization is named to every caller: every person
// reaches it. An organization namespace's is named only to a caller admitted
// to it (Resolve's rule): for any other caller the name is empty, so the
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
	org, exists, err := s.cfg.Namespaces.Organization(ctx, found.Organization)
	if err != nil {
		// The caller's right in the organization is not known yet: the
		// answer does not name it, the log does.
		s.log.Warn("the Organization of an organization namespace could not be read", agents.UserAttr(ctx), fieldNamespace, ns, "error", err)
		return "", false, false, fmt.Errorf("%w: the organization of namespace %s could not be read; try again shortly", agents.ErrUnsupported, ns)
	}
	if !exists {
		return "", false, true, nil
	}
	visible, err := s.visible(ctx, org, Private)
	if err != nil || !visible {
		return "", false, true, err
	}
	return found.Organization, false, true, nil
}

// organization resolves an organization argument of a call to space: Resolve.
func (s *Service) organization(ctx context.Context, name string, space Space) (Namespace, error) {
	return s.Resolve(ctx, name, space)
}
