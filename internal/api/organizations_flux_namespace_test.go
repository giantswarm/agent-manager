package api

import (
	"testing"

	"github.com/giantswarm/gitops-commit/target"
	"github.com/stretchr/testify/assert"

	"github.com/giantswarm/agent-manager/internal/agents"
	"github.com/giantswarm/agent-manager/internal/kube/kubetest"
)

// The organization tools hold agent-manager's ServiceAccount to the rule of
// the agent tools: with the organizations' Flux namespace configured
// (organizations.Config.FluxNamespace), it reads an organization's own
// Kustomization for a caller who may not only where the object's namespace
// label names that namespace. A model whose labels name the organization's
// Kustomization in another namespace is the caller's refused read, which the
// ServiceAccount does not repeat; mode apply refuses the delete it cannot
// confirm. Without the configured namespace the name label alone decides, and
// the ServiceAccount reads the Kustomization in the namespace the label
// names, where its right does not reach.
func TestTheServiceAccountReadsAnOrganizationsKustomizationOnlyInTheFluxNamespace(t *testing.T) {
	for _, tc := range []struct {
		name          string
		fluxNamespace string
		// saReads: the ServiceAccount reads the Kustomization.
		saReads bool
	}{
		{"configured", fluxNS, false},
		{"not configured: the name label alone decides", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			claude := model("claude", true)
			claude.SetLabels(map[string]string{agents.KustomizationNameLabel: orgNS, agents.KustomizationNamespaceLabel: "flux-system"})
			f := newOrgFixture(t, claude)
			refuseKustomizations(f.dyn)
			// The ServiceAccount's right covers the Flux namespace only.
			reader := kubetest.NewDynamicClient()
			refuseKustomizations(reader)
			f.cfg.FluxNamespace = tc.fluxNamespace
			f.withKustomizationReader(t, reader)

			text, isErr := f.call(t, ToolDeleteOrganizationObject, map[string]any{"organization": "payments", "kind": "model", "name": "claude", "mode": agents.ModeApply})
			fluxOutcome{"gitops_owned:", "cannot confirm"}.check(t, text, isErr)
			requireNothingWritten(t, f)
			reads := 0
			for _, action := range reader.Actions() {
				if action.GetResource() == target.KustomizationGVR {
					reads++
				}
			}
			if tc.saReads {
				assert.NotZero(t, reads, "the ServiceAccount reads the Kustomization in the namespace the label names")
			} else {
				assert.Zero(t, reads, "the ServiceAccount reads nothing")
			}
		})
	}
}
