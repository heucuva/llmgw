package gateway

import (
	"time"
)

type Minute struct {
	CapacityStats
	FileReadStats
	Time              int64   `json:"time"`
	Cost              float64 `json:"cost,omitempty"`
	Requests          int64   `json:"requests"`
	Failed            int64   `json:"failed"`
	Canceled          int64   `json:"canceled"`
	Calls             int64   `json:"calls"`
	InputTokens       int64   `json:"input_tokens"`
	OutputTokens      int64   `json:"output_tokens"`
	MeanMS            float64 `json:"mean_ms"`
	FirstOutputMS     float64 `json:"first_output_ms"`
	OutputRate        float64 `json:"output_rate"`
	ReasoningWarnings int64   `json:"reasoning_warnings"`
	ReasoningStops    int64   `json:"reasoning_stops"`
	firstSamples      int64
	outputTime        time.Duration
}
