package accounting

type TokenRates struct {
	Input         *float64 `json:"input,omitempty"`
	CachedInput   *float64 `json:"cached_input,omitempty"`
	CacheWrite    *float64 `json:"cache_write,omitempty"`
	CacheWrite5m  *float64 `json:"cache_write_5m,omitempty"`
	CacheWrite1h  *float64 `json:"cache_write_1h,omitempty"`
	CacheWrite12h *float64 `json:"cache_write_12h,omitempty"`
	Output        *float64 `json:"output,omitempty"`
}
