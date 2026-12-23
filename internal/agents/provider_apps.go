package agents

import (
	"context"
	"fmt"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"

	"github.com/giantswarm/agent-manager/internal/kagent"
	"github.com/giantswarm/agent-manager/internal/muster"
)

// ProviderAppGrants is muster's record of the grants a person gave its
// provider Apps, asked as the caller whose IdP token it is given
// (mustermcp.Client).
type ProviderAppGrants interface {
	// ProviderAppsGranted says of each provider App muster has whether it
	// holds the caller's grant. It starts no sign-in.
	ProviderAppsGranted(ctx context.Context, bearer string) (map[string]bool, error)
	// RequestProviderAppGrant has muster ask the caller for the grant of app
	// with a URL mode elicitation, answered as an error wrapping
	// urlelicitation.ErrURLElicitationRequired, which the MCP server relays.
	// granted is true when muster holds the grant by then. False without an
	// error: the caller takes no such elicitation, or muster has none for the
	// App.
	RequestProviderAppGrant(ctx context.Context, bearer, app string) (granted bool, err error)
}

// sessionProviderApps lists the provider Apps whose credential the
// EgressPolicies agent ref references take from muster (musterProviderApps).
// The policies are read by the first reader that may list them,
// agent-manager's ServiceAccount, then the caller. When neither may, the list
// is empty and warning says what the Session goes without.
func (s *Service) sessionProviderApps(ctx context.Context, ref kagent.Ref) (apps []string, warning string, err error) {
	if s.cfg.MusterCredentialProvider == "" {
		return nil, "", nil
	}
	st, err := s.site(ctx, In(ref.Namespace))
	if err != nil {
		return nil, "", err
	}
	obj, err := s.getAgentObject(ctx, st.agent, ref.Namespace, ref.Name)
	if err != nil || obj == nil {
		return nil, "", err
	}
	refs := egressPolicyRefsFromObject(obj)
	if len(refs) == 0 {
		return nil, "", nil
	}
	readers := []dynamic.Interface{st.agent}
	if s.cfg.ApprovalReader != nil {
		readers = []dynamic.Interface{s.cfg.ApprovalReader.Dynamic(), st.agent}
	}
	for _, reader := range readers {
		list, err := reader.Resource(s.egressPolicyGVR()).Namespace(ref.Namespace).List(ctx, metav1.ListOptions{})
		if apierrors.IsForbidden(err) {
			continue
		}
		if err != nil {
			return nil, "", wrapKube(err, "list egresspolicies in "+ref.Namespace)
		}
		policies := make([]EgressPolicy, 0, len(list.Items))
		for i := range list.Items {
			policies = append(policies, EgressPolicyOf(&list.Items[i]))
		}
		return musterProviderApps(policies, refs, s.cfg.MusterCredentialProvider), "", nil
	}
	s.log.WarnContext(ctx, "the agent's EgressPolicies may not be read; the session is bound without a provider App", UserAttr(ctx), "agent", ref.Tenant())
	return nil, fmt.Sprintf("the EgressPolicies of namespace %s may be read neither by agent-manager's ServiceAccount nor by you (list egresspolicies), so the session was started without your credentials for the origins they name (%s)", ref.Namespace, strings.Join(refs, ", ")), nil
}

// requireProviderAppGrants refuses a start while muster holds no grant of the
// caller's for one of apps: the Session would reach that App's origins without
// the person's credential. The refusal is muster's URL mode elicitation for
// the first missing App where the caller takes one, else grant_required naming
// every missing App; the sign-in link is never part of it. An App muster does
// not report is no provider App a person grants there: muster's bind says
// whether it releases a credential of that name.
func (s *Service) requireProviderAppGrants(ctx context.Context, token string, ref kagent.Ref, apps []string) error {
	if s.cfg.ProviderApps == nil || len(apps) == 0 {
		return nil
	}
	granted, err := s.cfg.ProviderApps.ProviderAppsGranted(ctx, token)
	if err != nil {
		return fmt.Errorf("asking muster whether it holds your grant of the provider Apps %s, which agent %s needs: %w", strings.Join(apps, ", "), ref.Tenant(), err)
	}
	var missing []string
	for _, app := range apps {
		if held, reported := granted[app]; reported && !held {
			missing = append(missing, app)
		}
	}
	for len(missing) > 0 {
		held, err := s.cfg.ProviderApps.RequestProviderAppGrant(ctx, token, missing[0])
		if err != nil {
			return fmt.Errorf("agent %s needs your grant of the provider App %s: %w", ref.Tenant(), missing[0], err)
		}
		if !held {
			break
		}
		missing = missing[1:]
	}
	if len(missing) == 0 {
		return nil
	}
	logins := make([]string, len(missing))
	for i, app := range missing {
		logins[i] = "core_auth_login app=" + app
	}
	return &GrantRequiredError{Apps: missing, Reason: fmt.Sprintf("agent %s reaches origins with your own grant of %s, which muster does not hold yet: grant it in muster (%s), then start again", ref.Tenant(), strings.Join(missing, ", "), strings.Join(logins, "; "))}
}

// sessionProviders are the providers a Session's binding lists, the only ones
// muster answers its sandbox for: apps, and muster itself where muster takes
// the actor JWT of a bound Session.
func (s *Service) sessionProviders(apps []string) []string {
	providers := slices.Clone(apps)
	if s.cfg.ToolsetBound && !slices.Contains(providers, muster.Provider) {
		providers = append(providers, muster.Provider)
	}
	return providers
}

// musterProviderApps lists, sorted and once each, the provider Apps whose
// credential the named policies take from credentialProvider: the first
// segment of each credentialProvider path, the provider instance muster files
// the credential under, on destinations and overrides alike.
func musterProviderApps(policies []EgressPolicy, refs []string, credentialProvider string) []string {
	var apps []string
	add := func(cp *EgressCredentialProvider) {
		if cp == nil || cp.Name != credentialProvider {
			return
		}
		app, _, _ := strings.Cut(strings.Trim(cp.Path, "/"), "/")
		if app != "" && !slices.Contains(apps, app) {
			apps = append(apps, app)
		}
	}
	for _, p := range policies {
		if !slices.Contains(refs, p.Name) {
			continue
		}
		for _, d := range p.Destinations {
			add(d.CredentialProvider)
			for _, o := range d.Overrides {
				add(o.CredentialProvider)
			}
		}
	}
	slices.Sort(apps)
	return apps
}
