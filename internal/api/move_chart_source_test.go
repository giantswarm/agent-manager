package api

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// move_agent in mode commit removes the source namespace's chart source file
// with the release's, when no other release there uses the chart source,
// only while the file holds that OCIRepository alone. A file of two YAML
// documents, or of another object, stays as it is: the release's file goes
// all the same, and the answer's notes name the file and why. Removing such
// a file would take its other object out of git, and Flux would prune it
// (giantswarm/agent-manager#553).
func TestAMoveInModeCommitKeepsAChartSourceFileThatHoldsMore(t *testing.T) {
	const dir = paymentsPath + "/agent-manager"
	const source = dir + "/agent.yaml"
	const chartSource = "apiVersion: source.toolkit.fluxcd.io/v1\nkind: OCIRepository\nmetadata:\n  name: agent\n  namespace: " + orgNS + "\n"
	for _, tc := range []struct {
		name, content string
		// kept is part of the note that names the kept file, "" when the
		// file goes.
		kept string
	}{
		{"the chart source alone", chartSource, ""},
		{"the chart source and a second object", chartSource + "---\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: settings\n  namespace: " + orgNS + "\n", "it holds 2 YAML documents"},
		{"another kind", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: agent\n  namespace: " + orgNS + "\n", "it holds v1/ConfigMap agent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := privateAgentInGit()
			base[dir+"/kustomization.yaml"] = []byte("resources:\n  - agent.yaml\n  - sre.yaml\n")
			base[source] = []byte(tc.content)
			// The chart source carries no label of agent-platform-operator, so
			// the move takes it with the agent, the last release on it.
			f, fake := publicCommitFixture(t, base, orgChartSource())
			applyAgent(t, f, false)

			text, isErr := f.call(t, ToolMoveAgent, map[string]any{"organization": "payments", "name": "sre", "to": "public", "mode": "commit"})
			require.False(t, isErr, text)
			require.Len(t, fake.PullRequests(), 1)
			head := fake.Files(mcRepo, fake.PullRequests()[0].Head)
			assert.NotContains(t, head, dir+"/sre.yaml", "the release's file goes")
			notes := fmt.Sprint(decode(t, text)["notes"])
			if tc.kept == "" {
				assert.NotContains(t, head, source, "the chart source's file goes with it")
				assert.NotContains(t, notes, source)
				return
			}
			assert.Equal(t, tc.content, string(head[source]), "the file stays as it is")
			assert.Contains(t, notes, source)
			assert.Contains(t, notes, tc.kept)
		})
	}
}
