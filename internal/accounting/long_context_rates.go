package accounting

type LongContextRates struct {
	AboveInputTokens int64                 `json:"above_input_tokens"`
	PerMillion       map[string]TokenRates `json:"per_million"`
}
