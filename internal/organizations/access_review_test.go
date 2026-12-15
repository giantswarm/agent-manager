package organizations

import (
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/giantswarm/agent-manager/internal/kube"
)

// Reviews are decided as the API server decides a webhook authorizer's
// answer (mcp-toolkit k8s.ReviewDecision): allowed passes even beside an
// evaluation error, denied or neither refuses, and allowed beside denied,
// which the SubjectAccessReview API rules out, is a failed review.
func TestOrganizationReviewsAreDecidedAsTheAPIServerDoes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		allowed bool
		// failed: the review is not a decision.
		failed bool
	}{
		{name: "allowed", allowed: true},
		{name: "denied"},
		{name: "allowed beside an evaluation error", allowed: true},
		{name: "contradictory", failed: true},
		{name: "expired caller", failed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			typed := kubefake.NewClientset()
			typed.PrependReactor("create", "selfsubjectaccessreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
				if tc.name == "expired caller" {
					return true, nil, apierrors.NewUnauthorized("expired")
				}
				review := action.(k8stesting.CreateAction).GetObject().(*authorizationv1.SelfSubjectAccessReview)
				require.Equal(t, "organization", review.Spec.ResourceAttributes.Namespace)
				require.Equal(t, "list", review.Spec.ResourceAttributes.Verb)
				review.Status.Allowed = tc.name != "denied"
				review.Status.Denied = tc.name == "denied" || tc.name == "contradictory"
				if tc.name == "allowed beside an evaluation error" {
					review.Status.EvaluationError = "webhook unavailable"
				}
				return true, review, nil
			})
			client := kube.FromInterfaces(nil, typed, nil)
			allowed, err := reviewAccess(t.Context(), client, access{namespace: "organization", verb: "list", resource: "agents"})
			require.Equal(t, tc.allowed, allowed)
			if tc.failed {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			service := &Service{log: slog.New(slog.DiscardHandler)}
			allowed, known, err := service.allowed(t.Context(), client, authorizationv1.ResourceAttributes{Namespace: "organization", Verb: "list", Resource: "agents"})
			require.Equal(t, tc.allowed, allowed)
			require.Equal(t, !tc.failed, known)
			if tc.name == "expired caller" {
				require.ErrorIs(t, err, errTokenRefused)
			} else {
				require.NoError(t, err)
			}
		})
	}
}
