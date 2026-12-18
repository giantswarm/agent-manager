package agents

import (
	"context"
	"sort"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// egressFromValues reads agent.egress from a release's values.
func egressFromValues(values map[string]any) []string {
	agentBlock, _ := values["agent"].(map[string]any)
	raw, _ := agentBlock["egress"].([]any)
	return stringsOf(raw)
}

// agentTemplate is an Agent object's template: spec.template.inline on
// kagent 2, spec.template on kagent 1.
func agentTemplate(obj *unstructured.Unstructured) map[string]any {
	if inline, ok, _ := unstructured.NestedMap(obj.Object, "spec", "template", "inline"); ok {
		return inline
	}
	template, _, _ := unstructured.NestedMap(obj.Object, "spec", "template")
	return template
}

// ownEgressPolicyName is the EgressPolicy that carries an Agent's own origins
// on kagent 2: <agent>-egress, the name the agent chart renders and kagent's
// 1.x to 2.0 conversion gives it. Empty on kagent 1, where the origins are
// the Agent's spec.egress.
func ownEgressPolicyName(obj *unstructured.Unstructured) string {
	if _, ok, _ := unstructured.NestedFieldNoCopy(obj.Object, "spec", "template", "inline"); !ok {
		return ""
	}
	return obj.GetName() + "-egress"
}

// egressFromObject reads an Agent object's own origins: spec.egress on
// kagent 1, the destinations of own (the EgressPolicy ownEgressPolicyName
// names, nil when there is none) on kagent 2.
func egressFromObject(obj, own *unstructured.Unstructured) []string {
	if ownEgressPolicyName(obj) == "" {
		raw, _, _ := unstructured.NestedSlice(obj.Object, "spec", "egress")
		return stringsOf(raw)
	}
	if own == nil {
		return nil
	}
	var out []string
	for _, d := range egressPolicyOf(own).Destinations {
		out = append(out, d.Origin)
	}
	return out
}

// egressPolicyRefsFromValues reads agent.egressPolicyRefs from a release's
// values.
func egressPolicyRefsFromValues(values map[string]any) []string {
	agentBlock, _ := values["agent"].(map[string]any)
	raw, _ := agentBlock["egressPolicyRefs"].([]any)
	return stringsOf(raw)
}

// egressPolicyRefsFromObject reads the names of spec.egressPolicyRefs from an
// Agent object, without the policy that carries its own origins on kagent 2
// (ownEgressPolicyName): those are the agent's egress.
func egressPolicyRefsFromObject(obj *unstructured.Unstructured) []string {
	raw, _, _ := unstructured.NestedSlice(obj.Object, "spec", "egressPolicyRefs")
	own := ownEgressPolicyName(obj)
	var out []string
	for _, v := range raw {
		if ref, ok := v.(map[string]any); ok {
			if name, ok := ref["name"].(string); ok && name != own {
				out = append(out, name)
			}
		}
	}
	return out
}

func stringsOf(raw []any) []string {
	if len(raw) == 0 {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, v := range raw {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// ---- egress policies ----------------------------------------------------------

func (s *Service) egressPolicyGVR() schema.GroupVersionResource {
	return s.kagentGVR("egresspolicies")
}

// ListEgressPolicies lists the kagent EgressPolicies of a namespace as the
// caller, on the target cluster when one is named: the names an agent's
// egressPolicyRefs may pick, with each policy's origins.
func (s *Service) ListEgressPolicies(ctx context.Context, loc Location) ([]EgressPolicy, error) {
	st, err := s.site(ctx, loc)
	if err != nil {
		return nil, err
	}
	return s.listEgressPolicies(ctx, st)
}

func (s *Service) listEgressPolicies(ctx context.Context, st *site) ([]EgressPolicy, error) {
	ns := st.ns()
	list, err := st.agent.Resource(s.egressPolicyGVR()).Namespace(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, wrapKube(err, "list egresspolicies in "+ns)
	}
	out := make([]EgressPolicy, 0, len(list.Items))
	for i := range list.Items {
		out = append(out, egressPolicyOf(&list.Items[i]))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// egressPoliciesByName maps the site namespace's EgressPolicies by name, for
// the agents' own origins on kagent 2 (ownEgressPolicyName). A caller who may
// not list them gets an empty map: the agents are listed without those
// origins.
func (s *Service) egressPoliciesByName(ctx context.Context, st *site) (map[string]*unstructured.Unstructured, error) {
	ns := st.ns()
	list, err := st.agent.Resource(s.egressPolicyGVR()).Namespace(ns).List(ctx, metav1.ListOptions{})
	if apierrors.IsForbidden(err) {
		return map[string]*unstructured.Unstructured{}, nil
	}
	if err != nil {
		return nil, wrapKube(err, "list egresspolicies in "+ns)
	}
	out := make(map[string]*unstructured.Unstructured, len(list.Items))
	for i := range list.Items {
		out[list.Items[i].GetName()] = &list.Items[i]
	}
	return out, nil
}

// getOwnEgressPolicy reads the EgressPolicy of an Agent object's own origins
// on kagent 2 (ownEgressPolicyName); nil on kagent 1, when it does not exist
// or when the caller may not read it.
func (s *Service) getOwnEgressPolicy(ctx context.Context, st *site, obj *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	name := ownEgressPolicyName(obj)
	if name == "" {
		return nil, nil
	}
	policy, err := st.agent.Resource(s.egressPolicyGVR()).Namespace(st.ns()).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) || apierrors.IsForbidden(err) {
		return nil, nil
	}
	if err != nil {
		return nil, wrapKube(err, "get egresspolicy "+st.ns()+"/"+name)
	}
	return policy, nil
}

// egressPolicyOf reads an EgressPolicy's destinations: each origin with the
// name of the header its credential is sent in and the Secret and key it
// comes from, by name. The Secret itself is never read.
func egressPolicyOf(obj *unstructured.Unstructured) EgressPolicy {
	p := EgressPolicy{Name: obj.GetName(), Namespace: obj.GetNamespace(), Destinations: []EgressDestination{}}
	raw, _, _ := unstructured.NestedSlice(obj.Object, "spec", "destinations")
	for _, v := range raw {
		d, ok := v.(map[string]any)
		if !ok {
			continue
		}
		dest := EgressDestination{}
		dest.Origin, _ = d["origin"].(string)
		if auth, ok := d["authentication"].(map[string]any); ok {
			dest.CredentialHeader, _ = auth["header"].(string)
			if ref, ok := auth["secretKeyRef"].(map[string]any); ok {
				if dest.CredentialSecret, _ = ref["name"].(string); dest.CredentialSecret != "" {
					dest.CredentialKey, _ = ref["key"].(string)
				}
			}
		}
		p.Destinations = append(p.Destinations, dest)
	}
	p.ManagedBy = obj.GetLabels()[ManagedByLabel]
	return p
}

// requireEgressPolicies fails, naming each entry, when a name has no
// EgressPolicy in the site's namespace as the caller reads it. The CRD's own
// limits (count, uniqueness, empty names) are the dry-run's answer.
func (s *Service) requireEgressPolicies(ctx context.Context, st *site, names []string) error {
	if len(names) == 0 {
		return nil
	}
	policies, err := s.listEgressPolicies(ctx, st)
	if err != nil {
		return err
	}
	known := make(map[string]bool, len(policies))
	valid := make([]string, 0, len(policies))
	for _, p := range policies {
		known[p.Name] = true
		valid = append(valid, p.Name)
	}
	var missing []string
	for _, name := range names {
		if name != "" && !known[name] {
			missing = append(missing, name)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	ns := st.ns()
	quoted := make([]string, len(missing))
	for i, m := range missing {
		quoted[i] = `"` + m + `"`
	}
	what := "egressPolicyRefs: EgressPolicy " + strings.Join(quoted, ", ")
	if len(valid) == 0 {
		return invalidf("%s does not exist in namespace %s (no EgressPolicies there; a tenant admin writes them; list_egress_policies)", what, ns)
	}
	return invalidf("%s does not exist in namespace %s; valid: %s", what, ns, strings.Join(valid, ", "))
}

// refuseCodingEgressPolicies refuses egressPolicyRefs on an agent of a coding
// Harness: such an agent reaches its Harness's platform-set origins only.
func refuseCodingEgressPolicies(harness string, values map[string]any) error {
	refs := egressPolicyRefsFromValues(values)
	if len(refs) == 0 {
		return nil
	}
	return invalidf("egressPolicyRefs %s: an agent on coding Harness %s reaches its Harness's origins only, which the platform sets; it picks no EgressPolicy", strings.Join(refs, ", "), harness)
}
