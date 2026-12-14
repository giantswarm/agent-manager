package api

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	authenticationv1 "k8s.io/api/authentication/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	"github.com/giantswarm/agent-manager/internal/organizations"
)

const treasuryNS = "agents-treasury-z9y8x"

func orgRoleBinding(ns, name, clusterRole string, subjects ...map[string]any) *unstructured.Unstructured {
	subs := make([]any, len(subjects))
	for i, s := range subjects {
		subs[i] = s
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "RoleBinding",
		"metadata": map[string]any{"name": name, "namespace": ns},
		"roleRef":  map[string]any{"apiGroup": "rbac.authorization.k8s.io", "kind": "ClusterRole", "name": clusterRole},
		"subjects": subs,
	}}
}

func subject(kind, name string) map[string]any {
	return map[string]any{"kind": kind, "name": name, "apiGroup": "rbac.authorization.k8s.io"}
}

// answerWhoAmI answers the caller's SelfSubjectReview with user and groups,
// or with err.
func (f *orgFixture) answerWhoAmI(user string, groups []string, err error) {
	f.typed.PrependReactor("create", "selfsubjectreviews", func(k8stesting.Action) (bool, runtime.Object, error) {
		if err != nil {
			return true, nil, err
		}
		return true, &authenticationv1.SelfSubjectReview{Status: authenticationv1.SelfSubjectReviewStatus{
			UserInfo: authenticationv1.UserInfo{Username: user, Groups: groups},
		}}, nil
	})
}

func membershipsOf(t *testing.T, f *orgFixture) map[string]any {
	t.Helper()
	text, isErr := f.call(t, ToolListOrganizations, nil)
	require.False(t, isErr, text)
	out := map[string]any{}
	for _, o := range decode(t, text)["organizations"].([]any) {
		listed := o.(map[string]any)
		out[listed["name"].(string)] = listed["membership"]
	}
	return out
}

// A caller who reaches every organization (cluster-wide rights) gets all of
// them listed, and membership only where their user or one of their groups
// is bound to an organization role, the highest role winning. Bindings to
// other roles and ServiceAccount subjects are not membership.
func TestListOrganizationsSaysWhereTheCallerIsBound(t *testing.T) {
	f := newOrgFixture(t,
		organizationIn("billing", billingNS),
		organizationIn("treasury", treasuryNS),
		orgRoleBinding(orgNS, "organization-users", organizations.RoleUser, subject("Group", "team-a")),
		orgRoleBinding(orgNS, "organization-editors", organizations.RoleEditor, subject("User", "oidc:alice")),
		orgRoleBinding(billingNS, "organization-admins", organizations.RoleAdmin, subject("Group", "team-a")),
		orgRoleBinding(treasuryNS, "organization-admins", organizations.RoleAdmin, subject("Group", "team-b"),
			map[string]any{"kind": "ServiceAccount", "name": "alice", "namespace": treasuryNS}),
		orgRoleBinding(treasuryNS, "view", "view", subject("Group", "team-a")),
	)
	f.answerWhoAmI("oidc:alice", []string{"team-a", "system:authenticated"}, nil)

	require.Equal(t, map[string]any{
		"payments": map[string]any{"role": "editor", "via": "user", "subject": "oidc:alice"},
		"billing":  map[string]any{"role": "admin", "via": "group", "subject": "team-a"},
		"treasury": nil,
	}, membershipsOf(t, f))
}

// An organization the operator has not reported a namespace for yet, just
// after create_organization, has no role bindings to read: its spec.admins,
// which the operator binds to the admin role, say whether the caller is one.
func TestListOrganizationsReadsAPendingOrganizationsAdminsFromItsSpec(t *testing.T) {
	pending := organization("payments", nil)
	delete(pending.Object, "status")
	other := organization("billing", nil)
	delete(other.Object, "status")
	_ = unstructured.SetNestedSlice(other.Object, []any{map[string]any{"kind": "Group", "name": "billing-leads"}}, "spec", "admins")
	f := newOrgFixture(t, pending, other)
	f.answerWhoAmI("oidc:alice", []string{"payments-leads"}, nil)

	require.Equal(t, map[string]any{
		"payments": map[string]any{"role": "admin", "via": "group", "subject": "payments-leads"},
		"billing":  nil,
	}, membershipsOf(t, f))
}

// Membership groups the listing and decides nothing: when the API server
// does not say who the caller is, or a namespace's bindings cannot be read,
// the organizations are listed as before, without membership.
func TestListOrganizationsWithoutMembershipWhenItCannotBeRead(t *testing.T) {
	bound := orgRoleBinding(orgNS, "organization-users", organizations.RoleUser, subject("Group", "team-a"))

	t.Run("no identity", func(t *testing.T) {
		f := newOrgFixture(t, bound)
		f.answerWhoAmI("", nil, errors.New("selfsubjectreviews unavailable"))
		require.Equal(t, map[string]any{"payments": nil}, membershipsOf(t, f))
	})

	t.Run("bindings unreadable", func(t *testing.T) {
		f := newOrgFixture(t, bound, organizationIn("billing", billingNS),
			orgRoleBinding(billingNS, "organization-users", organizations.RoleUser, subject("Group", "team-a")))
		f.answerWhoAmI("oidc:alice", []string{"team-a"}, nil)
		f.dyn.PrependReactor("list", "rolebindings", func(a k8stesting.Action) (bool, runtime.Object, error) {
			if a.GetNamespace() == billingNS {
				return true, nil, errors.New("connection refused")
			}
			return false, nil, nil
		})
		require.Equal(t, map[string]any{
			"payments": map[string]any{"role": "user", "via": "group", "subject": "team-a"},
			"billing":  nil,
		}, membershipsOf(t, f))
	})
}
