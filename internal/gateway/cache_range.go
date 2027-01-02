package gateway

import (
	"time"

	"github.com/heucuva/llmgw/internal/documents"
)

type CacheRange struct {
	documents.FileRange
	Document string    `json:"document"`
	Ref      string    `json:"ref,omitempty"`
	Expires  time.Time `json:"expires"`
}
