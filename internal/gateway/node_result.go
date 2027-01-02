package gateway

import (
	"encoding/json"
)

type NodeResult struct {
	ID       string          `json:"id"`
	OK       bool            `json:"ok"`
	Data     []byte          `json:"data,omitempty"`
	Response json.RawMessage `json:"response,omitempty"`
}
