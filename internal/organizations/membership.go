package organizations

import (
	"context"
	"fmt"

	"golang.org/x/sync/errgroup"
	authenticationv1 "k8s.io/api/authentication/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	orgv1alpha1 "github.com/giantswarm/organization-operator/api/v1alpha1"

	"github.com/giantswarm/agent-manager/internal/agents"
	"github.com/giantswarm/agent-manager/internal/kube"
)

// roleRank orders the organization roles: the caller's membership is the
// member entry with the highest.
var roleRank = map[string]int{"user": 1, "editor": 2, roleAdminShort: 3}

// identity is the caller as the API server authenticates them: the user and
// groups RBAC matches binding subjects against.
type identity struct {
	user   string
	groups map[string]bool
}

// whoAmI is the caller's identity from a SelfSubjectReview with their own
// token (authentication.k8s.io/v1, what kubectl auth whoami asks); ok is
// false when it names no user.
func whoAmI(ctx context.Context, c kube.Client) (identity, bool, error) {
	review, err := c.Typed().AuthenticationV1().SelfSubjectReviews().Create(ctx, &authenticationv1.SelfSubjectReview{}, metav1.CreateOptions{})
	if err != nil {
		return identity{}, false, err
	}
	info := review.Status.UserInfo
	if info.Username == "" {
		return identity{}, false, nil
	}
	groups := make(map[string]bool, len(info.Groups))
	for _, g := range info.Groups {
		groups[g] = true
	}
	return identity{user: info.Username, groups: groups}, true, nil
}

// names says whether the binding subject of m names who, as RBAC matches
// subjects: a User or a Group by name, a ServiceAccount by the username
// the API server gives it (system:serviceaccount:<namespace>:<name>).
func (who identity) names(m Member) bool {
	switch m.Kind {
	case "User":
		return m.Name == who.user
	case "Group":
		return who.groups[m.Name]
	case "ServiceAccount":
		return fmt.Sprintf("system:serviceaccount:%s:%s", m.Namespace, m.Name) == who.user
	}
	return false
}

// callerMember is the entry of members that names who with the highest
// role, the first of equals; nil when none names them.
func callerMember(members []Member, who identity) *Member {
	var best *Member
	for i := range members {
		if who.names(members[i]) && (best == nil || roleRank[members[i].Role] > roleRank[best.Role]) {
			best = &members[i]
		}
	}
	if best == nil {
		return nil
	}
	m := *best
	return &m
}

// memberships sets the caller's Membership on every listed organization,
// objects[i] being the Organization of listed[i], and answers whether every
// one is known. It reads as the caller: a SelfSubjectReview, then each
// organization namespace's role bindings, which every organization role may
// list (wayMemberRead), so a refused read means the caller holds no role
// there. One the caller is no member of (permissions.member, which every
// organization role grants) holds none either. One without its namespace
// yet has its spec.admins, which agent-platform-operator binds to the admin
// role. Any other failure is logged and answers false: membership groups
// the listing and decides nothing.
func (s *Service) memberships(ctx context.Context, c kube.Client, listed []Listed, objects []*orgv1alpha1.Organization) bool {
	if len(listed) == 0 {
		return true
	}
	who, ok, err := whoAmI(ctx, c)
	if err != nil || !ok {
		s.log.Debug("no caller identity for organization membership", agents.UserAttr(ctx), "error", err)
		return false
	}
	known := make([]bool, len(listed))
	var g errgroup.Group
	g.SetLimit(8)
	for i := range listed {
		ns := listed[i].Namespace
		switch {
		case ns == "":
			listed[i].Membership = callerMember(adminMembers(objects[i]), who)
			known[i] = true
		case !listed[i].Permissions.Member:
			known[i] = true
		default:
			g.Go(func() error {
				bindings, err := memberBindings(ctx, c.Dynamic(), ns)
				switch {
				case apierrors.IsForbidden(err):
					known[i] = true
				case err != nil:
					s.log.Debug("organization membership not read", agents.UserAttr(ctx), "namespace", ns, "error", err)
				default:
					listed[i].Membership = callerMember(members(bindings), who)
					known[i] = true
				}
				return nil
			})
		}
	}
	_ = g.Wait()
	for _, k := range known {
		if !k {
			return false
		}
	}
	return true
}

// adminMembers are the Organization's spec.admins as the members
// agent-platform-operator binds them to: the admin role, in organization-admins.
func adminMembers(org *orgv1alpha1.Organization) []Member {
	out := make([]Member, 0, len(org.Spec.Admins))
	for _, a := range adminSubjects(org) {
		out = append(out, Member{Kind: a.Kind, Name: a.Name, Role: roleAdminShort, Binding: adminsBinding, From: adminsFrom})
	}
	return out
}

func adminSubjects(org *orgv1alpha1.Organization) []Subject {
	out := make([]Subject, 0, len(org.Spec.Admins))
	for _, a := range org.Spec.Admins {
		out = append(out, Subject{Kind: a.Kind, Name: a.Name})
	}
	return out
}
