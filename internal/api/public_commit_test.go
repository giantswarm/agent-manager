package api

import (
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/giantswarm/gitops-commit/commit"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stesting "k8s.io/client-go/testing"

	"github.com/giantswarm/agent-manager/internal/agents"
	"github.com/giantswarm/agent-manager/internal/organizations"
	"github.com/giantswarm/agent-manager/internal/tags/tagstest"
)

// publicPath is payments' public path: the directory of its public
// namespace's objects in its content path, which the Kustomization
// public-agents-payments applies.
const publicPath = paymentsPath + "/public"

// publicCommitFixture is commitFixture with payments' public namespace pubNS,
// reported and labelled as agent-platform-operator does, with the model own
// and the agent chart source there, and the agent tools, with tool approval,
// in mode commit over the same fake forge. git holds the content path and
// the public path as create_organization leaves them, with base's files; a
// nil file of base is left out.
func publicCommitFixture(t *testing.T, base map[string][]byte, objs ...runtime.Object) (*orgFixture, *commit.Fake) {
	t.Helper()
	files := map[string][]byte{contentKustomization: []byte("resources: []\n"), publicKustomization: []byte("resources: []\n")}
	for p, content := range base {
		if content == nil {
			delete(files, p)
			continue
		}
		files[p] = content
	}
	f, fake := commitFixture(t, files, append([]runtime.Object{ownModel(), in(ownModel(), pubNS), in(orgChartSource(), pubNS)}, objs...)...)
	reportPublic(t, f, "payments", pubNS)
	addNamespace(t, f, pubNS, publicLabels("payments"))
	svc := agents.New(f.provider, approvalChart{}, nil, agents.InProcessPinner(pinner{}), agents.Config{
		DefaultNamespace: "kagent", Version: "test", Tags: tagstest.Rule(), Tenants: f.cfg.Namespaces, Bindings: sendingBinder{},
		OrganizationContent: f.orgs.ContentLocation,
		GitHub:              func(string) (agents.GitHubRemote, error) { return fake, nil },
		GitHubUser:          f.cfg.Commit.User,
	}, nil)
	f.srv = NewMCPServer(svc, "test", WithOrganizations(f.orgs), WithLifecycle(t.Context()))
	return f, fake
}

// publicAgentInGit is the agent sre in the public path, as a merged
// create_agent left it: agent-manager's directory, which the public path's
// kustomization.yaml lists when it has one, and the release's file with the
// values that a write in mode commit starts from.
func publicAgentInGit() map[string][]byte {
	return map[string][]byte{
		publicKustomization: []byte("resources:\n  - agent-manager\n"),
		publicPath + "/agent-manager/kustomization.yaml": []byte("resources:\n  - sre.yaml\n"),
		publicPath + "/agent-manager/sre.yaml":           []byte("apiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata:\n  name: sre\nspec:\n  values:\n    agent:\n      name: sre\n    modelConfig:\n      name: own\n    tools:\n      - preset:read-only\n"),
	}
}

// applyPublicAgent makes the agent sre of the public namespace one that Flux
// applied from the public path: its release carries the labels of the
// Kustomization named after the namespace, which the caller may not read, as
// an organization's members may not.
func applyPublicAgent(t *testing.T, f *orgFixture) {
	t.Helper()
	text, isErr := f.call(t, ToolCreateAgent, map[string]any{"organization": "payments", "public": true, "name": "sre", "modelConfig": "own", "toolset": []string{"preset:read-only"}})
	require.False(t, isErr, text)
	hr := f.get(t, hrGVR, pubNS, "sre")
	labels := hr.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	maps.Copy(labels, fromGitLabels(pubNS))
	hr.SetLabels(labels)
	require.NoError(t, f.dyn.Tracker().Update(hrGVR, hr, pubNS))
	f.dyn.PrependReactor("get", "kustomizations", func(a k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: "kustomize.toolkit.fluxcd.io", Resource: "kustomizations"}, pubNS, errors.New("RBAC: access denied"))
	})
}

// liveWrites are the caller's writes since the actions were cleared that
// were not dry runs.
func liveWrites(f *orgFixture) []string {
	var out []string
	for _, a := range f.dyn.Actions() {
		var dryRun []string
		switch a := a.(type) {
		case k8stesting.CreateActionImpl:
			dryRun = a.CreateOptions.DryRun
		case k8stesting.UpdateActionImpl:
			dryRun = a.UpdateOptions.DryRun
		case k8stesting.DeleteActionImpl:
			dryRun = a.DeleteOptions.DryRun
		case k8stesting.PatchActionImpl:
			dryRun = a.PatchOptions.DryRun
		default:
			continue
		}
		if len(dryRun) == 0 {
			out = append(out, a.GetVerb()+" "+a.GetResource().Resource+" "+a.GetNamespace())
		}
	}
	return out
}

// requireOnlyThePublicPath checks that head, the files of a pull request's
// head, differs from base, the files of the base branch, under the public
// path alone: the content path's kustomization.yaml, its other files and the
// objects path are as they were.
func requireOnlyThePublicPath(t *testing.T, base, head map[string][]byte) {
	t.Helper()
	paths := slices.Collect(maps.Keys(base))
	for p := range head {
		if _, ok := base[p]; !ok {
			paths = append(paths, p)
		}
	}
	slices.Sort(paths)
	for _, p := range paths {
		if strings.HasPrefix(p, publicPath+"/") {
			continue
		}
		was, inBase := base[p]
		is, inHead := head[p]
		assert.Equal(t, inBase, inHead, "%s is added or removed outside the public path", p)
		assert.Equal(t, string(was), string(is), "%s changes outside the public path", p)
	}
	assert.NotContains(t, string(head[contentKustomization]), "public", "the content path's kustomization.yaml never lists public")
}

// Every write that mode commit refused for a public namespace before lands
// its files in the organization's public path, which the Kustomization
// public-agents-<name> applies: an agent's under agent-manager there, an
// organization tool's as its counterpart goes in the content path. Nothing
// outside the public path changes in git, the content path's
// kustomization.yaml least of all, and nothing is written live. A write with
// save has its pull request opened by the save of the credential form; the
// validation of an agent, of a create or of an update, opens none.
func TestEveryPublicWriteInCommitModeLandsInThePublicPath(t *testing.T) {
	base := publicAgentInGit()
	base[publicKustomization] = []byte("resources:\n  - agent-manager\n  - remotemcpserver-jira.yaml\n  - remotemcpserver-wiki.yaml\n")
	// wiki, a connector without a credential, and jira, one with its
	// credential Secret, are in the public path and applied from it.
	var live []runtime.Object
	for _, server := range []*unstructured.Unstructured{
		{Object: map[string]any{"apiVersion": "api.kagent.dev/v1alpha3", "kind": "RemoteMCPServer", "metadata": map[string]any{"name": "wiki"}, "spec": map[string]any{"url": "https://wiki.example.com/mcp"}}},
		connector("jira", "tenant-credential-jira", "token"),
	} {
		server.SetNamespace("")
		require.NoError(t, unstructured.SetNestedField(server.Object, "https://"+server.GetName()+".example.com/mcp", "spec", "url"))
		file, err := json.Marshal(server.Object)
		require.NoError(t, err)
		base[publicPath+"/remotemcpserver-"+server.GetName()+".yaml"] = file
		applied := in(server, pubNS)
		applied.SetLabels(fromGitLabels(pubNS))
		live = append(live, applied)
	}
	jiraSecret := secretObject("tenant-credential-jira", map[string]any{"token": "c2VjcmV0"}) // #nosec G101 -- a test Secret's base64 value
	jiraSecret.SetNamespace(pubNS)
	live = append(live, jiraSecret)
	fresh := map[string]any{"name": "fresh", "modelConfig": "own", "toolset": []string{"preset:read-only"}}

	for _, tc := range []struct {
		tool string
		// variant tells two cases of one tool apart.
		variant string
		args    map[string]any
		save    bool
		// file is the file under the public path the pull request writes, or
		// removes (removed); none for a write that opens no pull request.
		file    string
		removed bool
	}{
		{tool: ToolCreateAgent, args: fresh, file: "agent-manager/fresh.yaml"},
		{tool: ToolValidateAgent, variant: " of a create", args: fresh},
		{tool: ToolValidateAgent, variant: " of an update", args: map[string]any{"name": "sre", "update": true, "description": "shared"}},
		{tool: ToolUpdateAgent, args: map[string]any{"name": "sre", "description": "shared"}, file: "agent-manager/sre.yaml"},
		{tool: ToolUpdateAgentAccess, args: map[string]any{"name": "sre", "egress": []any{}}, file: "agent-manager/sre.yaml"},
		{tool: ToolSetAgentApproval, args: map[string]any{"name": "sre", "default": "Ask"}, file: "agent-manager/sre.yaml"},
		{tool: ToolDeleteAgent, args: map[string]any{"name": "sre"}, file: "agent-manager/sre.yaml", removed: true},
		{tool: ToolSetOrganizationModel, args: map[string]any{"name": "claude", "provider": "Anthropic", "model": "claude-sonnet-4-6"}, save: true, file: "modelconfig-claude.yaml"},
		{tool: ToolSetOrganizationConnector, args: map[string]any{"name": "gh", "url": "https://mcp.example.com/mcp", "noCredential": true}, file: "remotemcpserver-gh.yaml"},
		{tool: ToolSetOrganizationEgress, args: map[string]any{"name": "apis", "destinations": []any{map[string]any{"origin": "https://api.example.com"}}}, file: "egresspolicy-apis.yaml"},
		{tool: ToolDeleteOrganizationObject, args: map[string]any{"kind": "connector", "name": "wiki"}, file: "remotemcpserver-wiki.yaml", removed: true},
		{tool: ToolReplaceOrganizationCredential, args: map[string]any{"secret": "tenant-credential-jira", "key": "token"}, save: true, file: "tenant-credential-jira-secret.enc.yaml"}, // #nosec G101 -- a Secret's name and key, no value
	} {
		t.Run(tc.tool+tc.variant, func(t *testing.T) {
			objs := make([]runtime.Object, 0, len(live))
			for _, o := range live {
				objs = append(objs, o.DeepCopyObject())
			}
			f, fake := publicCommitFixture(t, base, objs...)
			applyPublicAgent(t, f)
			clearActions(f)
			args := map[string]any{"organization": "payments", "public": true, "mode": "commit"}
			maps.Copy(args, tc.args)
			text, isErr := f.call(t, tc.tool, args)
			require.False(t, isErr, text)
			if tc.file == "" {
				assert.Equal(t, true, decode(t, text)["valid"], text)
				assert.Empty(t, fake.PullRequests())
				return
			}
			if tc.save {
				var prepared organizations.ResourceResult
				require.NoError(t, json.Unmarshal([]byte(text), &prepared))
				require.NotEmpty(t, prepared.CredentialOperation, text)
				confirmation := confirmOperation(t, f, prepared.CredentialOperation)
				status, answer, _ := operationHTTP(t, f, http.MethodPost, prepared.CredentialOperation, confirmation.Version, valuesBody(t, prepared, "synthetic-credential"), nil)
				require.Equal(t, http.StatusOK, status, answer)
			} else {
				for _, p := range commitFiles(t, text) {
					assert.True(t, strings.HasPrefix(p, publicPath+"/"), "commit.files names %s, outside the public path", p)
				}
			}
			require.Len(t, fake.PullRequests(), 1)
			head := fake.Files(mcRepo, fake.PullRequests()[0].Head)
			main := fake.Files(mcRepo, "main")
			requireOnlyThePublicPath(t, main, head)
			file := publicPath + "/" + tc.file
			if tc.removed {
				assert.Contains(t, main, file)
				assert.NotContains(t, head, file)
			} else {
				assert.Contains(t, head, file)
				assert.NotEqual(t, string(main[file]), string(head[file]), "%s is written", file)
			}
			assert.Empty(t, liveWrites(f), "nothing is written live")
		})
	}
}

// A public write in mode commit is refused while the content path has no
// kustomization file: Flux would generate one that takes in the public path,
// and the organization's own Kustomization would apply the public files into
// the organization namespace. The refusal names the content path and the way
// out, and nothing is written. A content path with a kustomization.yml or a
// Kustomization lists what it applies, and is not refused.
func TestAPublicWriteNeedsAKustomizationInTheContentPath(t *testing.T) {
	const refused = "conflict: the content path " + paymentsPath + " in giantswarm/gazelle-config has no kustomization file (kustomization.yaml, kustomization.yml, Kustomization): Flux then generates its kustomization from every file and subdirectory, so the organization's own Kustomization would apply the public path " + publicPath + " into the organization namespace too. Add a kustomization.yaml to " + paymentsPath + " that lists its files and directories and not public/, then call again; nothing was written"
	for _, kustomization := range []string{"", "kustomization.yml", "Kustomization"} {
		for tool, args := range map[string]map[string]any{
			ToolCreateAgent:              {"name": "fresh", "modelConfig": "own", "toolset": []string{"preset:read-only"}},
			ToolSetOrganizationConnector: {"name": "gh", "url": "https://mcp.example.com/mcp", "noCredential": true},
		} {
			t.Run(tool+" "+kustomization, func(t *testing.T) {
				base := map[string][]byte{contentKustomization: nil}
				if kustomization != "" {
					base[paymentsPath+"/"+kustomization] = []byte("resources: []\n")
				}
				f, fake := publicCommitFixture(t, base)
				args["organization"], args["public"], args["mode"] = "payments", true, "commit"
				text, isErr := f.call(t, tool, args)
				if kustomization != "" {
					require.False(t, isErr, text)
					assert.Len(t, fake.PullRequests(), 1)
					return
				}
				require.True(t, isErr, text)
				assert.Equal(t, refused, text)
				assert.Empty(t, fake.PullRequests())
			})
		}
	}
}

// An organization created in mode commit before the public path has no
// public path in git, and a kustomization.yaml in its content path: the first
// public write creates the public path, and the public Kustomization builds
// it from then on. Its kustomization is Flux's, from the path's files, as for
// a content path without a kustomization.yaml; the content path does not
// change.
func TestTheFirstPublicWriteCreatesThePublicPath(t *testing.T) {
	for tool, tc := range map[string]struct {
		args map[string]any
		file string
	}{
		ToolCreateAgent:              {map[string]any{"name": "fresh", "modelConfig": "own", "toolset": []string{"preset:read-only"}}, "agent-manager/fresh.yaml"},
		ToolSetOrganizationConnector: {map[string]any{"name": "gh", "url": "https://mcp.example.com/mcp", "noCredential": true}, "remotemcpserver-gh.yaml"},
	} {
		t.Run(tool, func(t *testing.T) {
			f, fake := publicCommitFixture(t, map[string][]byte{publicKustomization: nil})
			args := map[string]any{"organization": "payments", "public": true, "mode": "commit"}
			maps.Copy(args, tc.args)
			text, isErr := f.call(t, tool, args)
			require.False(t, isErr, text)
			require.Len(t, fake.PullRequests(), 1)
			head := fake.Files(mcRepo, fake.PullRequests()[0].Head)
			requireOnlyThePublicPath(t, fake.Files(mcRepo, "main"), head)
			assert.Contains(t, head, publicPath+"/"+tc.file)
			assert.NotContains(t, head, publicKustomization, "Flux generates the public path's kustomization")
		})
	}
}

// delete_agent of the last public agent in a public path without a
// kustomization.yaml keeps the path with a .gitkeep: without it the merge
// removes the path, and the public Kustomization fails on a path that does
// not exist before it prunes the agent's HelmRelease.
func TestDeletingTheLastPublicAgentKeepsThePublicPath(t *testing.T) {
	base := publicAgentInGit()
	base[publicKustomization] = nil
	f, fake := publicCommitFixture(t, base)
	applyPublicAgent(t, f)

	text, isErr := f.call(t, ToolDeleteAgent, map[string]any{"organization": "payments", "public": true, "name": "sre", "mode": "commit"})
	require.False(t, isErr, text)
	require.Len(t, fake.PullRequests(), 1)
	head := fake.Files(mcRepo, fake.PullRequests()[0].Head)
	requireOnlyThePublicPath(t, fake.Files(mcRepo, "main"), head)
	var left []string
	for p := range head {
		if strings.HasPrefix(p, publicPath+"/") {
			left = append(left, p)
		}
	}
	assert.Equal(t, []string{publicPath + "/.gitkeep"}, left)
}

// A public object and an organization namespace's object of the same name
// are two objects: a write of each opens its own pull request, and neither
// waits for the other's.
func TestAPublicAndAPrivateObjectOfOneNameOpenTwoPullRequests(t *testing.T) {
	f, fake := publicCommitFixture(t, nil)
	for _, public := range []bool{false, true} {
		text, isErr := f.call(t, ToolSetOrganizationConnector, map[string]any{"organization": "payments", "public": public, "mode": "commit", "name": "gh", "url": "https://mcp.example.com/mcp", "noCredential": true})
		require.False(t, isErr, "public %v: %s", public, text)
	}
	require.Len(t, fake.PullRequests(), 2)
	assert.Contains(t, fake.Files(mcRepo, fake.PullRequests()[0].Head), paymentsPath+"/remotemcpserver-gh.yaml")
	assert.Contains(t, fake.Files(mcRepo, fake.PullRequests()[1].Head), publicPath+"/remotemcpserver-gh.yaml")
}

// The public path holds the public namespace's objects, which never read the
// organization namespace's Secrets: a public connector that names a Secret of
// the same name as a private model's does not stop that model's credential
// save in mode commit.
func TestAPublicConsumerDoesNotStopAPrivateCredentialSave(t *testing.T) {
	gh := connector("gh", "tenant-credential-claude", "apiKey")
	gh.SetNamespace("")
	ghFile, err := json.Marshal(gh.Object)
	require.NoError(t, err)
	f, fake := publicCommitFixture(t, map[string][]byte{
		publicKustomization:                     []byte("resources:\n  - remotemcpserver-gh.yaml\n"),
		publicPath + "/remotemcpserver-gh.yaml": ghFile,
	})

	prepared := prepareModelOperation(t, f, map[string]any{"mode": "commit"})
	confirmation := confirmOperation(t, f, prepared.CredentialOperation)
	status, answer, _ := operationHTTP(t, f, http.MethodPost, prepared.CredentialOperation, confirmation.Version, valuesBody(t, prepared, "synthetic-credential"), nil)
	require.Equal(t, http.StatusOK, status, answer)
	require.Len(t, fake.PullRequests(), 1)
	assert.Contains(t, fake.Files(mcRepo, fake.PullRequests()[0].Head), paymentsPath+"/modelconfig-claude.yaml")
}

// The credential form asks the credential route how a write for an object
// lands: in a public namespace, as in the organization namespace, mode commit
// where commit mode is configured and the object is not live yet.
func TestTheCredentialRouteAnswersModeCommitForAPublicObject(t *testing.T) {
	f, _ := publicCommitFixture(t, nil)
	code, body := restOf(t, f)(http.MethodGet, Prefix+"/organizations/payments/credentials/tenant-credential-gh?public=true&kind=RemoteMCPServer&name=gh")
	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, pubNS, body["namespace"])
	assert.Equal(t, agents.ModeCommit, body["mode"])
}
