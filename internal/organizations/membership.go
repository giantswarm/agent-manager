package organizations

import (
	"context"
	"slices"

	"golang.org/x/sync/errgroup"
	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/giantswarm/agent-manager/internal/agents"
	"github.com/giantswarm/agent-manager/internal/kube"
)

// members sets Member on every listed organization that has a namespace,
// read as the caller: a SelfSubjectReview says who the API server
// authenticates them as, and the namespace's bindings to the organization
// roles (what list_organization_members lists) whether one names that user,
// one of their groups or their ServiceAccount. A read that fails or is
// refused leaves Member nil (not known): it groups the listing and decides
// nothing.
func (s *Service) members(ctx context.Context, c kube.Client, listed []Listed) {
	if !slices.ContainsFunc(listed, func(l Listed) bool { return l.Namespace != "" }) {
		return
	}
	review, err := c.Typed().AuthenticationV1().SelfSubjectReviews().Create(ctx, &authenticationv1.SelfSubjectReview{}, metav1.CreateOptions{})
	if err != nil || review.Status.UserInfo.Username == "" {
		s.log.Debug("no caller identity for organization membership", agents.UserAttr(ctx), "error", err)
		return
	}
	who := review.Status.UserInfo
	var g errgroup.Group
	g.SetLimit(8)
	for i := range listed {
		ns := listed[i].Namespace
		if ns == "" {
			continue
		}
		g.Go(func() error {
			bindings, err := s.roleBindings(ctx, c, ns, wayMemberRead(ns))
			if err != nil {
				s.log.Debug("organization membership not read", agents.UserAttr(ctx), "namespace", ns, "error", err)
				return nil
			}
			bound := slices.ContainsFunc(bindings, func(b roleBindingOf) bool {
				return slices.ContainsFunc(bindingSubjects(&b.obj), func(sub Subject) bool { return names(sub, who) })
			})
			listed[i].Member = &bound
			return nil
		})
	}
	_ = g.Wait()
}

// names says whether sub names who, as RBAC matches a subject: a User by
// name, a Group by one of who's groups, a ServiceAccount by its username.
func names(sub Subject, who authenticationv1.UserInfo) bool {
	switch sub.Kind {
	case "User":
		return sub.Name == who.Username
	case "Group":
		return slices.Contains(who.Groups, sub.Name)
	case "ServiceAccount":
		return who.Username == "system:serviceaccount:"+sub.Namespace+":"+sub.Name
	}
	return false
}
