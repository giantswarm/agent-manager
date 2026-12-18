package skills

import (
	"bytes"
	"context"
	"encoding/base64"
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
	"k8s.io/client-go/kubernetes"
)

// SharedSecretRepositoriesAnnotation records, on a shared skills Secret, the
// repositories its token reads, comma-separated: a token written for another
// list is revoked when the Secret is rewritten.
const SharedSecretRepositoriesAnnotation = "agent-platform.giantswarm.io/shared-skills-repositories"

// sharedSecretInterval is how often the namespaces are checked: a new
// organization namespace gets the Secret within it.
const sharedSecretInterval = time.Minute

// ScopedTokens mints and revokes the shared skills credential's tokens.
type ScopedTokens interface {
	InstallationTokens
	Repositories() []string
	Revoke(ctx context.Context, token string) error
}

// SharedSecret keeps the shared skills credential in every organization
// namespace: a Secret (key token, the Basic form of x-access-token:<token>)
// filled with a token of the skills GitHub App that reads only the
// installation's skill sources, read-only, renewed before it expires.
// Unlike BootSecret it creates the Secret where it is missing, as
// organization namespaces come and go; admission lets only agent-manager
// write a Secret of that name there, and a tenant name it only as the git
// credential of one of those sources.
type SharedSecret struct {
	tokens     ScopedTokens
	kube       kubernetes.Interface
	name       string
	namespaces func(context.Context) ([]string, error)
	log        *slog.Logger

	mu     sync.Mutex
	status BootSecretStatus
}

// NewSharedSecret keeps the Secret name in the namespaces namespaces lists.
func NewSharedSecret(tokens ScopedTokens, kube kubernetes.Interface, name string, namespaces func(context.Context) ([]string, error), log *slog.Logger) *SharedSecret {
	if log == nil {
		log = slog.Default()
	}
	return &SharedSecret{tokens: tokens, kube: kube, name: name, namespaces: namespaces, log: log,
		status: BootSecretStatus{SecretName: name}}
}

// Run refreshes the Secrets at once and then every interval until ctx ends.
func (s *SharedSecret) Run(ctx context.Context) {
	for {
		wait := sharedSecretInterval
		if err := s.Refresh(ctx); err != nil {
			if ctx.Err() != nil {
				return
			}
			s.log.Error("shared skills Secret refresh failed", "secret", s.name, "error", err)
			wait = bootSecretRetry
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// Refresh writes a token valid for at least bootTokenValidity into the
// Secret of every organization namespace, creating it where it is missing.
func (s *SharedSecret) Refresh(ctx context.Context) error {
	err := s.refresh(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		s.status.Error = err.Error()
		return err
	}
	s.status.Error = ""
	return nil
}

func (s *SharedSecret) refresh(ctx context.Context) error {
	namespaces, err := s.namespaces(ctx)
	if err != nil {
		return fmt.Errorf("list the organization namespaces: %w", err)
	}
	s.mu.Lock()
	s.status.Namespaces = append([]string(nil), namespaces...)
	s.mu.Unlock()
	if len(namespaces) == 0 {
		return nil
	}
	token, expires, err := s.tokens.TokenValidFor(ctx, bootTokenValidity)
	if err != nil {
		return err
	}
	value := []byte(base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token)))
	repos := strings.Join(s.tokens.Repositories(), ",")
	var errs []error
	for _, ns := range namespaces {
		if err := s.write(ctx, ns, value, repos, expires); err != nil {
			errs = append(errs, err)
		}
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	now := time.Now()
	s.mu.Lock()
	s.status.RefreshedAt, s.status.ExpiresAt = &now, &expires
	s.mu.Unlock()
	return nil
}

// write puts value into ns's Secret unless it holds it already. A token the
// Secret held for another list of repositories is revoked first, so a
// removed source stops being readable before the token's expiry.
func (s *SharedSecret) write(ctx context.Context, ns string, value []byte, repos string, expires time.Time) error {
	secrets := s.kube.CoreV1().Secrets(ns)
	secret, err := secrets.Get(ctx, s.name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		secret = &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      s.name,
				Namespace: ns,
				Labels: map[string]string{
					"app.kubernetes.io/managed-by":               "agent-manager",
					"ui.giantswarm.io/agent-skills-git-auth":     "true",
					"agent-platform.giantswarm.io/shared-skills": "true",
				},
				Annotations: map[string]string{SharedSecretRepositoriesAnnotation: repos},
			},
			Type: corev1.SecretTypeOpaque,
			Data: map[string][]byte{BootSecretKey: value},
		}
		if _, err := secrets.Create(ctx, secret, metav1.CreateOptions{FieldManager: "agent-manager"}); err != nil {
			return fmt.Errorf("create Secret %s/%s: %w", ns, s.name, err)
		}
		s.log.Info("shared skills Secret created", "secret", s.name, "namespace", ns, "expiresAt", expires)
		return nil
	}
	if err != nil {
		return fmt.Errorf("read Secret %s/%s: %w", ns, s.name, err)
	}
	if bytes.Equal(secret.Data[BootSecretKey], value) && secret.Annotations[SharedSecretRepositoriesAnnotation] == repos {
		return nil
	}
	if old := secret.Annotations[SharedSecretRepositoriesAnnotation]; old != repos {
		if previous := tokenOf(secret.Data[BootSecretKey]); previous != "" && !bytes.Equal(secret.Data[BootSecretKey], value) {
			if err := s.tokens.Revoke(ctx, previous); err != nil {
				s.log.Warn("revoking the shared skills token of the previous repositories failed; it expires within the hour", "secret", s.name, "namespace", ns, "repositories", old, "error", err)
			} else {
				s.log.Info("shared skills token of the previous repositories revoked", "secret", s.name, "namespace", ns, "repositories", old)
			}
		}
	}
	if secret.Data == nil {
		secret.Data = map[string][]byte{}
	}
	if secret.Annotations == nil {
		secret.Annotations = map[string]string{}
	}
	secret.Data[BootSecretKey] = value
	secret.Annotations[SharedSecretRepositoriesAnnotation] = repos
	if _, err := secrets.Update(ctx, secret, metav1.UpdateOptions{FieldManager: "agent-manager"}); err != nil {
		return fmt.Errorf("write Secret %s/%s: %w", ns, s.name, err)
	}
	s.log.Info("shared skills Secret refreshed", "secret", s.name, "namespace", ns, "expiresAt", expires)
	return nil
}

// tokenOf reads the token out of a Secret value, the base64 of
// x-access-token:<token>; empty when it is not that form.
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

// Status reports the Secrets' state.
func (s *SharedSecret) Status() BootSecretStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.status
	out.Namespaces = slices.Clone(s.status.Namespaces)
	return out
}
