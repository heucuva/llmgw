package gateway

import (
	"time"
)

type MediaInfo struct {
	ID        string       `json:"id"`
	Name      string       `json:"name"`
	Type      string       `json:"type"`
	Bytes     int          `json:"bytes"`
	SHA256    string       `json:"sha256"`
	Created   time.Time    `json:"created_at"`
	Expires   time.Time    `json:"expires_at"`
	Duration  float64      `json:"duration_seconds,omitempty"`
	Operation string       `json:"operation"`
	Source    string       `json:"source,omitempty"`
	Charge    *MediaCharge `json:"charge,omitempty"`
}
