package gateway

import (
	"github.com/heucuva/llmgw/internal/units"
)

type LocalServer struct {
	Kind       string         `json:"kind"`
	Executable string         `json:"executable"`
	SHA256     string         `json:"sha256"`
	Memory     units.ByteSize `json:"memory"`
	GGUF       string         `json:"gguf,omitempty"`
	GGUFSHA256 string         `json:"gguf_sha256,omitempty"`
	Directory  string         `json:"directory,omitempty"`
	Manifest   string         `json:"manifest,omitempty"`
	AllowPull  bool           `json:"allow_pull,omitempty"`
}
