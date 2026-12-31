package inference

func plannerStages[Label ~string]() []Step[Label] {
	return []Step[Label]{
		{Name: "plan", Type: Plan},
		{Name: "build-pipelines", Type: Build, DependsOn: []string{"plan"}},
		{Name: "run-pipelines", Type: Execute, DependsOn: []string{"build-pipelines"}},
		{Name: "synthesize", Type: Synthesize, DependsOn: []string{"run-pipelines"}},
	}
}

func Agent[Label ~string]() []Step[Label] {
	stages := plannerStages[Label]()
	stages[2].CategoryPools = map[string]string{
		"classification-tagging":    "agent-simple",
		"extraction":                "agent-simple",
		"transformation":            "agent-simple",
		"factual-qa":                "agent-simple",
		"casual-conversation":       "agent-simple",
		"summarization":             "agent-simple",
		"translation-localization":  "agent-simple",
		"speech-transcription":      "agent-simple",
		"reranking":                 "agent-simple",
		"debugging":                 "agent-complex",
		"code-review":               "agent-complex",
		"security-assessment":       "agent-complex",
		"architecture-planning":     "agent-complex",
		"refactoring-optimization":  "agent-complex",
		"analysis":                  "agent-complex",
		"research-synthesis":        "agent-complex",
		"planning-decision-support": "agent-complex",
		"math-logic":                "agent-complex",
		"*":                         "agent-standard",
	}

	stages[3].Pool = "agent-complex"
	return stages
}
