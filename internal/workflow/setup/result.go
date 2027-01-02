package setup

import (
	"github.com/heucuva/llmgw/internal/gateway"
)

type Result struct {
	Flow        string
	Config      gateway.Config
	Backup      string
	Destination string
	KeyName     string
	ListenerKey []byte `json:"-"`
	MissingEnvs []string
}
