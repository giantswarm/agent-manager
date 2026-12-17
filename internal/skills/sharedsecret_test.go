package skills

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

type fakeScoped struct {
	fakeTokens
	repos     []string
	revoked   []string
	revokeErr error
}

func (f *fakeScoped) Repositories() []string { return f.repos }
func (f *fakeScoped) Revoke(_ context.Context, token string) error {
	f.revoked = append(f.revoked, token)
	return f.revokeErr
}

const sharedName = "agent-platform-shared-skills-token"

func TestSharedSecretCreatesAndRefreshesInEveryOrganizationNamespace(t *testing.T) {
	kube := fake.NewClientset()
	tokens := &fakeScoped{fakeTokens: fakeTokens{token: "ghs_1", expires: time.Now().Add(time.Hour)}, repos: []string{"claude-code"}}
	namespaces := []string{"agents-a"}
	s := NewSharedSecret(tokens, kube, sharedName, 1, func(context.Context) ([]string, error) { return namespaces, nil }, nil)
	ctx := context.Background()

	require.NoError(t, s.Refresh(ctx))
	got, err := kube.CoreV1().Secrets("agents-a").Get(ctx, sharedName, metav1.GetOptions{})
	require.NoError(t, err, "a missing Secret is created")
	assert.Equal(t, basic("ghs_1"), got.Data[BootSecretKey])
	assert.Equal(t, corev1.SecretTypeOpaque, got.Type)
	assert.Equal(t, "claude-code", got.Annotations[SharedSecretRepositoriesAnnotation])

	// A new organization namespace gets it on the next refresh.
	namespaces = []string{"agents-a", "agents-b"}
	require.NoError(t, s.Refresh(ctx))
	_, err = kube.CoreV1().Secrets("agents-b").Get(ctx, sharedName, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, []string{"agents-a", "agents-b"}, s.Status().Namespaces)

	// A renewed token for the same repositories replaces the old one
	// without revoking it.
	tokens.token = "ghs_2"
	require.NoError(t, s.Refresh(ctx))
	got, _ = kube.CoreV1().Secrets("agents-a").Get(ctx, sharedName, metav1.GetOptions{})
	assert.Equal(t, basic("ghs_2"), got.Data[BootSecretKey])
	assert.Empty(t, tokens.revoked)

	// A changed list of repositories revokes the token written for the
	// old list.
	tokens.token, tokens.repos = "ghs_3", []string{"agent-skills-internal"}
	s.revision = 2
	require.NoError(t, s.Refresh(ctx))
	got, _ = kube.CoreV1().Secrets("agents-a").Get(ctx, sharedName, metav1.GetOptions{})
	assert.Equal(t, basic("ghs_3"), got.Data[BootSecretKey])
	assert.Equal(t, "agent-skills-internal", got.Annotations[SharedSecretRepositoriesAnnotation])
	assert.ElementsMatch(t, []string{"ghs_1", "ghs_2", "ghs_1", "ghs_2"}, tokens.revoked, "every unexpired token is retired")
}

func TestSharedSecretReportsFailures(t *testing.T) {
	kube := fake.NewClientset()
	tokens := &fakeScoped{fakeTokens: fakeTokens{err: errors.New("POST access_tokens returned 422")}, repos: []string{"claude-code"}}
	s := NewSharedSecret(tokens, kube, sharedName, 1, func(context.Context) ([]string, error) { return []string{"agents-a"}, nil }, nil)
	require.Error(t, s.Refresh(context.Background()))
	assert.Contains(t, s.Status().Error, "issuance failed")

	// No organization namespace: nothing to mint.
	none := NewSharedSecret(tokens, kube, sharedName, 1, func(context.Context) ([]string, error) { return nil, nil }, nil)
	require.NoError(t, none.Refresh(context.Background()))
}

// Published only reads: a served namespace without the credential is
// provisionable (false), one the issuer does not serve is refused, and
// nothing is minted or written either way.
func TestSharedSecretPublishedOnlyReads(t *testing.T) {
	ctx := context.Background()
	kube := fake.NewClientset()
	tokens := &fakeScoped{fakeTokens: fakeTokens{token: "ghs_1", expires: time.Now().Add(time.Hour)}, repos: []string{"claude-code"}}
	s := NewSharedSecret(tokens, kube, sharedName, 1, func(context.Context) ([]string, error) { return []string{"agents-a"}, nil }, nil)

	published, err := s.Published(ctx, "agents-a")
	require.NoError(t, err)
	assert.False(t, published, "provisionable, not published yet")
	_, err = s.Published(ctx, "agents-z")
	require.ErrorIs(t, err, ErrSharedSecretNotProvisioned)
	for _, a := range kube.Actions() {
		assert.Equal(t, "get", a.GetVerb(), "Published only reads")
	}
	assert.Empty(t, s.Status().Namespaces, "no refresh ran")

	require.NoError(t, s.Refresh(ctx))
	published, err = s.Published(ctx, "agents-a")
	require.NoError(t, err)
	assert.True(t, published)

	// A repository added to the configured scope: the published token, of
	// the previous scope, does not cover it until the replacement is out.
	tokens.repos = []string{"claude-code", "agent-skills"}
	kube.ClearActions()
	published, err = s.Published(ctx, "agents-a")
	require.NoError(t, err)
	assert.False(t, published, "the previous scope's token is not ready")
	for _, a := range kube.Actions() {
		assert.Equal(t, "get", a.GetVerb(), "Published only reads")
	}
	s.revision = 2
	tokens.token = "ghs_2"
	require.NoError(t, s.Refresh(ctx))
	published, err = s.Published(ctx, "agents-a")
	require.NoError(t, err)
	assert.True(t, published, "the replacement covers the new scope")
}

func TestTokenOfReadsTheBasicForm(t *testing.T) {
	assert.Equal(t, "ghs_x", tokenOf(basic("ghs_x")))
	assert.Empty(t, tokenOf([]byte("not base64!")))
	assert.Empty(t, tokenOf([]byte("dXNlcjpwYXNz"))) // user:pass
}
