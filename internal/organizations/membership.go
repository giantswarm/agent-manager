package organizations

import (
	"context"

	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"

	"github.com/giantswarm/agent-manager/internal/agents"
	"github.com/giantswarm/agent-manager/internal/kube"
)

// Membership is how the caller is bound in an organization's role bindings:
// the role, and the subject that names them. It says which organizations are
// the caller's own, not what the caller may do there: a caller with
// cluster-wide rights reaches organizations they are not bound in, and those
// are listed without it.
type Membership struct {
	// Role is admin, editor or user, the highest the caller is bound to.
	Role string `json:"role"`
	// Via is user or group: what kind of subject names the caller.
	Via string `json:"via"`
	// Subject is the user or group the binding names.
	Subject string `json:"subject"`
}

// roleRank orders the roles for "highest role wins".
var roleRank = map[string]int{"user": 1, "editor": 2, roleAdminShort: 3}

// identity is the caller as the API server authenticates them.
type identity struct {
	user   string
	groups map[string]bool
}

// whoAmI asks the API server who the caller is (a SelfSubjectReview with the
// caller's own token): the same user and groups RBAC matches bindings
// against. ok is false when it gave no answer.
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

// membershipIn is the caller's membership in organization namespace ns, read
// from its role bindings with dyn, the ServiceAccount's client: a member role
// does not always hold list on RoleBindings. Users and groups match by name,
// as RBAC matches them; ServiceAccount subjects are not people and are
// skipped. nil when the caller is not bound there.
func membershipIn(ctx context.Context, dyn dynamic.Interface, ns string, who identity) (*Membership, error) {
	bindings, err := memberBindings(ctx, dyn, ns)
	if err != nil {
		return nil, err
	}
	var best *Membership
	for _, b := range bindings {
		for _, sub := range bindingSubjects(&b.obj) {
			var m *Membership
			switch {
			case sub.Kind == "User" && sub.Name == who.user:
				m = &Membership{Role: b.role, Via: "user", Subject: sub.Name}
			case sub.Kind == "Group" && who.groups[sub.Name]:
				m = &Membership{Role: b.role, Via: "group", Subject: sub.Name}
			default:
				continue
			}
			if best == nil || roleRank[m.Role] > roleRank[best.Role] {
				best = m
			}
		}
	}
	return best, nil
}

// memberships fills in the caller's membership of every listed organization
// that has a namespace. A failed SelfSubjectReview or binding read leaves
// membership out and is logged: it groups the listing and decides nothing.
func (s *Service) memberships(ctx context.Context, c kube.Client, listed []Listed) {
	if s.cfg.Namespaces == nil || len(listed) == 0 {
		return
	}
	who, ok, err := whoAmI(ctx, c)
	if err != nil || !ok {
		s.log.Debug("no caller identity for organization membership", agents.UserAttr(ctx), "error", err)
		return
	}
	for i := range listed {
		ns := listed[i].Namespace
		if ns == "" {
			continue
		}
		m, err := membershipIn(ctx, s.cfg.Namespaces.dyn, ns, who)
		if err != nil {
			s.log.Debug("organization membership not read", agents.UserAttr(ctx), "namespace", ns, "error", err)
			continue
		}
		listed[i].Membership = m
	}
}
