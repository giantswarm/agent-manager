package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/giantswarm/agent-manager/internal/agents"
)

// api is the part of agent-manager's REST API the migration calls, as the
// person running it: the same service methods as the MCP tools.
type api interface {
	Info(ctx context.Context) (agents.InfoResponse, error)
	List(ctx context.Context, namespace string) ([]agents.Agent, error)
	Status(ctx context.Context, namespace, name string) (*agents.Status, error)
	Update(ctx context.Context, namespace, name string, body updateBody) (*agents.UpdateResult, error)
}

// updateBody is update_agent without a field to change: agent-manager adds
// the shared credential's reference to the listed sources on every save in
// an organization namespace. ETag (ExpectedGeneration from an agent-manager
// without etags) refuses the save when the agent changed since it was read.
type updateBody struct {
	ETag               string `json:"etag,omitempty"`
	ExpectedGeneration int64  `json:"expectedGeneration,omitempty"`
	Mode               string `json:"mode"`
	DryRun             bool   `json:"dryRun,omitempty"`
	// NewPullRequest refuses a commit while a pull request of the agent is
	// open, rather than adding to it.
	NewPullRequest bool `json:"newPullRequest,omitempty"`
	// KeepCredentials refuses a save that would take away a credential of
	// the agent's own (a source's credentialRef, or skillsGitAuthSecretRef
	// while a source would not get the shared reference instead).
	KeepCredentials bool `json:"keepCredentials,omitempty"`
	// KeepGrants refuses a save that would drop an approval grant of the
	// agent, such as one the caller is no connector admin for.
	KeepGrants bool `json:"keepGrants,omitempty"`
	// OnlySharedReferences writes nothing unless the save adds a shared
	// credential reference the values it starts from lack.
	OnlySharedReferences bool `json:"onlySharedReferences,omitempty"`
	// FileRevision, in a dry run of mode commit, reads the release's file at
	// that commit (the revision Flux attempted) instead of the base's head.
	FileRevision string `json:"fileRevision,omitempty"`
}

// apiError is agent-manager's error answer: a stable code and a message.
type apiError struct {
	Status  int
	Code    string
	Message string
}

func (e *apiError) Error() string { return e.Code + ": " + e.Message }

// restClient calls agent-manager's REST API with the caller's bearer token.
type restClient struct {
	base  string
	token string
	http  *http.Client
}

func (c *restClient) Info(ctx context.Context) (agents.InfoResponse, error) {
	var out agents.InfoResponse
	err := c.do(ctx, http.MethodGet, "/info", nil, nil, &out)
	return out, err
}

func (c *restClient) List(ctx context.Context, namespace string) ([]agents.Agent, error) {
	var out struct {
		Agents []agents.Agent `json:"agents"`
	}
	err := c.do(ctx, http.MethodGet, "/agents", url.Values{"namespace": {namespace}, "details": {"true"}, "readOnly": {"true"}}, nil, &out)
	return out.Agents, err
}

func (c *restClient) Status(ctx context.Context, namespace, name string) (*agents.Status, error) {
	var out agents.Status
	if err := c.do(ctx, http.MethodGet, "/agents/"+url.PathEscape(namespace)+"/"+url.PathEscape(name)+"/status", nil, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *restClient) Update(ctx context.Context, namespace, name string, body updateBody) (*agents.UpdateResult, error) {
	var out agents.UpdateResult
	if err := c.do(ctx, http.MethodPatch, "/agents/"+url.PathEscape(namespace)+"/"+url.PathEscape(name), nil, body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *restClient) do(ctx context.Context, method, path string, query url.Values, body, out any) error {
	u := strings.TrimSuffix(c.base, "/") + "/api/v1" + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, reader)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		var e struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(data, &e) != nil || e.Error.Code == "" {
			// Never echo an unknown body: it may come from a proxy.
			return &apiError{Status: resp.StatusCode, Code: "http_" + fmt.Sprint(resp.StatusCode), Message: http.StatusText(resp.StatusCode)}
		}
		return &apiError{Status: resp.StatusCode, Code: e.Error.Code, Message: e.Error.Message}
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("%s %s: decode answer: %w", method, path, err)
	}
	return nil
}
