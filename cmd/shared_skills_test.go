package cmd

import (
	"context"
	"testing"

	orgv1alpha1 "github.com/giantswarm/organization-operator/api/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/giantswarm/agent-manager/internal/organizations"
	"github.com/giantswarm/agent-manager/internal/sourceevidence"
)

type fakeOrganizations struct {
	namespaces map[string]organizations.Namespace
	orgs       map[string]string
	reads      int
}

func (f *fakeOrganizations) Get(_ context.Context, name string) (organizations.Namespace, bool, error) {
	f.reads++
	ns, ok := f.namespaces[name]
	return ns, ok, nil
}

func (f *fakeOrganizations) Organization(_ context.Context, name string) (*orgv1alpha1.Organization, bool, error) {
	uid, ok := f.orgs[name]
	if !ok {
		return nil, false, nil
	}
	return &orgv1alpha1.Organization{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(uid)}}, true, nil
}

// The Organization of evidence is read live from the namespace on every
// call, and a namespace labelled with an earlier Organization's UID is
// refused.
func TestLiveOrganizationBindsTheCurrentIncarnation(t *testing.T) {
	ctx := t.Context()
	f := &fakeOrganizations{namespaces: map[string]organizations.Namespace{}, orgs: map[string]string{"pay": "uid-2"}}
	_, err := liveOrganization(ctx, f, "org-pay")
	require.Error(t, err, "not an organization namespace yet")

	// Created after the first read: no cache hides it.
	f.namespaces["org-pay"] = organizations.Namespace{Name: "org-pay", Organization: "pay", OrganizationUID: "uid-2"}
	org, err := liveOrganization(ctx, f, "org-pay")
	require.NoError(t, err)
	assert.Equal(t, sourceevidence.Organization{Name: "pay", UID: "uid-2", Namespace: "org-pay"}, org)
	assert.Equal(t, 2, f.reads)

	f.namespaces["org-pay"] = organizations.Namespace{Name: "org-pay", Organization: "pay", OrganizationUID: "uid-1"}
	_, err = liveOrganization(ctx, f, "org-pay")
	require.ErrorContains(t, err, "earlier organization")
}

func TestSharedSkillsRepositories(t *testing.T) {
	sources, names, err := sharedSkillsRepositories("shared", "https://github.com/giantswarm/claude-code, https://github.com/giantswarm/Agent-Skills-Internal.git,https://github.com/giantswarm/claude-code/")
	require.NoError(t, err)
	assert.Equal(t, []string{"https://github.com/giantswarm/claude-code", "https://github.com/giantswarm/agent-skills-internal"}, sources)
	assert.Equal(t, []string{"claude-code", "agent-skills-internal"}, names)

	for _, tc := range []struct{ secret, list string }{
		{"shared", ""},
		{"", "https://github.com/giantswarm/claude-code"},
		{"shared", "https://gitlab.com/giantswarm/claude-code"},
		{"shared", "https://github.com/giantswarm"},
		{"shared", "https://github.com/giantswarm/a,https://github.com/other/b"},
	} {
		_, _, err := sharedSkillsRepositories(tc.secret, tc.list)
		assert.Error(t, err, "%+v", tc)
	}
	sources, _, err = sharedSkillsRepositories("", "")
	require.NoError(t, err)
	assert.Empty(t, sources)
}

func TestSourceAdmissionPublicationDefaultsOff(t *testing.T) {
	namespace, err := newServeCmd().Flags().GetString("source-admission-namespace")
	require.NoError(t, err)
	assert.Empty(t, namespace)
}
