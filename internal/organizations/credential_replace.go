package organizations

import (
	"context"
	"fmt"
	"slices"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/giantswarm/agent-manager/internal/agents"
	"github.com/giantswarm/agent-manager/internal/kube"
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

// ReplaceCredential opens, as the caller, the credential-api operation in
// which a person enters a new value of the credential Secret that objects of
// a namespace read: credential-api writes the Secret, every key its objects
// read, and none of the objects. The page lists every object that uses it.
func (s *Service) ReplaceCredential(ctx context.Context, req CredentialRequest) (*ResourceResult, error) {
	if s.cfg.CredentialAPI == nil {
		return s.replaceCredentialForm(ctx, req)
	}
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
	// A new key for an installation model changes what the model sends, as
	// a new credentialSecret on it would: update.
	if err := s.requireInstallationModel(ctx, c, org, opUpdate, ""); err != nil {
		return nil, err
	}
	// The caller reads first: one who may not gets forbidden, not the
	// organization's state.
	live, err := s.unwrittenObjects(ctx, c, org.Name, nil)
	if err != nil {
		return nil, err
	}
	if err := s.refuseConnectorCredential(ctx, c, org.Name, req.Secret); err != nil {
		return nil, err
	}
	w, err := s.contentWriter(ctx, org, req.Mode)
	if err != nil {
		return nil, err
	}
	w.flux = s.gateFor(c, org)
	if err := w.refuseLiveSenders(ctx, live, req.Secret); err != nil {
		return nil, err
	}
	objects, err := s.consumers(ctx, c, w, nil, live)
	if err != nil {
		return nil, err
	}
	used := false
	for _, object := range objects {
		uses := usesOf([]*unstructured.Unstructured{object}, req.Secret)
		if len(uses) == 0 {
			continue
		}
		if org.Scope == scopePlatform && object.GetKind() != kubeKindModelConfig {
			return nil, invalidf("installation credential operations support model credentials only")
		}
		used = used || slices.Contains(uses[0].keys, req.Key)
		if w.mode != agents.ModeCommit {
			// A live replace of what Flux applies would be undone by it.
			if err := w.owned(ctx, object, object.GetKind()); err != nil {
				return nil, err
			}
		}
	}
	if !used {
		return nil, fmt.Errorf("%w: nothing in %s uses key %s of credential Secret %s, so there is no credential to replace", agents.ErrNotFound, org.Name, req.Key, req.Secret)
	}
	exists, err := s.secretExists(ctx, c, org.Name, req.Secret)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, fmt.Errorf("%w: credential Secret %s does not exist in %s, so it cannot be replaced: set the objects that name it again without credentialSecret, and they get a new credential", agents.ErrNotFound, req.Secret, org.Name)
	}
	credential := Credential{Secret: req.Secret, Key: req.Key, State: CredentialReplace, exists: true}
	res := &ResourceResult{Organization: org.Organization, Namespace: org.Name, Public: org.Public, Kind: KindCredential, Name: req.Secret, DryRun: req.DryRun, RequestedBy: agents.RequestedBy(ctx), Credentials: []Credential{credential}}
	if err := s.landResource(ctx, w, nil, res, "credential-"+req.Secret, "chore(organizations): replace credential "+req.Secret); err != nil {
		return nil, err
	}
	return res, nil
}

// refuseConnectorCredential refuses replacing secret where a connector of ns
// sends it (errConnectorCredential).
func (s *Service) refuseConnectorCredential(ctx context.Context, c kube.Client, ns, secret string) error {
	connectors, err := s.existing(ctx, c, ns, s.kagentGVR(kinds[KindConnector].resource), kubeKindRemoteMCPServer+"s")
	if err != nil {
		return err
	}
	for i := range connectors {
		if slices.ContainsFunc(connectorCredentials(&connectors[i]), func(credential ConnectorCredential) bool { return credential.Secret == secret }) {
			return errConnectorCredential
		}
	}
	return nil
}
