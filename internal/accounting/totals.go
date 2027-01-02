package accounting

type Totals struct {
	Calls          int64   `json:"calls"`
	MissingUsage   int64   `json:"missing_usage"`
	Tokens         int64   `json:"tokens"`
	UnpricedTokens int64   `json:"unpriced_tokens"`
	Estimated      float64 `json:"estimated"`
}

func (t *Totals) Add(cost Totals) {
	t.Calls += cost.Calls
	t.MissingUsage += cost.MissingUsage
	t.Tokens += cost.Tokens
	t.UnpricedTokens += cost.UnpricedTokens
	t.Estimated += cost.Estimated
}
