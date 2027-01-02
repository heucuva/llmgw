package extension

import (
	"encoding/json"
)

type Reply struct {
	API    string          `json:"api_version"`
	ID     string          `json:"id"`
	Output json.RawMessage `json:"output"`
}
