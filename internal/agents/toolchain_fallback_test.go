package agents

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	apiv1alpha1 "github.com/giantswarm/agent-manager/internal/kagent/gen/kagent/api/v1alpha1"
	"github.com/giantswarm/agent-manager/internal/kagent/kagenttest"
)

// refuseOrigin makes the fake controller refuse every tool image that names
// origin, with the kagent controller's own message for an origin outside
// its allowlist.
func refuseOrigin(ctrl *kagenttest.Controller, origin string) {
	ctrl.Prepare = func(_ context.Context, req *apiv1alpha1.CreateSessionRequest) error {
		for _, image := range req.GetToolImages() {
			for _, o := range image.GetEgressDestinations() {
				if o == origin {
					return status.Error(codes.InvalidArgument, fmt.Sprintf(
						"tool image %q names egress origin %q, which this controller does not allow for session tool images", image.GetName(), o+":443"))
				}
			}
		}
		return nil
	}
}

func TestAToolchainNamedWithoutAVersionFallsBackToAnOlderOneTheControllerAllows(t *testing.T) {
	svc, ctrl, _ := newToolchainFixture(t, "")
	svc.cfg.ToolchainCatalog = &fakeCatalog{offers: map[string][]string{"go": {"v0.2.0", "v0.1.0"}}}
	refuseOrigin(ctrl, "https://sum.golang.org")

	started, err := svc.StartSession(asPerson(t.Context(), "admin@lab.local"), StartSession{Name: "sre", RequestID: "r1", Toolchains: []string{"go"}})
	require.NoError(t, err)
	assert.Equal(t, []Toolchain{{Name: "go", Version: "v0.1.0", Image: toolchainImage("go", "0.1.0")}}, started.Toolchains)
	assert.Equal(t, `toolchain go v0.2.0 names egress origin https://sum.golang.org:443, which this installation's kagent controller does not allow: started with v0.1.0 instead`, started.Warning)
	reqs := createRequests(ctrl)
	require.Len(t, reqs, 2, "refused once, then started with the older version")
	assert.Equal(t, toolchainImage("go", "0.2.0"), reqs[0].GetToolImages()[0].GetOci())
	assert.Equal(t, toolchainImage("go", "0.1.0"), reqs[1].GetToolImages()[0].GetOci())
	assert.Equal(t, "r1", reqs[1].GetRequestId(), "the controller refused before recording the request id, so the start keeps it")
}

func TestTheControllersRefusalOfAnOriginStandsWithoutAnOlderVersion(t *testing.T) {
	for name, test := range map[string]struct {
		named  string
		offers []string
		calls  int
	}{
		"named with a version":    {named: "go@0.2.0", offers: []string{"v0.2.0", "v0.1.0"}, calls: 1},
		"no older version":        {named: "go", offers: []string{"v0.2.0"}, calls: 1},
		"every older one refused": {named: "go", offers: []string{"v0.2.0", "v0.1.0"}, calls: 2},
	} {
		t.Run(name, func(t *testing.T) {
			svc, ctrl, reg := newToolchainFixture(t, "")
			if name == "every older one refused" {
				reg.images["go"]["0.1.0"] = reg.images["go"]["0.2.0"]
			}
			svc.cfg.ToolchainCatalog = &fakeCatalog{offers: map[string][]string{"go": test.offers}}
			refuseOrigin(ctrl, "https://sum.golang.org")

			_, err := svc.StartSession(asPerson(t.Context(), "admin@lab.local"), StartSession{Name: "sre", Toolchains: []string{test.named}})
			require.ErrorIs(t, err, ErrInvalid)
			assert.Contains(t, err.Error(), `names egress origin "https://sum.golang.org:443", which this controller does not allow`)
			assert.Len(t, createRequests(ctrl), test.calls)
		})
	}
}

func TestOnlyAnEgressRefusalFallsBack(t *testing.T) {
	svc, ctrl, _ := newToolchainFixture(t, "")
	svc.cfg.ToolchainCatalog = &fakeCatalog{offers: map[string][]string{"go": {"v0.2.0", "v0.1.0"}}}
	ctrl.Prepare = func(context.Context, *apiv1alpha1.CreateSessionRequest) error {
		return status.Error(codes.InvalidArgument, `tool image "go" comes from repository "elsewhere", which this controller does not allow for session tool images`)
	}

	_, err := svc.StartSession(asPerson(t.Context(), "admin@lab.local"), StartSession{Name: "sre", Toolchains: []string{"go"}})
	require.ErrorIs(t, err, ErrInvalid)
	assert.Len(t, createRequests(ctrl), 1)
}

func TestRefusedEgress(t *testing.T) {
	tool, origin, ok := refusedEgress(status.Error(codes.InvalidArgument, `tool image "go" names egress origin "https://storage.googleapis.com:443", which this controller does not allow for session tool images`))
	assert.True(t, ok)
	assert.Equal(t, "go", tool)
	assert.Equal(t, "https://storage.googleapis.com:443", origin)

	for _, err := range []error{
		nil,
		fmt.Errorf("dial tcp: connection refused"),
		status.Error(codes.FailedPrecondition, `tool image "go" names egress origin "https://x:443", which this controller does not allow for session tool images`),
		status.Error(codes.InvalidArgument, "request_id: value length must be at least 1 characters"),
	} {
		_, _, ok := refusedEgress(err)
		assert.False(t, ok, "%v", err)
	}
}
