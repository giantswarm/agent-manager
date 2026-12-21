package agents

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/giantswarm/agent-manager/internal/kagent"
)

// ProviderAppSignIn asks muster, as the caller whose IdP token it is given,
// whether it holds the caller's grant of a provider App, and how to give it
// otherwise (mustermcp.Client).
type ProviderAppSignIn interface {
	ProviderAppSignIn(ctx context.Context, bearer, app string) (connected bool, signIn string, err error)
}

// requireProviderAppGrants refuses a start, auth_required, while muster holds
// no grant of the caller's for a provider App whose credential an
// EgressPolicy the agent references takes from muster: the Session would
// reach that origin without the person's credential. Each missing App is
// named with how to grant it. An App muster does not answer for is logged
// and not asked again: muster stays the gate of what it releases.
func (s *Service) requireProviderAppGrants(ctx context.Context, token string, ref kagent.Ref) error {
	if s.cfg.ProviderApps == nil || s.cfg.MusterCredentialProvider == "" {
		return nil
	}
	st, err := s.site(ctx, In(ref.Namespace))
	if err != nil {
		return err
	}
	obj, err := s.getAgentObject(ctx, st.agent, ref.Namespace, ref.Name)
	if err != nil || obj == nil {
		return err
	}
	refs := egressPolicyRefsFromObject(obj)
	if len(refs) == 0 {
		return nil
	}
	policies, err := s.listEgressPolicies(ctx, st)
	if err != nil {
		return err
	}
	var missing []string
	for _, app := range musterProviderApps(policies, refs, s.cfg.MusterCredentialProvider) {
		connected, signIn, err := s.cfg.ProviderApps.ProviderAppSignIn(ctx, token, app)
		if err != nil {
			s.log.WarnContext(ctx, "provider App sign-in not answered", "app", app, "error", err)
			continue
		}
		if !connected {
			missing = append(missing, fmt.Sprintf("provider App %s%s", app, linkSuffix(signIn)))
		}
	}
	if len(missing) == 0 {
		return nil
	}
	return authRequiredf("agent %s/%s reaches origins with your own sign-in, which muster does not hold yet: grant %s in muster (core_auth_login app=<name>), then start again", ref.Namespace, ref.Name, strings.Join(missing, "; "))
}

// musterProviderApps lists, sorted and once each, the provider Apps whose
// credential the named policies take from the credential provider
// registered as authority: the first segment of each credentialProvider
// path (<app>/<git|api>), on destinations and overrides alike.
func musterProviderApps(policies []EgressPolicy, refs []string, authority string) []string {
	var apps []string
	add := func(cp *EgressCredentialProvider) {
		if cp == nil || cp.Name != authority {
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
