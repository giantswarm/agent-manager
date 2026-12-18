package agents

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/giantswarm/agent-manager/internal/kagent"
	apiv1alpha1 "github.com/giantswarm/agent-manager/internal/kagent/gen/kagent/api/v1alpha1"
	"github.com/giantswarm/agent-manager/internal/oci"
	"github.com/giantswarm/agent-manager/internal/toolchainmanager"
)

// A toolchain is a named set of tools published as its own OCI image,
// <repository>/<name>:<version> (`latest` the newest), which kagent mounts
// read-only at /opt/kagent/tools/<name> into one Session's actor beside its
// Harness's unchanged image. start_session names a Session's toolchains with
// their versions; one that names none gets the agent's default toolchains,
// kept as DefaultToolchainsAnnotation in the chart's annotations value, the
// way the default workspace is. Each version is resolved to its digest when
// the Session starts, and the Session keeps it. The image declares what it
// is in its labels: its name, the Harness runtimes it serves, and the egress
// origins its tools need, which the Session's actor reaches beside its
// agent's. A toolchain that does not declare the agent's runtime is refused
// before the Session is created. An agent without default toolchains, one
// created before they existed among them, starts with ImplicitDefaultToolchain
// when the installation publishes toolchains, as far as it resolves: the
// Harness images carry no gh of their own.

// ImplicitDefaultToolchain is the default toolchain of an agent that names
// none, at its newest version.
const ImplicitDefaultToolchain = "github"

// DefaultToolchainsAnnotation lists the agent's default toolchains,
// comma-separated name[@version] entries, on the Agent object through the
// chart's annotations value. Set only by defaultToolchains.
const DefaultToolchainsAnnotation = "agent-platform.giantswarm.io/default-toolchains"

// The labels a toolchain image declares itself with.
const (
	ToolchainNameLabel      = "io.giantswarm.toolchain.name"
	ToolchainHarnessesLabel = "io.giantswarm.toolchain.harnesses"
	ToolchainEgressLabel    = "io.giantswarm.toolchain.egress"
)

const (
	// latestToolchainVersion is the version of a toolchain named without one.
	latestToolchainVersion = "latest"
	// MaxToolchains bounds a Session's toolchains, as kagent bounds its tool
	// images.
	MaxToolchains = 16
	// maxToolchainEgress bounds a toolchain's origins, as kagent bounds a
	// tool image's.
	maxToolchainEgress = 32
	// maxToolchainFallbacks bounds the older versions one start tries for a
	// toolchain named without a version whose origin the kagent controller
	// refuses.
	maxToolchainFallbacks = 3
)

var (
	// toolchainNamePattern is kagent's rule for a tool image's name, the
	// directory it is mounted at.
	toolchainNamePattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,56}[a-z0-9])?$`)
	// toolchainVersionPattern is an OCI tag.
	toolchainVersionPattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,127}$`)
)

// ToolchainRegistry reads toolchain images: the digest a tag resolves to and
// an image's labels (oci.Registry).
type ToolchainRegistry interface {
	ManifestDigest(ctx context.Context, ref oci.Reference, tag string) (string, error)
	ImageLabels(ctx context.Context, ref oci.Reference, digest string) (map[string]string, error)
}

// ToolchainCatalog is the toolchain-manager's list of the offered
// toolchains, asked as the caller whose IdP token bearer is
// (toolchainmanager.Client).
type ToolchainCatalog interface {
	Offered(ctx context.Context, bearer string, names ...string) (map[string]toolchainmanager.Offer, error)
}

// ToolchainSource is where the installation's toolchains are published: the
// main source's repository <name> is appended to, and the registry client
// every source is read with. A toolchain the toolchain-manager lists is read
// from the image of the source that offers it, which may be another
// registry.
type ToolchainSource struct {
	Repository oci.Reference
	Registry   ToolchainRegistry
}

// Toolchain is a toolchain resolved for a Session: the version it was named
// with, the digest-pinned image kagent mounts and the origins it declares.
type Toolchain struct {
	Name string `json:"name"`
	// Version is the version the toolchain was named with; empty for a
	// session a retried start answers, created with another resolution.
	Version string   `json:"version,omitempty"`
	Image   string   `json:"image"`
	Egress  []string `json:"egress,omitempty"`

	fallback *toolchainFallback
}

// toolchainFallback is what a toolchain named without a version may start
// with instead when the kagent controller refuses an egress origin of the
// version picked: the older versions the toolchain-manager lists, newest
// first, and the images it lists for each. what prefixes every refusal.
type toolchainFallback struct {
	what   string
	older  []string
	images map[string][]string
}

// toolchainRef is a toolchain as a request names it: name[@version]. listed
// is the version of the toolchain-manager's list it stands for, once
// checked, and repository the repository of the source that offers it; nil
// is the main source's.
type toolchainRef struct {
	name, version string
	listed        string
	repository    *oci.Reference
	fallback      *toolchainFallback
}

func (r toolchainRef) String() string {
	if r.version == "" {
		return r.name
	}
	return r.name + "@" + r.version
}

// parseToolchains reads name[@version] entries: what start_session and an
// agent's defaults name. what prefixes every refusal.
func parseToolchains(what string, entries []string) ([]toolchainRef, error) {
	if len(entries) > MaxToolchains {
		return nil, invalidf("%s: at most %d toolchains, got %d", what, MaxToolchains, len(entries))
	}
	out := make([]toolchainRef, 0, len(entries))
	for _, entry := range entries {
		name, version, hasVersion := strings.Cut(strings.TrimSpace(entry), "@")
		if !toolchainNamePattern.MatchString(name) {
			return nil, invalidf("%s: %q: want name[@version], the name lower-case letters, digits and dashes (at most 58)", what, entry)
		}
		if hasVersion && !toolchainVersionPattern.MatchString(version) {
			return nil, invalidf("%s: %q: the version is no image tag", what, entry)
		}
		if slices.ContainsFunc(out, func(r toolchainRef) bool { return r.name == name }) {
			return nil, invalidf("%s: toolchain %s is named twice", what, name)
		}
		out = append(out, toolchainRef{name: name, version: version})
	}
	return out, nil
}

// ValidateDefaultToolchains checks an agent's default toolchains' form; the
// registry's answer is checkDefaultToolchains'.
func ValidateDefaultToolchains(entries []string, target Target) error {
	if len(entries) == 0 {
		return nil
	}
	if target.IsSet() {
		return invalidf("defaultToolchains: Sessions start only on agents of the installation's own cluster, so an agent on a workload cluster has no default toolchains")
	}
	_, err := parseToolchains("defaultToolchains", entries)
	return err
}

// refuseDefaultToolchainsAnnotation refuses the annotation passed through
// annotations with a value other than current.
func refuseDefaultToolchainsAnnotation(requested map[string]string, current string) error {
	if v, ok := requested[DefaultToolchainsAnnotation]; ok && v != current {
		return invalidf("annotation %s is set by defaultToolchains", DefaultToolchainsAnnotation)
	}
	return nil
}

// splitList reads a comma-separated list, empty entries dropped.
func splitList(v string) []string {
	var out []string
	for _, item := range strings.Split(v, ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	return out
}

// defaultToolchainsOf reads the default toolchains from the chart's values.
func defaultToolchainsOf(values map[string]any) []string {
	annotations, _ := values["annotations"].(map[string]any)
	v, _ := annotations[DefaultToolchainsAnnotation].(string)
	return splitList(v)
}

// setDefaultToolchains records entries in the chart's annotations value;
// none removes it.
func setDefaultToolchains(values map[string]any, entries []string) {
	annotations, _ := values["annotations"].(map[string]any)
	if len(entries) == 0 {
		if annotations != nil {
			delete(annotations, DefaultToolchainsAnnotation)
			if len(annotations) == 0 {
				delete(values, "annotations")
			}
		}
		return
	}
	if annotations == nil {
		annotations = map[string]any{}
	}
	trimmed := make([]string, len(entries))
	for i, e := range entries {
		trimmed[i] = strings.TrimSpace(e)
	}
	annotations[DefaultToolchainsAnnotation] = strings.Join(trimmed, ",")
	values["annotations"] = annotations
}

// mergeDefaultToolchains carries the default toolchains of before into after,
// or the ones upd sets (an empty list removes them). annotations never change
// them.
func mergeDefaultToolchains(before, after map[string]any, upd Update) error {
	current := defaultToolchainsOf(before)
	if upd.Annotations != nil {
		if err := refuseDefaultToolchainsAnnotation(*upd.Annotations, strings.Join(current, ",")); err != nil {
			return err
		}
	}
	next := current
	if upd.DefaultToolchains != nil {
		next = *upd.DefaultToolchains
		if err := ValidateDefaultToolchains(next, upd.Target); err != nil {
			return err
		}
	}
	setDefaultToolchains(after, next)
	return nil
}

var errToolchainsUnsupported = fmt.Errorf("%w: this installation publishes no toolchains (--toolchain-repository)", ErrUnsupported)

// resolveToolchains resolves each toolchain to its digest-pinned image and
// checks that it declares runtime, the agent's Harness runtime. harness names
// the Harness in refusals.
func (s *Service) resolveToolchains(ctx context.Context, harness, runtime string, refs []toolchainRef) ([]Toolchain, error) {
	if len(refs) == 0 {
		return nil, nil
	}
	src := s.cfg.Toolchains
	if src == nil {
		return nil, errToolchainsUnsupported
	}
	out := make([]Toolchain, 0, len(refs))
	for _, ref := range refs {
		version := orDefault(ref.version, latestToolchainVersion)
		repo := src.repositoryOf(ref.name)
		if ref.repository != nil {
			repo = *ref.repository
		}
		image := oci.ImageReference{Reference: repo, Tag: version}
		digest, err := src.Registry.ManifestDigest(ctx, repo, version)
		if errors.Is(err, oci.ErrNotFound) {
			return nil, invalidf("toolchain %s: version %s is not published (%s/%s:%s)", ref.name, version, repo.Host, repo.Repository, version)
		}
		if err != nil {
			return nil, fmt.Errorf("toolchain %s@%s could not be resolved to a digest: %w", ref.name, version, err)
		}
		image.Digest = digest
		labels, err := src.Registry.ImageLabels(ctx, repo, digest)
		if err != nil {
			return nil, fmt.Errorf("toolchain %s@%s: its labels could not be read: %w", ref.name, version, err)
		}
		if declared := labels[ToolchainNameLabel]; declared != ref.name {
			return nil, invalidf("toolchain %s@%s: %s is no toolchain image of that name (label %s is %q)", ref.name, version, image.Pinned(), ToolchainNameLabel, declared)
		}
		if serves := splitList(labels[ToolchainHarnessesLabel]); !slices.Contains(serves, runtime) {
			return nil, invalidf("toolchain %s@%s does not fit Harness %s: it serves %s, and the Harness runs %s (%s)", ref.name, version, harness, listOrNone(serves), runtime, runtimeLabel(runtime))
		}
		egress := splitList(labels[ToolchainEgressLabel])
		if len(egress) > maxToolchainEgress {
			return nil, invalidf("toolchain %s@%s declares %d egress origins, more than %d", ref.name, version, len(egress), maxToolchainEgress)
		}
		out = append(out, Toolchain{Name: ref.name, Version: orDefault(ref.listed, version), Image: image.Pinned(), Egress: egress, fallback: ref.fallback})
	}
	return out, nil
}

// repositoryOf is toolchain name's repository in the main source.
func (src *ToolchainSource) repositoryOf(name string) oci.Reference {
	repo := src.Repository
	repo.Repository += "/" + name
	return repo
}

// checkDefaultToolchains refuses default toolchains of values that are not
// published or do not fit the Harness, at write time. Without a toolchain
// source the defaults are refused as unsupported.
func (s *Service) checkDefaultToolchains(ctx context.Context, harness, runtime string, values map[string]any) error {
	entries := defaultToolchainsOf(values)
	if len(entries) == 0 {
		return nil
	}
	refs, err := parseToolchains("defaultToolchains", entries)
	if err != nil {
		return err
	}
	if _, err := s.resolveToolchains(ctx, harness, runtime, refs); err != nil {
		if isDomainError(err) {
			return fmt.Errorf("defaultToolchains: %w", err)
		}
		return err
	}
	return nil
}

// sessionToolchains resolves the toolchains a start names, else the agent's
// defaults, else the implicit default, unless noToolchains: the tool images
// CreateSession is given. Each is held to the toolchain-manager's list, as
// the caller whose IdP token is token. The implicit default never fails a
// start: what keeps it out is the warning, and the Session starts without.
func (s *Service) sessionToolchains(ctx context.Context, token string, ref kagent.Ref, named []string, noToolchains bool) ([]Toolchain, string, error) {
	if noToolchains && len(named) > 0 {
		return nil, "", invalidf("toolchains and noToolchains exclude each other")
	}
	if noToolchains {
		return nil, "", nil
	}
	what := "toolchains"
	if len(named) == 0 {
		defaults, err := s.defaultToolchainsOfAgent(ctx, ref.Namespace, ref.Name)
		if err != nil {
			return nil, "", err
		}
		if len(defaults) == 0 {
			return s.implicitToolchains(ctx, token, ref)
		}
		named, what = defaults, "the agent's defaultToolchains"
	}
	toolchains, err := s.resolveSessionToolchains(ctx, token, ref, what, named)
	return toolchains, "", err
}

// implicitToolchains resolves ImplicitDefaultToolchain for a Session of an
// agent without default toolchains; none, with the reason as the warning,
// when it does not resolve, and none without one when the installation
// publishes no toolchains.
func (s *Service) implicitToolchains(ctx context.Context, token string, ref kagent.Ref) ([]Toolchain, string, error) {
	if s.cfg.Toolchains == nil {
		return nil, "", nil
	}
	toolchains, err := s.resolveSessionToolchains(ctx, token, ref, "the default toolchain", []string{ImplicitDefaultToolchain})
	if err != nil {
		s.log.WarnContext(ctx, "session starts without the default toolchain", UserAttr(ctx), "agent", ref.Tenant(), "toolchain", ImplicitDefaultToolchain, "error", err)
		return nil, fmt.Sprintf("started without toolchain %s, the default of an agent without defaultToolchains: %s", ImplicitDefaultToolchain, strings.TrimPrefix(err.Error(), ErrInvalid.Error()+": ")), nil
	}
	return toolchains, "", nil
}

// effectiveDefaultToolchains reports ImplicitDefaultToolchain as the default
// toolchains of an agent without them that Sessions start on, when the
// installation publishes toolchains.
func (s *Service) effectiveDefaultToolchains(a *Agent) {
	if len(a.DefaultToolchains) > 0 || a.IsSet() || s.cfg.Toolchains == nil {
		return
	}
	a.DefaultToolchains, a.DefaultToolchainsImplicit = []string{ImplicitDefaultToolchain}, true
}

// resolveSessionToolchains resolves named, held to the toolchain-manager's
// list, for a Session of agent ref; what prefixes every refusal.
func (s *Service) resolveSessionToolchains(ctx context.Context, token string, ref kagent.Ref, what string, named []string) ([]Toolchain, error) {
	refs, err := parseToolchains(what, named)
	if err != nil {
		return nil, err
	}
	harness, runtime, err := s.agentHarness(ctx, ref)
	if err != nil {
		return nil, err
	}
	if refs, err = s.offeredToolchains(ctx, token, what, refs); err != nil {
		return nil, err
	}
	return s.resolveToolchains(ctx, harness, runtime, refs)
}

// offeredToolchains holds each toolchain to the versions the
// toolchain-manager lists for the caller: a named version must be listed,
// and none names the newest listed, keeping the older ones as its fallback
// (createSessionFallingBack). The version becomes its image tag,
// X.Y.Z of the listed vX.Y.Z, read from the repository of the source that
// offers it (offeredRepository). A toolchain or a version not listed,
// deprecated or never published, starts nothing. Without a catalog the refs
// stand as named.
func (s *Service) offeredToolchains(ctx context.Context, token, what string, refs []toolchainRef) ([]toolchainRef, error) {
	catalog := s.cfg.ToolchainCatalog
	if catalog == nil || len(refs) == 0 {
		return refs, nil
	}
	names := make([]string, 0, len(refs))
	for _, ref := range refs {
		names = append(names, ref.name)
	}
	offers, err := catalog.Offered(ctx, token, names...)
	var grant *toolchainmanager.GrantRequiredError
	var challenge *toolchainmanager.AuthRequiredError
	switch {
	case errors.As(err, &grant):
		return nil, authRequiredf("%s: the toolchain-manager reads the offered toolchains as you: %s", what, grant.Message)
	case errors.As(err, &challenge):
		return nil, authRequiredf("%s: sign in to muster server %s first%s (the toolchain-manager's sign-in, not agent-manager's)", what, challenge.Server, linkSuffix(challenge.LoginURL))
	case err != nil:
		return nil, fmt.Errorf("%s: the toolchain-manager's list could not be read: %w", what, err)
	}
	out := slices.Clone(refs)
	for i, ref := range out {
		offer := offers[ref.name]
		if len(offer.Versions) == 0 {
			return nil, invalidf("%s: toolchain %s is not offered: the toolchain-manager's list_toolchains lists the offered toolchains", what, ref.name)
		}
		listed := offer.Versions[0]
		if (ref.version == "" || ref.version == latestToolchainVersion) && len(offer.Versions) > 1 {
			out[i].fallback = &toolchainFallback{what: what, older: slices.Clone(offer.Versions[1:]), images: offer.Images}
		}
		if ref.version != "" && ref.version != latestToolchainVersion {
			listed = "v" + strings.TrimPrefix(ref.version, "v")
			if !slices.Contains(offer.Versions, listed) {
				return nil, invalidf("%s: toolchain %s: version %s is not offered (deprecated, or never published); offered: %s", what, ref.name, ref.version, strings.Join(offer.Versions, ", "))
			}
		}
		out[i].version, out[i].listed = strings.TrimPrefix(listed, "v"), listed
		if out[i].repository, err = s.offeredRepository(what, ref.name, listed, offer.Images[listed]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// offeredRepository is the repository version listed of toolchain name is
// read from (what prefixes every refusal): that of the image the one source publishing it lists.
// A version two sources publish is
// the main source's when it is one of them, else refused: which image would
// start is not the caller's to guess.
func (s *Service) offeredRepository(what, name, listed string, images []string) (*oci.Reference, error) {
	repos := make([]oci.Reference, 0, len(images))
	for _, image := range images {
		ref, err := oci.ParseImageReference(image)
		if err != nil || ref.Name() != name || ref.Tag != strings.TrimPrefix(listed, "v") {
			return nil, fmt.Errorf("%s: toolchain %s %s: the toolchain-manager lists the image %q, not <registry>/%s:%s", what, name, listed, image, name, strings.TrimPrefix(listed, "v"))
		}
		repos = append(repos, ref.Reference)
	}
	switch {
	case len(repos) == 0:
		return nil, fmt.Errorf("%s: toolchain %s %s: the toolchain-manager listed no image", what, name, listed)
	case len(repos) == 1:
		return &repos[0], nil
	}
	if src := s.cfg.Toolchains; src != nil {
		if main := src.repositoryOf(name); slices.Contains(repos, main) {
			return &main, nil
		}
	}
	return nil, invalidf("%s: toolchain %s: version %s is published by more than one source (%s): it starts from none of them", what, name, listed, strings.Join(images, ", "))
}

// defaultToolchainsOfAgent is the default toolchains of the agent as its
// Agent object carries them; none for an agent without them or without an
// object.
func (s *Service) defaultToolchainsOfAgent(ctx context.Context, namespace, name string) ([]string, error) {
	st, err := s.site(ctx, In(namespace))
	if err != nil {
		return nil, err
	}
	obj, err := s.getAgentObject(ctx, st.agent, namespace, name)
	if err != nil || obj == nil {
		return nil, err
	}
	return splitList(obj.GetAnnotations()[DefaultToolchainsAnnotation]), nil
}

// agentHarness is the Harness the agent's Agent object runs on, with its
// runtime.
func (s *Service) agentHarness(ctx context.Context, ref kagent.Ref) (string, string, error) {
	st, err := s.site(ctx, In(ref.Namespace))
	if err != nil {
		return "", "", err
	}
	obj, err := s.getAgentObject(ctx, st.agent, ref.Namespace, ref.Name)
	if err != nil {
		return "", "", err
	}
	if obj == nil {
		return "", "", notFoundf("agent %s has no Agent object, so its Harness is not known", ref.Tenant())
	}
	name, _, _ := unstructured.NestedString(obj.Object, "spec", "harnessRef", "name")
	harness, h, err := s.harnessFor(ctx, st.agent, ref.Namespace, name)
	return harness, harnessRuntime(h), err
}

// toolImages is the toolchains as kagent's CreateSession takes them.
func toolImages(toolchains []Toolchain) []*apiv1alpha1.SessionToolImage {
	if len(toolchains) == 0 {
		return nil
	}
	out := make([]*apiv1alpha1.SessionToolImage, 0, len(toolchains))
	for _, t := range toolchains {
		out = append(out, &apiv1alpha1.SessionToolImage{Name: t.Name, Oci: t.Image, EgressDestinations: t.Egress})
	}
	return out
}

// mountedToolchains is the toolchains a created session mounts, as the
// controller recorded them: a retried start answers the session the first
// attempt created, whose digests stand even when a version moved since.
// False when the controller recorded none of the requested ones, the answer
// of one without session tool images, which creates the session without.
func mountedToolchains(session *apiv1alpha1.Session, requested []Toolchain) ([]Toolchain, bool) {
	if len(requested) == 0 {
		return nil, true
	}
	got := session.GetToolImages()
	if len(got) == 0 {
		return nil, false
	}
	out := make([]Toolchain, 0, len(got))
	for _, image := range got {
		t := Toolchain{Name: image.GetName(), Image: image.GetOci(), Egress: image.GetEgressDestinations()}
		if i := slices.IndexFunc(requested, func(r Toolchain) bool { return r.Name == t.Name && r.Image == t.Image }); i >= 0 {
			t.Version = requested[i].Version
		}
		out = append(out, t)
	}
	return out, true
}

// refusedEgressPattern matches the kagent controller's refusal of a tool
// image that names an egress origin outside the controller's allowlist
// (KAGENT_SESSION_TOOL_IMAGE_EGRESS_ORIGINS). kagent answers it as
// InvalidArgument with no reason of its own, so the message is matched
// until it carries one.
var refusedEgressPattern = regexp.MustCompile(`tool image "([^"]+)" names egress origin "([^"]+)", which this controller does not allow`)

// refusedEgress is the tool image and the origin of a CreateSession the
// kagent controller refused for an egress origin it does not allow.
func refusedEgress(err error) (tool, origin string, ok bool) {
	st, isStatus := status.FromError(err)
	if err == nil || !isStatus || st.Code() != codes.InvalidArgument {
		return "", "", false
	}
	m := refusedEgressPattern.FindStringSubmatch(st.Message())
	if m == nil {
		return "", "", false
	}
	return m[1], m[2], true
}

// createSessionFallingBack is createSession, except when the kagent
// controller refuses an egress origin of a toolchain named without a
// version: the start is repeated with the toolchain's next older listed
// version, at most maxToolchainFallbacks times per toolchain, and each step
// back is a warning. The controller checks a request's tool images before
// it records the request id, so the repeat keeps it. A toolchain named with
// a version, or one with no older version left, keeps the refusal.
func (s *Service) createSessionFallingBack(ctx context.Context, token string, create kagent.SessionCreate, toolchains []Toolchain) (*apiv1alpha1.Session, []Toolchain, []string, error) {
	var warnings []string
	tried := map[string]int{}
	harness, runtime := "", ""
	for {
		session, err := s.createSession(ctx, token, create)
		tool, origin, refused := refusedEgress(err)
		if !refused {
			return session, toolchains, warnings, err
		}
		i := slices.IndexFunc(toolchains, func(t Toolchain) bool { return t.Name == tool })
		if i < 0 || toolchains[i].fallback == nil || tried[tool] >= maxToolchainFallbacks {
			return nil, toolchains, warnings, err
		}
		tried[tool]++
		if harness == "" {
			var herr error
			if harness, runtime, herr = s.agentHarness(ctx, create.Agent); herr != nil {
				return nil, toolchains, warnings, err
			}
		}
		refusedVersion := toolchains[i].Version
		older, oerr := s.olderToolchain(ctx, harness, runtime, toolchains[i])
		if oerr != nil {
			s.log.WarnContext(ctx, "no older version of the toolchain to fall back to", UserAttr(ctx), "agent", create.Agent.Tenant(), "toolchain", tool, "version", refusedVersion, "origin", origin, "error", oerr)
			return nil, toolchains, warnings, err
		}
		s.log.WarnContext(ctx, "toolchain falls back to an older version: the kagent controller does not allow one of its egress origins", UserAttr(ctx), "agent", create.Agent.Tenant(), "toolchain", tool, "refused", refusedVersion, "origin", origin, "version", older.Version)
		warnings = append(warnings, fmt.Sprintf("toolchain %s %s names egress origin %s, which this installation's kagent controller does not allow: started with %s instead", tool, refusedVersion, origin, older.Version))
		toolchains = slices.Clone(toolchains)
		toolchains[i] = older
		create.ToolImages = toolImages(toolchains)
	}
}

// olderToolchain resolves the newest of t's fallback versions that resolves
// for the Harness, keeping the ones older still as its own fallback. An
// error when none does.
func (s *Service) olderToolchain(ctx context.Context, harness, runtime string, t Toolchain) (Toolchain, error) {
	fb := t.fallback
	if fb == nil || len(fb.older) == 0 {
		return Toolchain{}, invalidf("toolchain %s: no older version is offered", t.Name)
	}
	var last error
	for i, listed := range fb.older {
		repo, err := s.offeredRepository(fb.what, t.Name, listed, fb.images[listed])
		if err != nil {
			last = err
			continue
		}
		var rest *toolchainFallback
		if i+1 < len(fb.older) {
			rest = &toolchainFallback{what: fb.what, older: fb.older[i+1:], images: fb.images}
		}
		resolved, err := s.resolveToolchains(ctx, harness, runtime, []toolchainRef{{name: t.Name, version: strings.TrimPrefix(listed, "v"), listed: listed, repository: repo, fallback: rest}})
		if err != nil {
			last = err
			continue
		}
		return resolved[0], nil
	}
	return Toolchain{}, last
}

// joinWarnings is the non-empty warnings as one, separated by "; ".
func joinWarnings(warnings []string) string {
	return strings.Join(slices.DeleteFunc(slices.Clone(warnings), func(w string) bool { return w == "" }), "; ")
}
