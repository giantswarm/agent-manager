package organizations

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"

	"github.com/giantswarm/agent-manager/internal/agents"
)

// CredentialRequest is replace_organization_credential's arguments.
type CredentialRequest struct {
	// Organization is the organization's name; empty for an installation
	// model credential.
	Organization string
	// Public: the organization's public namespace, not its organization
	// namespace.
	Public bool
	Secret string
	Key    string
	DryRun bool
	// Mode is apply (default) or commit.
	Mode string
}

// ReplaceCredential prepares a new value for key of the credential Secret
// that objects of an organization namespace read, as the caller: the
// operation writes the Secret and none of the objects. The Secret is written
// whole and never read, so a Secret another object reads by a different key
// is refused: that key would be lost.
func (s *Service) ReplaceCredential(ctx context.Context, req CredentialRequest) (*ResourceResult, error) {
	org, err := s.modelNamespace(ctx, req.Organization, SpaceOf(req.Public))
	if err != nil {
		return nil, err
	}
	if err := modelCredentialRef(org, req.Secret, req.Key); err != nil {
		return nil, err
	}
	if err := writableModelCredential(org, req.Secret); err != nil {
		return nil, err
	}
	c, err := s.caller(ctx)
	if err != nil {
		return nil, err
	}
	// The caller reads first: one who may not gets forbidden, not the
	// organization's state.
	gate := s.gateFor(c, org)
	references, live, err := s.references(ctx, c, gate, org.Name, req.Secret)
	if err != nil {
		return nil, err
	}
	w, err := s.contentWriter(ctx, org, req.Mode)
	if err != nil {
		return nil, err
	}
	// One gate for the references and the writes: one read of each
	// Kustomization in the request.
	w.flux = gate
	var users []string
	for _, reference := range references {
		if org.Scope == scopePlatform && reference.Kind != kubeKindModelConfig {
			return nil, invalidf("installation credential operations support model credentials only")
		}
		if reference.Key == req.Key {
			users = append(users, reference.Kind+" "+reference.Name)
		}
	}
	if len(users) == 0 {
		return nil, fmt.Errorf("%w: nothing in %s uses key %s of credential Secret %s, so there is no credential to replace", agents.ErrNotFound, org.Name, req.Key, req.Secret)
	}
	for _, reference := range references {
		if reference.Key != req.Key {
			return nil, otherKey(reference, req.Secret, req.Key)
		}
		// The Secret lands where its consumers live: in git for objects Flux
		// applies, live for objects written live.
		if err := w.owned(ctx, live[reference.Kind+"/"+reference.Name], reference.Kind); err != nil {
			return nil, err
		}
	}
	exists, err := secretExists(ctx, c, org.Name, req.Secret)
	if err != nil {
		return nil, err
	}
	// A Secret that does not exist is missing, not replaced: the person
	// enters its first value.
	state := CredentialReplace
	if !exists {
		state = CredentialMissing
	}
	credential := Credential{Secret: req.Secret, Key: req.Key, State: state, exists: exists}
	for _, reference := range references {
		if isVertexModel(live[reference.Kind+"/"+reference.Name]) {
			credential.InputFormat = "google-service-account-json"
		}
	}
	credential.Next = s.next(credential, users...)
	res := &ResourceResult{Organization: org.Organization, Namespace: org.Name, Public: org.Public, Kind: KindCredential, Name: req.Secret, DryRun: req.DryRun, RequestedBy: agents.RequestedBy(ctx), Credentials: []Credential{credential}}
	if err := s.landResource(ctx, w, nil, res, "credential-"+req.Secret, "chore(organizations): replace credential "+req.Secret); err != nil {
		return nil, err
	}
	return res, nil
}

// sameConsumers says whether two lists name the same objects reading the same
// keys and sending the value to the same places. Where an object comes from
// (FromGit) is left out: the ownership checks judge it.
func sameConsumers(a, b []CredentialReference) bool {
	normal := func(references []CredentialReference) []CredentialReference {
		out := make([]CredentialReference, 0, len(references))
		for _, reference := range references {
			reference.FromGit, reference.GitOpsUnconfirmed = false, ""
			reference.Origins = slices.Clone(reference.Origins)
			slices.Sort(reference.Origins)
			if len(reference.Origins) == 0 {
				reference.Origins = nil
			}
			out = append(out, reference)
		}
		slices.SortFunc(out, func(x, y CredentialReference) int {
			return cmp.Or(cmp.Compare(x.Kind, y.Kind), cmp.Compare(x.Name, y.Name), cmp.Compare(x.Key, y.Key))
		})
		return out
	}
	return reflect.DeepEqual(normal(a), normal(b))
}

// ErrCredentialConsumersChanged answers the save of a replacement whose
// consumers, or where they send the value, are no longer the ones it was
// prepared for and its confirmation shows, live or in git: the person starts
// the replacement again. It names no object: the confirmation already
// showed them.
var ErrCredentialConsumersChanged = errors.New("the objects that use this credential, or where they send it, changed since the replacement was prepared; prepare it again")

// consumersDiffer marks a refusal because the consumers of a replacement
// differ from the prepared ones, keeping its text. At the preparation the
// refusal says which; a save answers ErrCredentialConsumersChanged instead
// (credentialSaveError).
type consumersDiffer struct{ err error }

func (e consumersDiffer) Error() string { return e.err.Error() }
func (e consumersDiffer) Unwrap() error { return e.err }

// errConsumersChanged refuses a save whose consumers differ from the ones the
// replacement was prepared for: the person confirmed other destinations.
func errConsumersChanged(ns, secret string) error {
	return consumersDiffer{fmt.Errorf("%w: the objects in %s that use Secret %s, or where they send its value, changed since the preparation; prepare it again", agents.ErrConflict, ns, secret)}
}

// otherKey refuses a write of Secret holding only key that would drop the
// key reference reads. It is marked as consumers that differ, so a save (where
// such a reference can only be a consumer added since) answers
// ErrCredentialConsumersChanged; the preparation answers its text.
func otherKey(reference CredentialReference, secret, key string) error {
	return consumersDiffer{fmt.Errorf("%w: %s %s reads key %s of Secret %s, which a write of key %s would drop: the Secret is written whole, holding that one key", agents.ErrConflict, reference.Kind, reference.Name, reference.Key, secret, key)}
}

// operationReferences lists, as the caller, every object of the operation's
// namespace that names one of its credential Secrets, each planned write in
// place of the live object it changes. A replacement lists the consumers it
// was prepared for: the save requires exactly those live, so the person
// confirms where the value goes, whatever changes in between.
func (s *Service) operationReferences(ctx context.Context, operation *credentialOperation) ([]CredentialReference, error) {
	if operation.Result.Kind == KindCredential {
		references := slices.Clone(operation.Consumers)
		slices.SortStableFunc(references, func(a, b CredentialReference) int {
			return cmp.Or(cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.Name, b.Name), cmp.Compare(a.Key, b.Key))
		})
		return references, nil
	}
	c, err := s.caller(ctx)
	if err != nil {
		return nil, err
	}
	planned := map[string]bool{}
	for _, write := range operation.Writes {
		planned[write.Kind+"/"+write.Name] = true
	}
	gate := s.gateFor(c, operation.Namespace)
	references := []CredentialReference{}
	for _, credential := range operation.Credentials {
		live, _, err := s.references(ctx, c, gate, operation.Namespace.Name, credential.Secret)
		if err != nil {
			return nil, err
		}
		for _, reference := range live {
			if !planned[reference.Kind+"/"+reference.Name] {
				references = append(references, reference)
			}
		}
		for _, write := range operation.Writes {
			references = append(references, gate.referencesOf(ctx, write.Kind, unstructuredOf(write.Object), credential.Secret)...)
		}
	}
	slices.SortStableFunc(references, func(a, b CredentialReference) int {
		return cmp.Or(cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.Name, b.Name), cmp.Compare(a.Key, b.Key))
	})
	return references, nil
}
