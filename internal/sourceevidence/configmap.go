package sourceevidence

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/util/retry"
)

// Labels and data keys of an evidence ConfigMap.
const (
	LabelManagedBy      = "app.kubernetes.io/managed-by"
	labelParameter      = "evidence.agent-manager.giantswarm.io/parameter"
	LabelEvidence       = "evidence.agent-manager.giantswarm.io/sources"
	LabelAgentNamespace = "evidence.agent-manager.giantswarm.io/agent-namespace"
	EvidenceKey         = "evidence.json"
	AdmissionKey        = "admission.json"
	namePrefix          = "source-evidence-"
)

// ErrExpired means validation must be repeated before publication.
var ErrExpired = errors.New("source proposal expired before publication")

// ErrSuperseded is a Put of a proposal older than the stored one.
var ErrSuperseded = errors.New("a newer proposal of the agent is already recorded")

// ConfigMapStore keeps one evidence record per intended agent in a ConfigMap
// of the protected grants namespace.
type ConfigMapStore struct {
	maps       typedcorev1.ConfigMapInterface
	parameters typedcorev1.ConfigMapInterface
	// mu guards next, the list continuation where the next cleanup pass
	// resumes; empty starts from the beginning.
	mu   sync.Mutex
	next string
}

// NewConfigMapStore is the store over the ConfigMaps of one namespace.
func NewConfigMapStore(maps typedcorev1.ConfigMapInterface) *ConfigMapStore {
	return &ConfigMapStore{maps: maps}
}

// Name is the ConfigMap holding an agent's evidence. The agent may not exist
// yet, so it is named by its namespace and name rather than a UID.
func Name(agent Agent) string {
	sum := sha256.Sum256([]byte(agent.Key()))
	return namePrefix + hex.EncodeToString(sum[:])[:40]
}

func labelValue(v string) string {
	if len(v) <= 63 {
		return v
	}
	sum := sha256.Sum256([]byte(v))
	return "h-" + hex.EncodeToString(sum[:])[:40]
}

// Put stores e and its admission projection, replacing (superseding) any
// earlier proposal of the same agent.
func (s *ConfigMapStore) Put(ctx context.Context, e Evidence) error {
	if len(e.Sources) > maxSources {
		return fmt.Errorf("source evidence of %s has more than %d sources", e.Agent.Key(), maxSources)
	}
	var proposal map[string]string
	if s.parameters != nil {
		var err error
		proposal, err = Proposal(e)
		if err != nil {
			return err
		}
		if e.Expired(time.Now()) {
			return ErrExpired
		}
	}
	data, err := json.Marshal(e)
	if err != nil {
		return fmt.Errorf("encode source evidence: %w", err)
	}
	projection, err := json.Marshal(Projection(e))
	if err != nil {
		return fmt.Errorf("encode source admission: %w", err)
	}
	if len(data)+len(projection) > maxRecordBytes {
		return fmt.Errorf("source evidence of %s exceeds %d bytes", e.Agent.Key(), maxRecordBytes)
	}
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: Name(e.Agent), Labels: map[string]string{
			LabelManagedBy:      "agent-manager",
			LabelEvidence:       "v1",
			LabelAgentNamespace: labelValue(e.Agent.Namespace),
		}},
		Data: map[string]string{EvidenceKey: string(data), AdmissionKey: string(projection)},
	}
	// Keep a durable cleanup marker even if publication is disabled later.
	if proposal != nil {
		cm.Labels[labelParameter] = "v2"
	}
	// A competing first write (AlreadyExists) is retried like a conflict: the
	// next attempt reads it and applies the supersession rule.
	retriable := func(err error) bool { return apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err) }
	var saved *corev1.ConfigMap
	err = retry.OnError(retry.DefaultRetry, retriable, func() error {
		current, err := s.maps.Get(ctx, cm.Name, metav1.GetOptions{})
		switch {
		case apierrors.IsNotFound(err):
			cm.ResourceVersion = ""
			saved, err = s.maps.Create(ctx, cm, metav1.CreateOptions{})
		case err == nil:
			// A proposal validated later is never replaced by an earlier one
			// stored late; the resource version makes the check atomic.
			if stored, decodeErr := decode(current); decodeErr == nil && (stored.ValidatedAt.After(e.ValidatedAt) || (stored.ValidatedAt.Equal(e.ValidatedAt) && stored.Digest != e.Digest)) {
				return ErrSuperseded
			}
			if current.Labels[labelParameter] == "v2" {
				cm.Labels[labelParameter] = "v2"
			}
			cm.ResourceVersion = current.ResourceVersion
			saved, err = s.maps.Update(ctx, cm, metav1.UpdateOptions{})
		}
		if err != nil {
			return fmt.Errorf("write source evidence of %s: %w", e.Agent.Key(), err)
		}
		return nil
	})
	if err != nil || proposal == nil {
		return err
	}
	return s.syncParameter(ctx, saved, proposal)
}

// Get reads an agent's evidence; ok is false when there is none, or when the
// stored record fails its checks (it then holds nothing).
func (s *ConfigMapStore) Get(ctx context.Context, agent Agent) (Evidence, bool, error) {
	cm, err := s.maps.Get(ctx, Name(agent), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return Evidence{}, false, nil
	}
	if err != nil {
		return Evidence{}, false, fmt.Errorf("read source evidence of %s: %w", agent.Key(), err)
	}
	e, err := decode(cm)
	if err != nil || e.Agent != agent {
		return Evidence{}, false, nil
	}
	return e, true, nil
}

// decode reads a record and checks its version, its name and its digest.
func decode(cm *corev1.ConfigMap) (Evidence, error) {
	var e Evidence
	if err := json.Unmarshal([]byte(cm.Data[EvidenceKey]), &e); err != nil {
		return Evidence{}, fmt.Errorf("source evidence %s is unreadable: %w", cm.Name, err)
	}
	switch {
	case e.APIVersion != APIVersion || e.Kind != Kind:
		return Evidence{}, fmt.Errorf("source evidence %s is %s %s", cm.Name, e.APIVersion, e.Kind)
	case cm.Name != Name(e.Agent) || cm.Labels[LabelEvidence] != "v1" || cm.Labels[LabelAgentNamespace] != labelValue(e.Agent.Namespace):
		return Evidence{}, fmt.Errorf("source evidence %s does not name agent %s", cm.Name, e.Agent.Key())
	case e.Digest != digest(e):
		return Evidence{}, fmt.Errorf("source evidence %s does not match its digest", cm.Name)
	}
	return e, nil
}

// Cleanup bounds: each pass reads at most CleanupPages pages of CleanupLimit
// records, one right after another while their continuation is fresh, and
// makes at most CleanupLimit delete attempts; one pass every CleanupInterval.
// The next pass resumes after the last page read. Once the API server has
// expired that continuation, it resumes with the replacement the API server
// offers, or from the start without one.
//
// A pass that stops before the end of the list is followed by the next one
// after CleanupResumeInterval, well within the API server's continuation
// lifetime (about five minutes), so a walk of the whole list continues where
// it stopped rather than starting over, however many fresh records precede
// the expired ones.
const (
	CleanupLimit          = 100
	CleanupPages          = 10
	CleanupInterval       = 10 * time.Minute
	CleanupResumeInterval = 30 * time.Second
)

// Run removes expired and unreadable records until ctx ends.
func (s *ConfigMapStore) Run(ctx context.Context, log *slog.Logger) {
	for {
		if _, err := s.Cleanup(ctx, time.Now(), CleanupLimit); err != nil && ctx.Err() == nil && log != nil {
			log.Warn("source evidence cleanup failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(s.nextPass()):
		}
	}
}

// nextPass is the wait before the next cleanup pass: short while a walk of
// the list is under way, so its continuation stays valid.
func (s *ConfigMapStore) nextPass() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.next != "" {
		return CleanupResumeInterval
	}
	return CleanupInterval
}

// Cleanup deletes records that are expired at now or fail their checks:
// abandoned, expired and unreadable proposals. It reads at most CleanupPages
// pages of limit records, resuming after the last page of the previous pass,
// and makes at most limit delete attempts. It answers how many it deleted.
func (s *ConfigMapStore) Cleanup(ctx context.Context, now time.Time, limit int) (int, error) {
	if limit <= 0 {
		return 0, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sel := labels.Set{LabelEvidence: "v1"}.AsSelector().String()
	var failures error
	deleted, attempts := 0, 0
	for page := 0; page < CleanupPages && attempts < limit; page++ {
		at := s.next
		list, err := s.maps.List(ctx, metav1.ListOptions{LabelSelector: sel, Limit: int64(limit), Continue: s.next})
		if apierrors.IsResourceExpired(err) {
			// The continuation is too old. The API server's answer carries
			// one for the rest of the list (inconsistent, which cleanup
			// tolerates: each delete holds its record's resource version);
			// without it, start over.
			at = replacementContinue(err)
			list, err = s.maps.List(ctx, metav1.ListOptions{LabelSelector: sel, Limit: int64(limit), Continue: at})
		}
		if err != nil {
			return deleted, fmt.Errorf("list source evidence: %w", err)
		}
		s.next = list.Continue
		items := list.Items
		if len(items) > limit {
			// A server that ignores the limit is still read no further.
			items = items[:limit]
			s.next = ""
		}
		for i := range items {
			if attempts >= limit {
				// The next pass reads this page again for the rest of it.
				s.next = at
				break
			}
			cm := &items[i]
			if e, err := decode(cm); err == nil && !e.Expired(now) {
				continue
			}
			if s.parameters == nil && cm.Labels[labelParameter] == "v2" {
				// Discard expired evidence but retain the name for a later enabled
				// sweep. An already empty marker must not consume the mutation budget.
				if len(cm.Data) > 0 {
					attempts++
					cm.Data = nil
					if _, err := s.maps.Update(ctx, cm, metav1.UpdateOptions{}); err != nil && !apierrors.IsConflict(err) && !apierrors.IsNotFound(err) {
						failures = errors.Join(failures, fmt.Errorf("retain source cleanup marker: %w", err))
					}
				}
				continue
			}
			attempts++
			if s.parameters != nil {
				if err := s.syncParameter(ctx, cm, nil); err != nil {
					if errors.Is(err, ErrSuperseded) || apierrors.IsNotFound(err) {
						continue
					}
					failures = errors.Join(failures, fmt.Errorf("expire source proposal: %w", err))
					continue
				}
			}
			version := cm.ResourceVersion
			err := s.maps.Delete(ctx, cm.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{ResourceVersion: &version}})
			switch {
			case err == nil:
				deleted++
			case apierrors.IsNotFound(err), apierrors.IsConflict(err):
				// Gone, or superseded by a newer proposal since the list.
			default:
				return deleted, fmt.Errorf("delete source evidence %s: %w", cm.Name, err)
			}
		}
		if s.next == "" {
			break
		}
	}
	return deleted, failures
}

// replacementContinue is the continuation an expired list answer offers for
// the remainder of the list, or "" when it offers none.
func replacementContinue(err error) string {
	var status apierrors.APIStatus
	if errors.As(err, &status) {
		return status.Status().Continue
	}
	return ""
}
