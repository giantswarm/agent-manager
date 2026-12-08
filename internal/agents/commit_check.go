package agents

import (
	"bytes"
	"context"
	"errors"
	"io"

	"github.com/giantswarm/gitops-commit/dryrun"
	"github.com/giantswarm/gitops-commit/manifest"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
)

// dryRunAsCaller asks st's cluster whether it accepts from the caller what
// the merge of a write in mode commit changes there (planner.dryRun gives
// the objects of the files that the plan adds, updates or removes):
// gitops-commit's dryrun.Checker server-side applies every object of apply
// and deletes every object of remove, with dryRun=All and the caller's
// client. Removals are checked where loc's Kustomization prunes, and where
// loc has none read: an organization's content path that the caller may not
// read, whose Kustomization agent-platform-operator makes with prune, or a
// target that the caller names. Flux applies the merge with its own
// identity, so without this check it would make for the caller a change
// that RBAC or admission refuses them in mode apply. A refusal is forbidden
// and names each refused object.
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

// chartSourceObject is the OCIRepository name that hr's chartRef names, as
// the object that removing its file prunes.
func (s *Service) chartSourceObject(hr *unstructured.Unstructured, name string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(s.ociRepositoryGVR().GroupVersion().WithKind(kindOCIRepository))
	obj.SetNamespace(orDefault(chartRefOf(hr).Namespace, hr.GetNamespace()))
	obj.SetName(name)
	return obj
}

// fileObjects are the objects of every YAML document of a file, empty
// documents left out: what Flux applies of it.
func fileObjects(content []byte) ([]*unstructured.Unstructured, error) {
	dec := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(content), 4096)
	var objs []*unstructured.Unstructured
	for {
		obj := &unstructured.Unstructured{}
		err := dec.Decode(&obj.Object)
		if errors.Is(err, io.EOF) {
			return objs, nil
		}
		if err != nil {
			return nil, err
		}
		if len(obj.Object) > 0 {
			objs = append(objs, obj)
		}
	}
}
