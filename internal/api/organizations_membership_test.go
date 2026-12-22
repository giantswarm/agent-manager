package api

import (
	"errors"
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

// membersOf calls list_organizations and answers each organization's
// member, by name: true, false or nil when it is left out.
func membersOf(t *testing.T, f *orgFixture) map[string]any {
	t.Helper()
	text, isErr := f.call(t, ToolListOrganizations, nil)
	require.False(t, isErr, text)
	out := map[string]any{}
	for _, o := range decode(t, text)["organizations"].([]any) {
		listed := o.(map[string]any)
		out[listed["name"].(string)] = listed["member"]
	}
	return out
}

// A caller who reaches every organization (cluster-wide rights) gets all of
// them listed, and member true only where a RoleBinding in the organization
// namespace names their user or one of their groups, whatever role it binds.
// A ServiceAccount that only shares the user's name is not the caller.
func TestListOrganizationsSaysWhereTheCallerIsAMember(t *testing.T) {
	f := newOrgFixture(t,
		organizationIn("billing", billingNS),
		organizationIn("treasury", treasuryNS),
		organizationIn("robots", "agents-robots-q1w2e"),
		orgRoleBinding(orgNS, "organization-editors", organizations.RoleEditor, subject("User", "oidc:alice")),
		orgRoleBinding(billingNS, "debug", "view", subject("Group", "team-a")),
		orgRoleBinding(treasuryNS, "organization-admins", organizations.RoleAdmin, subject("Group", "team-b"),
			map[string]any{"kind": "ServiceAccount", "name": "alice", "namespace": treasuryNS}),
	)
	f.answerWhoAmI("oidc:alice", []string{"team-a", "system:authenticated"}, nil)

	require.Equal(t, map[string]any{"payments": true, "billing": true, "treasury": false, "robots": false}, membersOf(t, f))
}

// A ServiceAccount caller is a member where a RoleBinding names it, as RBAC
// matches it: by system:serviceaccount:<ns>:<name>.
func TestListOrganizationsServiceAccountMember(t *testing.T) {
	f := newOrgFixture(t,
		organizationIn("treasury", treasuryNS),
		orgRoleBinding(treasuryNS, "automation", "view",
			map[string]any{"kind": "ServiceAccount", "name": "bot", "namespace": "automation"}),
	)
	f.answerWhoAmI("system:serviceaccount:automation:bot", []string{"system:serviceaccounts"}, nil)

	require.Equal(t, map[string]any{"payments": false, "treasury": true}, membersOf(t, f))
}

// A ServiceAccount subject that names no namespace is one of the binding's
// namespace, as RBAC reads it.
func TestListOrganizationsServiceAccountOfTheBindingsNamespace(t *testing.T) {
	f := newOrgFixture(t,
		organizationIn("treasury", treasuryNS),
		orgRoleBinding(treasuryNS, "automation", "view", map[string]any{"kind": "ServiceAccount", "name": "bot"}),
	)
	f.answerWhoAmI("system:serviceaccount:"+treasuryNS+":bot", nil, nil)

	require.Equal(t, map[string]any{"payments": false, "treasury": true}, membersOf(t, f))
}

// An organization the operator has not reported a namespace for yet has no
// role bindings to read: member is left out, not known.
func TestListOrganizationsLeavesAPendingOrganizationsMemberOut(t *testing.T) {
	pending := organizationObject("payments", nil)
	delete(pending.Object, "status")
	f := newOrgFixture(t, pending)
	f.answerWhoAmI("oidc:alice", []string{"payments-leads"}, nil)

	require.Equal(t, map[string]any{"payments": nil}, membersOf(t, f))
}

// The role bindings are read as the caller. When the API server does not
// say who the caller is, or refuses or fails a namespace's read, member is
// left out there (not known) and the organizations are listed as before.
func TestListOrganizationsMemberReadAsTheCaller(t *testing.T) {
	bound := orgRoleBinding(orgNS, "organization-users", organizations.RoleUser, subject("Group", "team-a"))
	withBilling := func(err error) *orgFixture {
		f := newOrgFixture(t, bound, organizationIn("billing", billingNS),
			orgRoleBinding(billingNS, "organization-users", organizations.RoleUser, subject("Group", "team-a")))
		f.answerWhoAmI("oidc:alice", []string{"team-a"}, nil)
		f.dyn.PrependReactor("list", "rolebindings", func(a k8stesting.Action) (bool, runtime.Object, error) {
			if a.GetNamespace() == billingNS {
				return true, nil, err
			}
			return false, nil, nil
		})
		return f
	}

	t.Run("refused read", func(t *testing.T) {
		f := withBilling(apierrors.NewForbidden(schema.GroupResource{Group: "rbac.authorization.k8s.io", Resource: "rolebindings"}, "", errors.New("RBAC: access denied")))
		require.Equal(t, map[string]any{"payments": true, "billing": nil}, membersOf(t, f))
	})

	t.Run("failed read", func(t *testing.T) {
		f := withBilling(errors.New("connection refused"))
		require.Equal(t, map[string]any{"payments": true, "billing": nil}, membersOf(t, f))
	})

	t.Run("no identity", func(t *testing.T) {
		f := newOrgFixture(t, bound)
		f.answerWhoAmI("", nil, errors.New("selfsubjectreviews unavailable"))
		require.Equal(t, map[string]any{"payments": nil}, membersOf(t, f))
	})
}
