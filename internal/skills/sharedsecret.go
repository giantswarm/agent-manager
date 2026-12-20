package skills

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"
)

// SharedSecretRepositoriesAnnotation describes the current token's scope.
const SharedSecretRepositoriesAnnotation = "agent-platform.giantswarm.io/shared-skills-repositories"

// SharedSecretName is reserved by the platform's admission policies.
const SharedSecretName = "agent-platform-shared-skills-token"

const (
	sharedSecretInterval = time.Minute
	sharedHistoryKey     = "history.json"
	// An hour normally holds four renewal tokens. A burst of configuration
	// changes cannot grow a Secret indefinitely. Stop issuing until retirement
	// or expiry frees a slot, without dropping any outstanding retirement.
	maxSharedTokens = 64
)

// ScopedTokens mints and revokes the shared skills credential's tokens.
type ScopedTokens interface {
	InstallationTokens
	Repositories() []string
	Revoke(ctx context.Context, token string) error
}

// sharedHistory is kept in Secret data, never in annotations, logs or status.
// Revision is the manager Helm release revision. A rollout or rollback has a
// higher revision, so an old pod cannot undo its scope change. Kubernetes
// resourceVersion serializes writers within the same revision.
type sharedHistory struct {
	Revision     int64         `json:"revision"`
	Repositories []string      `json:"repositories"`
	Tokens       []sharedToken `json:"tokens"`
}

type sharedToken struct {
	Token        string    `json:"token"`
	Repositories []string  `json:"repositories"`
	Expires      time.Time `json:"expires"`
	Retire       bool      `json:"retire,omitempty"`
}

// SharedSecret keeps the reserved Secret in every Organization namespace.
// Its protected history retains every published, unexpired token. Ordinary
// renewal and additions keep overlap tokens valid; removals durably mark all
// affected tokens for retirement before attempting GitHub revocation.
type SharedSecret struct {
	tokens     ScopedTokens
	kube       kubernetes.Interface
	name       string
	revision   int64
	namespaces func(context.Context) ([]string, error)
	log        *slog.Logger
	refreshMu  sync.Mutex
	mu         sync.Mutex
	status     BootSecretStatus
}

// NewSharedSecret uses the chart's monotonically increasing release revision
// to fence older configurations. All replicas of one release use the same one.
func NewSharedSecret(tokens ScopedTokens, kube kubernetes.Interface, name string, revision int64, namespaces func(context.Context) ([]string, error), log *slog.Logger) *SharedSecret {
	if log == nil {
		log = slog.Default()
	}
	return &SharedSecret{tokens: tokens, kube: kube, name: name, revision: revision, namespaces: namespaces, log: log,
		status: BootSecretStatus{SecretName: name}}
}

// Run retries failed publication or retirement without discarding history.
func (s *SharedSecret) Run(ctx context.Context) {
	for {
		if err := s.Refresh(ctx); err != nil {
			if ctx.Err() != nil {
				return
			}
			s.log.Error("shared skills Secret refresh failed", "secret", s.name, "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(sharedSecretInterval):
		}
	}
}

// Refresh publishes replacements and retries every pending retirement.
func (s *SharedSecret) Refresh(ctx context.Context) error {
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	err := s.refresh(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		s.status.Error = err.Error()
		return err
	}
	s.status.Error = ""
	now := time.Now()
	s.status.RefreshedAt = &now
	return nil
}

func (s *SharedSecret) refresh(ctx context.Context) error {
	if s.revision < 1 {
		return fmt.Errorf("shared skills needs a positive release revision")
	}
	namespaces, err := s.namespaces(ctx)
	if err != nil {
		return fmt.Errorf("list the organization namespaces: %w", err)
	}
	s.mu.Lock()
	s.status.Namespaces = slices.Clone(namespaces)
	s.mu.Unlock()
	var errs []error
	for _, ns := range namespaces {
		// Finish earlier withdrawals even when issuing a replacement fails.
		if err := s.retire(ctx, ns); err != nil {
			errs = append(errs, err)
		}
		if err := s.publish(ctx, ns); err != nil {
			errs = append(errs, err)
		}
		if err := s.retire(ctx, ns); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func repositorySet(repositories []string) []string {
	out := slices.Clone(repositories)
	for i := range out {
		out[i] = strings.ToLower(out[i])
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func removedAccess(old, current []string) bool {
	return slices.ContainsFunc(old, func(repository string) bool { return !slices.Contains(current, repository) })
}

func readSharedHistory(secret *corev1.Secret) (sharedHistory, error) {
	var h sharedHistory
	if data := secret.Data[sharedHistoryKey]; len(data) != 0 {
		if json.Unmarshal(data, &h) != nil || len(h.Tokens) > maxSharedTokens {
			return h, fmt.Errorf("shared skills token history is invalid; preserved for recovery")
		}
		if h.Revision < 1 || len(h.Repositories) == 0 || slices.ContainsFunc(h.Tokens, func(t sharedToken) bool {
			return t.Token == "" || len(t.Repositories) == 0 || t.Expires.IsZero()
		}) {
			return h, fmt.Errorf("shared skills token history is incomplete; preserved for recovery")
		}
	} else if token := tokenOf(secret.Data[BootSecretKey]); token != "" {
		// Upgrade from the initial implementation. Its only stored token has
		// at most one hour left. Do not lose it when replacing the Secret.
		repos := repositorySet(strings.Split(secret.Annotations[SharedSecretRepositoriesAnnotation], ","))
		h.Tokens = []sharedToken{{Token: token, Repositories: repos, Expires: time.Now().Add(time.Hour)}}
	}
	h.Tokens = slices.DeleteFunc(h.Tokens, func(t sharedToken) bool { return !time.Now().Before(t.Expires) })
	return h, nil
}

func writeSharedHistory(secret *corev1.Secret, h sharedHistory) {
	if secret.Data == nil {
		secret.Data = map[string][]byte{}
	}
	// sharedHistory contains only JSON primitives; encoding cannot fail.
	secret.Data[sharedHistoryKey], _ = json.Marshal(h)
}

func (s *SharedSecret) publish(ctx context.Context, ns string) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		secrets := s.kube.CoreV1().Secrets(ns)
		secret, err := secrets.Get(ctx, s.name, metav1.GetOptions{})
		missing := apierrors.IsNotFound(err)
		if err != nil && !missing {
			return fmt.Errorf("read shared skills Secret in %s: %w", ns, err)
		}
		if missing {
			secret = &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: s.name, Namespace: ns,
				Labels: map[string]string{"app.kubernetes.io/managed-by": secretFieldManager, "ui.giantswarm.io/agent-skills-git-auth": "true", "agent-platform.giantswarm.io/shared-skills": "true"}}, Type: corev1.SecretTypeOpaque}
		}
		h, err := readSharedHistory(secret)
		if err != nil {
			return err
		}
		repos := repositorySet(s.tokens.Repositories())
		if len(repos) == 0 || len(repos) > 500 {
			return fmt.Errorf("shared skills needs between 1 and 500 repositories")
		}
		if h.Revision > s.revision || h.Revision == s.revision && !slices.Equal(h.Repositories, repos) {
			return fmt.Errorf("shared skills configuration is stale or differs within release revision %d", s.revision)
		}
		// Persist the scope change and all retirement obligations before any
		// network call. Failed minting must not lose a required withdrawal.
		changed := h.Revision != s.revision || !slices.Equal(h.Repositories, repos)
		if changed && !missing {
			h.Revision, h.Repositories = s.revision, repos
			for i := range h.Tokens {
				h.Tokens[i].Retire = h.Tokens[i].Retire || removedAccess(h.Tokens[i].Repositories, repos)
			}
			writeSharedHistory(secret, h)
			secret, err = secrets.Update(ctx, secret, metav1.UpdateOptions{FieldManager: secretFieldManager})
			if err != nil {
				return err
			}
		}
		if len(h.Tokens) >= maxSharedTokens {
			return fmt.Errorf("shared skills token history is full; retirements or expiry must complete before issuance")
		}
		token, expires, err := s.tokens.TokenValidFor(ctx, bootTokenValidity)
		if err != nil {
			return fmt.Errorf("shared skills token issuance failed")
		}
		if token == "" || !time.Now().Add(bootTokenValidity-sharedSecretInterval).Before(expires) {
			return fmt.Errorf("shared skills issuer returned no usable token")
		}
		index := slices.IndexFunc(h.Tokens, func(t sharedToken) bool { return t.Token == token })
		if index >= 0 && h.Tokens[index].Retire {
			return fmt.Errorf("shared skills issuer returned a token pending retirement")
		}
		if index < 0 {
			h.Tokens = append(h.Tokens, sharedToken{Token: token, Repositories: repos, Expires: expires})
		}
		h.Revision, h.Repositories = s.revision, repos
		writeSharedHistory(secret, h)
		secret.Data[BootSecretKey] = []byte(base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token)))
		if secret.Annotations == nil {
			secret.Annotations = map[string]string{}
		}
		secret.Annotations[SharedSecretRepositoriesAnnotation] = strings.Join(repos, ",")
		if missing {
			_, err = secrets.Create(ctx, secret, metav1.CreateOptions{FieldManager: secretFieldManager})
			if apierrors.IsAlreadyExists(err) {
				return apierrors.NewConflict(schema.GroupResource{Resource: "secrets"}, s.name, err)
			}
		} else {
			_, err = secrets.Update(ctx, secret, metav1.UpdateOptions{FieldManager: secretFieldManager})
		}
		if err == nil {
			s.mu.Lock()
			s.status.ExpiresAt = &expires
			s.mu.Unlock()
		}
		return err
	})
}

func (s *SharedSecret) retire(ctx context.Context, ns string) error {
	secrets := s.kube.CoreV1().Secrets(ns)
	secret, err := secrets.Get(ctx, s.name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read pending shared skills retirements in %s: %w", ns, err)
	}
	h, err := readSharedHistory(secret)
	if err != nil {
		return err
	}
	var errs []error
	for _, token := range h.Tokens {
		if !token.Retire {
			continue
		}
		if err := s.tokens.Revoke(ctx, token.Token); err != nil {
			// GitHub response bodies and transports must not expose credentials.
			errs = append(errs, fmt.Errorf("shared skills withdrawal is incomplete in %s; revocation will retry", ns))
			continue
		}
		if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			current, err := secrets.Get(ctx, s.name, metav1.GetOptions{})
			if err != nil {
				return err
			}
			history, err := readSharedHistory(current)
			if err != nil {
				return err
			}
			history.Tokens = slices.DeleteFunc(history.Tokens, func(t sharedToken) bool { return t.Token == token.Token })
			if tokenOf(current.Data[BootSecretKey]) == token.Token {
				delete(current.Data, BootSecretKey)
			}
			writeSharedHistory(current, history)
			_, err = secrets.Update(ctx, current, metav1.UpdateOptions{FieldManager: secretFieldManager})
			return err
		}); err != nil {
			errs = append(errs, fmt.Errorf("save shared skills retirement in %s: %w", ns, err))
		}
	}
	return errors.Join(errs...)
}

// tokenOf reads the token from the git Basic-auth Secret value.
func tokenOf(value []byte) string {
	raw, err := base64.StdEncoding.DecodeString(string(value))
	if err != nil {
		return ""
	}
	user, token, ok := strings.Cut(string(raw), ":")
	if !ok || user != "x-access-token" {
		return ""
	}
	return token
}

// Status returns publication and retirement health without token history.
func (s *SharedSecret) Status() BootSecretStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.status
	out.Namespaces = slices.Clone(s.status.Namespaces)
	return out
}

// ErrSharedSecretNotProvisioned marks a namespace the shared credential is
// not published to: no refresh will provision it there.
var ErrSharedSecretNotProvisioned = errors.New("the shared skills credential is not provisioned in this namespace")

// Published reports, reading only, whether the credential in ns holds a
// token that covers the configured repositories: in the protected history,
// not being retired, and valid as long as EnsureReady requires. A namespace
// the issuer serves without such a token (none yet, or one of an earlier
// scope or about to expire) answers false: the credential is provisionable
// and the next refresh publishes it. One the issuer does not serve is
// ErrSharedSecretNotProvisioned.
func (s *SharedSecret) Published(ctx context.Context, ns string) (bool, error) {
	secret, err := s.kube.CoreV1().Secrets(ns).Get(ctx, s.name, metav1.GetOptions{})
	switch {
	case err == nil:
		if s.covers(secret) {
			return true, nil
		}
	case !apierrors.IsNotFound(err):
		return false, fmt.Errorf("read shared skills Secret in %s: %w", ns, err)
	}
	namespaces, err := s.namespaces(ctx)
	if err != nil {
		return false, fmt.Errorf("list the organization namespaces: %w", err)
	}
	if !slices.Contains(namespaces, ns) {
		return false, ErrSharedSecretNotProvisioned
	}
	return false, nil
}

// covers reports whether secret's current token covers every configured
// repository, is not being retired and stays valid long enough.
func (s *SharedSecret) covers(secret *corev1.Secret) bool {
	h, err := readSharedHistory(secret)
	token := tokenOf(secret.Data[BootSecretKey])
	if err != nil || token == "" {
		return false
	}
	want := repositorySet(s.tokens.Repositories())
	return len(want) > 0 && slices.ContainsFunc(h.Tokens, func(t sharedToken) bool {
		return t.Token == token && !t.Retire && time.Now().Add(bootTokenValidity-sharedSecretInterval).Before(t.Expires) &&
			!slices.ContainsFunc(want, func(r string) bool { return !slices.Contains(t.Repositories, r) })
	})
}

// EnsureReady waits for the configured credential to be published in ns.
// Call only after all request checks, and never for a dry run.
func (s *SharedSecret) EnsureReady(ctx context.Context, ns string) error {
	if err := s.Refresh(ctx); err != nil {
		return err
	}
	secret, err := s.kube.CoreV1().Secrets(ns).Get(ctx, s.name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("shared skills credential is not ready in %s", ns)
	}
	h, err := readSharedHistory(secret)
	if err != nil {
		return err
	}
	token := tokenOf(secret.Data[BootSecretKey])
	if h.Revision != s.revision || token == "" || !slices.ContainsFunc(h.Tokens, func(t sharedToken) bool {
		return t.Token == token && !t.Retire && time.Now().Add(bootTokenValidity-sharedSecretInterval).Before(t.Expires)
	}) {
		return fmt.Errorf("shared skills credential is not ready in %s", ns)
	}
	return nil
}
