package gateway

import (
	"time"
)

type CacheDocument struct {
	Label      string    `json:"label"`
	Details    bool      `json:"details"`
	Live       bool      `json:"live,omitempty"`
	State      string    `json:"state"`
	Checkpoint bool      `json:"checkpoint"`
	Bytes      int64     `json:"bytes"`
	Accessed   time.Time `json:"accessed"`
	Expires    time.Time `json:"expires,omitzero"`
	Ranges     int       `json:"ranges"`
}
