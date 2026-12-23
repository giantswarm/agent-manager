package agents

import (
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/giantswarm/agent-manager/internal/approvalgrants"
)

// SetApproval is set_agent_approval: new settings for entries of the agent's
// tool list, and of the entries without one. The only write that grants an Allow over a
// connector's Ask, after a connector-admin check per connector.
type SetApproval struct {
	Location
	Name string `json:"name"`
	// Settings sets each named entry's setting; "" removes it (the entry
	// stays, without a setting). Entries not named keep theirs.
	Settings map[string]string `json:"settings,omitempty"`
	// ToolApproval sets the setting of the entries without their own; "" removes it; nil keeps it.
	ToolApproval *string `json:"toolApproval,omitempty"`
	// DeprecatedDefault is ToolApproval under its former name.
	DeprecatedDefault *string `json:"default,omitempty"`
	// Force writes to a suspended release anyway.
	Force bool `json:"force,omitempty"`
	// ETag refuses the write when the release moved since the caller read
	// it (Update.ETag).
	ETag string `json:"etag,omitempty"`
	// ExpectedGeneration refuses the write when the release moved since
	// the caller read it (Update.ExpectedGeneration); replaced by ETag.
	ExpectedGeneration *int64 `json:"expectedGeneration,omitempty"`
	WriteOptions
}

// SetApprovalBefore is the list before the save.
type SetApprovalBefore struct {
	Tools        ToolList `json:"toolSettings"`
	ToolApproval string   `json:"toolApproval,omitempty"`
	// DeprecatedDefaultApproval repeats ToolApproval under its former name.
	DeprecatedDefaultApproval string `json:"defaultApproval,omitempty"`
}

// SetApprovalAgent is the agent set_agent_approval saved: who it is, and the
// etag of the release the save left, for the caller's next write.
type SetApprovalAgent struct {
	approvalgrants.Agent
	ETag string `json:"etag,omitempty"`
}

// SetApprovalResult is set_agent_approval's answer.
type SetApprovalResult struct {
	Agent SetApprovalAgent `json:"agent"`
	// Tools and ToolApproval are the list and its setting after the save, named
	// as get_agent names them.
	Tools        ToolList `json:"toolSettings"`
	ToolApproval string   `json:"toolApproval,omitempty"`
	// DeprecatedDefaultApproval repeats ToolApproval under its former name.
	DeprecatedDefaultApproval string            `json:"defaultApproval,omitempty"`
	Before                    SetApprovalBefore `json:"before"`
	Grants                    []GrantView       `json:"grants"`
	Dropped                   []DroppedGrant    `json:"dropped,omitempty"`
	SessionSync
	// RequestedBy is the authenticated caller the write ran as.
	RequestedBy string `json:"requestedBy,omitempty"`
	WriteOutcome
}

// SetApproval changes approval settings of an agent's tool list. An Allow it
// names (or a default Allow) that selects a tool whose connector asks needs
// the caller to be a connector admin of that connector (update mcpservers in
// its namespace, asked as the caller); it is then recorded as a grant at the
// generation the save wrote. Every other grant of the agent follows the save
// as any save's does (settleGrants).
func (s *Service) SetApproval(ctx context.Context, in SetApproval) (*SetApprovalResult, error) {
	if err := ValidateName(in.Name); err != nil {
		return nil, err
	}
	if err := foldDeprecatedDefault(&in.ToolApproval, &in.DeprecatedDefault); err != nil {
		return nil, err
	}
	mode, err := s.checkMode(in.WriteOptions)
	if err != nil {
		return nil, err
	}
	st, err := s.site(ctx, in.Location)
	if err != nil {
		return nil, err
	}
	hr, _, err := s.writableHelmRelease(ctx, st, in.Name, in.Force, mode == ModeCommit)
	if err != nil {
		return nil, err
	}
	// A stale etag is a conflict before the settings are checked against a
	// list the caller never saw; Update checks it again on every attempt.
	// expectedGeneration keeps its old order: checked by Update only.
	if in.ETag != "" {
		if err := s.checkReleaseRead(Update{Name: in.Name, ETag: in.ETag}, hr); err != nil {
			return nil, err
		}
	}
	values, _, _ := unstructured.NestedMap(hr.Object, "spec", "values")
	if mode == ModeCommit {
		// The save starts from the release's file in git (Update), so the
		// list it changes is that file's.
		if _, _, values, err = s.releaseInGit(ctx, st, hr, in.Name, in.WriteOptions); err != nil {
			return nil, err
		}
	}
	before, beforeToolApproval := toolListFromValues(values)
	upd, err := s.prepareApprovalUpdate(ctx, in, hr, before, beforeToolApproval, mode)
	if err != nil {
		return nil, err
	}
	res, err := s.Update(ctx, upd)
	if err != nil {
		return nil, err
	}
	out := &SetApprovalResult{
		// The uid and etag of the release the save checked or wrote: both
		// from Update, so they name the same release even when it was
		// recreated while the approval was prepared.
		Agent:        SetApprovalAgent{Agent: approvalgrants.Agent{UID: orDefault(res.Agent.releaseUID, string(hr.GetUID())), Namespace: st.ns(), Name: in.Name}, ETag: res.Agent.ETag},
		Tools:        *upd.Tools,
		ToolApproval: *upd.ToolApproval, DeprecatedDefaultApproval: *upd.ToolApproval,
		Before:  SetApprovalBefore{Tools: before, ToolApproval: beforeToolApproval, DeprecatedDefaultApproval: beforeToolApproval},
		Grants:  res.Grants,
		Dropped: res.Dropped,

		SessionSync: res.SessionSync,

		RequestedBy:  RequestedBy(ctx),
		WriteOutcome: res.WriteOutcome,
	}
	if out.Grants == nil {
		out.Grants = []GrantView{}
	}
	return out, nil
}

func (s *Service) prepareApprovalUpdate(ctx context.Context, in SetApproval, hr *unstructured.Unstructured, before ToolList, beforeToolApproval, mode string) (Update, error) {
	if !s.chartTakesToolApproval(ctx) {
		return Update{}, fmt.Errorf("%w: the agent chart %s has no tool approval settings (tools, toolApproval); use a chart that has them", ErrUnsupported, orDefault(s.chartVersion(ctx), "in use"))
	}
	if !s.sendsApproval() {
		return Update{}, errNoBinding
	}
	if before == nil {
		return Update{}, invalidf("the release of agent %s sets no tool list to set approvals on, so it has its chart's default; set its list with update_agent_access first", in.Name)
	}
	if len(in.Settings) == 0 && in.ToolApproval == nil {
		return Update{}, invalidf("set_agent_approval needs settings (per entry) or toolApproval")
	}
	for entry, setting := range in.Settings {
		if setting != "" && !validSetting(setting) {
			return Update{}, invalidf("settings[%q]: %q is not Allow, Ask, Block or \"\" (removes the setting)", entry, setting)
		}
	}
	if in.ToolApproval != nil {
		if err := ValidateToolApproval(*in.ToolApproval); err != nil {
			return Update{}, err
		}
	}
	list := append(ToolList{}, before...)
	named := map[string]bool{}
	for _, entry := range sortedKeys(in.Settings) {
		i := indexOfEntry(list, entry)
		if i < 0 {
			return Update{}, invalidf("set_agent_approval changes the settings of entries the agent lists; %q is not one of them: add it with update_agent_access", entry)
		}
		list[i].Setting = in.Settings[entry]
		if list[i].Setting == SettingAllow {
			named[entry] = true
		}
	}
	def := beforeToolApproval
	if in.ToolApproval != nil {
		def = *in.ToolApproval
		if def == SettingAllow {
			named[DefaultEntry] = true
		}
	}
	if err := ValidateToolList(list, true); err != nil {
		return Update{}, err
	}
	needs, err := s.grantNeeds(ctx, list, def, named)
	if err != nil {
		return Update{}, err
	}
	if len(needs) > 0 {
		if err := s.requireGrantable(ctx, hr, mode, needs); err != nil {
			return Update{}, err
		}
	}
	return Update{Location: in.Location, Name: in.Name, ETag: in.ETag, ExpectedGeneration: in.ExpectedGeneration, Tools: &list, ToolApproval: &def, Force: in.Force, WriteOptions: in.WriteOptions,
		tool: "set_agent_approval", approval: true, granted: needs, expectTools: &before, expectToolApproval: beforeToolApproval}, nil
}

// requireGrantable checks that the grants a save needs can be written: a
// live write of a release without valuesFrom, by a connector admin of each
// connector.
func (s *Service) requireGrantable(ctx context.Context, hr *unstructured.Unstructured, mode string, needs map[string][]Connector) error {
	if mode == ModeCommit {
		return invalidf("a grant is recorded only for a live write (mode apply); a release managed in git carries no grants")
	}
	if from, _, _ := unstructured.NestedSlice(hr.Object, "spec", "valuesFrom"); len(from) > 0 {
		return invalidf("HelmRelease %s/%s takes values from spec.valuesFrom, which agent-manager neither reads nor keeps, so it carries no grants", hr.GetNamespace(), hr.GetName())
	}
	if s.cfg.Grants == nil {
		return fmt.Errorf("%w: this agent-manager keeps no approval grants", ErrUnsupported)
	}
	memo := &adminMemo{s: s}
	for _, entry := range sortedKeys(needs) {
		for _, c := range needs[entry] {
			admin, err := memo.admin(ctx, c.Namespace)
			if err != nil {
				return err
			}
			if !admin {
				return forbiddenf("allowing %s over the Ask of connector %s needs a connector admin of it (update mcpservers in namespace %s); ask one to grant it with set_agent_approval", entry, c.Server, c.Namespace)
			}
		}
	}
	return nil
}

func indexOfEntry(l ToolList, selector string) int {
	for i, e := range l {
		if e.Selector == selector {
			return i
		}
	}
	return -1
}

// UpdateAs is Update for a save through the named tool (update_agent,
// update_agent_access): the tool names the save in messages and logs. The
// split of which fields each tool takes is the MCP layer's.
func (s *Service) UpdateAs(ctx context.Context, tool string, upd Update) (*UpdateResult, error) {
	upd.tool = tool
	return s.Update(ctx, upd)
}

// ApprovalChange contains the settings for a proposed set_agent_approval call.
type ApprovalChange struct {
	Settings     map[string]string `json:"settings,omitempty"`
	ToolApproval *string           `json:"toolApproval,omitempty"`
	// DeprecatedDefault is ToolApproval under its former name.
	DeprecatedDefault *string `json:"default,omitempty"`
}

// ValidateUpdateAs is ValidateUpdate for a save through the named tool.
func (s *Service) ValidateUpdateAs(ctx context.Context, tool string, upd Update, approval *ApprovalChange) (*ValidateResult, error) {
	upd.tool = tool
	return s.validateUpdate(ctx, upd, approval)
}
