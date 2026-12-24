// Package chart knows the agent chart: where it lives, which version a Flux
// OCIRepository tracking the configured semver range resolves to right now,
// the values.schema.json of that version — the contract every agent's values
// are validated against before anything is applied — and the objects it
// renders, which the API server dry-runs. The registry is the source of truth;
// an embedded copy of the chart (the version the service was built against) is
// the fallback when the registry cannot be reached, and the API says which one
// is in use.
package chart

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"sync"
	"time"

	"github.com/Masterminds/semver/v3"
	chartv2 "helm.sh/helm/v4/pkg/chart/v2"
	"helm.sh/helm/v4/pkg/chart/v2/loader"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/giantswarm/agent-manager/internal/oci"
	"github.com/giantswarm/agent-manager/internal/tags"
)

// EmbeddedSchemaVersion is the agent chart version whose archive is compiled
// into the binary (internal/chart/embedded/agent.tgz): the Generic chart 4.x
// values contract. One release renders the api.kagent.dev/v1alpha3 Agent of
// kagent 2 (its template inline in spec.template.inline, agent.egress as the
// EgressPolicy <agent>-egress) plus the agent's muster RemoteMCPServer; skills
// and plugins are lists of commit- or digest-pinned sources (bundled
// $defs/skill.schema.json and $defs/plugin.schema.json); `agent.harness` is the
// Agent's spec.harnessRef; `muster.url`, `muster.tools`, `muster.discovery`;
// the tool list through `tools` and `toolApproval`; `skillsGitAuthSecretRef`, the one read credential
// of every private git skill and plugin; `agent.egress` takes HTTP(S) origins
// and tls://<host>:<port>; `agent.egressPolicyRefs` names EgressPolicies of
// the agent's namespace; `agent.platformPrompt.egressNote` appends the egress
// note to the prompt; `agent.tags` takes tags checked against
// $defs/tag.schema.json; `muster.actorJwt.audiences` names the audience of the
// Actor's JWT the egress gateway adds on calls to muster (spec.actorJwt).
const EmbeddedSchemaVersion = "4.0.0-rc.3"

//go:embed embedded/agent.tgz
var embeddedArchive []byte

// Source names where a schema came from.
const (
	SourceRegistry = "registry"
	SourceEmbedded = "embedded"
)

// Info is what GET /info reports about the chart.
type Info struct {
	// OCIURL is the chart's OCI URL as the OCIRepository carries it.
	OCIURL string `json:"ociUrl"`
	// Semver is the range the OCIRepository tracks (4.x: every 4.x release).
	Semver string `json:"semver"`
	// SemverFilter is the regular expression the tags must match before the
	// range is evaluated, as the OCIRepository's ref.semverFilter; empty
	// filters nothing.
	SemverFilter string `json:"semverFilter,omitempty"`
	// LatestVersion is the newest published version inside that range, or ""
	// when the registry could not be read.
	LatestVersion string `json:"latestVersion,omitempty"`
	// SchemaVersion is the chart version whose values.schema.json validates
	// agent values right now.
	SchemaVersion string `json:"schemaVersion"`
	// SchemaSource is registry or embedded.
	SchemaSource string `json:"schemaSource"`
	// ResolvedAt is when the registry was last read successfully.
	ResolvedAt *time.Time `json:"resolvedAt,omitempty"`
	// Error is the last registry error, when the embedded fallback is in use.
	Error string `json:"error,omitempty"`
}

// Schema is a parsed values.schema.json with its provenance, and the chart it
// belongs to, which Render renders.
type Schema struct {
	Document any
	Version  string
	Source   string
	// Tags is the chart's tag rule (tag.schema.json and agent.tags); nil
	// when the chart takes no tags (below 2.5.0).
	Tags *tags.Rule

	chart *chartv2.Chart
}

// Resolver reads the chart from the registry and caches the result.
type Resolver struct {
	ref     oci.Reference
	ociURL  string
	semver  string
	filter  *regexp.Regexp
	refresh time.Duration
	// registry is the client of one resolve.
	registry func() (*oci.Registry, error)
	log      *slog.Logger

	mu       sync.Mutex
	cached   *Schema
	info     Info
	fetched  time.Time
	lastErr  error
	inFlight bool
}

// ResolverOption configures a Resolver.
type ResolverOption func(*Resolver) error

// WithSemverFilter makes the resolver consider only the tags the regular
// expression matches, before the range is evaluated: the OCIRepository's
// ref.semverFilter, which keeps the branch builds out of a range that admits
// pre-releases. Empty filters nothing.
func WithSemverFilter(filter string) ResolverOption {
	return func(r *Resolver) error {
		if filter == "" {
			return nil
		}
		re, err := regexp.Compile(filter)
		if err != nil {
			return fmt.Errorf("chart semver filter %q: %w", filter, err)
		}
		r.filter = re
		r.info.SemverFilter = filter
		return nil
	}
}

// WithPrivateRegistry reads the chart from a registry with a CA or
// credentials of its own (oci.NewPrivateRegistry). The files are read at every
// resolve, so a Secret created or rotated later needs no restart, and one that
// is missing or malformed is the resolve's error. Without any file the
// resolver keeps its registry.
func WithPrivateRegistry(files oci.PrivateRegistryFiles) ResolverOption {
	return func(r *Resolver) error {
		if files != (oci.PrivateRegistryFiles{}) {
			r.registry = func() (*oci.Registry, error) { return oci.NewPrivateRegistry(r.ref, files) }
		}
		return nil
	}
}

// NewResolver builds a resolver for ociURL tracking semverRange, re-reading the
// registry every refresh.
func NewResolver(ociURL, semverRange string, refresh time.Duration, registry *oci.Registry, log *slog.Logger, opts ...ResolverOption) (*Resolver, error) {
	ref, err := oci.ParseChartURL(ociURL)
	if err != nil {
		return nil, err
	}
	if _, err := semver.NewConstraint(semverRange); err != nil {
		return nil, fmt.Errorf("chart semver range %q: %w", semverRange, err)
	}
	if registry == nil {
		registry = oci.NewRegistry(nil)
	}
	if log == nil {
		log = slog.Default()
	}
	if refresh <= 0 {
		refresh = 10 * time.Minute
	}
	r := &Resolver{
		ref: ref, ociURL: ociURL, semver: semverRange, refresh: refresh, log: log,
		registry: func() (*oci.Registry, error) { return registry, nil },
		info:     Info{OCIURL: ociURL, Semver: semverRange, SchemaVersion: EmbeddedSchemaVersion, SchemaSource: SourceEmbedded},
	}
	for _, opt := range opts {
		if err := opt(r); err != nil {
			return nil, err
		}
	}
	return r, nil
}

// OCIURL is the configured chart URL.
func (r *Resolver) OCIURL() string { return r.ociURL }

// SemverRange is the configured range.
func (r *Resolver) SemverRange() string { return r.semver }

// Name is the chart name (the OCIRepository is named after it).
func (r *Resolver) Name() string { return r.ref.Name() }

// Schema returns the current schema: the registry's for the latest version in
// range when it can be read (cached for the refresh period), else the
// embedded copy. It never fails: validation must work offline.
func (r *Resolver) Schema(ctx context.Context) Schema {
	r.mu.Lock()
	if r.cached != nil && time.Since(r.fetched) < r.refresh {
		s := *r.cached
		r.mu.Unlock()
		return s
	}
	r.mu.Unlock()

	if err := r.resolve(ctx); err != nil {
		r.log.Warn("agent chart registry unavailable, validating against the embedded schema", "chart", r.ociURL, "embeddedVersion", EmbeddedSchemaVersion, "error", err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cached != nil {
		return *r.cached
	}
	return EmbeddedSchema()
}

// Info reports the resolution state without forcing a registry read.
func (r *Resolver) Info(ctx context.Context) Info {
	_ = r.Schema(ctx)
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.info
}

// EmbeddedSchema is the compiled-in agent chart at EmbeddedSchemaVersion —
// the offline fallback, and what tests validate and render with.
func EmbeddedSchema() Schema { return embedded() }

var embedded = sync.OnceValue(func() Schema {
	s, err := load(embeddedArchive, EmbeddedSchemaVersion, SourceEmbedded)
	if err != nil {
		// A build-time constant; an invalid archive is a programming error.
		panic(fmt.Sprintf("embedded agent chart: %v", err))
	}
	return s
})

// load parses a chart archive and its values.schema.json.
func load(archive []byte, version, source string) (Schema, error) {
	c, err := loader.LoadArchive(bytes.NewReader(archive))
	if err != nil {
		return Schema{}, fmt.Errorf("load agent chart %s: %w", version, err)
	}
	if len(c.Schema) == 0 {
		return Schema{}, fmt.Errorf("agent chart %s has no values.schema.json", version)
	}
	var doc any
	if err := json.Unmarshal(c.Schema, &doc); err != nil {
		return Schema{}, fmt.Errorf("values.schema.json of agent chart %s: %w", version, err)
	}
	rule, err := tagRule(c, doc)
	if err != nil {
		return Schema{}, fmt.Errorf("agent chart %s: %w", version, err)
	}
	return Schema{Document: doc, Version: version, Source: source, Tags: rule, chart: c}, nil
}

// tagSchemaFile is the chart's schema of one agent.tags entry.
const tagSchemaFile = "tag.schema.json"

// tagRule reads the chart's tag rule: tag.schema.json for one tag, the
// values schema's agent.tags for the list. Nil when the chart has either
// missing.
func tagRule(c *chartv2.Chart, doc any) (*tags.Rule, error) {
	values, _ := doc.(map[string]any)
	list, found, _ := unstructured.NestedMap(values, "properties", "agent", "properties", "tags")
	if !found {
		return nil, nil
	}
	for _, f := range c.Files {
		if f.Name == tagSchemaFile {
			maxItems, _ := list["maxItems"].(float64)
			return tags.NewRule(f.Data, int(maxItems))
		}
	}
	return nil, nil
}

// resolve reads tags and the schema of the newest in-range version.
func (r *Resolver) resolve(ctx context.Context) error {
	r.mu.Lock()
	if r.inFlight {
		r.mu.Unlock()
		return nil
	}
	r.inFlight = true
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.inFlight = false
		r.mu.Unlock()
	}()

	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	registry, err := r.registry()
	if err != nil {
		return r.fail(err)
	}
	tags, err := registry.ListTags(ctx, r.ref)
	if err != nil {
		return r.fail(err)
	}
	latest, err := LatestFiltered(tags, r.semver, r.filter)
	if err != nil {
		return r.fail(err)
	}

	r.mu.Lock()
	sameVersion := r.cached != nil && r.cached.Version == latest && r.cached.Source == SourceRegistry
	r.mu.Unlock()
	if sameVersion {
		// Nothing new: just refresh the timestamps.
		r.mu.Lock()
		now := time.Now()
		r.fetched = now
		r.info.LatestVersion = latest
		r.info.ResolvedAt = &now
		r.info.Error = ""
		r.mu.Unlock()
		return nil
	}

	archive, err := registry.ReadChart(ctx, r.ref, latest)
	if err != nil {
		return r.fail(err)
	}
	s, err := load(archive, latest, SourceRegistry)
	if err != nil {
		return r.fail(fmt.Errorf("%s:%s: %w", r.ref.Repository, latest, err))
	}
	now := time.Now()
	r.mu.Lock()
	r.cached = &s
	r.fetched = now
	r.lastErr = nil
	r.info = Info{OCIURL: r.ociURL, Semver: r.semver, SemverFilter: r.info.SemverFilter, LatestVersion: latest, SchemaVersion: latest, SchemaSource: SourceRegistry, ResolvedAt: &now}
	r.mu.Unlock()
	r.log.Info("agent chart resolved", "chart", r.ociURL, "version", latest)
	return nil
}

func (r *Resolver) fail(err error) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lastErr = err
	// Back off: do not hammer an unreachable registry on every request.
	r.fetched = time.Now().Add(-r.refresh + time.Minute)
	if r.cached == nil {
		r.info = Info{OCIURL: r.ociURL, Semver: r.semver, SemverFilter: r.info.SemverFilter, SchemaVersion: EmbeddedSchemaVersion, SchemaSource: SourceEmbedded, Error: err.Error()}
	} else {
		r.info.Error = err.Error()
	}
	return err
}

// Latest picks the highest stable version among tags that satisfies the
// constraint, the way Flux's OCIRepository ref.semver does (Masterminds
// semver; pre-releases are excluded unless the range names one — `1.x` never
// matches a `1.0.0-dev.…` branch build).
func Latest(tags []string, constraint string) (string, error) {
	return LatestFiltered(tags, constraint, nil)
}

// LatestFiltered is Latest over the tags filter matches, as Flux evaluates an
// OCIRepository's ref.semverFilter before its range; a nil filter keeps every
// tag.
func LatestFiltered(tags []string, constraint string, filter *regexp.Regexp) (string, error) {
	c, err := semver.NewConstraint(constraint)
	if err != nil {
		return "", fmt.Errorf("semver range %q: %w", constraint, err)
	}
	var matching []*semver.Version
	for _, t := range tags {
		if filter != nil && !filter.MatchString(t) {
			continue
		}
		v, err := semver.StrictNewVersion(t)
		if err != nil {
			continue
		}
		if c.Check(v) {
			matching = append(matching, v)
		}
	}
	if len(matching) == 0 {
		return "", fmt.Errorf("no chart version satisfies %q among %d tags", constraint, len(tags))
	}
	sort.Sort(semver.Collection(matching))
	return matching[len(matching)-1].Original(), nil
}
