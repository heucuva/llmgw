package coding

import (
	"strings"

	"github.com/heucuva/llmgw/internal/units"
)

const A2A = "a2a"

type Policy struct {
	Runtimes      map[string]Runtime `json:"runtimes"`
	Inbound       map[string]Target  `json:"inbound,omitempty"`
	MaxSessions   int                `json:"max_sessions"`
	MaxConcurrent int                `json:"max_concurrent"`
	MaxBytes      units.ByteSize     `json:"max_bytes"`
	Timeout       units.Duration     `json:"timeout"`
	IdleTTL       units.Duration     `json:"idle_ttl"`
}

func (p *Policy) Target(user string, t Target) (Runtime, bool) {
	r, ok := p.Runtimes[t.Runtime]
	if !ok || user != r.User {
		return Runtime{}, false
	}

	if r.Adapter == A2A {
		return r, t.Workspace == ""
	}

	return r, r.Workspaces[t.Workspace] != ""
}

func (p *Policy) ValidPrompt(text string) bool {
	return strings.TrimSpace(text) != "" && len(text) <= int(p.MaxBytes) && !strings.ContainsRune(text, 0)
}
