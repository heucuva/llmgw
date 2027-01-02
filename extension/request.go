package extension

import (
	"encoding/json"
)

type Request struct {
	API       string          `json:"api_version"`
	ID        string          `json:"id"`
	Operation string          `json:"operation"`
	Input     json.RawMessage `json:"input"`
}
