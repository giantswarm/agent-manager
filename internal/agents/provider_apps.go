package agents

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/giantswarm/mcp-toolkit/urlelicitation"

	"github.com/giantswarm/agent-manager/internal/kagent"
)

// ProviderAppGrants asks muster, as the caller whose IdP token it is given,
// whether it holds the caller's grant of a provider App (mustermcp.Client).
// An error wrapping urlelicitation.ErrURLElicitationRequired is muster asking
// the caller to grant it with a URL mode elicitation, which the MCP server
// relays.
type ProviderAppGrants interface {
	ProviderAppGranted(ctx context.Context, bearer, app string) (bool, error)
}

// requireProviderAppGrants refuses a start while muster holds no grant of the
// caller's for a provider App whose credential an EgressPolicy the agent
// references takes from muster: the Session would reach that origin without
// the person's credential. The refusal is muster's URL mode elicitation where
// the caller takes one, else grant_required naming the App; the sign-in link
// is never part of it. The first missing App is asked for, the next one on
// the retry. An App muster does not answer for, or policies the caller may
// not list, do not refuse the start: muster stays the gate of what it
// releases.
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
	if errors.Is(err, ErrForbidden) {
		s.log.InfoContext(ctx, "provider App grants not checked: the caller may not list egresspolicies", "namespace", ref.Namespace, "agent", ref.Name)
		return nil
	}
	if err != nil {
		return err
	}
	for _, app := range musterProviderApps(policies, refs, s.cfg.MusterCredentialProvider) {
		granted, err := s.cfg.ProviderApps.ProviderAppGranted(ctx, token, app)
		switch {
		case errors.Is(err, urlelicitation.ErrURLElicitationRequired):
			return fmt.Errorf("agent %s/%s needs your grant of the provider App %s: %w", ref.Namespace, ref.Name, app, err)
		case err != nil:
			s.log.WarnContext(ctx, "provider App grant not answered", "app", app, "error", err)
		case !granted:
			return &GrantRequiredError{App: app, Reason: fmt.Sprintf("agent %s/%s reaches origins with your own grant of the provider App %s, which muster does not hold yet: grant it in muster (core_auth_login app=%s), then start again", ref.Namespace, ref.Name, app, app)}
		}
	}
	return nil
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
