package organizations

import (
	"context"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/giantswarm/agent-manager/internal/agents"
	"github.com/giantswarm/agent-manager/internal/kube"
)

var credentialKinds = []string{kubeKindModelConfig, kubeKindRemoteMCPServer, kubeKindEgressPolicy}

// CredentialReference is an object of an organization namespace that names
// a credential Secret.
type CredentialReference struct {
	ProjectID string `json:"projectID,omitempty"`
	Location  string `json:"location,omitempty"`
	// Kind is ModelConfig, RemoteMCPServer or EgressPolicy.
	Kind string `json:"kind"`
	Name string `json:"name"`
	// Key is the key of the Secret the object reads.
	Key string `json:"key"`
	// Provider is the provider a ModelConfig sends the value to.
	Provider string `json:"provider,omitempty"`
	// URL is where a RemoteMCPServer sends the value, a credential in the
	// URL shown as REDACTED.
	URL string `json:"url,omitempty"`
	// Origins are where an EgressPolicy sends the value.
	Origins []string `json:"origins,omitempty"`
	// FromGit: the Flux Kustomization that the object's labels name lists it
	// in its inventory, as a write decides it (fluxGate). False where the
	// labels are forged (that Kustomization does not list them) or absent.
	FromGit bool `json:"fromGit,omitempty"`
	// GitOpsUnconfirmed says why agent-manager cannot confirm the object's
	// labels either way: the Kustomization they name is gone, has recorded no
	// inventory yet, or no reader may read it, or the read failed. Flux may
	// apply the object, so mode apply refuses its credential and the
	// credential form offers mode commit. FromGit is false then.
	GitOpsUnconfirmed string `json:"gitOpsUnconfirmed,omitempty"`
}

// CredentialUse is every object of an organization namespace that names a
// credential Secret, as the caller can read them.
type CredentialUse struct {
	Namespace    string `json:"namespace"`
	Organization string `json:"organization"`
	// Public: Namespace is the organization's public namespace.
	Public     bool                  `json:"public,omitempty"`
	Secret     string                `json:"secret"`
	References []CredentialReference `json:"references"`
	// Mode is how a write for the object asked about lands, apply or
	// commit; empty when no object was named.
	Mode string `json:"mode,omitempty"`
}

// references reads, as the caller, every object of ns that names secret,
// and the live objects of the credential kinds by kind/name. A kind the
// caller may not list refuses the read: what is not read cannot be ruled
// out. gate, the request's gate in ns, says whether Flux applies each
// object that names secret (FromGit, GitOpsUnconfirmed).
func (s *Service) references(ctx context.Context, c kube.Client, gate fluxGate, ns, secret string) ([]CredentialReference, map[string]*unstructured.Unstructured, error) {
	refs := []CredentialReference{}
	live := map[string]*unstructured.Unstructured{}
	for _, kind := range credentialKinds {
		resource := ""
		for _, info := range kinds {
			if info.kubeKind == kind {
				resource = info.resource
			}
		}
		items, err := s.existing(ctx, c, ns, s.kagentGVR(resource), kind+"s")
		if err != nil {
			return nil, nil, err
		}
		for i := range items {
			u := &items[i]
			live[kind+"/"+u.GetName()] = u
			refs = append(refs, gate.referencesOf(ctx, kind, u, secret)...)
		}
	}
	return refs, live, nil
}

// referencesOf is referencesOf of u with whether Flux applies u from git
// (state): only for an object that names secret, so an object that does not
// costs no read.
func (g fluxGate) referencesOf(ctx context.Context, kind string, u *unstructured.Unstructured, secret string) []CredentialReference {
	refs := referencesOf(kind, u, secret)
	if len(refs) == 0 {
		return refs
	}
	flux := g.state(ctx, u)
	for i := range refs {
		refs[i].FromGit, refs[i].GitOpsUnconfirmed = flux.listed, flux.unconfirmed
	}
	return refs
}

// referencesOf lists where u, an object of kind, reads secret, without
// whether Flux applies it (fluxGate.referencesOf).
func referencesOf(kind string, u *unstructured.Unstructured, secret string) []CredentialReference {
	base := CredentialReference{Kind: kind, Name: u.GetName()}
	var out []CredentialReference
	switch kind {
	case kubeKindModelConfig:
		name, _, _ := unstructured.NestedString(u.Object, "spec", "apiKeySecret")
		key, _, _ := unstructured.NestedString(u.Object, "spec", "apiKeySecretKey")
		if name == secret {
			ref := base
			ref.Key = key
			ref.Provider, _, _ = unstructured.NestedString(u.Object, "spec", "provider")
			if block := vertexBlock(u); block != "" {
				ref.ProjectID, _, _ = unstructured.NestedString(u.Object, "spec", block, "projectID")
				ref.Location, _, _ = unstructured.NestedString(u.Object, "spec", block, "location")
			}
			out = append(out, ref)
		}
	case kubeKindRemoteMCPServer:
		raw, _, _ := unstructured.NestedString(u.Object, "spec", "url")
		for _, cc := range connectorCredentials(u) {
			if cc.Secret == secret && !slices.ContainsFunc(out, func(r CredentialReference) bool { return r.Key == cc.Key }) {
				ref := base
				ref.Key, ref.URL = cc.Key, redactURL(raw)
				out = append(out, ref)
			}
		}
	case kubeKindEgressPolicy:
		for _, d := range egressDestinations(u) {
			if d.CredentialSecret != secret {
				continue
			}
			i := slices.IndexFunc(out, func(r CredentialReference) bool { return r.Key == d.CredentialKey })
			if i < 0 {
				ref := base
				ref.Key = d.CredentialKey
				out = append(out, ref)
				i = len(out) - 1
			}
			if !slices.Contains(out[i].Origins, d.Origin) {
				out[i].Origins = append(out[i].Origins, d.Origin)
			}
		}
	}
	return out
}

// writesFor says whether the operation of result may write the credential
// Secret reference reads: a credential result writes it for every object that
// reads it, any other result only for its own object.
func writesFor(result ResourceResult, reference CredentialReference) bool {
	return result.Kind == KindCredential || (reference.Kind == kinds[result.Kind].kubeKind && reference.Name == result.Name)
}

// writeMode is the mode of a credential write for object: the one asked for,
// else commit where Flux applies the object from git, or may (fluxGate's
// mayApply: labels it cannot confirm), or where the object is not live (a
// commit-mode write not merged yet) and commit mode is configured, else
// apply. A credential Secret lives in its consumer's content path, so the
// consumer decides; the Secret itself is never read.
func (s *Service) writeMode(ctx context.Context, gate fluxGate, requested string, object *unstructured.Unstructured) (string, error) {
	if requested != "" {
		return s.mode(requested)
	}
	if s.cfg.Commit != nil && (object == nil || gate.mayApply(ctx, object)) {
		return agents.ModeCommit, nil
	}
	return agents.ModeApply, nil
}

func checkSecretName(secret string) error {
	if !strings.HasPrefix(secret, CredentialPrefix) {
		return invalidf("credential Secret %q must start with %s", secret, CredentialPrefix)
	}
	return segment("Secret", secret)
}

// CredentialReferences lists, as the caller, the objects of the
// organization that name secret, and for an
// EgressPolicy the origins it sends the value to: what the credential form
// shows before it accepts a value. kind and name, when given, are the
// object that asked; Mode then says how a write for it lands.
func (s *Service) CredentialReferences(ctx context.Context, organization string, space Space, secret, kind, name string) (*CredentialUse, error) {
	if err := checkSecretName(secret); err != nil {
		return nil, err
	}
	org, err := s.organization(ctx, organization, space)
	if err != nil {
		return nil, err
	}
	c, err := s.caller(ctx)
	if err != nil {
		return nil, err
	}
	// One gate for the references and the mode: one read of each
	// Kustomization, so fromGit and mode cannot disagree.
	gate := s.gateFor(c, org)
	refs, live, err := s.references(ctx, c, gate, org.Name, secret)
	if err != nil {
		return nil, err
	}
	out := &CredentialUse{Namespace: org.Name, Organization: org.Organization, Public: org.Public, Secret: secret, References: refs}
	if kind != "" && name != "" {
		if !slices.Contains(credentialKinds, kind) {
			return nil, invalidf("kind %q: %s", kind, strings.Join(credentialKinds, ", "))
		}
		if out.Mode, err = s.writeMode(ctx, gate, "", live[kind+"/"+name]); err != nil {
			return nil, err
		}
	}
	return out, nil
}
