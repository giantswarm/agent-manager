// Package api exposes the service twice from one process: REST/JSON under
// /api/v1 for the portal backend, and MCP tools for muster. Both map onto the
// same service methods so behavior cannot drift between them.
package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/giantswarm/mcp-toolkit/httpx"
	"github.com/giantswarm/mcp-toolkit/problem"

	spec "github.com/giantswarm/agent-manager/api"

	"github.com/giantswarm/agent-manager/internal/agents"
	"github.com/giantswarm/agent-manager/internal/organizations"
	"github.com/giantswarm/agent-manager/internal/tags"
)

// Prefix is the REST base path.
const Prefix = "/api/v1"

const maxBodyBytes = 1 << 20

// REST serves the JSON API.
type REST struct {
	svc  *agents.Service
	orgs *organizations.Service
	log  *slog.Logger
}

// NewREST builds the REST handler set; WithOrganizations adds the
// organizations' public agents to the public listing.
func NewREST(svc *agents.Service, log *slog.Logger, opts ...Option) *REST {
	if log == nil {
		log = slog.Default()
	}
	var o serverOptions
	for _, opt := range opts {
		opt(&o)
	}
	return &REST{svc: svc, orgs: o.orgs, log: log}
}

// route is one operation of the API: a method, a path under Prefix and its
// handler.
type route struct {
	method, path string
	handler      http.HandlerFunc
}

// routes is every operation api/openapi.yaml describes.
func (h *REST) routes() []route {
	return []route{
		{http.MethodGet, "/info", h.getInfo},
		{http.MethodGet, "/openapi.yaml", h.getOpenAPI},
		{http.MethodGet, "/agents", h.listAgents},
		{http.MethodPost, "/agents", h.createAgent},
		{http.MethodPost, "/agents/validate", h.validateAgent},
		{http.MethodGet, "/agents/{namespace}/{name}", h.getAgent},
		{http.MethodPatch, "/agents/{namespace}/{name}", h.updateAgent},
		{http.MethodDelete, "/agents/{namespace}/{name}", h.deleteAgent},
		{http.MethodGet, "/agents/{namespace}/{name}/status", h.getAgentStatus},
		{http.MethodGet, "/modelconfigs", h.listModelConfigs},
		{http.MethodGet, "/egresspolicies", h.listEgressPolicies},
		{http.MethodGet, "/skills", h.listSkills},
		{http.MethodGet, "/agents/{namespace}/{name}/sessions", h.listSessions},
		{http.MethodPost, "/agents/{namespace}/{name}/sessions", h.startSession},
		{http.MethodGet, "/sessions/{id}", h.getSession},
		{http.MethodPatch, "/sessions/{id}", h.renameSession},
		{http.MethodGet, "/sessions/{id}/turns/{turn}", h.getSessionTurn},
		{http.MethodDelete, "/sessions/{id}", h.deleteSession},
		{http.MethodGet, "/toolchains/{name}/users", h.toolchainUsers},
	}
}

// Register mounts the routes on mux.
func (h *REST) Register(mux *http.ServeMux) {
	for _, r := range h.routes() {
		mux.HandleFunc(r.method+" "+Prefix+r.path, r.handler)
	}
}

// errorDetail is the deprecated member "error" of a problem, which repeats
// its code, detail, apps and connectUrl.
type errorDetail struct {
	Code    string       `json:"code"`
	Message string       `json:"message"`
	Grant   *grantDetail `json:"grant,omitempty"`
}

type grantDetail struct {
	App        string `json:"app"`
	ConnectURL string `json:"connectUrl,omitempty"`
}

// validateRequest decodes updates with the same field-presence semantics as PATCH.
type validateRequest struct {
	spec     agents.Spec
	update   *agents.Update
	approval *agents.ApprovalChange
}

func (v *validateRequest) UnmarshalJSON(data []byte) error {
	var kind struct {
		Update bool `json:"update"`
	}
	if err := json.Unmarshal(data, &kind); err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if kind.Update {
		var body struct {
			agents.Update
			IsUpdate bool                   `json:"update"`
			Approval *agents.ApprovalChange `json:"approval"`
		}
		if err := decoder.Decode(&body); err != nil {
			return err
		}
		v.update, v.approval = &body.Update, body.Approval
		return nil
	}
	var body struct {
		agents.Spec
		IsUpdate      bool                   `json:"update"`
		Force         bool                   `json:"force"`
		RefreshSkills bool                   `json:"refreshSkills"`
		Approval      *agents.ApprovalChange `json:"approval"`
	}
	if err := decoder.Decode(&body); err != nil {
		return err
	}
	v.spec, v.approval = body.Spec, body.Approval
	return nil
}

func (h *REST) getInfo(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, h.svc.Info(r.Context()))
}

func (h *REST) getOpenAPI(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/yaml")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(spec.OpenAPI)
}

// location is the namespace and the optional target cluster (query
// parameters organization and cluster) of a request. A REST route names its
// namespace, a public one too, so public: true is refused (refusePublicQuery).
func location(r *http.Request, ns string) (agents.Location, error) {
	q := r.URL.Query()
	if err := refusePublicQuery(q); err != nil {
		return agents.Location{}, err
	}
	return agents.Location{Namespace: ns, Target: agents.Target{Organization: q.Get("organization"), Cluster: q.Get("cluster")}}, nil
}

// refusePublicQuery refuses public: true, and any value that is not a
// boolean, on a REST route that names its namespace: a call meant for a
// public namespace never reaches another one.
func refusePublicQuery(q url.Values) error {
	public, err := publicQuery(q)
	if err != nil || !public {
		return err
	}
	return fmt.Errorf("%w: public: a REST route names its namespace, a public namespace too (public-agents-<organization>); only GET %s/agents takes public, without namespace, organization and cluster", agents.ErrInvalid, Prefix)
}

func (h *REST) listAgents(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if public, err := publicQuery(q); err == nil && public && q.Get("namespace") == "" && q.Get("organization") == "" && q.Get("cluster") == "" {
		out, err := publicListing(r.Context(), h.svc, h.orgs, tagsQuery(q), strings.EqualFold(q.Get("details"), "true"))
		if err != nil {
			h.writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, out)
		return
	}
	loc, err := location(r, q.Get("namespace"))
	if err != nil {
		h.writeError(w, err)
		return
	}
	readOnly, err := boolQuery(q, "readOnly")
	if err != nil {
		h.writeError(w, err)
		return
	}
	list := h.svc.List
	if readOnly {
		list = h.svc.ListReadOnly
	}
	agentList, err := list(r.Context(), loc, tagsQuery(q))
	if err != nil {
		h.writeError(w, err)
		return
	}
	if strings.EqualFold(q.Get("details"), "true") {
		writeJSON(w, http.StatusOK, map[string]any{fieldAgents: agentList})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{fieldAgents: agents.Summaries(agentList)})
}

// boolQuery reads a boolean query parameter: true, false or absent (false).
// Any other value is refused, never read as false.
func boolQuery(q url.Values, name string) (bool, error) {
	switch v := q.Get(name); v {
	case "", "false":
		return false, nil
	case "true":
		return true, nil
	default:
		return false, fmt.Errorf("%w: %s must be true or false, not %q", agents.ErrInvalid, name, v)
	}
}

func (h *REST) getAgent(w http.ResponseWriter, r *http.Request) {
	loc, err := location(r, r.PathValue("namespace"))
	if err != nil {
		h.writeError(w, err)
		return
	}
	a, err := h.svc.Get(r.Context(), loc, r.PathValue("name"))
	if err != nil {
		h.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, a)
}

func (h *REST) createAgent(w http.ResponseWriter, r *http.Request) {
	if err := refusePublicQuery(r.URL.Query()); err != nil {
		h.writeError(w, err)
		return
	}
	var s agents.Spec
	if !h.decode(w, r, &s) {
		return
	}
	res, err := h.svc.Create(r.Context(), s)
	if err != nil {
		h.writeError(w, err)
		return
	}
	status := http.StatusCreated
	if res.DryRun || res.Mode == agents.ModeCommit {
		// Nothing was created on the installation.
		status = http.StatusOK
	}
	writeJSON(w, status, res)
}

func (h *REST) validateAgent(w http.ResponseWriter, r *http.Request) {
	if err := refusePublicQuery(r.URL.Query()); err != nil {
		h.writeError(w, err)
		return
	}
	var req validateRequest
	if !h.decode(w, r, &req) {
		return
	}
	var (
		res *agents.ValidateResult
		err error
	)
	if req.update != nil {
		res, err = h.svc.ValidateUpdateAs(r.Context(), ToolUpdateAgent, *req.update, req.approval)
	} else {
		res, err = h.svc.ValidateCreateWithApproval(r.Context(), req.spec, req.approval)
	}
	if err != nil {
		h.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *REST) updateAgent(w http.ResponseWriter, r *http.Request) {
	var upd agents.Update
	if !h.decode(w, r, &upd) {
		return
	}
	loc, err := location(r, r.PathValue("namespace"))
	if err != nil {
		h.writeError(w, err)
		return
	}
	upd.Location = loc
	upd.Name = r.PathValue("name")
	if strings.EqualFold(r.URL.Query().Get("force"), "true") {
		upd.Force = true
	}
	res, err := h.svc.Update(r.Context(), upd)
	if err != nil {
		h.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *REST) deleteAgent(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	force := strings.EqualFold(q.Get("force"), "true")
	opts := agents.WriteOptions{
		Mode: q.Get("mode"), DryRun: strings.EqualFold(q.Get("dryRun"), "true"),
		Repository: q.Get("repository"), Branch: q.Get("branch"), Path: q.Get("path"),
	}
	loc, err := location(r, r.PathValue("namespace"))
	if err != nil {
		h.writeError(w, err)
		return
	}
	res, err := h.svc.Delete(r.Context(), loc, r.PathValue("name"), force, q.Get("etag"), opts)
	if err != nil {
		h.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *REST) getAgentStatus(w http.ResponseWriter, r *http.Request) {
	loc, err := location(r, r.PathValue("namespace"))
	if err != nil {
		h.writeError(w, err)
		return
	}
	st, err := h.svc.Status(r.Context(), loc, r.PathValue("name"))
	if err != nil {
		h.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (h *REST) listModelConfigs(w http.ResponseWriter, r *http.Request) {
	loc, err := location(r, r.URL.Query().Get("namespace"))
	if err != nil {
		h.writeError(w, err)
		return
	}
	list, err := h.svc.ListModelConfigs(r.Context(), loc)
	if err != nil {
		h.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"modelConfigs": list})
}

func (h *REST) listEgressPolicies(w http.ResponseWriter, r *http.Request) {
	loc, err := location(r, r.URL.Query().Get("namespace"))
	if err != nil {
		h.writeError(w, err)
		return
	}
	list, err := h.svc.ListEgressPolicies(r.Context(), loc)
	if err != nil {
		h.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"egressPolicies": list})
}

func (h *REST) listSkills(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	res, err := h.svc.ListSkills(r.Context(), q.Get("repository"), q.Get("ref"), strings.EqualFold(q.Get("refresh"), "true"), tagsQuery(q))
	if err != nil {
		h.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// tagsQuery reads the tags filter: repeated (tags=a&tags=b), comma-joined
// (tags=a,b) or both.
func tagsQuery(q url.Values) tags.Filter { return tags.NewFilter(q["tags"]) }

func (h *REST) listSessions(w http.ResponseWriter, r *http.Request) {
	if err := refusePublicQuery(r.URL.Query()); err != nil {
		h.writeError(w, err)
		return
	}
	res, err := h.svc.ListSessions(r.Context(), r.PathValue("namespace"), r.PathValue("name"), strings.EqualFold(r.URL.Query().Get("allCreators"), "true"), r.URL.Query().Get("pageToken"))
	if err != nil {
		h.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *REST) toolchainUsers(w http.ResponseWriter, r *http.Request) {
	res, err := h.svc.ToolchainUsers(r.Context(), r.PathValue("name"), r.URL.Query().Get("version"))
	if err != nil {
		h.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// startSessionRequest is the body of POST /agents/{namespace}/{name}/sessions.
type startSessionRequest struct {
	Message        string   `json:"message,omitempty"`
	RequestID      string   `json:"requestId,omitempty"`
	SessionName    string   `json:"sessionName,omitempty"`
	WorkspaceGrant string   `json:"workspaceGrant,omitempty"`
	NoWorkspace    bool     `json:"noWorkspace,omitempty"`
	Toolchains     []string `json:"toolchains,omitempty"`
	NoToolchains   bool     `json:"noToolchains,omitempty"`
}

func (h *REST) startSession(w http.ResponseWriter, r *http.Request) {
	if err := refusePublicQuery(r.URL.Query()); err != nil {
		h.writeError(w, err)
		return
	}
	var req startSessionRequest
	if !h.decode(w, r, &req) {
		return
	}
	res, err := h.svc.StartSession(r.Context(), agents.StartSession{
		Namespace: r.PathValue("namespace"), Name: r.PathValue("name"),
		Message: req.Message, RequestID: req.RequestID, SessionName: req.SessionName, WorkspaceGrant: req.WorkspaceGrant,
		NoWorkspace: req.NoWorkspace, Toolchains: req.Toolchains, NoToolchains: req.NoToolchains,
	})
	if err != nil {
		h.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, res)
}

func (h *REST) getSession(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	in := agents.SessionQuery{SessionID: r.PathValue("id"), Detail: q.Get("detail")}
	var err error
	if in.LastTurns, err = queryInt(q, "lastTurns"); err != nil {
		h.writeError(w, err)
		return
	}
	if in.MaxBytes, err = queryInt(q, "maxBytes"); err != nil {
		h.writeError(w, err)
		return
	}
	res, err := h.svc.GetSession(r.Context(), in)
	if err != nil {
		h.writeError(w, err)
		return
	}
	writeCompactJSON(w, res)
}

func (h *REST) getSessionTurn(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	in := agents.TurnQuery{
		SessionID: r.PathValue("id"), Turn: agents.IndexOrID(r.PathValue("turn")),
		Detail: q.Get("detail"), ToolCall: agents.IndexOrID(q.Get("toolCall")),
	}
	var err error
	if in.FromMessage, err = queryInt(q, "fromMessage"); err != nil {
		h.writeError(w, err)
		return
	}
	if in.MaxBytes, err = queryInt(q, "maxBytes"); err != nil {
		h.writeError(w, err)
		return
	}
	res, err := h.svc.GetSessionTurn(r.Context(), in)
	if err != nil {
		h.writeError(w, err)
		return
	}
	writeCompactJSON(w, res)
}

// publicQuery reads the public query parameter: true, false or absent
// (false). Any other value is refused, never read as false.
func publicQuery(q url.Values) (bool, error) {
	switch v := q.Get(argPublic); v {
	case "", "false":
		return false, nil
	case "true":
		return true, nil
	default:
		return false, fmt.Errorf("%w: public must be true or false, not %q", agents.ErrInvalid, v)
	}
}

// queryInt is the integer query parameter name, 0 when it is absent.
func queryInt(q url.Values, name string) (int, error) {
	v := q.Get(name)
	if v == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("%w: %s must be an integer", agents.ErrInvalid, name)
	}
	return n, nil
}

// renameSessionRequest is the body of PATCH /sessions/{id}.
type renameSessionRequest struct {
	SessionName string `json:"sessionName"`
}

func (h *REST) renameSession(w http.ResponseWriter, r *http.Request) {
	var in renameSessionRequest
	if !h.decode(w, r, &in) {
		return
	}
	res, err := h.svc.RenameSession(r.Context(), r.PathValue("id"), in.SessionName)
	if err != nil {
		h.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *REST) deleteSession(w http.ResponseWriter, r *http.Request) {
	res, err := h.svc.DeleteSession(r.Context(), r.PathValue("id"))
	if err != nil {
		h.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *REST) decode(w http.ResponseWriter, r *http.Request, into any) bool {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes))
	if err != nil {
		h.writeError(w, fmt.Errorf("%w: read body: %v", agents.ErrInvalid, err))
		return false
	}
	if len(strings.TrimSpace(string(body))) == 0 {
		h.writeError(w, fmt.Errorf("%w: a JSON body is required", agents.ErrInvalid))
		return false
	}
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		h.writeError(w, fmt.Errorf("%w: invalid JSON: %v", agents.ErrInvalid, err))
		return false
	}
	return true
}

// writeError answers err as an RFC 9457 problem. A missing provider App
// grant names, under apps, the App by muster's name for it and, when the
// service behind keeps the grant itself, under connectUrl where the person
// connects GitHub to it: a link bound to the authenticated person, for their
// browser.
func (h *REST) writeError(w http.ResponseWriter, err error) {
	t, detail := classify(err)
	if t.Status >= http.StatusInternalServerError {
		h.log.Error("request failed", "status", t.Status, "error", err)
	}
	answer := t.New(detail)
	deprecated := errorDetail{Code: t.Code, Message: err.Error()}
	if grant, ok := errors.AsType[*agents.GrantRequiredError](err); ok {
		answer.Extensions["apps"] = grant.Apps
		if grant.ConnectURL != "" {
			answer.Extensions["connectUrl"] = grant.ConnectURL
		}
		deprecated.Grant = &grantDetail{App: grant.Apps[0], ConnectURL: grant.ConnectURL}
	}
	answer.Extensions["error"] = deprecated
	httpx.WriteProblem(w, answer)
}

const errorDocs = "https://github.com/giantswarm/agent-manager/blob/main/docs/errors.md#"

// errorTypes maps the domain sentinels, in match order, to the problem they
// answer. docs/errors.md documents agent-manager's own.
var errorTypes = []struct {
	sentinel error
	problem  problem.Type
}{
	{organizations.ErrAlreadyExists, problem.AlreadyExists},
	{agents.ErrNotFound, problem.NotFound},
	{agents.ErrInvalid, problem.InvalidRequest},
	{agents.ErrGitOpsOwned, problem.GitOpsOwned},
	{agents.ErrAuthRequired, problem.AuthRequired},
	{agents.ErrConflict, problem.Conflict},
	{agents.ErrForbidden, problem.Forbidden},
	{agents.ErrInvalidToken, problem.InvalidToken},
	{agents.ErrUnsupported, problem.Unsupported},
	{agents.ErrApprovalUnavailable, problem.Type{URI: errorDocs + "approval_unavailable", Title: "Tool approval unavailable", Status: http.StatusServiceUnavailable, Code: "approval_unavailable"}},
	{agents.ErrCloneCredential, problem.Type{URI: errorDocs + "clone_credential_unusable", Title: "Clone credential unusable", Status: http.StatusServiceUnavailable, Code: "clone_credential_unusable"}},
}

// classify is the problem err answers, the same for REST and MCP, and its
// detail: err's message without the lead of its sentinel, which the code
// repeats.
func classify(err error) (problem.Type, string) {
	if grant, ok := errors.AsType[*agents.GrantRequiredError](err); ok {
		return problem.GrantRequired, grant.Reason
	}
	for _, c := range errorTypes {
		if errors.Is(err, c.sentinel) {
			return c.problem, strings.TrimPrefix(err.Error(), c.sentinel.Error()+": ")
		}
	}
	return problem.BackendError, err.Error()
}

// writeCompactJSON answers 200 with v unindented: a session read is bounded
// by maxBytes measured on compact JSON.
func writeCompactJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}
