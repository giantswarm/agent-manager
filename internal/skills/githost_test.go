package skills

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/giantswarm/agent-manager/internal/skills/githosttest"
)

const (
	cloneSecret  = "gitlab-skills" // #nosec G101 -- a Secret name
	cloneToken   = "valid"
	renewedToken = "renewed"
)

func cloneCredential(namespace, value string) *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: cloneSecret, Namespace: namespace}, Data: map[string][]byte{BootSecretKey: []byte(value)}}
}

func gitlabCredential(userAndToken string) string {
	return base64.StdEncoding.EncodeToString([]byte(userAndToken))
}

func newGitHosts(t *testing.T, gitlab *githosttest.Server, secret *corev1.Secret) (*GitHosts, *fake.Clientset) {
	t.Helper()
	kube := fake.NewClientset(secret)
	hosts, err := NewGitHosts([]GitHostConfig{{URL: gitlab.URL + "/", CloneSecretName: cloneSecret, CAFile: gitlab.CAFile}}, kube, nil)
	require.NoError(t, err)
	return hosts, kube
}

func readOnly(projects ...string) githosttest.Token {
	return githosttest.Token{Scopes: []string{"read_repository"}, ExpiresAt: "2027-01-10", Projects: projects}
}

// The token itself is asked about, so the answer names no project.
func TestCheckTellsWhatIsWrongWithAToken(t *testing.T) {
	for name, tc := range map[string]struct {
		value   string
		token   githosttest.Token
		state   CloneState
		expires string
		message string
	}{
		"valid":              {value: gitlabCredential("oauth2:" + cloneToken), token: readOnly(), state: CloneOK, expires: "2027-01-10"},
		"a trailing newline": {value: gitlabCredential("oauth2:"+cloneToken) + "\n", token: readOnly(), state: CloneOK, expires: "2027-01-10"},
		"expired or revoked": {value: gitlabCredential("oauth2:gone"), token: readOnly(), state: CloneRejected, message: "it has expired or was revoked"},
		"a scope too narrow": {value: gitlabCredential("oauth2:" + cloneToken), token: githosttest.Token{Scopes: []string{"read_api"}}, state: CloneInsufficient, message: "read_repository"},
		"not base64":         {value: "oauth2:" + cloneToken, state: CloneMissing, message: "an operator writes base64"},
		"no user name":       {value: gitlabCredential(cloneToken), state: CloneMissing, message: "an operator writes base64"},
		"no value":           {state: CloneMissing, message: "an operator writes base64"},
		"a deploy token":     {value: gitlabCredential("gitlab+deploy-token-1:x"), state: CloneUnknown, message: "not a GitLab access token"},
	} {
		t.Run(name, func(t *testing.T) {
			gitlab := githosttest.New(t)
			gitlab.Grant(cloneToken, tc.token)
			hosts, _ := newGitHosts(t, gitlab, cloneCredential("kagent", tc.value))
			got := hosts.Check(t.Context(), "kagent", gitlab.Host)
			assert.Equal(t, tc.state, got.State)
			assert.Equal(t, tc.expires, got.ExpiresAt)
			assert.Contains(t, got.Message, tc.message)
			assert.NotContains(t, got.Message, cloneToken+"\"")
			assert.Equal(t, tc.state == CloneOK, got.Message == "")
		})
	}
}

func TestCheckOfAnAbsentSecret(t *testing.T) {
	gitlab := githosttest.New(t)
	hosts, _ := newGitHosts(t, gitlab, cloneCredential("elsewhere", gitlabCredential("oauth2:"+cloneToken)))
	got := hosts.Check(t.Context(), "kagent", gitlab.Host)
	assert.Equal(t, CloneMissing, got.State)
	assert.Contains(t, got.Message, "Secret kagent/"+cloneSecret)
	assert.Empty(t, gitlab.Requests())
}

// The answer about a token is reused; a renewed token is asked about at once.
func TestARenewedTokenIsAskedAboutAtOnce(t *testing.T) {
	gitlab := githosttest.New(t)
	hosts, kube := newGitHosts(t, gitlab, cloneCredential("kagent", gitlabCredential("oauth2:"+cloneToken)))
	assert.Equal(t, CloneRejected, hosts.Check(t.Context(), "kagent", gitlab.Host).State)
	assert.Equal(t, CloneRejected, hosts.Check(t.Context(), "kagent", gitlab.Host).State)
	assert.Len(t, gitlab.Requests(), 1)

	gitlab.Grant(renewedToken, readOnly())
	_, err := kube.CoreV1().Secrets("kagent").Update(t.Context(), cloneCredential("kagent", gitlabCredential("oauth2:"+renewedToken)), metav1.UpdateOptions{})
	require.NoError(t, err)
	assert.Equal(t, []GitHostStatus{{Host: gitlab.Host, Namespace: "kagent", SecretName: cloneSecret, State: CloneOK, ExpiresAt: "2027-01-10"}}, hosts.Status(t.Context(), []string{"kagent"}))
}

func TestCheckClone(t *testing.T) {
	gitlab := githosttest.New(t)
	gitlab.Grant(cloneToken, readOnly("platform/ai/team/skills"))
	hosts, _ := newGitHosts(t, gitlab, cloneCredential("kagent", gitlabCredential("oauth2:"+cloneToken)))
	project := gitlab.URL + "/platform/ai/team/skills"
	for _, repoURL := range []string{project, project + ".git", project + "/"} {
		assert.Equal(t, CloneOK, hosts.CheckClone(t.Context(), "kagent", repoURL).State, repoURL)
	}
	elsewhere := hosts.CheckClone(t.Context(), "kagent", gitlab.URL+"/other/skills.git")
	assert.Equal(t, CloneNotCovered, elsewhere.State)
	assert.Contains(t, elsewhere.Message, "does not reach "+gitlab.URL+"/other/skills.git")

	// The end of a token shows at once, whatever was answered about it before.
	gitlab.Revoke(cloneToken)
	ended := hosts.CheckClone(t.Context(), "kagent", project)
	assert.Equal(t, CloneRejected, ended.State)
	assert.NotContains(t, ended.Message, "team/skills", "a token that ended names no project")

	gitlab.Grant(cloneToken, githosttest.Token{Scopes: []string{"read_api"}})
	assert.Equal(t, CloneInsufficient, hosts.CheckClone(t.Context(), "kagent", project).State)
}

// GitLab describes no deploy token, so a refused one may have ended or not
// reach the project.
func TestCheckCloneWithARefusedDeployToken(t *testing.T) {
	gitlab := githosttest.New(t)
	hosts, _ := newGitHosts(t, gitlab, cloneCredential("kagent", gitlabCredential("gitlab+deploy-token-1:x")))
	got := hosts.CheckClone(t.Context(), "kagent", gitlab.URL+"/platform/skills")
	assert.Equal(t, CloneRejected, got.State)
	assert.Contains(t, got.Message, "expired, was revoked or does not reach the project")
}

// The token goes to its host alone: not along a redirect, and not for a URL on
// another host.
func TestTheTokenStaysOnItsHost(t *testing.T) {
	var reached bool
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	defer other.Close()
	gitlab := githosttest.New(t)
	hosts, _ := newGitHosts(t, gitlab, cloneCredential("kagent", gitlabCredential("oauth2:"+cloneToken)))

	gitlab.Answer(http.StatusFound, other.URL)
	assert.Equal(t, CloneUnknown, hosts.Check(t.Context(), "kagent", gitlab.Host).State)
	assert.Equal(t, CloneUnknown, hosts.CheckClone(t.Context(), "kagent", gitlab.URL+"/a/b").State)
	assert.Equal(t, CloneUnknown, hosts.CheckClone(t.Context(), "kagent", other.URL+"/a/b").State)
	assert.False(t, reached)

	gitlab.Answer(http.StatusBadGateway, "")
	down := hosts.CheckClone(t.Context(), "kagent", gitlab.URL+"/a/b")
	assert.False(t, down.State.Unusable(), "a host that cannot be asked refuses nothing")
	assert.Contains(t, down.Message, "could not be asked")
}

func TestNewGitHostsRefuses(t *testing.T) {
	const a = "https://a.example.com"
	for name, tc := range map[string]struct {
		json    string
		refused string
	}{
		"an unknown field":    {`[{"url":"` + a + `","cloneSecret":"x"}]`, "unknown field"},
		"two values":          {`[] []`, "more than one"},
		"http":                {`[{"url":"http://a.example.com","cloneSecretName":"x"}]`, "https URL"},
		"a user in the URL":   {`[{"url":"https://me@a.example.com","cloneSecretName":"x"}]`, "https URL"},
		"github.com":          {`[{"url":"https://GitHub.com","cloneSecretName":"x"}]`, "github.com"},
		"no Secret":           {`[{"url":"` + a + `"}]`, "needs cloneSecretName"},
		"one host twice":      {`[{"url":"` + a + `","cloneSecretName":"x"},{"url":"https://A.example.com:443","cloneSecretName":"y"}]`, "configured twice"},
		"one Secret for two":  {`[{"url":"` + a + `","cloneSecretName":"x"},{"url":"https://b.example.com","cloneSecretName":"x"}]`, "one host only"},
		"an absent CA bundle": {`[{"url":"` + a + `","cloneSecretName":"x","caFile":"/absent"}]`, "/absent"},
	} {
		t.Run(name, func(t *testing.T) {
			configs, err := ParseGitHosts(tc.json)
			if err == nil {
				_, err = NewGitHosts(configs, fake.NewClientset(), nil)
			}
			assert.ErrorContains(t, err, tc.refused)
		})
	}
	var none *GitHosts
	assert.Nil(t, none.SecretNames())
	assert.Nil(t, none.Status(t.Context(), []string{"kagent"}))
	assert.Equal(t, CloneUnknown, none.Check(t.Context(), "kagent", "a.example.com").State)
}
