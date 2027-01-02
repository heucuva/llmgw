package documents

import (
	"time"
)

type FileRange struct {
	Path    string    `json:"path"`
	Start   int       `json:"start"`
	End     int       `json:"end"`
	Fetched time.Time `json:"fetched"`
	Bytes   int       `json:"bytes"`
	Saved   bool      `json:"saved"`
}
