package research

type Usage struct {
	Provider string   `json:"provider"`
	Calls    int      `json:"calls"`
	USD      *float64 `json:"estimated_usd,omitempty"`
	Input    *int64   `json:"input_tokens,omitempty"`
	Output   *int64   `json:"output_tokens,omitempty"`
}
