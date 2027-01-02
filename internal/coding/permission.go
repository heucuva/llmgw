package coding

import (
	"encoding/json"
)

type Permission struct {
	Review  string          `json:"review"`
	Kind    string          `json:"kind"`
	Details json.RawMessage `json:"details"`
}
