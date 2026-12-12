package agents

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"

	"github.com/giantswarm/agent-manager/internal/approvalgrants"
	"github.com/giantswarm/agent-manager/internal/kagent"
	"github.com/giantswarm/agent-manager/internal/muster"
)

// ToolApprovalHeader is the static header the agent chart renders on the
// agent's RemoteMCPServer with the entries' settings and the default, which
// muster applies to calls of the agent that no Session binding carries
// settings for (contract-slice-3, review fix round, item 7).
const ToolApprovalHeader = "X-Muster-Tool-Approval"

// MusterApprovalVersionHint names the muster a binding with approval
// settings needs.
const MusterApprovalVersionHint = "a muster with tool approval per agent"

// boundApproval is what a Session's binding carries of its agent's approval
// settings.
type boundApproval struct {
	agent   approvalgrants.Agent
	binding *muster.Approval
	// displayName is the agent's display name annotation, "" when it has none
	// or no reader could read the Agent (the prompt then names the agent
	// technically).
	displayName string
	// release is the HelmRelease the settings were read from, by the first
	// reader that may; nil for a platform agent's.
	release *unstructured.Unstructured
}

// hasSettings reports whether the binding carries anything muster must
// enforce: an entry's setting, a default or a grant mark.
func (b *boundApproval) hasSettings() bool {
	return b != nil && b.binding != nil && (len(b.binding.Entries) > 0 || b.binding.Default != "" || len(b.binding.Grants) > 0)
}

// MusterApprovalBinderRole is the Role in muster's namespace that lets
// agent-manager's ServiceAccount send approval settings with a binding.
const MusterApprovalBinderRole = "muster-approval-binder"

func approvalUnavailablef(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrApprovalUnavailable, fmt.Sprintf(format, args...))
}

// sendsApproval reports whether binds carry agent-manager's sender token, so
// that muster takes approval settings from them.
func (s *Service) sendsApproval() bool {
	sender, ok := s.cfg.Bindings.(ApprovalSender)
	return ok && sender.SendsApproval()
}

// sessionApproval reads the agent's approval settings and live grants for a
// Session binding and returns the toolset to bind with them. Settings that
// cannot be bound refuse the start (fail closed): agent-
// manager sending none (tool approval off), settings that may come from
// spec.valuesFrom (which agent-manager does not read), or a HelmRelease-
// managed agent whose release is gone or unreadable (agentRelease resolves
// the release that renders the agent, wherever it lives). With settings, the toolset bound is
// the release's own list, not the live Agent and RemoteMCPServer: an
// edit of those objects never widens what a grant covers. From agent chart
// 4.0 that list carries the platform's tools the chart composes in
// (composePlatformTools), so a Session binds what the release renders. An agent without
// a release (a bare Agent) carries none.
func (s *Service) sessionApproval(ctx context.Context, ref kagent.Ref, liveToolset []string) ([]string, *boundApproval, error) {
	sends := s.sendsApproval()
	reader := s.cfg.ApprovalReader
	if reader == nil {
		client, err := s.kube.Client(ctx)
		if err != nil {
			return nil, nil, err
		}
		reader = client
	}
	// Each object is read by the first reader that may (readFirst); the
	// start is refused only when neither can. agent-manager's ServiceAccount
	// gets HelmReleases where it is granted to: the namespaces its chart
	// configures and, with tool approval on, an organization namespace
	// where agent-platform-operator binds it (get on HelmReleases only).
	// It may not read every Agent or RemoteMCPServer (with downstream OAuth
	// it holds no such right, and none in an organization namespace); the
	// person starting the Session usually may.
	readers := []dynamic.Interface{reader.Dynamic()}
	if s.cfg.ApprovalReader != nil {
		if caller, callerErr := s.kube.Client(ctx); callerErr == nil {
			readers = append(readers, caller.Dynamic())
		}
	}
	if p, ok := s.platformAgent(ref); ok {
		return s.platformAgentApproval(ctx, readers, ref, p, sends, liveToolset)
	}
	hr, err := s.agentRelease(ctx, readers, ref)
	var unreadable *releaseUnreadableError
	switch {
	case errors.As(err, &unreadable) && !sends:
		s.log.WarnContext(ctx, "the agent's renderer may not be read; the session starts without checking for tool approval settings", UserAttr(ctx), "agent", ref.Tenant(), "object", unreadable.what)
		return liveToolset, nil, nil
	case errors.As(err, &unreadable):
		return nil, nil, forbiddenf("%s, which says where agent %s's tool approval settings are, may be read neither by agent-manager's ServiceAccount nor by you (get %s); a session without them would drop the agent's Ask and Block", unreadable.what, ref.Tenant(), unreadable.resource)
	case err != nil:
		return nil, nil, err
	case hr == nil:
		return liveToolset, nil, nil
	}
	values, _, _ := unstructured.NestedMap(hr.Object, "spec", "values")
	list, def := toolListFromValues(values)
	inline := list.HasSettings() || def != ""
	if from, _, _ := unstructured.NestedSlice(hr.Object, "spec", "valuesFrom"); len(from) > 0 {
		// Without inline settings, only the header the chart renders shows
		// settings that the values agent-manager does not read may bring.
		header := ""
		if !inline {
			if header, err = s.renderedApprovalHeader(ctx, readers, ref); err != nil {
				return nil, nil, err
			}
		}
		if inline || header != "" {
			return nil, nil, approvalUnavailablef("agent %s takes values from spec.valuesFrom and carries tool approval settings: agent-manager binds settings only from the release's inline values, so a session would run without some of them; move the tool list into spec.values", ref.Tenant())
		}
	}
	if !sends {
		if inline {
			return nil, nil, approvalUnavailablef("agent %s carries tool approval settings (tools entries with Allow/Ask/Block, default), and this installation does not bind them to sessions (agent-manager's muster.toolApproval is off): a session would run without the agent's Ask and Block", ref.Tenant())
		}
		return liveToolset, nil, nil
	}
	toolset := liveToolset
	if inline && list != nil {
		// The release's own list, as its chart renders it: from agent chart
		// 4.0 with the platform's tools composed in (never with a setting).
		declared := list.Selectors()
		toolset = composePlatformTools(declared, releaseChartVersion(hr))
		// The chart refuses such a list, but a release it failed to upgrade
		// still carries it: never bind what muster would reject.
		if err := checkInlineLimits(toolset, len(toolset) > len(declared)); err != nil {
			return nil, nil, err
		}
	}
	agent := approvalgrants.Agent{UID: string(hr.GetUID()), Namespace: ref.Namespace, Name: ref.Name}
	if def == "" && requireApprovalBinds(values) {
		// kagent's flag (agent chart 2.x) pauses the agent before every call
		// through muster; the binding asks too, so a Session running when the
		// 3.0 upgrade drops the flag keeps asking: muster ignores the agent's
		// X-Muster-Tool-Approval header for a binding with settings.
		def = SettingAsk
	}
	out := &boundApproval{agent: agent, binding: &muster.Approval{Default: def}, displayName: s.agentDisplayName(ctx, readers, ref), release: hr}
	for _, e := range list {
		if e.Setting != "" && slices.Contains(toolset, e.Selector) {
			out.binding.Entries = append(out.binding.Entries, muster.ApprovalEntry{Entry: e.Selector, Setting: e.Setting})
		}
	}
	grants, err := s.liveGrants(ctx, "start_session", agent, hr.GetGeneration())
	if err != nil {
		return nil, nil, err
	}
	allow := allowEntries(list, def)
	for _, g := range grants {
		if allow[g.Entry] && (g.Entry == DefaultEntry || slices.Contains(toolset, g.Entry)) {
			out.binding.Grants = append(out.binding.Grants, muster.Grant{Entry: g.Entry, Server: g.Server, UID: g.ConnectorUID, Tools: g.Tools})
		}
	}
	return toolset, out, nil
}

// agentDisplayName reads the agent's display name annotation for the binding.
// Best effort: an Agent no reader may get, or without the annotation, binds
// none and muster names the agent by namespace/name.
func (s *Service) agentDisplayName(ctx context.Context, readers []dynamic.Interface, ref kagent.Ref) string {
	obj, _, err := readFirst(ctx, readers, s.agentGVR(), ref.Namespace, ref.Name, fmt.Sprintf("Agent %s/%s", ref.Namespace, ref.Name), "agents")
	if err != nil || obj == nil {
		return ""
	}
	return boundDisplayName(obj.GetAnnotations()[DisplayNameAnnotation])
}

// maxBoundDisplayName caps the display name a binding carries (runes); muster
// caps it again.
const maxBoundDisplayName = 80

// boundDisplayName trims a display name and cuts it to maxBoundDisplayName runes.
func boundDisplayName(name string) string {
	name = strings.TrimSpace(name)
	if r := []rune(name); len(r) > maxBoundDisplayName {
		name = string(r[:maxBoundDisplayName])
	}
	return name
}

// releaseUnreadableError is an object agentRelease needed that none of its
// readers may get.
type releaseUnreadableError struct {
	what     string
	resource string
	err      error
}

func (e *releaseUnreadableError) Error() string { return e.what + ": " + e.err.Error() }
func (e *releaseUnreadableError) Unwrap() error { return e.err }

// agentRelease resolves the HelmRelease that renders the agent, where its
// tool approval settings are: the one its Agent's Flux provenance labels
// name (HelmReleaseNameLabel, HelmReleaseNamespaceLabel), else the one named
// after the agent in its namespace (agent-manager's own releases). The
// release need not carry the agent's name or namespace: the platform's
// default agent is rendered by a release in the platform's namespace that
// targets the kagent namespace. A release the labels name must render this
// very Agent (renderedAgent), so a label never borrows another agent's
// settings or grants; one that is gone or renders another refuses the start
// (ErrApprovalUnavailable). nil, nil: no release renders the agent (a bare
// Agent). Each object is read by the first reader that may.
func (s *Service) agentRelease(ctx context.Context, readers []dynamic.Interface, ref kagent.Ref) (*unstructured.Unstructured, error) {
	agent := fmt.Sprintf("Agent %s/%s", ref.Namespace, ref.Name)
	obj, _, err := readFirst(ctx, readers, s.agentGVR(), ref.Namespace, ref.Name, agent, "agents")
	if err != nil && !apierrors.IsNotFound(err) {
		return nil, err
	}
	hrNs, hrName, named := ref.Namespace, ref.Name, false
	labelName, labelNs := "", ""
	if obj != nil {
		labelName, labelNs = ownerOf(obj)
		if labelName != "" {
			hrNs, hrName, named = orDefault(labelNs, ref.Namespace), labelName, true
		}
	}
	if err := s.acceptRelease(ref, obj != nil, labelName, hrNs); err != nil {
		return nil, err
	}
	if pr, ok := s.platformRelease(ref); ok {
		hrNs, hrName, named = pr.Namespace, pr.Name, true
	}
	hr, dyn, err := readFirst(ctx, readers, s.helmReleaseGVR(), hrNs, hrName, fmt.Sprintf("HelmRelease %s/%s", hrNs, hrName), "helmreleases")
	switch {
	case apierrors.IsNotFound(err) && named:
		return nil, approvalUnavailablef("agent %s is rendered by HelmRelease %s/%s (its %s and %s labels), which cannot be found, so its tool approval settings are unknown; a session without them would drop the agent's Ask and Block", ref.Tenant(), hrNs, hrName, HelmReleaseNamespaceLabel, HelmReleaseNameLabel)
	case apierrors.IsNotFound(err):
		return nil, nil
	case err != nil:
		return nil, err
	}
	if named {
		if secret, ns, name := renderedAgent(hr); secret != "" || ns != ref.Namespace || name != ref.Name {
			where := ns + "/" + name
			if secret != "" {
				where += " on the cluster of kubeconfig Secret " + secret
			}
			return nil, approvalUnavailablef("agent %s names HelmRelease %s/%s as its renderer, which renders the Agent %s instead, so the agent's tool approval settings are unknown; a session without them would drop the agent's Ask and Block", ref.Tenant(), hrNs, hrName, where)
		}
		if s.viaReleaseNamespace(ref, hrNs, hrName) {
			if err := s.soleRenderer(ctx, dyn, ref, hrNs, hrName); err != nil {
				return nil, err
			}
		}
	}
	return hr, nil
}

// viaReleaseNamespace says whether the release hrNs/hrName is accepted only
// because its namespace is a trusted release namespace: neither the
// agent's platform release nor the one agent-manager creates for it.
func (s *Service) viaReleaseNamespace(ref kagent.Ref, hrNs, hrName string) bool {
	if _, ok := s.platformRelease(ref); ok {
		return false
	}
	return slices.Contains(s.cfg.ReleaseNamespaces, hrNs) && (hrNs != ref.Namespace || hrName != ref.Name)
}

// soleRenderer refuses a release of a trusted release namespace that is not
// the only one there rendering the Agent: the Agent's labels, which its
// editors may change, would otherwise choose between them (a stale or
// suspended release with weaker settings). Listed with the reader that read
// the release.
func (s *Service) soleRenderer(ctx context.Context, dyn dynamic.Interface, ref kagent.Ref, hrNs, hrName string) error {
	list, err := dyn.Resource(s.helmReleaseGVR()).Namespace(hrNs).List(ctx, metav1.ListOptions{})
	if err != nil {
		if apierrors.IsForbidden(err) {
			return forbiddenf("the HelmReleases of %s, the trusted release namespace whose release %s renders agent %s, may not be listed, so another release there could render it too (list helmreleases); a session without knowing would drop the agent's Ask and Block", hrNs, hrName, ref.Tenant())
		}
		return wrapKube(err, "list HelmReleases in "+hrNs)
	}
	for i := range list.Items {
		other := &list.Items[i]
		if other.GetName() == hrName {
			continue
		}
		if secret, ns, name := renderedAgent(other); secret == "" && ns == ref.Namespace && name == ref.Name {
			return approvalUnavailablef("agent %s is rendered by more than one HelmRelease in the trusted release namespace %s (%s and %s), so which one carries its tool approval settings is unknown; a session without them would drop the agent's Ask and Block", ref.Tenant(), hrNs, hrName, other.GetName())
		}
	}
	return nil
}

// platformRelease is the configured PlatformRelease rendering ref, if any.
func (s *Service) platformRelease(ref kagent.Ref) (PlatformRelease, bool) {
	for _, p := range s.cfg.PlatformReleases {
		if p.Agent.Namespace == ref.Namespace && p.Agent.Name == ref.Name {
			return p, true
		}
	}
	return PlatformRelease{}, false
}

// acceptRelease decides, before any release is read, whether the release the
// Agent's Flux labels name may carry the agent's tool approval settings. The
// labels are the Agent's, which whoever may edit the Agent may change, so
// they are never trusted to point anywhere: an agent the platform renders
// (muster.toolApproval.platformReleases) is bound only through the release
// configured for it, and any other agent only through the release agent-manager
// itself creates for it (create_agent: in the agent's namespace, named after
// the agent), or through a release in one of the trusted release namespaces
// (muster.toolApproval.releaseNamespaces), whose writers the installation
// trusts like its platform list; agentRelease then checks that the release
// renders this very Agent. Anything else refuses the start; for a platform
// agent so does an Agent whose labels are missing.
func (s *Service) acceptRelease(ref kagent.Ref, haveAgent bool, labelName, hrNs string) error {
	if pr, ok := s.platformRelease(ref); ok {
		if haveAgent && labelName == pr.Name && hrNs == pr.Namespace {
			return nil
		}
		return approvalUnavailablef("agent %s is rendered by the platform's HelmRelease %s/%s (agent-manager's muster.toolApproval.platformReleases), but its %s and %s labels name %q/%q, so its tool approval settings are unknown; a session without them would drop the agent's Ask and Block", ref.Tenant(), pr.Namespace, pr.Name, HelmReleaseNamespaceLabel, HelmReleaseNameLabel, hrNs, labelName)
	}
	if labelName == "" || (labelName == ref.Name && hrNs == ref.Namespace) || slices.Contains(s.cfg.ReleaseNamespaces, hrNs) {
		return nil
	}
	return approvalUnavailablef("agent %s names HelmRelease %s/%s as its renderer (its %s and %s labels), which agent-manager does not accept: only the release it creates for the agent (%s/%s), one the platform configures for it (muster.toolApproval.platformReleases), or one in a trusted release namespace (muster.toolApproval.releaseNamespaces) carries an agent's tool approval settings, so they are unknown; a session without them would drop the agent's Ask and Block", ref.Tenant(), hrNs, labelName, HelmReleaseNamespaceLabel, HelmReleaseNameLabel, ref.Namespace, ref.Name)
}

// renderedApprovalHeader is the X-Muster-Tool-Approval header the agent chart
// renders on the agent's RemoteMCPServer, read by the first reader that may:
// "" when the server or its header is absent. A server no reader may get
// refuses the start (unreadableRefusal); any other error is returned.
func (s *Service) renderedApprovalHeader(ctx context.Context, readers []dynamic.Interface, ref kagent.Ref) (string, error) {
	server, _, err := readFirst(ctx, readers, s.mcpServerGVR(), ref.Namespace, ref.Name, fmt.Sprintf("RemoteMCPServer %s/%s", ref.Namespace, ref.Name), "remotemcpservers")
	switch {
	case apierrors.IsNotFound(err):
		return "", nil
	case err != nil:
		return "", s.unreadableRefusal(err, ref)
	}
	return headerOf(server, ToolApprovalHeader), nil
}

// readFirst gets an object with the first reader not refused; an object all
// refuse is a *releaseUnreadableError, any other error is wrapped.
func readFirst(ctx context.Context, readers []dynamic.Interface, gvr schema.GroupVersionResource, ns, name, what, resource string) (*unstructured.Unstructured, dynamic.Interface, error) {
	var err error
	for _, dyn := range readers {
		var obj *unstructured.Unstructured
		obj, err = dyn.Resource(gvr).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
		switch {
		case err == nil:
			return obj, dyn, nil
		case apierrors.IsNotFound(err):
			return nil, nil, err
		case !apierrors.IsForbidden(err):
			return nil, nil, wrapKube(err, "get "+what)
		}
	}
	return nil, nil, &releaseUnreadableError{what: what, resource: resource, err: err}
}

// bindWithApproval binds the Session with its agent's approval settings and
// checks that muster took them (SettingsHeader). A muster that predates
// approval settings refuses the unknown fields: a binding without settings
// is sent again without them, one with settings refuses the start. A muster that took the bind but not the settings refuses it
// too; the caller abandons the Session.
func (s *Service) bindWithApproval(ctx context.Context, token string, binding *muster.Binding, approval *boundApproval) error {
	res, err := s.cfg.Bindings.Bind(ctx, token, *binding)
	if errors.Is(err, muster.ErrUnknownField) && (binding.Agent != "" || binding.Approval != nil) {
		if approval.hasSettings() {
			return approvalUnavailablef("muster does not take an agent's tool approval settings with a session (it refused them as unknown fields), and agent %s carries some; it needs %s", binding.Agent, MusterApprovalVersionHint)
		}
		s.log.InfoContext(ctx, "muster takes no agent with a session binding; bound without it", UserAttr(ctx), "agent", binding.Agent)
		binding.Agent, binding.AgentDisplayName, binding.Approval = "", "", nil
		res, err = s.cfg.Bindings.Bind(ctx, token, *binding)
	}
	if errors.Is(err, muster.ErrSenderRefused) {
		// The sender goes on every bind, so a muster that refuses it starts no
		// Session at all. Never bound without it: the start fails, naming the
		// missing Role, and the caller abandons the Session.
		s.log.ErrorContext(ctx, "muster refused agent-manager's approval sender token: no session starts until its ServiceAccount is bound to muster-approval-binder or tool approval is turned off", UserAttr(ctx), "agent", binding.Agent, "error", err.Error())
		return approvalUnavailablef("muster refused agent-manager's approval sender token, so the session was not started: agent-manager's ServiceAccount is not bound to muster's %s Role (the agent-platform chart binds it from 4.188.0). Bind it, or turn muster.toolApproval.enabled off where the platform does not (%v)", MusterApprovalBinderRole, err)
	}
	if err != nil {
		return err
	}
	if approval.hasSettings() && res.Settings != muster.SettingsBound {
		if unbindErr := s.cfg.Bindings.Unbind(ctx, token, binding.Actor); unbindErr != nil {
			s.log.WarnContext(ctx, "session bound without its approval settings could not be unbound", UserAttr(ctx), "actor", binding.Actor, "error", unbindErr.Error())
		}
		answer := res.Settings
		if answer == "" {
			answer = "no answer"
		}
		return approvalUnavailablef("muster did not take agent %s's tool approval settings with the session (%s: %s); it needs %s, and agent-manager's sender token must pass its review", binding.Agent, muster.SettingsHeader, answer, MusterApprovalVersionHint)
	}
	return nil
}

// recheckBoundGrants reads the agent's grants again after a bind: a save
// that ran meanwhile may have dropped one this bind still carried. muster is
// then told the grants left (marked pending first, so a failed call is sent
// again), this Session included; no lock across replicas is needed. When the
// grants cannot be read again, or the pending mark cannot be written, the
// Session may still hold a grant a save just dropped and nothing would send
// that drop again: it answers an error, and the caller unbinds and abandons
// the Session (fail closed, as bindWithApproval does for its settings).
func (s *Service) recheckBoundGrants(ctx context.Context, bound *boundApproval) error {
	if s.cfg.Grants == nil || bound == nil || len(bound.binding.Grants) == 0 {
		return nil
	}
	for attempt := 0; attempt < 3; attempt++ {
		rec, err := s.cfg.Grants.Get(ctx, bound.agent)
		if err != nil {
			return approvalUnavailablef("agent %s's approval grants could not be read again after the session was bound, so a grant a concurrent save dropped could stay with the session: %v", bound.agent.Key(), err)
		}
		// Compared as muster compares marks: entry, server, uid and the
		// sorted tools (a regrant that narrowed the tools changed the mark).
		kept := keepMarks(rec.Grants)
		held := func(m muster.Grant) bool {
			return slices.ContainsFunc(kept, func(k muster.Grant) bool { return markKey(k) == markKey(m) })
		}
		if !slices.ContainsFunc(bound.binding.Grants, func(m muster.Grant) bool { return !held(m) }) {
			return nil
		}
		rec.PendingSessionSync = true
		if err := s.cfg.Grants.Replace(ctx, rec); errors.Is(err, approvalgrants.ErrConflict) {
			continue
		} else if err != nil {
			return approvalUnavailablef("agent %s's approval grants changed while the session was bound, and the change could not be marked for muster: %v", bound.agent.Key(), err)
		}
		s.syncSessions(ctx, "start_session", rec, false)
		return nil
	}
	return approvalUnavailablef("agent %s's approval grants kept changing while the session was bound, so the session's grants could not be checked", bound.agent.Key())
}

// requireApprovalBinds reports whether release values carry
// muster.requireApproval: true on a muster binding the 2.x chart renders
// (muster on, a tool list other than exactly ["preset:none"]).
func requireApprovalBinds(values map[string]any) bool {
	if on, _, _ := unstructured.NestedBool(values, "muster", "requireApproval"); !on {
		return false
	}
	if enabled, found, _ := unstructured.NestedFieldNoCopy(values, "muster", "enabled"); found {
		if b, _ := enabled.(bool); !b {
			return false
		}
	}
	list := values[ToolsValuesKey]
	if list == nil {
		list = values[ToolsetValuesKey]
	}
	items, _ := list.([]any)
	return len(items) != 1 || items[0] != "preset:none"
}
