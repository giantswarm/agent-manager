// Package principal serves an organization's principal: the machine identity
// muster holds for an organization, a Dex client that acts as itself
// (client_credentials), never as a person. muster calls agent-manager as that
// principal with a Dex ID token for agent-manager's own Dex client, which Dex
// issues because agent-manager's client lists the principal's client in its
// trustedPeers: aud holds both clients, azp is the principal's and sub is
// Dex's encoding of the principal's client itself.
//
// Dex adds no organization claim, so the organization comes only from
// agent-manager's configuration, which maps each principal client to its
// organization. A request whose bearer is such a token is verified here and
// never reaches the person's OAuth path; every other request is left to that
// path unchanged.
package principal

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Principal is an organization's principal a verified token names.
type Principal struct {
	// Client is the principal's Dex client: the token's azp, its sub
	// decoded.
	Client string
	// Organization is the organization the configuration maps Client to.
	Organization string
	// Expiry is the token's exp.
	Expiry time.Time
}

// Subject names the principal, client:<client ID>, as muster names it. It is
// also the Kubernetes user agent-manager impersonates for the principal, so
// the RBAC of the organization's namespace decides what it reads.
func (p Principal) Subject() string { return SubjectOf(p.Client) }

// SubjectOf is the subject of the principal with Dex client clientID.
func SubjectOf(clientID string) string { return "client:" + clientID }

type contextKey struct{}

// ContextWith returns ctx carrying p.
func ContextWith(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, contextKey{}, p)
}

// FromContext returns the principal a request was verified as, if it was.
func FromContext(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(contextKey{}).(Principal)
	return p, ok
}

// Config configures the principals agent-manager serves.
type Config struct {
	// Issuer is the Dex issuer that signs the principals' tokens.
	Issuer string
	// Audience is agent-manager's own Dex client: the aud every principal
	// token must hold. It must list the principal clients in trustedPeers.
	Audience string
	// Clients maps each principal's Dex client ID to its organization, the
	// name of its Organization.
	Clients map[string]string
	// Tools are the read-only tools a principal is served, for its own
	// organization only.
	Tools []string
}

// organizationName is an Organization's name: a DNS-1123 label.
var organizationName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// Validate reports a configuration that cannot serve a principal.
func (c Config) Validate() error {
	if c.Issuer == "" {
		return errors.New("the Dex issuer of the principals' tokens is required")
	}
	if c.Audience == "" {
		return errors.New("the audience, agent-manager's own Dex client, is required")
	}
	if len(c.Clients) == 0 {
		return errors.New("no principal client is configured")
	}
	for client, organization := range c.Clients {
		switch {
		case client == "":
			return errors.New("a principal client ID is empty")
		case client == c.Audience:
			return fmt.Errorf("principal client %s is agent-manager's own Dex client, the audience: a principal is another client, listed in its trustedPeers", client)
		case !organizationName.MatchString(organization):
			return fmt.Errorf("principal client %s maps to %q, which is no organization name (a DNS-1123 label)", client, organization)
		}
	}
	if len(c.Tools) == 0 {
		return errors.New("no tool is served to a principal")
	}
	return nil
}

// ParseClients reads the principal clients from
// "<client ID>=<organization>[,<client ID>=<organization>...]". Empty is no
// client.
func ParseClients(s string) (map[string]string, error) {
	clients := map[string]string{}
	for entry := range strings.SplitSeq(s, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		client, organization, ok := strings.Cut(entry, "=")
		client, organization = strings.TrimSpace(client), strings.TrimSpace(organization)
		if !ok || client == "" || organization == "" {
			return nil, fmt.Errorf("principal client %q is not <client ID>=<organization>", entry)
		}
		if _, dup := clients[client]; dup {
			return nil, fmt.Errorf("principal client %s is listed twice", client)
		}
		clients[client] = organization
	}
	return clients, nil
}

// ParseList reads a comma-separated list, dropping empty entries and
// duplicates.
func ParseList(s string) []string {
	var out []string
	for entry := range strings.SplitSeq(s, ",") {
		if entry = strings.TrimSpace(entry); entry != "" && !slices.Contains(out, entry) {
			out = append(out, entry)
		}
	}
	return out
}

// DexClientSubject is the sub Dex gives a client's own token: the protobuf
// IDTokenSubject{user_id: clientID} with no conn_id (field 1, a varint
// length, the ID), base64url without padding. A person's sub always carries
// the connector they signed in with (field 2), so it never equals this.
func DexClientSubject(clientID string) string {
	b := binary.AppendUvarint([]byte{0x0a}, uint64(len(clientID)))
	return base64.RawURLEncoding.EncodeToString(append(b, clientID...))
}

// IsClientSubject reports whether sub is a Dex client's own subject, with no
// connector: a client acting as itself, never a person.
func IsClientSubject(sub string) bool {
	_, ok := clientOfSubject(sub)
	return ok
}

// clientOfSubject decodes a sub that is a Dex client's own: the client ID,
// and ok only when the subject holds the user_id alone, no connector. The
// decoded ID must encode back to sub exactly, so a subject with a conn_id,
// or any other field, is none.
func clientOfSubject(sub string) (string, bool) {
	raw, err := base64.RawURLEncoding.DecodeString(sub)
	if err != nil || len(raw) < 2 || raw[0] != 0x0a {
		return "", false
	}
	_, read := binary.Uvarint(raw[1:])
	if read <= 0 {
		return "", false
	}
	id := string(raw[1+read:])
	return id, id != "" && DexClientSubject(id) == sub
}
