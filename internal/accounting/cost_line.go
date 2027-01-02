package accounting

type CostLine struct {
	Item           string  `json:"item"`
	Tokens         int64   `json:"tokens"`
	UnpricedTokens int64   `json:"unpriced_tokens"`
	Estimated      float64 `json:"estimated"`
}
