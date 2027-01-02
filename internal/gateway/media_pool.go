package gateway

import (
	"encoding/hex"
	"errors"
	"math"
	"net"
	"slices"
	"strings"

	"github.com/heucuva/llmgw/internal/research"
)

type MediaPool struct {
	Operation   string                `json:"operation"`
	Protocol    string                `json:"protocol"`
	Model       string                `json:"model"`
	Endpoints   []string              `json:"endpoints"`
	KeyEnv      string                `json:"key_env,omitempty"`
	Users       []string              `json:"users"`
	Capacity    int                   `json:"capacity"`
	Unit        string                `json:"unit"`
	USD         *float64              `json:"usd_per_unit,omitempty"`
	OutputHosts []string              `json:"output_hosts,omitempty"`
	Voices      map[string]MediaVoice `json:"voices,omitempty"`
}

func (p MediaPool) remote() bool {
	for _, endpoint := range p.Endpoints {
		if u := oauthURL(endpoint, ""); u == nil || !net.ParseIP(u.Hostname()).IsLoopback() {
			return true
		}
	}
	return len(p.OutputHosts) > 0
}

func (p MediaPool) validate() error {
	op := p.Operation
	switch p.Protocol {
	case "openai":
		if !slices.Contains([]string{"image", "edit", "vision", "transcribe", "speech", "realtime"}, op) {
			return errMediaType
		}
	case "worker":
		if !slices.Contains([]string{"image", "edit", "vision", "audio", "video", "transcribe", "speech", "movie", "music"}, op) {
			return errMediaType
		}
	case "replicate":
		if op != "movie" && op != "music" || len(p.Model) != 64 || p.remote() && len(p.OutputHosts) == 0 {
			return errMediaType
		}
		if _, err := hex.DecodeString(p.Model); err != nil {
			return errMediaType
		}
		for _, host := range p.OutputHosts {
			if !research.ValidHost(host) {
				return errMediaType
			}
		}
	default:
		return errMediaType
	}
	if p.Protocol != "replicate" && len(p.OutputHosts) != 0 || (op == "speech" || op == "realtime") != (len(p.Voices) > 0) {
		return errMediaType
	}
	for name, v := range p.Voices {
		if !routeName.MatchString(name) || strings.TrimSpace(v.Voice) == "" || len(v.Instructions) > 4096 {
			return errMediaType
		}
	}
	if price := p.USD; price != nil && (*price < 0 || math.IsNaN(*price) || math.IsInf(*price*65536, 0)) {
		return errMediaType
	}
	switch p.Unit {
	case "call":
		return nil
	case "character":
		if op == "speech" {
			return nil
		}
	case "second":
		if slices.Contains([]string{"movie", "music", "speech", "transcribe", "audio", "video", "realtime"}, op) {
			return nil
		}
	case "image":
		if op == "image" || op == "edit" || op == "vision" {
			return nil
		}
	}
	return errors.New("incompatible media pricing unit")
}
