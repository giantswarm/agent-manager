package api

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// modelSwitch is the modelChange of a move that switches the agent from the
// model from, which the target namespace ns lacks, to to, ns's default.
func modelSwitch(from, to, ns string) map[string]any {
	return map[string]any{"from": from, "to": to, "reason": "modelConfig " + from + " does not exist in namespace " + ns + ": the move switches the agent to " + to + ", the default model of " + ns}
}

// The organization's model and its public model have different names, as
// an organization's admin names them in the portal. A move in either
// direction writes the target's default model in place of the agent's,
// which the target lacks, and keeps the rest of the values. Its dry run
// names the switch first, in modelChange and in a note, and writes nothing.
func TestAMoveSwitchesToTheTargetsDefaultModel(t *testing.T) {
	f, _, _ := moveFixture(t, model("claude-sonnet", true), in(model("claude-haiku", true), pubNS))
	createAgent(t, f, false, map[string]any{"modelConfig": "claude-sonnet"})

	for _, step := range []struct {
		to, from, at string
		model, def   string
	}{
		{to: "public", from: orgNS, at: pubNS, model: "claude-sonnet", def: "claude-haiku"},
		{to: "private", from: pubNS, at: orgNS, model: "claude-haiku", def: "claude-sonnet"},
	} {
		want := releaseValues(t, f, step.from)
		require.NoError(t, unstructured.SetNestedField(want, step.def, "modelConfig", "name"))
		change := modelSwitch(step.model, step.def, step.at)
		args := map[string]any{"organization": "payments", "name": "sre", "to": step.to, "dryRun": true}

		clearActions(f)
		text, isErr := f.call(t, ToolMoveAgent, args)
		require.False(t, isErr, text)
		got := decode(t, text)
		assert.Equal(t, change, got["modelChange"], "the dry run to %s names the switch", step.to)
		assert.Contains(t, got["notes"], change["reason"], "and states it")
		assert.Empty(t, liveWrites(f), "a dry run writes nothing")

		args["dryRun"] = false
		text, isErr = f.call(t, ToolMoveAgent, args)
		require.False(t, isErr, text)
		got = decode(t, text)
		assert.Equal(t, true, got["moved"])
		assert.Equal(t, change, got["modelChange"])
		assert.Nil(t, f.get(t, hrGVR, step.from, "sre"), "the source is deleted")
		assert.Equal(t, want, releaseValues(t, f, step.at), "the target names its default model, and the rest of the values as they were")
	}
}

// In mode commit the target's file in the pull request names the target's
// default model in place of the agent's, which the target lacks, in both
// directions; the answer names the switch, and so does the pull request's
// body.
func TestAMoveInModeCommitSwitchesToTheTargetsDefaultModel(t *testing.T) {
	for _, tc := range []struct {
		to           string
		public       bool
		file, target string
		model, def   string
		targetNS     string
	}{
		{to: "public", file: paymentsPath, target: publicPath, model: "claude-sonnet", def: "claude-haiku", targetNS: pubNS},
		{to: "private", public: true, file: publicPath, target: paymentsPath, model: "claude-haiku", def: "claude-sonnet", targetNS: orgNS},
	} {
		t.Run(tc.to, func(t *testing.T) {
			base := privateAgentInGit()
			if tc.public {
				base = publicAgentInGit()
			}
			base[tc.file+"/agent-manager/sre.yaml"] = []byte("apiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata:\n  name: sre\nspec:\n  values:\n    agent:\n      name: sre\n    modelConfig:\n      name: " + tc.model + "\n")
			f, fake := publicCommitFixture(t, base, orgChartSource(), model("claude-sonnet", true), in(model("claude-haiku", true), pubNS))
			applyAgent(t, f, tc.public)

			text, isErr := f.call(t, ToolMoveAgent, map[string]any{"organization": "payments", "name": "sre", "to": tc.to, "mode": "commit"})
			require.False(t, isErr, text)
			assert.Equal(t, modelSwitch(tc.model, tc.def, tc.targetNS), decode(t, text)["modelChange"])
			require.Len(t, fake.PullRequests(), 1)
			pr := fake.PullRequests()[0]
			moved := parseFile(t, fake.Files(mcRepo, pr.Head)[tc.target+"/agent-manager/sre.yaml"])
			name, _, _ := unstructured.NestedString(moved.Object, "spec", "values", "modelConfig", "name")
			assert.Equal(t, tc.def, name, "the target's file names the target's default model")
			assert.Contains(t, pr.Body, "Namespace `"+tc.targetNS+"` has no ModelConfig `"+tc.model+"`, the agent's model: the moved release names `"+tc.def+"`")
		})
	}
}

// An agent whose values name no model moves with values that name none: the
// move picks no model for it, though the target has a default model, and
// answers no switch.
func TestAMoveOfAnAgentWithoutAModelPicksNone(t *testing.T) {
	f, _, _ := moveFixture(t, in(model("claude-haiku", true), pubNS))
	createAgent(t, f, false, nil)
	hr := f.get(t, hrGVR, orgNS, "sre")
	unstructured.RemoveNestedField(hr.Object, "spec", "values", "modelConfig")
	require.NoError(t, f.dyn.Tracker().Update(hrGVR, hr, orgNS))
	values := releaseValues(t, f, orgNS)

	text, isErr := f.call(t, ToolMoveAgent, map[string]any{"organization": "payments", "name": "sre", "to": "public"})
	require.False(t, isErr, text)
	assert.NotContains(t, decode(t, text), "modelChange")
	assert.Equal(t, values, releaseValues(t, f, pubNS), "the target's values name no model either")
}

// setModelOverride sets the escape hatch extraAgentSpec.modelConfig.name of
// the live release sre in ns to name, which the chart renders over
// modelConfig.name.
func setModelOverride(t *testing.T, f *orgFixture, ns, name string) {
	t.Helper()
	hr := f.get(t, hrGVR, ns, "sre")
	require.NoError(t, unstructured.SetNestedField(hr.Object, name, "spec", "values", "extraAgentSpec", "modelConfig", "name"))
	require.NoError(t, f.dyn.Tracker().Update(hrGVR, hr, ns))
}

// The chart renders extraAgentSpec.modelConfig.name over modelConfig.name,
// so a switch of modelConfig.name to the target's default would not reach
// the moved Agent. A move whose override names a model the target lacks is
// refused, in mode apply and in mode commit: it says to take the override
// out, and writes nothing.
func TestAMoveRefusesAModelOverrideTheTargetLacks(t *testing.T) {
	const want = "invalid_request: extraAgentSpec.modelConfig: the agent's values set extraAgentSpec.modelConfig.name \"claude-sonnet\", which the chart renders over modelConfig.name, and namespace " + pubNS + " has no ModelConfig \"claude-sonnet\", so the move cannot switch the agent to a model there; take extraAgentSpec.modelConfig out where the values are managed first; nothing was written"

	t.Run("apply", func(t *testing.T) {
		f, _, _ := moveFixture(t, model("claude-sonnet", true), in(model("claude-haiku", true), pubNS))
		createAgent(t, f, false, map[string]any{"modelConfig": "claude-sonnet"})
		setModelOverride(t, f, orgNS, "claude-sonnet")
		values := releaseValues(t, f, orgNS)
		clearActions(f)

		text, isErr := f.call(t, ToolMoveAgent, map[string]any{"organization": "payments", "name": "sre", "to": "public"})
		require.True(t, isErr, text)
		assert.Equal(t, want, text)
		assert.Empty(t, liveWrites(f), "nothing is written")
		assert.Equal(t, values, releaseValues(t, f, orgNS), "the source stays as it was")
		assert.Nil(t, f.get(t, hrGVR, pubNS, "sre"), "the target gets nothing")
	})

	t.Run("commit", func(t *testing.T) {
		base := privateAgentInGit()
		base[paymentsPath+"/agent-manager/sre.yaml"] = []byte("apiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata:\n  name: sre\nspec:\n  values:\n    agent:\n      name: sre\n    modelConfig:\n      name: claude-sonnet\n    extraAgentSpec:\n      modelConfig:\n        name: claude-sonnet\n")
		f, fake := publicCommitFixture(t, base, orgChartSource(), model("claude-sonnet", true), in(model("claude-haiku", true), pubNS))
		applyAgent(t, f, false)
		clearActions(f)

		text, isErr := f.call(t, ToolMoveAgent, map[string]any{"organization": "payments", "name": "sre", "to": "public", "mode": "commit"})
		require.True(t, isErr, text)
		assert.Equal(t, want, text)
		assert.Empty(t, fake.PullRequests(), "no pull request is opened")
		assert.Empty(t, liveWrites(f), "nothing is written live")
	})
}

// The model that the chart renders decides: the moved Agent runs on the
// override's model when the target holds it, and an empty override renders
// an empty name, so the move switches nothing, though the target lacks
// modelConfig.name and has a default model, and answers no modelChange.
// (The Agent's CRD refuses an empty name; this fake API server does not run
// its CEL rules, so the empty case moves here.)
func TestAMoveKeepsTheModelOfAnOverride(t *testing.T) {
	for _, tc := range []struct{ name, override string }{
		{name: "the target holds the override's model", override: "claude-opus"},
		{name: "an empty override renders no model", override: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _, _ := moveFixture(t, model("claude-sonnet", true), in(model("claude-haiku", true), pubNS), in(model("claude-opus", false), pubNS))
			createAgent(t, f, false, map[string]any{"modelConfig": "claude-sonnet"})
			setModelOverride(t, f, orgNS, tc.override)
			values := releaseValues(t, f, orgNS)

			text, isErr := f.call(t, ToolMoveAgent, map[string]any{"organization": "payments", "name": "sre", "to": "public"})
			require.False(t, isErr, text)
			got := decode(t, text)
			assert.Equal(t, true, got["moved"])
			assert.NotContains(t, got, "modelChange")
			assert.Equal(t, values, releaseValues(t, f, pubNS), "the target's values keep the override and modelConfig.name as they were")
		})
	}
}
