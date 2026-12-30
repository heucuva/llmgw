package npu

import (
	"cmp"
	_ "embed"
	"errors"
	"math"
	"path/filepath"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/units"
)

var (
	//go:embed prompts/score.md
	scorePromptDoc string
	//go:embed prompts/dispatch.md
	dispatchPromptDoc string

	defaultScorePrompt    = strings.Trim(scorePromptDoc, "\r\n")
	defaultDispatchPrompt = strings.Trim(dispatchPromptDoc, "\r\n")
)

type Config struct {
	Backend            string         `json:"backend"`
	BinDir             string         `json:"bin_dir,omitempty"`
	ContextTokens      units.Count    `json:"context_tokens,omitempty"`
	Parallel           int            `json:"parallel,omitempty"`
	Warmup             bool           `json:"warmup,omitempty"`
	StartupTimeout     units.Duration `json:"startup_timeout,omitempty"`
	ProbeInterval      units.Duration `json:"probe_interval,omitempty"`
	ProbeTimeout       units.Duration `json:"probe_timeout,omitempty"`
	IdleTimeout        units.Duration `json:"idle_timeout,omitempty"`
	ReplacementTimeout units.Duration `json:"replacement_timeout,omitempty"`
	RecoveryInterval   units.Duration `json:"recovery_interval,omitempty"`
	DisableRecovery    bool           `json:"disable_recovery,omitempty"`
	ScoreCount         int            `json:"score_count,omitempty"`
	ScorePrompt        string         `json:"score_prompt,omitempty"`
	DispatchPrompt     string         `json:"dispatch_prompt,omitempty"`
	DispatchTokens     units.Count    `json:"dispatch_tokens,omitempty"`
	RequestBytes       units.ByteSize `json:"request_bytes,omitempty"`
	ReplyBytes         units.ByteSize `json:"reply_bytes,omitempty"`
	ProbeBytes         units.ByteSize `json:"probe_bytes,omitempty"`
	EventBytes         units.ByteSize `json:"event_bytes,omitempty"`
}

func (config Config) WithDefaults() Config {
	const (
		intelContext          = 512
		defaultContext        = 2048
		defaultDispatchTokens = 3
	)
	if config.Backend != XDNA2 {
		contextTokens := units.Count(defaultContext)
		if config.Backend == Intel {
			contextTokens = intelContext
		}

		config.ContextTokens = cmp.Or(config.ContextTokens, contextTokens)
		config.Parallel = cmp.Or(config.Parallel, 1)
	}

	config.StartupTimeout = cmp.Or(config.StartupTimeout, units.Duration(startupLimit))
	config.ProbeInterval = cmp.Or(config.ProbeInterval, units.Duration(probePeriod))
	config.IdleTimeout = cmp.Or(config.IdleTimeout, units.Duration(time.Minute))
	config.ProbeTimeout = cmp.Or(config.ProbeTimeout, units.Duration(probeLimit))
	config.ReplacementTimeout = cmp.Or(config.ReplacementTimeout, units.Duration(replacementLimit))
	config.RecoveryInterval = cmp.Or(config.RecoveryInterval, units.Duration(recoveryInterval))
	config.ScoreCount = cmp.Or(config.ScoreCount, scoreCount)
	config.ScorePrompt = cmp.Or(config.ScorePrompt, defaultScorePrompt)
	config.DispatchPrompt = cmp.Or(config.DispatchPrompt, defaultDispatchPrompt)
	config.DispatchTokens = cmp.Or(config.DispatchTokens, defaultDispatchTokens)
	config.RequestBytes = cmp.Or(config.RequestBytes, maxRequest)
	config.ReplyBytes = cmp.Or(config.ReplyBytes, maxBufferedReply)
	config.ProbeBytes = cmp.Or(config.ProbeBytes, maxProbeBytes)
	config.EventBytes = cmp.Or(config.EventBytes, maxProbeBytes)
	return config
}

func (config Config) Validate() error {
	switch config.Backend {
	case XDNA1, Intel, Snapdragon:
	case XDNA2:
		if config.ContextTokens != 0 || config.Parallel != 0 || config.Warmup {
			return errors.New("the artlite backend does not accept llama context, parallel or warmup options")
		}
	default:
		return errors.New("npu backend must be xdna1, xdna2, intel or snapdragon")
	}

	if config.BinDir != "" && !filepath.IsAbs(config.BinDir) {
		return errors.New("npu bin_dir must be an absolute path")
	}

	config = config.WithDefaults()
	if config.ContextTokens < 0 || config.Parallel < 0 || config.ScoreCount < 1 || config.DispatchTokens < 1 || strings.TrimSpace(config.ScorePrompt) == "" || strings.TrimSpace(config.DispatchPrompt) == "" {
		return errors.New("invalid npu context, parallelism or probe configuration")
	}

	if min(config.StartupTimeout, config.ProbeInterval, config.IdleTimeout, config.ProbeTimeout, config.ReplacementTimeout, config.RecoveryInterval) <= 0 {
		return errors.New("npu durations must be positive")
	}

	if min(config.RequestBytes, config.ReplyBytes, config.ProbeBytes, config.EventBytes) <= 0 || max(config.RequestBytes, config.ReplyBytes, config.ProbeBytes, config.EventBytes) >= math.MaxInt {
		return errors.New("invalid npu byte limits")
	}

	return nil
}
