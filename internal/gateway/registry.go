package gateway

import (
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/decision"
	"github.com/heucuva/llmgw/internal/units"
	"github.com/heucuva/llmgw/internal/workflow/inference"
)

const (
	MaxConcurrentHeader = "X-LLMGW-Max-Concurrent"
	MaxQueuedHeader     = "X-LLMGW-Max-Queued"
	RunIDHeader         = "X-LLMGW-Run-ID"
	agentWorkflow       = "agent"
	chatWorkflow        = "chat"
	classifyRouting     = "classify"
	listWorkflow        = "list-workflows"
	createWorkflow      = "create-workflow"
	legacyRouting       = "legacy"
	queryStage          = inference.Query
	defaultQueuedTasks  = 100
	defaultTodoTool     = "manage_todo_list"
)

type WorkflowRouting struct {
	CacheWorkloads  *bool                     `json:"cache_workloads,omitempty"`
	Enabled         *bool                     `json:"enabled,omitempty"`
	Default         string                    `json:"default,omitempty"`
	WorkflowPrompt  string                    `json:"workflow_prompt,omitempty"`
	CreatePrompt    string                    `json:"create_prompt,omitempty"`
	Personal        *bool                     `json:"personal,omitempty"`
	Rules           []decision.Rule[string]   `json:"rules,omitzero"`
	Workloads       []decision.Rule[Workload] `json:"workloads,omitzero"`
	Selectable      []string                  `json:"selectable,omitzero"`
	MaxActivePerKey int                       `json:"max_active_per_key"`
	AllowLimits     *bool                     `json:"allow_limits,omitempty"`
}

type WorkflowDefinition struct {
	Description        string                     `json:"description,omitempty"`
	ReadLoop           WorkflowReadLimits         `json:"read_loop,omitzero"`
	Inputs             map[string]inference.Input `json:"inputs,omitempty"`
	Roles              []string                   `json:"roles,omitzero"`
	ClientDelegation   *bool                      `json:"client_delegation,omitempty"`
	TaskPrompt         string                     `json:"task_prompt,omitempty"`
	ClientPrompt       string                     `json:"client_prompt,omitempty"`
	RevisionPrompt     string                     `json:"revision_prompt,omitempty"`
	Disabled           bool                       `json:"disabled"`
	Deleted            bool                       `json:"deleted,omitempty"`
	Steps              []WorkflowStep             `json:"steps,omitempty"`
	MaxConcurrent      int                        `json:"max_concurrent,omitempty"`
	MaxQueued          *int                       `json:"max_queued,omitempty"`
	MaxTasks           int                        `json:"max_tasks"`
	TaskTimeout        *units.Duration            `json:"task_timeout"`
	Priorities         map[string]int             `json:"priorities,omitzero"`
	RoleRoutes         map[string]Workload        `json:"role_routes,omitzero"`
	ClientContract     string                     `json:"client_contract,omitempty"`
	EventLimit         *int                       `json:"event_limit,omitempty"`
	TodoTool           string                     `json:"todo_tool,omitempty"`
	WorkerPrompt       string                     `json:"worker_prompt,omitempty"`
	RequireFirstAction *bool                      `json:"require_first_action,omitempty"`
}

type WorkflowStep = inference.Step[Workload]

type workflowFacts struct {
	requestFacts
	Text      string   `expr:"text"`
	Tools     []string `expr:"tools"`
	Subagent  bool     `expr:"subagent"`
	Progress  bool     `expr:"progress"`
	Role      string   `expr:"role"`
	Component bool     `expr:"component"`
	Workflow  string   `expr:"workflow"`
}

type compiledWorkflow struct {
	WorkflowDefinition
	schema    json.RawMessage
	program   inference.Program[Workload]
	signature string
}

type workflowRegistry struct {
	WorkflowRouting
	mu          sync.Mutex
	active      map[string]int
	definitions map[string]*compiledWorkflow
	disabled    map[string]bool
	route       decision.Table[workflowFacts, string]
	workload    decision.Table[workflowFacts, Workload]
}

func (config Config) workflowDefaults() (WorkflowRouting, map[string]WorkflowDefinition) {
	routing := config.Router
	if routing.Enabled == nil {
		routing.Enabled = new(true)
	}
	if routing.AllowLimits == nil {
		routing.AllowLimits = new(true)
	}
	if routing.CacheWorkloads == nil {
		routing.CacheWorkloads = new(false)
	}
	if routing.Personal == nil {
		routing.Personal = new(true)
	}

	routing.WorkflowPrompt = cmp.Or(routing.WorkflowPrompt, defaultMessages.Router.WorkflowPrompt)
	routing.CreatePrompt = cmp.Or(routing.CreatePrompt, defaultMessages.Router.CreatePrompt)
	routing.Default = cmp.Or(routing.Default, classifyRouting)
	if routing.Rules == nil && routing.Default == classifyRouting {
		routing.Rules = []decision.Rule[string]{}
	}

	if routing.Rules == nil {
		routing.Rules = []decision.Rule[string]{
			{
				When: `subagent || progress || ("read_file" in tools && "apply_patch" in tools)`,
				Then: agentWorkflow,
			},
		}
	}
	if routing.Workloads == nil {
		routing.Workloads = []decision.Rule[Workload]{}
	}
	if routing.Selectable == nil {
		routing.Selectable = []string{}
	}

	definitions := config.enrolledBuiltins()
	maps.Copy(definitions, config.Workflows)
	planner := config.Planner.withDefaults()
	for name, definition := range definitions {
		if definition.Disabled {
			continue
		}

		definition.MaxConcurrent = cmp.Or(definition.MaxConcurrent, planner.MaxComponents)
		if definition.MaxQueued == nil {
			definition.MaxQueued = new(defaultQueuedTasks)
		}
		if definition.Priorities == nil {
			definition.Priorities = map[string]int{}
		}
		if definition.Roles == nil {
			definition.Roles = slices.Clone(taskRoles)
		}
		if definition.ClientDelegation == nil {
			definition.ClientDelegation = new(false)
		}
		if definition.RoleRoutes == nil {
			definition.RoleRoutes = make(map[string]Workload, len(planner.RoleRoutes))
			for role, label := range planner.RoleRoutes {
				if slices.Contains(definition.Roles, role) {
					definition.RoleRoutes[role] = label
				}
			}
		}
		definition.ClientContract = cmp.Or(definition.ClientContract, "auto")
		if definition.EventLimit == nil {
			definition.EventLimit = new(defaultTaskEvents)
		}
		definition.TodoTool = cmp.Or(definition.TodoTool, defaultTodoTool)
		definition.TaskPrompt = cmp.Or(definition.TaskPrompt, planner.TaskPrompt)
		definition.ClientPrompt = cmp.Or(definition.ClientPrompt, planner.ClientPrompt)
		definition.RevisionPrompt = cmp.Or(definition.RevisionPrompt, planner.RevisionPrompt)
		definition.WorkerPrompt = cmp.Or(definition.WorkerPrompt, planner.WorkerPrompt)
		if definition.RequireFirstAction == nil {
			definition.RequireFirstAction = planner.RequireFirstAction
		}
		definitions[name] = definition
	}

	return routing, definitions
}

func (definition WorkflowDefinition) signature() string {
	definition.Steps = inference.SignatureSteps(definition.Steps)
	return fmt.Sprintf("%x", sha256.Sum256(planJSON(definition)))
}

type workflowSelection struct {
	pools    map[string]string
	classify bool
}

func (definition WorkflowDefinition) resolveInputs(values map[string]string) (workflowSelection, error) {
	for name := range values {
		if _, ok := definition.Inputs[name]; !ok {
			return workflowSelection{}, fmt.Errorf("unknown workflow input %q", name)
		}
	}

	if len(definition.Inputs) == 0 {
		return workflowSelection{}, nil
	}

	selection := workflowSelection{pools: make(map[string]string, len(definition.Inputs))}
	for name, input := range definition.Inputs {
		value, supplied := values[name]
		if !supplied {
			value = input.Default
		}

		index := slices.IndexFunc(input.Options, func(option inference.Option) bool { return option.Value == value })
		if index < 0 {
			return workflowSelection{}, fmt.Errorf("invalid option for workflow input %q", name)
		}

		option := input.Options[index]
		selection.pools[name] = option.PoolName()
		if option.Route == inference.ClassifierRoute {
			selection.classify = true
		}
	}

	return selection, nil
}

func (definition WorkflowDefinition) compile(name string, policy PlannerPolicy) (*compiledWorkflow, error) {
	for key, input := range definition.Inputs {
		if !routeName.MatchString(key) || !slices.ContainsFunc(definition.Steps, func(step WorkflowStep) bool { return step.PoolFrom == key }) {
			return nil, fmt.Errorf("invalid or unused workflow input %q", key)
		}

		if err := input.Validate(); err != nil {
			return nil, fmt.Errorf("inputs.%s: %w", key, err)
		}
	}

	for _, step := range definition.Steps {
		if step.PoolFrom == "" {
			continue
		}

		input, ok := definition.Inputs[step.PoolFrom]
		if !ok {
			return nil, fmt.Errorf("step %s: unknown pool_from input %q", step.Name, step.PoolFrom)
		}

		if step.Type != directFlow && slices.ContainsFunc(input.Options, func(option inference.Option) bool { return option.Route == inference.ClassifierRoute }) {
			return nil, fmt.Errorf("step %s: classifier routing requires a direct step", step.Name)
		}
	}

	if *definition.EventLimit < 0 {
		return nil, errors.New("event_limit must be nonnegative")
	}
	if definition.MaxConcurrent < 1 || definition.MaxConcurrent > policy.MaxComponents || *definition.MaxQueued < 0 || definition.MaxTasks < 0 || definition.TaskTimeout != nil && *definition.TaskTimeout <= 0 {
		return nil, errors.New("invalid task limits or max_concurrent exceeds planner.max_components")
	}
	for _, value := range []string{definition.WorkerPrompt, definition.TodoTool, definition.TaskPrompt, definition.ClientPrompt, definition.RevisionPrompt} {
		if strings.TrimSpace(value) == "" {
			return nil, errors.New("blank workflow prompt or todo_tool")
		}
	}
	if len(definition.Roles) == 0 {
		return nil, errors.New("expected at least one role")
	}
	for index, role := range definition.Roles {
		if !routeName.MatchString(role) || slices.Contains(definition.Roles[:index], role) {
			return nil, fmt.Errorf("invalid or duplicate role %q", role)
		}
	}
	for role := range definition.Priorities {
		if !slices.Contains(definition.Roles, role) {
			return nil, fmt.Errorf("unknown priority role %q", role)
		}
	}
	switch definition.ClientContract {
	case "auto", "progress", "none":
	case "todo":
		if policy.ClientTools[definition.TodoTool] != progressTool {
			return nil, errors.New("todo_tool must be a configured progress tool")
		}
	default:
		return nil, errors.New("invalid client_contract")
	}

	program, err := inference.Compile(name, definition.Steps, definition.Roles)
	if err != nil {
		return nil, err
	}

	if len(program.Queries)-definition.MaxConcurrent > *definition.MaxQueued || definition.MaxTasks > 0 && len(program.Queries) > definition.MaxTasks {
		return nil, errors.New("query graph exceeds task limits")
	}

	return &compiledWorkflow{
		WorkflowDefinition: definition,
		schema:             taskSchema(definition.Roles),
		program:            program,
		signature:          definition.signature(),
	}, nil
}

func (config Config) registry() (*workflowRegistry, error) {
	routing, definitions := config.workflowDefaults()
	if !strings.Contains(routing.WorkflowPrompt, "{workflows}") || strings.TrimSpace(routing.CreatePrompt) == "" {
		return nil, errors.New("router.workflow_prompt must include {workflows} and create_prompt must be nonblank")
	}

	if routing.MaxActivePerKey < 0 {
		return nil, errors.New("router.max_active_per_key must be nonnegative")
	}
	builtins := builtinWorkflows()
	registry := &workflowRegistry{
		WorkflowRouting: routing,
		definitions:     make(map[string]*compiledWorkflow),
		disabled:        make(map[string]bool),
	}
	policy := config.Planner.withDefaults()
	for name, definition := range definitions {
		if !routeName.MatchString(name) || slices.Contains([]string{classifyRouting, listWorkflow, createWorkflow, legacyRouting, directFlow, delegateFlow, parallelFlow, reviewFlow}, name) {
			return nil, fmt.Errorf("invalid or reserved workflow name %q", name)
		}
		if _, builtin := builtins[name]; definition.Deleted && (!builtin || !definition.Disabled || len(definition.Steps) != 0) {
			return nil, fmt.Errorf("workflows.%s: only a disabled built-in without steps can be deleted", name)
		}
		if definition.Disabled {
			registry.disabled[name] = true
			continue
		}
		if definition.ReadLoop != (WorkflowReadLimits{}) {
			if err := definition.ReadLoop.apply(config.ReadLoop).validate(); err != nil {
				return nil, fmt.Errorf("workflows.%s: %w", name, err)
			}
		}

		flow, err := definition.compile(name, policy)
		if err != nil {
			return nil, fmt.Errorf("workflows.%s: %w", name, err)
		}
		registry.definitions[name] = flow
	}
	validate := func(name string) error {
		if _, known := definitions[name]; !known && name != directFlow && name != legacyRouting && name != classifyRouting {
			return fmt.Errorf("unknown workflow %q", name)
		}
		return nil
	}
	if err := validate(routing.Default); err != nil {
		return nil, err
	}
	for index, name := range routing.Selectable {
		if _, known := definitions[name]; !known || slices.Contains(routing.Selectable[:index], name) {
			return nil, fmt.Errorf("router.selectable: unknown or duplicate workflow %q", name)
		}
	}
	if err := registry.route.Compile("router", routing.Rules, false, validate); err != nil {
		return nil, err
	}
	if err := registry.workload.Compile("workloads", routing.Workloads, false, validateRuleName[Workload]); err != nil {
		return nil, err
	}
	return registry, nil
}

func (gateway *router) activeWorkflow(name string, facts workflowFacts) *compiledWorkflow {
	registry := gateway.registry
	if registry == nil || !*registry.Enabled {
		return nil
	}

	flow := registry.definitions[name]
	if flow == nil || flow.ClientContract == "todo" && !slices.Contains(facts.Tools, flow.TodoTool) {
		return nil
	}

	if flow.Steps[0].Type != directFlow && gateway.workers.planner == nil {
		return nil
	}

	return flow
}

func (registry *workflowRegistry) admit(owner string) (func(), bool) {
	if registry == nil || registry.MaxActivePerKey == 0 {
		return func() {}, true
	}

	registry.mu.Lock()
	defer registry.mu.Unlock()
	if registry.active[owner] >= registry.MaxActivePerKey {
		return nil, false
	}
	if registry.active == nil {
		registry.active = make(map[string]int)
	}
	registry.active[owner]++
	return func() {
		registry.mu.Lock()
		defer registry.mu.Unlock()
		registry.active[owner]--
		if registry.active[owner] == 0 {
			delete(registry.active, owner)
		}
	}, true
}

func (gateway *router) clues(api string, task taskInput, body map[string]json.RawMessage, needs *requirements, component bool) workflowFacts {
	facts := workflowFacts{
		requestFacts: requestFacts{API: api, Vision: needs.vision, Effort: needs.effort},
		Text:         userRequest(task.user), Component: component, Role: needs.role, Workflow: needs.workflow,
	}
	if component {
		api = ChatAPI
	}
	tools, _ := plannerTools(api, body["tools"])
	for _, tool := range tools {
		name := tool.Function.Name
		facts.Tools = append(facts.Tools, name)
		switch gateway.planning.ClientTools[name] {
		case agentTool:
			facts.Subagent = true
		case progressTool:
			facts.Progress = true
		}
	}
	return facts
}

func (gateway *router) selectWorkflow(req *http.Request, api string, body map[string]json.RawMessage, task taskInput, needs *requirements, control *planControl) error {
	registry := gateway.registry
	if registry == nil {
		return nil
	}

	requested := req.Header.Values(WorkflowHeader)
	continuation := control.resumeID != "" || pendingHandoff(api, body)
	console, _ := req.Context().Value(consoleChatKey{}).(bool)
	entry, _ := req.Context().Value(identityKey{}).(apikey.Entry)
	facts := gateway.clues(api, task, body, needs, false)
	unavailable := errors.New("workflow selection is unavailable or not permitted")
	if len(requested) > 1 {
		return unavailable
	}
	if len(requested) == 1 {
		name := requested[0]
		run, _ := req.Context().Value(manualRunKey{}).(*WorkflowResult)
		managed := run != nil && run.Name == name || console && name == chatWorkflow
		if !*registry.Enabled || continuation || needs.direct {
			return unavailable
		}

		if catalogWorkflow(name) {
			if !workflowTurn(task, body) {
				return unavailable
			}

			choices, err := gateway.workflowChoices(entry, facts)
			if err != nil {
				return unavailable
			}

			if _, ok := choices.labels[workflowLabel+name]; !ok {
				return unavailable
			}

			needs.choices, control.workflow = choices, name
		} else if registry.definitions[name] == nil || !managed && !slices.Contains(registry.Selectable, name) {
			return unavailable
		}
	}

	for _, header := range []string{MaxConcurrentHeader, MaxQueuedHeader} {
		values := req.Header.Values(header)
		if len(values) == 0 {
			continue
		}
		value, err := strconv.Atoi(values[0])
		if !*registry.AllowLimits || len(values) != 1 || err != nil || value < 0 || header == MaxConcurrentHeader && value == 0 {
			return fmt.Errorf("invalid or disabled %s", header)
		}
		if header == MaxConcurrentHeader {
			control.concurrent = value
		} else {
			control.queued = &value
		}
	}
	if !*registry.Enabled {
		if continuation {
			return errors.New("workflow execution is disabled")
		}
		needs.direct = true
	}
	if continuation || needs.direct || control.workflow != "" {
		return nil
	}

	name := req.Header.Get(WorkflowHeader)
	if name == "" {
		matched, err := registry.route.Decide(facts)
		if err != nil {
			return errors.New("workflow selection rule failed")
		}
		name = cmp.Or(matched, registry.Default)
	}
	if name == legacyRouting {
		return nil
	}
	if name == classifyRouting {
		if !workflowTurn(task, body) {
			needs.direct = true
			needs.followReadFlow = true
			return nil
		}

		choices, err := gateway.workflowChoices(entry, facts)
		if err != nil {
			return errors.New("workflow catalog unavailable")
		}

		needs.choices = choices
		return nil
	}

	definition := registry.definitions[name]
	if definition == nil {
		needs.direct = true
		return nil
	}
	values, _ := req.Context().Value(workflowInputsKey{}).(map[string]string)
	selection, err := definition.resolveInputs(values)
	if err != nil {
		return err
	}

	control.pools = selection.pools
	if console && selection.classify && registry.Default == classifyRouting && workflowTurn(task, body) {
		choices, err := gateway.workflowChoices(entry, facts)
		if err != nil {
			return errors.New("workflow catalog unavailable")
		}

		control.pools = nil
		needs.choices, needs.classifierRoute = choices, true
		return nil
	}

	if step := definition.Steps[0]; step.Type == directFlow {
		needs.direct, needs.workflow, needs.workload = true, name, step.Workload
		needs.targetPool = step.TargetPool(selection.pools)
		needs.classifierRoute = selection.classify
		return nil
	}
	if gateway.workers.planner == nil || !supportsPlan(task, body) {
		if len(requested) > 0 {
			return errors.New("selected workflow requires a planner pool and a compatible fresh request")
		}
		needs.direct = true
		return nil
	}
	control.workflow = name
	return nil
}
