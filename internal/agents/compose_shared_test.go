package agents

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSkillsGitAuthSharedCredentialInAnOrganizationNamespace(t *testing.T) {
	onGitHub := func(own string, skills Skills, plugins Plugins, cfg ComposeConfig) string {
		return skillsGitAuth(map[string]string{"github.com": own}, skills, plugins, cfg)["github.com"]
	}
	shared := ComposeConfig{
		SkillsGitAuthSecretName: "agent-manager-skills-token",
		SkillsGitAuthOwnOnly:    true,
		SharedSkillsSecretName:  "agent-platform-shared-skills-token",
		SharedSkillsSources:     []string{"https://github.com/giantswarm/claude-code", "https://github.com/giantswarm/agent-skills"},
		SharedSkillsHere:        true,
	}
	listed := Skills{{Git: &GitSkill{URL: "https://github.com/giantswarm/Claude-Code.git"}}}
	listedPlugin := Plugins{{Git: &GitSkill{URL: "https://github.com/giantswarm/claude-code/"}}}
	other := Skills{{Git: &GitSkill{URL: "https://github.com/someone/else"}}}

	assert.Equal(t, "agent-platform-shared-skills-token", onGitHub("", listed, listedPlugin, shared), "every git source listed")
	assert.Empty(t, onGitHub("", append(listed, other...), nil, shared), "one unlisted git source: no shared credential")
	assert.Equal(t, "tenant-credential-own", onGitHub("tenant-credential-own", listed, nil, shared), "an own Secret wins")
	assert.Equal(t, "agent-platform-shared-skills-token", onGitHub("agent-platform-shared-skills-token", listed, nil, shared), "naming it is the same as naming none")
	assert.Empty(t, onGitHub("agent-platform-shared-skills-token", other, nil, shared), "named for an unlisted source, it is dropped")
	assert.Empty(t, onGitHub("", nil, nil, shared), "no git source")

	notHere := shared
	notHere.SharedSkillsHere = false
	assert.Empty(t, onGitHub("", listed, nil, notHere), "a workload cluster has no shared credential")

	platform := shared
	platform.SkillsGitAuthOwnOnly, platform.SharedSkillsHere = false, false
	assert.Equal(t, "agent-manager-skills-token", onGitHub("", listed, nil, platform), "the platform namespace keeps the installation's credential")
}

func TestNormalizeSkillSourceURL(t *testing.T) {
	for _, in := range []string{"https://github.com/giantswarm/claude-code", "https://GitHub.com/giantswarm/claude-code.git", " https://github.com/giantswarm/claude-code/ "} {
		assert.Equal(t, "https://github.com/giantswarm/claude-code", NormalizeSkillSourceURL(in), in)
	}
}
