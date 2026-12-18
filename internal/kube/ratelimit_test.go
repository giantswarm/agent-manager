package kube

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	toolkitk8s "github.com/giantswarm/mcp-toolkit/k8s"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	"k8s.io/client-go/rest"

	"github.com/giantswarm/agent-manager/internal/idtoken"
)

// Under client-go's default limit (5 a second, burst 10) the 60
// SelfSubjectAccessReviews list_organizations asks for 20 organizations wait
// 10 s in the client before the API server sees them.
func TestACallerClientSendsSixtyReviewsWithoutWaiting(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var review authorizationv1.SelfSubjectAccessReview
		_ = json.NewDecoder(r.Body).Decode(&review)
		review.Status.Allowed = true
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(review)
	}))
	defer srv.Close()
	base, err := fromRESTConfig(&rest.Config{Host: srv.URL})
	require.NoError(t, err)
	c, err := NewCallerProvider(base, nil).Client(idtoken.ContextWith(t.Context(), "token"))
	require.NoError(t, err)

	g, ctx := errgroup.WithContext(t.Context())
	g.SetLimit(8)
	start := time.Now()
	for range 60 {
		g.Go(func() error {
			return toolkitk8s.RequireAllowed(ctx, (&toolkitk8s.Clients{Clientset: c.Typed()}).Authorizer(), authorizer.AttributesRecord{Verb: "list", Resource: "agents", ResourceRequest: true})
		})
	}
	require.NoError(t, g.Wait())
	assert.Less(t, time.Since(start), 2*time.Second)
}

func TestAConfiguredRateLimitIsKept(t *testing.T) {
	cfg := &rest.Config{Host: "https://example.invalid", QPS: 7, Burst: 9}
	c, err := fromRESTConfig(cfg)
	require.NoError(t, err)
	assert.Equal(t, float32(7), c.restCfg.QPS)
	assert.Equal(t, 9, c.restCfg.Burst)

	defaulted, err := fromRESTConfig(&rest.Config{Host: "https://example.invalid"})
	require.NoError(t, err)
	assert.Equal(t, float32(clientQPS), defaulted.restCfg.QPS)
	assert.Equal(t, clientBurst, defaulted.restCfg.Burst)
}
