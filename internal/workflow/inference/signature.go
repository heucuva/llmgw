package inference

import "slices"

func SignatureSteps[Label ~string](steps []Step[Label]) []Step[Label] {
	if slices.EqualFunc(steps, plannerStages[Label](), func(step, builtin Step[Label]) bool {
		return step.Type == builtin.Type && step.Name == builtin.Name && slices.Equal(step.DependsOn, builtin.DependsOn) &&
			step.Prompt == "" && step.Role == "" && step.Workload == "" && step.Pool == "" && step.PoolFrom == "" && len(step.CategoryPools) == 0
	}) {
		return []Step[Label]{{Name: "plan", Type: Planner}}
	}

	return steps
}
