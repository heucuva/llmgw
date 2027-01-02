package compaction

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/heucuva/llmgw/internal/units"
)

const (
	Excerpts = "excerpts"
	Middle   = "compact_middle"
	Rolling  = "rolling_window"
	Adaptive = "adaptive"

	JSON              = "json"
	Deduplicate       = "deduplicate"
	ToolExcerpts      = "tool_excerpts"
	ToolArguments     = "tool_arguments"
	AssistantExcerpts = "assistant_excerpts"

	Compress   = "compress"
	Micro      = "micro"
	Checkpoint = "checkpoint"
	Ranked     = "ranked"

	defaultKeepFirstTurns    = 1
	defaultKeepLastTurns     = 1
	defaultCompactionRetries = 1
	defaultInputRecounts     = 3
	defaultExcerptRunes      = 2048
	defaultInputMinExcerpt   = 32
	defaultMinSavings        = 256
	defaultSummaryInputBytes = 128 * 1024
	defaultSummaryMaxTokens  = 2048
	defaultMaxEdits          = 16
	defaultMaxEditRounds     = 4
	defaultAdaptiveRecounts  = 5
	fullBudgetPercent        = 100
	defaultRecentTools       = 5
	defaultCheckpointRunes   = 512
	defaultSimilarityPercent = 70
	defaultSimilarityWindow  = 8
	defaultSignalPattern     = `(?i)\b(decision|decided|chosen|constraint|must|todo|next steps?|blocked|remaining|error|failed|fixed|changed|created|updated|warn|warning)\b|[\w.-]+[/\\][\w./\\-]+\.\w+`
	defaultToolErrorPattern  = `(?i)\b(error|exception|failed|failure|fatal|panic|traceback|denied|timed out|timeout)\b|\b(exit[_ ]?(code|status)|returncode)"?\s*[:=]?\s*-?[1-9]|\b(ok|success)"?\s*[:=]\s*false|\bis_?error"?\s*[:=]\s*true`
)

type Policy struct {
	Strategy              string               `json:"strategy,omitempty"`
	Adaptive              AdaptivePolicy       `json:"adaptive,omitzero"`
	KeepFirstTurns        int                  `json:"keep_first_turns,omitempty"`
	KeepLastTurns         int                  `json:"keep_last_turns,omitempty"`
	Retries               *int                 `json:"retries,omitempty"`
	OnInputOverflow       *bool                `json:"on_input_overflow,omitempty"`
	InputRecounts         int                  `json:"input_recounts,omitempty"`
	InputMinExcerptRunes  int                  `json:"input_min_excerpt_runes,omitempty"`
	LocalOmissionFallback *bool                `json:"local_omission_fallback,omitempty"`
	SpecialistEscalation  SpecialistEscalation `json:"specialist_escalation,omitzero"`
	SummaryInputBytes     units.ByteSize       `json:"summary_input_bytes,omitempty"`
	SummaryMaxTokens      units.Count          `json:"summary_max_tokens,omitempty"`
	SummaryPrompt         string               `json:"summary_prompt,omitempty"`
	Methods               []string             `json:"methods,omitempty"`
	ExcerptRunes          int                  `json:"excerpt_runes,omitempty"`
	MinSavingsBytes       units.ByteSize       `json:"min_savings_bytes,omitempty"`
	Omission              string               `json:"omission,omitempty"`
	OverflowMessage       string               `json:"overflow_message,omitempty"`
}

func (policy Policy) WithDefaults(defaults Defaults) Policy {
	policy.Strategy = cmp.Or(policy.Strategy, Excerpts)
	policy.Adaptive = policy.Adaptive.withDefaults(defaults.CheckpointLabel)
	policy.KeepFirstTurns = cmp.Or(policy.KeepFirstTurns, defaultKeepFirstTurns)
	policy.KeepLastTurns = cmp.Or(policy.KeepLastTurns, defaultKeepLastTurns)

	if policy.Retries == nil {
		policy.Retries = new(defaultCompactionRetries)
	}

	if policy.OnInputOverflow == nil {
		policy.OnInputOverflow = new(*policy.Retries > 0)
	}

	specialist := &policy.SpecialistEscalation
	if specialist.Enabled == nil {
		specialist.Enabled = new(false)
	}

	if specialist.LocalOnly == nil {
		specialist.LocalOnly = new(false)
	}

	if specialist.Pools == nil {
		specialist.Pools = []string{defaults.SpecialistPool}
	}

	specialist.MaxEdits = cmp.Or(specialist.MaxEdits, defaultMaxEdits)
	specialist.MaxEditsPerRound = cmp.Or(specialist.MaxEditsPerRound, specialist.MaxEdits)
	specialist.MaxEditRounds = cmp.Or(specialist.MaxEditRounds, defaultMaxEditRounds)
	specialist.EditProtocol = cmp.Or(specialist.EditProtocol, defaults.EditProtocol)
	specialist.SummaryLabel = cmp.Or(specialist.SummaryLabel, defaults.SummaryLabel)
	specialist.SummaryMarker = cmp.Or(specialist.SummaryMarker, defaults.SummaryMarker)
	policy.SummaryInputBytes = cmp.Or(policy.SummaryInputBytes, defaultSummaryInputBytes)
	policy.SummaryMaxTokens = cmp.Or(policy.SummaryMaxTokens, defaultSummaryMaxTokens)
	policy.SummaryPrompt = cmp.Or(policy.SummaryPrompt, defaults.SummaryPrompt)

	if len(policy.Methods) == 0 {
		policy.Methods = []string{JSON, Deduplicate, ToolExcerpts, AssistantExcerpts}
	}

	if policy.LocalOmissionFallback == nil {
		policy.LocalOmissionFallback = new(policy.InputRecounts == 0 && policy.InputMinExcerptRunes == 0)
	}

	if policy.Strategy == Adaptive {
		policy.InputRecounts = cmp.Or(policy.InputRecounts, defaultAdaptiveRecounts)
	} else {
		policy.InputRecounts = cmp.Or(policy.InputRecounts, defaultInputRecounts)
	}

	policy.ExcerptRunes = cmp.Or(policy.ExcerptRunes, defaultExcerptRunes)
	policy.InputMinExcerptRunes = cmp.Or(policy.InputMinExcerptRunes, min(defaultInputMinExcerpt, policy.ExcerptRunes))
	policy.MinSavingsBytes = cmp.Or(policy.MinSavingsBytes, defaultMinSavings)
	policy.Omission = cmp.Or(policy.Omission, defaults.Omission)
	policy.OverflowMessage = cmp.Or(policy.OverflowMessage, defaults.OverflowMessage)
	return policy
}

func (policy Policy) Validate() error {
	switch policy.Strategy {
	case Excerpts, Middle, Rolling, Adaptive:
	default:
		return fmt.Errorf("unknown planner.compaction.strategy %q", policy.Strategy)
	}

	if err := policy.Adaptive.validate(); err != nil {
		return err
	}

	if policy.KeepFirstTurns < 1 || policy.KeepLastTurns < 1 {
		return errors.New("planner.compaction.keep_first_turns and keep_last_turns must be positive")
	}

	if policy.InputRecounts < 1 {
		return errors.New("planner.compaction.input_recounts must be positive")
	}

	if policy.InputMinExcerptRunes < 1 || policy.InputMinExcerptRunes > policy.ExcerptRunes {
		return errors.New("planner.compaction.input_min_excerpt_runes must be positive and cannot exceed excerpt_runes")
	}

	specialist := policy.SpecialistEscalation
	if len(specialist.Pools) == 0 {
		return errors.New("planner.compaction.specialist_escalation.pools cannot be empty")
	}

	if specialist.MaxEdits < 1 || specialist.MaxEditsPerRound < 1 || specialist.MaxEditRounds < 1 {
		return errors.New("planner.compaction.specialist_escalation requires positive max_edits, max_edits_per_round and max_edit_rounds")
	}

	if strings.TrimSpace(specialist.EditProtocol) == "" || strings.TrimSpace(specialist.SummaryLabel) == "" || strings.TrimSpace(specialist.SummaryMarker) == "" {
		return errors.New("planner.compaction.specialist_escalation requires nonblank edit_protocol, summary_label and summary_marker")
	}

	if policy.SummaryInputBytes < 1 || policy.SummaryMaxTokens < 1 || strings.TrimSpace(policy.SummaryPrompt) == "" {
		return errors.New("planner.compaction needs positive summary_input_bytes and summary_max_tokens and a nonblank summary_prompt")
	}

	if policy.Retries == nil || *policy.Retries < 0 || policy.ExcerptRunes < 1 || policy.MinSavingsBytes < 1 || strings.TrimSpace(policy.Omission) == "" {
		return errors.New("planner.compaction needs nonnegative retries, positive sizes and a nonblank omission marker")
	}

	if strings.TrimSpace(policy.OverflowMessage) == "" {
		return errors.New("planner.compaction.overflow_message must be nonblank")
	}

	for index, method := range policy.Methods {
		switch method {
		case JSON, Deduplicate, ToolExcerpts, AssistantExcerpts, ToolArguments:
		default:
			return fmt.Errorf("unknown planner.compaction method %q", method)
		}

		if slices.Contains(policy.Methods[:index], method) {
			return fmt.Errorf("duplicate planner.compaction method %q", method)
		}
	}

	return nil
}

func adaptiveStages() []string {
	return []string{Compress, Micro, Checkpoint, Ranked}
}

func (policy Policy) SupportsEarlyCompaction() bool {
	return policy.Strategy == Adaptive
}

func (policy Policy) EarlyTarget(used, limit int) int {
	settings := policy.Adaptive
	if !policy.SupportsEarlyCompaction() || policy.OnInputOverflow == nil || !*policy.OnInputOverflow || settings.TriggerPercent == fullBudgetPercent {
		return 0
	}

	percent := func(value int) int {
		return limit/fullBudgetPercent*value + limit%fullBudgetPercent*value/fullBudgetPercent
	}
	if used <= percent(settings.TriggerPercent) {
		return 0
	}

	return percent(settings.TargetPercent)
}
