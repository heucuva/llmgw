package gateway

import (
	"cmp"
	"errors"
	"math"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/npu"
	"github.com/heucuva/llmgw/internal/openai"
	"github.com/heucuva/llmgw/internal/profile"
	"github.com/heucuva/llmgw/internal/units"
)

type Runtime struct {
	Quiet                 *bool          `json:"quiet,omitempty"`
	RequestUsage          *bool          `json:"request_usage,omitempty"`
	CLIResponses          *bool          `json:"cli_responses,omitempty"`
	CLIShowRoute          *bool          `json:"cli_show_route,omitempty"`
	StatusJSON            *bool          `json:"status_json,omitempty"`
	StatusCosts           *bool          `json:"status_costs,omitempty"`
	StatusWatch           units.Duration `json:"status_watch,omitempty"`
	CacheJSON             *bool          `json:"cache_json,omitempty"`
	CacheDocuments        *bool          `json:"cache_documents,omitempty"`
	WorkflowDirectory     string         `json:"workflow_directory,omitempty"`
	WorkflowTeam          string         `json:"workflow_team,omitempty"`
	WorkflowOutput        string         `json:"workflow_output,omitempty"`
	WorkflowDebug         *bool          `json:"workflow_debug,omitempty"`
	NPUTokens             units.Count    `json:"npu_tokens,omitempty"`
	NPUPort               uint16         `json:"npu_port,omitempty"`
	ProfileIndent         int            `json:"profile_indent,omitempty"`
	ProfileInterval       units.Duration `json:"profile_interval,omitempty"`
	HeaderBytes           units.ByteSize `json:"header_bytes,omitempty"`
	ParameterBytes        units.ByteSize `json:"parameter_bytes,omitempty"`
	IdentifierBytes       units.ByteSize `json:"identifier_bytes,omitempty"`
	RequestTimeout        units.Duration `json:"request_timeout,omitempty"`
	ProgressInterval      units.Duration `json:"progress_interval,omitempty"`
	ReadTimeout           units.Duration `json:"read_timeout,omitempty"`
	HeaderTimeout         units.Duration `json:"header_timeout,omitempty"`
	IdleTimeout           units.Duration `json:"idle_timeout,omitempty"`
	ProbeTimeout          units.Duration `json:"probe_timeout,omitempty"`
	RetryAfter            units.Duration `json:"retry_after,omitempty"`
	BusyStatus            int            `json:"busy_status,omitempty"`
	QuotaStatus           int            `json:"quota_status,omitempty"`
	QuotaMessage          *string        `json:"quota_message,omitempty"`
	QuotaCooldown         units.Duration `json:"quota_cooldown,omitempty"`
	RequestBytes          units.ByteSize `json:"request_bytes,omitempty"`
	ReplyBytes            units.ByteSize `json:"reply_bytes,omitempty"`
	MetricBytes           units.ByteSize `json:"metric_bytes,omitempty"`
	CountBytes            units.ByteSize `json:"count_bytes,omitempty"`
	ErrorBytes            units.ByteSize `json:"error_bytes,omitempty"`
	EventBytes            units.ByteSize `json:"event_bytes,omitempty"`
	HistoryUsers          int            `json:"history_users,omitempty"`
	HistoryPrefixes       int            `json:"history_prefixes,omitempty"`
	LoopRetries           int            `json:"loop_retries,omitempty"`
	StatusMinutes         int            `json:"status_minutes,omitempty"`
	LatencySamples        int            `json:"latency_samples,omitempty"`
	FastestSamples        int            `json:"fastest_samples,omitempty"`
	FastestRefresh        units.Duration `json:"fastest_refresh,omitempty"`
	RetryContext          *bool          `json:"retry_context,omitempty"`
	ChatReserve           *int           `json:"chat_reserve,omitempty"`
	ItemReserve           *int           `json:"item_reserve,omitempty"`
	EstimateImageTokens   units.Count    `json:"estimate_image_tokens,omitempty"`
	EstimateMarginPercent *int           `json:"estimate_margin_percent,omitempty"`
	ConsoleBytes          units.ByteSize `json:"console_bytes,omitempty"`
	ConsoleKeyBytes       units.ByteSize `json:"console_key_bytes,omitempty"`
	RefreshInterval       units.Duration `json:"refresh_interval,omitempty"`
	RefreshTimeout        units.Duration `json:"refresh_timeout,omitempty"`
	OllamaStartup         units.Duration `json:"ollama_startup,omitempty"`
	OllamaInterval        units.Duration `json:"ollama_interval,omitempty"`
	OllamaTimeout         units.Duration `json:"ollama_timeout,omitempty"`
	OllamaBinary          string         `json:"ollama_binary,omitempty"`
	OllamaPort            uint16         `json:"ollama_port,omitempty"`
	HelpWidth             int            `json:"help_width,omitempty"`
	ScrollMargin          int            `json:"scroll_margin,omitempty"`
}

func (settings Runtime) WithDefaults() Runtime {
	const (
		defaultHeaders             = units.Duration(5 * time.Second)
		defaultIdle                = units.Duration(2 * time.Minute)
		defaultProbe               = units.Duration(3 * time.Second)
		defaultProgressInterval    = units.Duration(5 * time.Second)
		defaultFastestSamples      = 8
		defaultFastestRefresh      = units.Duration(5 * time.Minute)
		defaultEstimateImageTokens = 4096
		defaultEstimateMargin      = 10
		defaultErrorBytes          = 16 << 10
		defaultParameterBytes      = 128
		defaultIdentifierBytes     = 64
		defaultKeyBytes            = 4096
		defaultOllamaPort          = 11434
		defaultHelpWidth           = 80
		defaultScrollMargin        = 75
		defaultOllamaStartup       = units.Duration(30 * time.Second)
		defaultOllamaInterval      = units.Duration(200 * time.Millisecond)
	)
	settings.Quiet = cmp.Or(settings.Quiet, new(false))
	settings.RequestUsage = cmp.Or(settings.RequestUsage, new(false))
	settings.CLIResponses = cmp.Or(settings.CLIResponses, new(false))
	settings.CLIShowRoute = cmp.Or(settings.CLIShowRoute, new(false))
	settings.StatusJSON = cmp.Or(settings.StatusJSON, new(false))
	settings.StatusCosts = cmp.Or(settings.StatusCosts, new(false))
	settings.CacheJSON = cmp.Or(settings.CacheJSON, new(false))
	settings.CacheDocuments = cmp.Or(settings.CacheDocuments, new(false))
	settings.WorkflowOutput = cmp.Or(settings.WorkflowOutput, "console")
	settings.WorkflowDebug = cmp.Or(settings.WorkflowDebug, new(false))
	settings.NPUTokens = cmp.Or(settings.NPUTokens, npu.DefaultTokens)
	settings.NPUPort = cmp.Or(settings.NPUPort, npu.DefaultPort)
	settings.ProfileIndent = cmp.Or(settings.ProfileIndent, profile.DefaultIndent)
	settings.ProfileInterval = cmp.Or(settings.ProfileInterval, units.Duration(time.Second))
	settings.HeaderBytes = cmp.Or(settings.HeaderBytes, http.DefaultMaxHeaderBytes)
	settings.ParameterBytes = cmp.Or(settings.ParameterBytes, defaultParameterBytes)
	settings.IdentifierBytes = cmp.Or(settings.IdentifierBytes, defaultIdentifierBytes)
	settings.RequestTimeout = cmp.Or(settings.RequestTimeout, units.Duration(RequestTimeout))
	settings.ProgressInterval = cmp.Or(settings.ProgressInterval, defaultProgressInterval)
	settings.ReadTimeout = cmp.Or(settings.ReadTimeout, units.Duration(time.Minute))
	settings.HeaderTimeout = cmp.Or(settings.HeaderTimeout, defaultHeaders)
	settings.IdleTimeout = cmp.Or(settings.IdleTimeout, defaultIdle)
	settings.ProbeTimeout = cmp.Or(settings.ProbeTimeout, defaultProbe)
	settings.RetryAfter = cmp.Or(settings.RetryAfter, units.Duration(time.Second))
	settings.BusyStatus = cmp.Or(settings.BusyStatus, http.StatusServiceUnavailable)
	settings.QuotaStatus = cmp.Or(settings.QuotaStatus, http.StatusPaymentRequired)
	settings.QuotaCooldown = cmp.Or(settings.QuotaCooldown, units.Duration(5*time.Minute))
	if settings.QuotaMessage == nil {
		settings.QuotaMessage = new(defaultMessages.QuotaMessage)
	}
	settings.RequestBytes = cmp.Or(settings.RequestBytes, maxRequestSize)
	settings.ReplyBytes = cmp.Or(settings.ReplyBytes, maxRequestSize)
	settings.MetricBytes = cmp.Or(settings.MetricBytes, maxMetricSize)
	settings.CountBytes = cmp.Or(settings.CountBytes, maxCountBytes)
	settings.ErrorBytes = cmp.Or(settings.ErrorBytes, defaultErrorBytes)
	settings.EventBytes = cmp.Or(settings.EventBytes, maxRequestSize)
	settings.HistoryUsers = cmp.Or(settings.HistoryUsers, maxActiveHistories)
	settings.HistoryPrefixes = cmp.Or(settings.HistoryPrefixes, maxClassificationPrefixes)
	settings.LoopRetries = cmp.Or(settings.LoopRetries, maxLoopRetries)
	settings.StatusMinutes = cmp.Or(settings.StatusMinutes, statusMinutes)
	settings.LatencySamples = cmp.Or(settings.LatencySamples, latencyWindow)
	settings.FastestSamples = cmp.Or(settings.FastestSamples, defaultFastestSamples)
	settings.FastestRefresh = cmp.Or(settings.FastestRefresh, defaultFastestRefresh)
	if settings.RetryContext == nil {
		settings.RetryContext = new(true)
	}

	if settings.ChatReserve == nil {
		settings.ChatReserve = new(openai.DefaultChatReserve)
	}

	if settings.ItemReserve == nil {
		settings.ItemReserve = new(openai.DefaultItemReserve)
	}

	settings.EstimateImageTokens = cmp.Or(settings.EstimateImageTokens, defaultEstimateImageTokens)
	if settings.EstimateMarginPercent == nil {
		settings.EstimateMarginPercent = new(defaultEstimateMargin)
	}

	settings.ConsoleBytes = cmp.Or(settings.ConsoleBytes, maxRequestSize)
	settings.ConsoleKeyBytes = cmp.Or(settings.ConsoleKeyBytes, defaultKeyBytes)
	settings.RefreshInterval = cmp.Or(settings.RefreshInterval, defaultProbe)
	settings.RefreshTimeout = cmp.Or(settings.RefreshTimeout, defaultHeaders)
	settings.OllamaStartup = cmp.Or(settings.OllamaStartup, defaultOllamaStartup)
	settings.OllamaInterval = cmp.Or(settings.OllamaInterval, defaultOllamaInterval)
	settings.OllamaTimeout = cmp.Or(settings.OllamaTimeout, units.Duration(time.Second))
	settings.OllamaPort = cmp.Or(settings.OllamaPort, defaultOllamaPort)
	settings.HelpWidth = cmp.Or(settings.HelpWidth, defaultHelpWidth)
	settings.ScrollMargin = cmp.Or(settings.ScrollMargin, defaultScrollMargin)
	return settings
}

func (settings Runtime) Validate() error {
	settings = settings.WithDefaults()
	if *settings.Quiet && *settings.RequestUsage {
		return errors.New("runtime.quiet and runtime.request_usage are mutually exclusive")
	}

	if settings.StatusWatch < 0 {
		return errors.New("runtime.status_watch cannot be negative")
	}

	if settings.WorkflowDirectory != "" && !filepath.IsAbs(settings.WorkflowDirectory) {
		return errors.New("runtime.workflow_directory must be an absolute path")
	}

	if strings.TrimSpace(settings.WorkflowTeam) != settings.WorkflowTeam || strings.ContainsAny(settings.WorkflowTeam, "\r\n") {
		return errors.New("runtime.workflow_team must be a single trimmed name")
	}

	switch settings.WorkflowOutput {
	case "console", "json", "quiet":
	default:
		return errors.New("runtime.workflow_output must be console, json or quiet")
	}

	if settings.NPUTokens < 1 {
		return errors.New("runtime.npu_tokens must be positive")
	}

	if settings.BusyStatus != http.StatusServiceUnavailable && settings.BusyStatus != http.StatusTooManyRequests {
		return errors.New("runtime.busy_status must be 503 or 429")
	}

	if settings.QuotaStatus != http.StatusPaymentRequired && settings.QuotaStatus != http.StatusTooManyRequests {
		return errors.New("runtime.quota_status must be 402 or 429")
	}

	if settings.QuotaCooldown < 0 {
		return errors.New("runtime.quota_cooldown must be positive")
	}

	if *settings.QuotaMessage != "" && strings.TrimSpace(*settings.QuotaMessage) == "" {
		return errors.New("runtime.quota_message must be empty or contain non-whitespace text")
	}

	if settings.OllamaBinary != "" && !filepath.IsAbs(settings.OllamaBinary) {
		return errors.New("runtime.ollama_binary must be an absolute path")
	}

	if settings.HelpWidth < 0 || settings.ScrollMargin < 0 || max(settings.RefreshInterval, settings.RefreshTimeout) > units.Duration(math.MaxInt32*time.Millisecond) {
		return errors.New("invalid runtime display settings or refresh delay outside browser timer range")
	}

	if settings.ProfileInterval <= 0 {
		return errors.New("runtime.profile_interval must be positive")
	}

	if settings.ProgressInterval < units.Duration(time.Second) {
		return errors.New("runtime.progress_interval must be at least 1s")
	}

	if settings.EstimateImageTokens < 1 || *settings.EstimateMarginPercent < 0 || *settings.EstimateMarginPercent > 100 {
		return errors.New("runtime.estimate_image_tokens must be positive and estimate_margin_percent must be between 0 and 100")
	}

	if settings.FastestSamples < 1 || settings.FastestSamples > math.MaxInt/8 || settings.FastestRefresh <= 0 {
		return errors.New("runtime.fastest_samples must fit a positive latency window and fastest_refresh must be positive")
	}

	if settings.ProfileIndent < 1 || settings.HeaderBytes > math.MaxInt-4096 {
		return errors.New("invalid profile indentation or HTTP header buffer size")
	}

	if settings.StatusMinutes > math.MaxInt/24 || settings.LatencySamples > math.MaxInt/8 || settings.HistoryPrefixes > math.MaxInt/32 {
		return errors.New("runtime history size overflows the address space")
	}

	for _, size := range []units.ByteSize{settings.HeaderBytes, settings.ParameterBytes, settings.IdentifierBytes, settings.RequestBytes, settings.ReplyBytes, settings.MetricBytes, settings.CountBytes, settings.ErrorBytes, settings.EventBytes, settings.ConsoleBytes, settings.ConsoleKeyBytes} {
		if size < 0 || size >= math.MaxInt {
			return errors.New("runtime byte limits must be nonnegative and fit a bounded read")
		}
	}

	if min(settings.RequestTimeout, settings.ReadTimeout, settings.HeaderTimeout, settings.IdleTimeout, settings.ProbeTimeout, settings.RetryAfter, settings.OllamaStartup, settings.OllamaInterval, settings.OllamaTimeout) < 0 || min(settings.RefreshInterval, settings.RefreshTimeout) < units.Duration(time.Millisecond) {
		return errors.New("runtime durations must be positive; web timings require at least 1ms")
	}

	if min(settings.HistoryUsers, settings.HistoryPrefixes, settings.LoopRetries, settings.StatusMinutes, settings.LatencySamples) < 0 || (settings.ChatReserve != nil && *settings.ChatReserve < 0) || (settings.ItemReserve != nil && *settings.ItemReserve < 0) {
		return errors.New("runtime capacities and token reserves cannot be negative")
	}

	return nil
}

func (handler *Handler) Runtime() Runtime {
	handler.mu.Lock()
	defer handler.mu.Unlock()
	return handler.config.Runtime.WithDefaults()
}
