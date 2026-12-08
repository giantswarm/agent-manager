// Package api exposes the service twice from one process: REST/JSON under
// /api/v1 for the portal backend, and MCP tools for muster. Both map onto the
// same service methods so behavior cannot drift between them.
package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"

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
// organizations' public agents to the public listing and serves the
// credential form's routes, which answer unsupported without it.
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

// Register mounts the routes on mux.
func (h *REST) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET "+Prefix+"/info", h.getInfo)
	mux.HandleFunc("GET "+Prefix+"/openapi.yaml", h.getOpenAPI)
	mux.HandleFunc("GET "+Prefix+"/agents", h.listAgents)
	mux.HandleFunc("POST "+Prefix+"/agents", h.createAgent)
	mux.HandleFunc("POST "+Prefix+"/agents/validate", h.validateAgent)
	mux.HandleFunc("GET "+Prefix+"/agents/{namespace}/{name}", h.getAgent)
	mux.HandleFunc("PATCH "+Prefix+"/agents/{namespace}/{name}", h.updateAgent)
	mux.HandleFunc("DELETE "+Prefix+"/agents/{namespace}/{name}", h.deleteAgent)
	mux.HandleFunc("GET "+Prefix+"/agents/{namespace}/{name}/status", h.getAgentStatus)
	mux.HandleFunc("GET "+Prefix+"/modelconfigs", h.listModelConfigs)
	mux.HandleFunc("GET "+Prefix+"/egresspolicies", h.listEgressPolicies)
	mux.HandleFunc("GET "+Prefix+"/skills", h.listSkills)
	mux.HandleFunc("GET "+Prefix+"/agents/{namespace}/{name}/sessions", h.listSessions)
	mux.HandleFunc("POST "+Prefix+"/agents/{namespace}/{name}/sessions", h.startSession)
	mux.HandleFunc("GET "+Prefix+"/sessions/{id}", h.getSession)
	mux.HandleFunc("PATCH "+Prefix+"/sessions/{id}", h.renameSession)
	mux.HandleFunc("GET "+Prefix+"/sessions/{id}/turns/{turn}", h.getSessionTurn)
	mux.HandleFunc("DELETE "+Prefix+"/sessions/{id}", h.deleteSession)
	mux.HandleFunc("GET "+Prefix+"/toolchains/{name}/users", h.toolchainUsers)
	mux.HandleFunc("GET "+Prefix+"/organizations/{organization}/credentials/{secret}", h.getCredential)
	mux.HandleFunc("GET "+Prefix+"/credential-operations/{operation}", h.getCredentialOperation)
	mux.HandleFunc("POST "+Prefix+"/credential-operations/{operation}", h.saveCredentialOperation)
	mux.HandleFunc("DELETE "+Prefix+"/credential-operations/{operation}", h.cancelCredentialOperation)
}

type errorBody struct {
	Error errorDetail `json:"error"`
}

type errorDetail struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// validateRequest is the body of POST /agents/validate: a create spec, or an
// update when `update` is true (the spec's non-empty fields become the change).
// The spec's write options carry `mode`, checked as the write checks it.
type validateRequest struct {
	agents.Spec
	Update        bool `json:"update,omitempty"`
	Force         bool `json:"force,omitempty"`
	RefreshSkills bool `json:"refreshSkills,omitempty"`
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
	list, err := h.svc.List(r.Context(), loc, tagsQuery(q))
	if err != nil {
		h.writeError(w, err)
		return
	}
	if strings.EqualFold(q.Get("details"), "true") {
		writeJSON(w, http.StatusOK, map[string]any{fieldAgents: list})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{fieldAgents: agents.Summaries(list)})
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
	if req.Update {
		upd := SpecToUpdate(req.Spec)
		upd.Force = req.Force
		upd.RefreshSkills = req.RefreshSkills
		upd.WriteOptions = req.WriteOptions
		res, err = h.svc.ValidateUpdate(r.Context(), upd)
	} else {
		res, err = h.svc.ValidateCreate(r.Context(), req.Spec)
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
	res, err := h.svc.Delete(r.Context(), loc, r.PathValue("name"), force, opts)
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

// SpecToUpdate turns a full spec into a partial update: every non-empty field
// becomes a change, empty ones stay untouched. Used by validate (update mode)
// and by the MCP update tool, whose arguments are flat.
func SpecToUpdate(s agents.Spec) agents.Update {
	upd := agents.Update{Location: s.Location, Name: s.Name}
	str := func(v string) *string {
		if strings.TrimSpace(v) == "" {
			return nil
		}
		return &v
	}
	upd.DisplayName = str(s.DisplayName)
	upd.Description = str(s.Description)
	upd.SystemMessage = str(s.SystemMessage)
	upd.ModelConfig = str(s.ModelConfig)
	upd.Harness = str(s.Harness)
	upd.IconURL = str(s.IconURL)
	upd.DefaultWorkspace = str(s.DefaultWorkspace)
	if s.Tags != nil {
		tags := s.Tags
		upd.Tags = &tags
	}
	if s.DefaultToolchains != nil {
		toolchains := s.DefaultToolchains
		upd.DefaultToolchains = &toolchains
	}
	if s.Skills != nil {
		skills := s.Skills
		upd.Skills = &skills
	}
	if s.Toolset != nil {
		toolset := s.Toolset
		upd.Toolset = &toolset
	}
	if s.Connectors != nil {
		connectors := s.Connectors
		upd.Connectors = &connectors
	}
	upd.RemovedToolNames = s.RemovedToolNames
	upd.RemovedRuntime = s.RemovedRuntime
	if s.Labels != nil {
		labels := s.Labels
		upd.Labels = &labels
	}
	if s.Annotations != nil {
		annotations := s.Annotations
		upd.Annotations = &annotations
	}
	return upd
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

func (h *REST) writeError(w http.ResponseWriter, err error) {
	status, code := statusFor(err)
	if status >= http.StatusInternalServerError {
		h.log.Error("request failed", "status", status, "error", err)
	}
	writeJSON(w, status, errorBody{Error: errorDetail{Code: code, Message: err.Error()}})
}

// errorCodes maps the domain sentinels, in match order, to HTTP status and a
// stable code clients can switch on.
var errorCodes = []struct {
	sentinel error
	status   int
	code     string
}{
	{organizations.ErrCredentialOperationChanged, http.StatusPreconditionFailed, "precondition_failed"},
	{organizations.ErrCredentialConsumersChanged, http.StatusConflict, "credential_consumers_changed"},
	{organizations.ErrCredentialOperationOtherLogin, http.StatusForbidden, "credential_operation_other_login"},
	{organizations.ErrAlreadyExists, http.StatusConflict, "already_exists"},
	{errIfMatchRequired, http.StatusPreconditionRequired, "precondition_required"},
	{agents.ErrNotFound, http.StatusNotFound, "not_found"},
	{agents.ErrInvalid, http.StatusBadRequest, "invalid_request"},
	{agents.ErrGitOpsOwned, http.StatusConflict, "gitops_owned"},
	{agents.ErrAuthRequired, http.StatusUnauthorized, "auth_required"},
	{agents.ErrConflict, http.StatusConflict, "conflict"},
	{agents.ErrForbidden, http.StatusForbidden, "forbidden"},
	{agents.ErrUnauthenticated, http.StatusUnauthorized, "unauthenticated"},
	{agents.ErrUnsupported, http.StatusNotImplemented, "unsupported"},
	{agents.ErrApprovalUnavailable, http.StatusServiceUnavailable, "approval_unavailable"},
}

// statusFor maps domain errors to HTTP status and a stable code clients can
// switch on.
func statusFor(err error) (int, string) {
	status, code, _ := classify(err)
	return status, code
}

// classify is statusFor plus the sentinel that matched, nil for
// backend_error.
func classify(err error) (int, string, error) {
	for _, c := range errorCodes {
		if errors.Is(err, c.sentinel) {
			return c.status, c.code, c.sentinel
		}
	}
	return http.StatusBadGateway, "backend_error", nil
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
