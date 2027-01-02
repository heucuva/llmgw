package gateway

import (
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"text/template"
	"unicode/utf8"

	"github.com/heucuva/llmgw/internal/documents"
	"github.com/heucuva/llmgw/internal/toolmenu"
	"github.com/heucuva/llmgw/internal/units"
)

const (
	ResumeHeader              = "X-LLMGW-Resume"
	RunHeader                 = "X-LLMGW-Run"
	defaultRounds             = 16
	defaultComponents         = 16
	defaultCalls              = 8
	defaultToolCallRetries    = 1
	defaultDelegationRetries  = 1
	defaultCapacityRecoveries = 1
	defaultOutputRecoveries   = 1
	defaultPage               = 16 << 10
	defaultTask               = 64 << 10
	defaultSummary            = 240
	defaultContinue           = `(?i)^\s*(?:please\s+)?(?:continue|resume|go on|keep going|carry on|proceed|pick up where (?:you|we) left off)(?:\s+(?:please|the plan|the work|from here|with the plan))?[.!\s]*$`
	defaultFinish             = `(?i)(?:^|[.!?;,:\n]\s*|\s+(?:and|then)\s+)(?:please\s+)?(?:(?:keep (?:going|working)|continue(?: working)?|work|proceed|carry on|run|don['\x{2019}]?t stop|do not stop)\s+(?:to completion|until\s+(?:(?:you(?:['\x{2019}]re| are)|it(?:['\x{2019}]s| is)|the (?:task|work|plan) is|everything is|we are|all (?:tasks|steps) are)\s+)?(?:all\s+)?(?:done|finished|complete|completed|completion))|finish (?:it|the (?:task|job|work|plan)) (?:without (?:pausing|stopping)|in one go))(?:,? please)?[.!\s]*$`
)

var defaultRecoveryReply = defaultMessages.Planner.RecoveryReply

type PlannerPolicy struct {
	StreamProgress          *bool               `json:"stream_progress,omitempty"`
	StreamUpstreamResponses *bool               `json:"stream_upstream_responses,omitempty"`
	ChatInputFallback       *bool               `json:"chat_fallback_on_invalid_input,omitempty"`
	ClientTools             map[string]string   `json:"client_tools,omitzero"`
	ToolSelection           toolmenu.Policy     `json:"tool_selection,omitzero"`
	ToolDescriptions        map[string]string   `json:"tool_descriptions,omitempty"`
	ClientPrompt            string              `json:"client_prompt,omitempty"`
	RoleRoutes              map[string]Workload `json:"role_routes,omitempty"`
	TaskPrompt              string              `json:"task_prompt,omitempty"`
	WorkflowLabel           string              `json:"workflow_label,omitempty"`
	CompletedLabel          string              `json:"completed_label,omitempty"`
	OutstandingLabel        string              `json:"outstanding_label,omitempty"`
	ConflictingIDLabel      string              `json:"conflicting_id_label,omitempty"`
	AvailableIDLabel        string              `json:"available_id_label,omitempty"`
	WorkerPrompt            string              `json:"worker_prompt,omitempty"`
	ReviewPrompt            string              `json:"review_prompt,omitempty"`
	RevisionPrompt          string              `json:"revision_prompt,omitempty"`
	Mode                    string              `json:"mode,omitempty"`
	FollowupWorkload        Workload            `json:"followup_workload,omitempty"`
	Workflows               map[Workload]string `json:"workflows,omitempty"`
	SoftRounds              *int                `json:"soft_rounds,omitempty"`
	MaxComponents           int                 `json:"max_components,omitempty"`
	MaxCalls                int                 `json:"max_calls,omitempty"`
	MaxQueuedCalls          int                 `json:"max_queued_calls,omitempty"`
	ToolCallRetries         *int                `json:"tool_call_retries,omitempty"`
	ToolCallRetryPrompt     string              `json:"tool_call_retry_prompt,omitempty"`
	DelegationRetries       *int                `json:"delegation_retries,omitempty"`
	DelegationRetryPrompt   string              `json:"delegation_retry_prompt,omitempty"`
	CapacityRecoveries      *int                `json:"capacity_recoveries,omitempty"`
	CapacityPrompt          string              `json:"capacity_recovery_prompt,omitempty"`
	OutputRecoveries        *int                `json:"output_recoveries,omitempty"`
	OutputRecoveryPrompt    string              `json:"output_recovery_prompt,omitempty"`
	Compaction              CompactionPolicy    `json:"compaction,omitzero"`
	ComponentBytes          units.ByteSize      `json:"component_bytes,omitempty"`
	ReadPageBytes           units.ByteSize      `json:"read_page_bytes,omitempty"`
	SummaryRunes            int                 `json:"summary_runes,omitempty"`
	Prompt                  string              `json:"prompt,omitempty"`
	ContinuePattern         string              `json:"continue_pattern,omitempty"`
	FinishPattern           string              `json:"finish_pattern,omitempty"`
	ResumeHint              string              `json:"resume_hint,omitempty"`
	CheckpointTemplate      string              `json:"checkpoint_template,omitempty"`
	RequireFirstAction      *bool               `json:"require_first_action,omitempty"`
	MissingToolState        string              `json:"missing_tool_state,omitempty"`
	RedeliverInterrupted    *bool               `json:"redeliver_interrupted,omitempty"`
	RecoveryPrompt          string              `json:"recovery_prompt,omitempty"`
	RecoveryReply           string              `json:"recovery_reply,omitempty"`
	ContinuationMessage     string              `json:"continuation_message,omitempty"`
	ConflictMessage         string              `json:"conflict_message,omitempty"`
	StreamErrorMessage      string              `json:"stream_error_message,omitempty"`
}

func (policy PlannerPolicy) withDefaults() PlannerPolicy {
	policy.Mode = cmp.Or(policy.Mode, toolsMode)
	policy.ToolSelection = policy.ToolSelection.WithDefaults()
	if policy.StreamProgress == nil {
		policy.StreamProgress = new(false)
	}

	if policy.StreamUpstreamResponses == nil {
		policy.StreamUpstreamResponses = new(true)
	}

	if policy.ChatInputFallback == nil {
		policy.ChatInputFallback = new(true)
	}

	if policy.ClientTools == nil {
		policy.ClientTools = map[string]string{
			"runSubagent":      agentTool,
			"run_subagent":     agentTool,
			"task":             agentTool,
			"manage_todo_list": progressTool,
			"write_todos":      progressTool,
		}
	}

	descriptions := make(map[string]string, len(internalTools))
	for _, tool := range internalTools {
		descriptions[tool.Function.Name] = tool.Function.Description
	}

	for name, description := range policy.ToolDescriptions {
		descriptions[name] = description
	}

	policy.ToolDescriptions = descriptions
	policy.ClientPrompt = cmp.Or(policy.ClientPrompt, defaultClientPrompt)
	policy.TaskPrompt = cmp.Or(policy.TaskPrompt, defaultTaskPrompt)
	policy.WorkflowLabel = cmp.Or(policy.WorkflowLabel, defaultMessages.Planner.WorkflowLabel)
	policy.CompletedLabel = cmp.Or(policy.CompletedLabel, defaultMessages.Planner.CompletedLabel)
	policy.OutstandingLabel = cmp.Or(policy.OutstandingLabel, defaultMessages.Planner.OutstandingLabel)
	policy.ConflictingIDLabel = cmp.Or(policy.ConflictingIDLabel, defaultMessages.Planner.ConflictingIDLabel)
	policy.AvailableIDLabel = cmp.Or(policy.AvailableIDLabel, defaultMessages.Planner.AvailableIDLabel)
	policy.WorkerPrompt = cmp.Or(policy.WorkerPrompt, defaultWorkerPrompt)
	policy.ReviewPrompt = cmp.Or(policy.ReviewPrompt, defaultReviewPrompt)
	policy.RevisionPrompt = cmp.Or(policy.RevisionPrompt, defaultRevisionPrompt)
	workflows := map[Workload]string{Simple: directFlow, Standard: delegateFlow, Complex: reviewFlow}
	for label, flow := range policy.Workflows {
		workflows[label] = flow
	}

	policy.Workflows = workflows
	if policy.SoftRounds == nil {
		policy.SoftRounds = new(defaultRounds)
	}

	if policy.RequireFirstAction == nil {
		policy.RequireFirstAction = new(true)
	}

	if policy.ToolCallRetries == nil {
		policy.ToolCallRetries = new(defaultToolCallRetries)
	}

	policy.ToolCallRetryPrompt = cmp.Or(policy.ToolCallRetryPrompt, defaultToolCallRetryPrompt)
	if policy.DelegationRetries == nil {
		policy.DelegationRetries = new(defaultDelegationRetries)
	}

	policy.DelegationRetryPrompt = cmp.Or(policy.DelegationRetryPrompt, defaultDelegationRetryPrompt)
	if policy.OutputRecoveries == nil {
		policy.OutputRecoveries = new(defaultOutputRecoveries)
	}

	if policy.CapacityRecoveries == nil {
		policy.CapacityRecoveries = new(defaultCapacityRecoveries)
	}

	policy.CapacityPrompt = cmp.Or(policy.CapacityPrompt, defaultCapacityPrompt)
	policy.OutputRecoveryPrompt = cmp.Or(policy.OutputRecoveryPrompt, defaultOutputRecoveryPrompt)
	policy.Compaction = policy.Compaction.withDefaults()
	policy.MaxComponents = cmp.Or(policy.MaxComponents, defaultComponents)
	policy.MaxCalls = cmp.Or(policy.MaxCalls, defaultCalls)
	policy.ComponentBytes = cmp.Or(policy.ComponentBytes, defaultTask)
	policy.ReadPageBytes = cmp.Or(policy.ReadPageBytes, defaultPage)
	policy.SummaryRunes = cmp.Or(policy.SummaryRunes, defaultSummary)
	policy.Prompt = cmp.Or(policy.Prompt, defaultPlannerPrompt)
	policy.ContinuePattern = cmp.Or(policy.ContinuePattern, defaultContinue)
	policy.FinishPattern = cmp.Or(policy.FinishPattern, defaultFinish)
	policy.ResumeHint = cmp.Or(policy.ResumeHint, defaultMessages.Planner.ResumeHint)
	policy.CheckpointTemplate = cmp.Or(policy.CheckpointTemplate, defaultCheckpointTemplate)
	policy.MissingToolState = cmp.Or(policy.MissingToolState, "replan")
	if policy.RedeliverInterrupted == nil {
		policy.RedeliverInterrupted = new(true)
	}

	policy.RecoveryPrompt = cmp.Or(policy.RecoveryPrompt, defaultRecoveryPrompt)
	policy.RecoveryReply = cmp.Or(policy.RecoveryReply, defaultRecoveryReply)
	policy.ContinuationMessage = cmp.Or(policy.ContinuationMessage, defaultMessages.Planner.ContinuationMessage)
	policy.ConflictMessage = cmp.Or(policy.ConflictMessage, defaultMessages.Planner.ConflictMessage)
	policy.StreamErrorMessage = cmp.Or(policy.StreamErrorMessage, defaultMessages.Planner.StreamErrorMessage)
	return policy
}

type planningPolicy struct {
	PlannerPolicy
	resume, finish *regexp.Regexp
	checkpointText *template.Template
}

type checkpointReport struct {
	Goal          string
	Lookups       int
	ReturnedTools string
	Completed     []string
	Blocked       int
	Reason        string
	ResumeHint    string
}

func (policy PlannerPolicy) compile() (planningPolicy, error) {
	policy = policy.withDefaults()
	if err := policy.ToolSelection.Validate(); err != nil {
		return planningPolicy{}, fmt.Errorf("planner.tool_selection: %w", err)
	}

	for name, kind := range policy.ClientTools {
		if strings.TrimSpace(name) != name || name == "" || strings.HasPrefix(name, "llmgw_") || kind != agentTool && kind != progressTool {
			return planningPolicy{}, fmt.Errorf("invalid planner.client_tools entry %q: %q", name, kind)
		}
	}

	if len(policy.ToolDescriptions) != len(internalTools) {
		return planningPolicy{}, errors.New("planner.tool_descriptions contains an unknown internal tool")
	}

	for name, description := range policy.ToolDescriptions {
		if strings.TrimSpace(description) == "" {
			return planningPolicy{}, fmt.Errorf("planner.tool_descriptions.%s must be nonblank", name)
		}
	}

	if strings.TrimSpace(policy.ContinuationMessage) == "" || strings.TrimSpace(policy.ConflictMessage) == "" || strings.TrimSpace(policy.StreamErrorMessage) == "" {
		return planningPolicy{}, errors.New("planner continuation_message, conflict_message and stream_error_message must be nonblank")
	}

	for _, prompt := range []string{policy.TaskPrompt, policy.WorkerPrompt, policy.ReviewPrompt, policy.RevisionPrompt, policy.ClientPrompt} {
		if strings.TrimSpace(prompt) == "" {
			return planningPolicy{}, errors.New("adaptive planner prompts must be nonblank")
		}
	}

	for role, label := range policy.RoleRoutes {
		if !validRole(role) || !routeName.MatchString(string(label)) {
			return planningPolicy{}, fmt.Errorf("invalid planner.role_routes entry %q: %q", role, label)
		}
	}

	for _, label := range []string{policy.WorkflowLabel, policy.CompletedLabel, policy.OutstandingLabel, policy.ConflictingIDLabel, policy.AvailableIDLabel} {
		if strings.TrimSpace(label) == "" || strings.ContainsAny(label, "\r\n") {
			return planningPolicy{}, errors.New("planner workflow_label, completed_label, outstanding_label, conflicting_id_label and available_id_label must be nonblank single lines")
		}
	}

	if policy.Mode != toolsMode && policy.Mode != adaptiveMode {
		return planningPolicy{}, errors.New("planner.mode must be tools or adaptive")
	}

	for label, flow := range policy.Workflows {
		if !routeName.MatchString(string(label)) {
			return planningPolicy{}, fmt.Errorf("invalid planner.workflows label %q", label)
		}

		switch flow {
		case directFlow, delegateFlow, parallelFlow, reviewFlow:
		default:
			return planningPolicy{}, fmt.Errorf("invalid planner workflow %q", flow)
		}
	}

	if policy.MaxQueuedCalls < 0 {
		return planningPolicy{}, errors.New("planner.max_queued_calls must be nonnegative")
	}

	if *policy.ToolCallRetries < 0 || strings.TrimSpace(policy.ToolCallRetryPrompt) == "" {
		return planningPolicy{}, errors.New("planner.tool_call_retries must be nonnegative and tool_call_retry_prompt must be nonblank")
	}

	if *policy.DelegationRetries < 0 || strings.TrimSpace(policy.DelegationRetryPrompt) == "" {
		return planningPolicy{}, errors.New("planner.delegation_retries must be nonnegative and delegation_retry_prompt must be nonblank")
	}

	if *policy.CapacityRecoveries < 0 || strings.TrimSpace(policy.CapacityPrompt) == "" {
		return planningPolicy{}, errors.New("planner.capacity_recoveries must be nonnegative and capacity_recovery_prompt must be nonblank")
	}

	if *policy.OutputRecoveries < 0 || strings.TrimSpace(policy.OutputRecoveryPrompt) == "" {
		return planningPolicy{}, errors.New("planner.output_recoveries must be nonnegative and output_recovery_prompt must be nonblank")
	}

	if err := policy.Compaction.validate(); err != nil {
		return planningPolicy{}, err
	}

	switch policy.MissingToolState {
	case "replan", "reply", "error":
	default:
		return planningPolicy{}, errors.New("planner.missing_tool_state must be replan, reply or error")
	}

	if strings.TrimSpace(policy.RecoveryPrompt) == "" || strings.TrimSpace(policy.RecoveryReply) == "" {
		return planningPolicy{}, errors.New("planner recovery prompt and reply must be nonblank")
	}

	if policy.ReadPageBytes < utf8.UTFMax {
		return planningPolicy{}, errors.New("planner.read_page_bytes must fit one UTF-8 character")
	}

	if *policy.SoftRounds < 0 || policy.MaxComponents < 1 || policy.MaxCalls < 1 || policy.ComponentBytes < 1 || policy.SummaryRunes < 1 || strings.TrimSpace(policy.ResumeHint) == "" || strings.TrimSpace(policy.Prompt) == "" {
		return planningPolicy{}, errors.New("invalid planner policy: soft_rounds must be nonnegative, other sizes positive and text nonblank")
	}

	resume, err := regexp.Compile(policy.ContinuePattern)
	if err != nil || resume.MatchString("") {
		return planningPolicy{}, errors.New("invalid planner.continue_pattern or matches empty input")
	}

	finish, err := regexp.Compile(policy.FinishPattern)
	if err != nil || finish.MatchString("") {
		return planningPolicy{}, errors.New("invalid planner.finish_pattern or matches empty input")
	}

	if strings.TrimSpace(policy.CheckpointTemplate) == "" {
		return planningPolicy{}, errors.New("planner.checkpoint_template must be nonblank")
	}

	checkpointText, err := template.New("planner.checkpoint_template").Parse(policy.CheckpointTemplate)
	if err != nil {
		return planningPolicy{}, err
	}

	for _, example := range []checkpointReport{{}, {Lookups: 1, Completed: []string{"task"}, Blocked: 1, Reason: "paused", ReturnedTools: "tool"}} {
		if err := checkpointText.Execute(io.Discard, example); err != nil {
			return planningPolicy{}, err
		}
	}

	return planningPolicy{PlannerPolicy: policy, resume: resume, finish: finish, checkpointText: checkpointText}, nil
}

type planControl struct {
	pools      map[string]string
	concurrent int
	queued     *int
	work       Workload
	category   string
	workflow   string
	resumeID   string
	mode       string
	goal       string
}

func turnText(turn planTurn) string {
	var text string
	if json.Unmarshal(turn.Content, &text) == nil {
		return text
	}

	var parts []struct{ Text string }
	if json.Unmarshal(turn.Content, &parts) == nil {
		var joined strings.Builder
		for _, part := range parts {
			joined.WriteString(part.Text)
		}

		return joined.String()
	}

	return text
}

func fingerprint(api string, turns []planTurn) string {
	digest := sha256.New()
	encoder := json.NewEncoder(digest)
	encoder.Encode(api)
	for _, turn := range turns {
		if turn.Role == "user" || turn.Role == "assistant" {
			encoder.Encode([]string{turn.Role, strings.TrimSpace(turnText(turn))})
		}
	}

	return fmt.Sprintf("%x", digest.Sum(nil))
}

func (gateway *router) control(api string, body map[string]json.RawMessage, req *http.Request, owner, user string) (planControl, error) {
	control := planControl{resumeID: req.Header.Get(ResumeHeader), mode: req.Header.Get(RunHeader), goal: userRequest(user)}
	if control.mode == directFlow {
		if control.resumeID != "" || pendingHandoff(api, body) {
			return control, errors.New("direct execution cannot resume a private plan")
		}

		return control, nil
	}

	if control.mode != "" && control.mode != "normal" && control.mode != "until-complete" {
		return control, errors.New("X-LLMGW-Run must be normal, until-complete or direct")
	}

	if control.resumeID != "" || (!gateway.planning.resume.MatchString(control.goal) && !gateway.planning.finish.MatchString(control.goal)) {
		return control, nil
	}

	turns, err := plannerTurns(api, body)
	if err != nil || len(turns) < 2 || turns[len(turns)-1].Role != "user" {
		return control, nil
	}

	last := turns[len(turns)-2]
	if last.Role != "assistant" || !strings.HasSuffix(strings.TrimSpace(turnText(last)), strings.TrimSpace(gateway.planning.ResumeHint)) {
		return control, nil
	}

	control.resumeID, err = gateway.documents.Checkpoint(owner, fingerprint(api, turns[:len(turns)-1]))
	return control, err
}

func (policy planningPolicy) preview(value string) string {
	text := []rune(strings.Join(strings.Fields(value), " "))
	if len(text) > policy.SummaryRunes {
		return string(text[:policy.SummaryRunes]) + "..."
	}

	return string(text)
}

func (gateway *router) checkpoint(owner string, plan *planState, activity *requestLog, reason string) (planTurn, int, error) {
	data := checkpointReport{
		Goal:          plan.Goal,
		Lookups:       plan.Lookups,
		ReturnedTools: strings.Join(plan.ReturnedTools, ", "),
		Blocked:       len(plan.Blocked),
		Reason:        reason,
		ResumeHint:    gateway.planning.ResumeHint,
	}
	for _, part := range plan.Completed {
		data.Completed = append(data.Completed, part.Title)
	}

	var report strings.Builder
	if err := gateway.planning.checkpointText.Execute(&report, data); err != nil || strings.TrimSpace(report.String()) == "" {
		return planTurn{}, http.StatusInternalServerError, errors.New("could not render planner.checkpoint_template")
	}

	reply := textTurn("assistant", report.String())
	plan.Checkpoint = true
	if plan.resumeID != "" && *gateway.planning.RedeliverInterrupted {
		plan.CheckpointReply = report.String()
	}

	marker := fingerprint(plan.API, append(plan.transcript, reply))
	id, err := gateway.documents.SaveTurn(owner, plan, marker, plan.resumeID, plan.recoveryID)
	if errors.Is(err, documents.ErrQuota) {
		return planTurn{}, http.StatusInsufficientStorage, err
	}

	if err != nil {
		return planTurn{}, http.StatusInternalServerError, errors.New("could not save encrypted checkpoint")
	}

	plan.savedID = id
	activity.Header().Set(ResumeHeader, id)
	return reply, 0, nil
}
