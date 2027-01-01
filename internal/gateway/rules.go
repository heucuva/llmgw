package gateway

import (
	"cmp"
	_ "embed"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/heucuva/llmgw/internal/codec"
	"github.com/heucuva/llmgw/internal/decision"
	"github.com/heucuva/llmgw/internal/units"
)

//go:embed rules.yaml
var bundledRules []byte

var defaultRuleSet = loadBundledRules()

func loadBundledRules() RuleSet {
	data, err := codec.YAMLToJSON(bundledRules)
	if err != nil {
		panic(err)
	}

	var document struct{ Rules RuleSet }
	if err := codec.Decode(data, &document); err != nil {
		panic(err)
	}

	return document.Rules
}

type RuleSet struct {
	Queue         []decision.Rule[QueueLimits]      `json:"queue,omitzero"`
	Classify      []decision.Rule[ClassifierLimits] `json:"classify,omitzero"`
	Category      []decision.Rule[string]           `json:"category,omitzero"`
	Route         []decision.Rule[RoutePreference]  `json:"route,omitzero"`
	Specialty     []decision.Rule[string]           `json:"specialty,omitzero"`
	Escalation    []decision.Rule[Promotion]        `json:"escalation,omitzero"`
	PromotedLabel []decision.Rule[Workload]         `json:"promoted_label,omitzero"`
	Overflow      []decision.Rule[bool]             `json:"overflow,omitzero"`
	ResponseLoop  []decision.Rule[LoopLimits]       `json:"response_loop,omitzero"`
}

func (rules RuleSet) withDefaults() RuleSet {
	classify := slices.Clone(stageRules(rules.Classify, defaultRuleSet.Classify))
	primary := defaultRuleSet.Classify[len(defaultRuleSet.Classify)-1].Then
	for index := range classify {
		limits := &classify[index].Then
		limits.SampleSeparator = cmp.Or(limits.SampleSeparator, sampleSeparator)
		limits.WatchNPU = cmp.Or(limits.WatchNPU, primary.WatchNPU)
		limits.NPURetries = cmp.Or(limits.NPURetries, primary.NPURetries)
	}

	queue := slices.Clone(stageRules(rules.Queue, defaultRuleSet.Queue))
	defaults := defaultRuleSet.Queue[len(defaultRuleSet.Queue)-1].Then
	for index := range queue {
		limits := &queue[index].Then
		limits.InitialBackoff = cmp.Or(limits.InitialBackoff, defaults.InitialBackoff)
		limits.MaxBackoff = cmp.Or(limits.MaxBackoff, defaults.MaxBackoff)
		limits.BackoffFactor = cmp.Or(limits.BackoffFactor, defaults.BackoffFactor)
	}

	return RuleSet{
		Queue:         queue,
		Classify:      classify,
		Category:      stageRules(rules.Category, defaultRuleSet.Category),
		Route:         stageRules(rules.Route, defaultRuleSet.Route),
		Specialty:     stageRules(rules.Specialty, defaultRuleSet.Specialty),
		Escalation:    stageRules(rules.Escalation, defaultRuleSet.Escalation),
		PromotedLabel: stageRules(rules.PromotedLabel, defaultRuleSet.PromotedLabel),
		Overflow:      stageRules(rules.Overflow, defaultRuleSet.Overflow),
		ResponseLoop:  stageRules(rules.ResponseLoop, defaultRuleSet.ResponseLoop),
	}
}

func stageRules[Action any](configured, defaults []decision.Rule[Action]) []decision.Rule[Action] {
	if configured == nil {
		return defaults
	}

	return configured
}

type RoutePreference struct {
	Workflow string   `json:"workflow,omitempty"`
	Prefer   []string `json:"prefer,omitempty"`
}

func (route RoutePreference) validate() error {
	if route.Workflow == "" && len(route.Prefer) == 0 {
		return errors.New("expected a workflow or preferred workers")
	}

	if route.Workflow != "" && !routeName.MatchString(route.Workflow) {
		return fmt.Errorf("invalid planner workflow %q", route.Workflow)
	}

	for index, name := range route.Prefer {
		if strings.TrimSpace(name) == "" || slices.Contains(route.Prefer[:index], name) {
			return fmt.Errorf("blank or duplicate preferred worker %q", name)
		}
	}

	return nil
}

type Promotion struct {
	Promote       string       `json:"promote,omitempty"`
	Skip          bool         `json:"skip,omitempty"`
	DeduplicateBy string       `json:"deduplicate_by,omitempty"`
	Judge         *JudgePolicy `json:"judge,omitempty"`
}

type JudgePolicy struct {
	Prompt     string         `json:"prompt"`
	Ordinary   string         `json:"ordinary"`
	Specialist string         `json:"specialist"`
	Examples   []JudgeExample `json:"examples"`
}

type JudgeExample struct {
	Task   string `json:"task"`
	Solver string `json:"solver"`
}

func (action Promotion) validate() error {
	if action.Skip {
		if action.Promote != "" || action.DeduplicateBy != "" || action.Judge != nil {
			return errors.New("skip cannot be combined with a promotion")
		}

		return nil
	}

	if !routeName.MatchString(action.Promote) {
		return errors.New("promote requires a reason name")
	}

	if action.DeduplicateBy != "" && action.DeduplicateBy != "task" && action.DeduplicateBy != "answer" {
		return errors.New("deduplicate_by must be task or answer")
	}

	judge := action.Judge
	if judge == nil {
		return nil
	}

	if strings.TrimSpace(judge.Prompt) == "" || judge.Ordinary == judge.Specialist ||
		!routeName.MatchString(judge.Ordinary) || !routeName.MatchString(judge.Specialist) {
		return errors.New("judge requires a prompt and distinct ordinary and specialist names")
	}

	for _, example := range judge.Examples {
		if strings.TrimSpace(example.Task) == "" || (example.Solver != judge.Ordinary && example.Solver != judge.Specialist) {
			return errors.New("judge examples require a task and one of the configured solvers")
		}
	}

	return nil
}

type QueueLimits struct {
	MaxWaiters     int            `json:"max_waiters"`
	Timeout        units.Duration `json:"timeout"`
	WaitInactive   bool           `json:"wait_inactive"`
	InitialBackoff units.Duration `json:"initial_backoff,omitempty"`
	MaxBackoff     units.Duration `json:"max_backoff,omitempty"`
	BackoffFactor  int            `json:"backoff_factor,omitempty"`
}

type ClassifierLimits struct {
	Timeout          units.Duration `json:"timeout"`
	SampleRunes      units.Count    `json:"sample_runes"`
	SampleSeparator  string         `json:"sample_separator,omitempty"`
	Temperature      float64        `json:"temperature"`
	MaxTokens        units.Count    `json:"max_tokens"`
	MaxResponseBytes units.ByteSize `json:"max_response_bytes"`
	WatchNPU         *bool          `json:"watch_npu,omitempty"`
	NPURetries       *int           `json:"npu_retries,omitempty"`
	EffortOrder      []string       `json:"effort_order,omitempty"`
}

func (limits ClassifierLimits) validate() error {
	if limits.Timeout <= 0 {
		return errors.New("expected a positive timeout")
	}

	if int(limits.SampleRunes) < utf8.RuneCountInString(cmp.Or(limits.SampleSeparator, sampleSeparator))+2 {
		return errors.New("sample_runes must fit both ends of the sample")
	}

	if math.IsNaN(limits.Temperature) || limits.Temperature < 0 || limits.Temperature > 2 {
		return errors.New("temperature must be between 0 and 2")
	}

	if limits.MaxTokens <= 0 || limits.MaxResponseBytes <= 0 {
		return errors.New("expected positive max_tokens and max_response_bytes")
	}

	if limits.MaxResponseBytes >= math.MaxInt {
		return errors.New("max_response_bytes is too large")
	}

	if limits.NPURetries != nil && *limits.NPURetries < 0 {
		return errors.New("npu_retries cannot be negative")
	}

	for index, effort := range limits.EffortOrder {
		if !validEffort(effort) || slices.Contains(limits.EffortOrder[:index], effort) {
			return fmt.Errorf("invalid or duplicate effort %q", effort)
		}
	}

	return nil
}

type requestFacts struct {
	API    string `expr:"api"`
	Vision bool   `expr:"vision"`
	Effort string `expr:"effort"`
}

type classifierFacts struct {
	requestFacts
	Classifier string `expr:"classifier"`
	Mode       string `expr:"mode"`
	Pass       string `expr:"pass"`
}

type categoryFacts struct {
	requestFacts
	Label     string `expr:"label"`
	Text      string `expr:"text"`
	Role      string `expr:"role"`
	Component bool   `expr:"component"`
	Tools     bool   `expr:"tools"`
}

type routeFacts struct {
	categoryFacts
	Category string `expr:"category"`
}

type routingFacts struct {
	requestFacts
	Label         string `expr:"label"`
	LastRole      string `expr:"last_role"`
	Text          string `expr:"text"`
	Runes         int    `expr:"runes"`
	FirstWord     string `expr:"first_word"`
	FirstTurn     bool   `expr:"first_turn"`
	ToolRepeats   int    `expr:"tool_repeats"`
	AnswerRepeats int    `expr:"answer_repeats"`
	AnswerRunes   int    `expr:"answer_runes"`
	SameRequest   bool   `expr:"same_request"`
	ResponseLoop  bool   `expr:"response_loop"`
}

type overflowFacts struct {
	requestFacts
	Label          string `expr:"label"`
	Busy           bool   `expr:"busy"`
	Unsupported    bool   `expr:"unsupported"`
	QuotaExhausted bool   `expr:"quota_exhausted"`
}

type responseFacts struct {
	requestFacts
	Label    string `expr:"label"`
	Endpoint string `expr:"endpoint"`
	Model    string `expr:"model"`
}

type ruleEngine struct {
	queue         decision.Table[requestFacts, QueueLimits]
	classify      decision.Table[classifierFacts, ClassifierLimits]
	category      decision.Table[categoryFacts, string]
	route         decision.Table[routeFacts, RoutePreference]
	specialty     decision.Table[routingFacts, string]
	escalation    decision.Table[routingFacts, Promotion]
	promotedLabel decision.Table[routingFacts, Workload]
	overflow      decision.Table[overflowFacts, bool]
	responseLoop  decision.Table[responseFacts, LoopLimits]
}

func (rules RuleSet) compile() (ruleEngine, error) {
	var engine ruleEngine
	err := engine.queue.Compile("queue", rules.Queue, true, func(limits QueueLimits) error {
		if limits.MaxWaiters < 0 || limits.Timeout <= 0 {
			return errors.New("expected non-negative max_waiters and a positive timeout")
		}

		if limits.InitialBackoff <= 0 || limits.MaxBackoff < limits.InitialBackoff || limits.BackoffFactor < 1 {
			return errors.New("expected positive initial_backoff, max_backoff >= initial_backoff and backoff_factor >= 1")
		}

		return nil
	})
	if err != nil {
		return engine, err
	}

	if err := engine.classify.Compile("classify", rules.Classify, true, ClassifierLimits.validate); err != nil {
		return engine, err
	}

	if err := engine.category.Compile("category", rules.Category, false, validateRuleName[string]); err != nil {
		return engine, err
	}

	if err := engine.route.Compile("route", rules.Route, false, RoutePreference.validate); err != nil {
		return engine, err
	}

	if err := engine.specialty.Compile("specialty", rules.Specialty, false, validateRuleName[string]); err != nil {
		return engine, err
	}

	if err := engine.escalation.Compile("escalation", rules.Escalation, false, Promotion.validate); err != nil {
		return engine, err
	}

	if err := engine.promotedLabel.Compile("promoted_label", rules.PromotedLabel, false, validateRuleName[Workload]); err != nil {
		return engine, err
	}

	if err := engine.overflow.Compile("overflow", rules.Overflow, false, nil); err != nil {
		return engine, err
	}

	err = engine.responseLoop.Compile("response_loop", rules.ResponseLoop, false, LoopLimits.validate)
	return engine, err
}

func validateRuleName[Name ~string](name Name) error {
	if !routeName.MatchString(string(name)) {
		return fmt.Errorf("invalid action name %q", name)
	}

	return nil
}
