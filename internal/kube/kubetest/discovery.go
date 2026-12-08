package kubetest

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kubefake "k8s.io/client-go/kubernetes/fake"
)

// ServeFluxAPIs makes typed's discovery serve the Flux APIs of the objects
// that a write in mode commit lands, which gitops-commit's dryrun.Checker
// maps: HelmReleases, OCIRepositories and GitRepositories.
func ServeFluxAPIs(typed *kubefake.Clientset) {
	namespaced := func(name, kind string) metav1.APIResource {
		return metav1.APIResource{Name: name, Kind: kind, Namespaced: true, Verbs: metav1.Verbs{"get", "list", "create", "update", "patch", "delete"}}
	}
	typed.Resources = append(typed.Resources,
		&metav1.APIResourceList{GroupVersion: "helm.toolkit.fluxcd.io/v2", APIResources: []metav1.APIResource{namespaced("helmreleases", "HelmRelease")}},
		&metav1.APIResourceList{GroupVersion: "source.toolkit.fluxcd.io/v1", APIResources: []metav1.APIResource{namespaced("ocirepositories", "OCIRepository"), namespaced("gitrepositories", "GitRepository")}},
	)
}
