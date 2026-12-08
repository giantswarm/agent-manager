package agents

import (
	"context"
	"sync"

	"github.com/giantswarm/gitops-commit/target/flux"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

// fluxReads is a client of one request (a site) that reads each Flux
// Kustomization and each GitRepository at most once: the first answer of a
// GET, the object or the error, is the answer of every later GET of it in the
// request. Every agent of an answer, and a write with its answer, then share
// one read of the Kustomization that their Flux labels name (ownership,
// gitOpsRefusal, ownerLocation) and of its GitRepository, also where the read
// is refused. Every other call goes to the client unchanged. The objects it
// returns are shared: their readers do not change them.
type fluxReads struct {
	dynamic.Interface
	mu   sync.Mutex
	gets map[fluxReadKey]fluxRead
}

type fluxReadKey struct {
	gvr             schema.GroupVersionResource
	namespace, name string
}

type fluxRead struct {
	obj *unstructured.Unstructured
	err error
}

// NewFluxReads is client with fluxReads, nil for none: the client of one
// request, also for the packages that hold their own objects to ResolveFlux
// (the organization tools).
func NewFluxReads(client dynamic.Interface) dynamic.Interface {
	if client == nil {
		return nil
	}
	return &fluxReads{Interface: client, gets: map[fluxReadKey]fluxRead{}}
}

// Resource implements dynamic.Interface.
func (r *fluxReads) Resource(gvr schema.GroupVersionResource) dynamic.NamespaceableResourceInterface {
	resource := r.Interface.Resource(gvr)
	if gvr != flux.KustomizationGVR && gvr != flux.GitRepositoryGVR {
		return resource
	}
	return fluxReadsResource{NamespaceableResourceInterface: resource, reads: r, gvr: gvr}
}

type fluxReadsResource struct {
	dynamic.NamespaceableResourceInterface
	reads *fluxReads
	gvr   schema.GroupVersionResource
}

func (r fluxReadsResource) Namespace(namespace string) dynamic.ResourceInterface {
	return fluxReadsNamespace{ResourceInterface: r.NamespaceableResourceInterface.Namespace(namespace), reads: r.reads, key: fluxReadKey{gvr: r.gvr, namespace: namespace}}
}

type fluxReadsNamespace struct {
	dynamic.ResourceInterface
	reads *fluxReads
	key   fluxReadKey
}

// Get is the request's first answer for the object. A GET of a subresource
// or of a resource version goes to the client. A GitRepository read that
// fails is a sourceReadError.
func (r fluxReadsNamespace) Get(ctx context.Context, name string, opts metav1.GetOptions, subresources ...string) (*unstructured.Unstructured, error) {
	if len(subresources) > 0 || opts.ResourceVersion != "" {
		return r.ResourceInterface.Get(ctx, name, opts, subresources...)
	}
	key := r.key
	key.name = name
	r.reads.mu.Lock()
	defer r.reads.mu.Unlock()
	if read, ok := r.reads.gets[key]; ok {
		return read.obj, read.err
	}
	obj, err := r.ResourceInterface.Get(ctx, name, opts)
	if err != nil && key.gvr == flux.GitRepositoryGVR {
		err = sourceReadError{err}
	}
	r.reads.gets[key] = fluxRead{obj: obj, err: err}
	return obj, err
}

// sourceReadError is a failed read of a Kustomization's GitRepository, the
// error as the client answered it (errors.As and the apierrors checks reach
// it). gitops-commit's resolver reads the GitRepository only once the
// Kustomization's inventory listed the object (fluxOwner.listed).
type sourceReadError struct{ error }

func (e sourceReadError) Unwrap() error { return e.error }
