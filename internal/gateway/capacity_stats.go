package gateway

type CapacityStats struct {
	QueueStats
	GatewayBusy        int64 `json:"gateway_busy"`
	CapacityRecoveries int64 `json:"capacity_recoveries"`
}
