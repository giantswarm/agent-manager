package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSharedSkillsRepositories(t *testing.T) {
	sources, names, err := sharedSkillsRepositories("shared", "https://github.com/giantswarm/claude-code, https://github.com/giantswarm/Agent-Skills-Internal.git,https://github.com/giantswarm/claude-code/")
	require.NoError(t, err)
	assert.Equal(t, []string{"https://github.com/giantswarm/claude-code", "https://github.com/giantswarm/agent-skills-internal"}, sources)
	assert.Equal(t, []string{"claude-code", "agent-skills-internal"}, names)

	for _, tc := range []struct{ secret, list string }{
		{"shared", ""},
		{"", "https://github.com/giantswarm/claude-code"},
		{"shared", "https://gitlab.com/giantswarm/claude-code"},
		{"shared", "https://github.com/giantswarm"},
		{"shared", "https://github.com/giantswarm/a,https://github.com/other/b"},
	} {
		_, _, err := sharedSkillsRepositories(tc.secret, tc.list)
		assert.Error(t, err, "%+v", tc)
	}
	sources, _, err = sharedSkillsRepositories("", "")
	require.NoError(t, err)
	assert.Empty(t, sources)
}
