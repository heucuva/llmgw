package gateway

import (
	_ "embed"
	"strings"

	"github.com/heucuva/llmgw/internal/codec"
)

var (
	//go:embed prompts/classifier.md
	classifierPromptDoc string
	//go:embed prompts/category.md
	categoryPromptDoc string
	//go:embed prompts/planner.md
	plannerPromptDoc string
	//go:embed prompts/client.md
	clientPromptDoc string
	//go:embed prompts/task.md
	taskPromptDoc string
	//go:embed prompts/tool-call-retry.md
	toolCallRetryPromptDoc string
	//go:embed prompts/delegation-retry.md
	delegationRetryPromptDoc string
	//go:embed prompts/recovery.md
	recoveryPromptDoc string
	//go:embed prompts/capacity-recovery.md
	capacityPromptDoc string
	//go:embed prompts/output-recovery.md
	outputRecoveryPromptDoc string
	//go:embed prompts/worker.md
	workerPromptDoc string
	//go:embed prompts/review.md
	reviewPromptDoc string
	//go:embed prompts/revision.md
	revisionPromptDoc string
	//go:embed prompts/summary.md
	summaryPromptDoc string
	//go:embed prompts/edit-protocol.md
	editProtocolDoc string
	//go:embed prompts/checkpoint.md
	checkpointDoc string
	//go:embed prompts/messages.yaml
	messageDoc []byte

	defaultClassifierPrompt      = promptReformat(classifierPromptDoc)
	defaultCategoryPrompt        = promptReformat(categoryPromptDoc)
	defaultPlannerPrompt         = promptReformat(plannerPromptDoc)
	defaultClientPrompt          = promptReformat(clientPromptDoc)
	defaultTaskPrompt            = promptReformat(taskPromptDoc)
	defaultToolCallRetryPrompt   = promptReformat(toolCallRetryPromptDoc)
	defaultDelegationRetryPrompt = promptReformat(delegationRetryPromptDoc)
	defaultRecoveryPrompt        = promptReformat(recoveryPromptDoc)
	defaultCapacityPrompt        = promptReformat(capacityPromptDoc)
	defaultOutputRecoveryPrompt  = promptReformat(outputRecoveryPromptDoc)
	defaultWorkerPrompt          = promptReformat(workerPromptDoc)
	defaultReviewPrompt          = promptReformat(reviewPromptDoc)
	defaultRevisionPrompt        = promptReformat(revisionPromptDoc)
	defaultSummaryPrompt         = promptReformat(summaryPromptDoc)
	defaultEditProtocol          = promptReformat(editProtocolDoc)
	defaultCheckpointTemplate    = promptReformat(checkpointDoc)
	defaultMessages              = loadMessages()
)

func promptReformat(prompt string) string {
	return strings.ReplaceAll(strings.Trim(prompt, "\r\n"), "\r\n", "\n")
}

type promptMessages struct {
	QuotaMessage      string          `json:"quota_message"`
	ProbePrompt       string          `json:"probe_prompt"`
	ProbeToolPrompt   string          `json:"probe_tool_prompt"`
	ProbeSchemaPrompt string          `json:"probe_schema_prompt"`
	ReadMatches       string          `json:"read_matches"`
	Router            WorkflowRouting `json:"router"`
	Classification    struct {
		ClassificationPolicy
		FallbackDescriptions map[Workload]string `json:"fallback_descriptions"`
		Examples             []struct {
			Task string   `json:"task"`
			Work Workload `json:"workload"`
		} `json:"examples"`
	} `json:"classification"`
	Planner  PlannerPolicy     `json:"planner"`
	Watchdog ReasoningWatchdog `json:"reasoning_watchdog"`
	ReadLoop ReadLoopPolicy    `json:"read_loop"`
}

func loadMessages() promptMessages {
	data, err := codec.YAMLToJSON(messageDoc)
	if err != nil {
		panic(err)
	}

	var messages promptMessages
	if err := codec.Decode(data, &messages); err != nil {
		panic(err)
	}

	return messages
}
