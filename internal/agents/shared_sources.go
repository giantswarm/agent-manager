package agents

import (
	"context"
	"slices"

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
	for _, kind := range []string{skillsValuesKey, "plugins"} {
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

func (s *Service) requireSharedCredential(ctx context.Context, st *site, values map[string]any, dryRun bool) error {
	if dryRun || !st.compose.SharedSkillsHere || s.cfg.SharedSkillsSecret == nil {
		return nil
	}
	extra, _ := values["extraAgentSpec"].(map[string]any)
	for _, kind := range []string{skillsValuesKey, "plugins"} {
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
