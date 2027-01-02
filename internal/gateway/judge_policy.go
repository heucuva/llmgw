package gateway

type JudgePolicy struct {
	Prompt     string         `json:"prompt"`
	Ordinary   string         `json:"ordinary"`
	Specialist string         `json:"specialist"`
	Examples   []JudgeExample `json:"examples"`
}
