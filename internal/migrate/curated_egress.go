package migrate

import (
	"context"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/giantswarm/agent-manager/internal/agents"
)

// curatedEgress is agents.CuratedEgressOrigins of the EgressPolicies of ns.
// Nil when the cluster does not serve EgressPolicies.
func (r *Runner) curatedEgress(ctx context.Context, ns string) (map[string][]string, error) {
	gvr := schema.GroupVersionResource{Group: agents.KagentAPIGroup, Version: r.hop.rendered.Version, Resource: "egresspolicies"}
	list, served, err := listServed(ctx, r.client.Dynamic(), gvr, ns)
	if err != nil || !served {
		return nil, err
	}
	policies := make([]agents.EgressPolicy, 0, len(list))
	for _, obj := range list {
		policies = append(policies, agents.EgressPolicyOf(obj))
	}
	return agents.CuratedEgressOrigins(policies), nil
}

// referCuratedEgress is agents.ReferCuratedEgress on the release's agent
// block, recorded in ch.
func referCuratedEgress(values map[string]any, curated map[string][]string, ch *ValueChanges) {
	agentBlock, _ := values["agent"].(map[string]any)
	if len(curated) == 0 || agentBlock == nil {
		return
	}
	moved, added := agents.ReferCuratedEgress(agentBlock, curated)
	for _, p := range added {
		ch.Set = append(ch.Set, "agent.egressPolicyRefs+="+p+" (curated)")
	}
	for _, origin := range moved {
		ch.Removed = append(ch.Removed, "agent.egress "+origin+" (reached through a curated EgressPolicy)")
	}
}

// keylessModelOrigins is agents.KeylessModelOrigin of each ModelConfig of ns
// that has one, by name. Nil when the cluster does not serve ModelConfigs.
func (r *Runner) keylessModelOrigins(ctx context.Context, ns string) (map[string]string, error) {
	gvr := schema.GroupVersionResource{Group: agents.KagentAPIGroup, Version: r.hop.rendered.Version, Resource: "modelconfigs"}
	list, served, err := listServed(ctx, r.client.Dynamic(), gvr, ns)
	if err != nil || !served {
		return nil, err
	}
	origins := map[string]string{}
	for _, obj := range list {
		if origin := agents.KeylessModelOrigin(obj); origin != "" {
			origins[obj.GetName()] = origin
		}
	}
	return origins, nil
}

// referModelEgress is agents.ReferModelEgress on the release's agent block
// for the model its values name, recorded in ch. References are only added:
// migrate never changes an agent's model.
func referModelEgress(values map[string]any, curated map[string][]string, modelOrigins map[string]string, ch *ValueChanges) {
	agentBlock, _ := values["agent"].(map[string]any)
	model, _, _ := unstructured.NestedString(values, "modelConfig", "name")
	origin := modelOrigins[model]
	if origin == "" || agentBlock == nil {
		return
	}
	added, _ := agents.ReferModelEgress(agentBlock, curated, origin, origin, nil)
	for _, p := range added {
		ch.Set = append(ch.Set, "agent.egressPolicyRefs+="+p+" (ModelConfig "+model+")")
	}
}
