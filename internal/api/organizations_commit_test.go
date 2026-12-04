package api

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"

	"filippo.io/age"
	apov1alpha1 "github.com/giantswarm/agent-platform-operator/api/v1alpha1"
	"github.com/giantswarm/credential-api/destinations"
	"github.com/giantswarm/gitops-commit/commit"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/yaml"

	"github.com/giantswarm/agent-manager/internal/agents"
	"github.com/giantswarm/agent-manager/internal/organizations"
	"github.com/giantswarm/agent-manager/internal/tags/tagstest"
)

var mcRepo = commit.Repository{Owner: "giantswarm", Name: "gazelle-config"}

// The layout the commit-mode tests write against: the installation's
// Kustomization applies objectsPath, whose kustomization.yaml lists the
// organizations' files; each organization's own Kustomization applies its
// content path.
const (
	objectsPath  = "management-clusters/gazelle/agent-platform-organizations"
	paymentsFile = objectsPath + "/payments.yaml"
	paymentsPath = "agent-platform/organizations/payments"
	// aboveObjects is a kustomization above the objects path, outside it:
	// no organization write changes it.
	aboveObjects = "management-clusters/gazelle/kustomization.yaml"
)

// aboveObjectsContent is what aboveObjects holds on the base branch.
const aboveObjectsContent = "resources:\n  - apps\n"

// sopsCovering is a .sops.yaml whose one creation rule covers pathRegex,
// for a fresh age key; no private key is kept and nothing is decrypted.
func sopsCovering(t *testing.T, pathRegex string) []byte {
	t.Helper()
	id, err := age.GenerateX25519Identity()
	require.NoError(t, err)
	return []byte("creation_rules:\n  - age: " + id.Recipient().String() + "\n    path_regex: " + pathRegex + "\n    encrypted_regex: ^(data|stringData)$\n")
}

// commitFixture is newOrgFixture with mode commit configured over
// gitops-commit's fake forge, and a caller who holds a GitHub grant. base
// seeds the repository's main branch.
func commitFixture(t *testing.T, base map[string][]byte, objs ...runtime.Object) (*orgFixture, *commit.Fake) {
	t.Helper()
	return commitFixtureWith(t, base, nil, objs...)
}

// commitFixtureWith is commitFixture whose remote is wrap of the fake forge,
// when wrap is given: a test steps in between the remote's calls.
func commitFixtureWith(t *testing.T, base map[string][]byte, wrap func(*commit.Fake) organizations.GitHubRemote, objs ...runtime.Object) (*orgFixture, *commit.Fake) {
	t.Helper()
	fake := commit.NewFake()
	var remoteOf organizations.GitHubRemote = fake
	if wrap != nil {
		remoteOf = wrap(fake)
	}
	files := map[string][]byte{
		objectsPath + "/kustomization.yaml": []byte("resources: []\n"),
		aboveObjects:                        []byte(aboveObjectsContent),
		".sops.yaml":                        sopsCovering(t, `^agent-platform/organizations/.*\.enc\.yaml$`),
	}
	for p, c := range base {
		files[p] = c
	}
	fake.AddBranch(mcRepo, "main", files)
	f := newOrgFixtureWith(t, func(cfg *organizations.Config) {
		remote := func(token string) (organizations.GitHubRemote, error) {
			require.Equal(t, "ghu_person", token)
			return remoteOf, nil
		}
		var err error
		cfg.Commit, err = organizations.NewCommitConfig(remote, mcRepo.String(), "main", objectsPath, "")
		require.NoError(t, err)
		cfg.Commit.User = func(context.Context) (*agents.GitHubUserAccessToken, error) {
			return &agents.GitHubUserAccessToken{Login: "jane", Token: "ghu_person", App: "agent-manager"}, nil // #nosec G101 -- fixture grant
		}
	}, objs...)
	seedList(t, f.dyn, orgNS, listOf(objs))
	return f, fake
}

// listOf is the credential-destinations list credential-api keeps for the
// objects of objs in orgNS.
func listOf(objs []runtime.Object) map[string]any {
	var objects []map[string]any
	for _, o := range objs {
		if u, ok := o.(*unstructured.Unstructured); ok && u.GetNamespace() == orgNS {
			objects = append(objects, u.Object)
		}
	}
	entries := map[string]any{}
	for secret, entry := range destinations.ListOf(objects) {
		entries[secret] = entry
	}
	return entries
}

func parseFile(t *testing.T, raw []byte) *unstructured.Unstructured {
	t.Helper()
	obj := map[string]any{}
	require.NoError(t, yaml.Unmarshal(raw, &obj), string(raw))
	return &unstructured.Unstructured{Object: obj}
}

// fromGitLabels are the labels Flux puts on what a Kustomization applies.
func fromGitLabels(ks string) map[string]string {
	return map[string]string{agents.KustomizationNameLabel: ks, agents.KustomizationNamespaceLabel: "flux-giantswarm"}
}

// A create in commit mode opens one pull request as the person with the
// Organization's file in the objects path, its admins in spec.admins, kept
// from Flux's prune; no RoleBinding file and nothing live. Its content path
// and the public path in it start with an empty kustomization.yaml each; the
// content path's lists no public, so the organization's own Kustomization
// never applies the public files. What the caller's RBAC refuses is refused
// before any pull request.
func TestCreateOrganizationInCommitModeOpensOnePullRequest(t *testing.T) {
	f, fake := commitFixture(t, nil)
	f.dropOrganization(t, "payments")
	args := map[string]any{"name": "payments", "displayName": "Payments", "adminGroups": []any{"payments-leads"}, "mode": "commit"}
	// namesBoth checks that said names each path with the Kustomization
	// that applies it.
	namesBoth := func(said, what string) {
		t.Helper()
		assert.Equal(t, "agents-payments", appliedBy(said, paymentsPath), "%s names the content path's Kustomization: %s", what, said)
		assert.Equal(t, "public-agents-payments", appliedBy(said, paymentsPath+"/public"), "%s names the public path's Kustomization: %s", what, said)
	}

	// A dry run shows both kustomization files as they would land.
	d, dfake := commitFixture(t, nil)
	d.dropOrganization(t, "payments")
	dryArgs := maps.Clone(args)
	dryArgs["dryRun"] = true
	text, isErr := d.call(t, ToolCreateOrganization, dryArgs)
	require.False(t, isErr, text)
	assert.Empty(t, dfake.PullRequests())
	planned := decode(t, text)["commit"].(map[string]any)
	files := map[string]map[string]any{}
	for _, file := range planned["files"].([]any) {
		files[file.(map[string]any)["path"].(string)] = file.(map[string]any)
	}
	for _, p := range []string{contentKustomization, publicKustomization} {
		assert.Equal(t, "add", files[p]["action"], p)
		assert.Equal(t, "resources: []\n", files[p]["content"], "%s lists nothing: the content path's has no public entry", p)
	}
	var steps []string
	for _, s := range planned["liveSteps"].([]any) {
		steps = append(steps, s.(string))
	}
	namesBoth(strings.Join(steps, " "), "the dry run")

	text, isErr = f.call(t, ToolCreateOrganization, args)
	require.False(t, isErr, text)
	res := decode(t, text)
	assert.Nil(t, f.get(t, orgGVR, "", "payments"), "commit mode writes nothing live")
	require.Len(t, fake.PullRequests(), 1)
	pr := fake.PullRequests()[0]
	assert.Equal(t, pr.URL, res["commit"].(map[string]any)["pullRequest"])
	assert.Equal(t, "feat(organizations): add organization payments", pr.Title)
	assert.Contains(t, pr.Body, "@jane")

	head := fake.Files(mcRepo, pr.Head)
	obj := parseFile(t, head[paymentsFile])
	assert.Equal(t, "Organization", obj.GetKind())
	assert.Equal(t, "security.giantswarm.io/v1alpha1", obj.GetAPIVersion())
	assert.Empty(t, obj.GetNamespace())
	assert.Equal(t, organizations.PruneDisabled, obj.GetAnnotations()[organizations.PruneAnnotation])
	assert.Equal(t, []any{map[string]any{"kind": "Group", "name": "payments-leads"}}, obj.Object["spec"].(map[string]any)["admins"])
	enabled, _, _ := unstructured.NestedBool(obj.Object, "spec", "capabilities", "agentPlatform", "enabled")
	assert.True(t, enabled, "the file switches the Agent Platform on in spec.capabilities.agentPlatform")
	assert.Contains(t, string(head[objectsPath+"/kustomization.yaml"]), "payments.yaml", "the file is listed")
	assert.Equal(t, aboveObjectsContent, string(head[aboveObjects]), "the kustomization above the objects path is not changed")
	// The content path and its public path start as empty kustomizations,
	// which the organization's two Kustomizations build; no admins file goes
	// there.
	var content []string
	for p := range head {
		if strings.HasPrefix(p, "agent-platform/organizations/") {
			content = append(content, p)
		}
	}
	slices.Sort(content)
	assert.Equal(t, []string{contentKustomization, publicKustomization}, content)
	assert.Equal(t, "resources: []\n", string(head[contentKustomization]), "the content path lists no public")
	assert.Equal(t, "resources: []\n", string(head[publicKustomization]))
	namesBoth(pr.Body, "the pull request")
	var dry []string
	for _, d := range f.dryRuns.Received() {
		dry = append(dry, d.Object.GetKind()+"/"+d.Object.GetName())
	}
	assert.Equal(t, []string{"Organization/payments"}, dry, "the object is dry-run as the caller")

	// A caller who may not create Organizations opens nothing.
	g, gfake := commitFixture(t, nil)
	g.dropOrganization(t, "payments")
	g.deny = func(_, verb, resource, _ string) bool { return verb == "create" && resource == "organizations" }
	text, isErr = g.call(t, ToolCreateOrganization, args)
	require.True(t, isErr)
	assert.True(t, strings.HasPrefix(text, "forbidden:"), text)
	assert.Empty(t, gfake.PullRequests())

	// Nor one whose create the API server's dry run refuses.
	h, hfake := commitFixture(t, nil)
	h.dropOrganization(t, "payments")
	h.dryRuns.Refuse = func(u *unstructured.Unstructured) error {
		return apierrors.NewForbidden(schema.GroupResource{Resource: u.GetKind()}, u.GetName(), errors.New("denied by policy"))
	}
	text, isErr = h.call(t, ToolCreateOrganization, args)
	require.True(t, isErr)
	assert.True(t, strings.HasPrefix(text, "forbidden:"), text)
	assert.Empty(t, hfake.PullRequests())
}

// appliedBy is the Kustomization that said names first after the path p
// itself (p followed by " starts"), "" when it names none: the one it says
// applies p.
func appliedBy(said, p string) string {
	m := regexp.MustCompile(regexp.QuoteMeta(p) + ` starts .*?Kustomization (\S+) `).FindStringSubmatch(said)
	if m == nil {
		return ""
	}
	return m[1]
}

// A create in commit mode refuses a content path that holds files an earlier
// organization of the name left, also when only its public path holds one:
// the new organization's public namespace would get them.
func TestCreateOrganizationInCommitModeRefusesALeftoverPublicPath(t *testing.T) {
	f, fake := commitFixture(t, map[string][]byte{publicKustomization: []byte("resources: []\n")})
	f.dropOrganization(t, "payments")

	text, isErr := f.call(t, ToolCreateOrganization, map[string]any{"name": "payments", "adminGroups": []any{"payments-leads"}, "mode": "commit"})
	require.True(t, isErr)
	assert.True(t, strings.HasPrefix(text, "conflict:"), text)
	assert.Contains(t, text, "an earlier organization left")
	assert.Contains(t, text, publicKustomization)
	assert.Empty(t, fake.PullRequests())
}

// The delete in commit mode of an organization whose content path is as its
// create left it, two empty kustomization.yaml files, removes both: the
// public path goes with the rest of the content path.
func TestDeleteOrganizationInCommitModeRemovesThePublicPath(t *testing.T) {
	f, fake := gitOrganization(t)
	asCreated := map[string][]byte{contentKustomization: []byte("resources: []\n"), publicKustomization: []byte("resources: []\n")}
	for p := range fake.Files(mcRepo, "main") {
		if strings.HasPrefix(p, paymentsPath+"/") && p != contentKustomization {
			asCreated[p] = nil
		}
	}
	require.NoError(t, fake.Commit(t.Context(), mcRepo, "main", "as created", asCreated))

	text, isErr := f.call(t, ToolDeleteOrganization, map[string]any{"name": "payments", "mode": "commit"})
	require.False(t, isErr, text)
	require.Len(t, fake.PullRequests(), 1)
	actions := map[string]any{}
	for _, file := range decode(t, text)["commit"].(map[string]any)["files"].([]any) {
		actions[file.(map[string]any)["path"].(string)] = file.(map[string]any)["action"]
	}
	head := fake.Files(mcRepo, fake.PullRequests()[0].Head)
	for _, p := range []string{contentKustomization, publicKustomization} {
		assert.Equal(t, "remove", actions[p], p)
		assert.NotContains(t, head, p)
	}
}

// gitOrganization is payments applied from git: its live object carries
// Flux's labels, its file is in the objects path, and its content path holds
// its editors, a model with its credential and a nested directory. Its
// admins are the operator's binding organization-admins, not a file.
func gitOrganization(t *testing.T) (*orgFixture, *commit.Fake) {
	t.Helper()
	return gitOrganizationWith(t, nil)
}

// gitOrganizationWith is gitOrganization whose remote is wrap of the fake
// forge, as commitFixtureWith.
func gitOrganizationWith(t *testing.T, wrap func(*commit.Fake) organizations.GitHubRemote) (*orgFixture, *commit.Fake) {
	t.Helper()
	live := organization("payments", fromGitLabels("flux"))
	live.SetAnnotations(map[string]string{organizations.PruneAnnotation: organizations.PruneDisabled})
	file := organization("payments", nil)
	delete(file.Object, "status")
	file.SetAnnotations(map[string]string{organizations.PruneAnnotation: organizations.PruneDisabled})
	fileYAML, err := yaml.Marshal(file.Object)
	require.NoError(t, err)
	claude := model("claude", true)
	claude.SetLabels(fromGitLabels("agents-payments-x7k2q"))
	claudeFile := model("claude", true)
	claudeFile.SetNamespace("")
	claudeYAML, err := yaml.Marshal(claudeFile.Object)
	require.NoError(t, err)
	binding := func(name, role, group string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "RoleBinding",
			"metadata": map[string]any{"name": name, "namespace": orgNS},
			"roleRef":  map[string]any{"apiGroup": "rbac.authorization.k8s.io", "kind": "ClusterRole", "name": role},
			"subjects": []any{map[string]any{"apiGroup": "rbac.authorization.k8s.io", "kind": "Group", "name": group}},
		}}
	}
	admins := binding("organization-admins", organizations.RoleAdmin, "payments-leads")
	editors := binding("organization-editors", organizations.RoleEditor, "payments-team")
	editorsFile := editors.DeepCopy()
	editorsFile.SetNamespace("")
	editorsYAML, err := yaml.Marshal(editorsFile.Object)
	require.NoError(t, err)
	editors.SetLabels(fromGitLabels("agents-payments-x7k2q"))
	return commitFixtureWith(t, map[string][]byte{
		objectsPath + "/kustomization.yaml":                        []byte("resources:\n  - payments.yaml\n"),
		paymentsFile:                                               fileYAML,
		paymentsPath + "/kustomization.yaml":                       []byte("resources:\n  - modelconfig-claude.yaml\n  - rolebinding-organization-editors.yaml\n  - tenant-credential-claude-secret.enc.yaml\n  - agents\n"),
		paymentsPath + "/modelconfig-claude.yaml":                  claudeYAML,
		paymentsPath + "/rolebinding-organization-editors.yaml":    editorsYAML,
		paymentsPath + "/tenant-credential-claude-secret.enc.yaml": []byte("sops: {}\n"),
		paymentsPath + "/agents/kustomization.yaml":                []byte("resources:\n  - sre.yaml\n"),
		paymentsPath + "/agents/sre.yaml":                          []byte("kind: HelmRelease\n"),
		"agent-platform/organizations/billing/modelconfig-x.yaml":  []byte("kind: ModelConfig\n"),
	}, wrap, live, claude, admins, editors)
}

// Delete in commit mode, two steps: the pull request removes the object's
// file and the whole content path, its .gitkeep too, and the live object is
// marked with it; a live delete is refused while the file is in git; after
// the merge, which removed the file, Erase now marks the delete intent and
// deletes.
func TestDeleteOrganizationInCommitModeTakesTwoSteps(t *testing.T) {
	f, fake := gitOrganization(t)
	require.NoError(t, fake.Commit(t.Context(), mcRepo, "main", "keep the path", map[string][]byte{paymentsPath + "/.gitkeep": []byte("\n")}))
	del := func(confirm string) (string, bool) {
		args := map[string]any{"name": "payments", "mode": "commit"}
		if confirm != "" {
			args["confirm"] = confirm
		}
		return f.call(t, ToolDeleteOrganization, args)
	}

	text, isErr := del("payments")
	require.True(t, isErr)
	assert.True(t, strings.HasPrefix(text, "conflict:"), text)
	assert.Contains(t, text, "still in git")
	assert.Empty(t, fake.PullRequests())

	text, isErr = del("")
	require.False(t, isErr, text)
	require.Len(t, fake.PullRequests(), 1)
	pr := fake.PullRequests()[0]
	head := fake.Files(mcRepo, pr.Head)
	for p := range head {
		assert.False(t, strings.HasPrefix(p, paymentsPath+"/"), "%s stays in the content path", p)
	}
	assert.NotContains(t, head, paymentsFile)
	assert.Contains(t, head, "agent-platform/organizations/billing/modelconfig-x.yaml", "another organization's path stays")
	// The last organization's delete keeps the objects path that the
	// installation's Kustomization builds, and leaves the one above it.
	assert.Equal(t, "resources: []\n", string(head[objectsPath+"/kustomization.yaml"]))
	assert.Equal(t, aboveObjectsContent, string(head[aboveObjects]))
	live := f.get(t, orgGVR, "", "payments")
	require.NotNil(t, live)
	assert.Equal(t, pr.URL, live.GetAnnotations()[organizations.DeletePullRequestAnnotation])
	assert.Equal(t, organizations.PruneDisabled, live.GetAnnotations()[organizations.PruneAnnotation], "nothing is erased before the merge")
	assert.Contains(t, decode(t, text)["next"], "Erase now")

	// While it is open, the call names it and opens no other.
	text, isErr = del("")
	require.False(t, isErr, text)
	assert.Contains(t, decode(t, text)["next"], "is open")
	assert.Len(t, fake.PullRequests(), 1)

	require.NoError(t, fake.Merge(context.Background(), pr.PullRequest))
	text, isErr = del("")
	require.False(t, isErr, text)
	assert.Equal(t, false, decode(t, text)["deleted"])
	assert.Contains(t, decode(t, text)["next"], "pending erase")
	assert.NotNil(t, f.get(t, orgGVR, "", "payments"))

	text, isErr = del("payments")
	require.False(t, isErr, text)
	assert.Equal(t, true, decode(t, text)["deleted"])
	assert.Nil(t, f.get(t, orgGVR, "", "payments"))
}

// agent-manager's GitHub App has no permission for the commit statuses and
// check runs of a pull request's head, and GitHub refuses them with 403. The
// delete reads its pull request with the pull request reads alone (merged,
// and its files), so every step, the erase too, works without them; a read
// refused with 403 names the step and the App's permissions, not a new
// sign-in.
func TestTheDeleteInCommitModeReadsNoStatusesOrChecks(t *testing.T) {
	f, fake := gitOrganization(t)
	fake.Fail[commit.OpStatus] = &commit.AuthError{Op: commit.OpStatus, Status: http.StatusForbidden}
	del := func(confirm string) (string, bool) {
		args := map[string]any{"name": "payments", "mode": "commit"}
		if confirm != "" {
			args["confirm"] = confirm
		}
		return f.call(t, ToolDeleteOrganization, args)
	}

	text, isErr := del("")
	require.False(t, isErr, text)
	require.Len(t, fake.PullRequests(), 1)
	pr := fake.PullRequests()[0]

	text, isErr = del("")
	require.False(t, isErr, text)
	assert.Contains(t, decode(t, text)["next"], "is open")

	text, isErr = del("payments")
	require.True(t, isErr)
	assert.Contains(t, text, "still in git")

	require.NoError(t, fake.Merge(context.Background(), pr.PullRequest))
	text, isErr = del("")
	require.False(t, isErr, text)
	assert.Contains(t, decode(t, text)["next"], "pending erase")

	// A refused read of the merged files names the step and the App's
	// permissions, erases nothing and asks for no new sign-in.
	fake.Fail[commit.OpMergedFiles] = &commit.AuthError{Op: commit.OpMergedFiles, Status: http.StatusForbidden}
	text, isErr = del("payments")
	require.True(t, isErr)
	assert.True(t, strings.HasPrefix(text, "forbidden:"), text)
	assert.Contains(t, text, commit.OpMergedFiles)
	assert.Contains(t, text, "permissions")
	assert.Contains(t, text, "nothing was erased")
	assert.NotContains(t, text, "core_auth_login")
	assert.NotContains(t, text, "push")
	assert.NotNil(t, f.get(t, orgGVR, "", "payments"))

	delete(fake.Fail, commit.OpMergedFiles)
	text, isErr = del("payments")
	require.False(t, isErr, text)
	assert.Equal(t, true, decode(t, text)["deleted"])
	assert.Nil(t, f.get(t, orgGVR, "", "payments"))
}

// The recovery from a listing that keeps failing, such as a delete pull
// request of more than 3000 files, which GitHub never lists whole: the
// erase is refused and names the way forward, which is to restore the
// object's file alone and open the delete again. While the file is in git
// the earlier pull request's files are not needed, so a listing that fails
// does not stop the new delete pull request; the content path is gone
// already, so the new one changes the objects path only, and its files
// list.
func TestARestoredFileOpensANewDeleteWhenTheListingKeepsFailing(t *testing.T) {
	ctx := context.Background()
	f, fake := gitOrganization(t)
	file := fake.Files(mcRepo, "main")[paymentsFile]
	del := map[string]any{"name": "payments", "mode": "commit"}
	text, isErr := f.call(t, ToolDeleteOrganization, del)
	require.False(t, isErr, text)
	require.Len(t, fake.PullRequests(), 1)
	first := fake.PullRequests()[0]
	require.NoError(t, fake.Merge(ctx, first.PullRequest))
	fake.Fail[commit.OpMergedFiles] = errors.New("list merged files giantswarm/gazelle-config#1: GitHub listed 3000 of 3001 changed files (it lists at most 3000)")

	erase := map[string]any{"name": "payments", "mode": "commit", "confirm": "payments"}
	text, isErr = f.call(t, ToolDeleteOrganization, erase)
	require.True(t, isErr)
	assert.Contains(t, text, "nothing was erased")
	assert.Contains(t, text, "listed 3000 of 3001", "the cause is named")
	assert.Contains(t, text, "restore only "+paymentsFile)
	assert.NotNil(t, f.get(t, orgGVR, "", "payments"))

	require.NoError(t, fake.Commit(ctx, mcRepo, "main", "restore", map[string][]byte{paymentsFile: file}))
	before := fake.Files(mcRepo, "main")
	text, isErr = f.call(t, ToolDeleteOrganization, del)
	require.False(t, isErr, text)
	require.Len(t, fake.PullRequests(), 2)
	second := fake.PullRequests()[1]
	head := fake.Files(mcRepo, second.Head)
	assert.NotContains(t, head, paymentsFile)
	for p, c := range before {
		assert.False(t, strings.HasPrefix(p, paymentsPath+"/"), "the content path is gone already: %s", p)
		if string(head[p]) != string(c) {
			assert.True(t, strings.HasPrefix(p, objectsPath+"/"), "the new delete changes the objects path only, not %s", p)
		}
	}
	assert.Equal(t, second.URL, f.get(t, orgGVR, "", "payments").GetAnnotations()[organizations.DeletePullRequestAnnotation])

	// Its files list, and it erases.
	delete(fake.Fail, commit.OpMergedFiles)
	require.NoError(t, fake.Merge(ctx, second.PullRequest))
	text, isErr = f.call(t, ToolDeleteOrganization, erase)
	require.False(t, isErr, text)
	assert.Equal(t, true, decode(t, text)["deleted"])
}

// orgDocument is payments' object as a file carries it.
func orgDocument(t *testing.T) map[string]any {
	t.Helper()
	o := organization("payments", nil)
	delete(o.Object, "status")
	return o.Object
}

// Files under the objects path that do not define the organization do not
// stop the erase: another organization's file, another kind of the name,
// and files that do not parse, which Kustomize cannot apply.
func TestADeleteThatAddsOtherOrganizationsStillErases(t *testing.T) {
	ctx := context.Background()
	f, fake := gitOrganization(t)
	text, isErr := f.call(t, ToolDeleteOrganization, map[string]any{"name": "payments", "mode": "commit"})
	require.False(t, isErr, text)
	pr := fake.PullRequests()[0]
	other := func(name string) []byte {
		o := organization(name, nil)
		delete(o.Object, "status")
		raw, err := yaml.Marshal(o.Object)
		require.NoError(t, err)
		return raw
	}
	require.NoError(t, fake.Commit(ctx, mcRepo, pr.Head, "add others", map[string][]byte{
		objectsPath + "/billing.yaml":        other("billing"),
		objectsPath + "/settings.yaml":       []byte("kind: ConfigMap\nmetadata:\n  name: payments\n---\n"),
		objectsPath + "/README.md":           []byte("# Organizations\n\nOne file per organization.\n"),
		objectsPath + "/archive/broken.yaml": append(other("payments"), []byte("---\nmetadata: [payments\n")...),
	}))
	merge := pr.PullRequest
	st, err := fake.Status(ctx, merge)
	require.NoError(t, err)
	merge.HeadSHA = st.HeadSHA
	require.NoError(t, fake.Merge(ctx, merge))

	text, isErr = f.call(t, ToolDeleteOrganization, map[string]any{"name": "payments", "mode": "commit", "confirm": "payments"})
	require.False(t, isErr, text)
	assert.Equal(t, true, decode(t, text)["deleted"])
}

// A merged pull request counts as the organization's delete only when the
// file is gone from git: one that left it, or a file gone without one, is
// no reason to erase.
func TestAMergedPullRequestThatKeptTheFileIsNotTheDelete(t *testing.T) {
	f, fake := gitOrganization(t)
	// An unrelated pull request, merged, that the object names.
	require.NoError(t, fake.CreateBranch(context.Background(), mcRepo, "other", "main"))
	require.NoError(t, fake.Commit(context.Background(), mcRepo, "other", "docs", map[string][]byte{"README.md": []byte("x")}))
	other, err := fake.OpenPullRequest(context.Background(), mcRepo, "other", "main", "docs", "")
	require.NoError(t, err)
	require.NoError(t, fake.Merge(context.Background(), other))
	live := f.get(t, orgGVR, "", "payments")
	ann := live.GetAnnotations()
	ann[organizations.DeletePullRequestAnnotation] = other.URL
	live.SetAnnotations(ann)
	_, err = f.dyn.Resource(orgGVR).Update(context.Background(), live, metav1.UpdateOptions{})
	require.NoError(t, err)

	text, isErr := f.call(t, ToolDeleteOrganization, map[string]any{"name": "payments", "mode": "commit", "confirm": "payments"})
	require.True(t, isErr)
	assert.Contains(t, text, "did not remove it")
	assert.NotNil(t, f.get(t, orgGVR, "", "payments"))

	// The file gone from git by another merge, without agent-manager's
	// delete: Missing from git, never erased.
	g, gfake := gitOrganization(t)
	require.NoError(t, gfake.Commit(context.Background(), mcRepo, "main", "oops", map[string][]byte{paymentsFile: nil}))
	text, isErr = g.call(t, ToolDeleteOrganization, map[string]any{"name": "payments", "mode": "commit", "confirm": "payments"})
	require.True(t, isErr)
	assert.Contains(t, text, "Missing from git")
	assert.NotNil(t, g.get(t, orgGVR, "", "payments"))
}

// refusedErase is a case of TestAMergedDeleteThatDidNotRemoveTheFileErasesNothing.
type refusedErase struct {
	name string
	// edit changes the delete pull request's branch before the merge, and
	// receives the main branch's file content.
	edit  func(t *testing.T, fake *commit.Fake, head string, file []byte)
	after func(t *testing.T, fake *commit.Fake)
	want  []string
	// notWant must not be in the answer.
	notWant []string
	// noConfirm: the call without confirm is refused too, and does not
	// answer pending erase.
	noConfirm bool
}

// siblingOverlay is a delete pull request that moved the organization's
// file to base/<name>.yaml as the organization name, where overlays/prod, a
// sibling overlay that refers to it by ../, holds the files overlay. The
// answer names the overlay's kustomization and why.
func siblingOverlay(title, name string, overlay map[string]string, why string) refusedErase {
	return refusedErase{
		name: title,
		edit: func(t *testing.T, fake *commit.Fake, head string, _ []byte) {
			doc := orgDocument(t)
			require.NoError(t, unstructured.SetNestedField(doc, name, "metadata", "name"))
			org, err := yaml.Marshal(doc)
			require.NoError(t, err)
			files := map[string][]byte{
				objectsPath + "/base/" + name + ".yaml":  org,
				objectsPath + "/base/kustomization.yaml": []byte("resources:\n  - " + name + ".yaml\n"),
			}
			for f, raw := range overlay {
				files[objectsPath+"/overlays/prod/"+f] = []byte(raw)
			}
			require.NoError(t, fake.Commit(context.Background(), mcRepo, head, "move it", files))
		},
		want:      []string{"conflict:", objectsPath + "/base/" + name + ".yaml in", "may still define it", objectsPath + "/overlays/prod/kustomization.yaml (" + why, "Check the overlay first", "remove that setting or the overlay"},
		noConfirm: true,
	}
}

// leavingOverlay is a delete pull request that also wrote overlays/prod, a
// sibling overlay whose kustomization holds the files overlay. The
// organization is defined outside the objects path, in shared/orgs at the
// repository's root, which the scan does not read. The answer names the
// overlay's kustomization and the entry (giantswarm/agent-manager#437).
func leavingOverlay(title string, overlay map[string]string, entry string) refusedErase {
	return refusedErase{
		name: title,
		edit: func(t *testing.T, fake *commit.Fake, head string, file []byte) {
			files := map[string][]byte{
				// Changed, so that the move is not a rename.
				"shared/orgs/payments.yaml":      append([]byte("# shared\n"), file...),
				"shared/orgs/kustomization.yaml": []byte("resources:\n  - payments.yaml\n"),
			}
			for f, raw := range overlay {
				files[objectsPath+"/overlays/prod/"+f] = []byte(raw)
			}
			require.NoError(t, fake.Commit(context.Background(), mcRepo, head, "refer to it", files))
		},
		want:      []string{"conflict:", "loads files from outside it", objectsPath + "/overlays/prod/kustomization.yaml (" + entry + ")", "Bring what the entry loads under the objects path"},
		notWant:   []string{"still defines it"},
		noConfirm: true,
	}
}

// An overlay that cannot make a document the organization does not stop
// the erase: a namespace moves no document into it, since an Organization is
// cluster-scoped, and a name prefix or suffix makes no document of a name
// that is not a part of the organization's name into it; empty patch fields
// change nothing (giantswarm/agent-manager#423).
func TestAnOverlayThatCannotMakeTheOrganizationDoesNotStopTheErase(t *testing.T) {
	ctx := context.Background()
	org := func(t *testing.T, name string) []byte {
		doc := orgDocument(t)
		require.NoError(t, unstructured.SetNestedField(doc, name, "metadata", "name"))
		raw, err := yaml.Marshal(doc)
		require.NoError(t, err)
		return raw
	}
	for _, tc := range []struct {
		name  string
		files func(t *testing.T) map[string][]byte
	}{
		{
			name: "a sibling overlay sets a namespace on another organization",
			files: func(t *testing.T) map[string][]byte {
				return map[string][]byte{
					objectsPath + "/base/billing.yaml":                org(t, "billing"),
					objectsPath + "/base/kustomization.yaml":          []byte("resources:\n  - billing.yaml\n"),
					objectsPath + "/overlays/prod/kustomization.yaml": []byte("namespace: payments\nresources:\n  - ../../base\npatches: []\ntransformers: []\nreplacements: []\npatchesJson6902: []\npatchesStrategicMerge: []\n"),
				}
			},
		},
		{
			name: "a sibling overlay sets a name suffix on an organization whose name is not a part of the name",
			files: func(t *testing.T) map[string][]byte {
				return map[string][]byte{
					objectsPath + "/base/billing.yaml":                org(t, "billing"),
					objectsPath + "/overlays/prod/kustomization.yaml": []byte("nameSuffix: -prod\nnamePrefix: x-\nresources:\n  - ../../base/billing.yaml\n"),
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, fake := gitOrganization(t)
			text, isErr := f.call(t, ToolDeleteOrganization, map[string]any{"name": "payments", "mode": "commit"})
			require.False(t, isErr, text)
			pr := fake.PullRequests()[0]
			require.NoError(t, fake.Merge(ctx, pr.PullRequest))
			require.NoError(t, fake.Commit(ctx, mcRepo, "main", "overlays", tc.files(t)))

			text, isErr = f.call(t, ToolDeleteOrganization, map[string]any{"name": "payments", "mode": "commit"})
			require.False(t, isErr, text)
			assert.Contains(t, text, "pending erase:")
			text, isErr = f.call(t, ToolDeleteOrganization, map[string]any{"name": "payments", "mode": "commit", "confirm": "payments"})
			require.False(t, isErr, text)
			assert.Equal(t, true, decode(t, text)["deleted"])
		})
	}
}

// A kustomization entry that stays under the objects path is followed as
// before and does not stop the erase by itself: a sibling overlay that
// refers to a directory, a file and a component by ../
// (giantswarm/agent-manager#437).
func TestAnEntryThatStaysUnderTheObjectsPathDoesNotStopTheErase(t *testing.T) {
	ctx := context.Background()
	doc := orgDocument(t)
	require.NoError(t, unstructured.SetNestedField(doc, "billing", "metadata", "name"))
	billing, err := yaml.Marshal(doc)
	require.NoError(t, err)
	f, fake := gitOrganization(t)
	text, isErr := f.call(t, ToolDeleteOrganization, map[string]any{"name": "payments", "mode": "commit"})
	require.False(t, isErr, text)
	require.NoError(t, fake.Merge(ctx, fake.PullRequests()[0].PullRequest))
	require.NoError(t, fake.Commit(ctx, mcRepo, "main", "overlays", map[string][]byte{
		objectsPath + "/base/billing.yaml":                    billing,
		objectsPath + "/base/kustomization.yaml":              []byte("resources:\n  - billing.yaml\n"),
		objectsPath + "/components/labels/kustomization.yaml": []byte("apiVersion: kustomize.config.k8s.io/v1alpha1\nkind: Component\n"),
		objectsPath + "/overlays/prod/kustomization.yaml":     []byte("resources:\n  - ../../base\n  - ../../base/billing.yaml\n  - .\ncomponents:\n  - ../../components/labels\nbases:\n  - ../../base\n"),
	}))

	text, isErr = f.call(t, ToolDeleteOrganization, map[string]any{"name": "payments", "mode": "commit"})
	require.False(t, isErr, text)
	assert.Contains(t, text, "pending erase:")
	text, isErr = f.call(t, ToolDeleteOrganization, map[string]any{"name": "payments", "mode": "commit", "confirm": "payments"})
	require.False(t, isErr, text)
	assert.Equal(t, true, decode(t, text)["deleted"])
}

// The erase needs the merged delete pull request itself to have removed the
// object's file. A pull request edited before its merge erases nothing: one
// that kept the file, which another merge then removed, and one that moved
// it, so the organization is still in git. Nor does one whose files GitHub
// could not list.
func TestAMergedDeleteThatDidNotRemoveTheFileErasesNothing(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []refusedErase{
		{
			name: "the removal was reverted and another merge removed the file",
			edit: func(t *testing.T, fake *commit.Fake, head string, file []byte) {
				require.NoError(t, fake.Commit(ctx, mcRepo, head, "keep it", map[string][]byte{paymentsFile: file}))
			},
			after: func(t *testing.T, fake *commit.Fake) {
				require.NoError(t, fake.Commit(ctx, mcRepo, "main", "oops", map[string][]byte{paymentsFile: nil}))
			},
			want:      []string{"conflict:", "did not remove it", "restore its file"},
			noConfirm: true,
		},
		{
			name: "the file was moved",
			edit: func(t *testing.T, fake *commit.Fake, head string, file []byte) {
				require.NoError(t, fake.Commit(ctx, mcRepo, head, "move it", map[string][]byte{objectsPath + "/archive/payments.yaml": file}))
			},
			want: []string{"conflict:", "moved its file to " + objectsPath + "/archive/payments.yaml", "move the file back"},
		},
		{
			// GitHub reports a move whose content changed much as one removed
			// file and one added file.
			name: "the file was moved and changed",
			edit: func(t *testing.T, fake *commit.Fake, head string, file []byte) {
				moved := append([]byte("# archived\n"), file...)
				require.NoError(t, fake.Commit(ctx, mcRepo, head, "move it", map[string][]byte{objectsPath + "/archive/payments.yaml": moved}))
			},
			want:      []string{"conflict:", objectsPath + "/archive/payments.yaml", "still defines it", "remove that definition", "move it back to " + paymentsFile},
			noConfirm: true,
		},
		{
			name: "the moved file was moved again after the merge",
			edit: func(t *testing.T, fake *commit.Fake, head string, file []byte) {
				moved := append([]byte("# archived\n"), file...)
				require.NoError(t, fake.Commit(ctx, mcRepo, head, "move it", map[string][]byte{objectsPath + "/archive/payments.yaml": moved}))
			},
			after: func(t *testing.T, fake *commit.Fake) {
				moved := fake.Files(mcRepo, "main")[objectsPath+"/archive/payments.yaml"]
				require.NoError(t, fake.Commit(ctx, mcRepo, "main", "move it again", map[string][]byte{objectsPath + "/archive/payments.yaml": nil, objectsPath + "/old/current": moved}))
			},
			want:      []string{"conflict:", objectsPath + "/old/current", "still defines it"},
			noConfirm: true,
		},
		{
			name: "the file was moved into a list",
			edit: func(t *testing.T, fake *commit.Fake, head string, _ []byte) {
				list, err := yaml.Marshal(map[string]any{"apiVersion": "v1", "kind": "List", "items": []any{orgDocument(t)}})
				require.NoError(t, err)
				require.NoError(t, fake.Commit(ctx, mcRepo, head, "move it", map[string][]byte{objectsPath + "/archive/bundle.yaml": list}))
			},
			want:      []string{"conflict:", objectsPath + "/archive/bundle.yaml", "still defines it"},
			noConfirm: true,
		},
		{
			// A namespace does not change an Organization's identity: the
			// moved file still defines it.
			name: "the file was moved under a kustomization that sets a namespace",
			edit: func(t *testing.T, fake *commit.Fake, head string, _ []byte) {
				org, err := yaml.Marshal(orgDocument(t))
				require.NoError(t, err)
				require.NoError(t, fake.Commit(ctx, mcRepo, head, "move it", map[string][]byte{
					objectsPath + "/archive/payments.manifest":  org,
					objectsPath + "/archive/kustomization.yaml": []byte("namespace: org-acme\nresources:\n  - payments.manifest\n"),
				}))
			},
			want:      []string{"conflict:", objectsPath + "/archive/payments.manifest", "still defines it"},
			noConfirm: true,
		},
		{
			// Another kustomization may list a file of a kustomization's name
			// as a resource file.
			name: "the file was moved into a resource file named kustomization.yaml",
			edit: func(t *testing.T, fake *commit.Fake, head string, _ []byte) {
				org, err := yaml.Marshal(orgDocument(t))
				require.NoError(t, err)
				require.NoError(t, fake.Commit(ctx, mcRepo, head, "move it", map[string][]byte{objectsPath + "/archive/kustomization.yaml": org}))
			},
			want:      []string{"conflict:", objectsPath + "/archive/kustomization.yaml", "still defines it"},
			noConfirm: true,
		},
		{
			name: "a sibling overlay sets a name suffix of the moved file",
			edit: func(t *testing.T, fake *commit.Fake, head string, _ []byte) {
				doc := orgDocument(t)
				require.NoError(t, unstructured.SetNestedField(doc, "pay", "metadata", "name"))
				org, err := yaml.Marshal(doc)
				require.NoError(t, err)
				require.NoError(t, fake.Commit(ctx, mcRepo, head, "move it", map[string][]byte{
					objectsPath + "/base/pay.yaml":                    org,
					objectsPath + "/overlays/prod/kustomization.yaml": []byte("nameSuffix: ments\nresources:\n  - ../../base/pay.yaml\n"),
				}))
			},
			want:      []string{"conflict:", objectsPath + "/base/pay.yaml", "may still define it", objectsPath + "/overlays/prod/kustomization.yaml"},
			noConfirm: true,
		},
		siblingOverlay("a sibling overlay renames the file's organization by a patch", "legacy", map[string]string{
			"kustomization.yaml": "resources:\n  - ../../base\npatches:\n  - target:\n      kind: Organization\n    patch: |-\n      - op: replace\n        path: /metadata/name\n        value: payments\n",
		}, "patches"),
		siblingOverlay("a sibling overlay renames the file's organization by a JSON 6902 patch", "legacy", map[string]string{
			"kustomization.yaml": "resources:\n  - ../../base\npatchesJson6902:\n  - target:\n      group: " + orgGVR.Group + "\n      version: v1alpha1\n      kind: Organization\n      name: legacy\n    path: rename.yaml\n",
			"rename.yaml":        "- op: replace\n  path: /metadata/name\n  value: payments\n",
		}, "patchesJson6902"),
		siblingOverlay("a sibling overlay has a strategic merge patch", "legacy", map[string]string{
			"kustomization.yaml": "resources:\n  - ../../base\npatchesStrategicMerge:\n  - labels.yaml\n",
			"labels.yaml":        "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: settings\n  labels:\n    tier: prod\n",
		}, "patchesStrategicMerge"),
		siblingOverlay("a sibling overlay renames the file's organization by a transformer", "legacy", map[string]string{
			"kustomization.yaml": "resources:\n  - ../../base\ntransformers:\n  - prefix.yaml\n",
			"prefix.yaml":        "apiVersion: builtin\nkind: PrefixSuffixTransformer\nmetadata:\n  name: rename\nprefix: pay\n",
		}, "transformers"),
		siblingOverlay("a sibling overlay has replacements", "legacy", map[string]string{
			"kustomization.yaml": "resources:\n  - ../../base\nreplacements:\n  - path: replace.yaml\n",
		}, "replacements"),
		siblingOverlay("a sibling overlay writes a patch field's key in another case", "legacy", map[string]string{
			"kustomization.yaml": "resources:\n  - ../../base\nPatches:\n  - path: move.yaml\n",
		}, "patches"),
		siblingOverlay("a sibling overlay sets a name suffix twice in two cases", "legacy", map[string]string{
			"kustomization.yaml": "nameSuffix: -a\nNameSuffix: -b\nresources:\n  - ../../base\n",
		}, "nameSuffix of a form the scan does not know"),
		siblingOverlay("a sibling overlay sets a name suffix of a form the scan does not know", "legacy", map[string]string{
			"kustomization.yaml": "nameSuffix: [a]\nresources:\n  - ../../base\n",
		}, "nameSuffix of a form the scan does not know"),
		siblingOverlay("a sibling overlay sets transformers of a form the scan does not know", "legacy", map[string]string{
			"kustomization.yaml": "transformers: prefix.yaml\nresources:\n  - ../../base\n",
		}, "transformers"),
		siblingOverlay("a sibling overlay does not parse", "legacy", map[string]string{
			"kustomization.yaml": "resources: [../../base\n",
		}, "it does not parse"),
		siblingOverlay("a sibling overlay substitutes the name by vars with configurations", "legacy", map[string]string{
			"kustomization.yaml": "resources:\n  - ../../base\nconfigurations:\n  - varreference.yaml\nvars:\n  - name: ORG\n    objref:\n      kind: ConfigMap\n      name: org\n      apiVersion: v1\n    fieldref:\n      fieldpath: data.name\n",
			"varreference.yaml":  "varReference:\n  - path: metadata/name\n    kind: Organization\n",
		}, "vars with configurations"),
		siblingOverlay("a sibling overlay writes the vars and configurations keys in another case", "legacy", map[string]string{
			"kustomization.yaml": "resources:\n  - ../../base\nConfigurations:\n  - varreference.yaml\nVars:\n  - name: ORG\n",
		}, "vars with configurations"),
		{
			name: "the file was moved to a document named by a Kustomize var",
			edit: func(t *testing.T, fake *commit.Fake, head string, _ []byte) {
				doc := orgDocument(t)
				require.NoError(t, unstructured.SetNestedField(doc, "$(ORG)", "metadata", "name"))
				org, err := yaml.Marshal(doc)
				require.NoError(t, err)
				require.NoError(t, fake.Commit(ctx, mcRepo, head, "move it", map[string][]byte{objectsPath + "/base/org.yaml": org}))
			},
			want:      []string{"conflict:", objectsPath + "/base/org.yaml", "still defines it"},
			noConfirm: true,
		},
		leavingOverlay("a sibling overlay loads resources from outside the objects path", map[string]string{
			"kustomization.yaml": "resources:\n  - ../../../../../shared/orgs\n",
		}, `resources entry "../../../../../shared/orgs" leaves the objects path`),
		leavingOverlay("a sibling overlay loads a remote resource", map[string]string{
			"kustomization.yaml": "resources:\n  - https://github.com/example/orgs//shared/orgs?ref=v1\n",
		}, `resources entry "https://github.com/example/orgs//shared/orgs?ref=v1" is a remote`),
		leavingOverlay("a sibling overlay loads a remote without a scheme", map[string]string{
			"kustomization.yaml": "resources:\n  - github.com/example/orgs//shared/orgs?ref=v1\n",
		}, `resources entry "github.com/example/orgs//shared/orgs?ref=v1" is a remote`),
		leavingOverlay("a sibling overlay loads a path that names nothing under the objects path", map[string]string{
			"kustomization.yaml": "resources:\n  - example.org/orgs/shared?ref=v1\n",
		}, `resources entry "example.org/orgs/shared?ref=v1" names nothing under the objects path, so Kustomize loads it as a remote or fails on it`),
		leavingOverlay("a sibling overlay loads a github.com remote that is also a local directory", map[string]string{
			"kustomization.yaml":                         "resources:\n  - github.com/example/orgs/shared\n",
			"github.com/example/orgs/shared/config.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: settings\n",
		}, `resources entry "github.com/example/orgs/shared" is a remote`),
		leavingOverlay("a sibling overlay loads an SSH remote", map[string]string{
			"kustomization.yaml": "resources:\n  - git@github.com:example/orgs.git\n",
		}, `resources entry "git@github.com:example/orgs.git" is a remote`),
		leavingOverlay("a sibling overlay loads an absolute path", map[string]string{
			"kustomization.yaml": "resources:\n  - /shared/orgs\n",
		}, `resources entry "/shared/orgs" leaves the objects path`),
		leavingOverlay("a sibling overlay loads components from outside the objects path", map[string]string{
			"kustomization.yaml": "components:\n  - ../../../../../shared/orgs\n",
		}, `components entry "../../../../../shared/orgs" leaves the objects path`),
		leavingOverlay("a sibling overlay loads remote components", map[string]string{
			"kustomization.yaml": "components:\n  - https://github.com/example/orgs//shared/orgs?ref=v1\n",
		}, `components entry "https://github.com/example/orgs//shared/orgs?ref=v1" is a remote`),
		leavingOverlay("a sibling overlay loads bases from outside the objects path", map[string]string{
			"kustomization.yaml": "bases:\n  - ../../../../../shared/orgs\n",
		}, `bases entry "../../../../../shared/orgs" leaves the objects path`),
		leavingOverlay("a sibling overlay writes the resources key in another case", map[string]string{
			"kustomization.yaml": "Resources:\n  - ../../../../../shared/orgs\n",
		}, `resources entry "../../../../../shared/orgs" leaves the objects path`),
		leavingOverlay("a sibling overlay sets resources of a form the scan does not know", map[string]string{
			"kustomization.yaml": "resources: ../../../../../shared/orgs\n",
		}, "resources of a form the scan does not know"),
		{
			name: "the head of the branch cannot be read",
			after: func(t *testing.T, fake *commit.Fake) {
				fake.Fail[commit.OpHead] = errors.New("get ref heads/main: 404 Not Found")
			},
			want:      []string{"nothing was erased", "the head of main", "whether the organization is still defined in git is unknown"},
			noConfirm: true,
		},
		{
			name: "the objects path cannot be read",
			after: func(t *testing.T, fake *commit.Fake) {
				fake.Fail[commit.OpListFiles] = errors.New("the repository's tree is too large for one read")
			},
			want:      []string{"nothing was erased", "too large", "whether the organization is still defined in git is unknown"},
			noConfirm: true,
		},
		{
			name: "the files cannot be listed",
			after: func(t *testing.T, fake *commit.Fake) {
				fake.Fail[commit.OpMergedFiles] = errors.New("boom")
			},
			want: []string{"nothing was erased"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, fake := gitOrganization(t)
			file := fake.Files(mcRepo, "main")[paymentsFile]
			text, isErr := f.call(t, ToolDeleteOrganization, map[string]any{"name": "payments", "mode": "commit"})
			require.False(t, isErr, text)
			require.Len(t, fake.PullRequests(), 1)
			pr := fake.PullRequests()[0]
			merge := pr.PullRequest
			if tc.edit != nil {
				tc.edit(t, fake, pr.Head, file)
				st, err := fake.Status(ctx, merge)
				require.NoError(t, err)
				merge.HeadSHA = st.HeadSHA
			}
			require.NoError(t, fake.Merge(ctx, merge))
			if tc.after != nil {
				tc.after(t, fake)
			}
			require.NotContains(t, fake.Files(mcRepo, "main"), paymentsFile, "the file is gone from git")
			if tc.noConfirm {
				text, isErr = f.call(t, ToolDeleteOrganization, map[string]any{"name": "payments", "mode": "commit"})
				require.True(t, isErr, text)
				assert.NotContains(t, text, "pending erase:")
			}

			text, isErr = f.call(t, ToolDeleteOrganization, map[string]any{"name": "payments", "mode": "commit", "confirm": "payments"})
			require.True(t, isErr, text)
			for _, w := range tc.want {
				assert.Contains(t, text, w)
			}
			for _, w := range tc.notWant {
				assert.NotContains(t, text, w)
			}
			live := f.get(t, orgGVR, "", "payments")
			require.NotNil(t, live, "nothing is erased")
			assert.Equal(t, organizations.PruneDisabled, live.GetAnnotations()[organizations.PruneAnnotation], "the delete intent is not written")
		})
	}
}

// movingRemote is the fake forge where another writer, once armed, commits
// a move on the base branch right after the objects path is listed: between
// the scan's list and its reads.
type movingRemote struct {
	*commit.Fake
	move map[string][]byte
}

func (r *movingRemote) ListFiles(ctx context.Context, repo commit.Repository, ref, dir string) ([]string, error) {
	files, err := r.Fake.ListFiles(ctx, repo, ref, dir)
	if err == nil && dir == objectsPath && r.move != nil {
		move := r.move
		r.move = nil
		if err := r.Commit(ctx, repo, "main", "another writer moves the definition", move); err != nil {
			return nil, err
		}
	}
	return files, err
}

// The scan reads the objects path at one commit: a commit that moves the
// definition between the list and the reads does not hide it, with and
// without confirm (giantswarm/agent-manager#420).
func TestACommitDuringTheScanDoesNotHideTheDefinition(t *testing.T) {
	ctx := context.Background()
	archived := objectsPath + "/archive/payments.yaml"
	for _, confirm := range []string{"", "payments"} {
		t.Run("confirm "+confirm, func(t *testing.T) {
			remote := &movingRemote{}
			f, fake := gitOrganizationWith(t, func(fake *commit.Fake) organizations.GitHubRemote {
				remote.Fake = fake
				return remote
			})
			file := fake.Files(mcRepo, "main")[paymentsFile]
			text, isErr := f.call(t, ToolDeleteOrganization, map[string]any{"name": "payments", "mode": "commit"})
			require.False(t, isErr, text)
			pr := fake.PullRequests()[0]
			// The delete pull request moved the file and changed it, which
			// GitHub reports as a removal and an addition.
			require.NoError(t, fake.Commit(ctx, mcRepo, pr.Head, "move it", map[string][]byte{archived: append([]byte("# archived\n"), file...)}))
			merge := pr.PullRequest
			st, err := fake.Status(ctx, merge)
			require.NoError(t, err)
			merge.HeadSHA = st.HeadSHA
			require.NoError(t, fake.Merge(ctx, merge))

			moved := fake.Files(mcRepo, "main")[archived]
			remote.move = map[string][]byte{archived: nil, objectsPath + "/old/current": moved}
			args := map[string]any{"name": "payments", "mode": "commit"}
			if confirm != "" {
				args["confirm"] = confirm
			}
			text, isErr = f.call(t, ToolDeleteOrganization, args)
			require.Nil(t, remote.move, "the other writer committed during the scan")
			require.NotContains(t, fake.Files(mcRepo, "main"), archived)
			require.True(t, isErr, text)
			assert.True(t, strings.HasPrefix(text, "conflict:"), text)
			assert.Contains(t, text, archived+" in "+mcRepo.String()+" still defines it", "the file as the commit the scan read has it")
			assert.NotContains(t, text, "pending erase:")
			live := f.get(t, orgGVR, "", "payments")
			require.NotNil(t, live, "nothing is erased")
			assert.Equal(t, organizations.PruneDisabled, live.GetAnnotations()[organizations.PruneAnnotation])
		})
	}
}

// The other tools write their files into the content path: a model's file
// keeps what git says (not what the API server defaulted live), moving the
// default mark rewrites the other model's file too; an update changes the
// object's file; apply mode refuses what git owns.
func TestContentToolsCommitIntoTheContentPath(t *testing.T) {
	f, fake := gitOrganization(t)
	seedUsableSecret(t, f, "tenant-credential-modelconfig-haiku", "apiKey", "provider:Anthropic")
	text, isErr := f.call(t, ToolSetOrganizationModel, map[string]any{"organization": "payments", "name": "haiku", "provider": "Anthropic", "model": "claude-haiku", "default": true})
	require.True(t, isErr)
	assert.True(t, strings.HasPrefix(text, "gitops_owned:"), text)
	assert.Contains(t, text, "mode commit")

	text, isErr = f.call(t, ToolSetOrganizationModel, map[string]any{"organization": "payments", "name": "haiku", "provider": "Anthropic", "model": "claude-haiku", "default": true, "mode": "commit"})
	require.False(t, isErr, text)
	require.Len(t, fake.PullRequests(), 1)
	head := fake.Files(mcRepo, fake.PullRequests()[0].Head)
	haiku := parseFile(t, head[paymentsPath+"/modelconfig-haiku.yaml"])
	assert.Equal(t, "true", haiku.GetAnnotations()[apov1alpha1.DefaultModelConfigAnnotation])
	assert.Empty(t, haiku.GetNamespace())
	claude := parseFile(t, head[paymentsPath+"/modelconfig-claude.yaml"])
	assert.NotContains(t, claude.GetAnnotations(), apov1alpha1.DefaultModelConfigAnnotation, "the mark moved off the other model's file")
	assert.NotContains(t, claude.GetLabels(), agents.KustomizationNameLabel, "Flux's labels stay out of git")
	assert.Contains(t, string(head[paymentsPath+"/kustomization.yaml"]), "modelconfig-haiku.yaml")
	assert.Nil(t, f.get(t, mcGVR, orgNS, "haiku"), "nothing live")

	// A member's binding is a file of the content path; the admins are not.
	text, isErr = f.call(t, ToolAddOrganizationMember, map[string]any{"organization": "payments", "role": "editor", "group": "payments-oncall", "mode": "commit"})
	require.False(t, isErr, text)
	require.Len(t, fake.PullRequests(), 2)
	editors := parseFile(t, fake.Files(mcRepo, fake.PullRequests()[1].Head)[paymentsPath+"/rolebinding-organization-editors.yaml"])
	assert.Len(t, editors.Object["subjects"], 2)

	text, isErr = f.call(t, ToolUpdateOrganization, map[string]any{"name": "payments", "workerReplicas": 3, "mode": "commit"})
	require.False(t, isErr, text)
	require.Len(t, fake.PullRequests(), 3)
	obj := parseFile(t, fake.Files(mcRepo, fake.PullRequests()[2].Head)[paymentsFile])
	replicas, _, _ := unstructured.NestedFieldNoCopy(obj.Object, "spec", "capabilities", "agentPlatform", "workers", "replicas")
	assert.EqualValues(t, 3, replicas)
	assert.Equal(t, organizations.PruneDisabled, obj.GetAnnotations()[organizations.PruneAnnotation])
	assert.NotContains(t, obj.Object, "status")
}

// In commit mode an explicit workerReplicas 0 is written into a file that
// has no spec.workers.replicas: left unset, the operator would run its
// default of 1.
func TestUpdateOrganizationCommitsAnExplicitZeroWorkerReplicas(t *testing.T) {
	f, fake := gitOrganization(t)
	text, isErr := f.call(t, ToolUpdateOrganization, map[string]any{"name": "payments", "workerReplicas": 0, "mode": "commit"})
	require.False(t, isErr, text)
	res := decode(t, text)
	assert.Equal(t, []any{"workerReplicas"}, res["changed"])
	assert.EqualValues(t, 0, res["after"].(map[string]any)["workerReplicas"])
	require.Len(t, fake.PullRequests(), 1)
	obj := parseFile(t, fake.Files(mcRepo, fake.PullRequests()[0].Head)[paymentsFile])
	replicas, found, _ := unstructured.NestedFieldNoCopy(obj.Object, "spec", "capabilities", "agentPlatform", "workers", "replicas")
	require.True(t, found, "an explicit 0 is written into the file")
	assert.EqualValues(t, 0, replicas)
}

// Every content tool lands its file in the content path in commit mode; a
// dry run opens nothing; a second change while the object's pull request
// is open is refused rather than undoing the first in it.
func TestEveryContentToolCommits(t *testing.T) {
	cases := []struct {
		tool   string
		args   map[string]any
		file   string
		action string
	}{
		{ToolSetOrganizationConnector, map[string]any{"name": "gh", "url": "https://mcp.example.com/mcp", "credentialHeader": "Authorization", "credentialSecret": "tenant-credential-gh"}, "remotemcpserver-gh.yaml", "add"}, // #nosec G101 -- a Secret's name
		{ToolSetOrganizationEgress, map[string]any{"name": "github", "destinations": []any{map[string]any{"origin": "https://api.github.com"}}}, "egresspolicy-github.yaml", "add"},
		{ToolDeleteOrganizationObject, map[string]any{"kind": "model", "name": "claude"}, "modelconfig-claude.yaml", "remove"},
		{ToolRemoveOrganizationMember, map[string]any{"group": "payments-team"}, "rolebinding-organization-editors.yaml", "remove"},
	}
	for _, tc := range cases {
		t.Run(tc.tool, func(t *testing.T) {
			f, fake := gitOrganization(t)
			seedSecret(t, f, "tenant-credential-gh", "token")
			args := map[string]any{"organization": "payments", "mode": "commit", "dryRun": true}
			for k, v := range tc.args {
				args[k] = v
			}
			text, isErr := f.call(t, tc.tool, args)
			require.False(t, isErr, text)
			assert.Empty(t, fake.PullRequests(), "a dry run opens nothing")

			delete(args, "dryRun")
			text, isErr = f.call(t, tc.tool, args)
			require.False(t, isErr, text)
			require.Len(t, fake.PullRequests(), 1)
			files := map[string]string{}
			for _, file := range decode(t, text)["commit"].(map[string]any)["files"].([]any) {
				m := file.(map[string]any)
				files[m["path"].(string)] = m["action"].(string)
			}
			assert.Equal(t, tc.action, files[paymentsPath+"/"+tc.file])

			text, isErr = f.call(t, tc.tool, args)
			require.True(t, isErr)
			assert.True(t, strings.HasPrefix(text, "conflict:"), text)
			assert.Contains(t, text, fake.PullRequests()[0].URL)
			assert.Len(t, fake.PullRequests(), 1)
		})
	}
}

// The removal of the last object of an organization's content path keeps
// the path: the organization's Kustomization builds it, and would fail on one
// that does not exist, pruning nothing. A content path with a
// kustomization.yaml keeps it, with an empty list. One whose kustomization
// Flux generates gets a .gitkeep, since git keeps no empty directory, and no
// kustomization file; a .gitkeep that git carries already is not written
// again.
func TestRemovingTheLastContentObjectKeepsTheContentPath(t *testing.T) {
	for _, tc := range []struct {
		name   string
		base   map[string][]byte
		marker bool
	}{
		{"with a kustomization.yaml", map[string][]byte{contentKustomization: []byte("resources:\n  - rolebinding-organization-editors.yaml\n")}, false},
		{"generated by Flux", nil, true},
		{"generated by Flux, with a .gitkeep", map[string][]byte{paymentsPath + "/.gitkeep": []byte("\n")}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testRemovingTheLastContentObject(t, tc.base, tc.marker)
		})
	}
}

func testRemovingTheLastContentObject(t *testing.T, more map[string][]byte, marker bool) {
	editors := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "RoleBinding",
		"metadata": map[string]any{"name": "organization-editors"},
		"roleRef":  map[string]any{"apiGroup": "rbac.authorization.k8s.io", "kind": "ClusterRole", "name": organizations.RoleEditor},
		"subjects": []any{map[string]any{"apiGroup": "rbac.authorization.k8s.io", "kind": "Group", "name": "payments-team"}},
	}}
	file, err := yaml.Marshal(editors.Object)
	require.NoError(t, err)
	live := editors.DeepCopy()
	live.SetNamespace(orgNS)
	live.SetLabels(fromGitLabels("agents-payments-x7k2q"))
	base := map[string][]byte{paymentsPath + "/rolebinding-organization-editors.yaml": file}
	maps.Copy(base, more)
	f, fake := commitFixture(t, base, live)

	text, isErr := f.call(t, ToolRemoveOrganizationMember, map[string]any{"organization": "payments", "group": "payments-team", "mode": "commit"})
	require.False(t, isErr, text)
	require.Len(t, fake.PullRequests(), 1)
	head := fake.Files(mcRepo, fake.PullRequests()[0].Head)
	var left []string
	for p := range head {
		if strings.HasPrefix(p, paymentsPath+"/") {
			left = append(left, p)
		}
	}
	slices.Sort(left)
	if _, kept := more[contentKustomization]; kept {
		assert.Equal(t, []string{contentKustomization}, left)
		assert.Equal(t, "resources: []\n", string(head[contentKustomization]))
		return
	}
	assert.Equal(t, []string{paymentsPath + "/.gitkeep"}, left, "the path stays with no kustomization file")
	assert.Equal(t, marker, slices.Contains(commitFiles(t, text), paymentsPath+"/.gitkeep"), "the .gitkeep is written only when git lacks it")
}

const (
	// contentKustomization is the content path's own kustomization.yaml.
	contentKustomization = paymentsPath + "/kustomization.yaml"
	// publicKustomization is the public path's, which the Kustomization of
	// the public namespace builds.
	publicKustomization = paymentsPath + "/public/kustomization.yaml"
)

// commitFiles are the paths of the files a tool's answer names in
// commit.files.
func commitFiles(t *testing.T, text string) []string {
	t.Helper()
	var out []string
	for _, file := range decode(t, text)["commit"].(map[string]any)["files"].([]any) {
		out = append(out, file.(map[string]any)["path"].(string))
	}
	return out
}

// An organization that git did not get from create_organization in mode
// commit, one created in mode apply, has no kustomization.yaml in its content
// path: Flux generates one from the path's files, with agent-manager's
// directory of its first agent. An organization write in mode commit after
// that agent's merge creates no kustomization.yaml there, so Flux goes on
// building agent-manager's directory beside the new file; one of the write's
// own file alone would drop the agent (giantswarm/agent-manager#498).
func TestAnOrganizationWriteAfterItsFirstAgentKeepsTheAgent(t *testing.T) {
	f, fake := commitFixture(t, nil, ownModel(), orgChartSource())
	withCommittingAgentTools(t, f, fake)

	text, isErr := f.call(t, ToolCreateAgent, map[string]any{"organization": "payments", "name": "sre", "modelConfig": "own", "toolset": []string{"preset:read-only"}, "mode": "commit"})
	require.False(t, isErr, text)
	require.Len(t, fake.PullRequests(), 1)
	require.NoError(t, fake.Merge(t.Context(), fake.PullRequests()[0].PullRequest))

	merged := fake.Files(mcRepo, "main")
	require.Contains(t, slices.Collect(maps.Keys(merged)), paymentsPath+"/agent-manager/kustomization.yaml")
	require.NotContains(t, slices.Collect(maps.Keys(merged)), contentKustomization, "Flux generates the content path's kustomization")

	text, isErr = f.call(t, ToolSetOrganizationEgress, map[string]any{"organization": "payments", "name": "github", "destinations": []any{map[string]any{"origin": "https://api.github.com"}}, "mode": "commit"})
	require.False(t, isErr, text)
	require.Len(t, fake.PullRequests(), 2)
	assert.NotContains(t, commitFiles(t, text), contentKustomization)
	head := fake.Files(mcRepo, fake.PullRequests()[1].Head)
	assert.NotContains(t, slices.Collect(maps.Keys(head)), contentKustomization, "Flux goes on generating the content path's kustomization")
	assert.Contains(t, slices.Collect(maps.Keys(head)), paymentsPath+"/egresspolicy-github.yaml")
	for p, content := range merged {
		if strings.HasPrefix(p, paymentsPath+"/agent-manager/") {
			assert.Equal(t, string(content), string(head[p]), "the agent stays as merged")
		}
	}
}

// orgChartSource is the agent chart source agent-platform-operator keeps live
// in the organization namespace, applied from no git.
func orgChartSource() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "source.toolkit.fluxcd.io/v1", "kind": "OCIRepository",
		"metadata": map[string]any{"name": "agent", "namespace": orgNS},
		"spec":     map[string]any{"interval": "30m", "url": agents.DefaultChartOCIURL, "ref": map[string]any{"semver": agents.DefaultChartSemver}},
	}}
}

// withCommittingAgentTools serves the agent tools beside the organization
// tools, with mode commit over fake and the organizations commit mode's
// content paths.
func withCommittingAgentTools(t *testing.T, f *orgFixture, fake *commit.Fake) {
	t.Helper()
	svc := agents.New(f.provider, embeddedChart{}, nil, agents.InProcessPinner(pinner{}), agents.Config{
		DefaultNamespace: "kagent", Version: "test", Tags: tagstest.Rule(), Tenants: f.cfg.Namespaces,
		OrganizationContent: f.orgs.ContentLocation,
		GitHub:              func(string) (agents.GitHubRemote, error) { return fake, nil },
		GitHubUser:          f.cfg.Commit.User,
	}, nil)
	f.srv = NewMCPServer(svc, "test", WithOrganizations(f.orgs), WithLifecycle(t.Context()))
}

// A namespace whose organization label is empty names no organization, so
// agent-manager knows no content path or public path for it, though the
// installation has the organizations commit mode. A new agent there in mode
// commit, with a target that the caller names, is refused (unsupported) as
// without that mode, but the refusal names the empty label, never a missing
// organizations commit mode; nothing is written. The REST routes name their
// namespace, so they reach such a namespace (giantswarm/agent-manager#577).
func TestANamespaceWithAnEmptyOrganizationLabelIsRefusedNamingTheLabel(t *testing.T) {
	for _, tc := range []struct {
		name   string
		ns     string
		labels map[string]string
		// needs is what mode commit needs there, as the refusal states it.
		needs string
	}{
		{"an organization namespace", "agents-unnamed", map[string]string{apov1alpha1.OrganizationLabel: ""}, "in the organization namespace agents-unnamed, mode commit takes a target that you name only where agent-manager finds none, and then only the organization's content path"},
		{"a public namespace", "public-agents-unnamed", map[string]string{apov1alpha1.OrganizationLabel: "", organizations.SpaceLabel: organizations.SpacePublic}, "mode commit writes the public namespace public-agents-unnamed into its organization's public path"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, fake := commitFixture(t, nil, in(ownModel(), tc.ns), in(orgChartSource(), tc.ns))
			addNamespace(t, f, tc.ns, tc.labels)
			svc := agents.New(f.provider, embeddedChart{}, nil, agents.InProcessPinner(pinner{}), agents.Config{
				DefaultNamespace: "kagent", Version: "test", Tags: tagstest.Rule(), Tenants: f.cfg.Namespaces,
				OrganizationContent: f.orgs.ContentLocation,
				GitHub:              func(string) (agents.GitHubRemote, error) { return fake, nil },
				GitHubUser:          f.cfg.Commit.User,
			}, nil)
			mux := http.NewServeMux()
			NewREST(svc, nil, WithOrganizations(f.orgs)).Register(mux)
			body := `{"namespace": "` + tc.ns + `", "name": "sre", "modelConfig": "own", "toolset": ["preset:read-only"], "mode": "commit", "repository": "giantswarm/elsewhere", "branch": "main", "path": "other"}`
			recorder := httptest.NewRecorder()
			mux.ServeHTTP(recorder, httptest.NewRequestWithContext(f.ctx, http.MethodPost, Prefix+"/agents", strings.NewReader(body)))

			require.Equal(t, http.StatusNotImplemented, recorder.Code, recorder.Body.String())
			answer, _ := decode(t, recorder.Body.String())["error"].(map[string]any)
			assert.Equal(t, "unsupported", answer["code"])
			assert.Contains(t, answer["message"], tc.needs+", and namespace "+tc.ns+" does not name its organization (its label "+apov1alpha1.OrganizationLabel+" is empty)")
			assert.NotContains(t, answer["message"], "tenants.commit.repository", "the installation has the organizations commit mode")
			assert.Empty(t, fake.PullRequests())
		})
	}
}

// An organization Namespace that a Flux Kustomization applies carries its
// labels and is listed in its inventory, and that Kustomization's target is
// where the namespace's agents go when no agent object names one. The caller
// here may not get the Namespace, which is cluster-scoped, as an
// organization's members may not: commit mode
// follows the labels that agent-manager's ServiceAccount reads on it, and reads
// the Kustomization as the caller. A caller who may not read it gets an error,
// not the content path; when the labels name the organization's own
// Kustomization, the content path, as for an agent release. A Namespace without
// the labels leaves the first agent to the content path, and a read of the
// Namespace that fails otherwise is an error (giantswarm/agent-manager#498).
func TestCommitFollowsTheFluxLabelsOfAnOrganizationNamespaceTheCallerCannotRead(t *testing.T) {
	fleet := commit.Repository{Owner: "giantswarm", Name: "fleet"}
	tenants := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kustomize.toolkit.fluxcd.io/v1", "kind": "Kustomization",
		"metadata": map[string]any{"name": "tenants", "namespace": "flux-giantswarm"},
		"spec":     map[string]any{"path": "./tenants/payments", "prune": true, "sourceRef": map[string]any{"kind": "GitRepository", "name": "fleet"}},
		"status":   map[string]any{"inventory": map[string]any{"entries": []any{map[string]any{"id": "_" + orgNS + "__Namespace", "v": "v1"}}}},
	}}
	source := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "source.toolkit.fluxcd.io/v1", "kind": "GitRepository",
		"metadata": map[string]any{"name": "fleet", "namespace": "flux-giantswarm"},
		"spec":     map[string]any{"url": "https://github.com/giantswarm/fleet", "ref": map[string]any{"branch": "main"}},
	}}
	f, fake := commitFixture(t, nil, ownModel(), orgChartSource(), tenants, source)
	fake.AddBranch(fleet, "main", map[string][]byte{"tenants/payments/kustomization.yaml": []byte("resources: []\n")})
	withCommittingAgentTools(t, f, fake)
	refuseGet := func(resource string, err error) {
		f.dyn.PrependReactor("get", resource, func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, err })
	}
	refuseGet("namespaces", apierrors.NewForbidden(schema.GroupResource{Resource: "namespaces"}, orgNS, errors.New("RBAC: access denied")))
	labelNamespace := func(labels map[string]string) {
		ns, err := f.sa.CoreV1().Namespaces().Get(t.Context(), orgNS, metav1.GetOptions{})
		require.NoError(t, err)
		maps.Copy(ns.Labels, labels)
		_, err = f.sa.CoreV1().Namespaces().Update(t.Context(), ns, metav1.UpdateOptions{})
		require.NoError(t, err)
	}
	create := func() (string, bool) {
		return f.call(t, ToolCreateAgent, map[string]any{"organization": "payments", "name": "sre", "modelConfig": "own", "toolset": []string{"preset:read-only"}, "mode": "commit", "dryRun": true})
	}
	target := func() map[string]any {
		t.Helper()
		text, isErr := create()
		require.False(t, isErr, text)
		return decode(t, text)["commit"].(map[string]any)
	}

	got := target()
	assert.Equal(t, mcRepo.String(), got["repository"], "a Namespace without Flux labels leaves the first agent to the content path")
	assert.Equal(t, paymentsPath+"/agent-manager", got["directory"])

	labelNamespace(fromGitLabels("tenants"))
	got = target()
	assert.Equal(t, fleet.String(), got["repository"])
	assert.Equal(t, "tenants/payments/agent-manager", got["directory"])
	assert.Equal(t, "flux-giantswarm/tenants", got["kustomization"])

	refuseGet("kustomizations", apierrors.NewForbidden(schema.GroupResource{Group: "kustomize.toolkit.fluxcd.io", Resource: "kustomizations"}, "tenants", errors.New("RBAC: access denied")))
	text, isErr := create()
	require.True(t, isErr, text)
	assert.True(t, strings.HasPrefix(text, "forbidden: get Kustomization flux-giantswarm/tenants"), text)

	labelNamespace(fromGitLabels(orgNS))
	got = target()
	assert.Equal(t, mcRepo.String(), got["repository"], "the organization's own Kustomization, which its members may not read, builds the content path")
	assert.Equal(t, paymentsPath+"/agent-manager", got["directory"])

	refuseGet("namespaces", apierrors.NewInternalError(errors.New("etcd unavailable")))
	text, isErr = create()
	require.True(t, isErr, text)
	assert.Contains(t, text, "get Namespace "+orgNS)
	assert.Contains(t, text, "etcd unavailable")
}

// A content path without a kustomization.yaml whose agent an older
// agent-manager merged: every organization write in mode commit leaves it to
// Flux's generated kustomization. A dry run names no content-path
// kustomization.yaml, a write that only removes a file creates none, and a
// kustomization above the content path does not list it, nor loses its
// entry.
func TestOrganizationWritesLeaveAContentPathWithoutKustomizationToFlux(t *testing.T) {
	const above = "agent-platform/organizations/kustomization.yaml"
	claude := model("claude", true)
	claude.SetLabels(fromGitLabels(orgNS))
	claudeFile := model("claude", true)
	claudeFile.SetNamespace("")
	claudeYAML, err := yaml.Marshal(claudeFile.Object)
	require.NoError(t, err)
	agent := []byte("apiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata:\n  name: sre\n")
	egress := map[string]any{"organization": "payments", "name": "github", "destinations": []any{map[string]any{"origin": "https://api.github.com"}}, "mode": "commit"}
	for _, tc := range []struct {
		name string
		more map[string][]byte
		tool string
		args map[string]any
	}{
		{"a dry run", nil, ToolSetOrganizationEgress, map[string]any{"organization": "payments", "name": "github", "destinations": egress["destinations"], "mode": "commit", "dryRun": true}},
		{"a write that only removes a file", nil, ToolDeleteOrganizationObject, map[string]any{"organization": "payments", "kind": "model", "name": "claude", "mode": "commit"}},
		{"a kustomization above that does not list it", map[string][]byte{above: []byte("resources:\n  - billing\n")}, ToolSetOrganizationEgress, egress},
		{"a removal under a kustomization above that lists it", map[string][]byte{above: []byte("resources:\n  - payments\n")}, ToolDeleteOrganizationObject, map[string]any{"organization": "payments", "kind": "model", "name": "claude", "mode": "commit"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := map[string][]byte{
				paymentsPath + "/agent-manager/kustomization.yaml": []byte("resources:\n  - sre.yaml\n"),
				paymentsPath + "/agent-manager/sre.yaml":           agent,
				paymentsPath + "/modelconfig-claude.yaml":          claudeYAML,
			}
			maps.Copy(base, tc.more)
			f, fake := commitFixture(t, base, claude.DeepCopy())
			text, isErr := f.call(t, tc.tool, tc.args)
			require.False(t, isErr, text)
			assert.NotContains(t, commitFiles(t, text), contentKustomization)
			for _, pr := range fake.PullRequests() {
				head := fake.Files(mcRepo, pr.Head)
				assert.NotContains(t, slices.Collect(maps.Keys(head)), contentKustomization)
				assert.Equal(t, agent, head[paymentsPath+"/agent-manager/sre.yaml"])
				assert.Equal(t, string(base[above]), string(head[above]), "the kustomization above the content path stays")
			}
		})
	}
}

// An organization write in mode commit into a content path, or a public path,
// whose one kustomization file is a kustomization.yml or a Kustomization is
// refused: agent-manager lists and unlists the organization's objects only in
// a kustomization.yaml, and Flux builds only what the other file lists, so it
// would not apply them (giantswarm/agent-manager#502 item 1). A path with two
// kustomization files is refused too: Kustomize refuses it. The answer names
// the files and the way out, and nothing is written.
func TestAnOrganizationWriteRefusesAKustomizationFileOfAnotherName(t *testing.T) {
	for _, public := range []bool{false, true} {
		dir, what := paymentsPath, "content path"
		if public {
			dir, what = publicPath, "public path"
		}
		rename := func(name string) string {
			return "conflict: the " + what + " " + dir + " in giantswarm/gazelle-config has " + dir + "/" + name + " and no kustomization.yaml: agent-manager lists the organization's objects only in a kustomization.yaml, and Flux builds only what " + name + " lists, so it would not apply an object this write adds, and a file it removes would stay listed there and fail the build. Rename " + dir + "/" + name + " to kustomization.yaml, then call again; nothing was written"
		}
		for _, tc := range []struct {
			files []string
			want  string
		}{
			{[]string{"kustomization.yml"}, rename("kustomization.yml")},
			{[]string{"Kustomization"}, rename("Kustomization")},
			{[]string{"kustomization.yaml", "kustomization.yml"}, "conflict: the " + what + " " + dir + " in giantswarm/gazelle-config has more than one kustomization file (" + dir + "/kustomization.yaml, " + dir + "/kustomization.yml): Kustomize refuses such a directory, so Flux applies nothing of it. Keep one, named kustomization.yaml, then call again; nothing was written"},
		} {
			t.Run(what+" with "+strings.Join(tc.files, " and "), func(t *testing.T) {
				base := map[string][]byte{dir + "/kustomization.yaml": nil}
				for _, name := range tc.files {
					base[dir+"/"+name] = []byte("resources:\n  - agent-manager\n")
				}
				f, fake := publicCommitFixture(t, base)
				clearActions(f)
				text, isErr := f.call(t, ToolSetOrganizationConnector, map[string]any{"organization": "payments", "public": public, "name": "gh", "url": "https://mcp.example.com/mcp", "noCredential": true, "mode": "commit"})
				require.True(t, isErr, text)
				assert.Equal(t, tc.want, text)
				assert.Empty(t, fake.PullRequests())
				assert.Empty(t, liveWrites(f), "nothing is written live")
			})
		}
	}
}

// A .sops.yaml rule that makes a plain object's file secret is refused:
// gitops-commit would encrypt the file once and never update it.
func TestAPlainFileTheRepositoryWouldEncryptIsRefused(t *testing.T) {
	f, fake := commitFixture(t, map[string][]byte{".sops.yaml": sopsCovering(t, `^management-clusters/gazelle/agent-platform-organizations/.*`)})
	f.dropOrganization(t, "payments")
	text, isErr := f.call(t, ToolCreateOrganization, map[string]any{"name": "payments", "adminGroups": []any{"g"}, "mode": "commit"})
	require.True(t, isErr)
	assert.True(t, strings.HasPrefix(text, "invalid"), text)
	assert.Contains(t, text, paymentsFile)
	assert.Empty(t, fake.PullRequests())
}

// A mark that fails after the delete pull request opened is written by the
// next call, from the open pull request; no second one is opened.
func TestAFailedDeleteMarkIsWrittenByTheNextCall(t *testing.T) {
	f, fake := gitOrganization(t)
	failed := false
	f.dyn.PrependReactor("update", "organizations", func(a k8stesting.Action) (bool, runtime.Object, error) {
		u := a.(k8stesting.UpdateActionImpl)
		obj := u.GetObject().(*unstructured.Unstructured)
		if len(u.UpdateOptions.DryRun) == 0 && obj.GetAnnotations()[organizations.DeletePullRequestAnnotation] != "" && !failed {
			failed = true
			return true, nil, apierrors.NewConflict(schema.GroupResource{Resource: "organizations"}, obj.GetName(), errors.New("the object has been modified"))
		}
		return false, nil, nil
	})
	args := map[string]any{"name": "payments", "mode": "commit"}
	text, isErr := f.call(t, ToolDeleteOrganization, args)
	require.True(t, isErr)
	assert.Contains(t, text, "call delete_organization again")
	require.Len(t, fake.PullRequests(), 1)
	assert.NotContains(t, f.get(t, orgGVR, "", "payments").GetAnnotations(), organizations.DeletePullRequestAnnotation)

	text, isErr = f.call(t, ToolDeleteOrganization, args)
	require.False(t, isErr, text)
	assert.Len(t, fake.PullRequests(), 1)
	assert.Equal(t, fake.PullRequests()[0].URL, f.get(t, orgGVR, "", "payments").GetAnnotations()[organizations.DeletePullRequestAnnotation])
}
