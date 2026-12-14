package api

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	authenticationv1 "k8s.io/api/authentication/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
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

// membershipsOf calls list_organizations and answers each organization's
// membership, by name, and the listing's membershipKnown.
func membershipsOf(t *testing.T, f *orgFixture) (map[string]any, bool) {
	t.Helper()
	text, isErr := f.call(t, ToolListOrganizations, nil)
	require.False(t, isErr, text)
	listing := decode(t, text)
	out := map[string]any{}
	for _, o := range listing["organizations"].([]any) {
		listed := o.(map[string]any)
		out[listed["name"].(string)] = listed["membership"]
	}
	known, _ := listing["membershipKnown"].(bool)
	return out, known
}

func member(kind, name, role, binding string) map[string]any {
	return map[string]any{"kind": kind, "name": name, "role": role, "binding": binding}
}

// A caller who reaches every organization (cluster-wide rights) gets all of
// them listed, and membership only where a binding to an organization role
// names their user, one of their groups or their ServiceAccount, the highest
// role winning, as list_organization_members lists that member. Bindings to
// other roles are not membership.
func TestListOrganizationsSaysWhereTheCallerIsAMember(t *testing.T) {
	f := newOrgFixture(t,
		organizationIn("billing", billingNS),
		organizationIn("treasury", treasuryNS),
		organizationIn("robots", "agents-robots-q1w2e"),
		orgRoleBinding(orgNS, "organization-users", organizations.RoleUser, subject("Group", "team-a")),
		orgRoleBinding(orgNS, "organization-editors", organizations.RoleEditor, subject("User", "oidc:alice")),
		orgRoleBinding(billingNS, "organization-admins", organizations.RoleAdmin, subject("Group", "team-a")),
		orgRoleBinding(treasuryNS, "organization-admins", organizations.RoleAdmin, subject("Group", "team-b"),
			map[string]any{"kind": "ServiceAccount", "name": "alice", "namespace": treasuryNS}),
		orgRoleBinding(treasuryNS, "view", "view", subject("Group", "team-a")),
	)
	f.answerWhoAmI("oidc:alice", []string{"team-a", "system:authenticated"}, nil)

	got, known := membershipsOf(t, f)
	require.True(t, known)
	billing := member("Group", "team-a", "admin", "organization-admins")
	billing["from"] = "the Organization's spec.admins, which agent-platform-operator binds to agent-platform:admin; update_organization (adminGroups, adminUsers) changes them"
	require.Equal(t, map[string]any{
		"payments": member("User", "oidc:alice", "editor", "organization-editors"),
		"billing":  billing,
		"treasury": nil,
		"robots":   nil,
	}, got)
}

// A ServiceAccount caller is matched by the username the API server gives it.
func TestListOrganizationsMatchesAServiceAccountCaller(t *testing.T) {
	f := newOrgFixture(t,
		orgRoleBinding(orgNS, "organization-users", organizations.RoleUser,
			map[string]any{"kind": "ServiceAccount", "name": "triage", "namespace": orgNS}),
	)
	f.answerWhoAmI(fmt.Sprintf("system:serviceaccount:%s:triage", orgNS), nil, nil)

	got, known := membershipsOf(t, f)
	require.True(t, known)
	sa := member("ServiceAccount", "triage", "user", "organization-users")
	sa["namespace"] = orgNS
	require.Equal(t, map[string]any{"payments": sa}, got)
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

	got, known := membershipsOf(t, f)
	require.True(t, known)
	admin := member("Group", "payments-leads", "admin", "organization-admins")
	admin["from"] = "the Organization's spec.admins, which agent-platform-operator binds to agent-platform:admin; update_organization (adminGroups, adminUsers) changes them"
	require.Equal(t, map[string]any{"payments": admin, "billing": nil}, got)
}

// The role bindings are read as the caller. Every organization role may list
// them, so a refused read is no membership, still known. When the API server
// does not say who the caller is, or a read fails otherwise, the
// organizations are listed as before and membershipKnown is false.
func TestListOrganizationsMembershipReadAsTheCaller(t *testing.T) {
	bound := orgRoleBinding(orgNS, "organization-users", organizations.RoleUser, subject("Group", "team-a"))
	refuseIn := func(f *orgFixture, ns string, err error) {
		f.dyn.PrependReactor("list", "rolebindings", func(a k8stesting.Action) (bool, runtime.Object, error) {
			if a.GetNamespace() == ns {
				return true, nil, err
			}
			return false, nil, nil
		})
	}
	withBilling := func() *orgFixture {
		f := newOrgFixture(t, bound, organizationIn("billing", billingNS),
			orgRoleBinding(billingNS, "organization-users", organizations.RoleUser, subject("Group", "team-a")))
		f.answerWhoAmI("oidc:alice", []string{"team-a"}, nil)
		return f
	}

	t.Run("refused read", func(t *testing.T) {
		f := withBilling()
		refuseIn(f, billingNS, apierrors.NewForbidden(schema.GroupResource{Group: "rbac.authorization.k8s.io", Resource: "rolebindings"}, "", errors.New("RBAC: access denied")))
		got, known := membershipsOf(t, f)
		require.True(t, known)
		require.Equal(t, map[string]any{"payments": member("Group", "team-a", "user", "organization-users"), "billing": nil}, got)
	})

	t.Run("no identity", func(t *testing.T) {
		f := newOrgFixture(t, bound)
		f.answerWhoAmI("", nil, errors.New("selfsubjectreviews unavailable"))
		got, known := membershipsOf(t, f)
		require.False(t, known)
		require.Equal(t, map[string]any{"payments": nil}, got)
	})

	t.Run("failed read", func(t *testing.T) {
		f := withBilling()
		refuseIn(f, billingNS, errors.New("connection refused"))
		got, known := membershipsOf(t, f)
		require.False(t, known)
		require.Equal(t, map[string]any{"payments": member("Group", "team-a", "user", "organization-users"), "billing": nil}, got)
	})
}
