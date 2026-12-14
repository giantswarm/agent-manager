package organizations

import (
	"context"
	"fmt"
	"slices"
	"strings"

	orgv1alpha1 "github.com/giantswarm/organization-operator/api/v1alpha1"
	"golang.org/x/sync/errgroup"
	authorizationv1 "k8s.io/api/authorization/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/giantswarm/agent-manager/internal/agents"
	"github.com/giantswarm/agent-manager/internal/kube"
)

// Permissions is what the caller may do with an organization, each the
// answer of a SelfSubjectAccessReview asked with the caller's own token.
type Permissions struct {
	// Manage: update the Organization, the right of
	// agent-platform:organizations-admin. A failed review
	// answers false: Manage and Member decide whether the organization is
	// listed at all.
	Manage bool `json:"manage"`
	// Member: list the Agents of its organization namespace, which every
	// organization role grants. A failed review answers false, as for
	// Manage.
	Member bool `json:"member"`
	// CreateAgents: create agents in its organization namespace, asked as
	// create on Flux HelmReleases (helm.toolkit.fluxcd.io) there: create_agent
	// writes the agent's HelmRelease in the organization namespace as the
	// caller, and helm-controller writes the Agent. It is the review
	// create_agent and get_info namespaces.managed ask (agents.CreateAccess),
	// so the three agree. agent-platform:editor and agent-platform:admin grant
	// it and agent-platform:user does not. False while it has no namespace;
	// nil, and left out of the answer, when its review failed: not known.
	CreateAgents *bool `json:"createAgents,omitempty"`
}

// Listed is one organization of list_organizations: its status, what the
// caller may do with it, and the rest of its summary only for a caller who
// manages it.
type Listed struct {
	Name        string `json:"name"`
	DisplayName string `json:"displayName,omitempty"`
	// Namespace is the organization namespace, once the operator created it.
	Namespace string `json:"namespace,omitempty"`
	// PublicNamespace is the organization's public namespace, once the
	// operator reported it. Whether the organization is listed, and its
	// permissions, are of the organization namespace alone: every person
	// reaches the public one.
	PublicNamespace string     `json:"publicNamespace,omitempty"`
	Orphaned        *Condition `json:"orphaned,omitempty"`
	Deleting        bool       `json:"deleting,omitempty"`
	// Membership is the caller's entry among the organization's members
	// (list_organization_members), the one with the highest role: the
	// caller's own organization. Absent where no role binding names the
	// caller or one of their groups, such as an organization they reach
	// through cluster-wide rights, and while MembershipKnown is false.
	// It grants and refuses nothing.
	Membership *Member `json:"membership,omitempty"`
	// Permissions is what the caller may do with it.
	Permissions Permissions `json:"permissions"`
	// Organization is the summary get_organization answers, for a caller
	// who manages it.
	Organization *Organization `json:"organization,omitempty"`
}

// Listing is list_organizations's answer.
type Listing struct {
	Organizations []Listed `json:"organizations"`
	// MembershipKnown: every organization's Membership was read, so one
	// without it is not the caller's own. False when the caller's identity
	// or a namespace's role bindings could not be read.
	MembershipKnown bool `json:"membershipKnown,omitempty"`
	// None tells a caller who manages and belongs to no organization who can
	// add them.
	None string `json:"none,omitempty"`
}

// List lists the organizations, the Organizations with the Agent Platform
// enabled, that the caller manages or belongs to. agent-manager's
// ServiceAccount reads the Organizations; for each, up to three
// SelfSubjectAccessReviews with the caller's own token, run concurrently,
// decide its Permissions, whether it is listed (manage or member) and what of
// it: the API server decides on the caller's identity. A review that fails
// answers no for manage and member, and leaves createAgents out (not known);
// a refused token fails the call. Whether Flux applies an organization the
// caller manages from git (gitops, gitOpsUnconfirmed) is update_organization's
// rule (organizationGate).
// Membership, read as the caller after the listing, says which
// organizations are the caller's own; it never changes what is listed.
func (s *Service) List(ctx context.Context) (*Listing, error) {
	if s.cfg.Namespaces == nil {
		if s.cfg.PlatformNamespace == "" {
			return nil, fmt.Errorf("%w: organization management is not configured", agents.ErrUnsupported)
		}
		return &Listing{Organizations: []Listed{}}, nil
	}
	objects, err := s.cfg.Namespaces.Organizations(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", agents.ErrUnsupported, err)
	}
	c, err := s.caller(ctx)
	if err != nil {
		return nil, err
	}
	permissions := make([]Permissions, len(objects))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(8)
	// ask answers one review into one flag; each flag is written by one
	// review only. A failed review answers no.
	ask := func(flag *bool, attributes authorizationv1.ResourceAttributes) {
		g.Go(func() error {
			allowed, _, err := s.allowed(gctx, c, attributes)
			*flag = allowed
			return err
		})
	}
	// askKnown answers one review into a flag that a failed review leaves
	// nil: not known.
	askKnown := func(flag **bool, attributes authorizationv1.ResourceAttributes) {
		g.Go(func() error {
			allowed, known, err := s.allowed(gctx, c, attributes)
			if known {
				*flag = &allowed
			}
			return err
		})
	}
	agentsGVR := s.kagentGVR("agents")
	for i := range objects {
		org, p := &objects[i], &permissions[i]
		ask(&p.Manage, authorizationv1.ResourceAttributes{
			Verb: "update", Group: GVR.Group, Resource: GVR.Resource, Name: org.Name,
		})
		// No namespace yet: nothing to belong to or create agents in.
		if ns := namespaceOf(org); ns != "" {
			ask(&p.Member, authorizationv1.ResourceAttributes{
				Namespace: ns, Verb: "list", Group: agentsGVR.Group, Resource: agentsGVR.Resource,
			})
			askKnown(&p.CreateAgents, agents.CreateAccess(s.cfg.HelmReleaseAPIVersion, ns))
		} else {
			p.CreateAgents = new(bool)
		}
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	out := &Listing{Organizations: []Listed{}}
	// One gate for the listing: one read of each Kustomization, as the
	// caller and, in the organizations' Flux namespace, as agent-manager's
	// ServiceAccount, for every organization it reports gitops of.
	gate := s.organizationGate(c)
	var listedObjects []*orgv1alpha1.Organization
	for i := range objects {
		p := permissions[i]
		if !p.Manage && !p.Member {
			continue
		}
		// gitops is in the summary of a caller who manages it alone.
		var flux fluxState
		if p.Manage {
			flux = gate.state(ctx, organizationRef(&objects[i]))
		}
		summary := s.summary(&objects[i], flux)
		listed := Listed{
			Name: summary.Name, DisplayName: summary.DisplayName, Namespace: summary.Namespace, PublicNamespace: summary.PublicNamespace,
			Orphaned: summary.Orphaned, Deleting: summary.Deleting, Permissions: p,
		}
		if p.Manage {
			listed.Organization = &summary
		}
		out.Organizations = append(out.Organizations, listed)
		listedObjects = append(listedObjects, &objects[i])
	}
	out.MembershipKnown = s.memberships(ctx, c, out.Organizations, listedObjects)
	slices.SortFunc(out.Organizations, func(a, b Listed) int {
		return strings.Compare(a.Name, b.Name)
	})
	if len(out.Organizations) == 0 {
		out.None = fmt.Sprintf("you manage and belong to no organization: an admin of an organization adds you (add_organization_member), or someone with %s creates one with you as its first admin", RoleOrganizationsAdmin)
	}
	return out, nil
}

// allowed asks the API server whether the caller may do what attributes
// name (decide); known is false when the review failed. A refused token is
// an error; any other failure is logged and answers allowed and known false.
func (s *Service) allowed(ctx context.Context, c kube.Client, attributes authorizationv1.ResourceAttributes) (allowed, known bool, err error) {
	allowed, err = decide(ctx, c, attributes)
	if apierrors.IsUnauthorized(err) {
		// No review answers, and "no organization" would be the wrong
		// answer. The error names nothing the ServiceAccount found.
		return false, false, errTokenRefused
	}
	if err != nil {
		s.log.Debug("access review failed", agents.UserAttr(ctx), "namespace", attributes.Namespace, "verb", attributes.Verb, "resource", attributes.Resource, "error", err)
		return false, false, nil
	}
	return allowed, true, nil
}
