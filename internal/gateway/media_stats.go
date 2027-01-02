package gateway

type MediaStats struct {
	Capacity  int      `json:"capacity"`
	Remote    bool     `json:"remote"`
	USD       *float64 `json:"usd_per_unit,omitempty"`
	Operation string   `json:"operation"`
	Unit      string   `json:"unit"`
	Active    int      `json:"active"`
	Calls     int64    `json:"calls"`
	Failed    int64    `json:"failed"`
	Quantity  float64  `json:"quantity"`
}
