package agents

import (
	"context"
	"errors"
	"fmt"

	"github.com/giantswarm/gitops-commit/dryrun"
	"github.com/giantswarm/gitops-commit/manifest"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// checkAsCaller asks the cluster of st whether it accepts from the caller
// what a write in mode commit lands there (gitops-commit's dryrun.Checker,
// DryRunAll, the caller's clients of st's Flux namespace): every object of
// apply is server-side applied, and every object of remove deleted where
// loc's Kustomization prunes, so RBAC and admission decide as for the same
// writes in mode apply. Flux applies the merge with its own identity; the
// check keeps it from doing for the caller what Kubernetes would refuse
// them. It runs before the pull request, and on a dry run. A refusal is
// forbidden and names each refused object.
func checkAsCaller(ctx context.Context, st *site, loc commitLocation, apply, remove []*unstructured.Unstructured) error {
	change := manifest.Change{Apply: apply, Remove: remove, Prune: loc.prune}
	err := dryrun.NewChecker(st.fluxClient.Dynamic(), st.fluxClient.Discovery(), FieldManager).Check(ctx, change)
	if errors.Is(err, dryrun.ErrRefused) {
		return forbiddenf("%v: commit mode opens the pull request only for a change the cluster accepts from you", err)
	}
	return err
}

// manifestObject is a manifest of a write's answer as the object its file
// holds.
func manifestObject(manifest string) (*unstructured.Unstructured, error) {
	obj, err := decodeObject([]byte(manifest))
	if err != nil {
		return nil, fmt.Errorf("read the composed manifest: %w", err)
	}
	return obj, nil
}
