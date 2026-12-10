package organizations

import (
	"context"
	"fmt"
	"path"
	"regexp"
	"strings"

	"github.com/giantswarm/gitops-commit/layout"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/giantswarm/agent-manager/internal/agents"
	"github.com/giantswarm/agent-manager/internal/kube"
)

// modelNamespace is where a model tool acts: the organization's namespace
// of space, or without an organization the installation's own namespace.
// Public names an organization's public namespace, so it needs the
// organization: it never falls back to the installation's models. A tool
// asks requireInstallationModel for the verb of its write before it reads
// more than the namespace's ModelConfigs, writes or opens a credential
// operation there.
func (s *Service) modelNamespace(ctx context.Context, organization string, space Space) (Namespace, error) {
	if organization != "" {
		return s.organization(ctx, organization, space)
	}
	if space == Public {
		return Namespace{}, errPublicNeedsOrganization()
	}
	return s.platformTarget()
}

// errPublicNeedsOrganization refuses public: true without organization: the
// public namespace is an organization's.
func errPublicNeedsOrganization() error {
	return invalidf("public needs organization: public: true names the public namespace of the organization the organization argument names; nothing was read")
}

// platformTarget is the installation's own namespace for installation
// models: agent-manager's default namespace.
func (s *Service) platformTarget() (Namespace, error) {
	if s.cfg.PlatformNamespace == "" {
		return Namespace{}, invalidf("organization (the name of its Organization) is required: this installation serves no installation models")
	}
	if s.cfg.CredentialAPI == nil && !CredentialUIURLServesInstallations(s.cfg.CredentialUIURL) {
		return Namespace{}, fmt.Errorf("%w: installation model management requires a credential UI URL with a {namespace} expression and no {organization}", agents.ErrUnsupported)
	}
	return Namespace{Name: s.cfg.PlatformNamespace, Scope: scopePlatform}, nil
}

// requireInstallationModel refuses verb on an installation model unless the
// caller may verb ModelConfigs in target, asked as the caller with a
// SelfSubjectAccessReview: the installation namespace's own RBAC decides,
// whatever role grants the verb (a cluster-admin's, the platform team's
// agent-platform:admin in the Platform public namespace). name narrows the
// review to one ModelConfig; a create has none. An organization's namespace
// needs no review here. The writes stay the caller's, dry run first, so the
// API server still answers each of them.
func (s *Service) requireInstallationModel(ctx context.Context, c kube.Client, target Namespace, verb, name string) error {
	if target.Scope != scopePlatform {
		return nil
	}
	gvr := s.kagentGVR(kinds[KindModel].resource)
	return requireAccess(ctx, c, wayInstallation(target.Name), access{namespace: target.Name, verb: verb, group: gvr.Group, resource: gvr.Resource, name: name})
}

func modelCredentialRef(target Namespace, secret, key string) error {
	if target.Scope != scopePlatform {
		return credentialRef(secret, key)
	}
	if len(validation.IsDNS1123Subdomain(secret)) > 0 || len(validation.IsConfigMapKey(key)) > 0 {
		return invalidf("model credential requires a valid Secret name and key")
	}
	return nil
}

// writableModelCredential refuses a credential write to an installation
// Secret agent-manager does not own. The write replaces the Secret whole and
// never reads it, so another reader of the Secret (a Pod, a Helm release, a
// key under another name) would lose its keys or get them back from Helm.
// Owned Secrets carry CredentialPrefix; any other Secret is only referenced,
// and its value is replaced where it is managed.
func writableModelCredential(target Namespace, secret string) error {
	if target.Scope != scopePlatform || strings.HasPrefix(secret, CredentialPrefix) {
		return nil
	}
	return invalidf("agent-manager writes only %s* Secrets in the installation namespace: replace the value of Secret %s where it is managed", CredentialPrefix, secret)
}

// credentialDirectory is the directory of target's objects in commit mode:
// the organization's content path, the public path for its public namespace,
// or the installation models' directory.
func (c *orgCommit) credentialDirectory(target Namespace) (layout.Directory, error) {
	if target.Public {
		return c.cfg.publicPath(target.Organization), nil
	}
	if target.Scope != scopePlatform {
		return c.contentDir(target.Organization), nil
	}
	configured := c.cfg.PlatformModelsPath
	if configured == "" || path.IsAbs(configured) || path.Clean(configured) != configured || configured == "." || configured == ".." || strings.HasPrefix(configured, "../") {
		return layout.Directory{}, fmt.Errorf("%w: installation commit mode requires a trusted platform-models-path", agents.ErrUnsupported)
	}
	if within(c.cfg.ContentPrefix, configured) || within(configured, c.cfg.ContentPrefix) {
		return layout.Directory{}, invalidf("installation model directory and organization content prefix must not contain each other")
	}
	location := c.cfg.Objects
	location.Directory = path.Dir(configured)
	return layout.Directory{Location: location, Name: path.Base(configured)}, nil
}

// kagent builds the Vertex host from location and the request path from
// projectID, so both are held to Google's formats; the same patterns are in
// the Agent Platform chart's ModelConfig admission.
var (
	vertexLocation  = regexp.MustCompile(`^(global|us|eu|[a-z]+-[a-z]+[0-9]+)$`)
	googleProjectID = regexp.MustCompile(`^[a-z][a-z0-9-]{4,28}[a-z0-9]$`)
)

func vertexBlock(model *unstructured.Unstructured) string {
	if model == nil {
		return ""
	}
	provider, _, _ := unstructured.NestedString(model.Object, "spec", "provider")
	switch provider {
	case "AnthropicVertexAI":
		return "anthropicVertexAI"
	case "GeminiVertexAI":
		return "geminiVertexAI"
	}
	return ""
}

func isVertexModel(model *unstructured.Unstructured) bool { return vertexBlock(model) != "" }

func modelCredentialKey(model *unstructured.Unstructured) string {
	if isVertexModel(model) {
		return "GOOGLE_APPLICATION_CREDENTIALS"
	}
	return defaultModelKey
}

func configureModel(model *unstructured.Unstructured, request ModelRequest) error {
	provider, _, _ := unstructured.NestedString(model.Object, "spec", "provider")
	if block := vertexBlock(model); block != "" {
		if request.ProjectID != "" {
			_ = unstructured.SetNestedField(model.Object, request.ProjectID, "spec", block, "projectID")
		}
		if request.Location != "" {
			_ = unstructured.SetNestedField(model.Object, request.Location, "spec", block, "location")
		}
		project, _, _ := unstructured.NestedString(model.Object, "spec", block, "projectID")
		location, _, _ := unstructured.NestedString(model.Object, "spec", block, "location")
		if !vertexLocation.MatchString(location) {
			return invalidf("Vertex AI requires a location: global, us, eu or a Google region such as europe-west1")
		}
		if !googleProjectID.MatchString(project) {
			return invalidf("Vertex AI requires a Google project ID: 6 to 30 lowercase letters, digits or hyphens, starting with a letter")
		}
	} else if request.ProjectID != "" || request.Location != "" {
		return invalidf("projectID and location apply only to Vertex AI models")
	}
	if request.Endpoint != nil {
		if *request.Endpoint != "" {
			if err := refuseCredentialInURL(*request.Endpoint); err != nil {
				return err
			}
		}
		block, field := "", "baseUrl"
		switch provider {
		case "OpenAI":
			block = "openAI"
		case "Anthropic":
			block = "anthropic"
		case "Ollama":
			block, field = "ollama", "host"
		default:
			if *request.Endpoint != "" {
				return invalidf("endpoint is not supported for this provider")
			}
		}
		if block != "" {
			if *request.Endpoint == "" {
				unstructured.RemoveNestedField(model.Object, "spec", block, field)
			} else {
				_ = unstructured.SetNestedField(model.Object, *request.Endpoint, "spec", block, field)
			}
		}
	}
	if request.InsecureSkipTLSVerify != nil {
		_ = unstructured.SetNestedField(model.Object, *request.InsecureSkipTLSVerify, "spec", "tls", "disableVerify")
	}
	return nil
}
