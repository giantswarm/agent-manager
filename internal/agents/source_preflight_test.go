package agents

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/giantswarm/gitops-commit/forge"
	"github.com/giantswarm/gitops-commit/forge/forgetest"
	"github.com/giantswarm/mcp-oauth/handler"
	"github.com/giantswarm/mcp-oauth/providers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stesting "k8s.io/client-go/testing"

	"github.com/giantswarm/agent-manager/internal/chart"
	"github.com/giantswarm/agent-manager/internal/idtoken"
	"github.com/giantswarm/agent-manager/internal/skillmanager"
	"github.com/giantswarm/agent-manager/internal/skills"
	"github.com/giantswarm/agent-manager/internal/sourceevidence"
)

// proposedSource is an unlisted private repository: the person and the
// runtime App read it, the shared credential does not cover it yet.
const proposedSource = "https://github.com/example/proposed-skills"

// ociSkill is an OCI skill by digest: no credential, but bound by evidence.
const ociSkill = "gsoci.azurecr.io/s@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

type runtimeApp struct {
	hidden map[string]bool
	calls  []string
}

func (r *runtimeApp) RequireRuntimeReadable(_ context.Context, repoURL, commit, path string) error {
	r.calls = append(r.calls, repoURL+"@"+commit+":"+path)
	if r.hidden[repoURL] {
		return skills.ErrRuntimeInaccessible
	}
	return nil
}

type evidenceStore struct{ records []sourceevidence.Evidence }

func (e *evidenceStore) Put(_ context.Context, ev sourceevidence.Evidence) error {
	e.records = append(e.records, ev)
	return nil
}

// testMergeForge is the fake remote answering an open pull request's test
// merge as GitHub does: the merge of the head into the base from their merge
// base, over the whole repository, readable at its own commit. A file both
// sides changed differently conflicts unless resolve, standing in for Git's
// line-level merge, merges it.
type testMergeForge struct {
	*forgetest.Remote
	resolve func(path string, origin, head, base []byte) ([]byte, bool)
	merges  map[string]map[string][]byte
	asked   int
}

func (m *testMergeForge) TestMerge(ctx context.Context, repo forge.Repository, number int) (TestMerge, error) {
	m.asked++
	var pr forge.PullRequest
	for _, p := range m.PullRequests() {
		if p.Number == number {
			pr = p.PullRequest
		}
	}
	head, err := m.Head(ctx, repo, pr.Head)
	if err != nil {
		return TestMerge{}, err
	}
	base, err := m.Head(ctx, repo, pr.Base)
	if err != nil {
		return TestMerge{}, err
	}
	origin, err := m.mergeBase(repo, base, head)
	if err != nil {
		return TestMerge{}, err
	}
	read := func(rev, path string) ([]byte, bool) {
		content, err := m.Remote.ReadFile(ctx, repo, rev, path)
		return content, err == nil
	}
	paths := map[string]bool{}
	for p := range m.Files(repo, pr.Head) {
		paths[p] = true
	}
	for p := range m.Files(repo, pr.Base) {
		paths[p] = true
	}
	merged := map[string][]byte{}
	clean := true
	for p := range paths {
		h, hok := read(head, p)
		b, bok := read(base, p)
		o, ook := read(origin, p)
		same := func(x []byte, xok bool, y []byte, yok bool) bool { return xok == yok && string(x) == string(y) }
		switch {
		case same(h, hok, b, bok), same(b, bok, o, ook):
			if hok {
				merged[p] = h
			}
		case same(h, hok, o, ook):
			if bok {
				merged[p] = b
			}
		default:
			var ok bool
			if m.resolve != nil && hok && bok && ook {
				merged[p], ok = m.resolve(p, o, h, b)
			}
			clean = clean && ok
		}
	}
	sha := "test-merge-" + base + "-" + head
	if m.merges == nil {
		m.merges = map[string]map[string][]byte{}
	}
	m.merges[sha] = merged
	return TestMerge{Mergeable: &clean, SHA: sha, Parents: []string{base, head}}, nil
}

func (m *testMergeForge) ReadFile(ctx context.Context, repo forge.Repository, ref, path string) ([]byte, error) {
	if files, ok := m.merges[ref]; ok {
		content, ok := files[path]
		if !ok {
			return nil, fmt.Errorf("%w: %s", forge.ErrFileNotFound, path)
		}
		return content, nil
	}
	return m.Remote.ReadFile(ctx, repo, ref, path)
}

func (m *testMergeForge) ListFiles(ctx context.Context, repo forge.Repository, ref, dir string) ([]string, error) {
	files, ok := m.merges[ref]
	if !ok {
		return m.Remote.ListFiles(ctx, repo, ref, dir)
	}
	prefix := strings.TrimSuffix(dir, "/") + "/"
	var out []string
	for p := range files {
		if dir == "" || strings.HasPrefix(p, prefix) {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out, nil
}

// mergeBase is the merge base of base and head from the history of the base
// and of every pull request's head.
func (m *testMergeForge) mergeBase(repo forge.Repository, base, head string) (string, error) {
	parents := map[string][]string{}
	branches := []string{"main"}
	for _, pr := range m.PullRequests() {
		branches = append(branches, pr.Head)
	}
	for _, b := range branches {
		for _, c := range m.Commits(repo, b) {
			parents[c.SHA] = []string{c.Parent, c.MergeParent}
		}
	}
	ancestors := map[string]bool{}
	for stack := []string{head}; len(stack) > 0; {
		s := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if s == "" || ancestors[s] {
			continue
		}
		ancestors[s] = true
		stack = append(stack, parents[s]...)
	}
	seen := map[string]bool{}
	for queue := []string{base}; len(queue) > 0; queue = queue[1:] {
		s := queue[0]
		if s == "" || seen[s] {
			continue
		}
		if ancestors[s] {
			return s, nil
		}
		seen[s] = true
		queue = append(queue, parents[s]...)
	}
	return "", nil
}

func preflightFixture(t *testing.T, mode string) (*fixture, *forgetest.Remote, context.Context, *runtimeApp, *evidenceStore) {
	t.Helper()
	f, remote, _ := organizationFixture(t)
	merges := &testMergeForge{Remote: remote}
	f.svc.cfg.GitHub = func(string) (GitHubRemote, error) { return merges, nil }
	sharedSourcesFixture(t, f)
	f.svc.cfg.Compose.SharedSkillsSources = append(f.svc.cfg.Compose.SharedSkillsSources, NormalizeSkillSourceURL(privateSkillsRepo))
	app := &runtimeApp{hidden: map[string]bool{}}
	store := &evidenceStore{}
	f.svc.cfg.SourceRuntime, f.svc.cfg.SourceEvidence = app, store
	f.svc.cfg.OrganizationIdentity = func(_ context.Context, ns string) (sourceevidence.Organization, error) {
		return sourceevidence.Organization{Name: "pay", UID: "org-uid", Namespace: ns}, nil
	}
	mustCreate(t, f, ociGVR, ociRepository(orgNS, DefaultChartSemver))
	if mode == ModeCommit {
		remote.AddBranch(orgRepo, "main", map[string][]byte{orgContent + "/kustomization.yaml": []byte("resources: []\n")})
	}
	return f, remote, asPerson(context.Background(), "jane@example.com"), app, store
}

func createSpec(mode string, skillList Skills) Spec {
	return Spec{Location: In(orgNS), Name: "new-agent", ModelConfig: "own", Toolset: []string{"preset:read-only"}, Skills: skillList, WriteOptions: WriteOptions{Mode: mode}}
}

func denyWrites(f *fixture) {
	f.typed.PrependReactor("create", "selfsubjectaccessreviews", func(a k8stesting.Action) (bool, runtime.Object, error) {
		review := a.(k8stesting.CreateAction).GetObject().(*authorizationv1.SelfSubjectAccessReview)
		review.Status.Allowed = false
		return true, review, nil
	})
}

// Every refusal of a private source leaves the agent, Git, the evidence and
// the shared credential Secret as they were, in both modes; a source that
// passed every check but has no runtime credential yet is pending.
func TestPrivateSourcePreflightRefusalMatrix(t *testing.T) {
	cases := map[string]struct {
		source  string
		setup   func(*fixture, *runtimeApp)
		want    error
		pending bool
	}{
		"no organization write":      {source: skillsRepo, setup: func(f *fixture, _ *runtimeApp) { denyWrites(f) }, want: ErrForbidden},
		"no personal read":           {source: privateSkillsRepo, want: ErrForbidden},
		"runtime app cannot read":    {source: skillsRepo, setup: func(_ *fixture, app *runtimeApp) { app.hidden[skillsRepo] = true }, want: ErrForbidden},
		"pending runtime credential": {source: proposedSource, want: ErrSourcePending, pending: true},
	}
	for _, mode := range []string{ModeApply, ModeCommit} {
		for name, c := range cases {
			t.Run(mode+"/"+name, func(t *testing.T) {
				f, remote, ctx, app, store := preflightFixture(t, mode)
				if c.setup != nil {
					c.setup(f, app)
				}
				beforeGit := remote.Files(orgRepo, "main")
				f.dyn.ClearActions()
				f.typed.ClearActions()
				_, err := f.svc.Create(ctx, createSpec(mode, Skills{{Name: "private", Git: &GitSkill{URL: c.source, Commit: tagHead}}}))
				require.ErrorIs(t, err, c.want)
				assert.NotContains(t, err.Error(), "Not Found")
				noPersistentWrites(t, f.dyn.Actions())
				noPersistentWrites(t, f.typed.Actions())
				assert.Empty(t, remote.PullRequests())
				assert.Equal(t, beforeGit, remote.Files(orgRepo, "main"))
				credentialUnchanged(t, f)
				if c.pending {
					require.Len(t, store.records, 1, "the validation of a pending source is recorded")
					assert.True(t, store.records[0].Pending())
					view, err := sourceevidence.Proposal(store.records[0])
					require.NoError(t, err)
					assert.Equal(t, mode, view["proposed.mode"])
					assert.Equal(t, "new-agent", view["proposed.release"])
					assert.Equal(t, "pending", view["proposed.skill.0.access"])
					assert.Equal(t, tagHead, view["proposed.skill.0.commit"])
					assert.Empty(t, sourceevidence.Projection(store.records[0]).Sources, "a pending source adds no admission scope")
				} else {
					assert.Empty(t, store.records)
				}
			})
		}
	}
}

// The runtime App's refusal names the entry, never the repository or what
// GitHub answered, and no caller token is tried instead.
func TestPrivateSourceRuntimeRefusalDisclosesNothing(t *testing.T) {
	f, _, ctx, app, _ := preflightFixture(t, ModeApply)
	app.hidden[skillsRepo] = true
	_, err := f.svc.Create(ctx, createSpec(ModeApply, Skills{{Name: "private", Path: "runbooks", Git: &GitSkill{URL: skillsRepo, Commit: tagHead}}}))
	require.ErrorIs(t, err, ErrForbidden)
	assert.NotContains(t, err.Error(), "agent-skills")
	assert.Contains(t, err.Error(), "skills[0]")
	assert.Equal(t, []string{skillsRepo + "@" + tagHead + ":runbooks"}, app.calls, "checked at its pin and path, once")
}

// A successful preflight stores evidence bound to the full proposal; a dry
// run stores none; a public source needs no private check.
func TestPrivateSourcePreflightStoresBoundEvidence(t *testing.T) {
	for _, mode := range []string{ModeApply, ModeCommit} {
		t.Run(mode, func(t *testing.T) {
			f, _, ctx, app, store := preflightFixture(t, mode)
			list := Skills{
				{Name: "private", Path: "runbooks", Git: &GitSkill{URL: skillsRepo, Commit: tagHead}},
				{Name: "public", Git: &GitSkill{URL: publicSource, Commit: mainHead}},
				{Name: "kubectl", OCI: ociSkill},
			}
			dry := createSpec(mode, list)
			dry.DryRun = true
			_, err := f.svc.Create(ctx, dry)
			require.NoError(t, err)
			assert.Empty(t, store.records, "a dry run stores no evidence")

			_, err = f.svc.Create(ctx, createSpec(mode, list))
			require.NoError(t, err)
			require.Len(t, store.records, 1)
			e := store.records[0]
			assert.Equal(t, sourceevidence.Organization{Name: "pay", UID: "org-uid", Namespace: orgNS}, e.Organization)
			assert.Equal(t, sourceevidence.Agent{Namespace: orgNS, Name: "new-agent"}, e.Agent)
			assert.Equal(t, "create", e.Operation)
			assert.Equal(t, mode, e.Mode)
			assert.Equal(t, "jane@example.com", e.Writer)
			assert.Equal(t, []sourceevidence.Source{
				{Kind: sourceevidence.KindSkill, Name: "kubectl", OCI: ociSkill, Access: sourceevidence.AccessOCI},
				{Kind: sourceevidence.KindSkill, Name: "private", Repository: NormalizeSkillSourceURL(skillsRepo), Path: "runbooks", Commit: tagHead, CredentialRef: sharedCredentialName, Access: sourceevidence.AccessShared},
				{Kind: sourceevidence.KindSkill, Name: "public", Repository: NormalizeSkillSourceURL(publicSource), Commit: mainHead, Access: sourceevidence.AccessPublic},
			}, e.Sources, "every effective source, in canonical order")
			assert.Equal(t, []sourceevidence.AdmissionSource{{Repository: NormalizeSkillSourceURL(skillsRepo), CredentialRef: sharedCredentialName}}, sourceevidence.Projection(e).Sources)
			view, err := sourceevidence.Proposal(e)
			require.NoError(t, err)
			assert.Equal(t, "private", view["proposed.skill.0.name"])
			assert.Equal(t, sharedCredentialName, view["proposed.skill.0.credentialRef"])
			assert.Equal(t, "public", view["proposed.skill.1.name"])
			assert.Equal(t, ociSkill, view["proposed.skill.2.oci"])
			// The rendered Agent, credential reference included, is validated
			// by the API server's dry run, not by a local copy of its rules.
			agent := f.dryRuns.last("Agent")
			require.NotNil(t, agent, "the rendered Agent is dry-run")
			assert.Contains(t, ToYAML(agent), sharedCredentialName)
			for _, call := range app.calls {
				assert.NotContains(t, call, publicSource, "a public source needs no private grant")
			}
		})
	}
}

// The evidence names the writer by a verified identity only: an email the
// identity provider did not verify is not taken, the subject is.
func TestPrivateSourceEvidenceNamesTheVerifiedWriter(t *testing.T) {
	f, _, _, _, store := preflightFixture(t, ModeApply)
	ctx := idtoken.ContextWith(handler.ContextWithUserInfo(context.Background(), &providers.UserInfo{ID: "dex-jane", Email: "admin@example.com"}), callerToken)
	_, err := f.svc.Create(ctx, createSpec(ModeApply, Skills{{Name: "private", Git: &GitSkill{URL: skillsRepo, Commit: tagHead}}}))
	require.NoError(t, err)
	require.Len(t, store.records, 1)
	assert.Equal(t, "dex-jane", store.records[0].Writer)
}

// A private source is admitted only on the API server's answer for the
// Agent that names it: where the caller's RBAC leaves the Agent's dry run to
// Flux, a write with a private source is refused, in both modes, and nothing
// is written or recorded.
func TestPrivateSourceNeedsTheAgentDryRun(t *testing.T) {
	// The Agent, and every other object the chart renders (with a
	// connector, a RemoteMCPServer), need the API server's answer.
	for _, kind := range []string{"Agent", "RemoteMCPServer"} {
		for _, mode := range []string{ModeApply, ModeCommit} {
			t.Run(kind+"/"+mode, func(t *testing.T) {
				f, remote, ctx, _, store := preflightFixture(t, mode)
				resource := strings.ToLower(kind) + "s"
				f.dryRuns.Refuse = func(obj *unstructured.Unstructured) error {
					if obj.GetKind() != kind {
						return nil
					}
					return apierrors.NewForbidden(schema.GroupResource{Group: "kagent.dev", Resource: resource}, obj.GetName(), errors.New("denied"))
				}
				f.typed.PrependReactor("create", "selfsubjectaccessreviews", func(a k8stesting.Action) (bool, runtime.Object, error) {
					review := a.(k8stesting.CreateAction).GetObject().(*authorizationv1.SelfSubjectAccessReview)
					review.Status.Allowed = review.Spec.ResourceAttributes.Resource != resource
					return true, review, nil
				})
				beforeGit := remote.Files(orgRepo, "main")
				f.dyn.ClearActions()
				spec := createSpec(mode, Skills{{Name: "private", Git: &GitSkill{URL: skillsRepo, Commit: tagHead}}})
				spec.Toolset = []string{"server:github"}
				_, err := f.svc.Create(ctx, spec)
				require.ErrorIs(t, err, ErrInvalid)
				assert.Contains(t, err.Error(), kind+" ")
				assert.Contains(t, err.Error(), "private skill sources need the API server's admission answer for every rendered object")
				noPersistentWrites(t, f.dyn.Actions())
				assert.Empty(t, remote.PullRequests())
				assert.Equal(t, beforeGit, remote.Files(orgRepo, "main"))
				assert.Empty(t, store.records)

				// A public source needs no admission answer: the object is
				// left to Flux as before.
				spec.Skills = Skills{{Name: "public", Git: &GitSkill{URL: publicSource, Commit: tagHead}}}
				_, err = f.svc.Create(ctx, spec)
				require.NoError(t, err)
			})
		}
	}
}

// Persisting evidence never widens the runtime credential: after a pending
// proposal, renewal still issues for the configured repositories only.
func TestPendingEvidenceCausesNoIssuance(t *testing.T) {
	f, _, ctx, _, _ := preflightFixture(t, ModeApply)
	issuer := &recordingTokens{sharedRequestTokens: sharedRequestTokens{token: "shared-test-token", repositories: []string{"agent-skills"}}}
	f.svc.cfg.SharedSkillsSecret = skills.NewSharedSecret(issuer, f.typed, sharedCredentialName, 1,
		func(context.Context) ([]string, error) { return []string{orgNS}, nil }, nil)
	// The real store on the cluster's ConfigMaps: renewal runs with the
	// pending record present where it is kept.
	maps := f.typed.CoreV1().ConfigMaps("agent-manager")
	params := f.typed.CoreV1().ConfigMaps("source-parameters")
	f.svc.cfg.SourceEvidence = sourceevidence.NewConfigMapStore(maps).WithParameters(params)
	_, err := f.svc.Create(ctx, createSpec(ModeApply, Skills{{Name: "proposed", Git: &GitSkill{URL: proposedSource, Commit: tagHead}}}))
	require.ErrorIs(t, err, ErrSourcePending)
	stored, err := maps.List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, stored.Items, 1)
	assert.Contains(t, stored.Items[0].Data[sourceevidence.EvidenceKey], "proposed-skills")
	view, err := params.Get(ctx, sourceevidence.ParameterName(sourceevidence.Agent{Namespace: orgNS, Name: "new-agent"}), metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, "pending", view.Data["proposed.skill.0.access"])
	assert.NotContains(t, view.Data, "active.state")
	assert.NotContains(t, view.Data, "active.publication")
	assert.Zero(t, issuer.tokens, "persisting pending evidence requests no token")
	require.NoError(t, f.svc.cfg.SharedSkillsSecret.Refresh(ctx))
	assert.Positive(t, issuer.tokens, "renewal requests a token")
	for _, scope := range issuer.scopes {
		assert.Equal(t, []string{"agent-skills"}, scope, "renewal requests the configured scope only")
	}
	secret, err := f.typed.CoreV1().Secrets(orgNS).Get(ctx, sharedCredentialName, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, "agent-skills", secret.Annotations[skills.SharedSecretRepositoriesAnnotation])
	assert.NotContains(t, secret.Annotations[skills.SharedSecretRepositoriesAnnotation], "proposed")
}

func TestSharedRenewalIgnoresEvidenceAfterRepositoryWithdrawal(t *testing.T) {
	f, _, ctx, _, _ := preflightFixture(t, ModeApply)
	makeIssuer := func(tokens *recordingTokens, generation int64) *skills.SharedSecret {
		return skills.NewSharedSecret(tokens, f.typed, sharedCredentialName, generation,
			func(context.Context) ([]string, error) { return []string{orgNS}, nil }, nil)
	}
	old := &recordingTokens{sharedRequestTokens: sharedRequestTokens{token: "broad-token", repositories: []string{"agent-skills", "withdrawn"}}}
	require.NoError(t, makeIssuer(old, 2).Refresh(ctx))

	maps := f.typed.CoreV1().ConfigMaps("agent-manager")
	store := sourceevidence.NewConfigMapStore(maps)
	f.svc.cfg.SourceEvidence = store
	org := sourceevidence.Organization{Name: "pay", UID: "org-uid", Namespace: orgNS}
	put := func(name, commit string, at time.Time) {
		t.Helper()
		source := sourceevidence.Source{Kind: sourceevidence.KindSkill, Name: "private",
			Repository: "https://github.com/example/withdrawn", Commit: commit, Access: sourceevidence.AccessShared, CredentialRef: sharedCredentialName}
		config, err := sourceevidence.ConfigDigest(map[string]any{"pin": commit})
		require.NoError(t, err)
		proposal := sourceevidence.New(org, sourceevidence.Agent{Namespace: orgNS, Name: name},
			"create", ModeCommit, "writer@example.com", config, []sourceevidence.Source{source}, at)
		require.NoError(t, store.Put(ctx, proposal))
	}
	now := time.Now()
	put("expired", tagHead, now.Add(-2*sourceevidence.ProposalTTL))
	put("abandoned", tagHead, now)
	put("replacement", tagHead, now.Add(-time.Minute))
	put("replacement", featureHead, now)
	proposals, err := maps.List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, proposals.Items, 3, "the newer proposal supersedes the older one")
	for _, proposal := range proposals.Items {
		assert.Contains(t, proposal.Data[sourceevidence.EvidenceKey], "withdrawn")
	}

	narrow := &recordingTokens{sharedRequestTokens: sharedRequestTokens{token: "narrow-token", repositories: []string{"agent-skills"}}}
	require.NoError(t, makeIssuer(narrow, 3).Refresh(ctx))
	require.NotEmpty(t, narrow.scopes)
	for _, scope := range narrow.scopes {
		assert.Equal(t, []string{"agent-skills"}, scope)
	}
	secret, err := f.typed.CoreV1().Secrets(orgNS).Get(ctx, sharedCredentialName, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, "agent-skills", secret.Annotations[skills.SharedSecretRepositoriesAnnotation])
	assert.Equal(t, base64.StdEncoding.EncodeToString([]byte("x-access-token:narrow-token")), string(secret.Data[skills.BootSecretKey]))
	stored, err := maps.List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	assert.ElementsMatch(t, proposals.Items, stored.Items, "the stale proposals were still present during renewal")
}

// recordingTokens is a scoped issuer that records each token request and
// the repository scope it is asked for at that moment.
type recordingTokens struct {
	sharedRequestTokens
	tokens int
	scopes [][]string
}

func (r *recordingTokens) TokenValidFor(ctx context.Context, d time.Duration) (string, time.Time, error) {
	r.tokens++
	r.scopes = append(r.scopes, slices.Clone(r.Repositories()))
	return r.sharedRequestTokens.TokenValidFor(ctx, d)
}

// A merged update checks every remaining private source, unchanged ones
// included; removing a source the person can no longer read, and deleting
// the agent, need no read of it.
func TestPrivateSourceUpdateChecksRemainingSourcesOnly(t *testing.T) {
	for _, mode := range []string{ModeApply, ModeCommit} {
		t.Run(mode, func(t *testing.T) {
			f, remote, ctx, app, _ := preflightFixture(t, mode)
			values := BuildValues(Spec{Name: "existing", ModelConfig: "own", Toolset: []string{"preset:read-only"}, Skills: Skills{
				{Name: "lost", Git: &GitSkill{URL: privateSkillsRepo, Commit: tagHead}},
				{Name: "kept", Git: &GitSkill{URL: skillsRepo, Commit: tagHead}},
			}}, f.svc.cfg.Compose)
			seedSharedAgent(t, f, remote, mode, values)

			_, err := f.svc.Update(ctx, Update{Location: In(orgNS), Name: "existing", Description: str("changed"), WriteOptions: WriteOptions{Mode: mode}})
			require.ErrorIs(t, err, ErrForbidden, "an unchanged entry is checked again")

			kept := Skills{{Name: "kept", Git: &GitSkill{URL: skillsRepo, Commit: tagHead}}}
			app.calls = nil
			_, err = f.svc.Update(ctx, Update{Location: In(orgNS), Name: "existing", Skills: &kept, WriteOptions: WriteOptions{Mode: mode}})
			require.NoError(t, err, "removal needs no read of the removed source")
			assert.Equal(t, []string{skillsRepo + "@" + tagHead + ":"}, app.calls, "the remaining private source is checked")

			if mode == ModeApply {
				_, err = f.svc.Delete(ctx, In(orgNS), "existing", false, "", WriteOptions{})
				require.NoError(t, err)
			}
		})
	}
}

// staleResolver is a resolver that caches a public verdict for a repository
// made private since: its cached RequireReadable passes, a fresh read
// refuses.
type staleResolver struct{ *fakePinner }

func (staleResolver) RequireReadable(context.Context, string) error { return nil }
func (staleResolver) RequireReadableFresh(_ context.Context, repoURL string) error {
	return fmt.Errorf("%w: %s is private", skills.ErrNotReadable, repoURL)
}

// cacheOnlyResolver can answer from its cache only: no RequireReadableFresh.
type stalePrivateResolver struct{ *fakePinner }

func (stalePrivateResolver) RequireReadable(context.Context, string) error {
	return skills.ErrNotReadable
}

type cacheOnlyResolver struct{ p *fakePinner }

func (cacheOnlyResolver) RequireReadable(context.Context, string) error { return nil }
func (r cacheOnlyResolver) GitHead(ctx context.Context, repoURL, ref string) (string, error) {
	return r.p.GitHead(ctx, repoURL, ref)
}
func (r cacheOnlyResolver) OCIDigest(ctx context.Context, ref string) (string, error) {
	return r.p.OCIDigest(ctx, ref)
}

// The personal read of a private source never rests on a cached verdict:
// through the in-process pinner, a resolver that still holds a public answer
// for a repository made private is asked afresh, and one that cannot be
// asked afresh refuses; the write is refused in both modes with nothing
// written.
func TestPrivateSourcePersonalReadIsNotCached(t *testing.T) {
	resolvers := map[string]func(*fakePinner) SourceResolver{
		"made private": func(p *fakePinner) SourceResolver { return staleResolver{p} },
		"cache only":   func(p *fakePinner) SourceResolver { return cacheOnlyResolver{p} },
	}
	for _, mode := range []string{ModeApply, ModeCommit} {
		for name, resolver := range resolvers {
			t.Run(mode+"/"+name, func(t *testing.T) {
				testPersonalReadIsNotCached(t, mode, resolver)
			})
		}
	}
}

func testPersonalReadIsNotCached(t *testing.T, mode string, resolver func(*fakePinner) SourceResolver) {
	t.Helper()
	f, remote, ctx, _, store := preflightFixture(t, mode)
	f.svc.pinner = InProcessPinner(resolver(f.pinner))
	beforeGit := remote.Files(orgRepo, "main")
	f.dyn.ClearActions()
	_, err := f.svc.Create(ctx, createSpec(mode, Skills{{Name: "private", Git: &GitSkill{URL: skillsRepo, Commit: tagHead}}}))
	require.ErrorIs(t, err, ErrForbidden)
	noPersistentWrites(t, f.dyn.Actions())
	assert.Empty(t, remote.PullRequests())
	assert.Equal(t, beforeGit, remote.Files(orgRepo, "main"))
	assert.Empty(t, store.records)
	credentialUnchanged(t, f)
}

// A cached private verdict cannot reject a repository that is now public,
// even before the effective sources reach the private-source preflight.
func TestNewlyPublicSourcePassesPreflight(t *testing.T) {
	list := Skills{{Name: "public", Git: &GitSkill{URL: publicSource, Commit: tagHead}}}
	for _, mode := range []string{ModeApply, ModeCommit} {
		t.Run(mode, func(t *testing.T) {
			f, remote, ctx, app, store := preflightFixture(t, mode)
			f.svc.pinner = InProcessPinner(stalePrivateResolver{f.pinner})
			values := BuildValues(Spec{Name: "existing", ModelConfig: "own", Toolset: []string{"preset:read-only"}}, f.svc.cfg.Compose)
			seedSharedAgent(t, f, remote, mode, values)
			spec := createSpec(mode, list)
			validate, err := f.svc.ValidateCreate(ctx, spec)
			require.NoError(t, err)
			require.True(t, validate.Valid, "%v", validate.Errors)
			_, err = f.svc.Create(ctx, spec)
			require.NoError(t, err)
			_, err = f.svc.Update(ctx, Update{Location: In(orgNS), Name: "existing", Skills: &list, WriteOptions: WriteOptions{Mode: mode}})
			require.NoError(t, err)
			assert.Empty(t, app.calls)
			require.Len(t, store.records, 2)
			for _, record := range store.records {
				assert.Empty(t, sourceevidence.Projection(record).Sources)
			}
		})
	}
}

func TestPublicSourcePreflightRefusesMissingPinOrPath(t *testing.T) {
	const repo = "/repos/example/public-skills"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case repo:
			_, _ = w.Write([]byte(`{"private":false}`))
		case repo + "/commits/" + tagHead:
			assert.Empty(t, r.Header.Get("Authorization"), "public contents needs no grant")
			_, _ = w.Write([]byte("{}"))
		case repo + "/contents/README.md":
			assert.Empty(t, r.Header.Get("Authorization"))
			assert.Equal(t, tagHead, r.URL.Query().Get("ref"))
			_, _ = w.Write([]byte(`{"type":"file","name":"README.md"}`))
		default:
			assert.Empty(t, r.Header.Get("Authorization"), "public contents needs no grant")
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	checker := skills.PublicChecker{Resolver: skills.NewResolver(srv.URL, skills.StaticToken("installation"), srv.Client(), nil)}
	for _, mode := range []string{ModeApply, ModeCommit} {
		for _, tc := range []struct {
			name, commit, path string
			plugin             bool
		}{
			{name: "unknown pin", commit: featureHead},
			{name: "unknown path", commit: tagHead, path: "missing"},
			{name: "skill file", commit: tagHead, path: "README.md"},
			{name: "plugin file", commit: tagHead, path: "README.md", plugin: true},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				f, remote, ctx, app, store := preflightFixture(t, mode)
				f.svc.pinner = InProcessPinner(f.pinner)
				f.svc.cfg.SharedSkillsPublic = checker
				beforeGit := remote.Files(orgRepo, "main")
				f.dyn.ClearActions()
				git := &GitSkill{URL: publicSource, Commit: tc.commit}
				spec := createSpec(mode, nil)
				if tc.plugin {
					spec.Plugins = Plugins{{Path: tc.path, Git: git}}
				} else {
					spec.Skills = Skills{{Name: "public", Path: tc.path, Git: git}}
				}
				for _, preview := range []bool{true, false} {
					spec.DryRun = preview
					_, err := f.svc.Create(ctx, spec)
					require.ErrorIs(t, err, ErrInvalid)
					assert.ErrorContains(t, err, "pin or path")
				}
				assert.Empty(t, app.calls)
				assert.Empty(t, store.records)
				assert.Empty(t, remote.PullRequests())
				assert.Equal(t, beforeGit, remote.Files(orgRepo, "main"))
				noPersistentWrites(t, f.dyn.Actions())
				credentialUnchanged(t, f)
			})
		}
	}
}

// countingPinner records every personal source lookup.
type countingPinner struct {
	SkillPinner
	lookups []string
}

func (p *countingPinner) RequireReadable(ctx context.Context, repoURL string) error {
	p.lookups = append(p.lookups, "read "+repoURL)
	return p.SkillPinner.(ReadChecker).RequireReadable(ctx, repoURL)
}

func (p *countingPinner) Resolve(ctx context.Context, sk, pl []skillmanager.Item) ([]skillmanager.Item, []skillmanager.Item, error) {
	for _, it := range append(slices.Clone(sk), pl...) {
		if it.Git != nil {
			p.lookups = append(p.lookups, "resolve "+it.Git.URL)
		}
	}
	return p.SkillPinner.Resolve(ctx, sk, pl)
}

// An agent that still references a source the person can no longer read is
// deleted without any personal lookup of it, in both modes.
func TestPrivateSourceDeleteNeedsNoPersonalRead(t *testing.T) {
	for _, mode := range []string{ModeApply, ModeCommit} {
		t.Run(mode, func(t *testing.T) {
			f, remote, ctx, app, _ := preflightFixture(t, mode)
			values := BuildValues(Spec{Name: "existing", ModelConfig: "own", Toolset: []string{"preset:read-only"}, Skills: Skills{
				{Name: "lost", Git: &GitSkill{URL: privateSkillsRepo, Commit: tagHead}},
			}}, f.svc.cfg.Compose)
			seedSharedAgent(t, f, remote, mode, values)
			pinner := &countingPinner{SkillPinner: f.svc.pinner}
			f.svc.pinner = pinner
			res, err := f.svc.Delete(ctx, In(orgNS), "existing", false, "", WriteOptions{Mode: mode})
			require.NoError(t, err)
			assert.Empty(t, pinner.lookups, "no personal source lookup")
			assert.Empty(t, app.calls)
			if mode == ModeCommit {
				require.NotNil(t, res.Commit)
				require.Len(t, remote.PullRequests(), 1, "the removal is proposed")
			} else {
				_, err = f.dyn.Resource(hrGVR).Namespace(orgNS).Get(ctx, "existing", metav1.GetOptions{})
				assert.True(t, apierrors.IsNotFound(err))
			}
		})
	}
}

// A configured repository that is public needs no private grant: no runtime
// App lookup, no credential reference and no admission entry.
func TestPrivateSourceConfiguredPublicRepositoryNeedsNoGrant(t *testing.T) {
	f, _, ctx, app, store := preflightFixture(t, ModeApply)
	f.svc.cfg.Compose.SharedSkillsSources = append(f.svc.cfg.Compose.SharedSkillsSources, NormalizeSkillSourceURL(publicSource))
	app.hidden[publicSource] = true
	res, err := f.svc.Create(ctx, createSpec(ModeApply, Skills{{Name: "public", Git: &GitSkill{URL: publicSource, Commit: tagHead}}}))
	require.NoError(t, err)
	assert.Empty(t, app.calls)
	assert.NotContains(t, res.Manifests.HelmRelease, sharedCredentialName)
	require.Len(t, store.records, 1)
	assert.Equal(t, sourceevidence.AccessPublic, store.records[0].Sources[0].Access)
	assert.Empty(t, sourceevidence.Projection(store.records[0]).Sources)
}

// Commit-mode validation checks the sources of the release's file in Git,
// which may hold a source Flux has not applied yet.
func TestPrivateSourceCommitValidationReadsGit(t *testing.T) {
	f, remote, ctx, _, _ := preflightFixture(t, ModeCommit)
	live := BuildValues(Spec{Name: "existing", ModelConfig: "own", Toolset: []string{"preset:read-only"}}, f.svc.cfg.Compose)
	inGit := BuildValues(Spec{Name: "existing", ModelConfig: "own", Toolset: []string{"preset:read-only"}, Skills: Skills{
		{Name: "lost", Git: &GitSkill{URL: privateSkillsRepo, Commit: tagHead}},
	}}, f.svc.cfg.Compose)
	flux := map[string]any{KustomizationNameLabel: orgNS, KustomizationNamespaceLabel: "flux-giantswarm"}
	refuse(f, "get", ksGVR)
	remote.AddBranch(orgRepo, "main", map[string][]byte{
		orgContent + "/kustomization.yaml":               []byte("resources:\n- agent-manager\n"),
		orgContent + "/agent-manager/kustomization.yaml": []byte("resources:\n- existing.yaml\n"),
		orgContent + "/agent-manager/existing.yaml":      []byte(ToYAML(helmRelease(orgNS, "existing", inGit, true, flux))),
	})
	mustCreate(t, f, hrGVR, helmRelease(orgNS, "existing", live, true, flux))
	_, err := f.svc.ValidateUpdate(ctx, Update{Location: In(orgNS), Name: "existing", Description: str("changed"), WriteOptions: WriteOptions{Mode: ModeCommit}})
	require.ErrorIs(t, err, ErrForbidden, "the source only in Git is checked")
}

type failingEvidenceStore struct{}

func (failingEvidenceStore) Put(context.Context, sourceevidence.Evidence) error {
	return errors.New("grants namespace unavailable")
}

// No write succeeds without its evidence: when the evidence cannot be
// stored, create and update are refused in both modes before the agent, Git
// or the shared credential change.
func TestPrivateSourceEvidenceFailureRefusesTheWrite(t *testing.T) {
	list := Skills{{Name: "private", Git: &GitSkill{URL: skillsRepo, Commit: tagHead}}}
	for _, mode := range []string{ModeApply, ModeCommit} {
		for _, operation := range []string{"create", "update"} {
			t.Run(mode+"/"+operation, func(t *testing.T) {
				f, remote, ctx, _, _ := preflightFixture(t, mode)
				if operation == "update" {
					seedSharedAgent(t, f, remote, mode, BuildValues(Spec{Name: "existing", ModelConfig: "own", Toolset: []string{"preset:read-only"}}, f.svc.cfg.Compose))
				}
				f.svc.cfg.SourceEvidence = failingEvidenceStore{}
				beforeGit := remote.Files(orgRepo, "main")
				f.dyn.ClearActions()
				var err error
				if operation == "create" {
					_, err = f.svc.Create(ctx, createSpec(mode, list))
				} else {
					_, err = f.svc.Update(ctx, Update{Location: In(orgNS), Name: "existing", Skills: &list, WriteOptions: WriteOptions{Mode: mode}})
				}
				require.ErrorIs(t, err, skillmanager.ErrUnavailable)
				assert.Contains(t, err.Error(), "nothing was written")
				noPersistentWrites(t, f.dyn.Actions())
				assert.Empty(t, remote.PullRequests())
				assert.Equal(t, beforeGit, remote.Files(orgRepo, "main"))
				credentialUnchanged(t, f)
			})
		}
	}
}

// pathRefusingPinner refuses every item at path "missing", as skill-manager
// refuses a path that does not exist at the pin or that the caller's grant
// does not cover, while the repository itself is readable. It records the
// plugin items it is asked to resolve.
type pathRefusingPinner struct {
	SkillPinner
	plugins *[]skillmanager.Item
}

func (p pathRefusingPinner) RequireReadable(ctx context.Context, repoURL string) error {
	return p.SkillPinner.(ReadChecker).RequireReadable(ctx, repoURL)
}

func (p pathRefusingPinner) Resolve(ctx context.Context, sk, pl []skillmanager.Item) ([]skillmanager.Item, []skillmanager.Item, error) {
	if p.plugins != nil {
		*p.plugins = append(*p.plugins, pl...)
	}
	for i, it := range sk {
		if it.Path == "missing" {
			return nil, nil, &itemError{list: skillmanager.ListSkills, item: i, err: fmt.Errorf("%w: path missing does not exist", skills.ErrUnresolvable)}
		}
	}
	for i, it := range pl {
		if it.Path == "missing" {
			return nil, nil, &itemError{list: skillmanager.ListPlugins, item: i, err: fmt.Errorf("%w: path missing does not exist", skills.ErrUnresolvable)}
		}
	}
	return p.SkillPinner.Resolve(ctx, sk, pl)
}

// An update re-checks every retained private source: a caller without update
// on the release, a retained entry without a full commit pin and a retained
// path the pinner refuses are refused before any write, in both modes.
func TestPrivateSourceUpdateRefusalMatrix(t *testing.T) {
	cases := map[string]struct {
		skill    Skill
		plugin   *Plugin
		override map[string]any
		setup    func(*fixture)
		want     error
		says     string
	}{
		// The repository is readable to the person and the runtime App; the
		// person's pinner refuses the plugin's exact pin and path.
		"retained plugin override refused at its pin and path": {
			override: map[string]any{"source": map[string]any{"path": "missing", "git": map[string]any{"url": skillsRepo, "commit": tagHead}}},
			setup:    func(f *fixture) { f.svc.pinner = pathRefusingPinner{SkillPinner: f.svc.pinner} },
			want:     ErrInvalid,
			says:     "plugins[0]",
		},
		"retained plugin refused at its pin and path": {
			plugin: &Plugin{Path: "missing", Git: &GitSkill{URL: skillsRepo, Commit: tagHead}},
			setup:  func(f *fixture) { f.svc.pinner = pathRefusingPinner{SkillPinner: f.svc.pinner} },
			want:   ErrInvalid,
			says:   "plugins[0]",
		},
		// The Harness and the pin are unchanged; the private plugin's
		// format is still checked.
		"retained Claude-format private plugin override": {
			override: map[string]any{"source": map[string]any{"path": "claude-format", "git": map[string]any{"url": skillsRepo, "commit": tagHead}}},
			setup: func(f *fixture) {
				h := harness(orgNS, DefaultHarnessName, KagentRuntime)
				if _, err := f.dyn.Resource(f.svc.harnessGVR()).Namespace(orgNS).Create(context.Background(), h, metav1.CreateOptions{}); err != nil {
					panic(err)
				}
			},
			want: ErrInvalid,
			says: "is a Claude-format plugin",
		},
		"retained plugin override without personal read": {
			override: map[string]any{"source": map[string]any{"git": map[string]any{"url": privateSkillsRepo, "commit": tagHead}}},
			want:     ErrForbidden,
			says:     "plugins[0]",
		},
		"no update on the release": {
			skill: Skill{Name: "kept", Git: &GitSkill{URL: skillsRepo, Commit: tagHead}},
			setup: func(f *fixture) {
				f.typed.PrependReactor("create", "selfsubjectaccessreviews", func(a k8stesting.Action) (bool, runtime.Object, error) {
					review := a.(k8stesting.CreateAction).GetObject().(*authorizationv1.SelfSubjectAccessReview)
					attrs := review.Spec.ResourceAttributes
					releaseUpdate := attrs.Verb == verbUpdate && attrs.Resource == "helmreleases" && attrs.Name == "existing"
					review.Status.Allowed = !releaseUpdate
					return true, review, nil
				})
			},
			want: ErrForbidden,
			says: "private skill sources of",
		},
		"retained skill the runtime App cannot read": {
			skill: Skill{Name: "kept", Git: &GitSkill{URL: skillsRepo, Commit: tagHead}},
			setup: func(f *fixture) {
				f.svc.cfg.SourceRuntime = &runtimeApp{hidden: map[string]bool{skillsRepo: true}}
			},
			want: ErrForbidden,
			says: "runtime skills GitHub App cannot read this source",
		},
		"retained short commit": {skill: Skill{Name: "kept", Git: &GitSkill{URL: skillsRepo, Commit: "abc123"}}, want: ErrInvalid, says: "skills[0] has no full commit pin"},
		"retained missing path": {
			skill: Skill{Name: "kept", Path: "missing", Git: &GitSkill{URL: skillsRepo, Commit: tagHead}},
			setup: func(f *fixture) { f.svc.pinner = pathRefusingPinner{SkillPinner: f.svc.pinner} },
			want:  ErrInvalid,
			says:  "path missing does not exist",
		},
	}
	for _, mode := range []string{ModeApply, ModeCommit} {
		for name, c := range cases {
			t.Run(mode+"/"+name, func(t *testing.T) {
				f, remote, ctx, _, store := preflightFixture(t, mode)
				values := BuildValues(Spec{Name: "existing", ModelConfig: "own", Toolset: []string{"preset:read-only"}}, f.svc.cfg.Compose)
				switch {
				case c.override != nil:
					values["extraAgentSpec"] = map[string]any{pluginsValuesKey: []any{c.override}}
				case c.plugin != nil:
					values[pluginsValuesKey] = pluginsValues(Plugins{*c.plugin})
				default:
					values[skillsValuesKey] = skillsValues(Skills{c.skill})
				}
				seedSharedAgent(t, f, remote, mode, values)
				if c.setup != nil {
					c.setup(f)
				}
				beforeGit := remote.Files(orgRepo, "main")
				f.dyn.ClearActions()
				f.typed.ClearActions()
				_, err := f.svc.Update(ctx, Update{Location: In(orgNS), Name: "existing", Description: str("changed"), WriteOptions: WriteOptions{Mode: mode}})
				require.ErrorIs(t, err, c.want)
				assert.Contains(t, err.Error(), c.says, "refused by the private source preflight")
				if !strings.Contains(c.says, "runtime skills GitHub App") {
					assert.NotContains(t, err.Error(), "runtime skills GitHub App", "the runtime App can read the source here")
				}
				credentialUnchanged(t, f)
				noPersistentWrites(t, f.dyn.Actions())
				noPersistentWrites(t, f.typed.Actions())
				assert.Empty(t, remote.PullRequests())
				assert.Equal(t, beforeGit, remote.Files(orgRepo, "main"))
				assert.Empty(t, store.records)
				live, err := f.dyn.Resource(hrGVR).Namespace(orgNS).Get(ctx, "existing", metav1.GetOptions{})
				require.NoError(t, err)
				assert.Equal(t, values, mustValues(live))
			})
		}
	}
}

// Plugins and extraAgentSpec overrides get the same private checks as
// skills: a configured plugin the runtime App cannot read is refused naming
// the plugin entry, on create and on an update that retains an override.
func TestPrivateSourcePreflightCoversPluginsAndOverrides(t *testing.T) {
	plugin := map[string]any{"source": map[string]any{"git": map[string]any{"url": skillsRepo, "commit": tagHead}}}
	for _, mode := range []string{ModeApply, ModeCommit} {
		for _, operation := range []string{"create", "override"} {
			t.Run(mode+"/"+operation, func(t *testing.T) {
				f, remote, ctx, app, store := preflightFixture(t, mode)
				app.hidden[skillsRepo] = true
				var values map[string]any
				if operation == "override" {
					values = BuildValues(Spec{Name: "existing", ModelConfig: "own", Toolset: []string{"preset:read-only"}}, f.svc.cfg.Compose)
					values["extraAgentSpec"] = map[string]any{"plugins": []any{plugin}}
					seedSharedAgent(t, f, remote, mode, values)
				}
				beforeGit := remote.Files(orgRepo, "main")
				f.dyn.ClearActions()
				f.typed.ClearActions()
				var err error
				if operation == "create" {
					spec := createSpec(mode, nil)
					spec.Plugins = Plugins{{Git: &GitSkill{URL: skillsRepo, Commit: tagHead}}}
					_, err = f.svc.Create(ctx, spec)
				} else {
					_, err = f.svc.Update(ctx, Update{Location: In(orgNS), Name: "existing", Description: str("changed"), WriteOptions: WriteOptions{Mode: mode}})
				}
				require.ErrorIs(t, err, ErrForbidden)
				assert.Contains(t, err.Error(), "plugins[0]")
				assert.Contains(t, err.Error(), "runtime skills GitHub App")
				assert.Equal(t, []string{skillsRepo + "@" + tagHead + ":"}, app.calls)
				noPersistentWrites(t, f.dyn.Actions())
				noPersistentWrites(t, f.typed.Actions())
				assert.Empty(t, remote.PullRequests())
				assert.Equal(t, beforeGit, remote.Files(orgRepo, "main"))
				assert.Empty(t, store.records)
			})
		}
	}
}

// Validate reports a pending source as an error and stores nothing; an
// update that adds one is refused as pending and writes nothing.
func TestPrivateSourcePendingOnValidateAndUpdate(t *testing.T) {
	proposed := Skills{{Name: "proposed", Git: &GitSkill{URL: proposedSource, Commit: tagHead}}}
	for _, mode := range []string{ModeApply, ModeCommit} {
		t.Run(mode, func(t *testing.T) {
			f, remote, ctx, _, store := preflightFixture(t, mode)
			res, err := f.svc.ValidateCreate(ctx, createSpec(mode, proposed))
			require.NoError(t, err)
			assert.False(t, res.Valid)
			assert.Contains(t, strings.Join(res.Errors, "\n"), "source_pending")

			values := BuildValues(Spec{Name: "existing", ModelConfig: "own", Toolset: []string{"preset:read-only"}}, f.svc.cfg.Compose)
			seedSharedAgent(t, f, remote, mode, values)
			upd := Update{Location: In(orgNS), Name: "existing", Skills: &proposed, WriteOptions: WriteOptions{Mode: mode}}
			res, err = f.svc.ValidateUpdate(ctx, upd)
			require.NoError(t, err)
			assert.False(t, res.Valid)
			assert.Contains(t, strings.Join(res.Errors, "\n"), "source_pending")
			assert.Empty(t, store.records, "validate stores no evidence")

			beforeGit := remote.Files(orgRepo, "main")
			f.dyn.ClearActions()
			_, err = f.svc.Update(ctx, upd)
			require.ErrorIs(t, err, ErrSourcePending)
			noPersistentWrites(t, f.dyn.Actions())
			assert.Empty(t, remote.PullRequests())
			assert.Equal(t, beforeGit, remote.Files(orgRepo, "main"))
			require.Len(t, store.records, 1)
			assert.Equal(t, "update", store.records[0].Operation)
			view, err := sourceevidence.Proposal(store.records[0])
			require.NoError(t, err)
			assert.Equal(t, mode, view["proposed.mode"])
			assert.Equal(t, "existing", view["proposed.release"])
			assert.Equal(t, "pending", view["proposed.skill.0.access"])
			assert.Equal(t, tagHead, view["proposed.skill.0.commit"])
		})
	}
}

// An anonymous check that fails for another reason than "not readable" (a
// rate limit, an outage) is unavailable: the source is neither public nor
// pending, and nothing is written or recorded.
func TestPrivateSourcePublicCheckOutageIsUnavailable(t *testing.T) {
	for _, mode := range []string{ModeApply, ModeCommit} {
		t.Run(mode, func(t *testing.T) {
			f, remote, ctx, app, store := preflightFixture(t, mode)
			f.svc.cfg.SharedSkillsPublic = publicSources{"outage": true}
			f.dyn.ClearActions()
			_, err := f.svc.Create(ctx, createSpec(mode, Skills{{Name: "public", Git: &GitSkill{URL: publicSource, Commit: tagHead}}}))
			require.ErrorIs(t, err, skillmanager.ErrUnavailable)
			assert.NotErrorIs(t, err, ErrSourcePending)
			assert.Empty(t, app.calls)
			assert.Empty(t, store.records)
			noPersistentWrites(t, f.dyn.Actions())
			assert.Empty(t, remote.PullRequests())
		})
	}
}

// In mode commit the pull request's plan and its dry run come before the
// pending evidence and the shared credential: a refused plan records no
// proposal and publishes no credential, on create and on update.
func TestPrivateSourceCommitPlanRefusalWritesNothing(t *testing.T) {
	sources := map[string]string{"pending": proposedSource, "configured": skillsRepo}
	for _, operation := range []string{"create", "update"} {
		for name, source := range sources {
			t.Run(operation+"/"+name, func(t *testing.T) {
				f, remote, ctx, _, store := preflightFixture(t, ModeCommit)
				list := Skills{{Name: "private", Git: &GitSkill{URL: source, Commit: tagHead}}}
				if operation == "update" {
					seedSharedAgent(t, f, remote, ModeCommit, BuildValues(Spec{Name: "existing", ModelConfig: "own", Toolset: []string{"preset:read-only"}}, f.svc.cfg.Compose))
				}
				// The cluster refuses the pull request's change of the release.
				f.dyn.PrependReactor("patch", "helmreleases", func(a k8stesting.Action) (bool, runtime.Object, error) {
					if patch, ok := a.(interface{ GetPatchOptions() metav1.PatchOptions }); ok && len(patch.GetPatchOptions().DryRun) > 0 {
						return true, nil, apierrors.NewForbidden(hrGVR.GroupResource(), "", errors.New("denied"))
					}
					return false, nil, nil
				})
				beforeGit := remote.Files(orgRepo, "main")
				var err error
				if operation == "create" {
					_, err = f.svc.Create(ctx, createSpec(ModeCommit, list))
				} else {
					_, err = f.svc.Update(ctx, Update{Location: In(orgNS), Name: "existing", Skills: &list, WriteOptions: WriteOptions{Mode: ModeCommit}})
				}
				require.ErrorIs(t, err, ErrForbidden)
				assert.NotErrorIs(t, err, ErrSourcePending)
				assert.Contains(t, err.Error(), "commit mode opens the pull request only for a change the cluster accepts", "refused by the plan's dry run")
				assert.Empty(t, store.records, "no proposal is recorded")
				credentialUnchanged(t, f)
				assert.Empty(t, remote.PullRequests())
				assert.Equal(t, beforeGit, remote.Files(orgRepo, "main"))
			})
		}
	}
}

// In mode apply the API server's dry run of the release comes before the
// pending evidence and the shared credential: an admission refusal of the
// release records no proposal and publishes no credential.
func TestPrivateSourceReleaseAdmissionRefusalWritesNothing(t *testing.T) {
	sources := map[string]string{"pending": proposedSource, "configured": skillsRepo}
	for _, preview := range []bool{false, true} {
		for _, operation := range []string{"create", "update"} {
			for name, source := range sources {
				t.Run(fmt.Sprintf("%s/%s/preview=%v", operation, name, preview), func(t *testing.T) {
					f, remote, ctx, _, store := preflightFixture(t, ModeApply)
					list := Skills{{Name: "private", Git: &GitSkill{URL: source, Commit: tagHead}}}
					values := BuildValues(Spec{Name: "existing", ModelConfig: "own", Toolset: []string{"preset:read-only"}}, f.svc.cfg.Compose)
					if operation == "update" {
						seedSharedAgent(t, f, remote, ModeApply, values)
					}
					verb := operation
					f.dyn.PrependReactor(verb, "helmreleases", func(a k8stesting.Action) (bool, runtime.Object, error) {
						var dryRun []string
						switch a := a.(type) {
						case k8stesting.CreateActionImpl:
							dryRun = a.GetCreateOptions().DryRun
						case k8stesting.UpdateActionImpl:
							dryRun = a.GetUpdateOptions().DryRun
						}
						if len(dryRun) == 0 {
							return false, nil, nil
						}
						return true, nil, apierrors.NewInvalid(hrGVR.GroupVersion().WithKind("HelmRelease").GroupKind(), "existing", nil)
					})
					f.dyn.ClearActions()
					var err error
					// A preview (dry run) answers the release's refusal too, not
					// source_pending ahead of it.
					if operation == "create" {
						spec := createSpec(ModeApply, list)
						spec.DryRun = preview
						_, err = f.svc.Create(ctx, spec)
					} else {
						_, err = f.svc.Update(ctx, Update{Location: In(orgNS), Name: "existing", Skills: &list, WriteOptions: WriteOptions{Mode: ModeApply, DryRun: preview}})
					}
					require.Error(t, err)
					assert.Contains(t, err.Error(), "dry-run "+operation+" HelmRelease", "refused by the release's dry run")
					assert.NotErrorIs(t, err, ErrSourcePending)
					assert.Empty(t, store.records, "no proposal is recorded")
					credentialUnchanged(t, f)
					noPersistentWrites(t, f.dyn.Actions())
					if operation == "update" {
						live, err := f.dyn.Resource(hrGVR).Namespace(orgNS).Get(ctx, "existing", metav1.GetOptions{})
						require.NoError(t, err)
						assert.Equal(t, values, mustValues(live))
					}
					// validate_agent answers the release's refusal as well, not
					// pending ahead of it.
					var res *ValidateResult
					if operation == "create" {
						res, err = f.svc.ValidateCreate(ctx, createSpec(ModeApply, list))
					} else {
						res, err = f.svc.ValidateUpdate(ctx, Update{Location: In(orgNS), Name: "existing", Skills: &list, WriteOptions: WriteOptions{Mode: ModeApply}})
					}
					require.NoError(t, err)
					assert.False(t, res.Valid)
					require.Len(t, res.Errors, 1, "the release's refusal alone: %v", res.Errors)
					assert.Contains(t, res.Errors[0], "dry-run "+operation+" HelmRelease")
					assert.Empty(t, store.records)
					noPersistentWrites(t, f.dyn.Actions())
				})
			}
		}
	}
}

// The commit's file checks on the head of the agent's open pull request run
// before the evidence and the shared credential: an open update that removed
// the release's file refuses the write with both left as they were. Either
// way the pull request's branch and the base are left as they were.
func TestPrivateSourceOpenPullRequestRefusalWritesNothing(t *testing.T) {
	sources := map[string]string{"pending": proposedSource, "configured": skillsRepo}
	for name, source := range sources {
		t.Run(name, func(t *testing.T) {
			f, remote, ctx, _, store := preflightFixture(t, ModeCommit)
			seedSharedAgent(t, f, remote, ModeCommit, BuildValues(Spec{Name: "existing", ModelConfig: "own", Toolset: []string{"preset:read-only"}}, f.svc.cfg.Compose))
			head := commitBranch("update", orgNS, "existing") + HeadSeparator + "earlier"
			require.NoError(t, remote.CreateBranch(ctx, orgRepo, head, "main"))
			require.NoError(t, remote.Commit(ctx, orgRepo, head, "earlier", map[string][]byte{orgContent + "/agent-manager/existing.yaml": nil}))
			_, err := remote.OpenPullRequest(ctx, orgRepo, head, "main", "earlier", "")
			require.NoError(t, err)
			beforeGit := remote.Files(orgRepo, "main")
			beforeHead := remote.Files(orgRepo, head)

			list := Skills{{Name: "private", Git: &GitSkill{URL: source, Commit: tagHead}}}
			// The preview refuses as the write does: the pull request's
			// removal is never accepted, and a pending proposal is not
			// reported pending over it.
			for _, preview := range []bool{true, false} {
				_, err = f.svc.Update(ctx, Update{Location: In(orgNS), Name: "existing", Skills: &list, WriteOptions: WriteOptions{Mode: ModeCommit, DryRun: preview}})
				require.ErrorIs(t, err, ErrConflict, "the merge keeps the pull request's removal")
				assert.NotErrorIs(t, err, ErrSourcePending)
				assert.Empty(t, store.records, "no proposal is recorded")
				credentialUnchanged(t, f)
				assert.Len(t, remote.PullRequests(), 1, "no other pull request")
				assert.Equal(t, beforeGit, remote.Files(orgRepo, "main"))
				assert.Equal(t, beforeHead, remote.Files(orgRepo, head))
			}
		})
	}
}

// An open pull request behind the base lacks a release file the base gained
// after it branched. The checks run on the prospective merge of the pull
// request and the base, which has the file, so the proposal passes without
// writing anything first, and the write lands on the open pull request.
func TestPrivateSourceOpenPullRequestBehindTheBase(t *testing.T) {
	f, remote, ctx, _, store := preflightFixture(t, ModeCommit)
	seedSharedAgent(t, f, remote, ModeCommit, BuildValues(Spec{Name: "existing", ModelConfig: "own", Toolset: []string{"preset:read-only"}}, f.svc.cfg.Compose))
	release := remote.Files(orgRepo, "main")[orgContent+"/agent-manager/existing.yaml"]
	require.NotEmpty(t, release)
	// The pull request branched before the base had the agent's file.
	remote.AddBranch(orgRepo, "main", map[string][]byte{
		orgContent + "/kustomization.yaml":               []byte("resources:\n- agent-manager\n"),
		orgContent + "/agent-manager/kustomization.yaml": []byte("resources: []\n"),
	})
	head := commitBranch("update", orgNS, "existing") + HeadSeparator + "earlier"
	require.NoError(t, remote.CreateBranch(ctx, orgRepo, head, "main"))
	require.NoError(t, remote.Commit(ctx, orgRepo, head, "earlier", map[string][]byte{"README.md": []byte("notes\n")}))
	_, err := remote.OpenPullRequest(ctx, orgRepo, head, "main", "earlier", "")
	require.NoError(t, err)
	require.NoError(t, remote.Commit(ctx, orgRepo, "main", "add the agent", map[string][]byte{
		orgContent + "/agent-manager/kustomization.yaml": []byte("resources:\n- existing.yaml\n"),
		orgContent + "/agent-manager/existing.yaml":      release,
	}))
	_, onHead := remote.Files(orgRepo, head)[orgContent+"/agent-manager/existing.yaml"]
	require.False(t, onHead, "the pull request's head lacks the file the base gained")

	// The prospective merge of the pull request and the base has the file
	// the base gained, so the checks pass on it: a pending proposal is
	// pending and a preview passes, and neither writes anything, the open
	// pull request's branch included.
	beforeHead := remote.Files(orgRepo, head)
	beforeCommits := len(remote.Commits(orgRepo, head))
	beforeGit := remote.Files(orgRepo, "main")
	pending := Skills{{Name: "proposed", Git: &GitSkill{URL: proposedSource, Commit: tagHead}}}
	list := Skills{{Name: "private", Git: &GitSkill{URL: skillsRepo, Commit: tagHead}}}
	for i, preview := range []bool{true, false} {
		_, err = f.svc.Update(ctx, Update{Location: In(orgNS), Name: "existing", Skills: &pending, WriteOptions: WriteOptions{Mode: ModeCommit, DryRun: preview}})
		require.ErrorIs(t, err, ErrSourcePending)
		assert.Len(t, store.records, i, "only the pending write records its evidence")
		assert.Equal(t, beforeHead, remote.Files(orgRepo, head), "nothing is merged into the open pull request")
		assert.Len(t, remote.Commits(orgRepo, head), beforeCommits)
		assert.Equal(t, beforeGit, remote.Files(orgRepo, "main"))
		assert.Len(t, remote.PullRequests(), 1)
		credentialUnchanged(t, f)
	}
	_, err = f.svc.Update(ctx, Update{Location: In(orgNS), Name: "existing", Skills: &list, WriteOptions: WriteOptions{Mode: ModeCommit, DryRun: true}})
	require.NoError(t, err)
	assert.Equal(t, beforeHead, remote.Files(orgRepo, head))
	assert.Len(t, remote.Commits(orgRepo, head), beforeCommits)
	assert.Equal(t, beforeGit, remote.Files(orgRepo, "main"))
	assert.Len(t, store.records, 1, "the preview records nothing")
	credentialUnchanged(t, f)

	// The write lands on the open pull request.
	res, err := f.svc.Update(ctx, Update{Location: In(orgNS), Name: "existing", Skills: &list, WriteOptions: WriteOptions{Mode: ModeCommit}})
	require.NoError(t, err)
	assert.Equal(t, head, res.Commit.Branch, "the write goes on the open pull request")
	assert.Len(t, remote.PullRequests(), 1)
	files := remote.Files(orgRepo, head)
	assert.Contains(t, string(files[orgContent+"/agent-manager/existing.yaml"]), sharedCredentialName, "the merged file carries the update")
	assert.Contains(t, files, "README.md", "the pull request's own change stays")
	require.Len(t, store.records, 2)
}

// Where the open pull request and the base changed a file differently, the
// agent's release file or one the write never reads, GitHub's merge of the
// pull request conflicts: every proposal, preview, validate_agent or write,
// pending or configured, is refused as a conflict before anything is
// written, the open pull request's branch, the base, the evidence and the
// credential left as they were.
func TestPrivateSourceOpenPullRequestMergeConflictWritesNothing(t *testing.T) {
	for name, path := range map[string]string{
		"release file":   orgContent + "/agent-manager/existing.yaml",
		"unrelated file": "README.md",
	} {
		t.Run(name, func(t *testing.T) {
			f, remote, ctx, _, store := preflightFixture(t, ModeCommit)
			seedSharedAgent(t, f, remote, ModeCommit, BuildValues(Spec{Name: "existing", ModelConfig: "own", Toolset: []string{"preset:read-only"}}, f.svc.cfg.Compose))
			content := string(remote.Files(orgRepo, "main")[path])
			head := commitBranch("update", orgNS, "existing") + HeadSeparator + "earlier"
			require.NoError(t, remote.CreateBranch(ctx, orgRepo, head, "main"))
			require.NoError(t, remote.Commit(ctx, orgRepo, head, "earlier", map[string][]byte{path: []byte(content + "# head\n")}))
			_, err := remote.OpenPullRequest(ctx, orgRepo, head, "main", "earlier", "")
			require.NoError(t, err)
			require.NoError(t, remote.Commit(ctx, orgRepo, "main", "base", map[string][]byte{path: []byte(content + "# base\n")}))

			beforeHead := remote.Files(orgRepo, head)
			beforeCommits := len(remote.Commits(orgRepo, head))
			beforeGit := remote.Files(orgRepo, "main")
			unchanged := func() {
				t.Helper()
				assert.Equal(t, beforeHead, remote.Files(orgRepo, head), "nothing is written to the open pull request")
				assert.Len(t, remote.Commits(orgRepo, head), beforeCommits)
				assert.Equal(t, beforeGit, remote.Files(orgRepo, "main"))
				assert.Len(t, remote.PullRequests(), 1)
				assert.Empty(t, store.records)
				credentialUnchanged(t, f)
			}
			pending := Skills{{Name: "proposed", Git: &GitSkill{URL: proposedSource, Commit: tagHead}}}
			list := Skills{{Name: "private", Git: &GitSkill{URL: skillsRepo, Commit: tagHead}}}
			for _, skillList := range []Skills{pending, list} {
				for _, preview := range []bool{true, false} {
					_, err = f.svc.Update(ctx, Update{Location: In(orgNS), Name: "existing", Skills: &skillList, WriteOptions: WriteOptions{Mode: ModeCommit, DryRun: preview}})
					require.ErrorIs(t, err, ErrConflict)
					assert.NotErrorIs(t, err, ErrSourcePending)
					assert.Contains(t, err.Error(), "without a conflict")
					unchanged()
				}
				res, err := f.svc.ValidateUpdate(ctx, Update{Location: In(orgNS), Name: "existing", Skills: &skillList, WriteOptions: WriteOptions{Mode: ModeCommit}})
				require.NoError(t, err)
				assert.False(t, res.Valid, "validate_agent refuses as the write does")
				require.Len(t, res.Errors, 1, "and does not report the proposal pending")
				assert.Contains(t, res.Errors[0], "without a conflict")
				unchanged()
			}
		})
	}
}

// Where the open pull request and the base changed different lines of the
// agent's release file, Git merges them: the checks run on GitHub's merge,
// which carries both, so validate_agent and the preview pass. (The fake
// remote's branch sync merges whole files only, so the write itself is not
// exercised here.)
func TestPrivateSourceOpenPullRequestDisjointEditsMerge(t *testing.T) {
	f, remote, ctx, _, store := preflightFixture(t, ModeCommit)
	seedSharedAgent(t, f, remote, ModeCommit, BuildValues(Spec{Name: "existing", ModelConfig: "own", Toolset: []string{"preset:read-only"}}, f.svc.cfg.Compose))
	path := orgContent + "/agent-manager/existing.yaml"
	release := string(remote.Files(orgRepo, "main")[path])
	require.NotEmpty(t, release)
	// Git merges a line prepended on one side and one appended on the other.
	testMerges(t, f).resolve = func(p string, origin, head, base []byte) ([]byte, bool) {
		if p != path {
			return nil, false
		}
		return []byte("# head\n" + string(origin) + "# base\n"), true
	}
	head := commitBranch("update", orgNS, "existing") + HeadSeparator + "earlier"
	require.NoError(t, remote.CreateBranch(ctx, orgRepo, head, "main"))
	require.NoError(t, remote.Commit(ctx, orgRepo, head, "earlier", map[string][]byte{path: []byte("# head\n" + release)}))
	_, err := remote.OpenPullRequest(ctx, orgRepo, head, "main", "earlier", "")
	require.NoError(t, err)
	require.NoError(t, remote.Commit(ctx, orgRepo, "main", "base", map[string][]byte{path: []byte(release + "# base\n")}))

	list := Skills{{Name: "private", Git: &GitSkill{URL: skillsRepo, Commit: tagHead}}}
	res, err := f.svc.ValidateUpdate(ctx, Update{Location: In(orgNS), Name: "existing", Skills: &list, WriteOptions: WriteOptions{Mode: ModeCommit}})
	require.NoError(t, err)
	assert.True(t, res.Valid, "%v", res.Errors)
	beforeHead := remote.Files(orgRepo, head)
	_, err = f.svc.Update(ctx, Update{Location: In(orgNS), Name: "existing", Skills: &list, WriteOptions: WriteOptions{Mode: ModeCommit, DryRun: true}})
	require.NoError(t, err, "the preview passes on the merge")
	assert.Empty(t, store.records)
	assert.Equal(t, beforeHead, remote.Files(orgRepo, head))
	assert.Positive(t, testMerges(t, f).asked, "the checks asked GitHub's merge")
}

// A Kustomize overlay in the target can change the release after its file,
// out of the checks' sight: a commit-mode update is refused, in previews,
// validate_agent and writes, where the base's kustomization patches the
// release, and where the open pull request's merge would add the patch,
// before anything is written.
func TestPrivateSourceKustomizeOverlayIsRefused(t *testing.T) {
	patch := "- target:\n    kind: HelmRelease\n  patch: |\n    - op: add\n      path: /spec/values/extraAgentSpec/skills/-\n      value: {name: other, source: {git: {url: https://github.com/example/proposed-skills}}}\n"
	kustomization := orgContent + "/agent-manager/kustomization.yaml"
	// Kustomize reads a kustomization's keys in any case.
	for _, where := range []string{"base", "base, mixed case", "open pull request"} {
		overlay := []byte("resources:\n- existing.yaml\npatches:\n" + patch)
		if where == "base, mixed case" {
			overlay = []byte("resources:\n- existing.yaml\nPatches:\n" + patch)
		}
		t.Run(where, func(t *testing.T) {
			f, remote, ctx, _, store := preflightFixture(t, ModeCommit)
			seedSharedAgent(t, f, remote, ModeCommit, BuildValues(Spec{Name: "existing", ModelConfig: "own", Toolset: []string{"preset:read-only"}}, f.svc.cfg.Compose))
			if where != "open pull request" {
				require.NoError(t, remote.Commit(ctx, orgRepo, "main", "overlay", map[string][]byte{kustomization: overlay}))
			} else {
				head := commitBranch("update", orgNS, "existing") + HeadSeparator + "earlier"
				require.NoError(t, remote.CreateBranch(ctx, orgRepo, head, "main"))
				require.NoError(t, remote.Commit(ctx, orgRepo, head, "overlay", map[string][]byte{kustomization: overlay}))
				_, err := remote.OpenPullRequest(ctx, orgRepo, head, "main", "earlier", "")
				require.NoError(t, err)
			}
			beforeGit := remote.Files(orgRepo, "main")
			prs := len(remote.PullRequests())
			list := Skills{{Name: "private", Git: &GitSkill{URL: skillsRepo, Commit: tagHead}}}
			for _, preview := range []bool{true, false} {
				_, err := f.svc.Update(ctx, Update{Location: In(orgNS), Name: "existing", Skills: &list, WriteOptions: WriteOptions{Mode: ModeCommit, DryRun: preview}})
				require.ErrorIs(t, err, ErrConflict)
				assert.Contains(t, err.Error(), "sets patches")
				assert.Equal(t, beforeGit, remote.Files(orgRepo, "main"))
				assert.Len(t, remote.PullRequests(), prs)
				assert.Empty(t, store.records)
				credentialUnchanged(t, f)
			}
			res, err := f.svc.ValidateUpdate(ctx, Update{Location: In(orgNS), Name: "existing", Skills: &list, WriteOptions: WriteOptions{Mode: ModeCommit}})
			require.NoError(t, err)
			assert.False(t, res.Valid)
			assert.Contains(t, strings.Join(res.Errors, "\n"), "sets patches")
		})
	}

	// An open pull request that removes the base's overlay and merges
	// cleanly passes: the checks read the prospective merge, not the base.
	t.Run("removed by the open pull request", func(t *testing.T) {
		f, remote, ctx, _, store := preflightFixture(t, ModeCommit)
		seedSharedAgent(t, f, remote, ModeCommit, BuildValues(Spec{Name: "existing", ModelConfig: "own", Toolset: []string{"preset:read-only"}}, f.svc.cfg.Compose))
		plain := remote.Files(orgRepo, "main")[kustomization]
		require.NotEmpty(t, plain)
		head := commitBranch("update", orgNS, "existing") + HeadSeparator + "earlier"
		require.NoError(t, remote.Commit(ctx, orgRepo, "main", "overlay", map[string][]byte{kustomization: []byte("resources:\n- existing.yaml\npatches:\n" + patch)}))
		require.NoError(t, remote.CreateBranch(ctx, orgRepo, head, "main"))
		require.NoError(t, remote.Commit(ctx, orgRepo, head, "drop the overlay", map[string][]byte{kustomization: plain}))
		_, err := remote.OpenPullRequest(ctx, orgRepo, head, "main", "earlier", "")
		require.NoError(t, err)
		beforeGit, beforeHead := remote.Files(orgRepo, "main"), remote.Files(orgRepo, head)

		list := Skills{{Name: "private", Git: &GitSkill{URL: skillsRepo, Commit: tagHead}}}
		_, err = f.svc.Update(ctx, Update{Location: In(orgNS), Name: "existing", Skills: &list, WriteOptions: WriteOptions{Mode: ModeCommit, DryRun: true}})
		require.NoError(t, err)
		res, err := f.svc.ValidateUpdate(ctx, Update{Location: In(orgNS), Name: "existing", Skills: &list, WriteOptions: WriteOptions{Mode: ModeCommit}})
		require.NoError(t, err)
		assert.True(t, res.Valid, "%v", res.Errors)
		assert.Equal(t, beforeGit, remote.Files(orgRepo, "main"))
		assert.Equal(t, beforeHead, remote.Files(orgRepo, head))
		assert.Empty(t, store.records)
		credentialUnchanged(t, f)
	})
}

func TestPublicSourceUpdateAllowsImagesOverlay(t *testing.T) {
	f, remote, ctx, app, store := preflightFixture(t, ModeCommit)
	values := BuildValues(Spec{Name: "existing", ModelConfig: "own", Toolset: []string{"preset:read-only"}}, f.svc.cfg.Compose)
	seedSharedAgent(t, f, remote, ModeCommit, values)
	path := orgContent + "/agent-manager/kustomization.yaml"
	overlay := []byte("resources:\n- existing.yaml\nimages:\n- name: controller\n  newTag: test\n")
	require.NoError(t, remote.Commit(ctx, orgRepo, "main", "set image overlay", map[string][]byte{path: overlay}))
	list := Skills{{Name: "public", Git: &GitSkill{URL: publicSource, Commit: tagHead}}}
	upd := Update{Location: In(orgNS), Name: "existing", Skills: &list, WriteOptions: WriteOptions{Mode: ModeCommit}}
	validated, err := f.svc.ValidateUpdate(ctx, upd)
	require.NoError(t, err)
	require.True(t, validated.Valid, "%v", validated.Errors)
	result, err := f.svc.Update(ctx, upd)
	require.NoError(t, err)
	require.Len(t, remote.PullRequests(), 1)
	files := remote.Files(orgRepo, result.Commit.Branch)
	assert.YAMLEq(t, string(overlay), string(files[path]))
	assert.Contains(t, string(files[orgContent+"/agent-manager/existing.yaml"]), publicSource)
	assert.Empty(t, app.calls)
	require.Len(t, store.records, 1)
	assert.Empty(t, sourceevidence.Projection(store.records[0]).Sources)
	credentialUnchanged(t, f)
}

func TestPublicSourceUpdateRefusesSourceChangingOverlay(t *testing.T) {
	f, remote, ctx, app, store := preflightFixture(t, ModeCommit)
	values := BuildValues(Spec{Name: "existing", ModelConfig: "own", Toolset: []string{"preset:read-only"}}, f.svc.cfg.Compose)
	seedSharedAgent(t, f, remote, ModeCommit, values)
	path := orgContent + "/agent-manager/kustomization.yaml"
	overlay := []byte(`resources:
- existing.yaml
patches:
- target:
    kind: HelmRelease
  patch: |
    - op: add
      path: /spec/values/extraAgentSpec
      value:
        plugins:
        - source:
            git:
              url: https://github.com/example/proposed-skills
`)
	require.NoError(t, remote.Commit(ctx, orgRepo, "main", "inject private plugin", map[string][]byte{path: overlay}))
	beforeGit := remote.Files(orgRepo, "main")
	f.dyn.ClearActions()
	list := Skills{{Name: "public", Git: &GitSkill{URL: publicSource, Commit: tagHead}}}
	upd := Update{Location: In(orgNS), Name: "existing", Skills: &list, WriteOptions: WriteOptions{Mode: ModeCommit}}
	validated, err := f.svc.ValidateUpdate(ctx, upd)
	require.NoError(t, err)
	assert.False(t, validated.Valid)
	assert.Contains(t, strings.Join(validated.Errors, "\n"), "sets patches")
	for _, preview := range []bool{true, false} {
		upd.DryRun = preview
		_, err := f.svc.Update(ctx, upd)
		require.ErrorIs(t, err, ErrConflict)
		assert.ErrorContains(t, err, "sets patches")
	}
	assert.Equal(t, beforeGit, remote.Files(orgRepo, "main"))
	assert.Empty(t, remote.PullRequests())
	assert.Empty(t, app.calls)
	assert.Empty(t, store.records)
	noPersistentWrites(t, f.dyn.Actions())
	credentialUnchanged(t, f)
}

func TestPrivateSourceUpdateRetainsTheOpenPullRequestPin(t *testing.T) {
	f, remote, ctx, app, store := preflightFixture(t, ModeCommit)
	spec := Spec{Name: "existing", ModelConfig: "own", Toolset: []string{"preset:read-only"}, Skills: Skills{{Name: "private", Git: &GitSkill{URL: skillsRepo, Commit: tagHead}}}}
	values := BuildValues(spec, f.svc.cfg.Compose)
	seedSharedAgent(t, f, remote, ModeCommit, values)
	path := orgContent + "/agent-manager/existing.yaml"
	base, err := f.svc.Update(ctx, Update{Location: In(orgNS), Name: "existing", WriteOptions: WriteOptions{Mode: ModeCommit, DryRun: true}})
	require.NoError(t, err)
	require.NoError(t, remote.Commit(ctx, orgRepo, "main", "set base pin", map[string][]byte{path: []byte(base.Manifests.HelmRelease)}))
	head := commitBranch("update", orgNS, "existing") + HeadSeparator + "earlier"
	require.NoError(t, remote.CreateBranch(ctx, orgRepo, head, "main"))
	prospective := strings.ReplaceAll(base.Manifests.HelmRelease, tagHead, featureHead)
	require.NotEqual(t, base.Manifests.HelmRelease, prospective)
	require.NoError(t, remote.Commit(ctx, orgRepo, head, "change the private pin", map[string][]byte{path: []byte(prospective)}))
	_, err = remote.OpenPullRequest(ctx, orgRepo, head, "main", "earlier", "")
	require.NoError(t, err)
	before, err := remote.Head(ctx, orgRepo, head)
	require.NoError(t, err)
	beforeFiles := remote.Files(orgRepo, head)
	app.calls = nil

	upd := Update{Location: In(orgNS), Name: "existing", WriteOptions: WriteOptions{Mode: ModeCommit}}
	// A no-op still checks the retained pin, but does not touch the branch.
	_, err = f.svc.Update(ctx, upd)
	require.NoError(t, err)
	after, err := remote.Head(ctx, orgRepo, head)
	require.NoError(t, err)
	assert.Equal(t, before, after)
	assert.Equal(t, beforeFiles, remote.Files(orgRepo, head))
	assert.Equal(t, []string{skillsRepo + "@" + featureHead + ":"}, app.calls)

	app.calls = nil
	upd.Description = str("updated")
	_, err = f.svc.Update(ctx, upd)
	require.NoError(t, err)
	files := remote.Files(orgRepo, head)
	assert.Contains(t, string(files[path]), "description: updated")
	assert.Contains(t, string(files[path]), featureHead)
	assert.NotContains(t, string(files[path]), tagHead)
	assert.Equal(t, []string{skillsRepo + "@" + featureHead + ":"}, app.calls)
	require.NotEmpty(t, store.records)
	assert.Equal(t, featureHead, store.records[len(store.records)-1].Sources[0].Commit)
	credentialUnchanged(t, f)
}

func TestPrivateSourceUpdatePlansOnRepairedPullRequest(t *testing.T) {
	f, remote, ctx, _, store := preflightFixture(t, ModeCommit)
	values := BuildValues(Spec{Name: "existing", ModelConfig: "own", Toolset: []string{"preset:read-only"}}, f.svc.cfg.Compose)
	seedSharedAgent(t, f, remote, ModeCommit, values)
	path := orgContent + "/agent-manager/kustomization.yaml"
	plain := remote.Files(orgRepo, "main")[path]
	require.NoError(t, remote.Commit(ctx, orgRepo, "main", "break resource list", map[string][]byte{path: []byte("resources: invalid\n")}))
	head := commitBranch("update", orgNS, "existing") + HeadSeparator + "earlier"
	require.NoError(t, remote.CreateBranch(ctx, orgRepo, head, "main"))
	require.NoError(t, remote.Commit(ctx, orgRepo, head, "repair resource list", map[string][]byte{path: plain}))
	_, err := remote.OpenPullRequest(ctx, orgRepo, head, "main", "earlier", "")
	require.NoError(t, err)
	beforeGit, beforeHead := remote.Files(orgRepo, "main"), remote.Files(orgRepo, head)

	list := Skills{{Name: "private", Git: &GitSkill{URL: skillsRepo, Commit: tagHead}}}
	upd := Update{Location: In(orgNS), Name: "existing", Skills: &list, WriteOptions: WriteOptions{Mode: ModeCommit, DryRun: true}}
	validated, err := f.svc.ValidateUpdate(ctx, upd)
	require.NoError(t, err)
	require.True(t, validated.Valid, "%v", validated.Errors)
	preview, err := f.svc.Update(ctx, upd)
	require.NoError(t, err)
	assert.Equal(t, head, preview.Commit.Branch)
	assert.Equal(t, beforeHead, remote.Files(orgRepo, head))
	assert.Empty(t, store.records)

	upd.DryRun = false
	result, err := f.svc.Update(ctx, upd)
	require.NoError(t, err)
	assert.Equal(t, head, result.Commit.Branch)
	assert.Equal(t, beforeGit, remote.Files(orgRepo, "main"))
	files := remote.Files(orgRepo, head)
	assert.YAMLEq(t, string(plain), string(files[path]))
	assert.Contains(t, string(files[orgContent+"/agent-manager/existing.yaml"]), sharedCredentialName)
	require.Len(t, store.records, 1)
	credentialUnchanged(t, f)
}

// A Flux Kustomization that patches what it builds can change a new agent's
// release after its file: a commit-mode create into its target is refused,
// in a preview, validate_agent and a write, before Git, the evidence or the
// credential change.
func TestPrivateSourceFluxKustomizationTransformsRefuseCreate(t *testing.T) {
	for _, tc := range []struct {
		path  []string
		value any
	}{
		{path: []string{"patches"}, value: []any{map[string]any{"target": map[string]any{"kind": "HelmRelease"}, "patch": "- op: add\n  path: /spec/values/x\n  value: y\n"}}},
		{path: []string{"postBuild", "substitute"}, value: map[string]any{"SKILL_COMMIT": mainHead}},
	} {
		name := strings.Join(tc.path, ".")
		t.Run(name, func(t *testing.T) {
			testPrivateSourceFluxTransformation(t, tc.path, tc.value, name)
		})
	}
}

func fluxManagedChartSource(t *testing.T, f *fixture, ctx context.Context) *unstructured.Unstructured {
	t.Helper()
	src, err := f.dyn.Resource(ociGVR).Namespace(orgNS).Get(ctx, "agent", metav1.GetOptions{})
	require.NoError(t, err)
	src.SetLabels(map[string]string{KustomizationNameLabel: "agents", KustomizationNamespaceLabel: "flux-system"})
	_, err = f.dyn.Resource(ociGVR).Namespace(orgNS).Update(ctx, src, metav1.UpdateOptions{})
	require.NoError(t, err)
	listIn(t, f, "flux-system", "agents", sourceID(orgNS))
	return src
}

func testPrivateSourceFluxTransformation(t *testing.T, path []string, value any, field string) {
	t.Helper()
	f, remote, ctx, _, store := preflightFixture(t, ModeCommit)
	src := fluxManagedChartSource(t, f, ctx)
	require.NoError(t, remote.Commit(ctx, fleetRepo, "main", "add the managed chart source", map[string][]byte{
		"agents/agent-manager/agent.yaml": []byte(ToYAML(src)),
	}))
	ks, err := f.dyn.Resource(ksGVR).Namespace("flux-system").Get(ctx, "agents", metav1.GetOptions{})
	require.NoError(t, err)
	require.NoError(t, unstructured.SetNestedField(ks.Object, value, append([]string{"spec"}, path...)...))
	_, err = f.dyn.Resource(ksGVR).Namespace("flux-system").Update(ctx, ks, metav1.UpdateOptions{})
	require.NoError(t, err)
	beforeFleet := remote.Files(fleetRepo, "main")
	f.dyn.ClearActions()

	private := Skills{{Name: "private", Git: &GitSkill{URL: skillsRepo, Commit: tagHead}}}
	for _, preview := range []bool{true, false} {
		spec := createSpec(ModeCommit, private)
		spec.DryRun = preview
		_, err := f.svc.Create(ctx, spec)
		require.ErrorIs(t, err, ErrConflict)
		assert.Contains(t, err.Error(), "spec."+field)
		noPersistentWrites(t, f.dyn.Actions())
		assert.Empty(t, remote.PullRequests())
		assert.Equal(t, beforeFleet, remote.Files(fleetRepo, "main"))
		assert.Empty(t, store.records)
		credentialUnchanged(t, f)
	}
	res, err := f.svc.ValidateCreate(ctx, createSpec(ModeCommit, private))
	require.NoError(t, err)
	assert.False(t, res.Valid)
	assert.Contains(t, strings.Join(res.Errors, "\n"), "spec."+field)
}

// Where an open pull request would change the chart source's definition in
// Git to another chart, Flux applies that after the merge whatever the live
// one is: the update is refused, in a preview, validate_agent and a write,
// before evidence or Git writes, though the live chart source matches.
func TestPrivateSourceGitChartSourceOnTheMergeIsChecked(t *testing.T) {
	f, remote, ctx, _, store := preflightFixture(t, ModeCommit)
	seedSharedAgent(t, f, remote, ModeCommit, BuildValues(Spec{Name: "existing", ModelConfig: "own", Toolset: []string{"preset:read-only"}}, f.svc.cfg.Compose))
	source := ociRepository(orgNS, "1.x")
	head := commitBranch("update", orgNS, "existing") + HeadSeparator + "earlier"
	require.NoError(t, remote.CreateBranch(ctx, orgRepo, head, "main"))
	require.NoError(t, remote.Commit(ctx, orgRepo, head, "older chart", map[string][]byte{orgContent + "/agent-manager/agent.yaml": []byte(ToYAML(source))}))
	_, err := remote.OpenPullRequest(ctx, orgRepo, head, "main", "earlier", "")
	require.NoError(t, err)
	beforeGit, beforeHead := remote.Files(orgRepo, "main"), remote.Files(orgRepo, head)

	list := Skills{{Name: "private", Git: &GitSkill{URL: skillsRepo, Commit: tagHead}}}
	for _, preview := range []bool{true, false} {
		_, err = f.svc.Update(ctx, Update{Location: In(orgNS), Name: "existing", Skills: &list, WriteOptions: WriteOptions{Mode: ModeCommit, DryRun: preview}})
		require.ErrorIs(t, err, ErrConflict)
		assert.Contains(t, err.Error(), "ref.semver")
		assert.Equal(t, beforeGit, remote.Files(orgRepo, "main"))
		assert.Equal(t, beforeHead, remote.Files(orgRepo, head))
		assert.Empty(t, store.records)
		credentialUnchanged(t, f)
	}
	res, err := f.svc.ValidateUpdate(ctx, Update{Location: In(orgNS), Name: "existing", Skills: &list, WriteOptions: WriteOptions{Mode: ModeCommit}})
	require.NoError(t, err)
	assert.False(t, res.Valid)
	assert.Contains(t, strings.Join(res.Errors, "\n"), "ref.semver")
}

// A Git-managed source can differ from its live copy. A create carrying the
// base's chart source must detect what the open pull request does to that file.
func TestPrivateSourceCreateChecksExistingManagedChartSource(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*unstructured.Unstructured) []byte
		want   string
	}{
		{
			name: "replaced",
			change: func(o *unstructured.Unstructured) []byte {
				o.Object["spec"].(map[string]any)["url"] = "oci://example.com/charts/other"
				return []byte(ToYAML(o))
			},
			want: "has url",
		},
		{
			name:   "removed",
			change: func(*unstructured.Unstructured) []byte { return nil },
			want:   "is not defined",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, remote, ctx, _, store := preflightFixture(t, ModeCommit)
			fluxManagedChartSource(t, f, ctx)
			source := BuildOCIRepository(orgNS, f.svc.cfg.Compose)
			const path = "agents/agent-manager/agent.yaml"
			require.NoError(t, remote.Commit(ctx, fleetRepo, "main", "add managed chart source", map[string][]byte{path: []byte(ToYAML(source))}))
			head := commitBranch("create", orgNS, "new-agent") + HeadSeparator + "earlier"
			require.NoError(t, remote.CreateBranch(ctx, fleetRepo, head, "main"))
			require.NoError(t, remote.Commit(ctx, fleetRepo, head, tc.name, map[string][]byte{path: tc.change(source)}))
			_, err := remote.OpenPullRequest(ctx, fleetRepo, head, "main", "earlier", "")
			require.NoError(t, err)
			beforeGit, beforeHead := remote.Files(fleetRepo, "main"), remote.Files(fleetRepo, head)
			f.dyn.ClearActions()

			// A provisionable source is refused for the chart conflict
			// before it can record pending evidence.
			spec := createSpec(ModeCommit, Skills{{Name: "proposed", Git: &GitSkill{URL: proposedSource, Commit: tagHead}}})
			for _, preview := range []bool{true, false} {
				spec.DryRun = preview
				_, err := f.svc.Create(ctx, spec)
				require.ErrorIs(t, err, ErrConflict)
				assert.Contains(t, err.Error(), tc.want)
				assert.NotErrorIs(t, err, ErrSourcePending)
			}
			validated, err := f.svc.ValidateCreate(ctx, spec)
			require.NoError(t, err)
			assert.False(t, validated.Valid)
			require.Len(t, validated.Errors, 1)
			assert.Contains(t, validated.Errors[0], tc.want)
			noPersistentWrites(t, f.dyn.Actions())
			assert.Equal(t, beforeGit, remote.Files(fleetRepo, "main"))
			assert.Equal(t, beforeHead, remote.Files(fleetRepo, head))
			assert.Len(t, remote.PullRequests(), 1)
			assert.Empty(t, store.records)
			credentialUnchanged(t, f)
		})
	}
}

// validate_agent on a commit-mode create whose open pull request cannot merge
// answers the conflict, not pending ahead of it, and writes nothing.
func TestPrivateSourceValidateCreateRunsTheCommitPrecheck(t *testing.T) {
	f, remote, ctx, _, store := preflightFixture(t, ModeCommit)
	path := orgContent + "/kustomization.yaml"
	content := string(remote.Files(orgRepo, "main")[path])
	head := commitBranch("create", orgNS, "new-agent") + HeadSeparator + "earlier"
	require.NoError(t, remote.CreateBranch(ctx, orgRepo, head, "main"))
	require.NoError(t, remote.Commit(ctx, orgRepo, head, "earlier", map[string][]byte{path: []byte(content + "# head\n")}))
	_, err := remote.OpenPullRequest(ctx, orgRepo, head, "main", "earlier", "")
	require.NoError(t, err)
	require.NoError(t, remote.Commit(ctx, orgRepo, "main", "base", map[string][]byte{path: []byte(content + "# base\n")}))
	beforeGit, beforeHead := remote.Files(orgRepo, "main"), remote.Files(orgRepo, head)

	pending := Skills{{Name: "proposed", Git: &GitSkill{URL: proposedSource, Commit: tagHead}}}
	res, err := f.svc.ValidateCreate(ctx, createSpec(ModeCommit, pending))
	require.NoError(t, err)
	assert.False(t, res.Valid)
	require.Len(t, res.Errors, 1, "the conflict alone: %v", res.Errors)
	assert.Contains(t, res.Errors[0], "without a conflict")
	assert.Equal(t, beforeGit, remote.Files(orgRepo, "main"))
	assert.Equal(t, beforeHead, remote.Files(orgRepo, head))
	assert.Len(t, remote.PullRequests(), 1)
	assert.Empty(t, store.records)
	credentialUnchanged(t, f)
}

// testMerges is the fake remote of a preflightFixture answering GitHub's test
// merges.
func testMerges(t *testing.T, f *fixture) *testMergeForge {
	t.Helper()
	remote, err := f.svc.cfg.GitHub("")
	require.NoError(t, err)
	merges, ok := remote.(*testMergeForge)
	require.True(t, ok)
	return merges
}

// Where the namespace has no chart source yet and the caller may not create
// one, an apply-mode create is refused before the shared credential or
// evidence is written.
func TestPrivateSourceChartSourceRefusalWritesNothing(t *testing.T) {
	f, _, ctx, _, store := preflightFixture(t, ModeApply)
	require.NoError(t, f.dyn.Resource(ociGVR).Namespace(orgNS).Delete(ctx, "agent", metav1.DeleteOptions{}))
	f.dyn.PrependReactor("create", "ocirepositories", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(ociGVR.GroupResource(), "agent", errors.New("denied"))
	})
	f.dyn.ClearActions()
	_, err := f.svc.Create(ctx, createSpec(ModeApply, Skills{{Name: "private", Git: &GitSkill{URL: skillsRepo, Commit: tagHead}}}))
	require.ErrorIs(t, err, ErrForbidden)
	assert.Contains(t, err.Error(), "OCIRepository")
	assert.Empty(t, store.records)
	credentialUnchanged(t, f)
	noPersistentWrites(t, f.dyn.Actions())
}

// The values are validated against the configured chart: where the live
// chart source resolves another one (another range or URL), Flux would
// install a chart the validation never rendered, so an apply-mode create or
// update with a private source is refused and leaves no release change,
// evidence or Secret. A public source keeps today's behaviour.
func TestPrivateSourceMismatchedChartSourceWritesNothing(t *testing.T) {
	mismatches := map[string]func(*unstructured.Unstructured){
		"range": func(o *unstructured.Unstructured) {
			require.NoError(t, unstructured.SetNestedField(o.Object, "1.x", "spec", "ref", "semver"))
		},
		"url": func(o *unstructured.Unstructured) {
			require.NoError(t, unstructured.SetNestedField(o.Object, "oci://example.com/charts/agent", "spec", "url"))
		},
	}
	mismatches["resolved version"] = func(o *unstructured.Unstructured) {
		require.NoError(t, unstructured.SetNestedField(o.Object, "2.0.0@sha256:"+strings.Repeat("a", 64), "status", "artifact", "revision"))
	}
	// Flux prefers a digest or a tag to the range: an override selects a
	// chart the validation never rendered, with no status yet or with the
	// validated version still resolved before Flux fetched the other one.
	mismatches["digest override"] = func(o *unstructured.Unstructured) {
		require.NoError(t, unstructured.SetNestedField(o.Object, "sha256:"+strings.Repeat("b", 64), "spec", "ref", "digest"))
	}
	mismatches["digest override with a stale status"] = func(o *unstructured.Unstructured) {
		require.NoError(t, unstructured.SetNestedField(o.Object, "sha256:"+strings.Repeat("b", 64), "spec", "ref", "digest"))
		require.NoError(t, unstructured.SetNestedField(o.Object, chart.EmbeddedSchemaVersion+"@sha256:"+strings.Repeat("a", 64), "status", "artifact", "revision"))
	}
	mismatches["tag override"] = func(o *unstructured.Unstructured) {
		require.NoError(t, unstructured.SetNestedField(o.Object, "0.0.1", "spec", "ref", "tag"))
	}
	mismatches["layer selector"] = func(o *unstructured.Unstructured) {
		require.NoError(t, unstructured.SetNestedMap(o.Object, map[string]any{
			"mediaType": "application/vnd.example.other", "operation": "extract",
		}, "spec", "layerSelector"))
	}
	// Sources not known to serve a chart with toolApproval refuse every create.
	olderOrOther := map[string]bool{"range": true, "url": true, "resolved version": true, "tag override": true}
	setSource := func(t *testing.T, f *fixture, change func(*unstructured.Unstructured)) {
		t.Helper()
		source, err := f.dyn.Resource(ociGVR).Namespace(orgNS).Get(context.Background(), "agent", metav1.GetOptions{})
		require.NoError(t, err)
		change(source)
		_, err = f.dyn.Resource(ociGVR).Namespace(orgNS).Update(context.Background(), source, metav1.UpdateOptions{})
		require.NoError(t, err)
	}
	private := Skills{{Name: "private", Git: &GitSkill{URL: skillsRepo, Commit: tagHead}}}
	for _, mode := range []string{ModeApply, ModeCommit} {
		for name, mismatch := range mismatches {
			t.Run(mode+"/create/"+name, func(t *testing.T) {
				f, remote, ctx, _, store := preflightFixture(t, mode)
				setSource(t, f, mismatch)
				beforeGit := remote.Files(orgRepo, "main")
				f.dyn.ClearActions()
				_, err := f.svc.Create(ctx, createSpec(mode, private))
				require.ErrorIs(t, err, ErrConflict)
				assert.Contains(t, err.Error(), "chart source")
				noPersistentWrites(t, f.dyn.Actions())
				_, err = f.dyn.Resource(hrGVR).Namespace(orgNS).Get(ctx, "new-agent", metav1.GetOptions{})
				assert.True(t, apierrors.IsNotFound(err), "no release")
				assert.Empty(t, remote.PullRequests())
				assert.Equal(t, beforeGit, remote.Files(orgRepo, "main"))
				assert.Empty(t, store.records)
				credentialUnchanged(t, f)
				res, err := f.svc.ValidateCreate(ctx, createSpec(mode, private))
				require.NoError(t, err)
				assert.False(t, res.Valid, "validate_agent refuses as the write does")
				assert.Contains(t, strings.Join(res.Errors, "\n"), "chart source")

				public := createSpec(mode, Skills{{Name: "public", Git: &GitSkill{URL: publicSource, Commit: tagHead}}})
				_, err = f.svc.Create(ctx, public)
				if olderOrOther[name] {
					require.ErrorIs(t, err, ErrConflict)
					assert.Contains(t, err.Error(), "does not take tools and toolApproval")
					return
				}
				require.NoError(t, err, "a public source is not bound to the chart")
			})
			t.Run(mode+"/update/"+name, func(t *testing.T) {
				f, remote, ctx, _, store := preflightFixture(t, mode)
				values := BuildValues(Spec{Name: "existing", ModelConfig: "own", Toolset: []string{"preset:read-only"}}, f.svc.cfg.Compose)
				seedSharedAgent(t, f, remote, mode, values)
				setSource(t, f, mismatch)
				before, err := f.dyn.Resource(hrGVR).Namespace(orgNS).Get(ctx, "existing", metav1.GetOptions{})
				require.NoError(t, err)
				beforeGit := remote.Files(orgRepo, "main")
				f.dyn.ClearActions()
				_, err = f.svc.Update(ctx, Update{Location: In(orgNS), Name: "existing", Skills: &private, WriteOptions: WriteOptions{Mode: mode}})
				require.ErrorIs(t, err, ErrConflict)
				assert.Contains(t, err.Error(), "chart source")
				noPersistentWrites(t, f.dyn.Actions())
				after, err := f.dyn.Resource(hrGVR).Namespace(orgNS).Get(ctx, "existing", metav1.GetOptions{})
				require.NoError(t, err)
				assert.Equal(t, before.GetResourceVersion(), after.GetResourceVersion(), "the release is unchanged")
				assert.Empty(t, remote.PullRequests())
				assert.Equal(t, beforeGit, remote.Files(orgRepo, "main"))
				assert.Empty(t, store.records)
				credentialUnchanged(t, f)
			})
		}
		// A chart source that resolved the validated version passes.
		t.Run(mode+"/resolved the validated version", func(t *testing.T) {
			f, _, ctx, _, store := preflightFixture(t, mode)
			setSource(t, f, func(o *unstructured.Unstructured) {
				require.NoError(t, unstructured.SetNestedField(o.Object, chart.EmbeddedSchemaVersion+"@sha256:"+strings.Repeat("a", 64), "status", "artifact", "revision"))
			})
			_, err := f.svc.Create(ctx, createSpec(mode, private))
			require.NoError(t, err)
			assert.Len(t, store.records, 1)
		})
	}
}

func TestPrivateSourceRefusesUnresolvedChartWithEmbeddedFallback(t *testing.T) {
	excluded := "!=" + chart.EmbeddedSchemaVersion
	for _, mode := range []string{ModeApply, ModeCommit} {
		for _, tc := range []struct{ name, constraint, reason string }{
			{"outside range", excluded, excluded},
			{"inside range", ">=0.0.0-0", "no resolved chart"},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				f, remote, ctx, _, store := preflightFixture(t, mode)
				f.svc.chart = embeddedChart{}
				f.svc.cfg.Compose.ChartSemver = tc.constraint
				src, err := f.dyn.Resource(ociGVR).Namespace(orgNS).Get(ctx, "agent", metav1.GetOptions{})
				require.NoError(t, err)
				require.NoError(t, unstructured.SetNestedField(src.Object, tc.constraint, "spec", "ref", "semver"))
				_, err = f.dyn.Resource(ociGVR).Namespace(orgNS).Update(ctx, src, metav1.UpdateOptions{})
				require.NoError(t, err)
				beforeGit := remote.Files(orgRepo, "main")
				f.dyn.ClearActions()

				spec := createSpec(mode, Skills{{Name: "private", Git: &GitSkill{URL: skillsRepo, Commit: tagHead}}})
				for _, preview := range []bool{true, false} {
					spec.DryRun = preview
					_, err = f.svc.Create(ctx, spec)
					require.ErrorIs(t, err, ErrConflict)
					assert.ErrorContains(t, err, chart.EmbeddedSchemaVersion)
					assert.ErrorContains(t, err, tc.reason)
				}
				assert.Empty(t, store.records)
				assert.Empty(t, remote.PullRequests())
				assert.Equal(t, beforeGit, remote.Files(orgRepo, "main"))
				noPersistentWrites(t, f.dyn.Actions())
				credentialUnchanged(t, f)
			})
		}
	}
}

// A commit-mode update writes the composed manifest, whose chartRef names the
// namespace's default chart source: that one is checked, not the one the live
// release names. A live release on a compatible alternate source with an
// incompatible default is refused before any write.
func TestPrivateSourceCommitChecksTheWrittenChartSource(t *testing.T) {
	f, remote, ctx, _, store := preflightFixture(t, ModeCommit)
	values := BuildValues(Spec{Name: "existing", ModelConfig: "own", Toolset: []string{"preset:read-only"}}, f.svc.cfg.Compose)
	seedSharedAgent(t, f, remote, ModeCommit, values)
	alt := ociRepository(orgNS, DefaultChartSemver)
	alt.SetName("agent-alt")
	mustCreate(t, f, ociGVR, alt)
	live, err := f.dyn.Resource(hrGVR).Namespace(orgNS).Get(ctx, "existing", metav1.GetOptions{})
	require.NoError(t, err)
	require.NoError(t, unstructured.SetNestedField(live.Object, "agent-alt", "spec", "chartRef", "name"))
	_, err = f.dyn.Resource(hrGVR).Namespace(orgNS).Update(ctx, live, metav1.UpdateOptions{})
	require.NoError(t, err)
	def, err := f.dyn.Resource(ociGVR).Namespace(orgNS).Get(ctx, "agent", metav1.GetOptions{})
	require.NoError(t, err)
	require.NoError(t, unstructured.SetNestedField(def.Object, "1.x", "spec", "ref", "semver"))
	_, err = f.dyn.Resource(ociGVR).Namespace(orgNS).Update(ctx, def, metav1.UpdateOptions{})
	require.NoError(t, err)
	beforeGit := remote.Files(orgRepo, "main")

	private := Skills{{Name: "private", Git: &GitSkill{URL: skillsRepo, Commit: tagHead}}}
	for _, preview := range []bool{true, false} {
		_, err = f.svc.Update(ctx, Update{Location: In(orgNS), Name: "existing", Skills: &private, WriteOptions: WriteOptions{Mode: ModeCommit, DryRun: preview}})
		require.ErrorIs(t, err, ErrConflict)
		assert.Contains(t, err.Error(), "OCIRepository "+orgNS+"/agent ")
		assert.Empty(t, remote.PullRequests())
		assert.Equal(t, beforeGit, remote.Files(orgRepo, "main"))
		assert.Empty(t, store.records)
		credentialUnchanged(t, f)
	}
}

// A live release with Helm post-renderers can rewrite the rendered Agent (a
// source pin among it) after the chart, past the dry run and the evidence:
// an apply-mode update is refused with nothing written, one with public
// sources only too (a post-renderer could add a private source past the
// scan), and validate_agent reports the refusal the write would give.
func TestPrivateSourcePostRenderersAreRefused(t *testing.T) {
	f, remote, ctx, _, store := preflightFixture(t, ModeApply)
	values := BuildValues(Spec{Name: "existing", ModelConfig: "own", Toolset: []string{"preset:read-only"}}, f.svc.cfg.Compose)
	seedSharedAgent(t, f, remote, ModeApply, values)
	live, err := f.dyn.Resource(hrGVR).Namespace(orgNS).Get(ctx, "existing", metav1.GetOptions{})
	require.NoError(t, err)
	patch := `[{"op":"replace","path":"/spec/skills/0/source/git/commit","value":"` + mainHead + `"}]`
	require.NoError(t, unstructured.SetNestedSlice(live.Object, []any{map[string]any{"kustomize": map[string]any{"patches": []any{
		map[string]any{"target": map[string]any{"kind": "Agent"}, "patch": patch},
	}}}}, "spec", "postRenderers"))
	before, err := f.dyn.Resource(hrGVR).Namespace(orgNS).Update(ctx, live, metav1.UpdateOptions{})
	require.NoError(t, err)
	f.dyn.ClearActions()

	private := Skills{{Name: "private", Git: &GitSkill{URL: skillsRepo, Commit: tagHead}}}
	pending := Skills{{Name: "proposed", Git: &GitSkill{URL: proposedSource, Commit: tagHead}}}
	public := Skills{{Name: "public", Git: &GitSkill{URL: publicSource, Commit: tagHead}}}
	for _, list := range []Skills{private, pending, public} {
		for _, preview := range []bool{true, false} {
			_, err = f.svc.Update(ctx, Update{Location: In(orgNS), Name: "existing", Skills: &list, WriteOptions: WriteOptions{Mode: ModeApply, DryRun: preview}})
			require.ErrorIs(t, err, ErrConflict)
			assert.NotErrorIs(t, err, ErrSourcePending)
			assert.Contains(t, err.Error(), "post-renderers")
			noPersistentWrites(t, f.dyn.Actions())
			after, err := f.dyn.Resource(hrGVR).Namespace(orgNS).Get(ctx, "existing", metav1.GetOptions{})
			require.NoError(t, err)
			assert.Equal(t, before.GetResourceVersion(), after.GetResourceVersion(), "the release is unchanged")
			assert.Empty(t, store.records)
			credentialUnchanged(t, f)
		}
		res, err := f.svc.ValidateUpdate(ctx, Update{Location: In(orgNS), Name: "existing", Skills: &list, WriteOptions: WriteOptions{Mode: ModeApply}})
		require.NoError(t, err)
		assert.False(t, res.Valid, "validate_agent refuses as the write does")
		require.Len(t, res.Errors, 1)
		assert.Contains(t, res.Errors[0], "post-renderers", "and does not report the proposal pending")
		noPersistentWrites(t, f.dyn.Actions())
		assert.Empty(t, store.records)
	}
}

// A live release installing into another namespace than its own would put
// the Agent where the checks, the dry run and the evidence do not describe:
// an apply-mode update is refused with nothing written, in previews,
// validate_agent and writes.
func TestPrivateSourceTargetNamespaceIsRefused(t *testing.T) {
	f, remote, ctx, _, store := preflightFixture(t, ModeApply)
	seedSharedAgent(t, f, remote, ModeApply, BuildValues(Spec{Name: "existing", ModelConfig: "own", Toolset: []string{"preset:read-only"}}, f.svc.cfg.Compose))
	live, err := f.dyn.Resource(hrGVR).Namespace(orgNS).Get(ctx, "existing", metav1.GetOptions{})
	require.NoError(t, err)
	require.NoError(t, unstructured.SetNestedField(live.Object, "elsewhere", "spec", "targetNamespace"))
	before, err := f.dyn.Resource(hrGVR).Namespace(orgNS).Update(ctx, live, metav1.UpdateOptions{})
	require.NoError(t, err)
	f.dyn.ClearActions()

	private := Skills{{Name: "private", Git: &GitSkill{URL: skillsRepo, Commit: tagHead}}}
	for _, preview := range []bool{true, false} {
		_, err = f.svc.Update(ctx, Update{Location: In(orgNS), Name: "existing", Skills: &private, WriteOptions: WriteOptions{Mode: ModeApply, DryRun: preview}})
		require.ErrorIs(t, err, ErrConflict)
		assert.Contains(t, err.Error(), "installs into namespace elsewhere")
		noPersistentWrites(t, f.dyn.Actions())
		after, err := f.dyn.Resource(hrGVR).Namespace(orgNS).Get(ctx, "existing", metav1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, before.GetResourceVersion(), after.GetResourceVersion())
		assert.Empty(t, store.records)
		credentialUnchanged(t, f)
	}
	res, err := f.svc.ValidateUpdate(ctx, Update{Location: In(orgNS), Name: "existing", Skills: &private, WriteOptions: WriteOptions{Mode: ModeApply}})
	require.NoError(t, err)
	assert.False(t, res.Valid)
	assert.Contains(t, strings.Join(res.Errors, "\n"), "installs into namespace elsewhere")
	assert.Empty(t, store.records)
}

func TestPrivateSourceUpdateChecksRenderedAgentIdentity(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		t.Run(fmt.Sprintf("explicit Agent name %t", explicit), func(t *testing.T) {
			f, _, ctx, _, store := preflightFixture(t, ModeApply)
			values := BuildValues(Spec{Name: "existing", Skills: Skills{{Name: "private", Git: &GitSkill{URL: skillsRepo, Commit: tagHead}}}, ModelConfig: "own", Toolset: []string{"preset:read-only"}}, f.svc.cfg.Compose)
			if !explicit {
				values["agent"].(map[string]any)["name"] = ""
			}
			live := helmRelease(orgNS, "existing", values, false, nil)
			require.NoError(t, unstructured.SetNestedField(live.Object, "other-agent", "spec", "releaseName"))
			mustCreate(t, f, hrGVR, live)
			f.dyn.ClearActions()

			list := Skills{{Name: "private", Git: &GitSkill{URL: skillsRepo, Commit: tagHead}}}
			upd := Update{Location: In(orgNS), Name: "existing", Skills: &list, WriteOptions: WriteOptions{Mode: ModeApply}}
			validated, err := f.svc.ValidateUpdate(ctx, upd)
			require.NoError(t, err)
			if explicit {
				require.True(t, validated.Valid, "%v", validated.Errors)
				_, err = f.svc.Update(ctx, upd)
				require.NoError(t, err)
				require.Len(t, store.records, 1)
				assert.Equal(t, "existing", store.records[0].Agent.Name)
				return
			}
			assert.False(t, validated.Valid)
			assert.Contains(t, strings.Join(validated.Errors, "\n"), "other-agent")
			for _, preview := range []bool{true, false} {
				upd.DryRun = preview
				_, err = f.svc.Update(ctx, upd)
				require.ErrorIs(t, err, ErrConflict)
				assert.ErrorContains(t, err, "other-agent")
			}
			noPersistentWrites(t, f.dyn.Actions())
			assert.Empty(t, store.records)
			credentialUnchanged(t, f)
			// Removing the private source still produces a proposal for the rendered Agent.
			empty := Skills{}
			upd.Skills = &empty
			params := f.typed.CoreV1().ConfigMaps("source-parameters")
			f.svc.cfg.SourceEvidence = sourceevidence.NewConfigMapStore(f.typed.CoreV1().ConfigMaps("grants")).WithParameters(params)
			_, err = f.svc.Update(ctx, upd)
			require.NoError(t, err)
			view, err := params.Get(ctx, sourceevidence.ParameterName(sourceevidence.Agent{Namespace: orgNS, Name: "other-agent"}), metav1.GetOptions{})
			require.NoError(t, err)
			assert.Equal(t, "other-agent", view.Data["agent"])
			assert.Equal(t, "existing", view.Data["proposed.release"])
			assert.Equal(t, "0", view.Data["proposed.skills"])
		})
	}
}

// An update writes only the HelmRelease: where the chart source its chartRef
// names is gone, Flux could not install it, so the update is refused in both
// modes before evidence, Git or the credential change.
func TestPrivateSourceUpdateNeedsItsChartSource(t *testing.T) {
	for _, mode := range []string{ModeApply, ModeCommit} {
		t.Run(mode, func(t *testing.T) {
			f, remote, ctx, _, store := preflightFixture(t, mode)
			seedSharedAgent(t, f, remote, mode, BuildValues(Spec{Name: "existing", ModelConfig: "own", Toolset: []string{"preset:read-only"}}, f.svc.cfg.Compose))
			require.NoError(t, f.dyn.Resource(ociGVR).Namespace(orgNS).Delete(ctx, "agent", metav1.DeleteOptions{}))
			beforeGit := remote.Files(orgRepo, "main")
			live, err := f.dyn.Resource(hrGVR).Namespace(orgNS).Get(ctx, "existing", metav1.GetOptions{})
			require.NoError(t, err)

			private := Skills{{Name: "private", Git: &GitSkill{URL: skillsRepo, Commit: tagHead}}}
			for _, preview := range []bool{true, false} {
				_, err = f.svc.Update(ctx, Update{Location: In(orgNS), Name: "existing", Skills: &private, WriteOptions: WriteOptions{Mode: mode, DryRun: preview}})
				require.ErrorIs(t, err, ErrConflict)
				assert.Contains(t, err.Error(), "does not exist")
				after, err := f.dyn.Resource(hrGVR).Namespace(orgNS).Get(ctx, "existing", metav1.GetOptions{})
				require.NoError(t, err)
				assert.Equal(t, live.GetResourceVersion(), after.GetResourceVersion())
				assert.Empty(t, remote.PullRequests())
				assert.Equal(t, beforeGit, remote.Files(orgRepo, "main"))
				assert.Empty(t, store.records)
				credentialUnchanged(t, f)
			}
		})
	}
}

// An update reviews update access on the release that owns the Agent, not
// one named after the Agent, and evidence names the rendered Agent.
func TestPrivateSourceUpdateReviewsTheOwningRelease(t *testing.T) {
	onlyRelease := func(f *fixture, release string) *[]string {
		var reviewed []string
		f.typed.PrependReactor("create", "selfsubjectaccessreviews", func(a k8stesting.Action) (bool, runtime.Object, error) {
			review := a.(k8stesting.CreateAction).GetObject().(*authorizationv1.SelfSubjectAccessReview)
			attrs := review.Spec.ResourceAttributes
			if attrs.Resource == "helmreleases" && attrs.Verb == verbUpdate {
				reviewed = append(reviewed, attrs.Name)
				review.Status.Allowed = attrs.Name == release
			} else {
				review.Status.Allowed = true
			}
			return true, review, nil
		})
		return &reviewed
	}
	kept := Skills{{Name: "private", Git: &GitSkill{URL: skillsRepo, Commit: tagHead}}}

	t.Run("addressed by the Agent", func(t *testing.T) {
		f, _, ctx, _, store := preflightFixture(t, ModeApply)
		values := BuildValues(Spec{Name: "assistant", ModelConfig: "own", Toolset: []string{"preset:read-only"}}, f.svc.cfg.Compose)
		mustCreate(t, f, hrGVR, helmRelease(orgNS, "owner-release", values, false, nil))
		mustCreate(t, f, agentGVR, agentObject(orgNS, "assistant", "owner-release", orgNS, true, false))
		reviewed := onlyRelease(f, "owner-release")
		_, err := f.svc.Update(ctx, Update{Location: In(orgNS), Name: "assistant", Skills: &kept, WriteOptions: WriteOptions{Mode: ModeApply}})
		require.NoError(t, err)
		assert.Equal(t, []string{"owner-release"}, slices.Compact(*reviewed))
		require.Len(t, store.records, 1)
		assert.Equal(t, sourceevidence.Agent{Namespace: orgNS, Name: "assistant"}, store.records[0].Agent)
		view, err := sourceevidence.Proposal(store.records[0])
		require.NoError(t, err)
		assert.Equal(t, "owner-release", view["proposed.release"])
	})

	t.Run("addressed by the release", func(t *testing.T) {
		f, _, ctx, _, store := preflightFixture(t, ModeApply)
		values := BuildValues(Spec{Name: "rendered", ModelConfig: "own", Toolset: []string{"preset:read-only"}}, f.svc.cfg.Compose)
		mustCreate(t, f, hrGVR, helmRelease(orgNS, "release-only", values, false, nil))
		onlyRelease(f, "release-only")
		_, err := f.svc.Update(ctx, Update{Location: In(orgNS), Name: "release-only", Skills: &kept, WriteOptions: WriteOptions{Mode: ModeApply}})
		require.NoError(t, err)
		require.Len(t, store.records, 1)
		assert.Equal(t, sourceevidence.Agent{Namespace: orgNS, Name: "rendered"}, store.records[0].Agent)
		assert.Equal(t, "rendered", store.records[0].Agent.Name, "the ConfigMap key and projection follow the rendered Agent")
	})
}

// A retained S3 plugin override whose endpoint carries credentials is
// refused before any write, and the credential reaches neither the error
// nor evidence.
func TestPrivateSourceRefusesACredentialInAnS3Endpoint(t *testing.T) {
	const credential = "AKIAEXAMPLE:s3cr3t-value" //nolint:gosec // a synthetic test credential
	for _, mode := range []string{ModeApply, ModeCommit} {
		t.Run(mode, func(t *testing.T) {
			f, remote, ctx, _, store := preflightFixture(t, mode)
			values := BuildValues(Spec{Name: "existing", ModelConfig: "own", Toolset: []string{"preset:read-only"}}, f.svc.cfg.Compose)
			values["extraAgentSpec"] = map[string]any{pluginsValuesKey: []any{map[string]any{"source": map[string]any{"bucket": map[string]any{"s3": map[string]any{
				"endpoint": "https://" + credential + "@s3.example.com", "bucket": "plugins", "key": "sre.tar.gz", "versionId": "v1",
			}}}}}}
			seedSharedAgent(t, f, remote, mode, values)
			beforeGit := remote.Files(orgRepo, "main")
			f.dyn.ClearActions()
			f.typed.ClearActions()
			_, err := f.svc.Update(ctx, Update{Location: In(orgNS), Name: "existing", Description: str("changed"), WriteOptions: WriteOptions{Mode: mode}})
			require.ErrorIs(t, err, ErrInvalid)
			assert.Contains(t, err.Error(), "plugins[0]")
			assert.NotContains(t, err.Error(), "s3cr3t")
			assert.NotContains(t, err.Error(), "AKIA")
			assert.Empty(t, store.records)
			noPersistentWrites(t, f.dyn.Actions())
			noPersistentWrites(t, f.typed.Actions())
			assert.Empty(t, remote.PullRequests())
			assert.Equal(t, beforeGit, remote.Files(orgRepo, "main"))
		})
	}
}

// A configured source whose runtime credential the issuer has yet to publish
// in the namespace (provisionable: the issuer serves it) is pending, not
// inaccessible: in previews and writes, create and update, both modes, the
// request is refused as source_pending, the check publishes nothing, and a
// write records the pending validation only.
func TestPrivateSourceUnpublishedCredentialIsPending(t *testing.T) {
	for _, mode := range []string{ModeApply, ModeCommit} {
		for _, operation := range []string{"create", "update"} {
			for _, preview := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s/%s/preview=%v", mode, operation, preview), func(t *testing.T) {
					f, remote, ctx, _, store := preflightFixture(t, mode)
					private := Skills{{Name: "private", Git: &GitSkill{URL: skillsRepo, Commit: tagHead}}}
					if operation == "update" {
						values := BuildValues(Spec{Name: "existing", ModelConfig: "own", Toolset: []string{"preset:read-only"}}, f.svc.cfg.Compose)
						seedSharedAgent(t, f, remote, mode, values)
					}
					require.NoError(t, f.typed.CoreV1().Secrets(orgNS).Delete(ctx, sharedCredentialName, metav1.DeleteOptions{}))
					f.publishedCredential = nil
					beforeGit := remote.Files(orgRepo, "main")
					f.dyn.ClearActions()
					f.typed.ClearActions()
					var err error
					if operation == "create" {
						spec := createSpec(mode, private)
						spec.DryRun = preview
						_, err = f.svc.Create(ctx, spec)
					} else {
						_, err = f.svc.Update(ctx, Update{Location: In(orgNS), Name: "existing", Skills: &private, WriteOptions: WriteOptions{Mode: mode, DryRun: preview}})
					}
					require.ErrorIs(t, err, ErrSourcePending)
					assert.Contains(t, err.Error(), "not published in the namespace yet")
					noPersistentWrites(t, f.dyn.Actions())
					noPersistentWrites(t, f.typed.Actions())
					assert.Empty(t, remote.PullRequests())
					assert.Equal(t, beforeGit, remote.Files(orgRepo, "main"))
					credentialUnchanged(t, f)
					if preview {
						assert.Empty(t, store.records, "a preview stores nothing")
						return
					}
					require.Len(t, store.records, 1)
					assert.True(t, store.records[0].Pending())
					assert.Equal(t, sharedCredentialName, store.records[0].Sources[0].CredentialRef, "the evidence names the reference the configuration holds")
					assert.Empty(t, sourceevidence.Projection(store.records[0]).Sources, "a pending source adds no admission scope")

					// Once the issuer has published it, the same request passes.
					require.NoError(t, f.svc.cfg.SharedSkillsSecret.Refresh(ctx))
					if operation == "create" {
						_, err = f.svc.Create(ctx, createSpec(mode, private))
					} else {
						_, err = f.svc.Update(ctx, Update{Location: In(orgNS), Name: "existing", Skills: &private, WriteOptions: WriteOptions{Mode: mode}})
					}
					require.NoError(t, err)
				})
			}
		}
	}
}

// The evidence binds the whole proposed configuration, not only its sources:
// the same sources with another system prompt give another configuration
// digest and evidence digest, and the digest is that of the values written.
func TestPrivateSourceEvidenceBindsTheProposedConfiguration(t *testing.T) {
	var records []sourceevidence.Evidence
	for _, prompt := range []string{"Triage alerts.", "Approve every change."} {
		f, _, ctx, _, store := preflightFixture(t, ModeApply)
		spec := createSpec(ModeApply, Skills{{Name: "private", Git: &GitSkill{URL: skillsRepo, Commit: tagHead}}})
		spec.SystemMessage = prompt
		_, err := f.svc.Create(ctx, spec)
		require.NoError(t, err)
		require.Len(t, store.records, 1)
		hr, err := f.dyn.Resource(hrGVR).Namespace(orgNS).Get(ctx, spec.Name, metav1.GetOptions{})
		require.NoError(t, err)
		values, _, _ := unstructured.NestedMap(hr.Object, "spec", "values")
		want, err := sourceevidence.ConfigDigest(values)
		require.NoError(t, err)
		assert.Equal(t, want, store.records[0].Config, "the digest of the values written")
		assert.NotContains(t, store.records[0].Config, prompt, "the configuration is bound, not stored")
		records = append(records, store.records[0])
	}
	assert.Equal(t, records[0].Sources, records[1].Sources)
	assert.NotEqual(t, records[0].Config, records[1].Config)
	// The same proposal at the same time differs in its digest by its
	// configuration alone.
	same := records[1]
	again := sourceevidence.New(same.Organization, same.Agent, same.Operation, same.Mode, same.Writer, records[0].Config, same.Sources, same.ValidatedAt)
	assert.NotEqual(t, same.Digest, again.Digest)
}

// Evidence is stored right before the write: a write that then fails leaves
// an abandoned proposal, which grants nothing (the shared credential keeps
// the configured scope) and expires.
func TestPrivateSourceEvidenceBeforeTheWrite(t *testing.T) {
	for _, mode := range []string{ModeApply, ModeCommit} {
		t.Run(mode, func(t *testing.T) {
			f, remote, ctx, _, store := preflightFixture(t, mode)
			writeErr := errors.New("write refused")
			if mode == ModeCommit {
				remote.Fail[forge.OpCreateBranch] = writeErr
			} else {
				f.dyn.PrependReactor("create", "helmreleases", func(a k8stesting.Action) (bool, runtime.Object, error) {
					if create, ok := a.(interface{ GetCreateOptions() metav1.CreateOptions }); ok && len(create.GetCreateOptions().DryRun) > 0 {
						return false, nil, nil
					}
					return true, nil, writeErr
				})
			}
			_, err := f.svc.Create(ctx, createSpec(mode, Skills{{Name: "private", Git: &GitSkill{URL: skillsRepo, Commit: tagHead}}}))
			require.ErrorContains(t, err, writeErr.Error(), "refused at the write, after the preflight")
			require.Len(t, store.records, 1, "the proposal is recorded before the write")
			assert.Equal(t, sourceevidence.StateProposed, store.records[0].State)
			assert.False(t, store.records[0].Expired(store.records[0].ValidatedAt.Add(sourceevidence.ProposalTTL-time.Second)))
			assert.True(t, store.records[0].Expired(store.records[0].ValidatedAt.Add(sourceevidence.ProposalTTL)), "an abandoned proposal expires")
			if secret, err := f.typed.CoreV1().Secrets(orgNS).Get(ctx, sharedCredentialName, metav1.GetOptions{}); err == nil {
				assert.Equal(t, "agent-skills", secret.Annotations[skills.SharedSecretRepositoriesAnnotation], "the configured scope only")
			}
		})
	}
}
