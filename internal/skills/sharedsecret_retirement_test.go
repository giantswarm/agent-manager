package skills

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

func sharedIssuer(kube *fake.Clientset, tokens ScopedTokens, revision int64) *SharedSecret {
	return NewSharedSecret(tokens, kube, sharedName, revision, func(context.Context) ([]string, error) { return []string{"agents-a"}, nil }, nil)
}

func scopedFixture(token string, repos ...string) *fakeScoped {
	return &fakeScoped{fakeTokens: fakeTokens{token: token, expires: time.Now().Add(time.Hour)}, repos: repos}
}

func storedHistory(t *testing.T, kube *fake.Clientset) (*corev1.Secret, sharedHistory) {
	t.Helper()
	secret, err := kube.CoreV1().Secrets("agents-a").Get(t.Context(), sharedName, metav1.GetOptions{})
	require.NoError(t, err)
	h, err := readSharedHistory(secret)
	require.NoError(t, err)
	return secret, h
}

func TestSharedWithdrawalSurvivesRenewalFailureAndRestart(t *testing.T) {
	kube := fake.NewClientset()
	old := scopedFixture("first", "a", "b")
	issuer := sharedIssuer(kube, old, 1)
	require.NoError(t, issuer.Refresh(t.Context()))
	old.token = "second"
	require.NoError(t, issuer.Refresh(t.Context()))
	narrowed := scopedFixture("third", "a", "c") // mixed addition and removal
	narrowed.revokeErr = errors.New("503 response containing a credential")
	issuer = sharedIssuer(kube, narrowed, 2)
	require.Error(t, issuer.Refresh(t.Context()))
	secret, h := storedHistory(t, kube)
	assert.Equal(t, "third", tokenOf(secret.Data[BootSecretKey]))
	require.Len(t, h.Tokens, 3)
	assert.True(t, h.Tokens[0].Retire)
	assert.True(t, h.Tokens[1].Retire)
	assert.False(t, h.Tokens[2].Retire)
	assert.Contains(t, issuer.Status().Error, "withdrawal is incomplete")
	assert.NotContains(t, issuer.Status().Error, "credential")

	restarted := scopedFixture("fourth", "a", "c")
	issuer = sharedIssuer(kube, restarted, 2)
	require.NoError(t, issuer.Refresh(t.Context()))
	assert.ElementsMatch(t, []string{"first", "second"}, restarted.revoked)
	_, h = storedHistory(t, kube)
	require.Len(t, h.Tokens, 2)
	assert.Empty(t, issuer.Status().Error)
	require.NoError(t, issuer.EnsureReady(t.Context(), "agents-a"))
}

func TestSharedAdditionsAndOrderingPreserveOverlapTokens(t *testing.T) {
	kube := fake.NewClientset()
	first := scopedFixture("first", "a")
	require.NoError(t, sharedIssuer(kube, first, 1).Refresh(t.Context()))
	added := scopedFixture("second", "b", "a")
	require.NoError(t, sharedIssuer(kube, added, 2).Refresh(t.Context()))
	reordered := scopedFixture("third", "a", "b")
	require.NoError(t, sharedIssuer(kube, reordered, 2).Refresh(t.Context()))
	assert.Empty(t, first.revoked)
	assert.Empty(t, added.revoked)
	assert.Empty(t, reordered.revoked)
	_, h := storedHistory(t, kube)
	require.Len(t, h.Tokens, 3)
	assert.Equal(t, []string{"a", "b"}, h.Repositories)
}

func TestSharedFailedPublicationRetainsWithdrawalAndRestarts(t *testing.T) {
	kube := fake.NewClientset()
	require.NoError(t, sharedIssuer(kube, scopedFixture("broad", "a", "b"), 1).Refresh(t.Context()))
	kube.PrependReactor("update", "secrets", func(action ktesting.Action) (bool, runtime.Object, error) {
		obj := action.(ktesting.UpdateAction).GetObject().(*corev1.Secret)
		if tokenOf(obj.Data[BootSecretKey]) == "replacement" {
			return true, nil, errors.New("publication unavailable")
		}
		return false, nil, nil
	})
	narrowed := scopedFixture("replacement", "a")
	narrowed.revokeErr = errors.New("unavailable")
	issuer := sharedIssuer(kube, narrowed, 2)
	require.Error(t, issuer.Refresh(t.Context()))
	_, h := storedHistory(t, kube)
	require.Len(t, h.Tokens, 1)
	assert.True(t, h.Tokens[0].Retire, "the old credential remains in durable retirement history")
	restarted := scopedFixture("recovered", "a")
	require.NoError(t, sharedIssuer(kube, restarted, 2).Refresh(t.Context()))
	secret, h := storedHistory(t, kube)
	assert.Equal(t, "recovered", tokenOf(secret.Data[BootSecretKey]))
	assert.Equal(t, []string{"broad"}, restarted.revoked)
	require.Len(t, h.Tokens, 1)
}

func TestSharedStaleIssuerCannotRestoreRemovedAccess(t *testing.T) {
	kube := fake.NewClientset()
	old := scopedFixture("broad", "a", "b")
	stale := sharedIssuer(kube, old, 1)
	require.NoError(t, stale.Refresh(t.Context()))
	newer := scopedFixture("narrow", "a")
	require.NoError(t, sharedIssuer(kube, newer, 2).Refresh(t.Context()))
	require.ErrorContains(t, stale.Refresh(t.Context()), "configuration is stale")
	secret, h := storedHistory(t, kube)
	assert.Equal(t, "narrow", tokenOf(secret.Data[BootSecretKey]))
	assert.Equal(t, int64(2), h.Revision)
	assert.Empty(t, old.revoked, "a stale issuer never revokes the replacement")
}

// A real API server rejects a stale resourceVersion. The default fake does
// not, so enforce that contract for the controlled concurrent publication.
func enforceSecretVersions(kube *fake.Clientset) {
	var version int
	kube.PrependReactor("update", "secrets", func(action ktesting.Action) (bool, runtime.Object, error) {
		obj := action.(ktesting.UpdateAction).GetObject().(*corev1.Secret)
		gvr := schema.GroupVersionResource{Version: "v1", Resource: "secrets"}
		prior, err := kube.Tracker().Get(gvr, obj.Namespace, obj.Name)
		if err != nil {
			return true, nil, err
		}
		if prior.(*corev1.Secret).ResourceVersion != obj.ResourceVersion {
			return true, nil, apierrors.NewConflict(schema.GroupResource{Resource: "secrets"}, obj.Name, errors.New("stale version"))
		}
		version++
		obj = obj.DeepCopy()
		obj.ResourceVersion = fmt.Sprint(version)
		if err := kube.Tracker().Update(gvr, obj, obj.Namespace); err != nil {
			return true, nil, err
		}
		return true, obj, nil
	})
}

type duringMint struct {
	*fakeScoped
	before func()
}

func (f *duringMint) TokenValidFor(ctx context.Context, d time.Duration) (string, time.Time, error) {
	if f.before != nil {
		fn := f.before
		f.before = nil
		fn()
	}
	return f.fakeScoped.TokenValidFor(ctx, d)
}

func TestSharedConcurrentScopeChangeRejectsStalePublication(t *testing.T) {
	kube := fake.NewClientset()
	enforceSecretVersions(kube)
	old := &duringMint{fakeScoped: scopedFixture("broad", "a", "b")}
	stale := sharedIssuer(kube, old, 1)
	require.NoError(t, stale.Refresh(t.Context()))
	old.token = "old-renewal"
	narrow := scopedFixture("narrow", "a")
	old.before = func() { require.NoError(t, sharedIssuer(kube, narrow, 2).Refresh(t.Context())) }
	require.ErrorContains(t, stale.Refresh(t.Context()), "configuration is stale")
	secret, _ := storedHistory(t, kube)
	assert.Equal(t, "narrow", tokenOf(secret.Data[BootSecretKey]))
	assert.Empty(t, old.revoked)
}

func TestSharedHistoryIsBoundedAndExpiryFreesCapacity(t *testing.T) {
	kube := fake.NewClientset()
	token := scopedFixture("initial", "a")
	issuer := sharedIssuer(kube, token, 1)
	require.NoError(t, issuer.Refresh(t.Context()))
	secret, h := storedHistory(t, kube)
	for i := 1; i < maxSharedTokens; i++ {
		h.Tokens = append(h.Tokens, sharedToken{Token: fmt.Sprint(i), Repositories: []string{"a"}, Expires: time.Now().Add(time.Hour)})
	}
	writeSharedHistory(secret, h)
	_, err := kube.CoreV1().Secrets("agents-a").Update(t.Context(), secret, metav1.UpdateOptions{})
	require.NoError(t, err)
	token.token = "next"
	require.ErrorContains(t, issuer.Refresh(t.Context()), "history is full")
	secret, h = storedHistory(t, kube)
	for i := range h.Tokens {
		h.Tokens[i].Expires = time.Now().Add(-time.Second)
	}
	writeSharedHistory(secret, h)
	_, err = kube.CoreV1().Secrets("agents-a").Update(t.Context(), secret, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.NoError(t, issuer.Refresh(t.Context()))
	_, h = storedHistory(t, kube)
	require.Len(t, h.Tokens, 1)
	status, err := json.Marshal(issuer.Status())
	require.NoError(t, err)
	assert.NotContains(t, string(status), "next")
	assert.NotContains(t, string(status), "history.json")
}

func TestSharedIncompleteHistoryIsPreservedForRecovery(t *testing.T) {
	kube := fake.NewClientset()
	issuer := sharedIssuer(kube, scopedFixture("existing", "a", "b"), 1)
	require.NoError(t, issuer.Refresh(t.Context()))
	secret, h := storedHistory(t, kube)
	h.Tokens[0].Expires = time.Time{} // Without expiry, safe retirement cannot be inferred.
	writeSharedHistory(secret, h)
	_, err := kube.CoreV1().Secrets("agents-a").Update(t.Context(), secret, metav1.UpdateOptions{})
	require.NoError(t, err)
	before := string(secret.Data[sharedHistoryKey])

	narrowed := scopedFixture("replacement", "a")
	issuer = sharedIssuer(kube, narrowed, 2)
	require.ErrorContains(t, issuer.Refresh(t.Context()), "preserved for recovery")
	after, err := kube.CoreV1().Secrets("agents-a").Get(t.Context(), sharedName, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, before, string(after.Data[sharedHistoryKey]))
	assert.Equal(t, "existing", tokenOf(after.Data[BootSecretKey]))
	assert.Empty(t, narrowed.revoked)
	assert.NotEmpty(t, issuer.Status().Error)
}

func TestSharedShortLivedTokenIsNotPublished(t *testing.T) {
	kube := fake.NewClientset()
	token := scopedFixture("short", "a")
	token.expires = time.Now().Add(time.Minute)
	issuer := sharedIssuer(kube, token, 1)
	require.ErrorContains(t, issuer.Refresh(t.Context()), "no usable token")
	_, err := kube.CoreV1().Secrets("agents-a").Get(t.Context(), sharedName, metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err))
}
