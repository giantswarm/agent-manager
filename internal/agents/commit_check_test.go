package agents

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

const refusedForYou = "commit mode opens the pull request only for a change the cluster accepts from you"

// refuseDryRun makes the API server refuse the caller's dry run of kind, an
// applied object's kind or a deleted object's resource, as RBAC refuses a
// person without that right.
func refuseDryRun(f *fixture, kind string) {
	f.dryRuns.Refuse = func(u *unstructured.Unstructured) error {
		if u.GetKind() == kind {
			return apierrors.NewForbidden(schema.GroupResource{Resource: kind}, u.GetName(), errors.New("RBAC: access denied"))
		}
		return nil
	}
}

// Flux applies the merge of a commit-mode pull request with its own
// identity, so a create, an update or a delete of an agent in mode commit
// asks the cluster first whether it accepts the change from the caller
// (giantswarm/giantswarm#39756): a caller who may not write the release, or
// delete it where the Kustomization prunes, gets forbidden, naming the
// object, and no pull request, in a dry run or not. Where the Kustomization
// does not prune, the merge deletes nothing, and the delete's pull request
// opens.
func TestCommitWritesCheckTheCaller(t *testing.T) {
	create := func(ctx context.Context, f *fixture, dryRun bool) error {
		_, err := f.svc.Create(ctx, Spec{Name: "sre", ModelConfig: "default-model-config", Toolset: []string{"preset:read-only"}, WriteOptions: WriteOptions{Mode: ModeCommit, DryRun: dryRun}})
		return err
	}
	update := func(ctx context.Context, f *fixture, dryRun bool) error {
		_, err := f.svc.Update(ctx, Update{Name: "gitops", Description: str("reviews"), WriteOptions: WriteOptions{Mode: ModeCommit, DryRun: dryRun}})
		return err
	}
	remove := func(ctx context.Context, f *fixture, dryRun bool) error {
		_, err := f.svc.Delete(ctx, In(""), "gitops", false, "", WriteOptions{Mode: ModeCommit, DryRun: dryRun})
		return err
	}
	for _, tc := range []struct {
		name    string
		prune   bool
		write   func(ctx context.Context, f *fixture, dryRun bool) error
		refuse  string
		refused string
	}{
		{"create", true, create, "HelmRelease", "apply HelmRelease kagent/sre"},
		{"update", true, update, "HelmRelease", "apply HelmRelease kagent/gitops"},
		{"delete, where the Kustomization prunes", true, remove, "helmreleases", "prune HelmRelease kagent/gitops"},
		{"delete, where the Kustomization does not prune", false, remove, "helmreleases", ""},
	} {
		for _, dryRun := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, dry run %t", tc.name, dryRun), func(t *testing.T) {
				f, fake, ctx := gitOpsFixture(t, tc.prune)
				refuseDryRun(f, tc.refuse)

				err := tc.write(ctx, f, dryRun)
				if tc.refused == "" {
					require.NoError(t, err)
					if !dryRun {
						assert.Len(t, fake.PullRequests(), 1)
					}
					return
				}
				require.ErrorIs(t, err, ErrForbidden)
				assert.Contains(t, err.Error(), tc.refused)
				assert.Contains(t, err.Error(), refusedForYou)
				assert.Empty(t, fake.PullRequests())
			})
		}
	}
}

// A create in mode commit dry-runs the chart source as the caller only where
// its pull request changes the chart source's file: a file that already
// holds the composed chart source, or a chart source the namespace has live
// and git does not carry, changes nothing the caller would be refused.
func TestCommitCreateChecksTheChartSourceOnlyWhereItChangesIt(t *testing.T) {
	const file = "agents/agent-manager/agent.yaml"
	const older = "apiVersion: source.toolkit.fluxcd.io/v1\nkind: OCIRepository\nmetadata:\n  name: agent\n  namespace: kagent\n"
	for _, tc := range []struct {
		name string
		// content replaces the chart source's file in git; nil removes it.
		content []byte
		keep    bool
		refused bool
	}{
		{name: "the file holds the composed chart source", keep: true},
		{name: "the file holds another chart source", content: []byte(older), refused: true},
		{name: "the namespace has the chart source, git does not"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, fake, ctx := gitOpsFixture(t, true)
			if !tc.keep {
				require.NoError(t, fake.Commit(ctx, fleetRepo, "main", "hand-made", map[string][]byte{file: tc.content}))
			}
			refuseDryRun(f, "OCIRepository")

			_, err := f.svc.Create(ctx, Spec{Name: "sre", ModelConfig: "default-model-config", Toolset: []string{"preset:read-only"}, WriteOptions: WriteOptions{Mode: ModeCommit}})
			if tc.refused {
				require.ErrorIs(t, err, ErrForbidden)
				assert.Contains(t, err.Error(), "apply OCIRepository kagent/agent")
				assert.Empty(t, fake.PullRequests())
				return
			}
			require.NoError(t, err)
			assert.Len(t, fake.PullRequests(), 1)
			for _, d := range f.dryRuns.Received() {
				assert.NotEqual(t, "OCIRepository", d.Object.GetKind(), "the chart source is not dry-run")
			}
		})
	}
}

// An update in mode commit whose release file git already holds as the
// update writes it, as after a merge that Flux has not applied yet, changes
// nothing that Flux applies: it opens no pull request, and the release is not
// dry-run, so a caller whom the cluster would refuse it is not refused.
func TestCommitUpdateThatGitHoldsAlreadyChecksNothing(t *testing.T) {
	const file = "agents/agent-manager/gitops.yaml"
	f, fake, ctx := gitOpsFixture(t, true)
	upd := Update{Name: "gitops", Description: str("reviews"), WriteOptions: WriteOptions{Mode: ModeCommit, DryRun: true}}
	planned, err := f.svc.Update(ctx, upd)
	require.NoError(t, err)
	require.NoError(t, fake.Commit(ctx, fleetRepo, "main", "merged", map[string][]byte{file: []byte(planned.Manifests.HelmRelease)}))
	refuseDryRun(f, "HelmRelease")

	upd.DryRun = false
	res, err := f.svc.Update(ctx, upd)
	require.NoError(t, err)
	assert.Empty(t, res.Commit.PullRequest)
	assert.Empty(t, fake.PullRequests())
}
