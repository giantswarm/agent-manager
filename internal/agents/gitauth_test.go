package agents

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	installationToken = "kagent-skills-token" // #nosec G101 -- a Secret name
	gitlabToken       = "gitlab-token"        // #nosec G101 -- a Secret name
	gitlabHost        = "git.example.com:8443"
)

func gitSkill(name, url string) Skill {
	return Skill{Name: name, Path: name, Git: &GitSkill{URL: url, Commit: strings.Repeat("a", 40)}}
}

var (
	onGitHub    = gitSkill("github", "https://github.com/o/private")
	onGitLab    = gitSkill("gitlab", "https://Git.Example.com:8443/group/sub/private")
	onGitLabCom = gitSkill("gitlab-com", "https://gitlab.com/group/public")
)

func perHost(hostAndName ...string) []any {
	var list []any
	for pair := range slices.Chunk(hostAndName, 2) {
		list = append(list, map[string]any{"host": pair[0], "name": pair[len(pair)-1]})
	}
	return list
}

// A credential is composed for the host its token is for and for no other:
// the installation's for github.com, the agent's own for the host it names.
func TestBuildValuesKeepsACredentialOnItsHost(t *testing.T) {
	cfg := ComposeConfig{SkillsGitAuthSecretName: installationToken}
	for name, tc := range map[string]struct {
		spec Spec
		cfg  ComposeConfig
		// one is skillsGitAuthSecretRef.name, several skillsGitAuthSecretRefs.
		one     string
		several []any
		refused string
	}{
		"the installation's is not sent to GitLab":           {spec: Spec{Skills: Skills{onGitLab}}, cfg: cfg},
		"nor beside a GitHub source":                         {spec: Spec{Skills: Skills{onGitHub, onGitLab}}, cfg: cfg, several: perHost("github.com", installationToken)},
		"the agent's own on its only host":                   {spec: Spec{Skills: Skills{onGitLab}, GitAuthSecretName: gitlabToken}, cfg: cfg, one: gitlabToken},
		"both, each on its host":                             {spec: Spec{Skills: Skills{onGitHub}, Plugins: Plugins{{Git: onGitLab.Git}}, GitAuthSecretName: gitlabToken, GitAuthHost: "GIT.example.com:8443"}, cfg: cfg, several: perHost(gitlabHost, gitlabToken, "github.com", installationToken)},
		"a third host reads anonymously":                     {spec: Spec{Skills: Skills{onGitLabCom, onGitLab}, GitAuthSecretName: gitlabToken, GitAuthHost: gitlabHost}, several: perHost(gitlabHost, gitlabToken)},
		"443 is the host's default port":                     {spec: Spec{Skills: Skills{onGitHub, gitSkill("b", "https://github.com:443/o/b")}}, cfg: cfg, one: installationToken},
		"a look-alike of github.com is another host":         {spec: Spec{Skills: Skills{gitSkill("b", "https://github.com.example.com/o/b")}}, cfg: cfg},
		"several hosts without gitAuthHost":                  {spec: Spec{Skills: Skills{onGitHub, onGitLab}, GitAuthSecretName: gitlabToken}, cfg: cfg, several: perHost("github.com", installationToken), refused: "on several hosts (git.example.com:8443, github.com)"},
		"gitAuthHost of no source":                           {spec: Spec{Skills: Skills{onGitHub}, GitAuthSecretName: gitlabToken, GitAuthHost: "gitlab.com"}, one: "", refused: "the host of none of the agent's git skills and plugins (github.com)"},
		"gitAuthHost that is a URL":                          {spec: Spec{Skills: Skills{onGitLab}, GitAuthSecretName: gitlabToken, GitAuthHost: "https://git.example.com:8443"}, refused: "must be a host name"},
		"gitAuthHost without a Secret":                       {spec: Spec{Skills: Skills{onGitLab}, GitAuthHost: gitlabHost}, refused: "give both"},
		"the installation's named for GitLab":                {spec: Spec{Skills: Skills{onGitLab}, GitAuthSecretName: installationToken, GitAuthHost: gitlabHost}, cfg: cfg, refused: "sent to no other host"},
		"the installation's named without a host for GitLab": {spec: Spec{Skills: Skills{onGitLab}, GitAuthSecretName: installationToken}, cfg: cfg},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ownGitAuth(tc.spec.GitAuthSecretName, tc.spec.GitAuthHost, gitHosts(tc.spec.Skills, tc.spec.Plugins), tc.cfg)
			if tc.refused != "" {
				require.ErrorIs(t, err, ErrInvalid)
				assert.Contains(t, err.Error(), tc.refused)
			} else {
				require.NoError(t, err)
			}
			values := BuildValues(tc.spec, tc.cfg)
			assertGitAuth(t, values, tc.one, tc.several)
		})
	}
}

func assertGitAuth(t *testing.T, values map[string]any, one string, several []any) {
	t.Helper()
	if one == "" {
		assert.NotContains(t, values, SkillsGitAuthValuesKey)
	} else {
		assert.Equal(t, map[string]any{"name": one}, values[SkillsGitAuthValuesKey])
	}
	if several == nil {
		assert.NotContains(t, values, SkillsGitAuthRefsValuesKey)
	} else {
		assert.Equal(t, several, values[SkillsGitAuthRefsValuesKey])
	}
}

// An update keeps each Secret on the host it was named for when the sources
// change around it.
func TestMergeSkillsGitAuthKeepsACredentialOnItsHost(t *testing.T) {
	cfg := ComposeConfig{SkillsGitAuthSecretName: installationToken}
	const teamToken = "team-token" // #nosec G101 -- a Secret name
	for name, tc := range map[string]struct {
		before  Spec
		after   Skills
		secret  *string
		host    string
		one     string
		several []any
		refused string
	}{
		"a GitLab skill beside a GitHub Secret":  {before: Spec{Skills: Skills{onGitHub}, GitAuthSecretName: teamToken}, after: Skills{onGitHub, onGitLab}, several: perHost("github.com", teamToken)},
		"a GitLab skill in place of the GitHub":  {before: Spec{Skills: Skills{onGitHub}, GitAuthSecretName: teamToken}, after: Skills{onGitLab}},
		"back to one host":                       {before: Spec{Skills: Skills{onGitHub, onGitLab}, GitAuthSecretName: gitlabToken, GitAuthHost: gitlabHost}, after: Skills{onGitLab}, one: gitlabToken},
		"an unrelated update":                    {before: Spec{Skills: Skills{onGitHub, onGitLab}, GitAuthSecretName: gitlabToken, GitAuthHost: gitlabHost}, after: Skills{onGitHub, onGitLab}, several: perHost(gitlabHost, gitlabToken, "github.com", installationToken)},
		"a Secret for one host leaves the other": {before: Spec{Skills: Skills{onGitHub, onGitLab}, GitAuthSecretName: gitlabToken, GitAuthHost: gitlabHost}, after: Skills{onGitHub, onGitLab}, secret: new(teamToken), host: "github.com", several: perHost(gitlabHost, gitlabToken, "github.com", teamToken)},
		"clearing one host's":                    {before: Spec{Skills: Skills{onGitHub, onGitLab}, GitAuthSecretName: gitlabToken, GitAuthHost: gitlabHost}, after: Skills{onGitHub, onGitLab}, secret: new(""), host: gitlabHost, several: perHost("github.com", installationToken)},
		"clearing without a host":                {before: Spec{Skills: Skills{onGitLab}, GitAuthSecretName: gitlabToken}, after: Skills{onGitLab}, secret: new("")},
		"a Secret without a host for two":        {before: Spec{Skills: Skills{onGitHub}}, after: Skills{onGitHub, onGitLab}, secret: new(gitlabToken), refused: "on several hosts"},
		"a host without a Secret":                {before: Spec{Skills: Skills{onGitLab}}, after: Skills{onGitLab}, host: gitlabHost, refused: "give both"},
	} {
		t.Run(name, func(t *testing.T) {
			before := BuildValues(tc.before, cfg)
			after := BuildValues(tc.before, cfg)
			after[skillsValuesKey] = skillsValues(tc.after)
			err := mergeSkillsGitAuth(before, after, tc.secret, tc.host, cfg, confirmation{})
			if tc.refused != "" {
				require.ErrorIs(t, err, ErrInvalid)
				assert.Contains(t, err.Error(), tc.refused)
				return
			}
			require.NoError(t, err)
			assertGitAuth(t, after, tc.one, tc.several)
		})
	}
}

// Values that put one Secret on sources of two hosts do not say which host it
// is for: an update asks, and the host given settles it.
func TestMergeSkillsGitAuthAsksForTheHostOfAFannedOutSecret(t *testing.T) {
	both := BuildValues(Spec{Skills: Skills{onGitHub, onGitLab}}, ComposeConfig{})
	both[SkillsGitAuthValuesKey] = map[string]any{"name": gitlabToken}
	err := mergeSkillsGitAuth(both, both, nil, "", ComposeConfig{}, confirmation{})
	require.ErrorIs(t, err, ErrInvalid)
	assert.Contains(t, err.Error(), "gitAuthHost")

	require.NoError(t, mergeSkillsGitAuth(both, both, new(gitlabToken), gitlabHost, ComposeConfig{}, confirmation{}))
	assertGitAuth(t, both, "", perHost(gitlabHost, gitlabToken))
	assert.Equal(t, []string{gitlabToken}, gitAuthSecretNames(both))
}
