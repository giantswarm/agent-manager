package agents

import (
	"context"
	"errors"
	"fmt"

	"github.com/giantswarm/gitops-commit/dryrun"
	"github.com/giantswarm/gitops-commit/manifest"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// dryRunAsCaller asks st's cluster whether it accepts from the caller what
// the merge of a write in mode commit changes there: gitops-commit's
// dryrun.Checker server-side applies every object of apply and, where loc's
// Kustomization prunes or loc has no Kustomization read (an organization's
// content path the caller may not read, whose Kustomization
// agent-platform-operator makes with prune, or a target the caller names),
// deletes every object of remove, with dryRun=All and the caller's client. Flux applies the merge with its own identity, so
// without this check it would make for the caller a change that RBAC or
// admission refuses them in mode apply. A refusal is forbidden and names
// each refused object.
//
// The objects are checked as their files hold them. A Kustomization that
// transforms them before apply (gitops-commit's Controller.Transforms) is
// configuration the caller cannot change: agent-platform-operator's sets
// spec.targetNamespace to the namespace the files already name, and the
// resolver finds a Kustomization only through objects of that namespace.
func dryRunAsCaller(ctx context.Context, st *site, loc commitLocation, apply, remove []*unstructured.Unstructured) error {
	change := manifest.Change{Apply: apply, Remove: remove, Prune: loc.prune || loc.kustomization == ""}
	err := dryrun.NewChecker(st.fluxClient.Dynamic(), st.fluxClient.Discovery(), FieldManager).Check(ctx, change)
	if errors.Is(err, dryrun.ErrRefused) {
		return forbiddenf("%v: commit mode opens the pull request only for a change the cluster accepts from you", err)
	}
	return err
}

// manifestObjects decodes the manifests that a write in mode commit puts
// into its files.
func manifestObjects(manifests ...string) ([]*unstructured.Unstructured, error) {
	objs := make([]*unstructured.Unstructured, 0, len(manifests))
	for _, m := range manifests {
		obj, err := decodeObject([]byte(m))
		if err != nil {
			return nil, fmt.Errorf("read the composed manifest: %w", err)
		}
		objs = append(objs, obj)
	}
	return objs, nil
}

// chartSourceObject is the OCIRepository name that hr's chartRef names, as
// the object that removing its file prunes.
func (s *Service) chartSourceObject(hr *unstructured.Unstructured, name string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(s.ociRepositoryGVR().GroupVersion().WithKind(kindOCIRepository))
	obj.SetNamespace(orDefault(chartRefOf(hr).Namespace, hr.GetNamespace()))
	obj.SetName(name)
	return obj
}
