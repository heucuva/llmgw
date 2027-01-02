package routing

type Defaults struct {
	Policy
	FallbackDescriptions map[Workload]string `json:"fallback_descriptions"`
	Examples             []struct {
		Task string   `json:"task"`
		Work Workload `json:"workload"`
	} `json:"examples"`
}
