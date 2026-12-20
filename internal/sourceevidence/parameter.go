package sourceevidence

import (
	"context"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/util/retry"
)

const parameterVersion = "evidence.agent-manager.giantswarm.io/v2"

// ParameterName is independent of the lifetime of a proposal or release.
func ParameterName(agent Agent) string {
	return parameterFor(Name(agent))
}

func parameterFor(name string) string {
	return "source-admission-" + strings.TrimPrefix(name, namePrefix)
}

// WithParameters enables proposal publication. Configure only at startup,
// with a separate, platform-protected parameter namespace.
func (s *ConfigMapStore) WithParameters(parameters typedcorev1.ConfigMapInterface) *ConfigMapStore {
	s.parameters = parameters
	return s
}

// Proposal returns only the fields needed to compare a candidate. No field
// in the active slot can be derived from a successful preflight.
func Proposal(e Evidence) (map[string]string, error) {
	org := e.Organization
	if e.State != StateProposed || e.APIVersion != APIVersion || e.Kind != Kind || e.Digest != digest(e) ||
		org.UID == "" || org.Name == "" || org.Namespace == "" || org.Namespace != e.Agent.Namespace || e.Agent.Name == "" ||
		e.Target == nil || e.Target.Release.Name == "" || e.Target.Release.Namespace == "" ||
		len(e.Target.Order) > maxSources || !e.ExpiresAt.Equal(e.ValidatedAt.Add(ProposalTTL)) {
		return nil, fmt.Errorf("incomplete source proposal for %s", e.Agent.Key())
	}
	data := map[string]string{
		"version": parameterVersion, "organization": org.Name, "organizationUID": org.UID,
		"namespace": org.Namespace, "agent": e.Agent.Name,
		"proposed.release": e.Target.Release.Name, "proposed.releaseNamespace": e.Target.Release.Namespace,
		"proposed.id": e.Digest, "proposed.state": "validated", "proposed.operation": e.Operation, "proposed.mode": e.Mode,
		"proposed.validatedAt": e.ValidatedAt.Format(time.RFC3339Nano), "proposed.expiresAt": e.ExpiresAt.Format(time.RFC3339Nano),
	}
	counts := map[string]int{}
	seen := map[int]bool{}
	for _, idx := range e.Target.Order {
		if idx < 0 || idx >= len(e.Sources) {
			return nil, fmt.Errorf("invalid source index %d", idx)
		}
		seen[idx] = true
		src := e.Sources[idx]
		if src.Kind != KindSkill && src.Kind != KindPlugin {
			return nil, fmt.Errorf("unknown source kind %q", src.Kind)
		}
		prefix := "proposed." + src.Kind + "." + strconv.Itoa(counts[src.Kind]) + "."
		counts[src.Kind]++
		fields := map[string]string{"name": src.Name, "path": src.Path, "repository": src.Repository, "commit": src.Commit, "oci": src.OCI, "credentialRef": src.CredentialRef, "access": src.Access}
		if src.CredentialRef != "" {
			fields["credentialKey"] = "token"
		}
		if b := src.Bucket; b != nil {
			fields["endpoint"], fields["region"], fields["bucket"], fields["key"], fields["versionId"] = b.Endpoint, b.Region, b.Bucket, b.Key, b.VersionID
		}
		for k, v := range fields {
			if v != "" {
				data[prefix+k] = v
			}
		}
		if src.Kind == KindPlugin {
			data[prefix+"skills"] = strconv.Itoa(len(src.Skills))
			for i, name := range src.Skills {
				data[prefix+"skill."+strconv.Itoa(i)] = name
			}
		}
	}
	if len(seen) != len(e.Sources) {
		return nil, fmt.Errorf("incomplete source order")
	}
	data["proposed.skills"] = strconv.Itoa(counts[KindSkill])
	data["proposed.plugins"] = strconv.Itoa(counts[KindPlugin])
	return data, nil
}

// syncParameter replaces only proposed.*. Read the private record AFTER
// the parameter on every attempt so a delayed publisher or cleaner cannot
// overwrite a newer publication, even across manager restarts.
func (s *ConfigMapStore) syncParameter(ctx context.Context, record *corev1.ConfigMap, proposal map[string]string) error {
	name := parameterFor(record.Name)
	return retry.OnError(retry.DefaultRetry, func(err error) bool { return apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err) }, func() error {
		cm, err := s.parameters.Get(ctx, name, metav1.GetOptions{})
		create := apierrors.IsNotFound(err)
		if create {
			if proposal == nil {
				return nil
			}
			cm = &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name}, Data: map[string]string{}}
		} else if err != nil {
			return err
		} else if cm.Data["version"] != parameterVersion {
			return fmt.Errorf("unknown admission parameter version for %s", name)
		}
		current, err := s.maps.Get(ctx, record.Name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if current.ResourceVersion != record.ResourceVersion || current.UID != record.UID || current.Data[EvidenceKey] != record.Data[EvidenceKey] {
			return ErrSuperseded
		}
		maps.DeleteFunc(cm.Data, func(k, _ string) bool { return strings.HasPrefix(k, "proposed.") })
		if proposal == nil {
			if !hasActive(cm.Data) {
				version := cm.ResourceVersion
				return s.parameters.Delete(ctx, name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{ResourceVersion: &version}})
			}
		} else {
			for k, v := range proposal {
				if !strings.HasPrefix(k, "proposed.") && !create && cm.Data[k] != v {
					return fmt.Errorf("admission parameter identity mismatch for %s", name)
				}
			}
			maps.Copy(cm.Data, proposal)
		}
		if create {
			_, err = s.parameters.Create(ctx, cm, metav1.CreateOptions{})
		} else {
			_, err = s.parameters.Update(ctx, cm, metav1.UpdateOptions{})
		}
		return err
	})
}

func hasActive(data map[string]string) bool {
	for key := range data {
		if strings.HasPrefix(key, "active.") {
			return true
		}
	}
	return false
}
