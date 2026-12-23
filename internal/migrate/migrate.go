// Package migrate is the `agent-manager migrate` command: the expand–contract
// migration of an installation's agents from one Generic chart major to the
// next. Four hops exist, and the target range (Options.TargetSemver) picks
// one, because a cluster serves one kagent line at a time and a namespace's
// releases share one chart source:
//
//   - 0.x -> 1.x: kagent.dev/v1alpha2 Agent to kagent.dev/v1alpha3
//     AgentTemplate; removed keys dropped, muster.toolNames renamed, skills
//     pinned to commits and digests; the five kagent.dev CRDs the 1.x line
//     no longer ships are deleted last.
//   - 1.x -> 2.x: kagent.dev/v1alpha3 AgentTemplate to api.kagent.dev/v1alpha3
//     Agent; sub-agent bindings (extraTools[], extraAgentSpec.tools[]) move
//     from `agent` to `subAgent`, the 1.x Harness admission label becomes
//     agent.harness. The 0.x kagent.dev CRDs an installation that jumped
//     from the 0.x line straight to 2.x still has are deleted last, each
//     only while it holds no object.
//   - 2.x -> 3.x: the same api.kagent.dev Agent; muster.requireApproval
//     (removed in 3.0) becomes `default: Ask`, an unset modelConfig.name is
//     written as the 2.x default; an agent.egress origin a curated
//     EgressPolicy of the namespace carries (a forge, ChatGPT) moves onto that
//     policy in agent.egressPolicyRefs, so kagent 2.0 reaches it with the
//     Session person's credential. Nothing of the old line is left to delete.
//   - 2.x or 3.x -> 4.x: the Agent of kagent 2; `toolset` becomes `tools` and
//     `default` becomes `toolApproval`. An agent on a ModelConfig without a
//     credential of its own also references the curated EgressPolicy that
//     carries the model's origin. Nothing of the old line is left to delete.
//
// A release deployed from a chart older than the hop's source major is
// reported, never rewritten. The command runs once per installation as a Job
// of the connectivity chart and by hand with a kubeconfig; every phase is
// idempotent and gated on the previous one, so re-running is always safe:
//
//   - expand: every Generic-chart release rendering into a managed namespace
//     gets the target major's values, validated against the target chart's
//     schema; the releases of a chart source are written only when every one
//     of them validates. A GitOps-owned or external release is never written
//     — its rewrite is emitted as a diff for a pull request. The namespace's
//     agent-chart OCIRepository moves to the target range last, only when
//     every release it serves is on target values and the registry has a
//     version in that range.
//   - wait: the contract runs only when every release is deployed from a
//     chart in the target range, every object the target chart renders is
//     Ready and no object of the old line is still rendered by a release
//     Flux has yet to upgrade; until then the report names what is pending.
//   - contract: the leftover agent objects of the old line in the managed
//     namespaces are deleted, then the hop's CRDs.
//
// Every run records a report per managed namespace (ConfigMap
// agent-manager-migrate-report); --dry-run prints it and writes nothing.
package migrate

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Masterminds/semver/v3"
	apov1alpha1 "github.com/giantswarm/agent-platform-operator/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"

	"github.com/giantswarm/agent-manager/internal/agents"
	"github.com/giantswarm/agent-manager/internal/chart"
	"github.com/giantswarm/agent-manager/internal/kube"
	"github.com/giantswarm/agent-manager/internal/skills"
)

// RemovedCRDs are the kagent.dev CRDs the API v2 chart no longer ships and
// Helm never deletes (helm.sh/resource-policy: keep); the contract phase of
// the 0.x -> 1.x hop does.
var RemovedCRDs = []string{"agents.kagent.dev", "sandboxagents.kagent.dev", "agentharnesses.kagent.dev", "memories.kagent.dev", "toolservers.kagent.dev"}

// LegacyCRDs are every kagent.dev CRD of the 0.x line the api.kagent.dev
// line no longer serves: RemovedCRDs and the ones the 1.x line still
// served. The contract phase of the 1.x -> 2.x hop deletes the empty ones,
// which an installation that jumped from 0.x straight to 2.x keeps.
var LegacyCRDs = append(slices.Clone(RemovedCRDs), "modelconfigs.kagent.dev", "remotemcpservers.kagent.dev", "modelproviderconfigs.kagent.dev", "mcpservers.kagent.dev")

// The API of the objects the 0.x chart rendered.
var (
	legacyAgentGVR = schema.GroupVersionResource{Group: "kagent.dev", Version: "v1alpha2", Resource: "agents"}
	crdGVR         = schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}
)

// Options configures a run.
type Options struct {
	// Namespaces are the managed namespaces (the default one first): the
	// releases rendering into them are migrated, their reports written there.
	Namespaces []string
	// GitOpsNamespaces are searched for Generic-chart HelmReleases with a
	// targetNamespace in Namespaces, next to what the provenance labels name.
	GitOpsNamespaces []string
	// OrganizationNamespaces are migrated by the same rules as the managed
	// ones, but for their chart sources: the agent-platform-operator owns
	// those and moves an organization's across a major only once this run's
	// report in the namespace carries OrganizationReadyAnnotation (every
	// release there on target values). The releases agent-manager owns are
	// written; a GitOps-owned one gets the diff. Every release not on target
	// values is pending in the namespace's report and in the first managed
	// namespace's.
	OrganizationNamespaces []string
	// HarnessName is the platform Harness every agent runs on; composed as
	// agent.harness when it is not the chart default.
	HarnessName string
	// ChartOCIURL identifies the agent chart's sources; TargetSemver is the
	// range they move to, and its major picks the hop (1.x or 2.x).
	ChartOCIURL  string
	TargetSemver string
	// TargetSemverFilter is the ref.semverFilter the sources move to with
	// the range; empty removes one, nil leaves each source's as it is.
	TargetSemverFilter *string
	// ReportConfigMap names the report per namespace.
	ReportConfigMap string
	// DryRun prints the report and writes nothing.
	DryRun bool
	// KagentAPIVersion is the served version of the kagent API the target
	// chart renders into: kagent.dev for 1.x, api.kagent.dev for 2.x.
	KagentAPIVersion string
	// HelmReleaseAPIVersion / OCIRepositoryAPIVersion are the served Flux APIs.
	HelmReleaseAPIVersion   string
	OCIRepositoryAPIVersion string
	// Version is the agent-manager version recorded in the report.
	Version string
	// SkillsGitAuthSecretName is the installation's skills credential; a
	// release naming one of SkillsGitAuthPreviousSecretNames as its
	// skillsGitAuthSecretRef is moved to it.
	SkillsGitAuthSecretName          string
	SkillsGitAuthPreviousSecretNames []string
	// SkillsGitAuthWait is how long a run waits, all in all, for the
	// Secret of the current name to appear in a namespace where a release
	// still names a previous one: agent-manager's chart creates it, and its
	// rollout may trail the run. Zero does not wait.
	SkillsGitAuthWait time.Duration
	// MusterResourceIdentifier is muster's OAuth resource identifier, as serve
	// composes it: every release gets muster.actorJwt.audiences, also
	// when its values are on the target major already.
	MusterResourceIdentifier string
	// MovedConnectors are the connectors moved from muster's namespace to
	// MovedConnectorsNamespace: the server selectors that name one are
	// renamed in every release (moved.go). Empty renames nothing.
	MovedConnectors []MovedConnector
	// PlatformNamespaces are the namespaces whose servers muster exposes
	// without the namespace segment (its platformNamespaces). When they list
	// MovedConnectorsNamespace, a move renames no tool, and a release with a
	// tool selector of a moved connector is renamed rather than refused.
	PlatformNamespaces []string
}

// StatusReader is the verdict on the object a release on the target chart
// renders: the service's get_agent_status for an api.kagent.dev Agent, the
// TemplateStatus for a kagent.dev AgentTemplate.
type StatusReader interface {
	Status(ctx context.Context, loc agents.Location, name string) (*agents.Status, error)
}

// Runner runs the migration.
type Runner struct {
	client kube.Client
	chart  agents.ChartSource
	pinner agents.SkillPinner
	status StatusReader
	opts   Options
	hop    *hop
	filter *regexp.Regexp
	log    *slog.Logger
	now    func() time.Time
	// credentialDeadline ends the run's wait for the skills credential.
	credentialDeadline time.Time
}

// New builds a runner; the target range must admit exactly one major with a
// migration path to it.
func New(client kube.Client, c agents.ChartSource, p agents.SkillPinner, st StatusReader, opts Options, log *slog.Logger) (*Runner, error) {
	if log == nil {
		log = slog.Default()
	}
	opts.HarnessName = orDefault(opts.HarnessName, agents.DefaultHarnessName)
	opts.ChartOCIURL = orDefault(opts.ChartOCIURL, c.OCIURL())
	opts.TargetSemver = orDefault(opts.TargetSemver, c.SemverRange())
	opts.ReportConfigMap = orDefault(opts.ReportConfigMap, DefaultReportConfigMap)
	opts.KagentAPIVersion = orDefault(opts.KagentAPIVersion, agents.DefaultKagentAPIVersion)
	opts.HelmReleaseAPIVersion = orDefault(opts.HelmReleaseAPIVersion, agents.DefaultHelmReleaseAPIVersion)
	opts.OCIRepositoryAPIVersion = orDefault(opts.OCIRepositoryAPIVersion, agents.DefaultOCIRepositoryAPIVersion)
	major, err := TargetMajor(opts.TargetSemver)
	if err != nil {
		return nil, err
	}
	h, err := hopFor(major, opts.KagentAPIVersion)
	if err != nil {
		return nil, err
	}
	var filter *regexp.Regexp
	if f := opts.TargetSemverFilter; f != nil && *f != "" {
		re, err := regexp.Compile(*f)
		if err != nil {
			// The chart resolver compiled the same expression first; an invalid
			// one never reaches here from the command.
			log.Warn("target semver filter does not compile; releases are judged on the range only", "filter", *f, "error", err)
		}
		filter = re
	}
	return &Runner{client: client, chart: c, pinner: p, status: st, opts: opts, hop: h, filter: filter, log: log, now: time.Now}, nil
}

// Result is one run: a report per managed namespace.
type Result struct {
	Reports []*Report
}

// Run performs the phases the cluster's state admits and writes the reports.
// The error is for what needs an operator (API failures, a write refused);
// everything the migration itself decides is in the reports.
func (r *Runner) Run(ctx context.Context) (*Result, error) {
	info := r.chart.Info(ctx)
	sch := r.chart.Schema(ctx)
	run := RunInfo{At: r.now().UTC().Format(time.RFC3339), DryRun: r.opts.DryRun, Version: r.opts.Version, Harness: r.opts.HarnessName, Path: r.hop.String(),
		Chart: ChartInfo{OCIURL: r.opts.ChartOCIURL, TargetSemver: r.opts.TargetSemver, TargetSemverFilter: r.opts.TargetSemverFilter, LatestVersion: info.LatestVersion, SchemaVersion: sch.Version, SchemaSource: sch.Source}}
	chartAvailable := info.LatestVersion != ""
	r.credentialDeadline = r.now().Add(r.opts.SkillsGitAuthWait)
	if !chartAvailable {
		r.log.Warn("the registry has no chart version in the target range; no source is moved and no release moves to the target major's values this run", "chart", r.opts.ChartOCIURL, "range", r.opts.TargetSemver, "error", info.Error)
	}

	var (
		states []*nsState
		errs   []error
	)
	// Everything is read before the first write: a namespace that cannot be
	// read, an organization's included, fails the run with nothing changed.
	for _, ns := range r.opts.Namespaces {
		st, err := r.discover(ctx, ns)
		if err != nil {
			return nil, err
		}
		st.report.Run = run
		states = append(states, st)
	}
	orgs, err := r.discoverOrganizations(ctx, run)
	if err != nil {
		return nil, err
	}
	for _, st := range states {
		r.expand(ctx, st, chartAvailable)
		r.wait(ctx, st)
	}
	orgPending := r.planOrganizations(ctx, orgs, chartAvailable)
	if len(orgPending) > 0 && len(states) > 0 {
		// The operator moves the organizations' sources with the platform's
		// range: until their releases are on target values the run is not
		// done, whatever the managed namespaces say.
		first := states[0]
		first.expandDone, first.gatePassed = false, false
		first.report.Pending = append(first.report.Pending, orgPending...)
	}
	r.contract(ctx, states)

	res := &Result{}
	for _, st := range append(states, orgs...) {
		st.finish(r.hop)
		res.Reports = append(res.Reports, st.report)
		errs = append(errs, st.errs...)
		if r.opts.DryRun {
			continue
		}
		var mark *readyMark
		if st.org && st.expandDone {
			mark = &readyMark{major: strconv.FormatUint(r.hop.to, 10), releases: map[string]ReleaseVersion{}}
			for _, rel := range st.releases {
				mark.releases[rel.name] = rel.version
			}
		}
		if err := writeReport(ctx, r.client.Typed(), r.opts.ReportConfigMap, st.report, mark); err != nil {
			errs = append(errs, err)
		}
	}
	return res, errors.Join(errs...)
}

// discoverOrganizations reads every organization namespace the way the
// managed ones are read (Options.OrganizationNamespaces).
func (r *Runner) discoverOrganizations(ctx context.Context, run RunInfo) ([]*nsState, error) {
	var states []*nsState
	for _, ns := range r.opts.OrganizationNamespaces {
		if r.managed(ns) {
			continue
		}
		st, err := r.discoverIn(ctx, ns, true)
		if err != nil {
			return nil, fmt.Errorf("organization namespace %s: %w", ns, err)
		}
		st.org = true
		st.report.Run = run
		for _, rel := range st.releases {
			rel.org = true
		}
		for _, src := range st.sources {
			src.org = true
		}
		states = append(states, st)
	}
	return states, nil
}

// planOrganizations runs the expand phase in the organization namespaces
// (their writable releases are rewritten, their sources never moved) and
// returns, for the run's first report, a pending line per release not on
// target values (diff, failed, pending). An organization whose releases are
// all on target values is expandDone: its report then carries
// OrganizationReadyAnnotation, on which the agent-platform-operator moves its
// source. Flux and the Agents there are not gated on: agent-manager's status
// reads cover the managed namespaces only, so readiness there is the
// organization's, not this run's.
func (r *Runner) planOrganizations(ctx context.Context, states []*nsState, chartAvailable bool) []string {
	var pending []string
	for _, st := range states {
		r.expand(ctx, st, chartAvailable)
		var own []string
		for _, rel := range st.releases {
			switch {
			case rel.report.Action == ActionDiff && rel.toolsOnly:
				st.report.Warnings = append(st.report.Warnings, movedToolsDiffWarning(rel))
			case rel.report.Action == ActionDiff, rel.report.Action == ActionFailed, rel.report.Action == ActionPending:
				own = append(own, fmt.Sprintf("release %s (%s): %s", rel.id(), rel.report.Action, rel.report.Reason))
			}
		}
		st.report.Pending = own
		st.expandDone, st.renderedServed = len(own) == 0, true
		for _, line := range own {
			pending = append(pending, fmt.Sprintf("organization namespace %s: %s", st.ns, line))
		}
	}
	return pending
}

// OrganizationNamespaces lists the namespaces the agent-platform-operator
// labels as an organization's (agent-platform.giantswarm.io/organization),
// managed ones left out, sorted.
func OrganizationNamespaces(ctx context.Context, typed kubernetes.Interface, managed []string) ([]string, error) {
	list, err := typed.CoreV1().Namespaces().List(ctx, metav1.ListOptions{LabelSelector: apov1alpha1.OrganizationLabel})
	if err != nil {
		return nil, fmt.Errorf("list the organization namespaces (label %s): %w", apov1alpha1.OrganizationLabel, err)
	}
	var out []string
	for _, ns := range list.Items {
		if !slices.Contains(managed, ns.Name) {
			out = append(out, ns.Name)
		}
	}
	sort.Strings(out)
	return out, nil
}

// ---- state --------------------------------------------------------------------

type nsState struct {
	ns string
	// org: an organization namespace (Options.OrganizationNamespaces).
	org       bool
	report    *Report
	sources   []*source
	releases  []*release
	leftovers []*leftover
	// rendered are the objects of the target line in ns; renderedServed is
	// false while the cluster does not serve their resource.
	rendered       []*unstructured.Unstructured
	renderedServed bool
	// templates are the names a sub-agent templateRef resolves to in ns;
	// nil when the hop has none or they cannot be listed.
	templates map[string]bool
	// curated maps each origin of ns's curated EgressPolicies to them, on
	// the 2.x -> 3.x and the 4.x hop (curatedEgress); nil otherwise.
	curated map[string][]string
	// modelOrigins maps each ModelConfig of ns without a credential of its
	// own to its provider's origin, on the 4.x hop (keylessModelOrigins);
	// nil otherwise.
	modelOrigins map[string]string
	// expandDone: every release rendering into ns is on target values and
	// every writable source on the target range.
	expandDone bool
	// gatePassed: expandDone and Flux and kagent have caught up.
	gatePassed bool
	// crdsPresent: any of the hop's CRDs existed when the run looked.
	crdsPresent bool
	errs        []error
}

type source struct {
	obj              *unstructured.Unstructured
	ns, name, semver string
	semverFilter     string
	gitops, external bool
	// gitopsVia says what applies it from git, where gitops (gitOps.via).
	gitopsVia string
	// platform: the source, or a release it serves, ships with the Agent
	// Platform.
	platform bool
	// org: the agent-platform-operator's source of an organization namespace.
	org      bool
	report   *SourceReport
	releases []*release
}

type release struct {
	obj              *unstructured.Unstructured
	ns, name         string
	source           *source
	gitops, external bool
	// gitopsVia says what applies it from git, where gitops (gitOps.via).
	gitopsVia string
	// platform: the release ships with the Agent Platform.
	platform bool
	// org: the release lives in an organization namespace.
	org    bool
	report *ReleaseReport
	// values are spec.values as read, rewritten what they become; write is
	// true while the rewrite is planned for a write this run.
	values, rewritten map[string]any
	write             bool
	// onTarget: the values are the target major's after this run.
	onTarget bool
	// toolsOnly: the values are the target major's already, and the run's
	// one change renames the moved connectors' tool selectors, which every
	// chart major renders alike. No hold of the hop applies to it, and its
	// diff gates neither the phase nor an organization's ready mark.
	toolsOnly bool
	// version is the UID and generation the release is at after this run:
	// as read, or as this run's write left it.
	version ReleaseVersion
}

// leftover is an agent object of the old line.
type leftover struct {
	obj    *unstructured.Unstructured
	report *AgentReport
	// owner is the Generic-chart release rendering it, nil when none does.
	owner *release
}

func (st *nsState) fail(err error) { st.errs = append(st.errs, err) }

// rendersMajor reports whether the release's chart is of major: the deployed
// one, or before a first install the one its source serves.
func (rel *release) rendersMajor(deployed string, major uint64) bool {
	if deployed == "" && rel.source != nil {
		m, err := TargetMajor(rel.source.semver)
		return err == nil && m == major
	}
	m, ok := chartMajor(deployed)
	return ok && m == major
}

// renderedName is the object a release renders: agent.name, else the Helm
// release name, else the object's name.
func (rel *release) renderedName() string {
	values, _, _ := unstructured.NestedMap(rel.obj.Object, "spec", "values")
	if agent, _ := values["agent"].(map[string]any); agent != nil {
		if name, _ := agent["name"].(string); name != "" {
			return name
		}
	}
	if name, _, _ := unstructured.NestedString(rel.obj.Object, "spec", "releaseName"); name != "" {
		return name
	}
	return rel.name
}

func (rel *release) ownership() string {
	switch {
	case rel.org:
		return OwnershipOrganization
	case rel.platform:
		return OwnershipPlatform
	case rel.external:
		return OwnershipExternal
	case rel.gitops:
		return OwnershipGitOps
	}
	return OwnershipHelmRelease
}

func (rel *release) id() string { return rel.ns + "/" + rel.name }

// renderNamespace is where the release renders.
func (rel *release) renderNamespace() string {
	target, _, _ := unstructured.NestedString(rel.obj.Object, "spec", "targetNamespace")
	return orDefault(target, rel.ns)
}

// ---- discovery ----------------------------------------------------------------

func (r *Runner) helmReleaseGVR() schema.GroupVersionResource {
	return gvrFor(r.opts.HelmReleaseAPIVersion, "helmreleases")
}

func (r *Runner) ociRepositoryGVR() schema.GroupVersionResource {
	return gvrFor(r.opts.OCIRepositoryAPIVersion, "ocirepositories")
}

func gvrFor(apiVersion, resource string) schema.GroupVersionResource {
	gv, err := schema.ParseGroupVersion(apiVersion)
	if err != nil {
		gv = schema.GroupVersion{Version: apiVersion}
	}
	return gv.WithResource(resource)
}

func (r *Runner) managed(ns string) bool { return slices.Contains(r.opts.Namespaces, ns) }

// discover reads everything the phases decide on: the agent-chart sources
// and the Generic-chart releases of the namespace, the old line's agent
// objects and the target line's rendered objects in it, and the releases
// outside it that render into it (reached through provenance labels and the
// GitOps namespaces). A resource the cluster does not serve (the old line's
// after its CRDs are gone, the target line's before the kagent upgrade) is
// read as empty.
func (r *Runner) discover(ctx context.Context, ns string) (*nsState, error) {
	return r.discoverIn(ctx, ns, false)
}

// discoverIn is discover; org reads an organization namespace, where an
// agent-chart source is recognised by the chart's name as well as its URL:
// the agent-platform-operator's copy keeps the URL it was created with
// (decisions-operator #7), and a release on it must still be reported. A HelmRelease there on an OCIRepository of another chart is named
// in the report's warnings.
func (r *Runner) discoverIn(ctx context.Context, ns string, org bool) (*nsState, error) {
	dyn := r.client.Dynamic()
	st := &nsState{ns: ns, report: &Report{Namespace: ns, Releases: []ReleaseReport{}, Sources: []SourceReport{}, Agents: []AgentReport{}}}

	sources := map[string]*source{}
	ociList, err := dyn.Resource(r.ociRepositoryGVR()).Namespace(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list ocirepositories in %s: %w", ns, err)
	}
	for i := range ociList.Items {
		if s := r.sourceOfIn(ctx, &ociList.Items[i], false, org); s != nil {
			sources[s.name] = s
			st.sources = append(st.sources, s)
		}
	}
	hrList, err := dyn.Resource(r.helmReleaseGVR()).Namespace(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list helmreleases in %s: %w", ns, err)
	}
	for i := range hrList.Items {
		hr := &hrList.Items[i]
		ref := chartRefOf(hr)
		if ref == nil || ref.Kind != "OCIRepository" || (ref.Namespace != "" && ref.Namespace != ns) {
			continue
		}
		src, ok := sources[ref.Name]
		if !ok {
			if org {
				st.report.Warnings = append(st.report.Warnings, fmt.Sprintf("release %s/%s renders from OCIRepository %s, which serves no agent chart this command recognises (%s): not checked; if it is an agent, check it by hand", ns, hr.GetName(), ref.Name, r.opts.ChartOCIURL))
			}
			continue
		}
		st.addRelease(hr, src, false, gitOpsOf(ctx, dyn, hr))
	}

	if r.hop.hasLeftover() {
		leftovers, _, err := listServed(ctx, dyn, r.hop.leftover, ns)
		if err != nil {
			return nil, err
		}
		for _, obj := range leftovers {
			st.leftovers = append(st.leftovers, &leftover{obj: obj})
		}
	}
	st.rendered, st.renderedServed, err = listServed(ctx, dyn, r.hop.rendered, ns)
	if err != nil {
		return nil, err
	}
	if r.hop.templates != nil {
		templates, served, err := listServed(ctx, dyn, *r.hop.templates, ns)
		if err != nil {
			return nil, err
		}
		if served {
			st.templates = map[string]bool{}
			for _, tpl := range templates {
				st.templates[tpl.GetName()] = true
			}
		}
	}

	if r.hop.toolListValues {
		if st.curated, err = r.curatedEgress(ctx, ns); err != nil {
			return nil, err
		}
		if r.hop.to == agents.Kagent2ChartMajor && len(st.curated) > 0 {
			if st.modelOrigins, err = r.keylessModelOrigins(ctx, ns); err != nil {
				return nil, err
			}
		}
	}

	// Releases outside the namespace that render into it.
	owners := map[string]bool{}
	for _, l := range st.leftovers {
		if name, hrNs := ownerOf(l.obj); name != "" {
			owners[orDefault(hrNs, ns)+"/"+name] = true
		}
	}
	for _, obj := range st.rendered {
		if name, hrNs := ownerOf(obj); name != "" {
			owners[orDefault(hrNs, ns)+"/"+name] = true
		}
	}
	for _, gitopsNs := range r.opts.GitOpsNamespaces {
		list, err := dyn.Resource(r.helmReleaseGVR()).Namespace(gitopsNs).List(ctx, metav1.ListOptions{})
		if err != nil {
			return nil, fmt.Errorf("list helmreleases in GitOps namespace %s: %w", gitopsNs, err)
		}
		for i := range list.Items {
			if target, _, _ := unstructured.NestedString(list.Items[i].Object, "spec", "targetNamespace"); target == ns {
				owners[gitopsNs+"/"+list.Items[i].GetName()] = true
			}
		}
	}
	external := map[string]*source{}
	for _, id := range sortedKeys(owners) {
		hrNs, hrName, _ := strings.Cut(id, "/")
		if hrNs == ns || r.managed(hrNs) {
			continue // its own namespace's iteration handles it
		}
		if err := r.discoverExternal(ctx, st, hrNs, hrName, external); err != nil {
			return nil, err
		}
	}
	for _, s := range external {
		st.sources = append(st.sources, s)
	}

	sort.Slice(st.releases, func(i, j int) bool { return st.releases[i].id() < st.releases[j].id() })
	sort.Slice(st.sources, func(i, j int) bool {
		return st.sources[i].ns+"/"+st.sources[i].name < st.sources[j].ns+"/"+st.sources[j].name
	})
	r.classifyLeftovers(st)
	return st, nil
}

// listServed lists gvr in ns; served is false (and the list empty) when the
// cluster does not serve the resource.
func listServed(ctx context.Context, dyn dynamic.Interface, gvr schema.GroupVersionResource, ns string) ([]*unstructured.Unstructured, bool, error) {
	list, err := dyn.Resource(gvr).Namespace(ns).List(ctx, metav1.ListOptions{})
	if apierrors.IsNotFound(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("list %s in %s: %w", gvr.GroupResource(), ns, err)
	}
	out := make([]*unstructured.Unstructured, 0, len(list.Items))
	for i := range list.Items {
		out = append(out, &list.Items[i])
	}
	return out, true, nil
}

// sourceOf reads an OCIRepository of the agent chart; nil for another chart.
func (r *Runner) sourceOf(ctx context.Context, obj *unstructured.Unstructured, external bool) *source {
	return r.sourceOfIn(ctx, obj, external, false)
}

// sourceOfIn is sourceOf; byName also takes a source whose URL names the
// chart by the same last path segment (another registry or mirror).
func (r *Runner) sourceOfIn(ctx context.Context, obj *unstructured.Unstructured, external, byName bool) *source {
	url, _, _ := unstructured.NestedString(obj.Object, "spec", "url")
	if url != r.opts.ChartOCIURL && (!byName || url == "" || path.Base(url) != path.Base(r.opts.ChartOCIURL)) {
		return nil
	}
	g := gitOpsOf(ctx, r.client.Dynamic(), obj)
	s := &source{obj: obj, ns: obj.GetNamespace(), name: obj.GetName(), gitops: g.owned, gitopsVia: g.via, external: external, platform: agents.PlatformOwned(obj)}
	s.semver, _, _ = unstructured.NestedString(obj.Object, "spec", "ref", "semver")
	s.semverFilter, _, _ = unstructured.NestedString(obj.Object, "spec", "ref", "semverFilter")
	return s
}

// addRelease adds hr, a release on src; g is whether Flux applies hr from
// git (gitOpsOf).
func (st *nsState) addRelease(hr *unstructured.Unstructured, src *source, external bool, g gitOps) *release {
	rel := &release{obj: hr, ns: hr.GetNamespace(), name: hr.GetName(), source: src, gitops: g.owned, gitopsVia: g.via, external: external, platform: agents.PlatformOwnedRelease(hr),
		version: ReleaseVersion{UID: string(hr.GetUID()), Generation: hr.GetGeneration()}}
	if rel.platform {
		src.platform = true // moving it would move the platform's chart
	}
	src.releases = append(src.releases, rel)
	st.releases = append(st.releases, rel)
	return rel
}

// discoverExternal reads a release outside the managed namespaces and its
// source; a release of another chart (a bundled example agent's kagent
// release) or one that cannot be read is not a Generic-chart release and is
// left to the leftover classification.
func (r *Runner) discoverExternal(ctx context.Context, st *nsState, hrNs, hrName string, sources map[string]*source) error {
	dyn := r.client.Dynamic()
	hr, err := dyn.Resource(r.helmReleaseGVR()).Namespace(hrNs).Get(ctx, hrName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) || apierrors.IsForbidden(err) {
		r.log.Debug("owning HelmRelease not readable", "namespace", hrNs, "name", hrName, "error", err)
		return nil
	}
	if err != nil {
		return fmt.Errorf("get helmrelease %s/%s: %w", hrNs, hrName, err)
	}
	ref := chartRefOf(hr)
	if ref == nil || ref.Kind != "OCIRepository" {
		return nil
	}
	srcNs := orDefault(ref.Namespace, hrNs)
	src, seen := sources[srcNs+"/"+ref.Name]
	if !seen {
		obj, err := dyn.Resource(r.ociRepositoryGVR()).Namespace(srcNs).Get(ctx, ref.Name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) || apierrors.IsForbidden(err) {
			r.log.Debug("chart source of the owning HelmRelease not readable", "namespace", srcNs, "name", ref.Name, "error", err)
			return nil
		}
		if err != nil {
			return fmt.Errorf("get ocirepository %s/%s: %w", srcNs, ref.Name, err)
		}
		if src = r.sourceOf(ctx, obj, true); src == nil {
			return nil // another chart
		}
		sources[srcNs+"/"+ref.Name] = src
	}
	st.addRelease(hr, src, true, gitOpsOf(ctx, dyn, hr))
	return nil
}

// classifyLeftovers says, for every agent object of the old line, whether a
// Generic-chart release renders it (Helm removes it when the release
// upgrades) or whether only the contract phase can remove it.
func (r *Runner) classifyLeftovers(st *nsState) {
	byID := map[string]*release{}
	for _, rel := range st.releases {
		byID[rel.id()] = rel
	}
	sort.Slice(st.leftovers, func(i, j int) bool { return st.leftovers[i].obj.GetName() < st.leftovers[j].obj.GetName() })
	for _, l := range st.leftovers {
		rep := &AgentReport{Name: l.obj.GetName(), Namespace: st.ns, Kind: r.hop.leftoverKind}
		name, hrNs := ownerOf(l.obj)
		if name == "" {
			rep.Action, rep.Reason = AgentNotMigratable, "no Flux provenance labels: not rendered by a HelmRelease; only the contract phase removes it"
			l.report = rep
			continue
		}
		rep.Owner = orDefault(hrNs, st.ns) + "/" + name
		if owner, ok := byID[rep.Owner]; ok {
			l.owner = owner
			rep.Action, rep.Reason = AgentAwaitingUpgrade, fmt.Sprintf("rendered by Generic-chart release %s: Helm replaces it with the %s when the release upgrades to chart %s; the contract phase sweeps what is left", rep.Owner, r.hop.renderedKind, r.opts.TargetSemver)
		} else {
			rep.Action, rep.Reason = AgentNotMigratable, fmt.Sprintf("rendered by HelmRelease %s, which is not a Generic-chart release (a bundled example agent of the kagent chart, or a chart this command does not know): nothing to rewrite; only the contract phase removes it", rep.Owner)
		}
		l.report = rep
	}
}

// ---- expand -------------------------------------------------------------------

// expand plans every release's rewrite and validates it, holds the writable
// releases of a source any of whose releases cannot move, writes the rest
// (when the target chart exists), then moves the writable sources whose
// releases are all on target values.
func (r *Runner) expand(ctx context.Context, st *nsState, chartAvailable bool) {
	dyn := r.client.Dynamic()
	for _, rel := range st.releases {
		rel.report = r.planRelease(ctx, st, rel, chartAvailable)
	}
	r.holdUnmovable(st)
	r.holdSiblings(st)
	for _, rel := range st.releases {
		if rel.write {
			r.writeRelease(ctx, st, dyn, rel)
		}
	}
	for _, src := range st.sources {
		src.report = r.moveSource(ctx, st, dyn, src, chartAvailable)
	}
}

// planRelease rewrites and validates one release's values without writing
// anything; a writable release to be written comes back as rewritten with
// rel.write set.
func (r *Runner) planRelease(ctx context.Context, st *nsState, rel *release, chartAvailable bool) *ReleaseReport {
	to := r.hop.to
	rep := &ReleaseReport{Name: rel.name, Namespace: rel.ns, Ownership: rel.ownership(), ChartVersion: deployedChartVersion(rel.obj)}
	if target, _, _ := unstructured.NestedString(rel.obj.Object, "spec", "targetNamespace"); target != "" && target != rel.ns {
		rep.TargetNamespace = target
	}
	if major, ok := chartMajor(rep.ChartVersion); ok && major < r.hop.from {
		rep.Action, rep.Reason = ActionFailed, fmt.Sprintf("deployed from chart %s, older than the %d.x line this migration (%s) starts from: migrate it to %d.x first", rep.ChartVersion, r.hop.from, r.hop, major+1)
		return rep
	}
	values, _, _ := unstructured.NestedMap(rel.obj.Object, "spec", "values")
	values = orEmpty(values)
	from, _, _ := unstructured.NestedSlice(rel.obj.Object, "spec", "valuesFrom")
	if w := movedToolsUnread(r.opts.MovedConnectors, !r.hop.toolListValues, keepsToolNames(r.opts.PlatformNamespaces)); len(from) > 0 && w != "" {
		// The 2.x -> 3.x path writes no such release; the other paths
		// rename its spec.values.
		rep.Warnings = append(rep.Warnings, w)
	}
	if len(from) > 0 && r.hop.toolListValues {
		if r.versionOnTarget(rep.ChartVersion) {
			// The 3.x chart refuses muster.requireApproval in schema and
			// template, so a release it renders carries none in its merged
			// values; nothing left for this command.
			rep.Action, rep.Reason = ActionUnchanged, fmt.Sprintf("deployed from chart %s in the target range; its values from spec.valuesFrom are not read here", rep.ChartVersion)
			rep.Warnings = append(rep.Warnings, "takes values from spec.valuesFrom: agent-manager binds tool approval settings only from spec.values")
			rel.onTarget = true
			return rep
		}
		return r.planValuesFrom(rel, rep, values)
	}
	rewrite := func() (map[string]any, *ValueChanges, error) {
		if to == agents.Kagent2ChartMajor && rel.rendersMajor(rep.ChartVersion, to) {
			// The release's chart already applies its own defaults.
			return r.hop.rewriteSpecValues(values)
		}
		return r.hop.rewrite(ctx, values, r.opts.HarnessName, r.pinner)
	}
	rewritten, changes, err := rewrite()
	if err != nil {
		rep.Action, rep.Reason = ActionFailed, err.Error()
		if errors.Is(err, skills.ErrUnresolvable) {
			rep.Action, rep.Reason = ActionPending, "a skill reference could not be resolved, the release is left as it is: "+err.Error()
		}
		return rep
	}
	renameWarning := r.renameSkillsGitAuth(ctx, rel, rewritten, changes)
	setMusterActorJWTAudience(rewritten, r.opts.MusterResourceIdentifier, changes)
	referCuratedEgress(rewritten, st.curated, changes)
	if rel.renderNamespace() == st.ns {
		referModelEgress(rewritten, st.curated, st.modelOrigins, changes)
	}
	onTargetValues := changes.Empty() && reflect.DeepEqual(values, rewritten)
	if err := renameMovedTools(rewritten, r.opts.MovedConnectors, keepsToolNames(r.opts.PlatformNamespaces), changes); err != nil {
		rep.Action, rep.Reason = ActionFailed, err.Error()
		return rep
	}
	rel.values, rel.rewritten = values, rewritten
	rewrittenHR := &unstructured.Unstructured{Object: runtime.DeepCopyJSON(rel.obj.Object)}
	_ = unstructured.SetNestedMap(rewrittenHR.Object, rewritten, "spec", "values")
	if to == 1 {
		changes.DriftIgnoreRemoved = removeDriftIgnore(rewrittenHR)
	}
	rel.toolsOnly = onTargetValues && len(changes.DriftIgnoreRemoved) == 0 && len(changes.ToolSelectors) > 0
	sch, violations := agents.ValidateValues(ctx, r.chart, rewritten)
	if major, ok := chartMajor(sch.Version); ok && major != to && !chartAvailable && sch.Source == chart.SourceEmbedded {
		// Offline, only the bundled chart's schema is at hand: it judges its
		// own major alone.
		violations = nil
		rep.Warnings = append(rep.Warnings, fmt.Sprintf("the registry is unreachable, so the values were not checked against the schema of agent chart %d.x", to))
	}
	if len(violations) > 0 {
		rep.Changes = nilIfEmpty(changes)
		rep.Action, rep.Reason = ActionFailed, fmt.Sprintf("the %d.x values do not satisfy the agent chart schema %s (%s): %s; the release is left as it is", to, sch.Version, sch.Source, strings.Join(violations, "; "))
		return rep
	}
	rep.Warnings = append(rep.Warnings, r.subAgentWarnings(st, rel, rewritten)...)
	if renameWarning != "" {
		rep.Warnings = append(rep.Warnings, renameWarning)
	}
	if keep, _, _ := unstructured.NestedBool(rel.obj.Object, "spec", "upgrade", "preserveValues"); keep && r.hop.toolListValues && !r.versionOnTarget(rep.ChartVersion) {
		rep.Changes = nilIfEmpty(changes)
		rep.Action, rep.Reason = ActionFailed, fmt.Sprintf("sets spec.upgrade.preserveValues, with which Helm merges the previous revision's values and chart defaults, with the keys chart %d.x refuses, back in: write every value the release needs into spec.values and remove preserveValues, then run migrate again", to)
		return rep
	}
	if changes.Empty() && reflect.DeepEqual(values, rewritten) {
		rep.Action, rep.Reason = ActionUnchanged, fmt.Sprintf("already on the %d.x values", to)
		rel.onTarget = true
		return rep
	}
	rep.Changes = changes
	if rel.gitops || rel.external || rel.platform {
		rep.Action = ActionDiff
		rep.Diff = manifestDiff(rel.obj, rewrittenHR)
		rep.Reason = "never written by this command: its desired state lives in git — apply the diff in the owning repository"
		if rel.org && rel.gitops {
			rep.Reason = fmt.Sprintf("in an organization namespace and %s, never written by this command: apply the diff in the organization's repository (replace muster.requireApproval: true with %s, never just delete it), then run migrate again; the agent-platform-operator keeps the namespace's chart source on its major until a run finds every release there on %d.x values", rel.gitopsVia, r.hop.askValue(), to)
		} else if rel.platform {
			rep.Reason = "ships with the Agent Platform, never written by this command: it moves with the platform release"
		} else if rel.gitops {
			rep.Reason = fmt.Sprintf("%s, never written by this command: apply the diff in the owning repository", rel.gitopsVia)
		}
		if rel.toolsOnly {
			// On target values: only the rename waits for the owner.
			rel.onTarget = true
			if !rel.platform {
				rep.Reason += fmt.Sprintf("; the diff renames the tool selectors of the connectors moved to %s", MovedConnectorsNamespace)
			}
			if rel.org && rel.gitops {
				rep.Reason = fmt.Sprintf("in an organization namespace and %s, never written by this command: apply the diff, which renames the tool selectors of the connectors moved to %s, in the organization's repository", rel.gitopsVia, MovedConnectorsNamespace)
			}
		}
		return rep
	}
	if !chartAvailable && !rel.toolsOnly {
		rep.Action, rep.Reason = ActionPending, fmt.Sprintf("the registry has no version of the chart in %s yet; the values are rewritten once it exists (%d.x values under a %d.x chart would fail the render)", r.opts.TargetSemver, to, r.hop.from)
		return rep
	}
	rep.Action = ActionRewritten
	rel.onTarget, rel.write = true, true
	if r.opts.DryRun && len(changes.ToolSelectors) > 0 {
		// The renames are reviewed before the connectors move.
		rep.Diff = manifestDiff(rel.obj, rewrittenHR)
	}
	return rep
}

// planValuesFrom reports a release whose values also come from
// spec.valuesFrom on the 2.x -> 3.x path, never writing it: migrate reads
// spec.values only, so a model set in valuesFrom would be overwritten by the
// spelled-out 2.x default, a muster.requireApproval there is not seen, and a
// the setting written into spec.values would make agent-manager refuse every
// Session of the agent (it binds settings only from spec.values). The diff
// shows what spec.values needs; the release fails, holding its source.
func (r *Runner) planValuesFrom(rel *release, rep *ReleaseReport, values map[string]any) *ReleaseReport {
	line := "the current line"
	if major, ok := chartMajor(rep.ChartVersion); ok {
		line = fmt.Sprintf("%d.x", major)
	}
	rep.Action = ActionFailed
	rep.Reason = "takes values from spec.valuesFrom, which this command does not read: replace muster.requireApproval: true there with " + r.hop.askValue() + " (never just delete it), " + r.hop.renamedValues() + "set modelConfig.name where 2.x rendered its default (default-model-config), and move the release's settings into spec.values: agent-manager binds tool approval settings only from spec.values"
	switch {
	case rel.org:
		rep.Reason += fmt.Sprintf(". The agent-platform-operator keeps the namespace's chart source on %s until it is fixed and a run finds every release there on %d.x values", line, r.hop.to)
	case rel.gitops || rel.external || rel.platform:
		rep.Reason += ". Apply it in the owning repository together with the move of its chart source"
	default:
		rep.Reason += ". The release and its chart source stay on " + line + " until it is fixed"
	}
	rewritten, changes, err := r.hop.rewriteSpecValues(values)
	if err != nil {
		rep.Reason += "; spec.values: " + err.Error()
		return rep
	}
	if !changes.Empty() {
		after := &unstructured.Unstructured{Object: runtime.DeepCopyJSON(rel.obj.Object)}
		_ = unstructured.SetNestedMap(after.Object, rewritten, "spec", "values")
		rep.Changes, rep.Diff = changes, manifestDiff(rel.obj, after)
	}
	return rep
}

// subAgentWarnings names the sub-agent bindings of a release on 2.x values
// whose templateRef resolves to no api.kagent.dev AgentTemplate of the
// namespace. Chart 2.x renders an Agent with its template inline and never
// an AgentTemplate, so a binding to another Generic-chart agent dangles
// after the move; the write goes ahead (the 1.x binding resolves to nothing
// on the api.kagent.dev line either) and the parent Agent reports
// ResolvedRefs False until such an AgentTemplate exists.
func (r *Runner) subAgentWarnings(st *nsState, rel *release, values map[string]any) []string {
	if r.hop.templates == nil || rel.renderNamespace() != st.ns {
		return nil
	}
	var out []string
	for _, name := range subAgentTemplates(values) {
		switch {
		case st.templates == nil:
			out = append(out, fmt.Sprintf("sub-agent templateRef %q not checked: the cluster does not serve %s yet", name, r.hop.templates.GroupResource()))
		case !st.templates[name]:
			out = append(out, fmt.Sprintf("sub-agent templateRef %q names no %s in namespace %s; chart 2.x renders the agent %q as an Agent with its template inline, not as an AgentTemplate, so the parent Agent reports ResolvedRefs False until an AgentTemplate of that name exists", name, r.hop.templates.GroupResource(), st.ns, name))
		}
	}
	return out
}

// holdSiblings keeps the releases of a source together: when one release of
// a source is failed or pending, or ships with the Agent Platform (which
// moves it, and the source, with the platform release), none of its
// writable siblings is written, since the source cannot move and target
// values under the source's current chart would fail their render.
func (r *Runner) holdSiblings(st *nsState) {
	for _, src := range st.sources {
		var blockers []string
		for _, rel := range src.releases {
			switch a := rel.report.Action; {
			case a == ActionFailed || a == ActionPending:
				blockers = append(blockers, fmt.Sprintf("%s (%s)", rel.id(), a))
			case a == ActionDiff && r.hop.toolListValues && !rel.toolsOnly:
				// On 2.x -> 3.x a sibling waiting for its diff keeps the
				// source on 2.x, where no released chart takes `default`:
				// its siblings' 3.x values would fail every upgrade. One
				// on 3.x values that waits for its rename only does not.
				blockers = append(blockers, fmt.Sprintf("%s (%s)", rel.id(), a))
			case rel.platform:
				blockers = append(blockers, fmt.Sprintf("%s (%s)", rel.id(), OwnershipPlatform))
			}
		}
		if len(blockers) == 0 {
			continue
		}
		held := heldWrites(src)
		holdReleases(src, fmt.Sprintf("held: chart source %s/%s also serves %s, and its releases move together; nothing of it is written until every one of them can", src.ns, src.name, join(blockers)))
		if r.hop.toolListValues {
			for _, rel := range held {
				after := &unstructured.Unstructured{Object: runtime.DeepCopyJSON(rel.obj.Object)}
				_ = unstructured.SetNestedMap(after.Object, rel.rewritten, "spec", "values")
				rel.report.Diff = manifestDiff(rel.obj, after)
			}
		}
	}
}

// heldWrites are the releases of src planned for a write that a hold
// applies to: a rename alone is written whatever the source does.
func heldWrites(src *source) []*release {
	var out []*release
	for _, rel := range src.releases {
		if rel.write && !rel.toolsOnly {
			out = append(out, rel)
		}
	}
	return out
}

// holdUnmovable keeps, on the 2.x -> 3.x path, the releases of a source this
// run cannot move (pinned by tag or digest, GitOps-owned, external or the
// platform's) on their values: the chart it serves refuses the new ones, so new
// values under a source left where it is would fail every render until someone
// moved it. They are reported pending with the diff. An organization's
// source is not held: the agent-platform-operator moves it once the report
// marks the namespace ready (OrganizationReadyAnnotation), so its releases
// are written first. Until the operator follows, their upgrade on the 2.x
// chart fails and each keeps its deployed revision, which still asks.
func (r *Runner) holdUnmovable(st *nsState) {
	if !r.hop.toolListValues {
		return
	}
	for _, src := range st.sources {
		why := ""
		switch {
		case src.org:
			continue
		case src.platform:
			why = "the Agent Platform's"
		case src.gitops || src.external:
			why = "owned by git"
		case src.semver == "":
			why = "pinned by tag or digest"
		}
		if why == "" {
			continue
		}
		for _, rel := range src.releases {
			if !rel.write || rel.toolsOnly {
				continue
			}
			rel.write, rel.onTarget = false, false
			rel.report.Action = ActionPending
			rel.report.Reason = fmt.Sprintf("held: this run cannot move its chart source %s/%s (%s), and the chart it serves refuses the new values: apply the diff together with the move of the source to %s", src.ns, src.name, why, r.opts.TargetSemver)
			after := &unstructured.Unstructured{Object: runtime.DeepCopyJSON(rel.obj.Object)}
			_ = unstructured.SetNestedMap(after.Object, rel.rewritten, "spec", "values")
			rel.report.Diff = manifestDiff(rel.obj, after)
		}
	}
}

// holdReleases turns the planned writes of a source's releases into pending
// ones with reason; a rename alone is not held.
func holdReleases(src *source, reason string) {
	for _, rel := range src.releases {
		if !rel.write || rel.toolsOnly {
			continue
		}
		rel.write, rel.onTarget = false, false
		rel.report.Action = ActionPending
		rel.report.Reason = reason
	}
}

// writeRelease writes a planned rewrite; a dry run only says it would.
func (r *Runner) writeRelease(ctx context.Context, st *nsState, dyn dynamic.Interface, rel *release) {
	rep := rel.report
	if r.opts.DryRun {
		rep.Reason = "dry run: would be written"
		return
	}
	to := r.hop.to
	written, err := updateOnConflict(ctx, dyn.Resource(r.helmReleaseGVR()).Namespace(rel.ns), rel.name, func(hr *unstructured.Unstructured) error {
		if current, _, _ := unstructured.NestedMap(hr.Object, "spec", "values"); !reflect.DeepEqual(orEmpty(current), rel.values) {
			return errors.New("spec.values changed since they were read; the next run rewrites the current values")
		}
		if to == 1 {
			removeDriftIgnore(hr)
		}
		return unstructured.SetNestedMap(hr.Object, rel.rewritten, "spec", "values")
	})
	if err != nil {
		rel.onTarget = false
		rep.Action, rep.Reason = ActionFailed, fmt.Sprintf("update refused: %v", err)
		st.fail(fmt.Errorf("update HelmRelease %s: %w", rel.id(), err))
		return
	}
	rel.version = ReleaseVersion{UID: string(written.GetUID()), Generation: written.GetGeneration()}
	st.report.Changed = true
	r.log.Info("release rewritten", "release", rel.id(), "path", r.hop.String(), "removed", rep.Changes.Removed, "renamed", rep.Changes.Renamed, "skills", len(rep.Changes.Skills), "toolSelectors", rep.Changes.ToolSelectors)
}

func nilIfEmpty(c *ValueChanges) *ValueChanges {
	if c.Empty() {
		return nil
	}
	return c
}

// moveSource moves one agent-chart OCIRepository to the target range: last,
// only when every release it serves is on target values and the registry has
// a version in the range; a GitOps-owned or external source gets the diff.
func (r *Runner) moveSource(ctx context.Context, st *nsState, dyn dynamic.Interface, src *source, chartAvailable bool) *SourceReport {
	rep := &SourceReport{Name: src.name, Namespace: src.ns, From: src.semver, To: r.opts.TargetSemver,
		FromSemverFilter: src.semverFilter, ToSemverFilter: r.targetFilter(src)}
	switch {
	case src.org:
		rep.Ownership = OwnershipOrganization
	case src.platform:
		rep.Ownership = OwnershipPlatform
	case src.external:
		rep.Ownership = OwnershipExternal
	case src.gitops:
		rep.Ownership = OwnershipGitOps
	default:
		rep.Ownership = OwnershipHelmRelease
	}
	if src.semver == r.opts.TargetSemver && src.semverFilter == rep.ToSemverFilter {
		rep.Action, rep.Reason = ActionUnchanged, "already on the target range"
		return rep
	}
	if src.org {
		rep.Action, rep.Reason = ActionUnchanged, fmt.Sprintf("the agent-platform-operator's, never moved by this command: the operator moves it to the platform's range once the namespace's report carries %s (every release there on %d.x values)", OrganizationReadyAnnotation, r.hop.to)
		return rep
	}
	moved := &unstructured.Unstructured{Object: runtime.DeepCopyJSON(src.obj.Object)}
	r.setTargetRef(moved, rep.ToSemverFilter)
	if src.gitops || src.external || src.platform {
		rep.Action, rep.Diff = ActionDiff, manifestDiff(src.obj, moved)
		rep.Reason = "never written by this command: move the range in the owning repository together with its releases' values"
		if src.gitops {
			rep.Reason = fmt.Sprintf("%s, never written by this command: move the range in the owning repository together with its releases' values", src.gitopsVia)
		}
		if src.platform {
			rep.Reason = "never written by this command: it, or a release it serves, ships with the Agent Platform and moves with the platform release"
		}
		return rep
	}
	if src.semver == "" {
		rep.Action, rep.Reason = SourceNotMoved, "spec.ref carries no semver range (a tag or digest pin); move it by hand"
		return rep
	}
	if !chartAvailable {
		rep.Action, rep.Reason = SourceNotMoved, fmt.Sprintf("the registry has no version of the chart in %s yet", r.opts.TargetSemver)
		return rep
	}
	var blockers []string
	for _, rel := range src.releases {
		if !rel.onTarget {
			blockers = append(blockers, fmt.Sprintf("%s (%s)", rel.id(), rel.report.Action))
		}
	}
	if len(blockers) > 0 {
		rep.Action, rep.Reason = SourceNotMoved, fmt.Sprintf("releases not on %d.x values yet: %s", r.hop.to, join(blockers))
		return rep
	}
	rep.Action = SourceMoved
	if r.opts.DryRun {
		rep.Reason = "dry run: would be moved"
		return rep
	}
	if _, err := updateOnConflict(ctx, dyn.Resource(r.ociRepositoryGVR()).Namespace(src.ns), src.name, func(o *unstructured.Unstructured) error {
		r.setTargetRef(o, rep.ToSemverFilter)
		return nil
	}); err != nil {
		rep.Action, rep.Reason = SourceNotMoved, fmt.Sprintf("update refused: %v", err)
		st.fail(fmt.Errorf("update OCIRepository %s/%s: %w", src.ns, src.name, err))
		return rep
	}
	src.semver, src.semverFilter = r.opts.TargetSemver, rep.ToSemverFilter
	st.report.Changed = true
	r.log.Info("chart source moved", "source", src.ns+"/"+src.name, "from", rep.From, "to", rep.To)
	return rep
}

// targetFilter is the tag filter src moves to: the target's, else its own.
func (r *Runner) targetFilter(src *source) string {
	if r.opts.TargetSemverFilter == nil {
		return src.semverFilter
	}
	return *r.opts.TargetSemverFilter
}

// setTargetRef sets the target range and the tag filter on an OCIRepository of
// the agent chart; an empty filter removes the source's.
func (r *Runner) setTargetRef(o *unstructured.Unstructured, filter string) {
	setRef(o, r.opts.TargetSemver, filter)
}

// setRef sets an OCIRepository's range and tag filter; an empty filter
// removes the source's.
func setRef(o *unstructured.Unstructured, semver, filter string) {
	_ = unstructured.SetNestedField(o.Object, semver, "spec", "ref", "semver")
	if filter == "" {
		unstructured.RemoveNestedField(o.Object, "spec", "ref", "semverFilter")
		return
	}
	_ = unstructured.SetNestedField(o.Object, filter, "spec", "ref", "semverFilter")
}

// updateOnConflict writes an object as a read-modify-write that survives a
// concurrent writer: mutate is applied to a fresh read on every attempt, so a
// Conflict from the API server — helm-controller or source-controller wrote the
// object's status between the read and the write — is retried instead of
// failing the object for this run. An error from mutate and any other error
// of the API server end the attempts at once.
func updateOnConflict(ctx context.Context, res dynamic.ResourceInterface, name string, mutate func(*unstructured.Unstructured) error) (*unstructured.Unstructured, error) {
	var written *unstructured.Unstructured
	err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		obj, err := res.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if err := mutate(obj); err != nil {
			return err
		}
		written, err = res.Update(ctx, obj, metav1.UpdateOptions{FieldManager: agents.FieldManager})
		return err
	})
	return written, err
}

// orEmpty is the values map of a release, never nil.
func orEmpty(values map[string]any) map[string]any {
	if values == nil {
		return map[string]any{}
	}
	return values
}

// ---- wait ---------------------------------------------------------------------

// wait decides whether the namespace may contract and names what is pending.
func (r *Runner) wait(ctx context.Context, st *nsState) {
	var pending []string
	for _, rel := range st.releases {
		switch rel.report.Action {
		case ActionPending, ActionFailed:
			pending = append(pending, fmt.Sprintf("release %s: %s", rel.id(), rel.report.Reason))
		case ActionDiff:
			if rel.toolsOnly {
				st.report.Warnings = append(st.report.Warnings, movedToolsDiffWarning(rel))
				continue
			}
			if rel.platform {
				pending = append(pending, fmt.Sprintf("release %s: ships with the Agent Platform; its rewrite (the diff in this report) comes with the platform release", rel.id()))
				continue
			}
			pending = append(pending, fmt.Sprintf("release %s: its rewrite (the diff in this report) is not applied in the owning repository yet", rel.id()))
		}
	}
	for _, src := range st.sources {
		if src.report.Action == SourceNotMoved || (src.report.Action == ActionDiff && !src.external && !src.platform) {
			pending = append(pending, fmt.Sprintf("chart source %s/%s: %s", src.ns, src.name, src.report.Reason))
		}
	}
	st.expandDone = len(pending) == 0
	if !st.expandDone {
		st.report.Pending = pending
		return
	}
	if !st.renderedServed {
		st.report.Pending = []string{fmt.Sprintf("the cluster does not serve %s yet: the kagent upgrade to the line chart %d.x renders for comes first", r.hop.rendered.GroupResource(), r.hop.to)}
		return
	}
	// Expand is done: is the platform caught up?
	for _, rel := range st.releases {
		if !r.releaseUpgraded(rel) {
			pending = append(pending, fmt.Sprintf("release %s is deployed from chart %q; waiting for Flux to upgrade it to %s%s", rel.id(), rel.report.ChartVersion, r.opts.TargetSemver, suspendedNote(rel.obj)))
			continue
		}
		name := rel.renderedName()
		rel.report.Template = &TemplateReport{Name: name}
		if !hasObject(st.rendered, name) {
			pending = append(pending, fmt.Sprintf("release %s is on chart %s but has not rendered %s %s/%s yet", rel.id(), rel.report.ChartVersion, r.hop.renderedKind, st.ns, name))
		}
	}
	for _, obj := range st.rendered {
		rep := r.renderedVerdict(ctx, st.ns, obj.GetName())
		for _, rel := range st.releases {
			if rel.report.Template != nil && rel.report.Template.Name == obj.GetName() {
				rel.report.Template = rep
			}
		}
		if rep.Verdict != agents.VerdictReady {
			pending = append(pending, fmt.Sprintf("%s %s/%s is %s: %s", r.hop.renderedKind, st.ns, obj.GetName(), rep.Verdict, rep.Summary))
		}
	}
	for _, l := range st.leftovers {
		if l.owner != nil {
			pending = append(pending, fmt.Sprintf("%s %s/%s is still rendered by release %s; Helm removes it when the release upgrades to chart %s", r.hop.leftoverKind, st.ns, l.obj.GetName(), l.owner.id(), r.opts.TargetSemver))
		}
	}
	st.report.Pending = pending
	st.gatePassed = len(pending) == 0
}

func (r *Runner) renderedVerdict(ctx context.Context, ns, name string) *TemplateReport {
	rep := &TemplateReport{Name: name, Exists: true}
	status, err := r.status.Status(ctx, agents.In(ns), name)
	if err != nil {
		rep.Verdict, rep.Summary = agents.VerdictUnknown, "status could not be read: "+err.Error()
		return rep
	}
	rep.Verdict, rep.Summary = status.Verdict, status.Summary
	return rep
}

// releaseUpgraded is true when the release's deployed chart is in the target
// range and, with a target filter, one of the tags it admits.
func (r *Runner) releaseUpgraded(rel *release) bool {
	return r.versionOnTarget(rel.report.ChartVersion)
}

// versionOnTarget is true when a deployed chart version is in the target
// range and, with a target filter, one of the tags it admits.
func (r *Runner) versionOnTarget(version string) bool {
	if r.filter != nil && !r.filter.MatchString(chartTag(version)) {
		return false
	}
	return versionInRange(version, r.opts.TargetSemver)
}

// chartTag is a deployed chart version without the OCI digest (@sha256:…) or
// build metadata Flux may append.
func chartTag(version string) string {
	v, _, _ := strings.Cut(version, "@")
	v, _, _ = strings.Cut(v, "+")
	return v
}

// versionInRange checks a deployed chart version against the range.
func versionInRange(version, constraint string) bool {
	parsed, err := semver.StrictNewVersion(chartTag(version))
	if err != nil {
		return false
	}
	c, err := semver.NewConstraint(constraint)
	if err != nil {
		return false
	}
	return c.Check(parsed)
}

// deployedChartVersion is the last deployed chart version (status.history,
// newest first), else the last attempted revision.
func deployedChartVersion(hr *unstructured.Unstructured) string {
	if history, found, _ := unstructured.NestedSlice(hr.Object, "status", "history"); found && len(history) > 0 {
		if entry, ok := history[0].(map[string]any); ok {
			if v, _ := entry["chartVersion"].(string); v != "" {
				return v
			}
		}
	}
	v, _, _ := unstructured.NestedString(hr.Object, "status", "lastAttemptedRevision")
	return v
}

func suspendedNote(hr *unstructured.Unstructured) string {
	if suspended, _, _ := unstructured.NestedBool(hr.Object, "spec", "suspend"); suspended {
		return " (the release is suspended: Flux will not act until it is resumed)"
	}
	return ""
}

func hasObject(objs []*unstructured.Unstructured, name string) bool {
	for _, obj := range objs {
		if obj.GetName() == name {
			return true
		}
	}
	return false
}

// ---- contract -----------------------------------------------------------------

// contract deletes the leftover agent objects of the old line in every
// namespace whose gate passed and, once every namespace passed, the hop's
// CRDs. Without a passed gate it only records whether the CRDs still exist.
func (r *Runner) contract(ctx context.Context, states []*nsState) {
	dyn := r.client.Dynamic()
	allPassed := true
	for _, st := range states {
		if !st.gatePassed {
			allPassed = false
		}
	}
	crds := r.contractCRDs(ctx, dyn, states, allPassed)
	for _, st := range states {
		st.crdsPresent = crdsPresent(crds)
		if !st.gatePassed {
			continue
		}
		rep := &ContractReport{AgentsDeleted: []string{}, CRDs: crds}
		for _, l := range st.leftovers {
			name := l.obj.GetName()
			if !r.opts.DryRun {
				if err := dyn.Resource(r.hop.leftover).Namespace(st.ns).Delete(ctx, name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
					l.report.Reason = "delete refused: " + err.Error()
					st.fail(fmt.Errorf("delete %s %s/%s: %w", r.hop.leftoverKind, st.ns, name, err))
					continue
				}
				st.report.Changed = true
			}
			l.report.Action = AgentDeleted
			l.report.Reason = fmt.Sprintf("leftover of the %d.x chart, deleted by the contract phase", r.hop.from)
			if r.opts.DryRun {
				l.report.Reason += " (dry run: would be deleted)"
			}
			rep.AgentsDeleted = append(rep.AgentsDeleted, name)
		}
		st.report.Contract = rep
	}
}

// contractCRDs deletes the hop's CRDs when allPassed (and none of the old
// line's agent objects is left in a namespace this run does not manage),
// else reports their state.
func (r *Runner) contractCRDs(ctx context.Context, dyn dynamic.Interface, states []*nsState, allPassed bool) []CRDReport {
	var (
		out   []CRDReport
		keep  string
		wrote bool
	)
	if len(r.hop.crds) == 0 {
		return nil
	}
	if allPassed && !r.hop.emptyCRDsOnly {
		keep = r.foreignLeftovers(ctx, dyn)
	}
	for _, name := range r.hop.crds {
		rep := CRDReport{Name: name}
		obj, err := dyn.Resource(crdGVR).Get(ctx, name, metav1.GetOptions{})
		var (
			held    string
			listErr error
		)
		if err == nil && allPassed && r.hop.emptyCRDsOnly {
			held, listErr = heldObjects(ctx, dyn, obj)
		}
		switch {
		case apierrors.IsNotFound(err):
			rep.Action = CRDAbsent
		case r.hop.emptyCRDsOnly && apierrors.IsForbidden(err):
			// The run's identity may hold no cluster-scoped right: the 0.x
			// CRDs then stay for an identity that may remove them.
			rep.Action, rep.Reason = CRDUnchecked, notPermitted
			r.log.Warn("0.x CRD not checked: not permitted", "crd", name, "error", err)
		case err != nil:
			rep.Action, rep.Reason = CRDKept, "could not be read: "+err.Error()
			for _, st := range states {
				st.fail(fmt.Errorf("get CustomResourceDefinition %s: %w", name, err))
			}
		case !allPassed:
			rep.Action, rep.Reason = CRDKept, "a managed namespace has not passed the wait gate yet"
		case apierrors.IsForbidden(listErr):
			rep.Action, rep.Reason = CRDUnchecked, notPermitted
			r.log.Warn("0.x CRD not checked: not permitted to list its objects", "crd", name, "error", listErr)
		case listErr != nil:
			// The CRD exists, so an unanswered list proves nothing about
			// its objects: it stays.
			rep.Action, rep.Reason = CRDKept, "its objects could not be listed, so it is kept: "+listErr.Error()
			if !apierrors.IsNotFound(listErr) {
				for _, st := range states {
					st.fail(fmt.Errorf("list the objects of CustomResourceDefinition %s: %w", name, listErr))
				}
			}
		case keep != "":
			rep.Action, rep.Reason = CRDKept, keep
		case held != "":
			rep.Action, rep.Reason = CRDKept, held
		case r.opts.DryRun:
			rep.Action, rep.Reason = CRDDeleted, "dry run: would be deleted"
		default:
			err := dyn.Resource(crdGVR).Delete(ctx, name, metav1.DeleteOptions{})
			if r.hop.emptyCRDsOnly && apierrors.IsForbidden(err) {
				rep.Action, rep.Reason = CRDUnchecked, notPermitted
				r.log.Warn("0.x CRD not deleted: not permitted", "crd", name, "error", err)
				break
			}
			if err != nil && !apierrors.IsNotFound(err) {
				rep.Action, rep.Reason = CRDKept, "delete refused: "+err.Error()
				for _, st := range states {
					st.fail(fmt.Errorf("delete CustomResourceDefinition %s: %w", name, err))
				}
				break
			}
			rep.Action, rep.Reason = CRDDeleted, "removed from the cluster; the objects of that kind went with it"
			if r.hop.emptyCRDsOnly {
				rep.Reason = "removed from the cluster; it held no object"
			}
			wrote = true
			r.log.Info("CRD deleted", "crd", name)
		}
		out = append(out, rep)
	}
	if wrote {
		for _, st := range states {
			st.report.Changed = true
		}
	}
	return out
}

// notPermitted is the reason of a CRD the run's identity may not read,
// list the objects of, or delete.
const notPermitted = "not permitted: removing the 0.x CRDs needs customresourcedefinitions get/delete and a cluster-wide list of their objects; it stays until an identity holding those runs migrate"

// heldObjects names the objects a CRD still holds, read through its storage
// version in every namespace, or "" when it holds none. A failed list,
// NotFound included (a CRD not yet Established), is an error: only an
// answered list proves the CRD empty.
func heldObjects(ctx context.Context, dyn dynamic.Interface, crd *unstructured.Unstructured) (string, error) {
	group, _, _ := unstructured.NestedString(crd.Object, "spec", "group")
	plural, _, _ := unstructured.NestedString(crd.Object, "spec", "names", "plural")
	versions, _, _ := unstructured.NestedSlice(crd.Object, "spec", "versions")
	version := ""
	for _, v := range versions {
		v, _ := v.(map[string]any)
		name, _ := v["name"].(string)
		served, _ := v["served"].(bool)
		storage, _ := v["storage"].(bool)
		if served && (version == "" || storage) {
			version = name
		}
	}
	if group == "" || plural == "" || version == "" {
		return "no served version to check for objects; it is kept", nil
	}
	gvr := schema.GroupVersionResource{Group: group, Version: version, Resource: plural}
	const shown = 10
	list, err := dyn.Resource(gvr).Namespace(metav1.NamespaceAll).List(ctx, metav1.ListOptions{Limit: shown})
	if err != nil {
		return "", fmt.Errorf("list %s: %w", gvr.GroupResource(), err)
	}
	if len(list.Items) == 0 {
		return "", nil
	}
	var names []string
	for i := range list.Items {
		o := &list.Items[i]
		names = append(names, strings.TrimPrefix(o.GetNamespace()+"/"+o.GetName(), "/"))
	}
	sort.Strings(names)
	if len(names) > shown || list.GetContinue() != "" {
		names = append(names[:min(len(names), shown)], "…")
	}
	return fmt.Sprintf("still holds %s/%s objects, which the CRD's deletion would take along: %s — remove or migrate them first", group, version, join(names)), nil
}

// foreignLeftovers names the old line's agent objects outside the managed
// namespaces — deleting the CRD would take them along — or "" when there are
// none or the cluster-wide read is not permitted (then the managed
// namespaces decide).
func (r *Runner) foreignLeftovers(ctx context.Context, dyn dynamic.Interface) string {
	list, err := dyn.Resource(r.hop.leftover).Namespace(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		if !apierrors.IsNotFound(err) {
			r.log.Warn("cluster-wide check for the old line's agent objects not possible; the managed namespaces decide", "resource", r.hop.leftover.GroupResource(), "error", err)
		}
		return ""
	}
	var foreign []string
	for i := range list.Items {
		if !r.managed(list.Items[i].GetNamespace()) {
			foreign = append(foreign, list.Items[i].GetNamespace()+"/"+list.Items[i].GetName())
		}
	}
	if len(foreign) == 0 {
		return ""
	}
	sort.Strings(foreign)
	return fmt.Sprintf("%s objects exist outside the managed namespaces and would vanish with the CRD: %s — manage those namespaces too, or remove the objects first", r.hop.leftoverKind, join(foreign))
}

// crdsPresent is true when a removed CRD still exists after this run.
func crdsPresent(crds []CRDReport) bool {
	for _, c := range crds {
		if c.Action == CRDKept || (c.Action == CRDDeleted && strings.HasPrefix(c.Reason, "dry run")) {
			return true
		}
	}
	return false
}

// ---- report -------------------------------------------------------------------

// finish folds the state into the report: rows, phase and summary.
func (st *nsState) finish(h *hop) {
	for _, rel := range st.releases {
		st.report.Releases = append(st.report.Releases, *rel.report)
	}
	for _, src := range st.sources {
		st.report.Sources = append(st.report.Sources, *src.report)
	}
	for _, l := range st.leftovers {
		st.report.Agents = append(st.report.Agents, *l.report)
	}
	st.report.Phase, st.report.Summary = st.phase(h)
}

func (st *nsState) phase(h *hop) (string, string) {
	counts := map[string]int{}
	for _, rel := range st.releases {
		counts[rel.report.Action]++
	}
	if !st.expandDone {
		return PhaseExpand, fmt.Sprintf("expand phase (%s): %d release(s) rewritten, %d unchanged, %d with a diff for the owning repository, %d pending, %d failed; %d item(s) gate the next phase",
			h, counts[ActionRewritten], counts[ActionUnchanged], counts[ActionDiff], counts[ActionPending], counts[ActionFailed], len(st.report.Pending))
	}
	contracted := st.report.Contract != nil && len(st.report.Contract.AgentsDeleted) > 0
	if len(st.leftovers) == 0 && !contracted && !st.crdsPresent && !crdsDeletedThisRun(st.report.Contract) && st.renderedServed {
		// Nothing of the old line is left: readiness gates nothing any more,
		// what the wait phase found is informational.
		summary := fmt.Sprintf("nothing left to migrate (%s): %d Generic-chart release(s) on %d.x values", h, len(st.releases), h.to)
		if h.hasLeftover() {
			summary += fmt.Sprintf(", no %s objects", h.leftoverKind)
		}
		switch {
		case crdsUnchecked(st.report.Contract):
			summary += ", the removed CRDs not checked (not permitted)"
		case len(h.crds) > 0:
			summary += ", none of the removed CRDs"
		}
		if len(st.report.Pending) > 0 {
			summary += fmt.Sprintf("; %d item(s) not Ready yet (see warnings)", len(st.report.Pending))
		}
		st.report.Warnings, st.report.Pending = append(st.report.Warnings, st.report.Pending...), nil
		return PhaseComplete, summary
	}
	if !st.gatePassed {
		return PhaseWait, fmt.Sprintf("expand done (%d release(s) on %d.x values); waiting for Flux and kagent: %d item(s) pending before the contract phase", len(st.releases), h.to, len(st.report.Pending))
	}
	deleted := 0
	if st.report.Contract != nil {
		for _, c := range st.report.Contract.CRDs {
			if c.Action == CRDDeleted {
				deleted++
			}
		}
	}
	summary := fmt.Sprintf("contract phase: %d %s object(s) deleted in the namespace", len(st.report.Contract.AgentsDeleted), h.leftoverKind)
	if len(h.crds) > 0 {
		summary += fmt.Sprintf(", %d of %d removed CRDs deleted", deleted, len(h.crds))
	}
	return PhaseContract, summary
}

func crdsUnchecked(c *ContractReport) bool {
	return c != nil && slices.ContainsFunc(c.CRDs, func(crd CRDReport) bool { return crd.Action == CRDUnchecked })
}

func crdsDeletedThisRun(c *ContractReport) bool {
	if c == nil {
		return false
	}
	for _, crd := range c.CRDs {
		if crd.Action == CRDDeleted {
			return true
		}
	}
	return false
}

// ---- helpers --------------------------------------------------------------------

func ownerOf(obj *unstructured.Unstructured) (name, namespace string) {
	labels := obj.GetLabels()
	return labels[agents.HelmReleaseNameLabel], labels[agents.HelmReleaseNamespaceLabel]
}

// gitOps is whether Flux applies a release or a chart source from git, so
// that this command never writes it.
type gitOps struct {
	owned bool
	// via says what applies it, for the report's reasons: the Kustomization
	// and, where the run found it, the repository, branch and path its file
	// lives in; or why its labels count although the run cannot confirm
	// them.
	via string
}

// gitOpsOf is the agent tools' rule (agents.ResolveFlux) for obj, read with
// dyn, the run's identity: obj's Flux labels count only when the
// Kustomization they name lists obj in its inventory. Forged labels, or
// labels that name another Kustomization's objects, leave obj to this
// command. Labels the run cannot confirm (the Kustomization is gone, has
// recorded no inventory yet, may not be read, or the read failed) keep obj
// unwritten, with the cause in via: Flux may apply it and undo a write. A
// read never fails the run.
func gitOpsOf(ctx context.Context, dyn dynamic.Interface, obj *unstructured.Unstructured) gitOps {
	read, err := agents.ResolveFlux(ctx, dyn, nil, obj, agents.OwnKustomization{})
	labels := obj.GetLabels()
	ks := labels[agents.KustomizationNamespaceLabel] + "/" + labels[agents.KustomizationNameLabel]
	switch {
	case agents.NotApplied(err):
		return gitOps{}
	case err == nil && read.Resolved:
		loc := read.Target.Location
		return gitOps{owned: true, via: fmt.Sprintf("applied by Flux Kustomization %s from %s, branch %s, path %q", ks, loc.Repository, loc.Branch, loc.Directory)}
	case err == nil:
		return gitOps{owned: true, via: "applied by Flux Kustomization " + ks}
	case read.Source != "":
		return gitOps{owned: true, via: read.Source}
	}
	return gitOps{owned: true, via: fmt.Sprintf("labelled as applied by Flux Kustomization %s, which this run cannot confirm (%v), so Flux may apply it", ks, err)}
}

func chartRefOf(hr *unstructured.Unstructured) *agents.ChartRef {
	ref, found, _ := unstructured.NestedMap(hr.Object, "spec", "chartRef")
	if !found {
		return nil
	}
	out := &agents.ChartRef{}
	out.Kind, _ = ref["kind"].(string)
	out.Name, _ = ref["name"].(string)
	out.Namespace, _ = ref["namespace"].(string)
	return out
}

func orDefault(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
