package api

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"sync"
	"testing"

	"github.com/giantswarm/credential-api/client"
	"github.com/giantswarm/credential-api/destinations"
	"github.com/giantswarm/gitops-commit/sopsenc"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/giantswarm/agent-manager/internal/organizations"
)

var configMapGVR = schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}

// fakeOperation is one operation the fake credential-api holds.
type fakeOperation struct {
	request client.Request
	status  client.Status
	file    []byte
}

// fakeCredentialAPI serves credential-api's manager API, as the client calls
// it, from memory; save plays the person's save on the page.
type fakeCredentialAPI struct {
	mu         sync.Mutex
	operations map[string]*fakeOperation
	opened     []client.Request
	acked      []string
	// notServed are the namespaces the fake refuses as credential-api refuses one its namespace selector does not
	// match.
	notServed map[string]bool
	// listFull refuses every operation as credential-api refuses one whose
	// entry or list would exceed its size limit.
	listFull bool
	// dyn is the API server whose credential-destinations lists the fake
	// requires, as credential-api requires one to open an operation.
	dyn    *dynamicfake.FakeDynamicClient
	token  string
	server *httptest.Server
}

const fakeCredentialToken = "manager-token" // #nosec G101 -- a fixture token

func newFakeCredentialAPI(t *testing.T) *fakeCredentialAPI {
	t.Helper()
	api := &fakeCredentialAPI{operations: map[string]*fakeOperation{}, token: fakeCredentialToken}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/operations", api.open)
	mux.HandleFunc("GET /v1/operations/{id}", api.read)
	mux.HandleFunc("GET /v1/operations/{id}/file", api.fetch)
	mux.HandleFunc("DELETE /v1/operations/{id}/file", api.acknowledge)
	api.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+api.token {
			problem(w, http.StatusForbidden, "manager refused")
			return
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(api.server.Close)
	return api
}

func (a *fakeCredentialAPI) client(t *testing.T) *client.Client {
	t.Helper()
	c, err := client.New(a.server.URL, func(context.Context) (string, error) { return fakeCredentialToken, nil }, nil)
	require.NoError(t, err)
	return c
}

func problem(w http.ResponseWriter, status int, detail string) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"status": status, "detail": detail})
}

func fakeOperationID(request client.Request) string {
	raw, _ := json.Marshal([]any{request.Person, request.RequestID})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:24])
}

func (a *fakeCredentialAPI) open(w http.ResponseWriter, r *http.Request) {
	var request client.Request
	if json.NewDecoder(r.Body).Decode(&request) != nil || request.RequestID == "" || request.Person.Subject == "" || len(request.Consumers) == 0 ||
		!slices.Contains([]string{client.VerbCreate, client.VerbUpdate}, request.Verb) ||
		(request.Verb == client.VerbCreate && len(request.Fields.Properties) == 0) {
		problem(w, http.StatusBadRequest, "invalid credential request")
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.opened = append(a.opened, request)
	if a.notServed[request.Namespace] {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]any{"type": "https://github.com/giantswarm/credential-api/blob/main/docs/api.md#namespace-not-served", "status": http.StatusForbidden, "detail": "namespace not served"})
		return
	}
	if a.listFull {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]any{"type": "https://github.com/giantswarm/credential-api/blob/main/docs/api.md#destination-list-full", "status": http.StatusConflict, "detail": "destination list full"})
		return
	}
	if _, err := a.dyn.Tracker().Get(configMapGVR, request.Namespace, destinations.ConfigMapName); err != nil {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]any{"type": "https://github.com/giantswarm/credential-api/blob/main/docs/api.md#destination-list-missing", "status": http.StatusConflict, "detail": "destination list missing"})
		return
	}
	id := fakeOperationID(request)
	if existing, ok := a.operations[id]; ok {
		if !reflect.DeepEqual(existing.request, request) {
			problem(w, http.StatusConflict, "operation changed; refresh the confirmation")
			return
		}
		writeStatus(w, http.StatusOK, existing.view())
		return
	}
	name := request.Secret
	if request.Verb == client.VerbCreate {
		name += "-x7k2q"
	}
	operation := &fakeOperation{request: request, status: client.Status{ID: id, State: client.StatePending, Mode: request.Mode, URL: "https://credentials.example.com/credentials/" + id, Secret: name}}
	a.operations[id] = operation
	writeStatus(w, http.StatusCreated, operation.view())
}

// view names the Secret and its entry only once the operation is complete.
func (o *fakeOperation) view() client.Status {
	status := o.status
	if status.State != client.StateComplete {
		status.Secret, status.Destinations, status.FileState = "", nil, ""
	}
	return status
}

func writeStatus(w http.ResponseWriter, code int, status client.Status) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(status) // #nosec G117 -- a Secret's name, no value
}

func (a *fakeCredentialAPI) read(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	operation, ok := a.operations[r.PathValue("id")]
	if !ok {
		problem(w, http.StatusNotFound, "operation unavailable")
		return
	}
	writeStatus(w, http.StatusOK, operation.view())
}

func (a *fakeCredentialAPI) fetch(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	operation, ok := a.operations[r.PathValue("id")]
	if !ok || operation.file == nil || operation.status.FileState != client.FileWaiting {
		problem(w, http.StatusNotFound, "operation unavailable")
		return
	}
	w.Header().Set("ETag", `"`+operation.status.ID+`"`)
	w.Header().Set("Content-Type", "application/yaml")
	_, _ = w.Write(operation.file)
}

func (a *fakeCredentialAPI) acknowledge(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	operation, ok := a.operations[r.PathValue("id")]
	if !ok || operation.file == nil {
		problem(w, http.StatusNotFound, "operation unavailable")
		return
	}
	if r.Header.Get("If-Match") != `"`+operation.status.ID+`"` {
		problem(w, http.StatusPreconditionFailed, "file does not match")
		return
	}
	operation.status.FileState = client.FileAcknowledged
	a.acked = append(a.acked, operation.status.ID)
	w.WriteHeader(http.StatusNoContent)
}

// pending is the one pending operation.
func (a *fakeCredentialAPI) pending(t *testing.T) *fakeOperation {
	t.Helper()
	a.mu.Lock()
	defer a.mu.Unlock()
	var found []*fakeOperation
	for _, operation := range a.operations {
		if operation.status.State == client.StatePending {
			found = append(found, operation)
		}
	}
	require.Len(t, found, 1, "one pending operation")
	return found[0]
}

// save is the person's save of the one pending operation with value: in
// apply mode the Secret and its list entry land in the fake API server, in
// commit mode the encrypted file waits for the manager. As credential-api, it
// needs the namespace's destination list.
func (a *fakeCredentialAPI) save(t *testing.T, dyn *dynamicfake.FakeDynamicClient, value string) *fakeOperation {
	t.Helper()
	operation := a.pending(t)
	a.mu.Lock()
	defer a.mu.Unlock()
	request := operation.request
	object, err := dyn.Tracker().Get(configMapGVR, request.Namespace, destinations.ConfigMapName)
	require.NoError(t, err, "credential-api refuses a save in a namespace without its destination list")
	data, _, _ := unstructured.NestedStringMap(object.(*unstructured.Unstructured).Object, "data")
	list := destinations.List{}
	maps.Copy(list, data)
	var sent []string
	for _, consumer := range request.Consumers {
		sent = append(sent, consumer.Destinations...)
	}
	require.NoError(t, list.Set(operation.status.Secret, append(sent, list.Entry(operation.status.Secret)...)))
	operation.status.State, operation.status.Destinations = client.StateComplete, list.Entry(operation.status.Secret)
	values := map[string][]byte{}
	for key := range request.Fields.Properties {
		values[key] = []byte(value)
	}
	if request.Mode == client.ModeCommit {
		if !destinationsOnly(request) {
			file, err := sopsenc.EncryptSecret(sopsenc.Secret{Name: operation.status.Secret, Namespace: request.Namespace, Data: values}, request.Recipients)
			require.NoError(t, err)
			operation.file, operation.status.FileState = file, client.FileWaiting
		}
		return operation
	}
	entries := map[string]any{}
	for secret, entry := range list {
		entries[secret] = entry
	}
	require.NoError(t, unstructured.SetNestedMap(object.(*unstructured.Unstructured).Object, entries, "data"))
	require.NoError(t, dyn.Tracker().Update(configMapGVR, object, request.Namespace))
	if destinationsOnly(request) {
		return operation
	}
	encoded := map[string]any{}
	for key, raw := range values {
		encoded[key] = base64.StdEncoding.EncodeToString(raw)
	}
	secret := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Secret", "type": "Opaque", "metadata": map[string]any{"name": operation.status.Secret, "namespace": request.Namespace, "resourceVersion": "1"}, "data": encoded}}
	if err := dyn.Tracker().Create(secretGVR, secret, request.Namespace); apierrors.IsAlreadyExists(err) {
		require.NoError(t, dyn.Tracker().Update(secretGVR, secret, request.Namespace))
	} else {
		require.NoError(t, err)
	}
	return operation
}

// cancel is the person's cancellation of the one pending operation.
func (a *fakeCredentialAPI) cancel(t *testing.T) {
	t.Helper()
	operation := a.pending(t)
	a.mu.Lock()
	defer a.mu.Unlock()
	operation.status.State = client.StateCancelled
}

// seedList puts the namespace's credential-destinations list in the fake API
// server, in place of any list there.
func seedList(t *testing.T, dyn *dynamicfake.FakeDynamicClient, ns string, entries map[string]any) {
	t.Helper()
	list := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"name": destinations.ConfigMapName, "namespace": ns}, "data": entries}}
	if err := dyn.Tracker().Create(configMapGVR, list, ns); apierrors.IsAlreadyExists(err) {
		require.NoError(t, dyn.Tracker().Update(configMapGVR, list, ns))
	} else {
		require.NoError(t, err)
	}
}

// allowSecret makes the entry of secret in ns's credential-destinations list
// allow sent, creating the list where ns has none.
func allowSecret(t *testing.T, dyn *dynamicfake.FakeDynamicClient, ns, secret string, sent ...string) {
	t.Helper()
	entries := map[string]any{}
	if object, err := dyn.Tracker().Get(configMapGVR, ns, destinations.ConfigMapName); err == nil {
		data, _, _ := unstructured.NestedStringMap(object.(*unstructured.Unstructured).Object, "data")
		for name, entry := range data {
			entries[name] = entry
		}
	}
	entry, err := destinations.FormatEntry(sent)
	require.NoError(t, err)
	entries[secret] = entry
	seedList(t, dyn, ns, entries)
}

func answerCredentialResourceVersions(t *testing.T, dyn *dynamicfake.FakeDynamicClient) {
	t.Helper()
	var lock sync.Mutex
	for _, verb := range []string{"create", "update"} {
		dyn.PrependReactor(verb, "*", func(action k8stesting.Action) (bool, runtime.Object, error) {
			resource := action.GetResource().Resource
			if resource != "secrets" && resource != "modelconfigs" && resource != "remotemcpservers" && resource != "egresspolicies" {
				return false, nil, nil
			}
			var object *unstructured.Unstructured
			if action.GetVerb() == "create" {
				creation := action.(k8stesting.CreateActionImpl)
				if len(creation.CreateOptions.DryRun) > 0 {
					return false, nil, nil
				}
				object = creation.GetObject().(*unstructured.Unstructured).DeepCopy()
			} else {
				update := action.(k8stesting.UpdateActionImpl)
				if len(update.UpdateOptions.DryRun) > 0 {
					return false, nil, nil
				}
				object = update.GetObject().(*unstructured.Unstructured).DeepCopy()
			}
			lock.Lock()
			defer lock.Unlock()
			if action.GetVerb() == "create" {
				object.SetResourceVersion("1")
				return true, object, dyn.Tracker().Create(action.GetResource(), object, action.GetNamespace())
			}
			stored, err := dyn.Tracker().Get(action.GetResource(), action.GetNamespace(), object.GetName())
			if err != nil {
				return true, nil, err
			}
			current := stored.(*unstructured.Unstructured).GetResourceVersion()
			if object.GetResourceVersion() != "" && object.GetResourceVersion() != current {
				return true, nil, apierrors.NewConflict(action.GetResource().GroupResource(), object.GetName(), errors.New("stale version"))
			}
			version := 0
			if current != "" {
				version, err = strconv.Atoi(current)
				require.NoError(t, err)
			}
			object.SetResourceVersion(strconv.Itoa(version + 1))
			return true, object, dyn.Tracker().Update(action.GetResource(), object, action.GetNamespace())
		})
	}
}

func connector(name, secret, key string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "api.kagent.dev/v1alpha3", "kind": "RemoteMCPServer",
		"metadata": map[string]any{"name": name, "namespace": orgNS},
		"spec": map[string]any{"url": "https://mcp.example.com/mcp?api_key=k", "headersFrom": []any{
			map[string]any{"name": "Authorization", "valueFrom": map[string]any{"type": "Secret", "name": secret, "key": key}},
		}},
	}}
}

func egressPolicy(name string, destinations ...any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "api.kagent.dev/v1alpha3", "kind": "EgressPolicy",
		"metadata": map[string]any{"name": name, "namespace": orgNS},
		"spec":     map[string]any{"destinations": destinations},
	}}
}

// destinationsOnly is an update without fields: it keeps the Secret's value.
func destinationsOnly(request client.Request) bool {
	return request.Verb == client.VerbUpdate && len(request.Fields.Properties) == 0
}

// pendingElicitation is the elicitation of result's credential that waits for
// a person; it fails the test when none does.
func pendingElicitation(t *testing.T, result organizations.ResourceResult) *organizations.Elicitation {
	t.Helper()
	for _, credential := range result.Credentials {
		if credential.Elicitation != nil {
			return credential.Elicitation
		}
	}
	require.Fail(t, "no credential waits for a person")
	return nil
}
