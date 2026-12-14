package organizations

import (
	"context"
	"slices"

	"golang.org/x/sync/errgroup"
	authenticationv1 "k8s.io/api/authentication/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/giantswarm/agent-manager/internal/agents"
	"github.com/giantswarm/agent-manager/internal/kube"
)

// setMember sets Member on every listed organization that has a namespace,
// read as the caller: a SelfSubjectReview says who the API server
// authenticates them as, and the namespace's RoleBindings whether one names
// that user, one of their groups or their ServiceAccount, whatever it binds.
// A read that fails or is refused leaves Member nil (not known): it groups
// the listing and decides nothing.
func (s *Service) setMember(ctx context.Context, c kube.Client, listed []Listed) {
	if !slices.ContainsFunc(listed, func(l Listed) bool { return l.Namespace != "" }) {
		return
	}
	review, err := c.Typed().AuthenticationV1().SelfSubjectReviews().Create(ctx, &authenticationv1.SelfSubjectReview{}, metav1.CreateOptions{})
	if err != nil || review.Status.UserInfo.Username == "" {
		s.log.Debug("no caller identity for organization membership", agents.UserAttr(ctx), "error", err)
		return
	}
	user := review.Status.UserInfo
	var g errgroup.Group
	g.SetLimit(8)
	for i := range listed {
		ns := listed[i].Namespace
		if ns == "" {
			continue
		}
		g.Go(func() error {
			list, err := c.Dynamic().Resource(rbacGVR).Namespace(ns).List(ctx, metav1.ListOptions{})
			if err != nil {
				s.log.Debug("organization membership not read", agents.UserAttr(ctx), "namespace", ns, "error", err)
				return nil
			}
			bound := slices.ContainsFunc(list.Items, func(b unstructured.Unstructured) bool {
				return slices.ContainsFunc(bindingSubjects(&b), func(sub Subject) bool { return appliesToUser(user, sub, ns) })
			})
			listed[i].Member = &bound
			return nil
		})
	}
	_ = g.Wait()
}

// appliesToUser says whether sub, in a RoleBinding of namespace, names user,
// as Kubernetes RBAC matches subjects (appliesToUser in
// k8s.io/kubernetes/pkg/registry/rbac/validation): a User by name, a Group
// by one of the user's groups, a ServiceAccount by its username, in the
// binding's namespace when the subject names none.
func appliesToUser(user authenticationv1.UserInfo, sub Subject, namespace string) bool {
	switch sub.Kind {
	case rbacv1.UserKind:
		return sub.Name == user.Username
	case rbacv1.GroupKind:
		return slices.Contains(user.Groups, sub.Name)
	case rbacv1.ServiceAccountKind:
		ns := sub.Namespace
		if ns == "" {
			ns = namespace
		}
		return ns != "" && user.Username == "system:serviceaccount:"+ns+":"+sub.Name
	}
	return false
}
