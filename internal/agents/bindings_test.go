package agents

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	apiv1 "github.com/giantswarm/agent-manager/internal/kagent/gen/kagent/api/v1"
	"github.com/giantswarm/agent-manager/internal/kagent/kagenttest"
	"github.com/giantswarm/agent-manager/internal/muster"
)

func sessionID(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var s struct {
		ID string `json:"id"`
	}
	require.NoError(t, json.Unmarshal(raw, &s))
	return s.ID
}

func calledMethods(ctrl *kagenttest.Controller) []string {
	var out []string
	for _, call := range ctrl.Calls() {
		out = append(out, call.Method)
	}
	return out
}

func TestAWorkspaceSessionIsBoundToItsStarterBeforeItsFirstTurn(t *testing.T) {
	svc, ctrl, bindings := newBoundSessionFixture(t)
	ctx := asPerson(t.Context(), "admin@lab.local")
	grant := kagenttest.NewSigner(t).Sign(t, "admin@lab.local", 5*time.Minute, kagenttest.WorkspaceGrant())
	// The first turn reaches the runtime only once the sandbox is bound.
	sends := 0
	started, err := svc.StartSession(ctx, StartSession{Name: "sre", Message: "hello", RequestID: "req-1", WorkspaceGrant: grant})
	require.NoError(t, err)
	id := sessionID(t, started.Session)

	require.Len(t, bindings.Bound, 1)
	assert.Equal(t, callerToken, bindings.Bound[0].Token, "muster is called as the person")
	assert.Equal(t, muster.Binding{
		Actor:     "spiffe://substrate-actor.local/actor/" + kagenttest.Atespace + "/session-" + strings.ToLower(id),
		Session:   "kagent/" + id,
		Providers: []string{muster.Provider},
		Toolset:   []string{"preset:read-only"},
	}, bindings.Bound[0].Binding, "the agent references no policy of muster's: muster alone")
	for _, m := range calledMethods(ctrl) {
		if m == "SendStreamingMessage" || m == "SendMessage" {
			sends++
		}
	}
	assert.Equal(t, 1, sends, "the first turn was sent")

	// A retried start binds the same sandbox again, which muster accepts.
	_, err = svc.StartSession(ctx, StartSession{Name: "sre", Message: "hello", RequestID: "req-1", WorkspaceGrant: grant})
	require.NoError(t, err)
	require.Len(t, bindings.Bound, 2)
	assert.Equal(t, bindings.Bound[0], bindings.Bound[1])
}

// A Session started outside a workspace (a Slack thread's) is bound to its
// starter like a workspace Session, so its sandbox reaches muster as the
// person.
func TestASessionWithoutAWorkspaceIsBoundToItsStarter(t *testing.T) {
	svc, ctrl, bindings := newBoundSessionFixture(t)
	ctx := asPerson(t.Context(), "admin@lab.local")

	started, err := svc.StartSession(ctx, StartSession{Name: "sre", Message: "hello"})
	require.NoError(t, err)
	id := sessionID(t, started.Session)
	require.Len(t, createRequests(ctrl), 1)
	require.Len(t, bindings.Bound, 1)
	assert.Equal(t, callerToken, bindings.Bound[0].Token, "muster is called as the person")
	assert.Equal(t, muster.Binding{
		Actor:     "spiffe://substrate-actor.local/actor/" + kagenttest.Atespace + "/session-" + strings.ToLower(id),
		Session:   "kagent/" + id,
		Providers: []string{muster.Provider},
		Toolset:   []string{"preset:read-only"},
	}, bindings.Bound[0].Binding)

	_, err = svc.DeleteSession(ctx, id)
	require.NoError(t, err)
	require.Len(t, bindings.Unbound, 1)
	assert.Equal(t, bindings.Bound[0].Binding.Actor, bindings.Unbound[0].Binding.Actor)
}

func TestAFailedBindOfASessionWithoutAWorkspaceLeavesNoSession(t *testing.T) {
	svc, ctrl, bindings := newBoundSessionFixture(t)
	bindings.BindErr = fmt.Errorf("%w (403 Forbidden)", muster.ErrForbidden)
	ctx := asPerson(t.Context(), "admin@lab.local")

	_, err := svc.StartSession(ctx, StartSession{Name: "sre", Message: "hello"})
	require.ErrorIs(t, err, ErrForbidden)
	assert.Contains(t, err.Error(), "was not started")
	assert.NotContains(t, calledMethods(ctrl), "SendStreamingMessage", "no turn ran unbound")
	list, err := svc.ListSessions(ctx, "", "sre", false, "")
	require.NoError(t, err)
	assert.Empty(t, list.Sessions, "the session was deleted again")
}

// With tool approval on but agent-manager's ServiceAccount not bound to
// muster-approval-binder (an agent-platform chart before 4.188.0), muster
// refuses every bind: the start fails closed, naming the missing Role, and
// leaves no Session behind.
func TestABindMusterRefusesForTheSenderTokenFailsTheStartNamingTheRole(t *testing.T) {
	svc, ctrl, bindings := newBoundSessionFixture(t)
	bindings.BindErr = fmt.Errorf("%w (403 Forbidden): Forbidden: the sender of approval settings did not pass the review", muster.ErrSenderRefused)
	ctx := asPerson(t.Context(), "admin@lab.local")

	_, err := svc.StartSession(ctx, StartSession{Name: "sre", Message: "hello"})
	require.ErrorIs(t, err, ErrApprovalUnavailable)
	assert.Contains(t, err.Error(), "was not started")
	assert.Contains(t, err.Error(), MusterApprovalBinderRole)
	assert.Contains(t, err.Error(), "muster.toolApproval.enabled")
	assert.NotContains(t, calledMethods(ctrl), "SendStreamingMessage", "no turn ran unbound")
	assert.Contains(t, calledMethods(ctrl), "DeleteSession")
	list, err := svc.ListSessions(ctx, "", "sre", false, "")
	require.NoError(t, err)
	assert.Empty(t, list.Sessions, "the session was deleted again")
}

// Without muster's bindings configured, a Session without a workspace starts
// as before: there is no bind to make.
func TestASessionWithoutAWorkspaceStartsWithoutMustersBindings(t *testing.T) {
	svc, ctrl, _ := newBoundSessionFixture(t)
	svc.cfg.Bindings = nil
	ctx := asPerson(t.Context(), "admin@lab.local")

	_, err := svc.StartSession(ctx, StartSession{Name: "sre", Message: "hello"})
	require.NoError(t, err)
	require.Len(t, createRequests(ctrl), 1)
}

func TestAFailedBindFailsTheStartNamingMusterAndLeavesNoSession(t *testing.T) {
	for name, tc := range map[string]struct {
		err      error
		sentinel error
	}{
		"another person's actor": {fmt.Errorf("%w (403 Forbidden)", muster.ErrForbidden), ErrForbidden},
		"malformed binding":      {fmt.Errorf("%w (400 Bad Request): session is required", muster.ErrInvalid), ErrInvalid},
		"unreachable":            {errors.New("muster session bindings (muster:8090): connection refused"), nil},
	} {
		t.Run(name, func(t *testing.T) {
			svc, ctrl, bindings := newBoundSessionFixture(t)
			bindings.BindErr = tc.err
			ctx := asPerson(t.Context(), "admin@lab.local")
			grant := kagenttest.NewSigner(t).Sign(t, "admin@lab.local", 5*time.Minute, kagenttest.WorkspaceGrant())

			_, err := svc.StartSession(ctx, StartSession{Name: "sre", Message: "hello", WorkspaceGrant: grant})
			require.Error(t, err)
			if tc.sentinel != nil {
				require.ErrorIs(t, err, tc.sentinel)
			}
			assert.Contains(t, err.Error(), "muster")
			assert.Contains(t, err.Error(), "was not started")
			assert.NotContains(t, calledMethods(ctrl), "SendStreamingMessage", "no turn ran unbound")
			assert.Contains(t, calledMethods(ctrl), "DeleteSession")
			list, err := svc.ListSessions(ctx, "", "sre", false, "")
			require.NoError(t, err)
			assert.Empty(t, list.Sessions, "the session was deleted again")
		})
	}
}

func TestAFailedBindWhoseDeleteFailsNamesTheSession(t *testing.T) {
	svc, ctrl, bindings := newBoundSessionFixture(t)
	bindings.BindErr = errors.New("connection refused")
	ctrl.Fail["DeleteSession"] = status.Error(codes.Unavailable, "controller unavailable")
	ctx := asPerson(t.Context(), "admin@lab.local")
	grant := kagenttest.NewSigner(t).Sign(t, "admin@lab.local", 5*time.Minute, kagenttest.WorkspaceGrant())

	_, err := svc.StartSession(ctx, StartSession{Name: "sre", Message: "hello", WorkspaceGrant: grant})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "muster")
	assert.Contains(t, err.Error(), "delete it with delete_session")
}

func TestAWorkspaceGrantNeedsMustersBindings(t *testing.T) {
	svc, ctrl, _ := newBoundSessionFixture(t)
	svc.cfg.Bindings = nil
	ctx := asPerson(t.Context(), "admin@lab.local")
	grant := kagenttest.NewSigner(t).Sign(t, "admin@lab.local", 5*time.Minute, kagenttest.WorkspaceGrant())

	_, err := svc.StartSession(ctx, StartSession{Name: "sre", Message: "hello", WorkspaceGrant: grant})
	require.ErrorIs(t, err, ErrUnsupported)
	assert.Contains(t, err.Error(), "muster")
	assert.Empty(t, createRequests(ctrl), "no session was created")
}

func TestDeletingAWorkspaceSessionUnbindsIt(t *testing.T) {
	svc, ctrl, bindings := newBoundSessionFixture(t)
	ctx := asPerson(t.Context(), "admin@lab.local")
	grant := kagenttest.NewSigner(t).Sign(t, "admin@lab.local", 5*time.Minute, kagenttest.WorkspaceGrant())
	started, err := svc.StartSession(ctx, StartSession{Name: "sre", WorkspaceGrant: grant})
	require.NoError(t, err)

	deleted, err := svc.DeleteSession(ctx, sessionID(t, started.Session))
	require.NoError(t, err)
	assert.Empty(t, deleted.Warning)
	require.Len(t, bindings.Unbound, 1)
	assert.Equal(t, callerToken, bindings.Unbound[0].Token)
	assert.Equal(t, bindings.Bound[0].Binding.Actor, bindings.Unbound[0].Binding.Actor)
	methods := calledMethods(ctrl)
	assert.Equal(t, []string{"GetSession", "DeleteSession"}, methods[len(methods)-2:], "the actor is read before kagent forgets it")
}

func TestAMissedUnbindIsAWarningOnTheDelete(t *testing.T) {
	svc, _, bindings := newBoundSessionFixture(t)
	ctx := asPerson(t.Context(), "admin@lab.local")
	grant := kagenttest.NewSigner(t).Sign(t, "admin@lab.local", 5*time.Minute, kagenttest.WorkspaceGrant())
	started, err := svc.StartSession(ctx, StartSession{Name: "sre", WorkspaceGrant: grant})
	require.NoError(t, err)
	bindings.UnbindErr = errors.New("connection refused")

	deleted, err := svc.DeleteSession(ctx, sessionID(t, started.Session))
	require.NoError(t, err, "the session is deleted")
	assert.Contains(t, deleted.Warning, "muster")
	assert.Contains(t, deleted.Warning, "idle TTL")
}

func TestASessionWithoutAnActorAddressIsNotBound(t *testing.T) {
	_, err := sessionBinding(&apiv1.Session{Id: "s", A2AAuthority: "elsewhere.example"}, nil)
	require.ErrorIs(t, err, ErrConflict)
	assert.Contains(t, err.Error(), "muster")
	binding, err := sessionBinding(&apiv1.Session{Id: "s"}, nil)
	require.NoError(t, err)
	assert.Nil(t, binding, "no actor yet: nothing to bind")
}

func TestASessionBindingNamesTheActorAndTheAgentsNamespace(t *testing.T) {
	id := "3ca7d52f-4b84-4586-9db3-413f6bbaa56d"
	binding, err := sessionBinding(&apiv1.Session{
		Id: id,
		Agent: &apiv1.AgentProvenance{
			Ref: &apiv1.ResourceReference{Namespace: "kagent", Name: "sre"},
			Uid: "0b6f9a1e-5c3d-4e7f-8a2b-1c9d0e4f6a7b",
		},
		A2AAuthority: "session-" + id + ".kagent-sre" + actorAuthoritySuffix,
	}, []string{"gitlab", muster.Provider})
	require.NoError(t, err)
	require.Equal(t, &muster.Binding{
		Actor:     muster.ActorID("kagent-sre", "session-"+id),
		Session:   "kagent/" + id,
		Providers: []string{"gitlab", muster.Provider},
	}, binding)
}
