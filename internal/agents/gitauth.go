package agents

import (
	"context"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/giantswarm/agent-manager/internal/skills"
)

// SkillsGitAuthValuesKey is the chart value that puts one read credential on
// every git skill and git plugin: {name: <Secret>}. Composed only for an agent
// whose git sources are all on one host.
const SkillsGitAuthValuesKey = "skillsGitAuthSecretRef"

// SkillsGitAuthRefsValuesKey is the chart value that names a read credential
// per git host: [{host, name: <Secret>}]. Composed for an agent with git
// sources on several hosts, and for the installation's Secret of a host, so a
// host's credential never reaches another.
const SkillsGitAuthRefsValuesKey = "skillsGitAuthSecretRefs"

// installationGitHost is the host the installation's and the shared skills
// credentials are for: both are GitHub tokens, sent to no other host.
// SkillsGitAuthHostSecrets are the other hosts'.
const installationGitHost = "github.com"

// installationSecret is the installation's credential for host, empty without
// one and where an agent reads with its own only.
func (c ComposeConfig) installationSecret(host string) string {
	switch {
	case c.SkillsGitAuthOwnOnly:
		return ""
	case host == installationGitHost:
		return c.SkillsGitAuthSecretName
	}
	return c.SkillsGitAuthHostSecrets[host]
}

// installationSecretHost is the host name is a credential of the platform's
// for, the installation's under its current or a previous name or the shared
// one; empty when it is not one.
func (c ComposeConfig) installationSecretHost(name string) string {
	if c.isPlatformSkillsGitAuth(name) {
		return installationGitHost
	}
	for host, secret := range c.SkillsGitAuthHostSecrets {
		if name != "" && secret == name {
			return host
		}
	}
	return ""
}

var gitHostPattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?(:[1-9][0-9]{0,4})?$`)

// normalizeGitHost spells a host the way the agent chart compares it: without
// case and without the port 443.
func normalizeGitHost(host string) string { return skills.NormalizeGitHost(host) }

// gitHosts are the hosts of the git skills and git plugins, sorted.
func gitHosts(skills Skills, plugins Plugins) []string {
	var hosts []string
	add := func(git *GitSkill) {
		if git == nil {
			return
		}
		if u, err := url.Parse(strings.TrimSpace(git.URL)); err == nil && u.Host != "" {
			hosts = append(hosts, normalizeGitHost(u.Host))
		}
	}
	for _, sk := range skills {
		add(sk.Git)
	}
	for _, pl := range plugins {
		add(pl.Git)
	}
	slices.Sort(hosts)
	return slices.Compact(hosts)
}

// isPlatformSkillsGitAuth reports whether name is a credential of the
// platform's for installationGitHost, the installation's or the shared one,
// rather than an agent's own.
func (c ComposeConfig) isPlatformSkillsGitAuth(name string) bool {
	return c.IsInstallationSkillsGitAuth(name) || (name != "" && name == c.SharedSkillsSecretName)
}

// ownGitAuth is the agent's own Secret by the host its token is for: the host
// given, else the only one of the agent's git sources. Several hosts and none
// given are refused, since the token would reach a host it is not for. A
// platform credential is not the agent's own: none.
func ownGitAuth(name, host string, hosts []string, cfg ComposeConfig) (map[string]string, error) {
	host = normalizeGitHost(host)
	installationHost := cfg.installationSecretHost(name)
	switch {
	case host != "" && !gitHostPattern.MatchString(host):
		return nil, invalidf("gitAuthHost %q must be a host name, with its port unless that is 443, e.g. gitlab.example.com", redactUserinfo(host))
	case host != "" && name == "":
		return nil, invalidf("gitAuthHost names the host of gitAuthSecretName's token: give both")
	case host != "" && installationHost != "" && host != installationHost:
		return nil, invalidf("gitAuthSecretName %q is the installation's credential for %s and is sent to no other host; name a Secret with a token of %s", name, installationHost, host)
	case name == "" || len(hosts) == 0 || installationHost != "":
		return nil, nil
	case host != "" && !slices.Contains(hosts, host):
		return nil, invalidf("gitAuthHost %q is the host of none of the agent's git skills and plugins (%s)", host, strings.Join(hosts, ", "))
	case host != "":
		return map[string]string{host: name}, nil
	case len(hosts) == 1:
		return map[string]string{hosts[0]: name}, nil
	}
	return nil, invalidf("the agent's git skills and plugins are on several hosts (%s): name the one gitAuthSecretName %q is for in gitAuthHost, so that its token is sent to no other", strings.Join(hosts, ", "), name)
}

// ownGitAuthFromValues are the agent's own Secrets by host as its values name
// them. hosts are those of the sources it is about to have: they place a
// Secret whose values do not tell its host.
func ownGitAuthFromValues(values map[string]any, hosts []string, cfg ComposeConfig) (map[string]string, error) {
	own := gitAuthRefs(values)
	name, _, _ := unstructured.NestedString(values, SkillsGitAuthValuesKey, "name")
	if name == "" {
		return own, nil
	}
	if had := gitHosts(skillsFromValues(values), pluginsFromValues(values)); len(had) == 1 {
		return map[string]string{had[0]: name}, nil
	}
	return ownGitAuth(name, "", hosts, cfg)
}

// gitAuthRefs are the entries of SkillsGitAuthRefsValuesKey, Secret by host.
func gitAuthRefs(values map[string]any) map[string]string {
	list, _ := values[SkillsGitAuthRefsValuesKey].([]any)
	refs := map[string]string{}
	for _, entry := range list {
		ref, _ := entry.(map[string]any)
		host, _ := ref["host"].(string)
		name, _ := ref["name"].(string)
		if host != "" && name != "" {
			refs[normalizeGitHost(host)] = name
		}
	}
	return refs
}

// gitAuthSecretNames are the Secrets the values name for git sources, sorted.
func gitAuthSecretNames(values map[string]any) []string {
	names := slices.Collect(maps.Values(gitAuthRefs(values)))
	if name, _, _ := unstructured.NestedString(values, SkillsGitAuthValuesKey, "name"); name != "" {
		names = append(names, name)
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// skillsGitAuth is the credential Secret of each host an agent with these
// skills and plugins reads them with: its own for that host, else the
// installation's for it. A host without one is read anonymously.
func skillsGitAuth(own map[string]string, skills Skills, plugins Plugins, cfg ComposeConfig) map[string]string {
	refs := map[string]string{}
	for _, host := range gitHosts(skills, plugins) {
		name := own[host]
		if cfg.isPlatformSkillsGitAuth(name) {
			name = ""
		}
		if name == "" {
			name = platformSkillsGitAuth(host, skills, plugins, cfg)
		}
		if name != "" {
			refs[host] = name
		}
	}
	return refs
}

// platformSkillsGitAuth is the platform's credential for host: the
// installation's, or with SkillsGitAuthOwnOnly the shared one for
// installationGitHost. That one reads the installation's skill sources in an
// organization namespace, for an agent whose git sources are all among them
// (admission admits it only there).
func platformSkillsGitAuth(host string, skills Skills, plugins Plugins, cfg ComposeConfig) string {
	if !cfg.SkillsGitAuthOwnOnly {
		return cfg.installationSecret(host)
	}
	if host == installationGitHost && cfg.SharedSkillsHere && allSharedSources(skills, plugins, cfg.SharedSkillsSources) {
		return cfg.SharedSkillsSecretName
	}
	return ""
}

// setSkillsGitAuth writes the credentials of the values' git sources, own
// being the agent's own by host.
func setSkillsGitAuth(values map[string]any, own map[string]string, cfg ComposeConfig) {
	sk, pl := skillsFromValues(values), pluginsFromValues(values)
	refs := skillsGitAuth(own, sk, pl, cfg)
	delete(values, SkillsGitAuthValuesKey)
	delete(values, SkillsGitAuthRefsValuesKey)
	if len(refs) == 0 {
		return
	}
	// The installation's Secret of a host is always written with the host: its
	// token stays there whatever becomes of the sources, and the platform's
	// admission lets a release name it in no other way.
	if hosts := gitHosts(sk, pl); len(hosts) == 1 && refs[hosts[0]] != cfg.SkillsGitAuthHostSecrets[hosts[0]] {
		values[SkillsGitAuthValuesKey] = map[string]any{"name": refs[hosts[0]]}
		return
	}
	list := make([]any, 0, len(refs))
	for _, host := range slices.Sorted(maps.Keys(refs)) {
		list = append(list, map[string]any{"host": host, "name": refs[host]})
	}
	values[SkillsGitAuthRefsValuesKey] = list
}

// mergeSkillsGitAuth keeps the skills credentials in step with after's merged
// skills and plugins: the agent's own, as before names them, stay on their
// host, and github.com is otherwise read with the installation's, so an update
// of an agent written before the credential existed carries it from then on.
// name replaces the agent's own (empty: back to the installation's), with host
// only the one of that host. A credential whose host has no source is dropped.
// The installation's credential for another host than github.com is given as
// confirmed says (confirmedHostSecrets).
func mergeSkillsGitAuth(before, after map[string]any, name *string, host string, cfg ComposeConfig, confirmed confirmation) error {
	hosts := gitHosts(skillsFromValues(after), pluginsFromValues(after))
	own, err := ownGitAuthFromValues(before, hosts, cfg)
	switch {
	case name == nil && host != "":
		return invalidf("gitAuthHost names the host of gitAuthSecretName's token: give both")
	case name == nil:
		if err != nil {
			return err
		}
	case host == "":
		if own, err = ownGitAuth(*name, "", hosts, cfg); err != nil {
			return err
		}
	case *name == "":
		if err != nil {
			return err
		}
		delete(own, normalizeGitHost(host))
	default:
		// A Secret whose host could not be told is the one being replaced.
		named, nameErr := ownGitAuth(*name, host, hosts, cfg)
		if nameErr != nil {
			return nameErr
		}
		if own == nil {
			own = map[string]string{}
		}
		delete(own, normalizeGitHost(host))
		maps.Copy(own, named)
	}
	// A Secret of the installation, under any of its names, is not the agent's
	// own: the installation's current one takes its place.
	maps.DeleteFunc(own, func(_, name string) bool { return cfg.installationSecretHost(name) != "" })
	if cfg.SkillsGitAuthHostSecrets, err = confirmedHostSecrets(before, after, own, cfg, confirmed); err != nil {
		return err
	}
	setSkillsGitAuth(after, own, cfg)
	return nil
}

// gitAuthByHost is the Secret the values read each host's git sources with.
func gitAuthByHost(values map[string]any) map[string]string {
	name, _, _ := unstructured.NestedString(values, SkillsGitAuthValuesKey, "name")
	if name == "" {
		return gitAuthRefs(values)
	}
	refs := map[string]string{}
	for _, host := range gitHosts(skillsFromValues(values), pluginsFromValues(values)) {
		refs[host] = name
	}
	return refs
}

// gitSourcesOn are the git skills and git plugins on host.
func gitSourcesOn(host string, sk Skills, pl Plugins) (Skills, Plugins) {
	elsewhere := func(git *GitSkill) bool {
		return !slices.Equal(gitHosts(Skills{{Git: git}}, nil), []string{host})
	}
	return slices.DeleteFunc(slices.Clone(sk), func(s Skill) bool { return elsewhere(s.Git) }),
		slices.DeleteFunc(slices.Clone(pl), func(p Plugin) bool { return elsewhere(p.Git) })
}

// gitURLs are the repositories of the git skills and git plugins.
func gitURLs(sk Skills, pl Plugins) map[string]bool {
	urls := map[string]bool{}
	for _, s := range sk {
		if s.Git != nil {
			urls[s.Git.URL] = true
		}
	}
	for _, p := range pl {
		if p.Git != nil {
			urls[p.Git.URL] = true
		}
	}
	return urls
}

// confirmation is what skill-manager confirmed the caller can read in an
// update: the repositories it pinned, and confirm to ask about others. An
// update that pins nothing has no confirm.
type confirmation struct {
	urls    map[string]bool
	confirm func(Skills, Plugins) error
}

// confirmedHostSecrets are the installation's host credentials an update may
// give the agent. Such a token reads every project of its group, so the agent
// gets it only with sources the caller was confirmed to read, or that it read
// with it before. An update that pins confirms the others too, and fails where
// the caller cannot read one; any other update leaves the credential out.
func confirmedHostSecrets(before, after map[string]any, own map[string]string, cfg ComposeConfig, confirmed confirmation) (map[string]string, error) {
	had, hadURLs := gitAuthByHost(before), gitURLs(skillsFromValues(before), pluginsFromValues(before))
	secrets := map[string]string{}
	for _, host := range slices.Sorted(maps.Keys(cfg.SkillsGitAuthHostSecrets)) {
		name := cfg.installationSecret(host)
		if name == "" || own[host] != "" {
			continue
		}
		known := func(git *GitSkill) bool {
			return confirmed.urls[git.URL] || (had[host] == name && hadURLs[git.URL])
		}
		sk, pl := gitSourcesOn(host, skillsFromValues(after), pluginsFromValues(after))
		sk = slices.DeleteFunc(sk, func(s Skill) bool { return known(s.Git) })
		pl = slices.DeleteFunc(pl, func(p Plugin) bool { return known(p.Git) })
		if len(sk)+len(pl) > 0 {
			if confirmed.confirm == nil {
				continue
			}
			if err := confirmed.confirm(sk, pl); err != nil {
				return nil, err
			}
		}
		secrets[host] = name
	}
	return secrets, nil
}

// requireCloneable refuses values whose git sources the installation's host
// credentials cannot clone: kagent would never say why the agent does not get
// ready. It names projects, so it runs once the caller was confirmed to read
// them. A host that cannot be asked refuses nothing.
func (s *Service) requireCloneable(ctx context.Context, st *site, values map[string]any) error {
	refs := gitAuthByHost(values)
	for _, host := range slices.Sorted(maps.Keys(refs)) {
		if host == installationGitHost || refs[host] != st.compose.installationSecret(host) {
			continue
		}
		if check := s.cfg.GitHosts.Check(ctx, st.ns(), host); check.State.Unusable() {
			return fmt.Errorf("%w: %s", ErrCloneCredential, check.Message)
		}
		for _, repoURL := range slices.Sorted(maps.Keys(gitURLs(gitSourcesOn(host, skillsFromValues(values), pluginsFromValues(values))))) {
			if check := s.cfg.GitHosts.CheckClone(ctx, st.ns(), repoURL); check.State.Unusable() {
				return fmt.Errorf("%w: %s", ErrCloneCredential, check.Message)
			}
		}
	}
	return nil
}

// unusableHostCredential says which of the installation's host credentials
// the Agent object clones with is unusable, empty when none is. It speaks of
// the host's token only, never of a project.
func (s *Service) unusableHostCredential(ctx context.Context, st *site, obj *unstructured.Unstructured) string {
	if obj == nil {
		return ""
	}
	refs := gitCredentialsOfObject(obj)
	for _, host := range slices.Sorted(maps.Keys(refs)) {
		if host == installationGitHost || refs[host] != st.compose.installationSecret(host) {
			continue
		}
		if check := s.cfg.GitHosts.Check(ctx, st.ns(), host); check.State.Unusable() {
			return check.Message
		}
	}
	return ""
}

// gitCredentialsOfObject is the Secret the Agent object's git sources name, by
// host.
func gitCredentialsOfObject(obj *unstructured.Unstructured) map[string]string {
	refs := map[string]string{}
	for _, list := range []string{skillsValuesKey, pluginsValuesKey} {
		raw, _, _ := unstructured.NestedSlice(obj.Object, "spec", "template", list)
		for _, item := range raw {
			entry, _ := item.(map[string]any)
			repoURL, _, _ := unstructured.NestedString(entry, "source", "git", "url")
			name, _, _ := unstructured.NestedString(entry, "source", "git", "credentialRef", "name")
			if hosts := gitHosts(Skills{{Git: &GitSkill{URL: repoURL}}}, nil); name != "" && len(hosts) == 1 {
				refs[hosts[0]] = name
			}
		}
	}
	return refs
}
