package agents

import (
	"context"
	"encoding/base64"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/giantswarm/agent-manager/internal/idtoken"
	"github.com/giantswarm/agent-manager/internal/skills"
	"github.com/giantswarm/agent-manager/internal/skills/githosttest"
)

const (
	hostSecret = "gitlab-skills" // #nosec G101 -- a Secret name
	groupToken = "group-token"
	teamSkills = "platform/ai/team/skills"
	moreSkills = "platform/ai/more"
)

// withGitLab is the seeded fixture with an instance whose skills agents clone
// with the operator Secret of kagent and tenant.
func withGitLab(t *testing.T, sm *fakeSkillManager) (*fixture, *githosttest.Server, context.Context) {
	t.Helper()
	gitlab := githosttest.New(t)
	gitlab.Grant(groupToken, githosttest.Token{Scopes: []string{"read_repository"}, ExpiresAt: "2027-01-10", Projects: []string{teamSkills, moreSkills}})
	sm.gitlab = gitlab.URL
	f := withSkillManager(t, sm)
	secret := func(ns string) *corev1.Secret {
		return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: hostSecret, Namespace: ns}, Data: map[string][]byte{
			skills.BootSecretKey: []byte(base64.StdEncoding.EncodeToString([]byte("oauth2:" + groupToken)))}}
	}
	hosts, err := skills.NewGitHosts([]skills.GitHostConfig{{URL: gitlab.URL, CloneSecretName: hostSecret, CAFile: gitlab.CAFile}}, fake.NewClientset(secret("kagent"), secret("tenant")), nil)
	require.NoError(t, err)
	f.svc.cfg.GitHosts = hosts
	f.svc.cfg.Compose.SkillsGitAuthHostSecrets = hosts.SecretNames()
	f.svc.cfg.Compose.SkillsGitAuthSecretName = installationToken
	return f, gitlab, idtoken.ContextWith(t.Context(), "id-token")
}

func skillOf(name, repoURL string) Skill {
	return Skill{Name: name, Path: name, Git: &GitSkill{URL: repoURL}}
}

func newAgent(list ...Skill) Spec {
	return Spec{Name: "sre", ModelConfig: "default-model-config", Toolset: []string{"preset:read-only"}, Skills: list}
}

// A skill of a private GitLab project that skill-manager confirmed for the
// caller is cloned with the Secret of its host.
func TestCreateClonesWithTheSecretOfTheHost(t *testing.T) {
	f, gitlab, ctx := withGitLab(t, &fakeSkillManager{})
	res, err := f.svc.Create(ctx, newAgent(skillOf("runbooks", gitlab.URL+"/"+teamSkills)))
	require.NoError(t, err)
	assertGitAuth(t, res.Manifests.Values, "", perHost(gitlab.Host, hostSecret))

	own := newAgent(skillOf("runbooks", gitlab.URL+"/"+teamSkills))
	own.Name, own.GitAuthSecretName = "own", gitlabToken
	res, err = f.svc.Create(ctx, own)
	require.NoError(t, err)
	assertGitAuth(t, res.Manifests.Values, gitlabToken, nil)

	elsewhere := newAgent(skillOf("kubectl", platformSkillsRepo))
	elsewhere.Name = "elsewhere"
	res, err = f.svc.Create(ctx, elsewhere)
	require.NoError(t, err)
	assertGitAuth(t, res.Manifests.Values, installationToken, nil)

	elsewhere.GitAuthSecretName, elsewhere.GitAuthHost = hostSecret, "github.com"
	_, err = f.svc.Create(ctx, elsewhere)
	require.ErrorIs(t, err, ErrInvalid)
	assert.Contains(t, err.Error(), "the installation\x27s credential for "+gitlab.Host)
}

// Someone who cannot read the project learns nothing from the credential:
// skill-manager refuses first, whatever state the token is in.
func TestAnUnreadableProjectIsRefusedBeforeTheTokenIsAsked(t *testing.T) {
	sm := &fakeSkillManager{}
	f, gitlab, ctx := withGitLab(t, sm)
	sm.unreadable = gitlab.URL + "/" + teamSkills
	spec := newAgent(skillOf("runbooks", sm.unreadable))
	_, valid := f.svc.Create(ctx, spec)
	require.ErrorIs(t, valid, ErrForbidden)
	gitlab.Revoke(groupToken)
	_, expired := f.svc.Create(ctx, spec)
	require.ErrorIs(t, expired, ErrForbidden)
	assert.Equal(t, valid.Error(), expired.Error())
	assert.Empty(t, gitlab.Requests())
}

func TestCreateNamesAnUnusableHostCredential(t *testing.T) {
	f, gitlab, ctx := withGitLab(t, &fakeSkillManager{})
	_, err := f.svc.Create(ctx, newAgent(skillOf("runbooks", gitlab.URL+"/other/skills")))
	require.ErrorIs(t, err, ErrCloneCredential)
	assert.Contains(t, err.Error(), "does not reach "+gitlab.URL+"/other/skills.git")

	gitlab.Revoke(groupToken)
	spec := newAgent(skillOf("runbooks", gitlab.URL+"/"+teamSkills))
	// The answer about the token is a minute old at most, the clone is asked
	// for each time.
	_, err = f.svc.Create(ctx, spec)
	require.ErrorIs(t, err, ErrCloneCredential)
	assert.Contains(t, err.Error(), "it has expired or was revoked")
	res, err := f.svc.ValidateCreate(ctx, spec)
	require.NoError(t, err)
	assert.False(t, res.Valid)
}

func updateValues(t *testing.T, f *fixture, ctx context.Context, upd Update) (map[string]any, error) {
	t.Helper()
	upd.Name, upd.DryRun = "sre", true
	res, err := f.svc.Update(ctx, upd)
	if err != nil {
		return nil, err
	}
	return res.After, nil
}

// An agent whose values name a repository nobody was confirmed to read gets
// the credential only once its updater is.
func TestUpdateGivesTheHostSecretToConfirmedSourcesOnly(t *testing.T) {
	sm := &fakeSkillManager{}
	f, gitlab, ctx := withGitLab(t, sm)
	team, more := gitlab.URL+"/"+teamSkills+".git", gitlab.URL+"/"+moreSkills+".git"
	values := map[string]any{
		"agent": map[string]any{"name": "sre"}, "modelConfig": map[string]any{"name": "default-model-config"},
		"skills":  []any{map[string]any{"name": "runbooks", "path": "runbooks", "git": map[string]any{"url": team, "commit": mainHead}}},
		"plugins": []any{map[string]any{"path": "review", "git": map[string]any{"url": more, "commit": mainHead}, "skills": []any{"review"}}},
	}
	mustCreate(t, f, f.svc.helmReleaseGVR(), helmRelease("kagent", "sre", values, true, nil))

	after, err := updateValues(t, f, ctx, Update{Description: new("on call")})
	require.NoError(t, err)
	assertGitAuth(t, after, "", nil)

	replaced := Update{Skills: &Skills{skillOf("runbooks", gitlab.URL+"/"+teamSkills)}}
	sm.unreadable = gitlab.URL + "/" + moreSkills
	_, err = updateValues(t, f, ctx, replaced)
	require.ErrorIs(t, err, ErrForbidden, "the plugin beside the new skill would be read with the same token")

	sm.unreadable = ""
	after, err = updateValues(t, f, ctx, replaced)
	require.NoError(t, err)
	assertGitAuth(t, after, "", perHost(gitlab.Host, hostSecret))
}

// An agent that has the credential keeps it through an update by someone who
// cannot read its skills, as it keeps the skills.
func TestUpdateKeepsTheHostSecret(t *testing.T) {
	sm := &fakeSkillManager{}
	f, gitlab, ctx := withGitLab(t, sm)
	_, err := f.svc.Create(ctx, newAgent(skillOf("runbooks", gitlab.URL+"/"+teamSkills)))
	require.NoError(t, err)
	sm.unreadable = gitlab.URL + "/" + teamSkills
	gitlab.Revoke(groupToken)
	after, err := updateValues(t, f, ctx, Update{Description: new("on call")})
	require.NoError(t, err)
	assertGitAuth(t, after, "", perHost(gitlab.Host, hostSecret))
}

// Where the installation keeps no Secret, an agent names its own.
func TestTheHostSecretStaysInTheInstallationsNamespaces(t *testing.T) {
	cfg := ComposeConfig{SkillsGitAuthHostSecrets: map[string]string{gitlabHost: hostSecret}}
	assertGitAuth(t, BuildValues(Spec{Skills: Skills{onGitLab}}, cfg), "", perHost(gitlabHost, hostSecret))
	assertGitAuth(t, BuildValues(Spec{Skills: Skills{onGitLab, onGitHub, onGitLabCom}}, cfg), "", perHost(gitlabHost, hostSecret))
	assertGitAuth(t, BuildValues(Spec{Skills: Skills{onGitLabCom}}, cfg), "", nil)
	assertGitAuth(t, BuildValues(Spec{Skills: Skills{onGitLab}}, cfg.ForTarget()), "", nil)
	assertGitAuth(t, BuildValues(Spec{Skills: Skills{onGitLab}, GitAuthSecretName: hostSecret}, cfg.ForTarget()), "", nil)
}

// kagent waits for ever for an agent whose clone is refused; the status says
// why, about the token and not about the project.
func TestStatusNamesARejectedHostToken(t *testing.T) {
	f, gitlab, ctx := withGitLab(t, &fakeSkillManager{})
	agent := agentObject("kagent", "sre", "sre", "kagent", false, true)
	source := map[string]any{"git": map[string]any{"url": gitlab.URL + "/" + teamSkills + ".git", "commit": mainHead, "credentialRef": map[string]any{"name": hostSecret, "key": "token"}}}
	require.NoError(t, unstructured.SetNestedSlice(agent.Object, []any{map[string]any{"name": "runbooks", "source": source}}, "spec", "template", "skills"))
	mustCreate(t, f, agentGVR, agent)

	st, err := f.svc.Status(ctx, Location{}, "sre")
	require.NoError(t, err)
	assert.NotContains(t, st.Summary, "clone its skills")
	assert.Equal(t, skills.CloneOK, f.svc.Info(ctx).SkillsGitHosts[0].State)

	f, gitlab, ctx = withGitLab(t, &fakeSkillManager{})
	gitlab.Revoke(groupToken)
	source["git"].(map[string]any)["url"] = gitlab.URL + "/" + teamSkills + ".git"
	require.NoError(t, unstructured.SetNestedSlice(agent.Object, []any{map[string]any{"name": "runbooks", "source": source}}, "spec", "template", "skills"))
	mustCreate(t, f, agentGVR, agent)
	st, err = f.svc.Status(ctx, Location{}, "sre")
	require.NoError(t, err)
	assert.Equal(t, VerdictFailed, st.Verdict)
	assert.Contains(t, st.Summary, "it has expired or was revoked")
	assert.NotContains(t, st.Summary, teamSkills)
	assert.Equal(t, skills.CloneRejected, f.svc.Info(ctx).SkillsGitHosts[0].State)
}
