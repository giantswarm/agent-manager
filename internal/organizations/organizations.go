// Package organizations holds agent-manager's organization tools: the
// Organizations (security.giantswarm.io) with the Agent Platform enabled
// (create, change, delete, read) for an organizations-admin, and inside an organization
// namespace the members, models, connectors and egress policies for the
// organization's admins, plus the New agent picker's read path (epic
// giantswarm/giantswarm#38891, slice giantswarm/agent-manager#291).
//
// Every call acts as the signed-in person: the caller's own client writes,
// after a server-side dry run as the caller, so the API server's RBAC,
// schemas, CEL rules and admission policies answer, never a copy of them
// here. The privileged work (namespaces, `bind` of the operator's roles,
// erasure) is agent-platform-operator's. Only the picker reads with
// agent-manager's ServiceAccount, and only the namespaces' labels, and a
// write reads an organization's own Flux Kustomization with it where the
// person may not (fluxGate); what a person may do in one is asked as the
// person.
//
// No tool takes or returns a secret value: models, connectors and egress
// policies name their credential Secret by reference, and a missing or
// replaced credential is answered with the link of a credential-api
// operation, where the person enters it.
package organizations

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/giantswarm/credential-api/client"
	orgv1alpha1 "github.com/giantswarm/organization-operator/api/v1alpha1"
	authorizationv1 "k8s.io/api/authorization/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	"k8s.io/client-go/dynamic"

	toolkitk8s "github.com/giantswarm/mcp-toolkit/k8s"

	"github.com/giantswarm/agent-manager/internal/agents"
	"github.com/giantswarm/agent-manager/internal/kagent"
	"github.com/giantswarm/agent-manager/internal/kube"
)

// The roles the tools name: the ones agent-platform's connectivity chart
// renders (giantswarm/agent-platform#1270).
const (
	fieldMetadata  = "metadata"
	fieldNamespace = "namespace"
	scopePlatform  = "platform"
	// RoleOrganizationsAdmin creates, changes and deletes Organizations, and
	// binds members in their namespaces.
	RoleOrganizationsAdmin = "agent-platform:organizations-admin"
	// RoleAdmin, RoleEditor and RoleUser are an organization's members, by
	// RoleBinding in its namespace: RoleAdmin from the Organization's
	// spec.admins, which agent-platform-operator binds; the others written by
	// the member tools.
	RoleAdmin  = "agent-platform:admin"
	RoleEditor = agents.RoleEditor
	RoleUser   = "agent-platform:user"
	// PruneAnnotation is Flux's prune marker, the one delete intent of an
	// Organization with the Agent Platform: an admission policy refuses
	// deleting one that does not carry it as PruneEnabled.
	PruneAnnotation = "kustomize.toolkit.fluxcd.io/prune"
	PruneEnabled    = "enabled"
	// CredentialPrefix starts the name of every credential Secret of an
	// organization: what credential-api writes for agent-manager.
	CredentialPrefix = "tenant-credential-" // #nosec G101 -- a name prefix, not a credential
)

// GVR is the Organization resource, cluster-scoped.
var GVR = orgv1alpha1.GroupVersion.WithResource("organizations")

var rbacGVR = schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "rolebindings"}

// Config is what the tools need besides the caller's client.
type Config struct {
	PlatformNamespace string
	// CredentialAPI opens the operations in which a person enters a
	// credential; nil: a write that needs one is refused.
	CredentialAPI *client.Client
	// Namespaces finds the organization namespaces with the ServiceAccount.
	Namespaces *Namespaces
	// KagentAPIVersion is the api.kagent.dev version of the ModelConfigs,
	// RemoteMCPServers, EgressPolicies and Agents.
	KagentAPIVersion string
	// HelmReleaseAPIVersion is the helm.toolkit.fluxcd.io version the delete
	// preview counts HelmReleases in, and whose create list_organizations
	// asks for permissions.createAgents.
	HelmReleaseAPIVersion string
	// Commit is where mode commit writes; nil: only mode apply.
	Commit *CommitConfig
	// Sessions lists the sessions of the organization's Agents for the
	// erase preview, as the caller; nil: the preview says they could not
	// be listed.
	Sessions SessionLister
	// KustomizationReader is agent-manager's own ServiceAccount client on
	// the installation, as the agent tools' (agents.Config). Where the caller
	// may not read an organization's own Flux Kustomization, a write of an
	// object of its namespaces, and what an answer reports of one, read it
	// with this client, so that its inventory decides whether Flux applies the
	// object (fluxGate). So do the Organization tools for the Kustomization
	// that an Organization's labels name, the installation's, in FluxNamespace
	// only (organizationGate). Nil, or a read refused as well: the labels that
	// name that Kustomization count unconfirmed.
	KustomizationReader dynamic.Interface
	// FluxNamespace is the namespace where agent-platform-operator keeps the
	// organizations' own Kustomizations, as the agent tools'
	// (agents.Config.OrganizationsFluxNamespace): KustomizationReader reads
	// one only where the object's labels name it in this namespace. Empty:
	// the name label alone decides, and KustomizationReader reads no
	// Kustomization of an Organization, whose name the tools do not know.
	FluxNamespace string
}

// SessionLister lists an Agent's sessions in the agent runtime as the
// caller (kagent.Client).
type SessionLister interface {
	ListSessions(ctx context.Context, token string, agent kagent.Ref, allCreators bool, pageToken string) (*kagent.SessionPage, error)
}

// Service is the organization tools.
type Service struct {
	kube kube.Provider
	cfg  Config
	log  *slog.Logger
}

// New builds the tools on the caller's client provider.
func New(k kube.Provider, cfg Config, log *slog.Logger) *Service {
	if cfg.PlatformNamespace == "" && cfg.Namespaces != nil {
		cfg.PlatformNamespace = cfg.Namespaces.platform
	}
	if log == nil {
		log = slog.Default()
	}
	if cfg.KagentAPIVersion == "" {
		cfg.KagentAPIVersion = agents.DefaultKagentAPIVersion
	}
	if cfg.HelmReleaseAPIVersion == "" {
		cfg.HelmReleaseAPIVersion = agents.DefaultHelmReleaseAPIVersion
	}
	return &Service{kube: k, cfg: cfg, log: log}
}

// OrganizationToolsEnabled reports whether organization discovery and management are configured.
func (s *Service) OrganizationToolsEnabled() bool { return s.cfg.Namespaces != nil }

func (s *Service) kagentGVR(resource string) schema.GroupVersionResource {
	return schema.GroupVersionResource{Group: agents.KagentAPIGroup, Version: s.cfg.KagentAPIVersion, Resource: resource}
}

// caller is the signed-in person's client.
func (s *Service) caller(ctx context.Context) (kube.Client, error) {
	c, err := s.kube.Client(ctx)
	if err != nil {
		if errors.Is(err, kube.ErrNoCallerToken) {
			return nil, fmt.Errorf("%w: the request carries no identity token to act with: %v", agents.ErrUnauthenticated, err)
		}
		return nil, fmt.Errorf("kubernetes client: %w", err)
	}
	return c, nil
}

// ---- refusals -----------------------------------------------------------------

// wayOrganizationsAdmin names who can give the caller an organizations-admin's
// rights. An Organization is cluster-scoped, so only a ClusterRoleBinding
// grants them.
func wayOrganizationsAdmin() string {
	return fmt.Sprintf("this needs the ClusterRole %s, bound to you cluster-wide; a cluster-admin binds it", RoleOrganizationsAdmin)
}

// wayOrganizationAdmin names who can make the caller an admin of the
// organization in ns.
func wayOrganizationAdmin(ns string) string {
	return fmt.Sprintf("this needs %s in organization namespace %s: an organizations-admin (%s) adds you to the Organization's spec.admins (update_organization)", RoleAdmin, ns, RoleOrganizationsAdmin)
}

// wayInstallation names what gives the caller a right on the installation's
// models in ns, agent-manager's default namespace: that namespace's RBAC,
// whatever role grants it.
func wayInstallation(ns string) string {
	return fmt.Sprintf("installation models in namespace %s need this right from a RoleBinding there or a ClusterRoleBinding; for an organization's model, pass organization", ns)
}

// wayIn is the way out of a refusal in ns: wayInstallation in the
// installation's own namespace, wayOrganizationAdmin in any other.
func (s *Service) wayIn(ns string) string {
	if ns != "" && ns == s.cfg.PlatformNamespace {
		return wayInstallation(ns)
	}
	return wayOrganizationAdmin(ns)
}

// kubeErr maps an API server error onto the domain sentinels; a refusal by
// RBAC or admission names way, the way out.
func kubeErr(err error, what, way string) error {
	switch {
	case err == nil:
		return nil
	case apierrors.IsNotFound(err):
		return fmt.Errorf("%w: %s", agents.ErrNotFound, what)
	case apierrors.IsForbidden(err):
		if way == "" {
			return fmt.Errorf("%w: %s: %w", agents.ErrForbidden, what, err)
		}
		return fmt.Errorf("%w: %s: %w; %s", agents.ErrForbidden, what, err, way)
	case apierrors.IsUnauthorized(err):
		return fmt.Errorf("%w: %s: %w", agents.ErrUnauthenticated, what, err)
	case apierrors.IsAlreadyExists(err), apierrors.IsConflict(err):
		return fmt.Errorf("%w: %s: %w", agents.ErrConflict, what, err)
	case apierrors.IsInvalid(err), apierrors.IsBadRequest(err):
		return fmt.Errorf("%w: %s: %w", agents.ErrInvalid, what, err)
	}
	return fmt.Errorf("%s: %w", what, err)
}

func invalidf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", agents.ErrInvalid, fmt.Sprintf(format, args...))
}

// access is one SelfSubjectAccessReview the caller must pass.
type access struct {
	namespace, verb, group, resource, name string
}

func (a access) String() string {
	r := a.resource
	if a.group != "" {
		r += "." + a.group
	}
	if a.name != "" {
		r += "/" + a.name
	}
	if a.namespace == "" {
		return fmt.Sprintf("%s %s cluster-wide", a.verb, r)
	}
	return fmt.Sprintf("%s %s in %s", a.verb, r, a.namespace)
}

// requireAccess asks a SelfSubjectAccessReview as the caller for each access and
// refuses, naming way, at the first one RBAC denies.
func requireAccess(ctx context.Context, c kube.Client, way string, checks ...access) error {
	for _, a := range checks {
		allowed, err := reviewAccess(ctx, c, a)
		if err != nil {
			return err
		}
		if !allowed {
			return fmt.Errorf("%w: you may not %s; %s", agents.ErrForbidden, a.String(), way)
		}
	}
	return nil
}

// reviewAccess asks one SelfSubjectAccessReview as the caller. An empty
// namespace asks for the right in every namespace, which only a
// ClusterRoleBinding gives.
func reviewAccess(ctx context.Context, c kube.Client, a access) (bool, error) {
	allowed, err := decide(ctx, c, authorizationv1.ResourceAttributes{Namespace: a.namespace, Verb: a.verb, Group: a.group, Resource: a.resource, Name: a.name})
	if err != nil {
		return false, kubeErr(err, "access review for "+a.String(), "")
	}
	return allowed, nil
}

// callerAuthorizer decides as the identity c authenticates as, through
// mcp-toolkit's SelfSubjectAccessReview authorizer.
func callerAuthorizer(c kube.Client) authorizer.UnconditionalAuthorizer {
	return (&toolkitk8s.Clients{Clientset: c.Typed()}).Authorizer()
}

// decide reports whether the caller may make the request attributes name, as
// toolkitk8s.RequireAllowed decides it: a refusal is false, a failed review
// an error that keeps the API server's.
func decide(ctx context.Context, c kube.Client, attributes authorizationv1.ResourceAttributes) (bool, error) {
	err := toolkitk8s.RequireAllowed(ctx, callerAuthorizer(c), authorizer.AttributesRecord{
		Namespace: attributes.Namespace, Verb: attributes.Verb, APIGroup: attributes.Group, Resource: attributes.Resource, Name: attributes.Name, ResourceRequest: true,
	})
	switch {
	case err == nil:
		return true, nil
	case apierrors.IsForbidden(err):
		return false, nil
	default:
		return false, err
	}
}

var dryRunAll = []string{metav1.DryRunAll}

// errTokenRefused answers a caller whose token the API server refuses (401)
// before the caller has shown access to any organization namespace: it
// names none of them, nor carries the API server's message about one.
var errTokenRefused = fmt.Errorf("%w: the API server refused your token (401): sign in again", agents.ErrUnauthenticated)

// write is one object write a tool makes: dry-run first, all of them, then
// applied in order.
type write struct {
	gvr    schema.GroupVersionResource
	kind   string // the object's kind, which names its file in commit mode
	op     string // create, update or delete
	obj    map[string]any
	ns     string
	name   string
	what   string
	reason string // the way out of a refusal
	// precondition, on a delete, deletes the object only while it is the
	// one that was read.
	precondition *metav1.Preconditions
}

const (
	opCreate = "create"
	opUpdate = "update"
	opDelete = "delete"
)

// apply dry-runs every write as the caller, then, unless dryRun, applies them
// in order: nothing is written when any dry run is refused.
func apply(ctx context.Context, dyn dynamic.Interface, writes []write, dryRun bool) error {
	for _, w := range writes {
		if _, err := do(ctx, dyn, w, dryRunAll); err != nil {
			return err
		}
	}
	if dryRun {
		return nil
	}
	for _, w := range writes {
		if _, err := do(ctx, dyn, w, nil); err != nil {
			return err
		}
	}
	return nil
}

// do sends one write as the caller. A create and an update ask for strict
// field validation: the API server refuses a field the object's schema does
// not have (spec.openAI.promptCaching on a ModelConfig, say) with a bad
// request that names it, where it would otherwise drop it in silence and the
// object would run without it.
func do(ctx context.Context, dyn dynamic.Interface, w write, dryRun []string) (*unstructured.Unstructured, error) {
	res := dyn.Resource(w.gvr).Namespace(w.ns)
	var err error
	var object *unstructured.Unstructured
	switch w.op {
	case opCreate:
		object, err = res.Create(ctx, unstructuredOf(w.obj), metav1.CreateOptions{FieldManager: agents.FieldManager, DryRun: dryRun, FieldValidation: metav1.FieldValidationStrict})
	case opUpdate:
		object, err = res.Update(ctx, unstructuredOf(w.obj), metav1.UpdateOptions{FieldManager: agents.FieldManager, DryRun: dryRun, FieldValidation: metav1.FieldValidationStrict})
	case opDelete:
		err = res.Delete(ctx, w.name, metav1.DeleteOptions{DryRun: dryRun, Preconditions: w.precondition})
	}
	what := w.op + " " + w.what
	if dryRun != nil {
		what = "dry run of " + what
	}
	if w.op == opCreate && apierrors.IsAlreadyExists(err) && isResourceKind(w.kind) {
		// A model, connector or egress policy made since the read: the
		// create refuses it, marked so a create-only call and a save say so.
		return object, nameTaken{kubeErr(err, what, w.reason)}
	}
	return object, kubeErr(err, what, w.reason)
}
