package agents

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/giantswarm/agent-manager/internal/kube"
)

// The platform namespaces are the namespaces agent-manager is configured
// with (DefaultNamespace and ManagedNamespaces: kagent and public-agents),
// where the platform's editors write the agents it offers to every person.
// RBAC cannot take a right away, so a cluster-admin could write there too:
// with Config.PlatformEditors set, agent-manager refuses every agent write
// there by anybody else, before it asks the API server. Organization
// namespaces and agents on a workload cluster are never platform namespaces.

// Subject is an RBAC subject: a User, a Group or a ServiceAccount (with its
// namespace), as the API server authenticates callers.
type Subject struct {
	// APIGroup is accepted as an RBAC subject carries it, and not matched.
	APIGroup  string `json:"apiGroup,omitempty"`
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	Namespace string `json:"namespace,omitempty"`
}

// matches reports whether the caller the API server authenticated as user
// is the subject.
func (s Subject) matches(user authenticationv1.UserInfo) bool {
	switch s.Kind {
	case "User":
		return user.Username == s.Name
	case "Group":
		return slices.Contains(user.Groups, s.Name)
	case "ServiceAccount":
		return user.Username == "system:serviceaccount:"+s.Namespace+":"+s.Name
	}
	return false
}

// editorsOnly reports whether only the platform editors write agents in ns
// on the installation's own cluster.
func (s *Service) editorsOnly(ns string) bool {
	return len(s.cfg.PlatformEditors) > 0 && slices.Contains(s.cfg.ManagedNamespaces, ns)
}

// isPlatformEditor reports whether user is one of the platform editors.
func (s *Service) isPlatformEditor(user authenticationv1.UserInfo) bool {
	return slices.ContainsFunc(s.cfg.PlatformEditors, func(e Subject) bool { return e.matches(user) })
}

// authenticated is the caller as the API server authenticates it, asked
// with a SelfSubjectReview as the caller.
func authenticated(ctx context.Context, c kube.Client) (authenticationv1.UserInfo, error) {
	review, err := c.Typed().AuthenticationV1().SelfSubjectReviews().Create(ctx, &authenticationv1.SelfSubjectReview{}, metav1.CreateOptions{})
	if err != nil {
		return authenticationv1.UserInfo{}, wrapKube(err, "review who the caller is")
	}
	return review.Status.UserInfo, nil
}

// requirePlatformEditor refuses an agent write (verb: create, change,
// delete, move) at st unless st is no platform namespace, no platform
// editors are configured, or the caller is one of them. It holds for both
// write modes and dry runs alike.
func (s *Service) requirePlatformEditor(ctx context.Context, st *site, verb string) error {
	if st.loc.IsSet() || !s.editorsOnly(st.ns()) {
		return nil
	}
	user, err := authenticated(ctx, st.fluxClient)
	if err != nil {
		return err
	}
	if s.isPlatformEditor(user) {
		return nil
	}
	return forbiddenf("only the platform editors may %s agents in the platform namespace %s, and User %q is not one of them: create the agent in your team's organization (list_organizations names yours; the agent tools take organization), or share it with everyone in that organization's public namespace (public: true)", verb, st.ns(), user.Username)
}

// ParsePlatformEditors reads the platform editors from a JSON list of RBAC
// subjects, each {kind, name} (and namespace for a ServiceAccount; apiGroup
// is accepted): Config.PlatformEditors. Empty, null or [] is none.
func ParsePlatformEditors(raw string) ([]Subject, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	var out []Subject
	if err := dec.Decode(&out); err != nil {
		return nil, fmt.Errorf("platform editors: %w", err)
	}
	for i, e := range out {
		switch {
		case e.Kind != "User" && e.Kind != "Group" && e.Kind != "ServiceAccount":
			return nil, fmt.Errorf("platform editors[%d]: kind %q is not User, Group or ServiceAccount", i, e.Kind)
		case e.Name == "":
			return nil, fmt.Errorf("platform editors[%d]: name is required", i)
		case e.Kind == "ServiceAccount" && e.Namespace == "":
			return nil, fmt.Errorf("platform editors[%d]: a ServiceAccount needs its namespace", i)
		}
	}
	return out, nil
}
