// Package sourceevidence keeps the evidence of a successful private skill and
// plugin source preflight: who proposed which sources for which agent of which
// Organization, and when. It generalizes the approval grants' storage
// (internal/approvalgrants): one versioned document per agent in a ConfigMap
// of agent-manager's protected grants namespace, written only with
// agent-manager's ServiceAccount and checked on read.
//
// Evidence validates a proposal. It never authorizes runtime scope: the shared
// skills issuer takes its repositories from its configuration alone, and the
// legacy projection lists only sources that already have the configured
// runtime credential. A pending source (validated, but outside that
// configuration) appears in the evidence and in the optional proposed view. A proposal
// expires after ProposalTTL; Cleanup removes expired records, a bounded number
// per call, and a newer proposal of the same agent replaces the older one.
package sourceevidence

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
)

// The document's and the projection's versions and kinds.
const (
	APIVersion     = "evidence.agent-manager.giantswarm.io/v1"
	Kind           = "SourceEvidence"
	AdmissionKind  = "SourceAdmission"
	StateProposed  = "proposed"
	ProposalTTL    = time.Hour
	AccessShared   = "shared"
	AccessPublic   = "public"
	AccessPending  = "pending"
	AccessOCI      = "oci"
	AccessBucket   = "bucket"
	KindSkill      = "skill"
	KindPlugin     = "plugin"
	maxSources     = 500
	maxRecordBytes = 512 << 10
)

// Organization is the Organization that owns the agent's namespace.
type Organization struct {
	Name      string `json:"name"`
	UID       string `json:"uid"`
	Namespace string `json:"namespace"`
}

// Agent is the intended agent: it may not exist yet.
type Agent struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// Key is <namespace>/<name>.
func (a Agent) Key() string { return a.Namespace + "/" + a.Name }

// Source is one effective skill or plugin source of the proposed
// configuration: a git repository at a commit (Repository, Path, Commit), an
// OCI image by digest (OCI, access "oci") or an object-store object version
// (Bucket, access "bucket"). Name is a skill's mount name, Path the directory
// within the artifact, Skills a plugin's selection of its skills.
// CredentialRef is the Secret name it gets, empty for none.
type Source struct {
	Kind          string   `json:"kind"`
	Name          string   `json:"name,omitempty"`
	Repository    string   `json:"repository,omitempty"`
	Path          string   `json:"path,omitempty"`
	Commit        string   `json:"commit,omitempty"`
	OCI           string   `json:"oci,omitempty"`
	Bucket        *Bucket  `json:"bucket,omitempty"`
	Skills        []string `json:"skills,omitempty"`
	CredentialRef string   `json:"credentialRef,omitempty"`
	Access        string   `json:"access"`
}

// Bucket is one immutable S3 object version.
type Bucket struct {
	Endpoint  string `json:"endpoint"`
	Region    string `json:"region,omitempty"`
	Bucket    string `json:"bucket"`
	Key       string `json:"key"`
	VersionID string `json:"versionId"`
}

func (s Source) key() string {
	var bucket []string
	if s.Bucket != nil {
		bucket = []string{s.Bucket.Endpoint, s.Bucket.Region, s.Bucket.Bucket, s.Bucket.Key, s.Bucket.VersionID}
	}
	return strings.Join([]string{s.Kind, s.Name, s.Repository, s.Path, s.Commit, s.OCI, strings.Join(bucket, "\x01"), strings.Join(s.Skills, "\x01"), s.CredentialRef, s.Access}, "\x00")
}

// Target preserves the intended HelmRelease and the effective list order,
// including repeated entries, as indices into the canonical Sources.
type Target struct {
	Release Agent `json:"release"`
	Order   []int `json:"order"`
}

// ForRelease binds the release and the original source order before storage.
func (e Evidence) ForRelease(release Agent, ordered []Source) Evidence {
	index := make(map[string]int, len(e.Sources))
	for i, src := range e.Sources {
		index[src.key()] = i
	}
	target := &Target{Release: release}
	for _, src := range ordered {
		key := canonical([]Source{src})[0].key()
		i, ok := index[key]
		if !ok {
			i = -1
		}
		target.Order = append(target.Order, i)
	}
	e.Target = target
	e.Digest = digest(e)
	return e
}

// Evidence is the stored document. It holds no token or secret value.
type Evidence struct {
	APIVersion   string       `json:"apiVersion"`
	Kind         string       `json:"kind"`
	State        string       `json:"state"`
	Organization Organization `json:"organization"`
	Agent        Agent        `json:"agent"`
	Operation    string       `json:"operation"`
	Mode         string       `json:"mode"`
	Writer       string       `json:"writer"`
	ValidatedAt  time.Time    `json:"validatedAt"`
	ExpiresAt    time.Time    `json:"expiresAt"`
	// Config is the ConfigDigest of the proposed agent configuration, the
	// release's final values: the configuration is bound, not stored.
	Config string `json:"config"`
	// Digest binds the evidence to the full proposed configuration: the
	// Organization, the agent, the operation and mode, the configuration's
	// digest and every source.
	Digest  string   `json:"digest"`
	Sources []Source `json:"sources"`
	Target  *Target  `json:"target,omitempty"`
}

// New is the evidence of a proposal validated at now, its sources in their
// canonical order. config is the proposed configuration's ConfigDigest.
func New(org Organization, agent Agent, operation, mode, writer, config string, sources []Source, now time.Time) Evidence {
	sources = canonical(sources)
	e := Evidence{APIVersion: APIVersion, Kind: Kind, State: StateProposed, Organization: org, Agent: agent,
		Operation: operation, Mode: mode, Writer: writer, ValidatedAt: now.UTC(), ExpiresAt: now.UTC().Add(ProposalTTL), Config: config, Sources: sources}
	e.Digest = digest(e)
	return e
}

// ConfigDigest is the SHA-256 of a configuration in canonical JSON (object
// keys sorted): equal configurations have equal digests.
func ConfigDigest(config map[string]any) (string, error) {
	data, err := json.Marshal(config)
	if err != nil {
		return "", fmt.Errorf("encode the proposed configuration: %w", err)
	}
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// Pending reports whether a source is validated but has no runtime credential.
func (e Evidence) Pending() bool {
	return slices.ContainsFunc(e.Sources, func(s Source) bool { return s.Access == AccessPending })
}

// Expired reports whether the proposal is past its expiry at now.
func (e Evidence) Expired(now time.Time) bool { return !now.Before(e.ExpiresAt) }

// canonical sorts and de-duplicates sources and lowercases repositories.
func canonical(sources []Source) []Source {
	out := slices.Clone(sources)
	for i := range out {
		out[i].Repository = strings.ToLower(strings.TrimSuffix(strings.TrimRight(out[i].Repository, "/"), ".git"))
	}
	slices.SortFunc(out, func(a, b Source) int { return strings.Compare(a.key(), b.key()) })
	return slices.CompactFunc(out, func(a, b Source) bool { return a.key() == b.key() })
}

// digest is the SHA-256 of the bound fields in a fixed encoding.
func digest(e Evidence) string {
	bound := struct {
		State        string       `json:"state"`
		Organization Organization `json:"organization"`
		Agent        Agent        `json:"agent"`
		Operation    string       `json:"operation"`
		Mode         string       `json:"mode"`
		Writer       string       `json:"writer"`
		ValidatedAt  time.Time    `json:"validatedAt"`
		ExpiresAt    time.Time    `json:"expiresAt"`
		Config       string       `json:"config"`
		Sources      []Source     `json:"sources"`
		Target       *Target      `json:"target,omitempty"`
	}{e.State, e.Organization, e.Agent, e.Operation, e.Mode, e.Writer, e.ValidatedAt, e.ExpiresAt, e.Config, e.Sources, e.Target}
	// Strings, times and slices of strings: encoding cannot fail.
	data, _ := json.Marshal(bound)
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// Admission is the per-agent, non-secret view an Organization's admission
// policy needs: which repositories the agent may name the configured runtime
// credential for. A pending source is never in it.
type Admission struct {
	APIVersion string            `json:"apiVersion"`
	Kind       string            `json:"kind"`
	Namespace  string            `json:"namespace"`
	Agent      string            `json:"agent"`
	Sources    []AdmissionSource `json:"sources"`
}

// AdmissionSource is one repository and the credential it may reference.
type AdmissionSource struct {
	Repository    string `json:"repository"`
	CredentialRef string `json:"credentialRef"`
}

// Projection is the admission view of e: the repositories with a configured
// runtime credential, once each, sorted.
func Projection(e Evidence) Admission {
	out := Admission{APIVersion: APIVersion, Kind: AdmissionKind, Namespace: e.Agent.Namespace, Agent: e.Agent.Name, Sources: []AdmissionSource{}}
	for _, s := range e.Sources {
		if s.Access != AccessShared || s.CredentialRef == "" {
			continue
		}
		entry := AdmissionSource{Repository: s.Repository, CredentialRef: s.CredentialRef}
		if !slices.Contains(out.Sources, entry) {
			out.Sources = append(out.Sources, entry)
		}
	}
	slices.SortFunc(out.Sources, func(a, b AdmissionSource) int {
		return strings.Compare(a.Repository+"\x00"+a.CredentialRef, b.Repository+"\x00"+b.CredentialRef)
	})
	return out
}
