package agents

import (
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// SkillsGitAuthValuesKey is the chart value that puts one read credential on
// every git skill and git plugin: {name: <Secret>}. Composed only for an agent
// whose git sources are all on one host.
const SkillsGitAuthValuesKey = "skillsGitAuthSecretRef"

// SkillsGitAuthRefsValuesKey is the chart value that names a read credential
// per git host: [{host, name: <Secret>}]. Composed for an agent with git
// sources on several hosts, so a host's credential never reaches another.
const SkillsGitAuthRefsValuesKey = "skillsGitAuthSecretRefs"

// installationGitHost is the host the installation's and the shared skills
// credentials are for: both are GitHub tokens, sent to no other host.
const installationGitHost = "github.com"

var gitHostPattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?(:[1-9][0-9]{0,4})?$`)

// normalizeGitHost spells a host the way the agent chart compares it: without
// case and without the port 443.
func normalizeGitHost(host string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ":443")
}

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
// platform's, the installation's or the shared one, rather than an agent's own.
func (c ComposeConfig) isPlatformSkillsGitAuth(name string) bool {
	return c.IsInstallationSkillsGitAuth(name) || (name != "" && name == c.SharedSkillsSecretName)
}

// ownGitAuth is the agent's own Secret by the host its token is for: the host
// given, else the only one of the agent's git sources. Several hosts and none
// given are refused, since the token would reach a host it is not for. A
// platform credential is not the agent's own: none.
func ownGitAuth(name, host string, hosts []string, cfg ComposeConfig) (map[string]string, error) {
	host = normalizeGitHost(host)
	switch {
	case host != "" && !gitHostPattern.MatchString(host):
		return nil, invalidf("gitAuthHost %q must be a host name, with its port unless that is 443, e.g. gitlab.example.com", redactUserinfo(host))
	case host != "" && name == "":
		return nil, invalidf("gitAuthHost names the host of gitAuthSecretName's token: give both")
	case host != "" && host != installationGitHost && cfg.isPlatformSkillsGitAuth(name):
		return nil, invalidf("gitAuthSecretName %q is the installation's credential for %s and is sent to no other host; name a Secret with a token of %s", name, installationGitHost, host)
	case name == "" || len(hosts) == 0 || cfg.isPlatformSkillsGitAuth(name):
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
// skills and plugins reads them with: its own for that host, else, on
// installationGitHost only, the platform's. A host without one is read
// anonymously. An own Secret that is the platform's, under any of its names,
// is the platform's current one.
func skillsGitAuth(own map[string]string, skills Skills, plugins Plugins, cfg ComposeConfig) map[string]string {
	refs := map[string]string{}
	for _, host := range gitHosts(skills, plugins) {
		name := own[host]
		if cfg.isPlatformSkillsGitAuth(name) {
			name = ""
		}
		if name == "" && host == installationGitHost {
			name = platformSkillsGitAuth(skills, plugins, cfg)
		}
		if name != "" {
			refs[host] = name
		}
	}
	return refs
}

// platformSkillsGitAuth is the platform's credential for installationGitHost:
// the installation's, or with SkillsGitAuthOwnOnly the shared one. That one
// reads the installation's skill sources in an organization namespace, for an
// agent whose git sources are all among them (admission admits it only there).
func platformSkillsGitAuth(skills Skills, plugins Plugins, cfg ComposeConfig) string {
	if !cfg.SkillsGitAuthOwnOnly {
		return cfg.SkillsGitAuthSecretName
	}
	if cfg.SharedSkillsHere && allSharedSources(skills, plugins, cfg.SharedSkillsSources) {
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
	if hosts := gitHosts(sk, pl); len(hosts) == 1 {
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
func mergeSkillsGitAuth(before, after map[string]any, name *string, host string, cfg ComposeConfig) error {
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
	setSkillsGitAuth(after, own, cfg)
	return nil
}
