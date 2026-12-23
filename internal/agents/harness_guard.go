package agents

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/giantswarm/agent-manager/internal/skillmanager"
)

// An agent on a Harness that does not run the `kagent` runtime (spec.claude,
// spec.codex, spec.byo, or any runtime added later) is a coding agent: it
// runs a coding CLI with a shell in a sandbox, and its network is the
// platform's list for its Harness. agent-manager writes that list at write
// time, on create_agent, update_agent and validate_agent, on the values it
// writes: a HelmRelease applied directly bypasses it. Which muster tools the
// agent reaches is its toolset, the person's choice as on any other agent. An
// agent on a kagent Harness is not touched, except that its plugins are held
// to the Agent Plugins format, as a codex or omp agent's are.

// The runtimes of a Harness: the one key of its spec besides the workload,
// the environment and the Substrate policy.
const (
	KagentRuntime = "kagent"
	ClaudeRuntime = "claude"
	CodexRuntime  = "codex"
	BYORuntime    = "byo"
)

// harnessSpecFields are the Harness spec fields that are no runtime.
var harnessSpecFields = map[string]bool{"workload": true, "env": true, "substrate": true}

// egressNoteHeading opens the egress note, the section the agent chart
// appends to a coding agent's system prompt when agent.platformPrompt.egressNote
// is set. The section is the chart's: the person's prompt never carries it.
const egressNoteHeading = "## Network access (set by the platform)"

// egressNotePattern matches an egress note inside a prompt: a line that is
// its heading and the paragraph after it, up to the next blank line, in any
// line endings. agent-manager wrote the note into agent.systemMessage before
// the chart rendered it, so values and prompts pasted from them still carry
// it; the chart takes such a note out of agent.systemMessage the same way.
var egressNotePattern = regexp.MustCompile(`(?m)\s*^[ \t]*` + regexp.QuoteMeta(egressNoteHeading) + `[ \t]*\r?$(?:\n[ \t]*\r?$)*(?:\n[^\r\n]*\S[^\r\n]*\r?$)*`)

// leadingBlankLines are the empty lines a prompt starts with once a note at
// its top is taken out.
var leadingBlankLines = regexp.MustCompile(`\A(?:[ \t]*\r?\n)+`)

// harnessRuntime is the runtime a Harness object runs, empty for none (the
// platform Harness absent).
func harnessRuntime(h *unstructured.Unstructured) string {
	if h == nil {
		return ""
	}
	spec, _, _ := unstructured.NestedMap(h.Object, "spec")
	keys := make([]string, 0, 1)
	for key := range spec {
		if !harnessSpecFields[key] {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	if len(keys) == 0 {
		return ""
	}
	return keys[0]
}

// isCodingRuntime reports whether a Harness runtime runs a coding CLI: every
// runtime but kagent's.
func isCodingRuntime(runtime string) bool {
	return runtime != "" && runtime != KagentRuntime
}

// runtimeLabel names what a runtime runs, in messages.
func runtimeLabel(runtime string) string {
	switch runtime {
	case KagentRuntime:
		return "the kagent runtime"
	case ClaudeRuntime:
		return "Claude Code"
	case CodexRuntime:
		return "Codex"
	case BYORuntime:
		return "a coding agent of its own image (byo)"
	}
	return "a coding agent (runtime " + runtime + ")"
}

// harnessEgress is the platform's origin list for a Harness: what a coding
// agent on it may reach besides what its revision compiles. listed is false
// when the platform has no entry for the Harness at all, which an empty list
// (no origin on purpose) is not.
func (s *Service) harnessEgress(harness string) (origins []string, listed bool) {
	origins, listed = s.cfg.HarnessEgress[harness]
	return slices.Clone(origins), listed
}

// guardCoding checks and completes the values of an agent on a coding
// Harness: the egress becomes the Harness's list (requested origins outside
// it are refused), the chart appends the egress note to the system prompt
// (agent.platformPrompt.egressNote, never agent.systemMessage), and the model
// and plugins are ones the runtime takes. requested is the egress the caller
// asked for, nil when the write leaves it alone. A Harness origin a curated
// EgressPolicy carries is reached through that policy instead
// (ReferCuratedEgress), with the Session person's credential, and so is the
// origin of a model without a key of its own (ReferModelEgress; before is
// the release's values ahead of an update, nil on a create); a caller who
// may not list the namespace's EgressPolicies keeps the raw origins. A
// Harness the platform has no origin entry for is refused: its agents would
// silently reach nothing.
// Every refusal is returned; values are completed even when one is.
func (s *Service) guardCoding(ctx context.Context, st *site, harness, runtime string, before, values map[string]any, requested []string) ([]error, error) {
	var errs []error
	agentBlock, _ := values["agent"].(map[string]any)
	if agentBlock == nil {
		agentBlock = map[string]any{}
		values["agent"] = agentBlock
	}

	allowed, listed := s.harnessEgress(harness)
	if !listed {
		errs = append(errs, invalidf("Harness %s runs %s but agent-manager has no egress entry for it (chart harness.egress.%s, --harness-egress): an agent on it would reach no origin; the platform adds the entry, an empty list when it should reach none", harness, runtimeLabel(runtime), harness))
	}
	for _, origin := range requested {
		if !slices.ContainsFunc(allowed, func(a string) bool { return canonicalOrigin(a) == canonicalOrigin(origin) }) {
			errs = append(errs, invalidf("egress origin %q is not one of Harness %s's origins (%s): a coding agent reaches its Harness's origins only, which the platform sets", origin, harness, listOrNone(allowed)))
		}
	}
	policies, listErr := s.listEgressPolicies(ctx, st)
	if listErr != nil && !errors.Is(listErr, ErrForbidden) {
		return nil, listErr
	}
	curated := CuratedEgressOrigins(policies)
	if len(allowed) > 0 {
		agentBlock["egress"] = toAnySlice(allowed)
		ReferCuratedEgress(agentBlock, curated)
	} else {
		delete(agentBlock, "egress")
	}
	if listErr == nil {
		origin, err := s.keylessModelOrigin(ctx, st, values)
		if err != nil {
			return nil, err
		}
		var previous string
		if before != nil {
			if previous, err = s.keylessModelOrigin(ctx, st, before); err != nil {
				return nil, err
			}
		}
		var harnessPolicies []string
		for _, o := range allowed {
			harnessPolicies = append(harnessPolicies, curated[canonicalOrigin(o)]...)
		}
		ReferModelEgress(agentBlock, curated, origin, previous, harnessPolicies)
	}

	if s.chartRendersEgressNote(ctx) {
		setEgressNote(agentBlock, true)
	}

	switch {
	case listErr != nil && len(egressPolicyRefsFromValues(values)) > 0:
		// Whether a reference is curated cannot be read as this caller.
		errs = append(errs, listErr)
	case listErr == nil:
		if err := refuseCodingEgressPolicies(policies, harness, values); err != nil {
			errs = append(errs, err)
		}
	}
	errs = append(errs, refuseApproval(runtime, values)...)
	if err := s.checkModelProtocol(ctx, st, harness, runtime, values); err != nil {
		if !isDomainError(err) {
			return nil, err
		}
		errs = append(errs, err)
	}
	return errs, nil
}

// refuseApproval refuses a requireApproval binding and tool bindings beside
// muster's: a coding agent reaches its tools through muster only, and a
// process its CLI starts can answer an approval itself.
func refuseApproval(runtime string, values map[string]any) []error {
	var errs []error
	if on, _, _ := unstructured.NestedBool(values, "muster", "requireApproval"); on {
		errs = append(errs, invalidf("muster.requireApproval: a coding agent takes no requireApproval binding: approval is no boundary against %s, which can answer it from its own sandbox; the agent reaches its tools through muster only, which authorizes every call as the person", runtimeLabel(runtime)))
	}
	if extra, _ := values[extraToolsValuesKey].([]any); len(extra) > 0 {
		msg := fmt.Sprintf("extraTools: a coding agent reaches tools through muster only (its toolset); drop the %d extra binding(s)", len(extra))
		if connectors := connectorsFromValues(values); len(connectors) > 0 {
			msg += fmt.Sprintf(": connectors %s need an agent on a kagent Harness", strings.Join(connectors, ", "))
		}
		errs = append(errs, invalidf("%s", msg))
	}
	if tools, found, _ := unstructured.NestedFieldNoCopy(values, "extraAgentSpec", "tools"); found && tools != nil {
		errs = append(errs, invalidf("extraAgentSpec.tools: a coding agent reaches tools through muster only (its toolset)"))
	}
	return errs
}

// The ModelConfig providers and the OpenAI API format the runtimes' compilers
// accept.
const (
	providerAnthropic         = "Anthropic"
	providerAnthropicVertexAI = "AnthropicVertexAI"
	providerBedrock           = "Bedrock"
	providerOpenAI            = "OpenAI"
	openAIAPIFormatResponses  = "responses"
)

// checkModelProtocol refuses a ModelConfig the Harness's runtime cannot
// reach, by the rules its compiler in kagent enforces: claude speaks the
// Anthropic protocol (Anthropic, Bedrock, AnthropicVertexAI); codex the
// OpenAI Responses API (OpenAI with apiFormat responses, Bedrock gpt-*
// models). A byo runtime's protocol is its image's, unchecked here. A
// ModelConfig that is not there is requireModelConfig's to report.
func (s *Service) checkModelProtocol(ctx context.Context, st *site, harness, runtime string, values map[string]any) error {
	if runtime != ClaudeRuntime && runtime != CodexRuntime {
		return nil
	}
	name, _, _ := unstructured.NestedString(values, "modelConfig", "name")
	if name == "" {
		return nil
	}
	mc, err := s.getObject(ctx, st.agent, s.modelConfigGVR(), st.ns(), name, "modelconfig")
	if err != nil || mc == nil {
		return err
	}
	provider, _, _ := unstructured.NestedString(mc.Object, "spec", "provider")
	model, _, _ := unstructured.NestedString(mc.Object, "spec", "model")
	refuse := func(reason string) error {
		return invalidf("modelConfig %s (provider %s, model %s): Harness %s runs %s, which %s", name, provider, model, harness, runtimeLabel(runtime), reason)
	}
	switch runtime {
	case ClaudeRuntime:
		switch provider {
		case providerAnthropic, providerBedrock, providerAnthropicVertexAI:
			return nil
		}
		return refuse("speaks the Anthropic protocol only: pick an Anthropic, Bedrock or AnthropicVertexAI ModelConfig")
	default: // codex
		switch provider {
		case providerOpenAI:
			if format, _, _ := unstructured.NestedString(mc.Object, "spec", "openAI", "apiFormat"); format != openAIAPIFormatResponses {
				return refuse(fmt.Sprintf("speaks the OpenAI Responses API only: the ModelConfig's openAI.apiFormat is %q, not %q", orDefault(format, "chatCompletions"), openAIAPIFormatResponses))
			}
			return nil
		case providerBedrock:
			if !strings.HasPrefix(model, "gpt-") {
				return refuse("reaches only OpenAI gpt-* models on Bedrock")
			}
			return nil
		}
		return refuse("speaks the OpenAI Responses API only: pick an OpenAI ModelConfig with openAI.apiFormat responses, or a Bedrock gpt-* one")
	}
}

// PluginFormats tells a Claude-format plugin (a .claude-plugin/plugin.json
// manifest and no root plugin.json) from an Agent Plugins one. The skills
// resolver implements it for git sources.
type PluginFormats interface {
	// ClaudeFormatPlugin reports whether the plugin at path of repoURL at
	// commit is Claude-format.
	ClaudeFormatPlugin(ctx context.Context, repoURL, commit, path string) (bool, error)
}

// checkPlugins refuses a Claude-format git plugin on the Harnesses that read
// Agent Plugins only, kagent, codex and omp, which fail such an agent at
// boot; it is never converted. A plugin in accepted (the pins of a release
// that keeps its Harness) is not looked up again. An OCI plugin's format is
// known only once pulled: the runtime reports it. The rule is kagent's
// materialiser's, which ClaudeFormatPlugin copies.
func (s *Service) checkPlugins(ctx context.Context, harness string, h *unstructured.Unstructured, values map[string]any, accepted Plugins) []error {
	formats, ok := s.pinner.(PluginFormats)
	runs, only := agentPluginsReader(h)
	if !only || !ok {
		return nil
	}
	var errs []error
	for i, p := range effectivePlugins(values) {
		if p.Git == nil || slices.ContainsFunc(accepted, p.samePin) {
			continue
		}
		claude, err := formats.ClaudeFormatPlugin(ctx, p.Git.URL, p.Git.Commit, p.Path)
		_, grant := errors.AsType[*skillmanager.GrantRequiredError](err)
		switch {
		case grant:
			// The person's grant is what the lookup needs: say so, typed.
			errs = append(errs, sourceError(fmt.Sprintf("plugins[%d]", i), err))
		case err != nil:
			errs = append(errs, invalidf("plugins[%d] (%s): its format could not be checked for Harness %s, which reads Agent Plugins only: %v", i, p.Git.URL, harness, err))
		case claude:
			errs = append(errs, invalidf("plugins[%d] (%s) is a Claude-format plugin (.claude-plugin/plugin.json): Harness %s runs %s, which reads the Agent Plugins format only (plugin.json at the plugin root); drop it or use its skills as skills", i, p.Git.URL, harness, runs))
		}
	}
	return errs
}

// firstRefusal is the refusal a write answers of errs: a missing grant
// first, which the person can give before anything else is worth fixing,
// else the first.
func firstRefusal(errs []error) error {
	for _, err := range errs {
		if _, grant := errors.AsType[*GrantRequiredError](err); grant {
			return err
		}
	}
	return errs[0]
}

// ompHarnessImage is the repository name of the kagent line's omp-harness
// image, the one a BYO Harness runs oh-my-pi from.
const ompHarnessImage = "omp-harness"

// agentPluginsReader names what a Harness runs and reports whether it skips
// a Claude-format plugin's Claude part and so cannot load one: the kagent
// runtime, codex, and omp, whose adapter refuses a Claude-format plugin at
// boot. omp is a byo runtime, and spec.byo says nothing about what runs: a
// BYO Harness is omp by its workload image, the kagent line's omp-harness. Any
// other BYO image may read Claude-format plugins and is left alone.
func agentPluginsReader(h *unstructured.Unstructured) (string, bool) {
	switch runtime := harnessRuntime(h); runtime {
	case KagentRuntime, CodexRuntime:
		return runtimeLabel(runtime), true
	case BYORuntime:
		image, _, _ := unstructured.NestedString(h.Object, "spec", "workload", "image")
		if imageRepositoryName(image) == ompHarnessImage {
			return "oh-my-pi", true
		}
	}
	return "", false
}

// imageRepositoryName is the last path element of an image reference's
// repository, without its tag or digest.
func imageRepositoryName(image string) string {
	image, _, _ = strings.Cut(image, "@")
	name := image[strings.LastIndex(image, "/")+1:]
	name, _, _ = strings.Cut(name, ":")
	return name
}

// effectivePlugins are the plugins the rendered Agent carries: an
// extraAgentSpec plugins override when there is one, else the values' list.
func effectivePlugins(values map[string]any) Plugins {
	extra, _ := values["extraAgentSpec"].(map[string]any)
	if list, ok := extra[pluginsValuesKey].([]any); ok {
		obj := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"template": map[string]any{pluginsValuesKey: list}}}}
		return pluginsFromObject(obj)
	}
	return pluginsFromValues(values)
}

// samePin reports whether o is p's git source at the same commit and path.
func (p Plugin) samePin(o Plugin) bool {
	return p.Git != nil && o.Git != nil && p.Git.URL == o.Git.URL && p.Git.Commit == o.Git.Commit && p.Path == o.Path
}

// withoutEgressNote is prompt without an egress note: the person's part of a
// prompt the chart rendered, or of values that still carry a note in
// agent.systemMessage. The person's leading indentation stays.
func withoutEgressNote(prompt string) string {
	own := egressNotePattern.ReplaceAllString(prompt, "")
	if own == prompt {
		return prompt
	}
	return strings.TrimRightFunc(leadingBlankLines.ReplaceAllString(own, ""), unicode.IsSpace)
}

// chartRendersEgressNote reports whether the agent chart that validates and
// renders the agents takes agent.platformPrompt (2.4.0 on). An installation
// held on an older chart keeps its values as they are: the older chart's
// schema refuses the key.
func (s *Service) chartRendersEgressNote(ctx context.Context) bool {
	doc, _ := s.chart.Schema(ctx).Document.(map[string]any)
	_, found, _ := unstructured.NestedFieldNoCopy(doc, "properties", "agent", "properties", "platformPrompt")
	return found
}

// dropEgressNote takes the egress note off the values of an agent on a kagent
// Harness: the flag and a note in agent.systemMessage.
func dropEgressNote(values map[string]any) {
	agentBlock, _ := values["agent"].(map[string]any)
	setEgressNote(agentBlock, false)
}

// setEgressNote sets or clears agent.platformPrompt.egressNote, the chart
// value that appends the egress note, and drops a note from
// agent.systemMessage, deleting a prompt that held nothing else so the chart
// default applies.
func setEgressNote(agentBlock map[string]any, on bool) {
	if prompt, ok := agentBlock["systemMessage"].(string); ok {
		if own := withoutEgressNote(prompt); own == "" {
			delete(agentBlock, "systemMessage")
		} else {
			agentBlock["systemMessage"] = own
		}
	}
	platform, _ := agentBlock["platformPrompt"].(map[string]any)
	if on {
		if platform == nil {
			platform = map[string]any{}
			agentBlock["platformPrompt"] = platform
		}
		platform["egressNote"] = true
		return
	}
	delete(platform, "egressNote")
	if platform != nil && len(platform) == 0 {
		delete(agentBlock, "platformPrompt")
	}
}

func listOrNone(list []string) string {
	if len(list) == 0 {
		return "none"
	}
	return strings.Join(list, ", ")
}
