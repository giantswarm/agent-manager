package agents

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admission "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-api/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// This probe compares the fixture shapes, not a production policy. Time and
// trusted observations are fixed so an expired fixture remains reproducible.
func TestEnvtestSourceAdmissionParameter(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("run via make test-envtest")
	}
	env := &envtest.Environment{CRDDirectoryPaths: []string{"testdata/crds"}, CRDs: []*apiextensionsv1.CustomResourceDefinition{openCRD(hrGVR, "HelmRelease")}}
	cfg, err := env.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, env.Stop()) })
	ctx := t.Context()
	client, err := kubernetes.NewForConfig(cfg)
	require.NoError(t, err)
	dyn, err := dynamic.NewForConfig(cfg)
	require.NoError(t, err)
	fixture := func(name string) *corev1.ConfigMap {
		b, err := os.ReadFile("../sourceevidence/testdata/parameter-" + name + ".json") //nolint:gosec // fixed fixture paths
		require.NoError(t, err)
		var cm corev1.ConfigMap
		require.NoError(t, json.Unmarshal(b, &cm))
		return &cm
	}
	proposal := fixture("proposed")
	for _, ns := range []string{"org-pay", proposal.Namespace} {
		_, err = client.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}, metav1.CreateOptions{})
		require.NoError(t, err)
	}
	params := client.CoreV1().ConfigMaps(proposal.Namespace)
	policies := client.AdmissionregistrationV1()
	policy := sourceContractPolicy()
	_, err = policies.ValidatingAdmissionPolicies().Create(ctx, policy, metav1.CreateOptions{})
	require.NoError(t, err)
	deny := admission.DenyAction
	_, err = policies.ValidatingAdmissionPolicyBindings().Create(ctx, &admission.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{Name: policy.Name},
		Spec: admission.ValidatingAdmissionPolicyBindingSpec{PolicyName: policy.Name, ValidationActions: []admission.ValidationAction{admission.Deny},
			ParamRef: &admission.ParamRef{Name: proposal.Name, Namespace: proposal.Namespace, ParameterNotFoundAction: &deny}},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	release, agent := sourceCandidates(t)
	admit := func(obj *unstructured.Unstructured) error {
		gvr := hrGVR
		if obj.GetKind() == "Agent" {
			gvr = agentGVR
		}
		_, err := dyn.Resource(gvr).Namespace("org-pay").Create(ctx, obj, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
		return err
	}
	// Wait for the binding and parameter informers, checking the reason so
	// an unrelated schema failure cannot count as denial.
	wait := func(obj *unstructured.Unstructured, reason string) {
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			err := admit(obj)
			if reason == "" {
				require.NoError(c, err)
			} else {
				require.ErrorContains(c, err, reason)
			}
		}, 10*time.Second, 100*time.Millisecond)
	}
	wait(release, "no params")
	current, err := params.Create(ctx, proposal, metav1.CreateOptions{})
	require.NoError(t, err)
	replace := func(next *corev1.ConfigMap) {
		next.ResourceVersion = current.ResourceVersion
		current, err = params.Update(ctx, next, metav1.UpdateOptions{})
		require.NoError(t, err)
	}
	wait(release, "")
	require.ErrorContains(t, admit(agent), policy.Name)
	wrong := release.DeepCopy()
	wrong.SetName("other")
	require.ErrorContains(t, admit(wrong), "source mismatch")
	checkIDs := func(candidate *unstructured.Unstructured, cm *corev1.ConfigMap, key string) {
		for _, id := range []string{"", "sha256:" + strings.Repeat("c", 64)} {
			bad := cm.DeepCopy()
			if id == "" {
				delete(bad.Data, key)
			} else {
				bad.Data[key] = id
			}
			replace(bad)
			wait(candidate, policy.Name)
			replace(cm.DeepCopy())
			wait(candidate, "")
		}
	}
	checkIDs(release, proposal, "proposed.id")
	expired := proposal.DeepCopy()
	expired.Data["proposed.expiresAt"] = "2026-12-01T10:30:00Z"
	replace(expired)
	wait(release, "source mismatch")
	active := fixture("active")
	replace(active.DeepCopy())
	wait(agent, "")
	checkIDs(agent, active, "active.id")
	require.ErrorContains(t, admit(release), policy.Name)
	wrong = agent.DeepCopy()
	spec := wrong.Object["spec"].(map[string]any)["template"].(map[string]any)["inline"].(map[string]any)
	spec["plugins"].([]any)[0].(map[string]any)["skills"] = []any{"other"}
	require.ErrorContains(t, admit(wrong), "source mismatch")
	for _, key := range []string{"organizationUID", "active.releaseUID", "active.appliedRevision", "active.credentialUID", "active.skill.0.commit", "active.state", "active.publication", "active.plugin.1.versionId"} {
		bad := active.DeepCopy()
		bad.Data[key] = "unknown"
		replace(bad)
		wait(agent, "source mismatch")
		replace(active.DeepCopy())
		wait(agent, "")
	}
	missing := active.DeepCopy()
	delete(missing.Data, "active.publication")
	replace(missing)
	wait(agent, policy.Name)
}

func sourceCandidates(t *testing.T) (*unstructured.Unstructured, *unstructured.Unstructured) {
	t.Helper()
	agent, err := manifestObject(`apiVersion: api.kagent.dev/v1alpha3
kind: Agent
metadata:
  namespace: org-pay
  name: sre
  labels:
    helm.toolkit.fluxcd.io/name: sre-release
spec:
  harnessRef: {name: claude}
  template:
    inline:
      modelConfig: {name: default-model-config}
      systemPrompt: Be brief.
      skills:
      - name: runbooks
        source:
          path: runbooks
          git:
            url: https://github.com/example/shared-skills
            commit: "1111111111111111111111111111111111111111"
            credentialRef: {name: agent-platform-shared-skills-token, key: token}
      - name: kubectl
        source:
          path: skills/kubectl
          oci: ghcr.io/example/kubectl@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb
      plugins:
      - skills: [triage]
        source:
          path: bundles/sre
          git:
            url: https://github.com/example/shared-skills
            commit: "2222222222222222222222222222222222222222"
            credentialRef: {name: agent-platform-shared-skills-token, key: token}
      - skills: [oncall]
        source:
          bucket:
            s3: {endpoint: https://s3.example.com, bucket: plugins, key: sre.tar.gz, versionId: v1}
`)
	require.NoError(t, err)
	extra, _, _ := unstructured.NestedMap(agent.Object, "spec", "template", "inline")
	extra["skills"] = append(extra["skills"].([]any), map[string]any{"name": "pending", "source": map[string]any{"git": map[string]any{"url": "https://github.com/example/proposed-skills", "commit": strings.Repeat("1", 40)}}})
	hr := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "helm.toolkit.fluxcd.io/v2", "kind": "HelmRelease",
		"metadata": map[string]any{"name": "sre-release", "namespace": "org-pay"},
		"spec":     map[string]any{"values": map[string]any{"agent": map[string]any{"name": "sre"}, "extraAgentSpec": extra}},
	}}
	return hr, agent
}

func sourceContractPolicy() *admission.ValidatingAdmissionPolicy {
	rule := func(group, version, resource string) admission.NamedRuleWithOperations {
		return admission.NamedRuleWithOperations{RuleWithOperations: admission.RuleWithOperations{Operations: []admission.OperationType{admission.Create}, Rule: admission.Rule{APIGroups: []string{group}, APIVersions: []string{version}, Resources: []string{resource}}}}
	}
	return &admission.ValidatingAdmissionPolicy{ObjectMeta: metav1.ObjectMeta{Name: "source-contract"}, Spec: admission.ValidatingAdmissionPolicySpec{
		ParamKind:        &admission.ParamKind{APIVersion: "v1", Kind: "ConfigMap"},
		MatchConstraints: &admission.MatchResources{ResourceRules: []admission.NamedRuleWithOperations{rule(hrGVR.Group, hrGVR.Version, hrGVR.Resource), rule(agentGVR.Group, agentGVR.Version, agentGVR.Resource)}},
		Variables: []admission.Variable{
			{Name: "p", Expression: "params.data"},
			{Name: "hr", Expression: "request.kind.kind == 'HelmRelease'"},
			{Name: "prefix", Expression: "variables.hr ? 'proposed.' : 'active.'"},
			{Name: "template", Expression: "variables.hr ? object.spec.values.extraAgentSpec : object.spec.template.inline"},
			{Name: "skills", Expression: "variables.template.skills"},
			{Name: "plugins", Expression: "variables.template.plugins"},
		},
		Validations: []admission.Validation{{Message: "source mismatch", Expression: `
 variables.p.version == 'evidence.agent-manager.giantswarm.io/v2' &&
 variables.p.organizationUID == '6f0c1d2e-0000-4000-8000-000000000001' &&
 variables.p.namespace == request.namespace &&
 variables.p[variables.prefix+'releaseNamespace'] == request.namespace &&
 (variables.hr ?
   (object.metadata.name == variables.p['proposed.release'] &&
    object.spec.values.agent.name == variables.p.agent &&
    variables.p['proposed.id'] == 'sha256:bd0e23129486111dfecc24f6baa4426afeb574b474ca33b48953d290fb880e6d' &&
    variables.p['proposed.state'] == 'validated' &&
    timestamp(variables.p['proposed.validatedAt']) <= timestamp('2026-12-01T10:30:00Z') &&
    timestamp('2026-12-01T10:30:00Z') < timestamp(variables.p['proposed.expiresAt']) &&
    variables.skills[2].source.git.url == variables.p['proposed.skill.2.repository'] &&
    variables.skills[2].source.git.commit == variables.p['proposed.skill.2.commit'] &&
    !has(variables.skills[2].source.git.credentialRef)) :
   (object.metadata.name == variables.p.agent &&
    object.metadata.labels['helm.toolkit.fluxcd.io/name'] == variables.p['active.release'] &&
    variables.p['active.id'] == 'sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa' &&
    variables.p['active.state'] == 'active' && variables.p['active.publication'] == 'published' &&
    variables.p['active.releaseUID'] == 'release-uid' &&
    variables.p['active.releaseGeneration'] == '4' &&
    variables.p['active.agentUID'] == 'agent-uid' && variables.p['active.agentGeneration'] == '2' &&
    variables.p['active.credentialUID'] == 'secret-uid' && variables.p['active.credentialVersion'] == '987' &&
    variables.p['active.mode'] == 'commit' &&
    variables.p['active.contentRepository'] == 'https://github.com/example/content' &&
    variables.p['active.contentPath'] == 'org-pay/agent-manager/sre-release.yaml' &&
    variables.p['active.appliedRevision'] == '2222222222222222222222222222222222222222' &&
    variables.p['active.credentialRef'] == variables.skills[0].source.git.credentialRef.name)) &&
 string(size(variables.skills)) == variables.p[variables.prefix+'skills'] &&
 string(size(variables.plugins)) == variables.p[variables.prefix+'plugins'] &&
 variables.skills[0].name == variables.p[variables.prefix+'skill.0.name'] &&
 variables.skills[0].source.path == variables.p[variables.prefix+'skill.0.path'] &&
 variables.skills[0].source.git.commit == variables.p[variables.prefix+'skill.0.commit'] &&
 variables.skills[0].source.git.url == variables.p[variables.prefix+'skill.0.repository'] &&
 variables.skills[0].source.git.credentialRef.name == variables.p[variables.prefix+'skill.0.credentialRef'] &&
 variables.skills[0].source.git.credentialRef.key == variables.p[variables.prefix+'skill.0.credentialKey'] &&
 variables.skills[1].source.oci == variables.p[variables.prefix+'skill.1.oci'] &&
 variables.plugins[0].skills == [variables.p[variables.prefix+'plugin.0.skill.0']] &&
 variables.plugins[0].source.git.commit == variables.p[variables.prefix+'plugin.0.commit'] &&
 variables.plugins[1].source.bucket.s3.versionId == variables.p[variables.prefix+'plugin.1.versionId']
 `}},
	}}
}
