package api

import (
	"context"
	"net/http"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/agent-manager/internal/agents"
	"github.com/giantswarm/agent-manager/internal/approvalgrants"
	"github.com/giantswarm/agent-manager/internal/muster"
	"github.com/giantswarm/agent-manager/internal/tags/tagstest"
)

// droppingBinder is muster's session bindings with agent-manager's sender
// token, recording each grant drop it is told.
type droppingBinder struct {
	sendingBinder
	mu    sync.Mutex
	drops []string
}

func (b *droppingBinder) DropGrants(_ context.Context, _, agent string, _ []muster.Grant) (muster.DropResult, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.drops = append(b.drops, agent)
	return muster.DropResult{}, nil
}

func (b *droppingBinder) told() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.drops...)
}

// GET /api/v1/agents?readOnly=true, the migration script's discovery, reads
// only: a grant drop an earlier write could not send stays pending, and
// muster is not called. A listing without it sends the drop, as any read
// does.
func TestRESTReadOnlyListingSendsNoPendingSync(t *testing.T) {
	grants := approvalgrants.NewMemoryStore()
	binder := &droppingBinder{}
	svc, _ := newServiceWithPinner(t, true, embeddedChart{}, agents.InProcessPinner(pinner{}), agents.Config{
		DefaultNamespace: "kagent", Version: "test", Tags: tagstest.Rule(), Grants: grants, Bindings: binder,
	})
	gone := approvalgrants.Agent{UID: "uid-gone", Namespace: "kagent", Name: "gone"}
	require.NoError(t, grants.Replace(context.Background(), approvalgrants.Record{Agent: gone, PendingSessionSync: true}))
	pending, err := grants.Get(context.Background(), gone)
	require.NoError(t, err)
	mux := http.NewServeMux()
	NewREST(svc, nil).Register(mux)

	code, body := do(t, mux, http.MethodGet, "/api/v1/agents?namespace=kagent&readOnly=true", nil)
	require.Equal(t, http.StatusOK, code, body)
	assert.Empty(t, binder.told(), "a read-only listing tells muster nothing")
	after, err := grants.Get(context.Background(), gone)
	require.NoError(t, err)
	assert.Equal(t, pending, after, "the pending mark stays for the next read or the sweep")

	code, body = do(t, mux, http.MethodGet, "/api/v1/agents?namespace=kagent", nil)
	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, []string{"kagent/gone"}, binder.told(), "a listing sends the pending drop")
}
