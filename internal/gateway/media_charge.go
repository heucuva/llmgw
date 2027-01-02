package gateway

type MediaCharge struct {
	Pool         string   `json:"pool"`
	Model        string   `json:"model"`
	Unit         string   `json:"unit"`
	Quantity     float64  `json:"quantity"`
	EstimatedUSD *float64 `json:"estimated_usd,omitempty"`
}
