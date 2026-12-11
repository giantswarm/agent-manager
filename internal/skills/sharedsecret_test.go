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
	repos   []string
	revoked []string
}

func (f *fakeScoped) Repositories() []string { return f.repos }
func (f *fakeScoped) Revoke(_ context.Context, token string) error {
	f.revoked = append(f.revoked, token)
	return nil
}

const sharedName = "agent-platform-shared-skills-token"

func TestSharedSecretCreatesAndRefreshesInEveryOrganizationNamespace(t *testing.T) {
	kube := fake.NewClientset()
	tokens := &fakeScoped{fakeTokens: fakeTokens{token: "ghs_1", expires: time.Now().Add(time.Hour)}, repos: []string{"claude-code"}}
	namespaces := []string{"agents-a"}
	s := NewSharedSecret(tokens, kube, sharedName, func(context.Context) ([]string, error) { return namespaces, nil }, nil)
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
	require.NoError(t, s.Refresh(ctx))
	got, _ = kube.CoreV1().Secrets("agents-a").Get(ctx, sharedName, metav1.GetOptions{})
	assert.Equal(t, basic("ghs_3"), got.Data[BootSecretKey])
	assert.Equal(t, "agent-skills-internal", got.Annotations[SharedSecretRepositoriesAnnotation])
	assert.Equal(t, []string{"ghs_2", "ghs_2"}, tokens.revoked, "each namespace held the old token")
}

func TestSharedSecretReportsFailures(t *testing.T) {
	kube := fake.NewClientset()
	tokens := &fakeScoped{fakeTokens: fakeTokens{err: errors.New("POST access_tokens returned 422")}, repos: []string{"claude-code"}}
	s := NewSharedSecret(tokens, kube, sharedName, func(context.Context) ([]string, error) { return []string{"agents-a"}, nil }, nil)
	require.Error(t, s.Refresh(context.Background()))
	assert.Contains(t, s.Status().Error, "422")

	// No organization namespace: nothing to mint.
	none := NewSharedSecret(tokens, kube, sharedName, func(context.Context) ([]string, error) { return nil, nil }, nil)
	require.NoError(t, none.Refresh(context.Background()))
}

func TestTokenOfReadsTheBasicForm(t *testing.T) {
	assert.Equal(t, "ghs_x", tokenOf(basic("ghs_x")))
	assert.Empty(t, tokenOf([]byte("not base64!")))
	assert.Empty(t, tokenOf([]byte("dXNlcjpwYXNz"))) // user:pass
}
