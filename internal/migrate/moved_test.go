package migrate

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// The installation moves github and pagerduty (tool prefix pd) from muster's
// namespace to public-agents; kubernetes stays.
var movedConnectors = []MovedConnector{{Name: "github"}, {Name: "pagerduty", ToolPrefix: "pd"}}

// movedValues are 3.x values of an agent whose tools select both moved
// connectors whole, beside selectors no move touches: tool:x_pdq_list starts
// with pd but not with pd_.
func movedValues(name string) map[string]any {
	return map[string]any{
		"agent":       map[string]any{"name": name},
		"modelConfig": map[string]any{"name": "default-model-config"},
		"tools": []any{
			"server:github", map[string]any{"server:pagerduty": "Ask"},
			"server:kubernetes", "tool:x_pdq_list", "tool:x_kubernetes_get", "preset:read-only", "workflow:triage", "tool:core_mcpserver_list",
		},
	}
}

// movedRenamed are movedValues as muster names the moved connectors.
func movedRenamed(name string) map[string]any {
	values := movedValues(name)
	values["tools"] = []any{
		"server:public-agents/github", map[string]any{"server:public-agents/pagerduty": "Ask"},
		"server:kubernetes", "tool:x_pdq_list", "tool:x_kubernetes_get", "preset:read-only", "workflow:triage", "tool:core_mcpserver_list",
	}
	return values
}

// toolValues are 3.x values of an agent with tool selectors of the moved
// connectors, github's tool named github_ among them, and one of kept
// github_enterprise, whose prefix starts with github_: their names after the
// move cannot be known.
func toolValues(name string) map[string]any {
	return map[string]any{
		"agent":       map[string]any{"name": name},
		"modelConfig": map[string]any{"name": "default-model-config"},
		"tools": []any{
			"server:github", map[string]any{"tool:x_github_delete_repo": "Block"}, map[string]any{"tool:x_github_": "Block"},
			map[string]any{"tool:x_pd_create_incident": "Ask"}, "tool:x_github_enterprise_list",
		},
	}
}

// Without the input nothing is renamed. With it, the server selectors of the
// moved connectors in tools and toolset are renamed in every release the run
// writes, an organization's included, and nothing else; a second run changes
// nothing.
func TestMovedConnectorsRenameTheServerSelectors(t *testing.T) {
	ctx := t.Context()
	legacy := map[string]any{
		"agent":       map[string]any{"name": "legacy"},
		"modelConfig": map[string]any{"name": "default-model-config"},
		"toolset":     []any{"server:github", "server:public-agents/github", "preset:infrastructure"},
	}
	vf := valuesFromRelease(kagentNS, "vf", movedValues("vf"))
	vf.Object["status"].(map[string]any)["history"] = []any{map[string]any{"chartVersion": v3Latest, "status": "deployed"}}
	c := newCluster(
		ociRepository(kagentNS, v3Target),
		helmRelease(kagentNS, "triage", movedValues("triage"), v3Latest),
		helmRelease(kagentNS, "legacy", legacy, v3Latest),
		vf,
		ociRepository("org-acme", v3Target),
		helmRelease("org-acme", "hand", movedValues("hand"), v3Latest),
	)
	opts := Options{Namespaces: []string{kagentNS}, OrganizationNamespaces: []string{"org-acme"}}

	res, err := c.runnerV3(t, opts, v3Latest).Run(ctx)
	require.NoError(t, err)
	for _, rep := range res.Reports {
		require.False(t, rep.Changed, "without the input, %s is left as it is", rep.Namespace)
	}
	require.Equal(t, movedValues("triage"), c.values(t, kagentNS, "triage"))
	require.NotContains(t, strings.Join(byRelease(res.Reports[0])["kagent/vf"].Warnings, "\n"), "tool selectors")

	opts.MovedConnectors = movedConnectors
	res, err = c.runnerV3(t, opts, v3Latest).Run(ctx)
	require.NoError(t, err)
	rels := byRelease(res.Reports[0])
	triage := rels["kagent/triage"]
	require.Equal(t, ActionRewritten, triage.Action, triage.Reason)
	require.Equal(t, []string{
		"tools: server:github -> server:public-agents/github",
		"tools: server:pagerduty -> server:public-agents/pagerduty",
	}, triage.Changes.ToolSelectors)
	require.Equal(t, movedRenamed("triage"), c.values(t, kagentNS, "triage"))
	require.Equal(t, ActionRewritten, rels["kagent/legacy"].Action, rels["kagent/legacy"].Reason)
	require.Equal(t, []any{"server:public-agents/github", "preset:infrastructure"}, c.values(t, kagentNS, "legacy")["toolset"],
		"the toolset is renamed too, and the new name listed by hand already is kept once")
	vfRel := rels["kagent/vf"]
	require.Equal(t, ActionUnchanged, vfRel.Action)
	require.Contains(t, strings.Join(vfRel.Warnings, "\n"), "its tool selectors are not renamed")
	require.Contains(t, strings.Join(vfRel.Warnings, "\n"), "the move renames no tool: keep the tool selectors as they are, and give the run --platform-namespaces=public-agents",
		"the warning names the mode where muster keeps the tool names too")
	require.Equal(t, movedValues("vf"), c.values(t, kagentNS, "vf"))
	require.Equal(t, ActionRewritten, byRelease(res.Reports[1])["org-acme/hand"].Action)
	require.Equal(t, movedRenamed("hand"), c.values(t, "org-acme", "hand"))

	res, err = c.runnerV3(t, opts, v3Latest).Run(ctx)
	require.NoError(t, err)
	for _, rep := range res.Reports {
		require.False(t, rep.Changed, "a second run changes nothing in %s", rep.Namespace)
	}
	require.Equal(t, ActionUnchanged, byRelease(res.Reports[0])["kagent/triage"].Action)
}

// A release with a tool selector of a moved connector, or of a kept server
// whose prefix starts with a moved one's, fails and is not written, its
// server selectors neither, in a dry run and in a writing run, also when git
// owns it, and while muster's platformNamespaces leave public-agents out; its
// report names each such selector. The release beside it on the same chart
// source is renamed.
func TestMovedConnectorsToolSelectorFailsItsRelease(t *testing.T) {
	ctx := t.Context()
	git := gitOpsLabeled(helmRelease(kagentNS, "git", toolValues("git"), v3Latest))
	c := newCluster(
		ociRepository(kagentNS, v3Target),
		helmRelease(kagentNS, "tooled", toolValues("tooled"), v3Latest),
		git, listedByFlux(git),
		helmRelease(kagentNS, "triage", movedValues("triage"), v3Latest),
	)
	opts := Options{Namespaces: []string{kagentNS}, MovedConnectors: movedConnectors}
	dry := opts
	dry.DryRun = true
	otherPlatform := dry
	otherPlatform.PlatformNamespaces = []string{"platform"}
	for _, o := range []Options{dry, otherPlatform, opts} {
		res, err := c.runnerV3(t, o, v3Latest).Run(ctx)
		require.NoError(t, err)
		rels := byRelease(res.Reports[0])
		for _, name := range []string{"tooled", "git"} {
			rel := rels["kagent/"+name]
			require.Equal(t, ActionFailed, rel.Action, "dry run %v: %s", o.DryRun, name)
			require.Equal(t, name, rel.Name)
			require.Equal(t, kagentNS, rel.Namespace)
			require.Contains(t, rel.Reason, "(tools: tool:x_github_delete_repo, tools: tool:x_github_, tools: tool:x_pd_create_incident, tools: tool:x_github_enterprise_list)")
			require.Contains(t, rel.Reason, "its server: selectors neither")
			require.Contains(t, rel.Reason, "give the run --platform-namespaces=public-agents")
			require.Empty(t, rel.Diff)
			require.Equal(t, toolValues(name), c.values(t, kagentNS, name))
		}
		require.Equal(t, ActionRewritten, rels["kagent/triage"].Action, rels["kagent/triage"].Reason)
	}
	require.Equal(t, movedRenamed("triage"), c.values(t, kagentNS, "triage"))
}

// Where muster lists public-agents in its platformNamespaces, the move renames
// no tool: a release with tool selectors of the moved connectors, and of kept
// github_enterprise, is renamed in its server selectors alone, and every tool
// selector stays with its setting. A release with spec.valuesFrom is told to
// rename its server selectors only. A rename that would list a server twice
// with two settings is refused here too.
func TestMovedConnectorsKeepToolSelectorsWhereMusterKeepsTheirNames(t *testing.T) {
	vf := valuesFromRelease(kagentNS, "vf", movedValues("vf"))
	vf.Object["status"].(map[string]any)["history"] = []any{map[string]any{"chartVersion": v3Latest, "status": "deployed"}}
	twice := toolValues("twice")
	twice["tools"] = append([]any{map[string]any{"server:public-agents/github": "Allow"}}, twice["tools"].([]any)...)
	c := newCluster(
		ociRepository(kagentNS, v3Target),
		helmRelease(kagentNS, "tooled", toolValues("tooled"), v3Latest),
		helmRelease(kagentNS, "twice", twice, v3Latest),
		vf,
	)
	opts := Options{Namespaces: []string{kagentNS}, MovedConnectors: movedConnectors, PlatformNamespaces: []string{"platform", MovedConnectorsNamespace}}
	res, err := c.runnerV3(t, opts, v3Latest).Run(t.Context())
	require.NoError(t, err)
	rels := byRelease(res.Reports[0])

	rel := rels["kagent/tooled"]
	require.Equal(t, ActionRewritten, rel.Action, rel.Reason)
	require.Equal(t, []string{"tools: server:github -> server:public-agents/github"}, rel.Changes.ToolSelectors)
	require.Equal(t, []any{
		"server:public-agents/github", map[string]any{"tool:x_github_delete_repo": "Block"}, map[string]any{"tool:x_github_": "Block"},
		map[string]any{"tool:x_pd_create_incident": "Ask"}, "tool:x_github_enterprise_list",
	}, c.values(t, kagentNS, "tooled")["tools"])

	rel = rels["kagent/twice"]
	require.Equal(t, ActionFailed, rel.Action)
	require.Contains(t, rel.Reason, "would list server:public-agents/github twice")
	require.Equal(t, twice, c.values(t, kagentNS, "twice"))

	warnings := strings.Join(rels["kagent/vf"].Warnings, "\n")
	require.Contains(t, warnings, "rename server:<name> to server:public-agents/<name> by hand")
	require.NotContains(t, warnings, "x_public-agents_")
}

// A release that names the moved connectors' tools only by their names after
// the move, under both names a tool can get, x_public-agents_<prefix>_<tool>
// and x_public-agents_<prefix>_<prefix>_<tool>, is not refused: its server
// selectors are renamed, and its tool selectors are kept as they are, with
// their settings. The toolset takes no settings.
func TestMovedConnectorsKeepToolSelectorsUnderTheNewNames(t *testing.T) {
	tools := map[string]any{
		"agent":       map[string]any{"name": "tools"},
		"modelConfig": map[string]any{"name": "default-model-config"},
		"tools": []any{
			"server:github", map[string]any{"server:pagerduty": "Ask"},
			"tool:x_public-agents_github_list_repos", "tool:x_public-agents_github_github_list_repos",
			map[string]any{"tool:x_public-agents_github_delete_repo": "Block"}, map[string]any{"tool:x_public-agents_github_github_delete_repo": "Block"},
			map[string]any{"tool:x_public-agents_pd_create_incident": "Ask"}, map[string]any{"tool:x_public-agents_pd_pd_create_incident": "Ask"},
		},
	}
	toolset := map[string]any{
		"agent":       map[string]any{"name": "toolset"},
		"modelConfig": map[string]any{"name": "default-model-config"},
		"toolset": []any{
			"server:github", "server:pagerduty",
			"tool:x_public-agents_github_list_repos", "tool:x_public-agents_github_github_list_repos",
			"tool:x_public-agents_pd_list_incidents", "tool:x_public-agents_pd_pd_list_incidents",
		},
	}
	c := newCluster(
		ociRepository(kagentNS, v3Target),
		helmRelease(kagentNS, "tools", tools, v3Latest),
		helmRelease(kagentNS, "toolset", toolset, v3Latest),
	)
	res, err := c.runnerV3(t, Options{Namespaces: []string{kagentNS}, MovedConnectors: movedConnectors}, v3Latest).Run(t.Context())
	require.NoError(t, err)
	rels := byRelease(res.Reports[0])

	rel := rels["kagent/tools"]
	require.Equal(t, ActionRewritten, rel.Action, rel.Reason)
	require.Equal(t, []string{
		"tools: server:github -> server:public-agents/github",
		"tools: server:pagerduty -> server:public-agents/pagerduty",
	}, rel.Changes.ToolSelectors)
	require.Equal(t, []any{
		"server:public-agents/github", map[string]any{"server:public-agents/pagerduty": "Ask"},
		"tool:x_public-agents_github_list_repos", "tool:x_public-agents_github_github_list_repos",
		map[string]any{"tool:x_public-agents_github_delete_repo": "Block"}, map[string]any{"tool:x_public-agents_github_github_delete_repo": "Block"},
		map[string]any{"tool:x_public-agents_pd_create_incident": "Ask"}, map[string]any{"tool:x_public-agents_pd_pd_create_incident": "Ask"},
	}, c.values(t, kagentNS, "tools")["tools"])

	rel = rels["kagent/toolset"]
	require.Equal(t, ActionRewritten, rel.Action, rel.Reason)
	require.Equal(t, []string{
		"toolset: server:github -> server:public-agents/github",
		"toolset: server:pagerduty -> server:public-agents/pagerduty",
	}, rel.Changes.ToolSelectors)
	require.Equal(t, []any{
		"server:public-agents/github", "server:public-agents/pagerduty",
		"tool:x_public-agents_github_list_repos", "tool:x_public-agents_github_github_list_repos",
		"tool:x_public-agents_pd_list_incidents", "tool:x_public-agents_pd_pd_list_incidents",
	}, c.values(t, kagentNS, "toolset")["toolset"])
}

// A release git owns is never written: its rename is the diff, in a dry run
// and in a writing run. It holds neither its siblings, nor the phase, nor an
// organization's ready mark: the release beside it is renamed although
// their chart source is git's too. A dry run shows the diff of a release it
// would write too.
func TestMovedConnectorsOfAReleaseGitOwns(t *testing.T) {
	ctx := t.Context()
	source := gitOpsLabeled(ociRepository(kagentNS, v3Target))
	git := gitOpsLabeled(helmRelease(kagentNS, "git", movedValues("git"), v3Latest))
	orgGit := gitOpsLabeled(helmRelease("org-acme", "org-git", movedValues("org-git"), v3Latest))
	c := newCluster(
		source, git, listedByFlux(source, git, orgGit), agentObj(kagentNS, "git", "git", kagentNS, true),
		helmRelease(kagentNS, "hand", movedValues("hand"), v3Latest), agentObj(kagentNS, "hand", "hand", kagentNS, true),
		ociRepository("org-acme", v3Target), orgGit,
	)
	opts := Options{Namespaces: []string{kagentNS}, OrganizationNamespaces: []string{"org-acme"}, MovedConnectors: movedConnectors}

	dry := opts
	dry.DryRun = true
	res, err := c.runnerV3(t, dry, v3Latest).Run(ctx)
	require.NoError(t, err)
	rels := byRelease(res.Reports[0])
	require.Equal(t, ActionDiff, rels["kagent/git"].Action)
	require.Contains(t, rels["kagent/git"].Diff, "-    - server:github\n")
	require.Contains(t, rels["kagent/git"].Diff, "+    - server:public-agents/github\n")
	require.Equal(t, ActionRewritten, rels["kagent/hand"].Action)
	require.Equal(t, "dry run: would be written", rels["kagent/hand"].Reason)
	require.Contains(t, rels["kagent/hand"].Changes.ToolSelectors, "tools: server:github -> server:public-agents/github")
	require.Contains(t, rels["kagent/hand"].Diff, "-    - server:github\n")
	require.Contains(t, rels["kagent/hand"].Diff, "+    - server:public-agents/github\n")
	require.Empty(t, c.writes(kagentNS), "a dry run writes nothing")
	require.Equal(t, movedValues("hand"), c.values(t, kagentNS, "hand"))

	res, err = c.runnerV3(t, opts, v3Latest).Run(ctx)
	require.NoError(t, err)
	kagent, org := res.Reports[0], res.Reports[1]
	rels = byRelease(kagent)
	require.Equal(t, ActionDiff, rels["kagent/git"].Action)
	require.Contains(t, rels["kagent/git"].Diff, "+    - server:public-agents/github\n")
	require.Equal(t, movedValues("git"), c.values(t, kagentNS, "git"), "a release git owns is never written")
	require.Equal(t, ActionRewritten, rels["kagent/hand"].Action, rels["kagent/hand"].Reason)
	require.Equal(t, movedRenamed("hand"), c.values(t, kagentNS, "hand"))
	require.Equal(t, PhaseComplete, kagent.Phase, kagent.Summary)
	require.Contains(t, strings.Join(kagent.Warnings, "\n"), "release kagent/git: its tool selectors name connectors moved to public-agents")
	orgRel := byRelease(org)["org-acme/org-git"]
	require.Equal(t, ActionDiff, orgRel.Action)
	require.Contains(t, orgRel.Reason, "in the organization's repository")
	require.Empty(t, c.writes("org-acme"))
	ready, _ := c.reportReady(t, "org-acme")
	require.Equal(t, "3", ready, "a diff that renames tools only keeps the organization's ready mark")
}

// A release that still moves to 3.x values keeps the holds of its path: under
// a chart source git owns it is held, with the rename in its diff. A release
// on 3.x values is renamed while the registry has no 3.x chart yet.
func TestMovedConnectorsBesideTheHopsHolds(t *testing.T) {
	ctx := t.Context()
	source := gitOpsLabeled(ociRepository(kagentNS, v2Range))
	c := newCluster(source, listedByFlux(source), helmRelease(kagentNS, "triage", approvalValues(), "2.6.1"))
	res, err := c.runnerV3(t, Options{Namespaces: []string{kagentNS}, MovedConnectors: movedConnectors}, v3Latest).Run(ctx)
	require.NoError(t, err)
	rel := byRelease(res.Reports[0])["kagent/triage"]
	require.Equal(t, ActionPending, rel.Action)
	require.Contains(t, rel.Reason, "this run cannot move its chart source")
	require.Contains(t, rel.Diff, "+    default: Ask\n")
	require.Contains(t, rel.Diff, "+    - server:public-agents/github\n")
	require.Equal(t, approvalValues(), c.values(t, kagentNS, "triage"))

	c = newCluster(ociRepository(kagentNS, v3Target), helmRelease(kagentNS, "triage", movedValues("triage"), v3Latest))
	res, err = c.runnerV3(t, Options{Namespaces: []string{kagentNS}, MovedConnectors: movedConnectors}, "").Run(ctx)
	require.NoError(t, err)
	rel = byRelease(res.Reports[0])["kagent/triage"]
	require.Equal(t, ActionRewritten, rel.Action, rel.Reason)
	require.Equal(t, movedRenamed("triage"), c.values(t, kagentNS, "triage"))
}

// On the 1.x -> 2.x path a release with spec.valuesFrom is renamed in
// spec.values, and its warning names what the run did not read.
func TestMovedConnectorsOfAValuesFromReleaseOnThe2xPath(t *testing.T) {
	values := map[string]any{
		"agent":       map[string]any{"name": "vf"},
		"modelConfig": map[string]any{"name": "default-model-config"},
		"toolset":     []any{"server:github"},
	}
	c := newCluster(ociRepository(kagentNS, v2Target), valuesFromRelease(kagentNS, "vf", values))
	res, err := c.runnerV2(t, Options{Namespaces: []string{kagentNS}, MovedConnectors: movedConnectors}, v2Latest).Run(t.Context())
	require.NoError(t, err)
	rel := byRelease(res.Reports[0])["kagent/vf"]
	require.Equal(t, ActionRewritten, rel.Action, rel.Reason)
	require.Contains(t, strings.Join(rel.Warnings, "\n"), "the tool selectors there are not renamed, only the server selectors of spec.values")
	require.Equal(t, []any{"server:public-agents/github"}, c.values(t, kagentNS, "vf")["toolset"])
}

// A rename that would list one selector twice with two settings is refused:
// either setting changes what the agent runs unasked.
func TestMovedConnectorListedTwiceWithTwoSettingsIsRefused(t *testing.T) {
	values := movedValues("triage")
	values["tools"] = []any{map[string]any{"server:github": "Ask"}, map[string]any{"server:public-agents/github": "Allow"}}
	c := newCluster(ociRepository(kagentNS, v3Target), helmRelease(kagentNS, "triage", values, v3Latest))
	res, err := c.runnerV3(t, Options{Namespaces: []string{kagentNS}, MovedConnectors: movedConnectors}, v3Latest).Run(t.Context())
	require.NoError(t, err)
	rel := byRelease(res.Reports[0])["kagent/triage"]
	require.Equal(t, ActionFailed, rel.Action)
	require.Contains(t, rel.Reason, "would list server:public-agents/github twice")
	require.Equal(t, values, c.values(t, kagentNS, "triage"))
}

// A rename that takes a list over the chart's 8192 bytes of selectors is
// refused, also in a run that keeps the tool selectors: the chart would not
// render it.
func TestMovedConnectorsRenameOverTheInlineLimitIsRefused(t *testing.T) {
	toolset := []any{"server:github"}
	size := len("server:github")
	for size < inlineSelectorBytes-1000 {
		toolset = append(toolset, "preset:"+strings.Repeat("a", 993))
		size += 1 + 1000
	}
	toolset = append(toolset, "preset:"+strings.Repeat("b", inlineSelectorBytes-size-1-len("preset:")))
	values := map[string]any{"agent": map[string]any{"name": "big"}, "modelConfig": map[string]any{"name": "default-model-config"}, "toolset": toolset}
	require.Equal(t, inlineSelectorBytes, selectorBytes(toolset), "at the limit before the rename")
	c := newCluster(ociRepository(kagentNS, v3Target), helmRelease(kagentNS, "big", values, v3Latest))
	for _, platformNamespaces := range [][]string{nil, {MovedConnectorsNamespace}} {
		options := Options{Namespaces: []string{kagentNS}, MovedConnectors: movedConnectors, PlatformNamespaces: platformNamespaces}
		res, err := c.runnerV3(t, options, v3Latest).Run(t.Context())
		require.NoError(t, err)
		rel := byRelease(res.Reports[0])["kagent/big"]
		require.Equal(t, ActionFailed, rel.Action, "platform namespaces %v", platformNamespaces)
		require.Contains(t, rel.Reason, "toolset encodes to 8206 bytes")
		require.Equal(t, values, c.values(t, kagentNS, "big"))
	}
}

func TestParsePlatformNamespaces(t *testing.T) {
	for in, want := range map[string][]string{
		"":                           nil,
		"  ":                         nil,
		" public-agents , platform ": {"public-agents", "platform"},
	} {
		got, err := ParsePlatformNamespaces(in)
		require.NoError(t, err, in)
		require.Equal(t, want, got, in)
	}
	for in, msg := range map[string]string{
		"public-agents,,platform": "entry 2 is empty",
		"public-agents,":          "entry 2 is empty",
		"Public-Agents":           "is not a namespace name",
		"public.agents":           "is not a namespace name",
	} {
		_, err := ParsePlatformNamespaces(in)
		require.ErrorContains(t, err, msg, in)
	}
}

func TestParseMovedConnectors(t *testing.T) {
	for in, want := range map[string][]MovedConnector{
		"":                       nil,
		"  ":                     nil,
		"github":                 {{Name: "github"}},
		" github , pagerduty=pd": {{Name: "github"}, {Name: "pagerduty", ToolPrefix: "pd"}},
	} {
		got, err := ParseMovedConnectors(in)
		require.NoError(t, err, in)
		require.Equal(t, want, got, in)
	}
	for in, msg := range map[string]string{
		"github,,pagerduty":       "entry 2 is empty",
		"github,":                 "entry 2 is empty",
		"=pd":                     "is not an MCPServer name",
		"GitHub":                  "is not an MCPServer name",
		"github=":                 "names no tool prefix",
		"github=9gh":              "does not match muster's spec.toolPrefix pattern",
		"github,github=gh":        "listed twice",
		"public-agents":           "starts with public-agents",
		"github=public-agents_gh": "starts with public-agents",
	} {
		_, err := ParseMovedConnectors(in)
		require.ErrorContains(t, err, msg, in)
	}
}
