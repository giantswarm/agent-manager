package agents

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/giantswarm/agent-manager/internal/chart"
	"github.com/giantswarm/agent-manager/internal/skills"
)

// The pins the fake resolver hands out.
const (
	mainHead    = "0123456789abcdef0123456789abcdef01234567"
	featureHead = "89abcdef0123456789abcdef0123456789abcdef"
	tagHead     = "fedcba9876543210fedcba9876543210fedcba98"
	kubectlRef  = "ghcr.io/giantswarm/skills/kubectl"
	kubectlSum  = "sha256:5b0bcabd1ed22e9fb1310cf6c2dec7cdef19f0ad69efa1f392e94a4333501270"
	skillsRepo  = "https://github.com/giantswarm/agent-skills"
)

// embeddedChart validates against the compiled-in agent chart schema.
type embeddedChart struct{}

func (embeddedChart) Schema(context.Context) chart.Schema { return chart.EmbeddedSchema() }
func (embeddedChart) Info(context.Context) chart.Info {
	return chart.Info{OCIURL: DefaultChartOCIURL, Semver: DefaultChartSemver, SchemaVersion: chart.EmbeddedSchemaVersion, SchemaSource: chart.SourceEmbedded}
}
func (embeddedChart) Name() string        { return "agent" }
func (embeddedChart) OCIURL() string      { return DefaultChartOCIURL }
func (embeddedChart) SemverRange() string { return DefaultChartSemver }

// fakePinner resolves the refs of skillsRepo and the kubectl image; every
// other reference is unresolvable, the way a private repository without a
// token is.
type fakePinner struct {
	calls []string
	// formatErr, when set, is every plugin format lookup's answer.
	formatErr error
}

func (p *fakePinner) GitHead(_ context.Context, repoURL, ref string) (string, error) {
	p.calls = append(p.calls, "git "+repoURL+"@"+ref)
	if repoURL != skillsRepo {
		return "", fmt.Errorf("%w: ref %s of %s could not be resolved: GitHub answered 404 without a token", skills.ErrUnresolvable, ref, repoURL)
	}
	switch ref {
	case "", "main":
		return mainHead, nil
	case "feature":
		return featureHead, nil
	case "v1.2.0":
		return tagHead, nil
	}
	if skills.CommitPattern.MatchString(ref) {
		return ref, nil
	}
	return "", fmt.Errorf("%w: ref %s of %s could not be resolved: unknown ref", skills.ErrUnresolvable, ref, repoURL)
}

// privateSkillsRepo is private: the in-process pinner refuses it.
const privateSkillsRepo = "https://github.com/giantswarm/agent-skills-internal"

func (p *fakePinner) RequireReadable(_ context.Context, repoURL string) error {
	if repoURL != privateSkillsRepo {
		return nil
	}
	return fmt.Errorf("%w: %s is private", skills.ErrNotReadable, repoURL)
}

// RequireReadableFresh is RequireReadable: the fake keeps no cache.
func (p *fakePinner) RequireReadableFresh(ctx context.Context, repoURL string) error {
	return p.RequireReadable(ctx, repoURL)
}

// ClaudeFormatPlugin answers the plugin at path "claude-format" as
// Claude-format, every other one as Agent Plugins, unless formatErr is set.
func (p *fakePinner) ClaudeFormatPlugin(_ context.Context, repoURL, commit, path string) (bool, error) {
	p.calls = append(p.calls, "plugin "+repoURL+"@"+commit+":"+path)
	if p.formatErr != nil {
		return false, p.formatErr
	}
	return path == "claude-format", nil
}

func (p *fakePinner) OCIDigest(_ context.Context, ref string) (string, error) {
	p.calls = append(p.calls, "oci "+ref)
	if strings.HasPrefix(ref, kubectlRef) {
		return kubectlRef + "@" + kubectlSum, nil
	}
	return "", fmt.Errorf("%w: OCI skill %s could not be resolved to a digest", skills.ErrUnresolvable, ref)
}

func TestBuildValuesIsTheChartContract(t *testing.T) {
	cfg := ComposeConfig{ChartSemver: DefaultChartSemver}
	// The portal emits only what the user set: the chart's defaults cover the
	// rest, and an empty prompt means "the chart's default prompt".
	minimal := BuildValues(Spec{Name: "sre", ModelConfig: "default-model-config", Description: "  "}, cfg)
	assert.Equal(t, map[string]any{
		"agent":       map[string]any{"name": "sre", "harness": "kagent"},
		"kagent":      map[string]any{"version": KagentVersion},
		"modelConfig": map[string]any{"name": "default-model-config"},
	}, minimal, "the platform Harness and the kagent line are always composed, the caller's fields only when set")

	pinned := Skills{
		{Name: "runbooks", Path: "nested/runbooks", Git: &GitSkill{URL: skillsRepo, Commit: mainHead}},
		{Name: "kubectl", OCI: kubectlRef + "@" + kubectlSum},
	}
	plugins := Plugins{
		{Path: "bundles/sre", Git: &GitSkill{URL: skillsRepo, Commit: tagHead}, Skills: []string{"triage", "postmortem"}},
		{OCI: kubectlRef + "@" + kubectlSum, Skills: []string{"k8s"}},
	}
	full := BuildValues(Spec{
		Name: "sre", DisplayName: "SRE Assistant", Description: "helps", SystemMessage: "Be brief.", ModelConfig: "mc",
		IconURL: "https://avatars.example/v1/sre.png",
		Skills:  pinned,
		Plugins: plugins,
		Egress:  []string{"https://github.com:443", "https://*.githubusercontent.com"},
		Toolset: []string{"preset:read-only", "workflow:incident-triage"},
		Labels:  map[string]string{"tenant": "sre"},
	}, ComposeConfig{MusterURL: "http://muster.agent-platform.svc.cluster.local:8090/mcp", HarnessName: "claude"})
	assert.Equal(t, map[string]any{
		"agent": map[string]any{
			"name": "sre", "displayName": "SRE Assistant", "description": "helps", "systemMessage": "Be brief.",
			"iconUrl": "https://avatars.example/v1/sre.png", "harness": "claude",
			"egress": []any{"https://github.com:443", "https://*.githubusercontent.com"},
		},
		"kagent":      map[string]any{"version": KagentVersion},
		"modelConfig": map[string]any{"name": "mc"},
		"skills": []any{
			map[string]any{"name": "runbooks", "path": "nested/runbooks", "git": map[string]any{"url": skillsRepo, "commit": mainHead}},
			map[string]any{"name": "kubectl", "oci": kubectlRef + "@" + kubectlSum},
		},
		"plugins": []any{
			map[string]any{"git": map[string]any{"url": skillsRepo, "commit": tagHead}, "path": "bundles/sre", "skills": []any{"triage", "postmortem"}},
			map[string]any{"oci": kubectlRef + "@" + kubectlSum, "skills": []any{"k8s"}},
		},
		"toolset": []any{"preset:read-only", "workflow:incident-triage"},
		"muster":  map[string]any{"url": "http://muster.agent-platform.svc.cluster.local:8090/mcp"},
		"labels":  map[string]any{"tenant": "sre"},
	}, full)
	_, violations := ValidateValues(context.Background(), embeddedChart{}, full)
	assert.Empty(t, violations, "the composed values satisfy the Generic chart 2.x schema")
	// The chart refuses what a write never writes: a mutable plugin source.
	broken := BuildValues(Spec{Name: "sre", ModelConfig: "mc", Plugins: Plugins{{Git: &GitSkill{URL: skillsRepo, Commit: "main"}}}}, cfg)
	_, violations = ValidateValues(context.Background(), embeddedChart{}, broken)
	joined := strings.Join(violations, "\n")
	assert.Contains(t, joined, "/plugins/0/git/commit")
	// A plugin without a selection is the chart's too (a Claude Code format
	// plugin loads whole).
	whole := BuildValues(Spec{Name: "sre", ModelConfig: "mc", Plugins: Plugins{{Git: &GitSkill{URL: skillsRepo, Commit: tagHead}}}}, cfg)
	_, violations = ValidateValues(context.Background(), embeddedChart{}, whole)
	assert.Empty(t, violations)

	// Nothing the contract removed is ever emitted.
	for _, values := range []map[string]any{minimal, full} {
		for _, p := range RemovedValuePaths {
			assertNoPath(t, values, p)
		}
		for from := range RenamedValuePaths {
			assertNoPath(t, values, from)
		}
	}
	// The read model reads its skills and plugins back from the values it wrote.
	assert.Equal(t, pinned, skillsFromValues(full))
	assert.Equal(t, plugins, pluginsFromValues(full))
	assert.Equal(t, []string{"https://github.com:443", "https://*.githubusercontent.com"}, egressFromValues(full))
}

func assertNoPath(t *testing.T, values map[string]any, dotted string) {
	t.Helper()
	cur := any(values)
	for seg := range strings.SplitSeq(dotted, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return
		}
		cur, ok = m[seg]
		if !ok {
			return
		}
	}
	t.Errorf("removed value %s is emitted: %v", dotted, cur)
}

func TestBuildHelmReleaseAndOCIRepositoryTrackTheChartRange(t *testing.T) {
	cfg := ComposeConfig{ChartOCIURL: DefaultChartOCIURL, ChartName: "agent", ChartSemver: DefaultChartSemver}
	values := BuildValues(Spec{Name: "sre", ModelConfig: "mc"}, cfg)

	hr := BuildHelmRelease("sre", "kagent", values, cfg)
	var got map[string]any
	require.NoError(t, yaml.Unmarshal([]byte(ToYAML(hr)), &got))
	assert.Equal(t, "helm.toolkit.fluxcd.io/v2", got["apiVersion"])
	assert.Equal(t, "HelmRelease", got["kind"])
	spec := got["spec"].(map[string]any)
	assert.Equal(t, "10m", spec["interval"])
	assert.Equal(t, map[string]any{"kind": "OCIRepository", "name": "agent", "namespace": "kagent"}, spec["chartRef"])
	assert.Equal(t, values, spec["values"])
	_, hasSA := spec["serviceAccountName"]
	assert.False(t, hasSA, "serviceAccountName is omitted unless configured")

	cfg.ServiceAccountName = "tenant"
	withSA := BuildHelmRelease("sre", "kagent", values, cfg)
	sa, _, _ := nestedString(withSA.Object, "spec", "serviceAccountName")
	assert.Equal(t, "tenant", sa)

	repo := BuildOCIRepository("kagent", cfg)
	require.NoError(t, yaml.Unmarshal([]byte(ToYAML(repo)), &got))
	assert.Equal(t, "source.toolkit.fluxcd.io/v1", got["apiVersion"])
	assert.Equal(t, "OCIRepository", got["kind"])
	assert.Equal(t, map[string]any{"name": "agent", "namespace": "kagent", "labels": map[string]any{ManagedByLabel: ManagedByValue}}, got["metadata"])
	assert.Equal(t, map[string]any{"interval": "30m", "url": DefaultChartOCIURL, "ref": map[string]any{"semver": ">=2.8.0 <3.0.0"}}, got["spec"], "the range stays on 2.x from 2.8.0, never x.x.x")
	assert.Equal(t, ">=2.8.0 <3.0.0", DefaultChartSemver)

	cfg.ChartSemver, cfg.ChartSemverFilter = ">=1.5.0-0 <2.0.0-0", `^v?[0-9]+\.[0-9]+\.[0-9]+(-rc\.[0-9]+)?$`
	repo = BuildOCIRepository("kagent", cfg)
	require.NoError(t, yaml.Unmarshal([]byte(ToYAML(repo)), &got))
	assert.Equal(t, map[string]any{"semver": cfg.ChartSemver, "semverFilter": cfg.ChartSemverFilter}, got["spec"].(map[string]any)["ref"], "the tag filter travels with the range")
}

func TestValidateValuesReportsSchemaViolations(t *testing.T) {
	values := map[string]any{
		"agent":       map[string]any{"name": "Bad Name", "displayName": strings.Repeat("x", 64), "runtime": "go"},
		"modelConfig": map[string]any{"name": 42},
		"replicas":    2,
		"muster":      map[string]any{"serverRef": map[string]any{"name": "muster"}, "toolNames": []any{"a"}},
		"skills": []any{
			map[string]any{"name": "branch", "git": map[string]any{"url": skillsRepo, "commit": "main"}},
			map[string]any{"name": "tag", "oci": kubectlRef + ":1.4.0"},
			map[string]any{"name": "both", "git": map[string]any{"url": skillsRepo, "commit": mainHead}, "oci": kubectlRef + "@" + kubectlSum},
			map[string]any{"name": "climb", "path": "../etc", "git": map[string]any{"url": skillsRepo, "commit": mainHead}},
		},
	}
	sch, violations := ValidateValues(context.Background(), embeddedChart{}, values)
	assert.Equal(t, chart.SourceEmbedded, sch.Source)
	joined := strings.Join(violations, "\n")
	for _, want := range []string{"/agent/name", "/agent/displayName", "/modelConfig/name",
		"/agent: additional properties 'runtime'", "(root): additional properties 'replicas'",
		"/muster: additional properties", "/skills/0/git/commit", "/skills/1/oci", "/skills/2", "/skills/3/path"} {
		assert.Contains(t, joined, want)
	}
}

func TestValidateName(t *testing.T) {
	assert.NoError(t, ValidateName("sre-agent-1"))
	assert.ErrorIs(t, ValidateName(""), ErrInvalid)
	assert.ErrorIs(t, ValidateName("SRE"), ErrInvalid)
	assert.ErrorIs(t, ValidateName("-sre"), ErrInvalid)
	assert.ErrorIs(t, ValidateName("a.b"), ErrInvalid)
}

func TestValidateSystemMessage(t *testing.T) {
	require.NoError(t, ValidateSystemMessage(strings.Repeat("a", MaxSystemMessageLength)))
	// Counted in characters: 20000 two-byte characters are 40000 bytes.
	require.NoError(t, ValidateSystemMessage(strings.Repeat("é", MaxSystemMessageLength)))

	err := ValidateSystemMessage(strings.Repeat("日", MaxSystemMessageLength+1))
	require.ErrorIs(t, err, ErrInvalid)
	require.EqualError(t, err, "invalid request: systemMessage is 20001 characters; the agent chart accepts at most 20000. Move long reference material into a skill")
}

func TestValidateSkills(t *testing.T) {
	assert.NoError(t, ValidateSkills(nil))
	assert.NoError(t, ValidateSkills(Skills{
		{Git: &GitSkill{URL: skillsRepo, Ref: "main"}, Path: "runbooks"},
		{Git: &GitSkill{URL: skillsRepo, Commit: mainHead}},
		{OCI: kubectlRef + ":1.4.0"},
	}))
	for name, tc := range map[string]struct {
		list Skills
		want string
	}{
		"no source":            {Skills{{Name: "x"}}, "no source"},
		"both sources":         {Skills{{Git: &GitSkill{URL: skillsRepo}, OCI: kubectlRef}}, "both git and oci"},
		"not http":             {Skills{{Git: &GitSkill{URL: "git@github.com:o/r.git"}}}, "http(s) URL"},
		"short sha":            {Skills{{Git: &GitSkill{URL: skillsRepo, Commit: "abc123"}}}, "not a full commit id"},
		"no registry":          {Skills{{OCI: "kubectl:1.4.0"}}, "<registry>/<repository>"},
		"bare image name":      {Skills{{OCI: "skills/kubectl:1.4.0"}}, "registry host"},
		"oci with path":        {Skills{{OCI: kubectlRef + ":1", Path: "x"}}, "path is for git skills"},
		"absolute path":        {Skills{{Git: &GitSkill{URL: skillsRepo}, Path: "/etc"}}, "relative"},
		"climbing path":        {Skills{{Git: &GitSkill{URL: skillsRepo}, Path: "a/../b"}}, `".."`},
		"duplicate mount name": {Skills{{Git: &GitSkill{URL: skillsRepo}, Path: "a/runbooks"}, {Git: &GitSkill{URL: skillsRepo}, Path: "b/runbooks"}}, `both mount as "runbooks"`},
	} {
		t.Run(name, func(t *testing.T) {
			err := ValidateSkills(tc.list)
			require.ErrorIs(t, err, ErrInvalid)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

// pinSkillsWith pins list through r in process; a nil r pins without
// lookups.
func pinSkillsWith(ctx context.Context, r SourceResolver, list Skills, refresh bool) (Skills, error) {
	var p SkillPinner
	if r != nil {
		p = InProcessPinner(r)
	}
	pinned, _, err := pinSources(ctx, p, list, nil, refresh)
	return pinned, err
}

func TestPinSkillsResolvesEveryMutableReference(t *testing.T) {
	ctx := context.Background()
	p := &fakePinner{}
	pinned, err := pinSkillsWith(ctx, p, Skills{
		{Git: &GitSkill{URL: skillsRepo}, Path: "nested/runbooks"},               // default branch
		{Git: &GitSkill{URL: skillsRepo, Ref: "feature"}, Path: "a", Name: "fa"}, // a branch
		{Git: &GitSkill{URL: skillsRepo, Ref: "v1.2.0"}},                         // a tag
		{Git: &GitSkill{URL: skillsRepo, Commit: tagHead}, Name: "pinned"},       // already a pin: no lookup
		{OCI: kubectlRef + ":1.4.0"},                                             // an image tag
		{OCI: kubectlRef + "@" + kubectlSum, Name: "digest"},                     // already a digest: no lookup
	}, false)
	require.NoError(t, err)
	assert.Equal(t, Skills{
		{Name: "runbooks", Path: "nested/runbooks", Git: &GitSkill{URL: skillsRepo, Commit: mainHead}},
		{Name: "fa", Path: "a", Git: &GitSkill{URL: skillsRepo, Commit: featureHead}},
		{Name: "agent-skills", Git: &GitSkill{URL: skillsRepo, Commit: tagHead}},
		{Name: "pinned", Git: &GitSkill{URL: skillsRepo, Commit: tagHead}},
		{Name: "kubectl", OCI: kubectlRef + "@" + kubectlSum},
		{Name: "digest", OCI: kubectlRef + "@" + kubectlSum},
	}, pinned, "refs are gone, pins are what is written")
	assert.Equal(t, []string{"git " + skillsRepo + "@", "git " + skillsRepo + "@feature", "git " + skillsRepo + "@v1.2.0", "oci " + kubectlRef + ":1.4.0"}, p.calls, "a pin given is never looked up")

	// refresh: every git skill goes to the head of its ref, the default
	// branch unless the request names one; a commit given is replaced too.
	p = &fakePinner{}
	refreshed, err := pinSkillsWith(ctx, p, Skills{
		{Name: "runbooks", Git: &GitSkill{URL: skillsRepo, Commit: tagHead}},
		{Name: "fa", Git: &GitSkill{URL: skillsRepo, Ref: "feature"}},
		{Name: "kubectl", OCI: kubectlRef + "@" + kubectlSum},
	}, true)
	require.NoError(t, err)
	assert.Equal(t, mainHead, refreshed[0].Git.Commit)
	assert.Equal(t, featureHead, refreshed[1].Git.Commit)
	assert.Equal(t, kubectlRef+"@"+kubectlSum, refreshed[2].OCI, "OCI skills are not touched by a refresh")

	// ref and commit together are ambiguous.
	_, err = pinSkillsWith(ctx, p, Skills{{Git: &GitSkill{URL: skillsRepo, Ref: "main", Commit: mainHead}}}, false)
	require.ErrorIs(t, err, ErrInvalid)
	assert.Contains(t, err.Error(), "both ref")

	// A private repository nobody can read: the error names it, nothing crashes.
	_, err = pinSkillsWith(ctx, p, Skills{{Git: &GitSkill{URL: "https://github.com/giantswarm/private-skills", Ref: "main"}}}, false)
	require.ErrorIs(t, err, ErrInvalid)
	assert.Contains(t, err.Error(), "https://github.com/giantswarm/private-skills")
	assert.Contains(t, err.Error(), "404")
	_, err = pinSkillsWith(ctx, p, Skills{{OCI: "ghcr.io/nobody/skill:1"}}, false)
	require.ErrorIs(t, err, ErrInvalid)
	assert.Contains(t, err.Error(), "ghcr.io/nobody/skill:1")

	// Without a resolver only pins pass.
	_, err = pinSkillsWith(ctx, nil, Skills{{Git: &GitSkill{URL: skillsRepo, Ref: "main"}}}, false)
	assert.ErrorIs(t, err, ErrInvalid)
	ok, err := pinSkillsWith(ctx, nil, Skills{{Git: &GitSkill{URL: skillsRepo, Commit: mainHead}}}, false)
	require.NoError(t, err)
	assert.Equal(t, mainHead, ok[0].Git.Commit)
	empty, err := pinSkillsWith(ctx, nil, nil, true)
	require.NoError(t, err)
	assert.Nil(t, empty)
}

func TestSkillsUnmarshalExplainsThe0xShape(t *testing.T) {
	var list Skills
	require.NoError(t, json.Unmarshal([]byte(`[{"name":"a","git":{"url":"https://github.com/o/r","ref":"main"},"path":"a"},{"oci":"ghcr.io/o/s:1"}]`), &list))
	require.Len(t, list, 2)
	assert.Equal(t, "main", list[0].Git.Ref)
	assert.Equal(t, "ghcr.io/o/s:1", list[1].OCI)

	err := json.Unmarshal([]byte(`{"gitRefs":[{"url":"https://github.com/o/r","ref":"main"}]}`), &list)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "skills is a list now")
	assert.Contains(t, err.Error(), "not the 0.x object")

	err = json.Unmarshal([]byte(`{"gitRefs":[],"gitAuthSecretName":"kagent-skills-token"}`), &list)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "skills.gitAuthSecretName moved")
	assert.Contains(t, err.Error(), "top-level gitAuthSecretName")

	var spec Spec
	err = json.Unmarshal([]byte(`{"name":"sre","skills":{"refs":["x:1"]}}`), &spec)
	require.Error(t, err, "the list type is what Spec and Update decode")
	var upd Update
	require.NoError(t, json.Unmarshal([]byte(`{"name":"sre","skills":[],"refreshSkills":true}`), &upd))
	require.NotNil(t, upd.Skills)
	assert.Empty(t, *upd.Skills, "an empty list clears the skills; nil leaves them")
	assert.True(t, upd.RefreshSkills)
}

func TestBuildValuesComposesTheSkillsCredential(t *testing.T) {
	git := Skills{{Name: "a", Path: "a", Git: &GitSkill{URL: "https://github.com/o/private", Commit: strings.Repeat("a", 40)}}}
	oci := Skills{{Name: "b", OCI: "gsoci.azurecr.io/s@sha256:" + strings.Repeat("b", 64)}}
	installation := ComposeConfig{SkillsGitAuthSecretName: "kagent-skills-token"}
	renamed := ComposeConfig{SkillsGitAuthSecretName: "agent-manager-skills-token", SkillsGitAuthPreviousSecretNames: []string{"tenant-credential-agent-manager-skills-token"}} // #nosec G101 -- test fixture, Secret names only
	for _, tc := range []struct {
		name   string
		spec   Spec
		cfg    ComposeConfig
		secret string
	}{
		{"installation credential on a git skill", Spec{Name: "a", Skills: git}, installation, "kagent-skills-token"},
		{"the agent's own wins", Spec{Name: "a", Skills: git, GitAuthSecretName: "team-token"}, installation, "team-token"},
		{"the agent's own without an installation one", Spec{Name: "a", Skills: git, GitAuthSecretName: "team-token"}, ComposeConfig{}, "team-token"},
		{"none without a git skill", Spec{Name: "a", Skills: oci, GitAuthSecretName: "team-token"}, installation, ""},
		{"installation credential on a git plugin", Spec{Name: "a", Plugins: Plugins{{Git: &GitSkill{URL: "https://github.com/o/private", Commit: strings.Repeat("a", 40)}, Skills: []string{"x"}}}}, installation, "kagent-skills-token"},
		{"none without any credential", Spec{Name: "a", Skills: git}, ComposeConfig{}, ""},
		{"a previous installation name is the current one", Spec{Name: "a", Skills: git, GitAuthSecretName: "tenant-credential-agent-manager-skills-token"}, renamed, "agent-manager-skills-token"}, // #nosec G101 -- test fixture, Secret names only
	} {
		t.Run(tc.name, func(t *testing.T) {
			values := BuildValues(tc.spec, tc.cfg)
			if tc.secret == "" {
				assert.NotContains(t, values, SkillsGitAuthValuesKey)
				return
			}
			assert.Equal(t, map[string]any{"name": tc.secret}, values[SkillsGitAuthValuesKey])
		})
	}
}

// An update of an agent that names a previous installation credential moves
// it to the current name; in a tenant (no installation credential) the
// previous name is dropped.
func TestMergeSkillsGitAuthMovesAPreviousName(t *testing.T) {
	git := []any{map[string]any{"name": "a", "path": "a", "git": map[string]any{"url": "https://github.com/o/private", "commit": strings.Repeat("a", 40)}}}
	cfg := ComposeConfig{SkillsGitAuthSecretName: "agent-manager-skills-token", SkillsGitAuthPreviousSecretNames: []string{"tenant-credential-agent-manager-skills-token"}} // #nosec G101 -- test fixture, Secret names only
	values := map[string]any{"skills": git, SkillsGitAuthValuesKey: map[string]any{"name": "tenant-credential-agent-manager-skills-token"}}
	mergeSkillsGitAuth(values, nil, cfg)
	assert.Equal(t, map[string]any{"name": "agent-manager-skills-token"}, values[SkillsGitAuthValuesKey])

	cfg.SkillsGitAuthSecretName = ""
	values = map[string]any{"skills": git, SkillsGitAuthValuesKey: map[string]any{"name": "tenant-credential-agent-manager-skills-token"}}
	mergeSkillsGitAuth(values, nil, cfg)
	assert.NotContains(t, values, SkillsGitAuthValuesKey)
}

func TestSkillMountName(t *testing.T) {
	assert.Equal(t, "explicit", Skill{Name: "explicit", Path: "a/b"}.mountName())
	assert.Equal(t, "b", Skill{Git: &GitSkill{URL: "https://github.com/o/r"}, Path: "a/b/"}.mountName())
	assert.Equal(t, "r", Skill{Git: &GitSkill{URL: "https://github.com/o/r.git"}}.mountName())
	assert.Equal(t, "kubectl", Skill{OCI: kubectlRef + ":1.4.0"}.mountName())
	assert.Equal(t, "kubectl", Skill{OCI: kubectlRef + "@" + kubectlSum}.mountName())
	assert.Equal(t, "kubectl", Skill{OCI: "localhost:5000/kubectl@" + kubectlSum}.mountName())
}

func nestedString(obj map[string]any, fields ...string) (string, bool, error) {
	cur := any(obj)
	for _, f := range fields {
		m, ok := cur.(map[string]any)
		if !ok {
			return "", false, nil
		}
		cur, ok = m[f]
		if !ok {
			return "", false, nil
		}
	}
	s, ok := cur.(string)
	return s, ok, nil
}

func TestBuildValuesMusterActorJWT(t *testing.T) {
	spec := Spec{Name: "sre", ModelConfig: "mc", Toolset: []string{"preset:read-only"}}

	t.Run("Given a muster audience, when an agent is composed, assert that its muster block carries the audience beside the URL", func(t *testing.T) {
		values := BuildValues(spec, ComposeConfig{
			MusterURL:                "http://muster.agent-platform.svc.cluster.local:8090/mcp",
			MusterResourceIdentifier: "https://muster.example",
			HarnessName:              "kagent",
		})

		require.Equal(t, map[string]any{
			"url":      "http://muster.agent-platform.svc.cluster.local:8090/mcp",
			"actorJwt": map[string]any{"audiences": []any{"https://muster.example"}},
		}, values["muster"])
	})

	t.Run("Given no muster audience, when an agent is composed, assert that its muster block carries the URL only", func(t *testing.T) {
		values := BuildValues(spec, ComposeConfig{MusterURL: "http://muster.agent-platform.svc.cluster.local:8090/mcp", HarnessName: "kagent"})

		require.Equal(t, map[string]any{"url": "http://muster.agent-platform.svc.cluster.local:8090/mcp"}, values["muster"])
	})
}
