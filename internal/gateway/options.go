package gateway

import (
	"log"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/npu"
)

type Options struct {
	Logger       *log.Logger
	RequestUsage bool
	NPUs         map[string]*npu.Service
	Keys         *apikey.Store
	Assistant    *apikey.AssistantStore
	Doctor       bool
	Fingerprint  string
}
