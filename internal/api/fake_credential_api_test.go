package api

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"sync"
	"testing"

	"github.com/giantswarm/credential-api/client"
	"github.com/giantswarm/gitops-commit/sopsenc"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/giantswarm/agent-manager/internal/organizations"
)

// fakeOperation is one operation the fake credential-api holds.
type fakeOperation struct {
	request client.Request
	status  client.Status
}

// fakeCredentialAPI serves credential-api's manager API, as the client calls
// it, from memory; save plays the person's save on the page.
type fakeCredentialAPI struct {
	mu         sync.Mutex
	operations map[string]*fakeOperation
	opened     []client.Request
	// unbound are the namespaces where the fake refuses the manager, as
	// credential-api does without a credential-api:manager binding there.
	unbound map[string]bool
	// tamper, when set, changes the encrypted Secret a commit save makes
	// before the status hands it out.
	tamper func(*sopsenc.Secret, *[]string)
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
		len(request.Fields.Properties) == 0 || slices.ContainsFunc(request.Consumers, func(consumer client.Consumer) bool { return consumer.Kind == "" || consumer.Name == "" }) {
		problem(w, http.StatusBadRequest, "invalid credential request")
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.opened = append(a.opened, request)
	if a.unbound[request.Namespace] {
		problem(w, http.StatusForbidden, "manager refused")
		return
	}
	id := fakeOperationID(request)
	if existing, ok := a.operations[id]; ok {
		if !reflect.DeepEqual(existing.request, request) {
			problem(w, http.StatusConflict, "operation changed; refresh the confirmation")
			return
		}
		status := existing.view()
		status.File = ""
		writeStatus(w, http.StatusOK, status)
		return
	}
	name := request.Name
	if request.Verb == client.VerbCreate {
		name = request.GenerateName + "x7k2q"
	}
	operation := &fakeOperation{request: request, status: client.Status{ID: id, Mode: request.Mode, URL: "https://credentials.example.com/credentials/" + id, Name: name}}
	a.operations[id] = operation
	writeStatus(w, http.StatusCreated, operation.view())
}

// view names the Secret, and holds a commit operation's file, only once the
// operation is complete.
func (o *fakeOperation) view() client.Status {
	status := o.status
	if !o.complete() {
		status.Name, status.File = "", ""
	}
	return status
}

// complete reports whether the operation's Complete condition is True.
func (o *fakeOperation) complete() bool {
	c := o.status.Condition(client.ConditionComplete)
	return c != nil && c.Status == client.ConditionTrue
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

// pending is the one pending operation.
func (a *fakeCredentialAPI) pending(t *testing.T) *fakeOperation {
	t.Helper()
	a.mu.Lock()
	defer a.mu.Unlock()
	var found []*fakeOperation
	for _, operation := range a.operations {
		if len(operation.status.Conditions) == 0 {
			found = append(found, operation)
		}
	}
	require.Len(t, found, 1, "one pending operation")
	return found[0]
}

// save is the person's save of the one pending operation with value: in
// apply mode the Secret lands in the fake API server, in commit mode the
// encrypted Secret waits in the operation's status.
func (a *fakeCredentialAPI) save(t *testing.T, dyn *dynamicfake.FakeDynamicClient, value string) *fakeOperation {
	t.Helper()
	operation := a.pending(t)
	a.mu.Lock()
	defer a.mu.Unlock()
	request := operation.request
	reason := client.ReasonSaved
	if request.Mode == client.ModeCommit {
		reason = client.ReasonEncrypted
	}
	operation.status.Conditions = []client.Condition{
		{Type: client.ConditionApproved, Status: client.ConditionTrue, Reason: client.ReasonConfirmedByPerson},
		{Type: client.ConditionComplete, Status: client.ConditionTrue, Reason: reason},
	}
	values := map[string][]byte{}
	for key := range request.Fields.Properties {
		values[key] = []byte(value)
	}
	if request.Mode == client.ModeCommit {
		secret, recipients := sopsenc.Secret{Name: operation.status.Name, Namespace: request.Namespace, Data: values}, slices.Clone(request.Recipients)
		if a.tamper != nil {
			a.tamper(&secret, &recipients)
		}
		file, err := sopsenc.EncryptSecret(secret, recipients)
		require.NoError(t, err)
		operation.status.File = string(file)
		return operation
	}
	encoded := map[string]any{}
	for key, raw := range values {
		encoded[key] = base64.StdEncoding.EncodeToString(raw)
	}
	secret := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Secret", "type": "Opaque", "metadata": map[string]any{"name": operation.status.Name, "namespace": request.Namespace, "resourceVersion": "1"}, "data": encoded}}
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
	operation.status.Conditions = []client.Condition{{Type: client.ConditionDenied, Status: client.ConditionTrue, Reason: client.ReasonCancelledByPerson}}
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
