package agents

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/giantswarm/agent-manager/internal/tags"
)

// The composition mirrors the portal's composeManifests.ts: an agent is a Flux
// HelmRelease with inline values following the Generic agent chart's 2.x
// schema (agent, modelConfig, skills, plugins, toolset, muster as top-level
// keys) that renders from the shared per-namespace OCIRepository named after
// the chart, which tracks the chart by the 2.x range so every agent follows
// the latest 2.x release.

// ComposeConfig is the platform side of the composition.
type ComposeConfig struct {
	// ChartOCIURL is the agent chart, e.g. oci://gsoci.azurecr.io/charts/giantswarm/agent.
	ChartOCIURL string
	// ChartName is the OCIRepository's name (the chart name).
	ChartName string
	// ChartSemver is the OCIRepository ref.semver range (>=2.8.0 <3.0.0).
	ChartSemver string
	// ChartSemverFilter is the OCIRepository ref.semverFilter: the regular
	// expression the tags must match before the range is evaluated. Empty
	// composes none.
	ChartSemverFilter string
	// HelmReleaseInterval / OCIRepositoryInterval are the Flux intervals.
	HelmReleaseInterval   string
	OCIRepositoryInterval string
	// ServiceAccountName is HelmRelease.spec.serviceAccountName, required by a
	// Flux multi-tenancy admission policy in tenant namespaces; empty omits it.
	ServiceAccountName string
	// HelmReleaseAPIVersion / OCIRepositoryAPIVersion are the served Flux API
	// versions (helm.toolkit.fluxcd.io/v2, source.toolkit.fluxcd.io/v1).
	HelmReleaseAPIVersion   string
	OCIRepositoryAPIVersion string
	// MusterURL is the platform's muster MCP URL, composed as the chart value
	// muster.url; empty composes nothing and the chart default applies.
	MusterURL string
	// MusterResourceIdentifier is muster's OAuth resource identifier (RFC 8707),
	// composed as the chart value muster.actorJwt.audiences: agents ask kagent
	// for their Actor JWT with it as the audience, and the egress gateway adds
	// that JWT to the agent's calls to muster. Empty composes nothing.
	MusterResourceIdentifier string
	// TargetMusterURL is the muster MCP URL composed into an agent on a
	// workload cluster: one those clusters reach (the installation's public
	// endpoint). Empty: agents are refused a target cluster.
	TargetMusterURL string
	// HarnessName is the platform Harness an agent runs on unless it names
	// another: composed as the chart value agent.harness, the Agent object's
	// spec.harnessRef.name.
	HarnessName string
	// SkillsGitAuthSecretName is the installation's skills credential: the
	// Secret (key `token`) in the agent's namespace that every agent with a
	// git skill or git plugin reads them with, unless the agent names its
	// own. Empty: such agents fetch anonymously.
	SkillsGitAuthSecretName string
	// SkillsGitAuthPreviousSecretNames are the installation's earlier names
	// of that Secret: an agent that names one is moved to
	// SkillsGitAuthSecretName whenever its values are composed.
	SkillsGitAuthPreviousSecretNames []string
	// SkillsGitAuthOwnOnly: the installation's skills credential is not
	// where the agent runs (a tenant namespace, a workload cluster), so an
	// agent reads its git sources with its own Secret or anonymously, and a
	// reference to the installation's, under any of its names, is dropped.
	SkillsGitAuthOwnOnly bool
	// SharedSkillsSecretName is the shared skills credential: a Secret
	// agent-manager keeps in every organization namespace with a token that
	// reads only the installation's skill sources (SharedSkillsSources).
	// Empty: off.
	SharedSkillsSecretName string
	// SharedSkillsSources are those sources, as NormalizeSkillSourceURL
	// spells them.
	SharedSkillsSources []string
	// SharedSkillsHere: the agent is in an organization namespace, where
	// the shared skills credential is kept; set per request.
	SharedSkillsHere bool
}

// NormalizeSkillSourceURL spells a git source's URL the way the shared
// skills credential's sources are compared: lower-cased, without a trailing
// "/" or ".git".
func NormalizeSkillSourceURL(raw string) string {
	u := strings.ToLower(strings.TrimSpace(raw))
	u = strings.TrimSuffix(u, "/")
	u = strings.TrimSuffix(u, ".git")
	if !sharedSourceURL.MatchString(u) {
		return ""
	}
	_, repository, _ := strings.Cut(strings.TrimPrefix(u, "https://github.com/"), "/")
	if repository == "." || repository == ".." {
		return ""
	}
	return u
}

var sharedSourceURL = regexp.MustCompile(`^https://github\.com/[a-z0-9](?:[a-z0-9-]*[a-z0-9])?/[a-z0-9_.-]+$`)

// allSharedSources reports whether every git skill and git plugin comes
// from one of the shared skills credential's sources.
func allSharedSources(skills Skills, plugins Plugins, sources []string) bool {
	for _, sk := range skills {
		if sk.Git != nil && !slices.Contains(sources, NormalizeSkillSourceURL(sk.Git.URL)) {
			return false
		}
	}
	for _, pl := range plugins {
		if pl.Git != nil && !slices.Contains(sources, NormalizeSkillSourceURL(pl.Git.URL)) {
			return false
		}
	}
	return true
}

// Defaults of the composition, the values composeManifests.ts uses.
// FieldManager names this service as the manager of the fields it writes on
// HelmRelease and OCIRepository objects (metadata.managedFields[].manager): a
// field manager names the tool that applied a field, never the person — the
// caller is recorded in the requestedBy annotation and in the apiserver audit
// log (every write runs with the caller's token).
const FieldManager = "agent-manager"

const (
	DefaultChartOCIURL = "oci://gsoci.azurecr.io/charts/giantswarm/agent"
	// DefaultChartSemver is the range the per-namespace OCIRepository tracks:
	// every 2.x release of the Generic chart from 2.8.0, the first that renders
	// kagent.version, never a pre-release build and never a next major.
	DefaultChartSemver             = ">=2.8.0 <3.0.0"
	DefaultHelmReleaseInterval     = "10m"
	DefaultOCIRepositoryInterval   = "30m"
	DefaultHelmReleaseAPIVersion   = "helm.toolkit.fluxcd.io/v2"
	DefaultOCIRepositoryAPIVersion = "source.toolkit.fluxcd.io/v1"
	// DefaultHarnessName is the platform Harness every agent runs on.
	DefaultHarnessName = "kagent"
)

// The Generic chart values contract since 1.x, for anyone rewriting 0.x
// values: RemovedValuePaths are the 0.x keys the chart refuses
// (additionalProperties: false), RenamedValuePaths the ones that moved.
var (
	RemovedValuePaths = []string{
		"agent.runtime", "replicas", "resources", "nodeSelector", "tolerations",
		"muster.serverRef", "muster.allowedHeaders", "muster.stsWellKnownUri", "skills.gitAuthSecretRef",
	}
	RenamedValuePaths = map[string]string{"muster.toolNames": "muster.tools"}
)

// TenantCredentialPrefix is the name prefix of the Secrets a tenant's agents
// may name as a credential; the installation's skills credential never
// carries it, so no tenant names that one.
const TenantCredentialPrefix = "tenant-credential-" // #nosec G101 -- a Secret name prefix, not a credential

// SkillsGitAuthValuesKey is the chart value that fans one read credential
// out to every git skill and git plugin: {name: <Secret>}.
const SkillsGitAuthValuesKey = "skillsGitAuthSecretRef"

const (
	skillsValuesKey  = "skills"
	pluginsValuesKey = "plugins"
)

// IsInstallationSkillsGitAuth reports whether name is the installation's
// skills credential, under its current or a previous name.
func (c ComposeConfig) IsInstallationSkillsGitAuth(name string) bool {
	return name != "" && (name == c.SkillsGitAuthSecretName || slices.Contains(c.SkillsGitAuthPreviousSecretNames, name))
}

// skillsGitAuth is the credential Secret an agent with these skills and
// plugins reads them with: its own, else the installation's (never with
// SkillsGitAuthOwnOnly); none without a git source. An own Secret that is
// the installation's, under any of its names, is the installation's current
// one.
func skillsGitAuth(own string, skills Skills, plugins Plugins, cfg ComposeConfig) string {
	if cfg.IsInstallationSkillsGitAuth(own) || (own != "" && own == cfg.SharedSkillsSecretName) {
		own = ""
	}
	hasGit := false
	for _, sk := range skills {
		hasGit = hasGit || sk.Git != nil
	}
	for _, pl := range plugins {
		hasGit = hasGit || pl.Git != nil
	}
	if !hasGit {
		return ""
	}
	if cfg.SkillsGitAuthOwnOnly {
		// In an organization namespace the shared skills credential reads
		// the installation's skill sources, for an agent whose git sources
		// are all among them (admission admits it only there).
		if own == "" && cfg.SharedSkillsHere && cfg.SharedSkillsSecretName != "" && allSharedSources(skills, plugins, cfg.SharedSkillsSources) {
			return cfg.SharedSkillsSecretName
		}
		return own
	}
	return orDefault(own, cfg.SkillsGitAuthSecretName)
}

// MaxSystemMessageLength is the agent chart's cap on agent.systemMessage: the
// compiled agent config must fit Substrate's 32768-character env value limit.
const MaxSystemMessageLength = 20000

// ValidateSystemMessage checks the system prompt against the chart's cap,
// counted in characters (code points), as the chart schema counts it. An
// egress note in it does not count: the write takes it out.
func ValidateSystemMessage(message string) error {
	if length := utf8.RuneCountInString(withoutEgressNote(message)); length > MaxSystemMessageLength {
		return invalidf("systemMessage is %d characters; the agent chart accepts at most %d. Move long reference material into a skill", length, MaxSystemMessageLength)
	}
	return nil
}

var dns1123 = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

// ValidateName checks the technical name before it is used: a DNS-1123 label
// of at most 63 characters. The name is a path segment of every request
// agent-manager makes for the agent (Kubernetes, kagent's API) and of the
// files a commit writes, so it is checked before any of them; what the
// Agent object accepts beyond that is the dry-run's answer.
func ValidateName(name string) error {
	if name == "" {
		return invalidf("name is required")
	}
	if len(name) > 63 {
		return invalidf("name %q is longer than 63 characters", name)
	}
	if !dns1123.MatchString(name) {
		return invalidf("name %q must be a DNS-1123 label: lowercase letters, digits and '-', starting and ending alphanumeric", name)
	}
	return nil
}

// BuildValues composes the chart values from a spec whose skills are pinned
// (see pinSources). Only what the caller set is emitted so the chart's
// defaults apply to everything else — the same rule as the portal (an empty
// prompt means "the chart's default prompt").
func BuildValues(spec Spec, cfg ComposeConfig) map[string]any {
	agent := map[string]any{
		// Pin the technical name so it does not depend on Flux's release-name
		// derivation.
		"name": spec.Name,
	}
	if strings.TrimSpace(spec.DisplayName) != "" {
		agent["displayName"] = spec.DisplayName
	}
	setOrDeleteList(agent, "tags", tags.Normalize(spec.Tags))
	if strings.TrimSpace(spec.Description) != "" {
		agent["description"] = spec.Description
	}
	if strings.TrimSpace(spec.IconURL) != "" {
		agent["iconUrl"] = spec.IconURL
	}
	if strings.TrimSpace(spec.SystemMessage) != "" {
		agent["systemMessage"] = spec.SystemMessage
	}
	// The Harness the caller named, else the platform's: the Agent object's
	// spec.harnessRef.name.
	agent["harness"] = orDefault(spec.Harness, orDefault(cfg.HarnessName, DefaultHarnessName))
	setOrDeleteList(agent, "egress", spec.Egress)
	setOrDeleteList(agent, "egressPolicyRefs", spec.EgressPolicyRefs)
	values := map[string]any{
		"agent":       agent,
		"modelConfig": map[string]any{"name": spec.ModelConfig},
	}
	if skills := skillsValues(spec.Skills); skills != nil {
		values[skillsValuesKey] = skills
	}
	if plugins := pluginsValues(spec.Plugins); plugins != nil {
		values["plugins"] = plugins
	}
	if name := skillsGitAuth(spec.GitAuthSecretName, spec.Skills, spec.Plugins, cfg); name != "" {
		values[SkillsGitAuthValuesKey] = map[string]any{"name": name}
	}
	if len(spec.Toolset) > 0 {
		// Exactly the declared list, as the chart's top-level value. Never
		// muster.tools: that key narrows the binding, not the toolset.
		values[ToolsetValuesKey] = toAnySlice(spec.Toolset)
	}
	if muster := musterValues(cfg); len(muster) > 0 {
		values["muster"] = muster
	}
	if len(spec.Labels) > 0 {
		values["labels"] = toAnyMap(spec.Labels)
	}
	if len(spec.Annotations) > 0 {
		values["annotations"] = toAnyMap(spec.Annotations)
	}
	if len(spec.Connectors) > 0 {
		setConnectors(values, spec.Connectors)
	}
	setDefaultWorkspace(values, spec.DefaultWorkspace)
	setDefaultToolchains(values, spec.DefaultToolchains)
	setKagentVersion(values)
	return values
}

// kagentVersion is the kagent release line every agent runs on: agent-manager
// calls kagent.api.v1, which only kagent 2 serves.
const kagentVersion = "2"

// kagentValuesKey is the agent chart's block that names the kagent the agent
// runs on; its version decides the shape of the rendered Agent.
const kagentValuesKey = "kagent"

// setKagentVersion sets the agent chart's kagent.version to kagentVersion,
// keeping any other key of the block.
func setKagentVersion(values map[string]any) {
	block, _ := values[kagentValuesKey].(map[string]any)
	if block == nil {
		block = map[string]any{}
	}
	block["version"] = kagentVersion
	values[kagentValuesKey] = block
}

// BuildHelmRelease composes the HelmRelease of an agent.
func BuildHelmRelease(name, namespace string, values map[string]any, cfg ComposeConfig) *unstructured.Unstructured {
	spec := map[string]any{
		"interval": orDefault(cfg.HelmReleaseInterval, DefaultHelmReleaseInterval),
	}
	if cfg.ServiceAccountName != "" {
		spec["serviceAccountName"] = cfg.ServiceAccountName
	}
	spec["chartRef"] = map[string]any{
		"kind":      kindOCIRepository,
		"name":      orDefault(cfg.ChartName, "agent"),
		"namespace": namespace,
	}
	spec["values"] = values
	metadata := map[string]any{
		"name":      name,
		"namespace": namespace,
		"labels":    map[string]any{ManagedByLabel: ManagedByValue},
	}
	if creator := creatorOf(values); len(creator) > 0 {
		metadata["annotations"] = creator
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": orDefault(cfg.HelmReleaseAPIVersion, DefaultHelmReleaseAPIVersion),
		"kind":       "HelmRelease",
		"metadata":   metadata,
		"spec":       spec,
	}}
}

// creatorAnnotations record who created an agent; agent-manager alone
// writes them.
var creatorAnnotations = []string{CreatedByAnnotation, CreatedByNameAnnotation}

// creatorOf reads the creator annotations from the chart's annotations value.
func creatorOf(values map[string]any) map[string]any {
	annotations, _ := values["annotations"].(map[string]any)
	creator := map[string]any{}
	for _, k := range creatorAnnotations {
		if v, _ := annotations[k].(string); v != "" {
			creator[k] = v
		}
	}
	return creator
}

// setCreator records the creator in the chart's annotations value, which
// the chart puts on the Agent object; BuildHelmRelease copies it onto the
// HelmRelease. No caller (a server without OAuth) records nothing; no
// display name records the identifier only.
func setCreator(values map[string]any, creator, name string) {
	if creator == "" {
		return
	}
	annotations, _ := values["annotations"].(map[string]any)
	if annotations == nil {
		annotations = map[string]any{}
	}
	annotations[CreatedByAnnotation] = creator
	if name != "" {
		annotations[CreatedByNameAnnotation] = name
	}
	values["annotations"] = annotations
}

// keepCreator carries the creator of before into after: an update never
// changes it. A change asked for is refused.
func keepCreator(before, after map[string]any, requested map[string]string) error {
	creator := creatorOf(before)
	for _, k := range creatorAnnotations {
		if v, ok := requested[k]; ok && v != creator[k] {
			return invalidf("annotation %s records who created the agent and cannot be changed", k)
		}
	}
	annotations, _ := after["annotations"].(map[string]any)
	for _, k := range creatorAnnotations {
		delete(annotations, k)
	}
	if len(creator) == 0 {
		if len(annotations) == 0 {
			delete(after, "annotations")
		}
		return nil
	}
	if annotations == nil {
		annotations = map[string]any{}
	}
	for k, v := range creator {
		annotations[k] = v
	}
	after["annotations"] = annotations
	return nil
}

// BuildOCIRepository composes the shared chart source of a namespace.
func BuildOCIRepository(namespace string, cfg ComposeConfig) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": orDefault(cfg.OCIRepositoryAPIVersion, DefaultOCIRepositoryAPIVersion),
		"kind":       kindOCIRepository,
		"metadata": map[string]any{
			"name":      orDefault(cfg.ChartName, "agent"),
			"namespace": namespace,
			"labels":    map[string]any{ManagedByLabel: ManagedByValue},
		},
		"spec": map[string]any{
			"interval": orDefault(cfg.OCIRepositoryInterval, DefaultOCIRepositoryInterval),
			"url":      orDefault(cfg.ChartOCIURL, DefaultChartOCIURL),
			"ref":      chartRef(cfg),
		},
	}}
}

// chartRef is the OCIRepository's ref: the range, and the tag filter where one
// is configured.
func chartRef(cfg ComposeConfig) map[string]any {
	ref := map[string]any{"semver": orDefault(cfg.ChartSemver, DefaultChartSemver)}
	if cfg.ChartSemverFilter != "" {
		ref["semverFilter"] = cfg.ChartSemverFilter
	}
	return ref
}

// ToYAML renders an object as YAML (what the applied manifest looks like).
func ToYAML(obj *unstructured.Unstructured) string {
	out, err := yaml.Marshal(obj.Object)
	if err != nil {
		return fmt.Sprintf("# marshal error: %v\n", err)
	}
	return string(out)
}

// ComposeManifests renders the pair for a namespace and values.
func ComposeManifests(name, namespace string, values map[string]any, cfg ComposeConfig) Manifests {
	return Manifests{
		OCIRepository: ToYAML(BuildOCIRepository(namespace, cfg)),
		HelmRelease:   ToYAML(BuildHelmRelease(name, namespace, values, cfg)),
		Values:        values,
	}
}

func orDefault(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

// musterValues is the platform's part of the chart's muster block.
func musterValues(cfg ComposeConfig) map[string]any {
	muster := map[string]any{}
	if cfg.MusterURL != "" {
		muster["url"] = cfg.MusterURL
	}
	if cfg.MusterResourceIdentifier != "" {
		muster["actorJwt"] = map[string]any{"audiences": []any{cfg.MusterResourceIdentifier}}
	}
	return muster
}

func toAnySlice(in []string) []any {
	out := make([]any, len(in))
	for i, s := range in {
		out[i] = s
	}
	return out
}

func toAnyMap(in map[string]string) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
