package migrate

import (
	"context"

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
