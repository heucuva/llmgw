package gateway

import (
	"cmp"
	_ "embed"
	"errors"
	"fmt"
	"slices"

	"github.com/heucuva/llmgw/internal/codec"
	"github.com/heucuva/llmgw/internal/decision"
	"github.com/heucuva/llmgw/internal/routing"
)

type (
	ClassifierLimits = routing.Limits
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
		limits.SampleSeparator = cmp.Or(limits.SampleSeparator, routing.SampleSeparator)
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

	if err := engine.classify.Compile("classify", rules.Classify, true, ClassifierLimits.Validate); err != nil {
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
