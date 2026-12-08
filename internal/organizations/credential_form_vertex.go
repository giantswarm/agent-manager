package organizations

import (
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// validateGoogleCredential checks a service-account key for a Vertex model
// on project. A key of another project is accepted: a central project's
// service account may hold Vertex AI access in the model's project. The
// returned note names the two projects so the person can check that access.
func validateGoogleCredential(raw, project string) (string, error) {
	var key struct {
		Type        string `json:"type"`
		ProjectID   string `json:"project_id"`
		ClientEmail string `json:"client_email"`
		PrivateKey  string `json:"private_key"`
		TokenURI    string `json:"token_uri"`
	}
	if len(raw) > 64*1024 || json.Unmarshal([]byte(raw), &key) != nil || key.Type != "service_account" || key.ProjectID == "" || key.ClientEmail == "" {
		return "", invalidf("upload a Google service-account JSON key")
	}
	if key.TokenURI != "" {
		endpoint, err := url.Parse(key.TokenURI)
		if err != nil || endpoint.Scheme != "https" || endpoint.Host != "oauth2.googleapis.com" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" || endpoint.Path != "/token" {
			return "", invalidf("Google credentials must use https://oauth2.googleapis.com/token")
		}
	}
	block, rest := pem.Decode([]byte(key.PrivateKey))
	if block == nil || len(strings.TrimSpace(string(rest))) > 0 || block.Type != "PRIVATE KEY" {
		return "", invalidf("Google credentials require a valid RSA private key")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return "", invalidf("Google credentials require a valid RSA private key")
	}
	privateKey, ok := parsed.(*rsa.PrivateKey)
	if !ok || privateKey.Validate() != nil {
		return "", invalidf("Google credentials require a valid RSA private key")
	}
	if key.ProjectID != project {
		return fmt.Sprintf("the key's service account belongs to project %s and the model calls Vertex AI in project %s: it needs Vertex AI access in %s", key.ProjectID, project, project), nil
	}
	return "", nil
}

func validateCredentialModels(operation *credentialOperation, live map[string]*unstructured.Unstructured, credential operationCredential, value string) ([]string, error) {
	models := maps.Clone(live)
	for _, planned := range operation.Writes {
		models[planned.Kind+"/"+planned.Name] = unstructuredOf(planned.Object)
	}
	var notes []string
	for _, model := range models {
		if model.GetKind() != kubeKindModelConfig || !isVertexModel(model) {
			continue
		}
		secret, _, _ := unstructured.NestedString(model.Object, "spec", "apiKeySecret")
		key, _, _ := unstructured.NestedString(model.Object, "spec", "apiKeySecretKey")
		if secret != credential.Secret || key != credential.Key {
			continue
		}
		project, _, _ := unstructured.NestedString(model.Object, "spec", vertexBlock(model), "projectID")
		note, err := validateGoogleCredential(value, project)
		if err != nil {
			return nil, err
		}
		if note != "" && !slices.Contains(notes, note) {
			notes = append(notes, note)
		}
	}
	slices.Sort(notes)
	return notes, nil
}
