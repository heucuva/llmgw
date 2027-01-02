package gateway

type FileReadStats struct {
	ReadsCached int64 `json:"reads_cached"`
	ReadsMissed int64 `json:"reads_missed"`
	ReadsNative int64 `json:"reads_native"`
	ReadsMerged int64 `json:"reads_merged"`
}
