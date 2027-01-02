package coding

type Usage struct {
	Input  *int64   `json:"input_tokens,omitempty"`
	Output *int64   `json:"output_tokens,omitempty"`
	USD    *float64 `json:"reported_usd,omitempty"`
}
