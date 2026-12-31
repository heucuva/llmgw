package inference

import "slices"

func Legacy[Label ~string](workflow string) Program[Label] {
	program := Program[Label]{Stages: plannerStages[Label]()}
	if workflow == Review {
		program.Stages = append(program.Stages, Step[Label]{Name: Review, Type: Review, DependsOn: []string{Synthesize}})
	}

	return program
}

func expandPlanner[Label ~string](step Step[Label], ordered []Step[Label]) []Step[Label] {
	stages := plannerStages[Label]()
	step.Type = Plan
	stages[0] = step
	for index := 1; index < len(stages); index++ {
		stage := &stages[index]
		for slices.ContainsFunc(ordered, func(other Step[Label]) bool { return other.Name == stage.Name }) {
			stage.Name += "-stage"
		}

		stage.DependsOn = []string{stages[index-1].Name}
	}

	return stages
}
