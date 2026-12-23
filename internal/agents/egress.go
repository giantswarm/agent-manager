package agents

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"sort"
	"strings"

	toolkitk8s "github.com/giantswarm/mcp-toolkit/k8s"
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

// ownEgressPolicyName is the EgressPolicy that carries an Agent's own origins
// on kagent 2: <agent>-egress, the name the agent chart renders and kagent's
// 1.x to 2.0 conversion gives it. Empty on kagent 1, where the origins are
// the Agent's spec.egress.
func ownEgressPolicyName(obj *unstructured.Unstructured) string {
	template, _, _ := unstructured.NestedMap(obj.Object, "spec", "template")
	if !kagent2Template(template) {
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
	for _, d := range EgressPolicyOf(own).Destinations {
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
		out = append(out, EgressPolicyOf(&list.Items[i]))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// egressPoliciesByName maps the site namespace's EgressPolicies by name, for
// the agents' own origins on kagent 2 (ownEgressPolicyName). A caller who may
// not list them, or a cluster that does not serve them, gets an empty map: the
// agents are listed without those origins.
func (s *Service) egressPoliciesByName(ctx context.Context, st *site) (map[string]*unstructured.Unstructured, error) {
	ns := st.ns()
	list, err := st.agent.Resource(s.egressPolicyGVR()).Namespace(ns).List(ctx, metav1.ListOptions{})
	if apierrors.IsForbidden(err) || apierrors.IsNotFound(err) {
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

// EgressPolicyOf reads an EgressPolicy's destinations: each origin with the
// name of the header its credential is sent in and where the value comes
// from (a Secret and key by name, or a credential provider), and its
// overrides alike. The Secret itself is never read.
func EgressPolicyOf(obj *unstructured.Unstructured) EgressPolicy {
	p := EgressPolicy{Name: obj.GetName(), Namespace: obj.GetNamespace(), Destinations: []EgressDestination{}, ETag: toolkitk8s.ETag(obj)}
	raw, _, _ := unstructured.NestedSlice(obj.Object, "spec", "destinations")
	for _, v := range raw {
		d, ok := v.(map[string]any)
		if !ok {
			continue
		}
		dest := EgressDestination{}
		dest.Origin, _ = d["origin"].(string)
		if auth, ok := d["authentication"].(map[string]any); ok {
			dest.CredentialHeader, dest.CredentialSecret, dest.CredentialKey, dest.CredentialProvider = egressCredentialOf(auth)
		}
		overrides, _ := d["overrides"].([]any)
		for _, o := range overrides {
			om, ok := o.(map[string]any)
			if !ok {
				continue
			}
			ov := EgressOverride{}
			ov.PathPrefix, _, _ = unstructured.NestedString(om, "match", "path", "prefix")
			if auth, ok := om["authentication"].(map[string]any); ok {
				ov.CredentialHeader, ov.CredentialSecret, ov.CredentialKey, ov.CredentialProvider = egressCredentialOf(auth)
			}
			dest.Overrides = append(dest.Overrides, ov)
		}
		p.Destinations = append(p.Destinations, dest)
	}
	p.ManagedBy = obj.GetLabels()[ManagedByLabel]
	p.Curated = IsCurated(obj)
	return p
}

// egressCredentialOf reads an EgressPolicy authentication: its header, the
// Secret and key by name (the key only with the Secret's name), and its
// credential provider.
func egressCredentialOf(auth map[string]any) (header, secret, key string, provider *EgressCredentialProvider) {
	header, _ = auth["header"].(string)
	if ref, ok := auth["secretKeyRef"].(map[string]any); ok {
		if secret, _ = ref["name"].(string); secret != "" {
			key, _ = ref["key"].(string)
		}
	}
	if cp, ok := auth["credentialProvider"].(map[string]any); ok {
		provider = &EgressCredentialProvider{}
		provider.Name, _ = cp["name"].(string)
		provider.Path, _ = cp["path"].(string)
	}
	return header, secret, key, provider
}

// IsCurated reports whether obj is what the platform curates: an object
// labelled CuratedLabel "true", or agent-platform-operator's copy
// (OperatorObjectLabel). Neither is agent-manager's to rewrite or delete.
func IsCurated(obj *unstructured.Unstructured) bool {
	if obj == nil {
		return false
	}
	labels := obj.GetLabels()
	_, copied := labels[OperatorObjectLabel]
	return copied || labels[CuratedLabel] == "true"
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

// refuseCuratedOwnEgress refuses values that render the agent name's own
// origins (agent.egress) as the EgressPolicy <name>-egress where a curated
// EgressPolicy of that name exists (IsCurated): the release would take over
// what the platform curates. A policy the caller may not read is left to
// the release.
func (s *Service) refuseCuratedOwnEgress(ctx context.Context, st *site, name string, values map[string]any) error {
	if len(egressFromValues(values)) == 0 {
		return nil
	}
	policy := name + "-egress"
	obj, err := st.agent.Resource(s.egressPolicyGVR()).Namespace(st.ns()).Get(ctx, policy, metav1.GetOptions{})
	if apierrors.IsNotFound(err) || apierrors.IsForbidden(err) {
		return nil
	}
	if err != nil {
		return wrapKube(err, "get egresspolicy "+st.ns()+"/"+policy)
	}
	if !IsCurated(obj) {
		return nil
	}
	return conflictf("egress: agent %s's origins render as the EgressPolicy %s/%s, which the platform curates and agent-manager never rewrites; pick it in egressPolicyRefs instead, or name the agent otherwise", name, st.ns(), policy)
}

// refuseCodingEgressPolicies refuses an egressPolicyRefs entry of an agent on
// a coding Harness that is not a curated EgressPolicy among policies, the
// site namespace's: such an agent reaches its Harness's origins and what the
// platform curates, such as a forge or ChatGPT reached with the Session
// person's own credential, and nothing a tenant writes.
func refuseCodingEgressPolicies(policies []EgressPolicy, harness string, values map[string]any) error {
	refs := egressPolicyRefsFromValues(values)
	var refused []string
	for _, name := range refs {
		if !slices.ContainsFunc(policies, func(p EgressPolicy) bool { return p.Name == name && p.Curated }) {
			refused = append(refused, name)
		}
	}
	if len(refused) == 0 {
		return nil
	}
	return invalidf("egressPolicyRefs %s: an agent on coding Harness %s reaches its Harness's origins, which the platform sets, and the EgressPolicies the platform curates (curated in list_egress_policies) only", strings.Join(refused, ", "), harness)
}

// CuratedEgressOrigins maps each origin a curated policy carries (Curated),
// in its canonical form (canonicalOrigin),
// to the names of those policies, sorted: the origins an agent reaches
// through a platform policy, with the Session person's credential, rather
// than as a raw origin of its own egress.
func CuratedEgressOrigins(policies []EgressPolicy) map[string][]string {
	out := map[string][]string{}
	for _, p := range policies {
		if !p.Curated {
			continue
		}
		for _, d := range p.Destinations {
			origin := canonicalOrigin(d.Origin)
			if origin != "" && !slices.Contains(out[origin], p.Name) {
				out[origin] = append(out[origin], p.Name)
			}
		}
	}
	for origin := range out {
		slices.Sort(out[origin])
	}
	return out
}

// ReferCuratedEgress moves each origin of agentBlock's egress that a
// curated EgressPolicy carries (CuratedEgressOrigins) onto that policy: the
// policy joins egressPolicyRefs and the origin leaves egress, which stays
// stated ([] when none is left). A raw origin reaches its host without a
// credential, the curated policy with the Session person's own. moved are
// the origins taken out, added the policies newly referenced, both in order.
func ReferCuratedEgress(agentBlock map[string]any, curated map[string][]string) (moved, added []string) {
	egress := stringSlice(agentBlock["egress"])
	refs := stringSlice(agentBlock["egressPolicyRefs"])
	kept := make([]string, 0, len(egress))
	for _, origin := range egress {
		policies := curated[canonicalOrigin(origin)]
		if len(policies) == 0 {
			kept = append(kept, origin)
			continue
		}
		moved = append(moved, origin)
		for _, p := range policies {
			if !slices.Contains(refs, p) {
				refs = append(refs, p)
				added = append(added, p)
			}
		}
	}
	if len(moved) == 0 {
		return nil, nil
	}
	agentBlock["egress"] = toAnySlice(kept)
	agentBlock["egressPolicyRefs"] = toAnySlice(refs)
	return moved, added
}

// defaultPorts are the ports an origin leaves out, by scheme.
var defaultPorts = map[string]string{"https": "443", "http": "80"}

// canonicalOrigin is an origin with its scheme and host in lower case and
// without its scheme's default port (RFC 6454, sections 4 and 6.2), the form origins
// are compared in: https://github.com:443 is https://github.com. A string
// that is no origin is returned as it is.
func canonicalOrigin(origin string) string {
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return origin
	}
	host := strings.ToLower(u.Host)
	if port := defaultPorts[u.Scheme]; port != "" {
		host = strings.TrimSuffix(host, ":"+port)
	}
	return u.Scheme + "://" + host
}

// KeylessModelOrigin is the origin of a ModelConfig's provider endpoint, the
// canonicalOrigin of spec.<provider block>.baseUrl, when the model carries no
// credential of its own: no apiKeySecret, actorJwt or tokenPassthrough. Its
// calls then carry a credential only through a curated EgressPolicy that holds
// the origin, the Session person's own (ReferModelEgress). "" for a model with a credential
// or without an absolute baseUrl.
func KeylessModelOrigin(obj *unstructured.Unstructured) string {
	spec, _ := obj.Object["spec"].(map[string]any)
	if secret, _ := spec["apiKeySecret"].(string); secret != "" {
		return ""
	}
	if _, set := spec["actorJwt"]; set {
		return ""
	}
	if passthrough, _ := spec["tokenPassthrough"].(bool); passthrough {
		return ""
	}
	provider, _ := spec["provider"].(string)
	key := ProviderBlockKey(provider)
	if key == "" {
		return ""
	}
	base, _, _ := unstructured.NestedString(spec, key, "baseUrl")
	u, err := url.Parse(base)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return ""
	}
	return canonicalOrigin(u.Scheme + "://" + u.Host)
}

// ReferModelEgress has agentBlock's egressPolicyRefs name the curated
// EgressPolicies that hold origin, the KeylessModelOrigin of the agent's
// model, and drop those that hold only previous, that of the model before
// the write, unless keep names them: the Session person's credential follows
// the model, so an agent moved to a model with a key of its own no longer
// reaches the host with it. added and removed are policy names, in order.
// kagent-dev/kagent#4065 (ModelConfig.spec.tokenExchange) lets the model
// carry that credential itself, which retires this.
func ReferModelEgress(agentBlock map[string]any, curated map[string][]string, origin, previous string, keep []string) (added, removed []string) {
	refs := stringSlice(agentBlock["egressPolicyRefs"])
	want := curated[origin]
	if previous != origin {
		for _, p := range curated[previous] {
			if slices.Contains(want, p) || slices.Contains(keep, p) {
				continue
			}
			if i := slices.Index(refs, p); i >= 0 {
				refs = slices.Delete(refs, i, i+1)
				removed = append(removed, p)
			}
		}
	}
	for _, p := range want {
		if !slices.Contains(refs, p) {
			refs = append(refs, p)
			added = append(added, p)
		}
	}
	if len(added)+len(removed) == 0 {
		return nil, nil
	}
	if len(refs) == 0 {
		delete(agentBlock, "egressPolicyRefs")
	} else {
		agentBlock["egressPolicyRefs"] = toAnySlice(refs)
	}
	return added, removed
}

// referModel has values of an agent on a kagent Harness name the curated
// EgressPolicies that hold the origin of a model without a key of its own
// (ReferModelEgress), and drop those only previous, the origin of the model
// before the write, needed. keep are the policies the caller names in this
// write. A caller who may not list the namespace's EgressPolicies changes no
// reference.
func (s *Service) referModel(ctx context.Context, st *site, values map[string]any, previous string, keep []string) error {
	origin, err := s.keylessModelOrigin(ctx, st, values)
	if err != nil || (origin == "" && previous == "") {
		return err
	}
	policies, err := s.listEgressPolicies(ctx, st)
	if errors.Is(err, ErrForbidden) {
		s.log.InfoContext(ctx, "the model's EgressPolicy is not referenced: the caller may not list egresspolicies", UserAttr(ctx), "namespace", st.ns())
		return nil
	}
	if err != nil {
		return err
	}
	agentBlock, _ := values["agent"].(map[string]any)
	if agentBlock == nil {
		agentBlock = map[string]any{}
		values["agent"] = agentBlock
	}
	ReferModelEgress(agentBlock, CuratedEgressOrigins(policies), origin, previous, keep)
	return nil
}

// keylessModelOrigin is the KeylessModelOrigin of the ModelConfig values
// name (modelConfig.name) in the site's namespace; "" when values name none
// or it is not there.
func (s *Service) keylessModelOrigin(ctx context.Context, st *site, values map[string]any) (string, error) {
	name, _, _ := unstructured.NestedString(values, "modelConfig", "name")
	if name == "" {
		return "", nil
	}
	mc, err := s.getObject(ctx, st.agent, s.modelConfigGVR(), st.ns(), name, "modelconfig")
	if err != nil || mc == nil {
		return "", err
	}
	return KeylessModelOrigin(mc), nil
}
