package gateway

type WorkLane struct {
	Model          string   `json:"model"`
	Agents         []string `json:"agents"`
	Parallel       int      `json:"parallel"`
	Capacity       int      `json:"capacity"`
	InputTokens    int64    `json:"input_tokens"`
	OutputTokens   int64    `json:"output_tokens"`
	MicrosPerToken int64    `json:"micros_per_token"`
}
