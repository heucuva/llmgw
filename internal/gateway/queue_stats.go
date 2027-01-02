package gateway

type QueueStats struct {
	QueueFull     int64 `json:"queue_full"`
	QueueDisabled int64 `json:"queue_disabled"`
	QueueTimeout  int64 `json:"queue_timeout"`
	PoolInactive  int64 `json:"pool_inactive"`
}
