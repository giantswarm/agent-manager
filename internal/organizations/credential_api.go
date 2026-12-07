package organizations

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/giantswarm/credential-api/client"
	"github.com/giantswarm/credential-api/destinations"
	"github.com/giantswarm/gitops-commit/layout"
	"github.com/giantswarm/gitops-commit/sopsenc"
	"github.com/giantswarm/mcp-oauth/providers"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/giantswarm/agent-manager/internal/agents"
	"github.com/giantswarm/agent-manager/internal/idtoken"
	"github.com/giantswarm/agent-manager/internal/kube"
)

// destinationListFile is the destination list's file in a content path. Its
// name holds neither "secret" nor "credential", which would make it a secret
// file (sopsenc.IsSecretFile) that is encrypted.
const destinationListFile = "destinations.yaml"

var configMapGVR = schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}

// errNoCredentialAPI refuses a write that needs a person to enter or allow a
// credential on an installation without credential-api.
var errNoCredentialAPI = fmt.Errorf("%w: no credential-api is configured, so no credential can be entered or allowed here; nothing was written", agents.ErrUnsupported)

// errConnectorCredential refuses entering or allowing a connector's
// credential: neither credential-api nor the destination admission policy
// knows RemoteMCPServer. giantswarm/giantswarm#39284 moves connectors to
// MCPServer, which both know.
var errConnectorCredential = fmt.Errorf("%w: a connector's credential cannot be entered or allowed yet; nothing was written", agents.ErrUnsupported)

// credentialStep is what a person does on credential-api's page before the
// objects that send a credential are written, named after credential-api's
// verbs.
type credentialStep int

const (
	stepNone credentialStep = iota
	// stepCreate: enter a new credential, which credential-api names
	// (client.VerbCreate).
	stepCreate
	// stepUpdate: enter a new value of an existing credential
	// (client.VerbUpdate with fields).
	stepUpdate
	// stepAddDestinations: add destinations to an existing credential's entry
	// (client.VerbUpdate without fields).
	stepAddDestinations
)

// verb is the Kubernetes verb credential-api reviews for step on the Secret.
func (step credentialStep) verb() string {
	if step == stepCreate {
		return client.VerbCreate
	}
	return client.VerbUpdate
}

// newCredentialStem is the name a new credential of an object of kind starts
// with; credential-api appends a dash and five random characters.
func newCredentialStem(kind, name string) string {
	return CredentialPrefix + strings.ToLower(kind) + "-" + name
}

type credentialRequestKey struct{}

type credentialRequest struct{ tool, arguments, clientID string }

// ContextWithCredentialRequest binds the credential operations a tool call
// opens to its tool, its nonsecret arguments and the authenticated client,
// so that the repeated call finds the same operations.
func ContextWithCredentialRequest(ctx context.Context, tool, arguments, clientID string) context.Context {
	return context.WithValue(ctx, credentialRequestKey{}, credentialRequest{tool: tool, arguments: arguments, clientID: clientID})
}

// credentialRequestID is the request ID of the operation for secret that the
// call in ctx opens: the same for a repeated call of the same person and
// client with the same arguments.
func credentialRequestID(ctx context.Context, person *providers.UserInfo, secret string) (string, error) {
	request, bound := ctx.Value(credentialRequestKey{}).(credentialRequest)
	if !bound || request.clientID == "" {
		return "", fmt.Errorf("%w: a credential operation needs an authenticated client", agents.ErrUnauthenticated)
	}
	raw, err := json.Marshal([]string{person.Issuer, person.ID, request.clientID, request.tool, request.arguments, secret})
	if err != nil {
		return "", invalidf("credential request arguments are invalid")
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:24]), nil
}

// credentialOwner is the person who enters a credential: the caller's
// provider account, across access-token and forwarded-ID-token
// authentication. A delegated caller has none.
func credentialOwner(ctx context.Context) *providers.UserInfo {
	person := agents.User(ctx)
	if person == nil || person.IsOBO() {
		return nil
	}
	token, present := idtoken.FromContext(ctx)
	if !present {
		return person
	}
	claims := idtoken.ClaimsOf(token)
	if claims.Issuer == "" || claims.Subject == "" || claims.Subject != person.ID || claims.Actor ||
		(claims.Issuer != person.Issuer && !person.IsOAuth()) {
		return nil
	}
	owner := *person
	owner.Issuer = claims.Issuer
	return &owner
}

// secretRef is where a ModelConfig or an EgressPolicy names a credential
// Secret: fields[nameField] is the Secret's name, fields[keyField] the key
// it reads.
type secretRef struct {
	fields              map[string]any
	nameField, keyField string
}

func (r secretRef) names(secret string) bool { return r.fields[r.nameField] == secret }

func (r secretRef) key() string {
	key, _ := r.fields[r.keyField].(string)
	return key
}

func (r secretRef) rename(to string) { r.fields[r.nameField] = to }

// secretRefs are the credential Secret references of object, in place: a
// rename changes object.
func secretRefs(object map[string]any) []secretRef {
	spec, _ := object["spec"].(map[string]any)
	if spec == nil {
		return nil
	}
	switch object["kind"] {
	case kubeKindModelConfig:
		return []secretRef{{fields: spec, nameField: "apiKeySecret", keyField: "apiKeySecretKey"}}
	case kubeKindEgressPolicy:
		var refs []secretRef
		rules, _ := spec["destinations"].([]any)
		for _, rule := range rules {
			fields, _ := rule.(map[string]any)
			authentication, _ := fields["authentication"].(map[string]any)
			if ref, _ := authentication["secretKeyRef"].(map[string]any); ref != nil {
				refs = append(refs, secretRef{fields: ref, nameField: "name", keyField: "key"})
			}
		}
		return refs
	}
	return nil
}

// renameSecret makes every object of writes, and its admitted form, name to
// where it names from.
func renameSecret(writes []write, admitted []*unstructured.Unstructured, from, to string) {
	objects := make([]map[string]any, 0, len(writes)+len(admitted))
	for _, planned := range writes {
		objects = append(objects, planned.obj)
	}
	for _, object := range admitted {
		objects = append(objects, object.Object)
	}
	for _, object := range objects {
		for _, ref := range secretRefs(object) {
			if ref.names(from) {
				ref.rename(to)
			}
		}
	}
}

// credentialUse is an object that sends a credential: the consumer
// credential-api's page shows and the keys the person enters.
type credentialUse struct {
	consumer client.Consumer
	keys     []string
	// keyFile: a Vertex AI model, which reads a Google service account key
	// file.
	keyFile bool
}

// usesOf are the objects among objects that send secret.
func usesOf(objects []*unstructured.Unstructured, secret string) []credentialUse {
	var uses []credentialUse
	for _, object := range objects {
		var keys []string
		for _, ref := range secretRefs(object.Object) {
			if ref.names(secret) && !slices.Contains(keys, ref.key()) {
				keys = append(keys, ref.key())
			}
		}
		if len(keys) == 0 {
			continue
		}
		var sent []string
		for _, reference := range destinations.References(object.Object) {
			if reference.Secret == secret {
				sent = append(sent, reference.Destination)
			}
		}
		uses = append(uses, credentialUse{
			consumer: client.Consumer{Kind: object.GetKind(), Name: object.GetName(), Destinations: sent},
			keys:     keys,
			keyFile:  isVertexModel(object),
		})
	}
	return uses
}

func destinationsOf(uses []credentialUse) []string {
	var sent []string
	for _, use := range uses {
		sent = append(sent, use.consumer.Destinations...)
	}
	return sent
}

// destinationList reads ns's destination list as the caller: nil where ns
// has none.
func destinationList(ctx context.Context, c kube.Client, ns string) (destinations.List, error) {
	object, err := c.Dynamic().Resource(configMapGVR).Namespace(ns).Get(ctx, destinations.ConfigMapName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, kubeErr(err, "read ConfigMap "+ns+"/"+destinations.ConfigMapName, wayOrganizationAdmin(ns))
	}
	data, _, _ := unstructured.NestedStringMap(object.Object, "data")
	return listOf(data), nil
}

// committedList is the destination list a commit-mode write starts from: the
// list file in the content path where git carries one, else the live list.
func (w *contentWriter) committedList(ctx context.Context, live destinations.List) (destinations.List, error) {
	file, err := w.commit.read(ctx, w.listFile())
	if err != nil {
		return nil, err
	}
	switch {
	case file != nil:
		data, _, _ := unstructured.NestedStringMap(file.Object, "data")
		return listOf(data), nil
	case live != nil:
		return live, nil
	}
	return destinations.List{}, nil
}

func listOf(data map[string]string) destinations.List {
	if data == nil {
		return destinations.List{}
	}
	return destinations.List(data)
}

func (w *contentWriter) listFile() string { return w.dir.Path() + "/" + destinationListFile }

// listManifest is the whole destination list as a file of the content path.
func listManifest(list destinations.List) []byte {
	data := make(map[string]any, len(list))
	for secret, entry := range list {
		data[secret] = entry
	}
	object := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "ConfigMap", fieldMetadata: map[string]any{"name": destinations.ConfigMapName}, "data": data}}
	return manifest(object, false)
}

// credentialFiles are the files a commit-mode write adds beside its objects:
// the encrypted Secrets credential-api made, to acknowledge once the pull
// request is open, and the whole destination list.
type credentialFiles struct {
	contents  map[string][]byte
	encrypted []string
	received  []receivedFile
}

type receivedFile struct {
	operation, path string
	file            *client.File
}

func (f *credentialFiles) add(path string, content []byte) {
	if f.contents == nil {
		f.contents = map[string][]byte{}
	}
	f.contents[path] = content
}

// landResource lands writes, the objects of result, once every credential
// they name may be sent where they send it. A credential that needs a person
// first opens a credential-api operation for that person and returns result
// pending with the operation's page, writing nothing; the repeated call finds
// the same operation by its request ID and, once the person saved it, writes
// the objects naming the credential. In apply mode credential-api wrote the
// Secret and its list entry by then; in commit mode the objects, the
// encrypted Secret and the whole destination list land in one pull request.
func (s *Service) landResource(ctx context.Context, w *contentWriter, writes []write, result *ResourceResult, verb, title string) error {
	if len(result.Credentials) == 0 {
		var err error
		result.Commit, err = w.land(ctx, s, writes, result.DryRun, verb, title, nil, nil)
		return err
	}
	caller, err := s.caller(ctx)
	if err != nil {
		return err
	}
	admitted, err := admit(ctx, caller, writes)
	if err != nil {
		return err
	}
	live, err := s.unwrittenObjects(ctx, caller, w.org.Name, writes)
	if err != nil {
		return err
	}
	others, err := s.consumers(ctx, caller, w, writes, live)
	if err != nil {
		return err
	}
	list, err := destinationList(ctx, caller, w.org.Name)
	if err != nil {
		return err
	}
	if w.mode == agents.ModeCommit {
		if list, err = w.committedList(ctx, list); err != nil {
			return err
		}
	}
	var files credentialFiles
	listChanged := false
	for index := range result.Credentials {
		credential := &result.Credentials[index]
		step := s.credentialStep(ctx, caller, w.org.Name, list, others, admitted, writes, result, credential)
		if step == stepNone {
			continue
		}
		if kinds[result.Kind].kubeKind == kubeKindRemoteMCPServer {
			return errConnectorCredential
		}
		if err := w.refuseLiveSenders(ctx, live, credential.Secret); err != nil {
			return err
		}
		if result.DryRun {
			credential.Next = credentialNext(*credential, "")
			continue
		}
		uses := usesOf(admitted, credential.Secret)
		if step != stepAddDestinations {
			uses = append(uses, usesOf(others, credential.Secret)...)
		}
		status, err := s.openCredential(ctx, w, *credential, step, uses, title)
		if err != nil {
			return err
		}
		if pending, err := credentialPending(status, result, credential); pending || err != nil {
			result.Pending = pending
			return err
		}
		if status.Secret != credential.Secret {
			renameSecret(writes, admitted, credential.Secret, status.Secret)
			credential.Secret = status.Secret
		}
		credential.State, credential.exists, credential.Next = CredentialPresent, true, ""
		if w.mode != agents.ModeCommit {
			continue
		}
		// Another pending pull request may add to the same entry, so the status's
		// destinations are added to the one the repository holds.
		if err := list.Set(status.Secret, append(list.Entry(status.Secret), status.Destinations...)); err != nil {
			return destinationListFull(w.org.Name, status.Secret)
		}
		listChanged = true
		credential.State = CredentialCommitted
		if step != stepAddDestinations {
			if err := s.receiveFile(ctx, w, status, &files); err != nil {
				return err
			}
		}
	}
	if listChanged {
		files.add(w.listFile(), listManifest(list))
	}
	if result.Commit, err = w.land(ctx, s, writes, result.DryRun, verb, title, files.contents, files.encrypted); err != nil {
		return err
	}
	for _, received := range files.received {
		if err := s.cfg.CredentialAPI.AcknowledgeFile(ctx, received.operation, received.file.ETag); err != nil {
			s.log.Warn("the encrypted credential file could not be acknowledged; credential-api deletes it when it expires", agents.UserAttr(ctx), "operation", received.operation, "file", received.path, "error", err)
		}
	}
	return nil
}

// unwrittenObjects are the live objects of ns that send credentials and that
// writes do not replace, read as the caller.
func (s *Service) unwrittenObjects(ctx context.Context, caller kube.Client, ns string, writes []write) ([]*unstructured.Unstructured, error) {
	var objects []*unstructured.Unstructured
	for _, kind := range slices.Sorted(maps.Keys(consumerKinds)) {
		info := consumerKinds[kind]
		items, err := s.existing(ctx, caller, ns, s.kagentGVR(info.resource), info.kubeKind+"s")
		if err != nil {
			return nil, err
		}
		for i := range items {
			replaced := slices.ContainsFunc(writes, func(planned write) bool {
				return planned.kind == info.kubeKind && planned.name == items[i].GetName()
			})
			if !replaced {
				objects = append(objects, &items[i])
			}
		}
	}
	return objects, nil
}

// consumers are the objects of w's namespace, other than those writes
// replace, that send credentials once writes land, as the API server admits
// them: live, the live ones, in apply mode; in commit mode the content path's
// files on the base, which Flux applies after the merge.
func (s *Service) consumers(ctx context.Context, caller kube.Client, w *contentWriter, writes []write, live []*unstructured.Unstructured) ([]*unstructured.Unstructured, error) {
	if w.mode != agents.ModeCommit {
		return live, nil
	}
	files, err := w.commit.list(ctx, w.dir.Path())
	if err != nil {
		return nil, err
	}
	var planned []write
	for _, file := range files {
		if !w.holdsConsumer(file) {
			continue
		}
		object, err := w.commit.read(ctx, file)
		if err != nil {
			return nil, err
		}
		info, sends := consumerKinds[object.GetKind()]
		if !sends || len(secretRefs(object.Object)) == 0 || slices.ContainsFunc(writes, func(planned write) bool {
			return planned.kind == object.GetKind() && planned.name == object.GetName()
		}) {
			continue
		}
		op := opCreate
		if i := slices.IndexFunc(live, func(current *unstructured.Unstructured) bool {
			return current.GetKind() == object.GetKind() && current.GetName() == object.GetName()
		}); i >= 0 {
			withLive(object, live[i])
			op = opUpdate
		}
		object.SetNamespace(w.org.Name)
		planned = append(planned, write{gvr: s.kagentGVR(info.resource), kind: info.kubeKind, op: op, obj: object.Object, ns: w.org.Name, name: object.GetName(), what: objectName(info.kubeKind, w.org.Name, object.GetName()) + " from " + file, reason: wayOrganizationAdmin(w.org.Name)})
	}
	return admit(ctx, caller, planned)
}

// consumerKinds are the kinds whose objects send a credential through
// credential-api, by kind.
var consumerKinds = map[string]kindInfo{
	kubeKindModelConfig:  kinds[KindModel],
	kubeKindEgressPolicy: kinds[KindEgressPolicy],
}

// holdsConsumer reports whether file of the content path may hold an object
// of the namespace that sends a credential: a manifest that is not encrypted
// and not under the public path, whose objects never read this namespace's
// Secrets.
func (w *contentWriter) holdsConsumer(file string) bool {
	switch path.Ext(file) {
	case ".yaml", ".yml", ".json":
	default:
		return false
	}
	if sopsenc.IsSecretFile(file) {
		return false
	}
	if w.org.Scope != scopePlatform && !w.org.Public && strings.HasPrefix(file, w.commit.cfg.publicPath(w.org.Organization).Path()+"/") {
		return false
	}
	return true
}

// refuseLiveSenders refuses a commit-mode write of secret that an object of
// live sends while git does not apply it: the merge would not change what
// that object sends (contentWriter.owned).
func (w *contentWriter) refuseLiveSenders(ctx context.Context, live []*unstructured.Unstructured, secret string) error {
	if w.mode != agents.ModeCommit {
		return nil
	}
	for _, object := range live {
		if len(usesOf([]*unstructured.Unstructured{object}, secret)) > 0 {
			if err := w.owned(ctx, object, object.GetKind()); err != nil {
				return err
			}
		}
	}
	return nil
}

// credentialStep is what credential needs before writes land, judged on
// admitted, the objects as the API server admits them. A new credential of
// the object's own name reuses one the list already allows for the objects'
// destinations, renaming it in writes and admitted.
func (s *Service) credentialStep(ctx context.Context, caller kube.Client, ns string, list destinations.List, others, admitted []*unstructured.Unstructured, writes []write, result *ResourceResult, credential *Credential) credentialStep {
	switch {
	case credential.State == CredentialReplace || (credential.State == CredentialMissing && credential.exists):
		return stepUpdate
	case credential.State == CredentialMissing:
		info, named := kinds[result.Kind]
		if named && credential.Secret == newCredentialStem(info.kubeKind, result.Name) {
			if reused := reusableCredential(ctx, caller, ns, list, others, usesOf(admitted, credential.Secret), credential.Key); reused != "" {
				renameSecret(writes, admitted, credential.Secret, reused)
				credential.Secret, credential.State, credential.exists, credential.Next = reused, CredentialPresent, true, ""
				return stepNone
			}
		}
		return stepCreate
	case list != nil && !list.Allows(credential.Secret, destinationsOf(usesOf(admitted, credential.Secret))):
		credential.State = CredentialDestinationsMissing
		return stepAddDestinations
	}
	return stepNone
}

// reusableCredential is the first credential, by name, that the list allows
// for every destination of uses, that exists, and that every other object
// reads with key only; empty when none is.
func reusableCredential(ctx context.Context, caller kube.Client, ns string, list destinations.List, others []*unstructured.Unstructured, uses []credentialUse, key string) string {
	sent := destinationsOf(uses)
	if len(sent) == 0 {
		return ""
	}
	for _, secret := range slices.Sorted(maps.Keys(list)) {
		if !strings.HasPrefix(secret, CredentialPrefix) || !list.Allows(secret, sent) {
			continue
		}
		if slices.ContainsFunc(usesOf(others, secret), func(use credentialUse) bool {
			return slices.ContainsFunc(use.keys, func(read string) bool { return read != key })
		}) {
			continue
		}
		if exists, err := secretExists(ctx, caller, ns, secret); err == nil && exists {
			return secret
		}
	}
	return ""
}

// openCredential opens, or finds again, the credential-api operation of the
// call in ctx for credential.
func (s *Service) openCredential(ctx context.Context, w *contentWriter, credential Credential, step credentialStep, uses []credentialUse, title string) (client.Status, error) {
	if s.cfg.CredentialAPI == nil {
		return client.Status{}, errNoCredentialAPI
	}
	person := credentialOwner(ctx)
	if person == nil || person.Issuer == "" || person.ID == "" {
		return client.Status{}, fmt.Errorf("%w: entering a credential needs the person's own sign-in; a delegated caller cannot start it", agents.ErrUnauthenticated)
	}
	requestID, err := credentialRequestID(ctx, person, credential.Secret)
	if err != nil {
		return client.Status{}, err
	}
	request := client.Request{
		RequestID:   requestID,
		Person:      client.Person{Issuer: person.Issuer, Subject: person.ID},
		Namespace:   w.org.Name,
		Secret:      credential.Secret,
		Mode:        w.mode,
		Verb:        step.verb(),
		Description: title,
	}
	for _, use := range uses {
		request.Consumers = append(request.Consumers, use.consumer)
	}
	if step != stepAddDestinations {
		request.Fields = credentialFields(credential.Key, uses)
		if w.mode == agents.ModeCommit {
			if request.Recipients, err = w.recipients(ctx, contentFile(w.dir, kindSecret, credential.Secret)); err != nil {
				return client.Status{}, err
			}
		}
	}
	status, err := s.cfg.CredentialAPI.Open(ctx, request)
	if errors.Is(err, client.ErrNamespaceNotServed) {
		return client.Status{}, namespaceNotServed(w.org)
	}
	if errors.Is(err, client.ErrDestinationListMissing) {
		return client.Status{}, destinationListMissing(w.org)
	}
	if errors.Is(err, client.ErrDestinationListFull) {
		return client.Status{}, destinationListFull(w.org.Name, credential.Secret)
	}
	if err != nil {
		return client.Status{}, credentialAPIError(err)
	}
	return status, nil
}

// credentialPending reports whether the person has yet to save status's
// operation, giving credential its elicitation; an operation that ended
// without a save is the error.
func credentialPending(status client.Status, result *ResourceResult, credential *Credential) (bool, error) {
	switch status.State {
	case client.StateComplete:
		return false, nil
	case client.StatePending, client.StateSaving:
		credential.Elicitation = &Elicitation{Mode: ElicitationModeURL, ElicitationID: status.ID, URL: status.URL, Message: elicitationMessage(result, *credential)}
		credential.Next = credentialNext(*credential, status.URL)
		return true, nil
	case client.StateCancelled:
		return false, fmt.Errorf("%w: the person cancelled entering credential %s; nothing was written. Call again with another requestId to start over", agents.ErrConflict, credential.Secret)
	}
	return false, fmt.Errorf("%w: credential-api cannot tell whether credential %s was saved; nothing was written. Call again with another requestId to start over", agents.ErrConflict, credential.Secret)
}

// receiveFile fetches the encrypted Secret of status's operation into files.
func (s *Service) receiveFile(ctx context.Context, w *contentWriter, status client.Status, files *credentialFiles) error {
	file, err := s.cfg.CredentialAPI.FetchFile(ctx, status.ID)
	if errors.Is(err, client.ErrNotFound) {
		return fmt.Errorf("%w: the encrypted file of credential %s was committed already or expired; nothing was written. Call again with another requestId to enter it again", agents.ErrConflict, status.Secret)
	}
	if err != nil {
		return credentialAPIError(err)
	}
	path := contentFile(w.dir, kindSecret, status.Secret)
	files.add(path, file.Content)
	files.encrypted = append(files.encrypted, path)
	files.received = append(files.received, receivedFile{operation: status.ID, path: path, file: file})
	return nil
}

// credentialFields asks for every key the uses read, key at least: for a
// Vertex AI model a Google service account key, a JSON document the person
// uploads (a string with contentMediaType, JSON Schema 2020-12), a text value
// otherwise.
// credential-api checks only that the key file is JSON; the model's provider
// checks the key when it is used.
func credentialFields(key string, uses []credentialUse) client.Fields {
	fields := client.Fields{Type: "object", Properties: map[string]client.Field{}}
	add := func(name string, keyFile bool) {
		field := fields.Properties[name]
		field.WriteOnly = true
		if keyFile {
			field.Type, field.Title, field.MaxLength = "string", "Google service account key", 64*1024
			field.ContentMediaType = client.MediaTypeJSON
		} else if field.Type == "" {
			field.Type, field.Title = "string", name
		}
		fields.Properties[name] = field
		if !slices.Contains(fields.Required, name) {
			fields.Required = append(fields.Required, name)
		}
	}
	add(key, false)
	for _, use := range uses {
		for _, read := range use.keys {
			add(read, use.keyFile)
		}
	}
	slices.Sort(fields.Required)
	return fields
}

// recipients are the age recipients the repository's .sops.yaml names for
// the Secret file at path.
func (w *contentWriter) recipients(ctx context.Context, path string) ([]string, error) {
	config, err := w.commit.remote.ReadFile(ctx, w.commit.cfg.Objects.Repository, w.commit.cfg.Objects.Branch, layout.SOPSConfigFile)
	if err != nil {
		return nil, fmt.Errorf("%w: %s has no usable %s for credential files: %v", agents.ErrConflict, w.commit.cfg.Objects.Repository, layout.SOPSConfigFile, commitError(w.commit.gh, err))
	}
	encryptor, err := sopsenc.New(config)
	if err != nil {
		return nil, fmt.Errorf("%w: %s of %s cannot be used: %v", agents.ErrConflict, layout.SOPSConfigFile, w.commit.cfg.Objects.Repository, err)
	}
	recipients, err := encryptor.Recipients(path)
	if err != nil || len(recipients) == 0 {
		return nil, fmt.Errorf("%w: %s of %s names no age recipients for %s", agents.ErrConflict, layout.SOPSConfigFile, w.commit.cfg.Objects.Repository, path)
	}
	return recipients, nil
}

// namespaceNotServed answers a credential that credential-api does not take in org's namespace. An installation's
// models are in such a namespace until the installation moves them to the Platform public namespace; their keys go
// through the installation's git until then.
func namespaceNotServed(org Namespace) error {
	if org.Scope == scopePlatform {
		return fmt.Errorf("%w: credential-api does not take credentials in namespace %s, where this installation keeps its models; nothing was written. A platform engineer adds the key as an encrypted Secret in the installation's git, and the model names it with credentialSecret", agents.ErrUnsupported, org.Name)
	}
	return fmt.Errorf("%w: credential-api does not take credentials in namespace %s; nothing was written", agents.ErrUnsupported, org.Name)
}

// destinationListMissing answers a credential in org's namespace, which has
// no destination list yet: credential-api opens no operation there until the
// platform creates the list.
func destinationListMissing(org Namespace) error {
	return fmt.Errorf("%w: the platform has not set namespace %s up for credentials yet: it has no ConfigMap %s; nothing was written. Ask a platform engineer to set the namespace up", agents.ErrConflict, org.Name, destinations.ConfigMapName)
}

// destinationListFull answers a credential whose entry in ns's destination
// list, or the list, would exceed its size limit: no destination is ever
// removed, so repeating the call cannot succeed.
func destinationListFull(ns, secret string) error {
	return fmt.Errorf("%w: the entry of credential %s in ConfigMap %s/%s, or the list, would exceed its size limit; nothing was written. Name a credential that already allows these destinations, or ask a platform engineer", agents.ErrConflict, secret, ns, destinations.ConfigMapName)
}

// AwaitCredentialOperation polls the credential-api operation id until it
// ends: true once the person saved it, false when it was cancelled or ended
// uncertain, expired, could not be read, or ctx ended.
func (s *Service) AwaitCredentialOperation(ctx context.Context, id string) bool {
	if s.cfg.CredentialAPI == nil {
		return false
	}
	ticker := time.NewTicker(credentialStatusInterval)
	defer ticker.Stop()
	for {
		status, err := s.cfg.CredentialAPI.Status(ctx, id)
		if err != nil {
			return false
		}
		switch status.State {
		case client.StateComplete:
			return true
		case client.StatePending, client.StateSaving:
		default:
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
		}
	}
}

// credentialStatusInterval is how often AwaitCredentialOperation reads an
// operation's status.
const credentialStatusInterval = time.Second

// credentialAPIError is credential-api's refusal as the tools answer it.
func credentialAPIError(err error) error {
	var refusal *client.Error
	if !errors.As(err, &refusal) {
		return fmt.Errorf("credential-api is unavailable: %w", err)
	}
	detail := "credential-api: " + refusal.Detail
	if refusal.Detail == "" {
		detail = refusal.Error()
	}
	switch refusal.Status {
	case http.StatusBadRequest:
		return fmt.Errorf("%w: %s", agents.ErrInvalid, detail)
	case http.StatusConflict:
		return fmt.Errorf("%w: %s; call again with another requestId to start over", agents.ErrConflict, detail)
	case http.StatusNotFound:
		return fmt.Errorf("%w: %s", agents.ErrNotFound, detail)
	case http.StatusForbidden:
		return fmt.Errorf("%w: %s (agent-manager is not allowed to open this credential operation)", agents.ErrUnsupported, detail)
	}
	return fmt.Errorf("credential-api is unavailable: %w", refusal)
}

// elicitationMessage is the message of credential's elicitation: what the
// person does on credential-api's page for the write of result.
func elicitationMessage(result *ResourceResult, credential Credential) string {
	switch {
	case credential.State == CredentialDestinationsMissing:
		return fmt.Sprintf("Allow credential %s to be sent where %s %s sends it, on credential-api's page.", credential.Secret, result.Kind, result.Name)
	case result.Kind == KindCredential:
		return fmt.Sprintf("Enter a new value of credential %s on credential-api's page, which lists every object that uses it.", credential.Secret)
	}
	return fmt.Sprintf("Enter the credential that %s %s uses on credential-api's page.", result.Kind, result.Name)
}

// credentialNext tells the person what to do about credential, with link
// when an operation is open.
func credentialNext(credential Credential, link string) string {
	what := fmt.Sprintf("enter the value of key %s of credential %s", credential.Key, credential.Secret)
	if credential.State == CredentialDestinationsMissing {
		what = fmt.Sprintf("allow credential %s to be sent where this object sends it", credential.Secret)
	}
	if link == "" {
		return "A person must " + what + " on credential-api's page; call again without dryRun for the link."
	}
	return "Open " + link + " signed in as yourself and " + what + ", then call again with the same arguments. Never send a value to a tool or a chat."
}

// admit dry-runs writes as the caller and returns the objects as the API
// server admits them, defaults included: what decides where they send a
// credential. A refused write is the error, before any person is asked for a
// credential.
func admit(ctx context.Context, caller kube.Client, writes []write) ([]*unstructured.Unstructured, error) {
	objects := make([]*unstructured.Unstructured, 0, len(writes))
	for _, planned := range writes {
		if planned.op == opDelete {
			continue
		}
		object, err := do(ctx, caller.Dynamic(), planned, dryRunAll)
		if err != nil {
			return nil, err
		}
		if object == nil {
			object = unstructuredOf(planned.obj)
		}
		objects = append(objects, object)
	}
	return objects, nil
}
