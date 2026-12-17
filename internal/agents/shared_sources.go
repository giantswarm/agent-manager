package agents

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// prepareSharedSources checks the effective template, including retained
// sources and extraAgentSpec overrides, before any persistent write. The
// generic chart already supports extraAgentSpec: use it to put credentials
// only on configured sources, while public sources fetch anonymously.
func (s *Service) prepareSharedSources(ctx context.Context, st *site, values map[string]any) error {
	cfg := st.compose
	if !cfg.SharedSkillsHere || cfg.SharedSkillsSecretName == "" {
		return nil
	}
	extra, _ := values["extraAgentSpec"].(map[string]any)
	if extra == nil {
		extra = map[string]any{}
	}
	public := map[string]bool{}
	for _, kind := range []string{skillsValuesKey, pluginsValuesKey} {
		list := effectiveArtifactSources(values, extra, kind)
		for _, entry := range list {
			item, _ := entry.(map[string]any)
			source, _ := item["source"].(map[string]any)
			git, _ := source["git"].(map[string]any)
			if git == nil {
				continue
			}
			raw, _ := git["url"].(string)
			u := NormalizeSkillSourceURL(raw)
			if u == "" {
				return invalidf("%s source %q must be a canonical HTTPS GitHub repository URL while shared credentials are enabled", kind, redactUserinfo(raw))
			}
			if slices.Contains(cfg.SharedSkillsSources, u) {
				git["credentialRef"] = map[string]any{"name": cfg.SharedSkillsSecretName, "key": "token"}
				continue
			}
			if !public[u] {
				if s.cfg.SharedSkillsPublic == nil {
					return invalidf("%s source %q is outside the configured shared repositories and its public access cannot be checked", kind, redactUserinfo(raw))
				}
				if err := s.cfg.SharedSkillsPublic.RequireReadable(ctx, raw); err != nil {
					return invalidf("%s source %q cannot be fetched anonymously and is outside the configured shared repositories; no agent or credential was written", kind, redactUserinfo(raw))
				}
				public[u] = true
			}
			// An unlisted public repository grants no private authority.
			delete(git, "credentialRef")
		}
		if len(list) > 0 {
			extra[kind] = list
		}
	}
	if len(extra) > 0 {
		values["extraAgentSpec"] = extra
	}
	// The chart's global reference would also reach unlisted public sources.
	delete(values, SkillsGitAuthValuesKey)
	return nil
}

// moveCopiedCuratedSources removes the curated skills or plugins list of each
// kind whose entries prepareSharedSources copied, pins and all, into a new
// extraAgentSpec override (the migration's save in mode commit). The override
// shadows the curated list, so the chart renders the same sources; and the
// pull request changes the curated lines too, so a person's repin of one of
// them merged while the pull request is in review conflicts in git rather
// than being shadowed by the override's older pin.
func moveCopiedCuratedSources(values map[string]any, kinds []string) {
	extra, _ := values["extraAgentSpec"].(map[string]any)
	for _, kind := range kinds {
		if _, overridden := extra[kind].([]any); overridden {
			delete(values, kind)
		}
	}
}

// keepOmittedAgentName removes agent.name from after where before omitted
// it (the chart then names the agent after the release, as before).
func keepOmittedAgentName(before, after map[string]any) {
	if _, had, _ := unstructured.NestedFieldNoCopy(before, "agent", "name"); had {
		return
	}
	agentBlock, _ := after["agent"].(map[string]any)
	if agentBlock == nil {
		return
	}
	delete(agentBlock, "name")
	if _, hadBlock := before["agent"]; !hadBlock && len(agentBlock) == 0 {
		delete(after, "agent")
	}
}

// beyondSharedReferences are the changed values paths that a save adding the
// shared references does not need (Update.OnlySharedReferences): anything but
// the skills and plugins overrides, the curated lists they replace, and the
// legacy skillsGitAuthSecretRef the shared reference supersedes.
func beyondSharedReferences(changed []string) []string {
	var out []string
	for _, p := range changed {
		switch {
		case p == skillsValuesKey || p == pluginsValuesKey,
			p == "extraAgentSpec",
			strings.HasPrefix(p, "extraAgentSpec."+skillsValuesKey),
			strings.HasPrefix(p, "extraAgentSpec."+pluginsValuesKey),
			p == SkillsGitAuthValuesKey || strings.HasPrefix(p, SkillsGitAuthValuesKey+"."):
		default:
			out = append(out, p)
		}
	}
	return out
}

// refuseDroppedCredentials refuses a save that would take away a read
// credential the agent's own values give a source (Update.KeepCredentials).
// A source's own credentialRef must stay as it was; the legacy
// skillsGitAuthSecretRef may only go when every git source it reached now
// carries the shared reference.
func refuseDroppedCredentials(st *site, name string, before, after map[string]any) error {
	shared := st.compose.SharedSkillsSecretName
	beforeExtra, _ := before["extraAgentSpec"].(map[string]any)
	afterExtra, _ := after["extraAgentSpec"].(map[string]any)
	allShared := true
	for _, kind := range []string{skillsValuesKey, pluginsValuesKey} {
		was := effectiveArtifactSources(before, beforeExtra, kind)
		now := effectiveArtifactSources(after, afterExtra, kind)
		for i, entry := range now {
			item, _ := entry.(map[string]any)
			if _, ok, _ := unstructured.NestedMap(item, "source", "git"); !ok {
				continue
			}
			ref, _, _ := unstructured.NestedString(item, "source", "git", "credentialRef", "name")
			if ref != shared {
				allShared = false
			}
			if i >= len(was) {
				continue
			}
			old, _ := was[i].(map[string]any)
			own, _, _ := unstructured.NestedString(old, "source", "git", "credentialRef", "name")
			if own != "" && own != shared && own != ref {
				raw, _, _ := unstructured.NestedString(old, "source", "git", "url")
				return invalidf("agent %s's %s source %q reads with its own credential %s, which this save would replace; no agent or credential was written", st.describe(name), kind, redactUserinfo(raw), own)
			}
		}
	}
	legacy, _, _ := unstructured.NestedString(before, SkillsGitAuthValuesKey, "name")
	if legacy == "" || legacy == shared {
		return nil
	}
	if kept, _, _ := unstructured.NestedString(after, SkillsGitAuthValuesKey, "name"); kept == legacy || allShared {
		return nil
	}
	return invalidf("agent %s reads its git sources with its own credential %s, which this save would remove from sources outside the shared repositories; no agent or credential was written", st.describe(name), legacy)
}

// addsSharedReference reports whether after has a git source, as its whole
// entry (source, pin and all), that reads with the shared credential and
// that before lacks (Update.OnlySharedReferences).
func addsSharedReference(st *site, before, after map[string]any) bool {
	shared := st.compose.SharedSkillsSecretName
	refs := func(values map[string]any) map[string]bool {
		out := map[string]bool{}
		extra, _ := values["extraAgentSpec"].(map[string]any)
		for _, kind := range []string{skillsValuesKey, pluginsValuesKey} {
			for _, entry := range effectiveArtifactSources(values, extra, kind) {
				item, _ := entry.(map[string]any)
				if name, _, _ := unstructured.NestedString(item, "source", "git", "credentialRef", "name"); name == shared && shared != "" {
					key, _ := json.Marshal(item)
					out[kind+":"+string(key)] = true
				}
			}
		}
		return out
	}
	had := refs(before)
	for k := range refs(after) {
		if !had[k] {
			return true
		}
	}
	return false
}

func effectiveArtifactSources(values, extra map[string]any, kind string) []any {
	if list, ok := extra[kind].([]any); ok {
		return list
	}
	list, _ := values[kind].([]any)
	out := make([]any, 0, len(list))
	for _, entry := range list {
		item, _ := entry.(map[string]any)
		source := map[string]any{}
		for _, field := range []string{"git", "oci", "path"} {
			if value, ok := item[field]; ok {
				source[field] = value
			}
		}
		raw := map[string]any{"source": source}
		for _, field := range []string{"name", skillsValuesKey} {
			if value, ok := item[field]; ok {
				raw[field] = value
			}
		}
		// Do not introduce credentialRef into the curated git values: its
		// schema intentionally has no such field.
		out = append(out, (&unstructured.Unstructured{Object: raw}).DeepCopy().Object)
	}
	return out
}

// refreshSharedOverrides changes only git pins in the effective raw lists.
// An explicit list in the update replaces its override in mergedValues;
// otherwise even an empty override takes precedence over curated values.
func (s *Service) refreshSharedOverrides(ctx context.Context, st *site, values map[string]any, upd Update) (bool, bool, error) {
	if !upd.RefreshSkills || !st.compose.SharedSkillsHere || st.compose.SharedSkillsSecretName == "" {
		return false, false, nil
	}
	extra, _ := values["extraAgentSpec"].(map[string]any)
	skillList, hasSkills := extra[skillsValuesKey].([]any)
	pluginList, hasPlugins := extra[pluginsValuesKey].([]any)
	hasSkills = hasSkills && upd.Skills == nil
	hasPlugins = hasPlugins && upd.Plugins == nil
	template := map[string]any{}
	if hasSkills {
		template[skillsValuesKey] = skillList
	}
	if hasPlugins {
		template[pluginsValuesKey] = pluginList
	}
	// These are the same source shapes read from a rendered Agent. Reuse
	// those readers and the existing pinning path; leave non-git sources and
	// all raw fields in place rather than rebuilding the overrides.
	obj := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"template": template}}}
	sk := slices.DeleteFunc(skillsFromObject(obj), func(item Skill) bool { return item.Git == nil })
	pl := slices.DeleteFunc(pluginsFromObject(obj), func(item Plugin) bool { return item.Git == nil })
	pinnedSkills, pinnedPlugins, err := pinSources(ctx, s.pinner, sk, pl, true)
	if err != nil {
		return hasSkills, hasPlugins, err
	}
	pins := map[string][]string{}
	for _, item := range pinnedSkills {
		pins[skillsValuesKey] = append(pins[skillsValuesKey], item.Git.Commit)
	}
	for _, item := range pinnedPlugins {
		pins[pluginsValuesKey] = append(pins[pluginsValuesKey], item.Git.Commit)
	}
	for _, kind := range []string{skillsValuesKey, pluginsValuesKey} {
		list, _ := template[kind].([]any)
		index := 0
		for _, entry := range list {
			item, _ := entry.(map[string]any)
			source, _ := item["source"].(map[string]any)
			if git, ok := source["git"].(map[string]any); ok {
				git["commit"] = pins[kind][index]
				index++
			}
		}
	}
	return hasSkills, hasPlugins, nil
}

func (s *Service) requireSharedCredential(ctx context.Context, st *site, values map[string]any, dryRun bool) error {
	if dryRun || !st.compose.SharedSkillsHere || s.cfg.SharedSkillsSecret == nil {
		return nil
	}
	extra, _ := values["extraAgentSpec"].(map[string]any)
	for _, kind := range []string{skillsValuesKey, pluginsValuesKey} {
		for _, entry := range effectiveArtifactSources(values, extra, kind) {
			item, _ := entry.(map[string]any)
			name, _, _ := unstructured.NestedString(item, "source", "git", "credentialRef", "name")
			if name == st.compose.SharedSkillsSecretName {
				return s.cfg.SharedSkillsSecret.EnsureReady(ctx, st.ns())
			}
		}
	}
	return nil
}
