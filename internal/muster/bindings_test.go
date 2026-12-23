package muster

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const actor = "spiffe://substrate-actor.local/actor/kagent-sre/session-0199"

func TestActorID(t *testing.T) {
	assert.Equal(t, actor, ActorID("kagent-sre", "session-0199"))
}

func TestBindPutsTheBindingAsTheCaller(t *testing.T) {
	var got struct {
		method, path, auth, contentType string
		body                            Binding
		fields                          map[string]json.RawMessage
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.method, got.path, got.auth, got.contentType = r.Method, r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("Content-Type")
		raw, _ := io.ReadAll(r.Body)
		require.NoError(t, json.Unmarshal(raw, &got.body))
		require.NoError(t, json.Unmarshal(raw, &got.fields))
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	c, err := New(srv.URL+"/session-bindings", nil)
	require.NoError(t, err)

	b := Binding{Actor: actor, Session: "kagent/0199", Providers: []string{"gitlab", Provider}}
	_, err = c.Bind(t.Context(), "id-token", b)
	require.NoError(t, err)
	assert.Equal(t, http.MethodPut, got.method)
	assert.Equal(t, "/session-bindings", got.path)
	assert.Equal(t, "Bearer id-token", got.auth)
	assert.Equal(t, "application/json", got.contentType)
	assert.Equal(t, b, got.body)
	assert.JSONEq(t, `["gitlab", "muster"]`, string(got.fields["providers"]), "the providers muster may answer the actor for")
}

func TestUnbindDeletesTheActorsBinding(t *testing.T) {
	var method, query, auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, query, auth = r.Method, r.URL.Query().Get("actor"), r.Header.Get("Authorization")
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	c, err := New(srv.URL+"/session-bindings", nil)
	require.NoError(t, err)

	require.NoError(t, c.Unbind(t.Context(), "id-token", actor))
	assert.Equal(t, http.MethodDelete, method)
	assert.Equal(t, actor, query)
	assert.Equal(t, "Bearer id-token", auth)
}

func TestRefusalsAreSentinelsInMustersWords(t *testing.T) {
	for code, sentinel := range map[int]error{
		http.StatusForbidden:    ErrForbidden,
		http.StatusBadRequest:   ErrInvalid,
		http.StatusUnauthorized: ErrUnauthenticated,
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(code)
			_, _ = w.Write([]byte(`{"error":"refused","message":"the reason"}`))
		}))
		c, err := New(srv.URL+"/session-bindings", nil)
		require.NoError(t, err)
		_, err = c.Bind(t.Context(), "id-token", Binding{Actor: actor})
		require.ErrorIs(t, err, sentinel, code)
		assert.Contains(t, err.Error(), "muster")
		assert.Contains(t, err.Error(), "the reason")
		assert.NotContains(t, err.Error(), "id-token")
		srv.Close()
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(srv.Close)
	c, err := New(srv.URL+"/session-bindings", nil)
	require.NoError(t, err)
	err = c.Unbind(t.Context(), "id-token", actor)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "muster session bindings answered 503")
}

func TestNoCallWithoutAToken(t *testing.T) {
	c, err := New("http://muster.example/session-bindings", nil)
	require.NoError(t, err)
	_, bindErr := c.Bind(t.Context(), "", Binding{})
	require.ErrorIs(t, bindErr, ErrUnauthenticated)
}

func TestBindEncodedBodyLimit(t *testing.T) {
	for _, testCase := range []struct {
		name string
		tool string
	}{
		{"ASCII", strings.Repeat("x", 70000)},
		{"JSON escaping", "tool:" + strings.Repeat("\"", 33000)},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			var called atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				called.Store(true)
				w.WriteHeader(http.StatusNoContent)
			}))
			t.Cleanup(server.Close)
			client, err := New(server.URL+"/session-bindings", nil)
			require.NoError(t, err)
			_, err = client.Bind(t.Context(), "id-token", Binding{Actor: actor, Session: "kagent/0199", Toolset: []string{testCase.tool}})
			require.ErrorIs(t, err, ErrInvalid)
			require.ErrorContains(t, err, "65536 allowed")
			require.False(t, called.Load())
		})
	}
}

func TestBindSerializedBodyBoundary(t *testing.T) {
	for _, size := range []int{65536, 65537} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			var called atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				called.Store(true)
				w.WriteHeader(http.StatusNoContent)
			}))
			t.Cleanup(server.Close)
			client, err := New(server.URL+"/session-bindings", nil)
			require.NoError(t, err)
			binding := Binding{Actor: actor}
			encoded, err := json.Marshal(binding)
			require.NoError(t, err)
			binding.Session = strings.Repeat("s", size-len(encoded))
			encoded, err = json.Marshal(binding)
			require.NoError(t, err)
			require.Len(t, encoded, size)
			_, err = client.Bind(t.Context(), "id-token", binding)
			if size == 65536 {
				require.NoError(t, err)
				require.True(t, called.Load())
			} else {
				require.ErrorIs(t, err, ErrInvalid)
				require.False(t, called.Load())
			}
		})
	}
}

func TestTheEndpointIsAnHTTPURL(t *testing.T) {
	for _, bad := range []string{"", "muster:8090", "grpc://muster:8090", "http://muster/session-bindings?x=1", "http:///session-bindings"} {
		_, err := New(bad, nil)
		require.Error(t, err, bad)
	}
}
