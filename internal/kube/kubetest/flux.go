package kubetest

import (
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Kustomization is the Flux Kustomization namespace/name, which builds the
// root of the GitRepository flux in its namespace, with an inventory
// (status.inventory) that lists each of listed as kustomize-controller
// records it: none listed is an inventory with no entry.
func Kustomization(namespace, name string, listed ...*unstructured.Unstructured) *unstructured.Unstructured {
	entries := make([]any, 0, len(listed))
	for _, obj := range listed {
		entries = append(entries, map[string]any{"id": InventoryID(obj), "v": obj.GroupVersionKind().Version})
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kustomize.toolkit.fluxcd.io/v1", "kind": "Kustomization",
		"metadata": map[string]any{"name": name, "namespace": namespace},
		"spec":     map[string]any{"path": "./", "prune": true, "sourceRef": map[string]any{"kind": "GitRepository", "name": "flux"}},
		"status":   map[string]any{"inventory": map[string]any{"entries": entries}},
	}}
}

// InventoryID is obj's entry in a Kustomization's inventory: its namespace,
// name, API group and kind, joined by underscores (fluxcd/cli-utils
// ObjMetadata). A colon in an RBAC name, which Flux writes as "__", is not
// transcoded here.
func InventoryID(obj *unstructured.Unstructured) string {
	gvk := obj.GroupVersionKind()
	return strings.Join([]string{obj.GetNamespace(), obj.GetName(), gvk.Group, gvk.Kind}, "_")
}
