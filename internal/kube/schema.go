package kube

import (
	"context"
	"encoding/json"
	"fmt"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/openapi"
)

// openAPINode is the part of an OpenAPI v3 schema ServedSchemaHas walks.
type openAPINode struct {
	Properties map[string]openAPINode `json:"properties"`
	GVK        []struct {
		Group   string `json:"group"`
		Version string `json:"version"`
		Kind    string `json:"kind"`
	} `json:"x-kubernetes-group-version-kind"`
}

// ServedSchemaHas reports whether the schema the apiserver serves for gvk has
// the property at path (spec, template, inline), read from the OpenAPI v3
// document it publishes for gvk's group version (client: the discovery
// client's OpenAPIV3). Every authenticated identity may read that document
// (system:discovery), so no RBAC is needed.
func ServedSchemaHas(ctx context.Context, client openapi.ClientWithContext, gvk schema.GroupVersionKind, path ...string) (bool, error) {
	gv := gvk.GroupVersion().String()
	paths, err := client.PathsWithContext(ctx)
	if err != nil {
		return false, fmt.Errorf("read the apiserver's OpenAPI v3 paths: %w", err)
	}
	p, ok := paths["apis/"+gv]
	if !ok {
		return false, fmt.Errorf("the apiserver publishes no OpenAPI v3 schema for %s", gv)
	}
	raw, err := p.SchemaWithContext(ctx, runtime.ContentTypeJSON)
	if err != nil {
		return false, fmt.Errorf("read the OpenAPI v3 schema of %s: %w", gv, err)
	}
	var doc struct {
		Components struct {
			Schemas map[string]openAPINode `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return false, fmt.Errorf("decode the OpenAPI v3 schema of %s: %w", gv, err)
	}
	for _, node := range doc.Components.Schemas {
		if !servesKind(node, gvk) {
			continue
		}
		for _, name := range path {
			next, ok := node.Properties[name]
			if !ok {
				return false, nil
			}
			node = next
		}
		return true, nil
	}
	return false, fmt.Errorf("the OpenAPI v3 schema of %s has no %s", gv, gvk.Kind)
}

func servesKind(node openAPINode, gvk schema.GroupVersionKind) bool {
	for _, g := range node.GVK {
		if g.Group == gvk.Group && g.Version == gvk.Version && g.Kind == gvk.Kind {
			return true
		}
	}
	return false
}
