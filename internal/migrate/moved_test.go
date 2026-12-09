package migrate

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// The installation moves github and pagerduty (tool prefix pd) from muster's
// namespace to public-agents; kubernetes stays.
var movedConnectors = []MovedConnector{{Name: "github"}, {Name: "pagerduty", ToolPrefix: "pd"}}

// movedValues are 3.x values of an agent whose tools name both moved
// connectors beside selectors no move touches.
func movedValues(name string) map[string]any {
	return map[string]any{
		"agent":       map[string]any{"name": name},
		"modelConfig": map[string]any{"name": "default-model-config"},
		"tools": []any{
			"server:github", map[string]any{"tool:x_pd_create_incident": "Ask"}, "server:pagerduty",
			"server:kubernetes", "tool:x_pdq_list", "tool:x_kubernetes_get", "preset:read-only", "workflow:triage", "tool:core_mcpserver_list",
		},
	}
}

// movedRenamed are movedValues as muster names the moved connectors' tools.
func movedRenamed(name string) map[string]any {
	values := movedValues(name)
	values["tools"] = []any{
		"server:public-agents/github", map[string]any{"tool:x_public-agents_pd_create_incident": "Ask"}, "server:public-agents/pagerduty",
		"server:kubernetes", "tool:x_pdq_list", "tool:x_kubernetes_get", "preset:read-only", "workflow:triage", "tool:core_mcpserver_list",
	}
	return values
}

// Without the input nothing is renamed. With it, the tools and toolset
// selectors of the moved connectors are renamed in every release the run
// writes, an organization's included, and nothing else; a second run
// changes nothing.
func TestMovedConnectorsRenameTheToolSelectors(t *testing.T) {
	ctx := t.Context()
	legacy := map[string]any{
		"agent":       map[string]any{"name": "legacy"},
		"modelConfig": map[string]any{"name": "default-model-config"},
		"toolset":     []any{"server:github", "tool:x_github_list_issues", "server:public-agents/github", "preset:infrastructure"},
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
		"tools: tool:x_pd_create_incident -> tool:x_public-agents_pd_create_incident",
		"tools: server:pagerduty -> server:public-agents/pagerduty",
	}, triage.Changes.ToolSelectors)
	require.Equal(t, movedRenamed("triage"), c.values(t, kagentNS, "triage"))
	require.Equal(t, ActionRewritten, rels["kagent/legacy"].Action, rels["kagent/legacy"].Reason)
	require.Equal(t, []any{"server:public-agents/github", "tool:x_public-agents_github_list_issues", "preset:infrastructure"}, c.values(t, kagentNS, "legacy")["toolset"],
		"the toolset is renamed too, and the new name listed by hand already is kept once")
	vfRel := rels["kagent/vf"]
	require.Equal(t, ActionUnchanged, vfRel.Action)
	require.Contains(t, strings.Join(vfRel.Warnings, "\n"), "its tool selectors are not renamed")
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

// A release git owns is never written: its rename is the diff, in a dry run
// and in a writing run. It holds neither its siblings, nor the phase, nor an
// organization's ready mark: the release beside it is renamed although
// their chart source is git's too.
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
