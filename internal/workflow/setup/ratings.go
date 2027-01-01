package setup

import (
	"cmp"
	"strings"

	"github.com/heucuva/llmgw/internal/gateway"
)

const planningTask = "planning-decision-support"

// Offline bands, not raw benchmark scores. See docs/configuration.md for
// the Artificial Analysis evaluations behind each group of categories.
type ratings struct {
	overall, coding, planning, research, reasoning int
}

var knownCapabilities = map[string]ratings{
	"gpt-6-luna":    {basic, basic, basic, basic, basic},
	"gpt-6.1-terra": {general, advanced, general, general, general},
	"gpt-6.2-sol":   {advanced, expert, advanced, advanced, advanced},
	"gpt-6.3-astra": {expert, expert, expert, expert, expert},
}

func roleCategory(role string) string {
	switch role {
	case "code", "coding":
		return "implementation"
	case "planning":
		return planningTask
	case "testing":
		return "testing-verification"
	case "review":
		return "code-review"
	case "research":
		return "research-synthesis"
	default:
		return role
	}
}

func skill(task string) string {
	switch task {
	case "implementation", "debugging", "testing-verification", "code-review",
		"refactoring-optimization", "infrastructure-devops":
		return "coding"
	case planningTask, "architecture-planning", "workflow-control":
		return "planning"
	case "research-synthesis":
		return "research"
	case "math-logic", "analysis":
		return "reasoning"
	default:
		return ""
	}
}

func ratedCapability(model gateway.Model, task string) int {
	if override := cmp.Or(model.TaskCapabilities[task], model.Capability); override != 0 {
		return override
	}

	profile := knownCapabilities[strings.ToLower(model.Model)]
	switch skill(task) {
	case "coding":
		return profile.coding
	case "planning":
		return profile.planning
	case "research":
		return profile.research
	case "reasoning":
		return profile.reasoning
	default:
		return profile.overall
	}
}

type poolUse struct {
	hints string
	tasks []string
}

func taskCapability(model gateway.Model, task string) int {
	if rating := ratedCapability(model, task); rating != 0 {
		return rating
	}

	level := estimate(model)
	if skill(task) == "coding" && strings.Contains(strings.ToLower(model.Model), "code") && level < advanced {
		level++
	}

	return level
}

type taskScore struct {
	level int
	fit   int
}

// Cap each task separately. An expert coding requirement shouldn't also
// require expert general ability for unrelated work sharing the same pool.
func (use poolUse) score(model gateway.Model, tier int) taskScore {
	if len(use.tasks) == 0 {
		level := taskCapability(model, "")
		return taskScore{level: level, fit: min(level, tier)}
	}

	result := taskScore{level: expert}
	for _, task := range use.tasks {
		target := tier
		if skill(task) != "" {
			target = expert
		}

		level := taskCapability(model, task)
		result.level = min(result.level, level)
		result.fit += min(level, target)
	}

	return result
}
