package gateway

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/tmaxmax/go-sse"
)

const (
	maxMetricSize = 1 << 20

	quotaCode = "insufficient_quota"
)

var errInsufficientQuota = errors.New(quotaCode)
var errResponsesInput = errors.New("provider rejected Responses input")

type routeFailure struct {
	error
	reason         string
	endpoint       string
	pool           string
	upstreamStatus int
}

func (failure *routeFailure) Unwrap() error {
	return failure.error
}

func planFailure(reason string) error {
	return &routeFailure{error: errors.New(reason), reason: reason}
}

func (worker Endpoint) failure(cause error, reason string) error {
	return &routeFailure{error: cause, reason: reason, endpoint: worker.Name, pool: worker.Pool}
}

var (
	providerIdentifier = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
	providerParameter  = regexp.MustCompile(`^[a-z][a-z0-9_]*(?:\[[0-9]+\]|\.[a-z][a-z0-9_]*)*$`)
)

type providerFailure struct {
	Code    json.RawMessage
	Type    string
	Message string
	Param   string
}

func (failure providerFailure) code() string {
	var code string
	json.Unmarshal(failure.Code, &code)
	return code
}

func (failure providerFailure) insufficientQuota() bool {
	for _, identifier := range []string{failure.code(), failure.Type} {
		switch identifier {
		case quotaCode, "billing_hard_limit_reached", "insufficient_credits", "credits_exhausted",
			"budget_exceeded", "user_budget_exceeded":
			return true
		}
	}

	return false
}

func parseProviderFailure(data []byte) providerFailure {
	var envelope struct {
		providerFailure
		Error    *providerFailure
		Response struct{ Error *providerFailure }
	}
	if json.Unmarshal(data, &envelope) != nil {
		return providerFailure{}
	}

	if envelope.Error != nil {
		return *envelope.Error
	}

	if envelope.Type == "response.failed" && envelope.Response.Error != nil {
		return *envelope.Response.Error
	}

	return envelope.providerFailure
}

func readProviderFailure(body io.Reader, limit int64) (providerFailure, io.Reader) {
	data, err := io.ReadAll(io.LimitReader(body, limit+1))
	replay := io.MultiReader(bytes.NewReader(data), body)
	if err != nil || int64(len(data)) > limit {
		return providerFailure{}, replay
	}

	return parseProviderFailure(data), replay
}

func readStreamFailure(body io.Reader, limit int64) (providerFailure, io.Reader) {
	var prefix bytes.Buffer
	reader := io.TeeReader(io.LimitReader(body, limit), &prefix)
	var failure providerFailure
	for event, err := range sse.Read(reader, &sse.ReadConfig{MaxEventSize: int(limit)}) {
		if err != nil || event.Data == "[DONE]" {
			break
		}

		failure = parseProviderFailure([]byte(event.Data))
		if failure.Type != "response.created" && failure.Type != "response.in_progress" {
			break
		}
	}

	return failure, io.MultiReader(&prefix, body)
}

func upstreamRequestCause(err error) string {
	var dns *net.DNSError
	var certificate *tls.CertificateVerificationError
	var network net.Error
	var operation *net.OpError
	var request *url.Error
	switch {
	case errors.Is(err, errInsufficientQuota):
		return quotaCode
	case errors.Is(err, errMissingUpstreamKey):
		return "missing_api_key"
	case errors.Is(err, errUpstreamRedirect):
		return "redirect_rejected"
	case errors.Is(err, errWatchStream):
		return "invalid_stream"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.As(err, &dns):
		return "dns"
	case errors.As(err, &certificate):
		return "tls_certificate"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &network) && network.Timeout():
		return "timeout"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "connection_closed"
	case errors.As(err, &operation):
		switch operation.Op {
		case "dial", "read", "write", "proxyconnect":
			return operation.Op
		}
		return "network"
	case errors.As(err, &request):
		return "http_client"
	default:
		return "unknown"
	}
}

func (worker Endpoint) upstreamFailure(api string, response *http.Response, cause error) error {
	reason := fmt.Sprintf("model %q %s", worker.Name, api)
	if response == nil {
		return worker.failure(cause, reason+" request failed cause="+upstreamRequestCause(cause))
	}

	reason += fmt.Sprintf(" returned HTTP %d", response.StatusCode)
	settings := worker.settings()
	failure, _ := readProviderFailure(response.Body, int64(settings.ErrorBytes))
	if len(failure.Type) <= int(settings.IdentifierBytes) && providerIdentifier.MatchString(failure.Type) {
		reason += " type=" + failure.Type
	}

	if code := failure.code(); len(code) <= int(settings.IdentifierBytes) && providerIdentifier.MatchString(code) {
		reason += " code=" + code
	}

	if len(failure.Param) <= int(settings.ParameterBytes) && providerParameter.MatchString(failure.Param) {
		reason += " param=" + failure.Param
	}

	if response.StatusCode == http.StatusPaymentRequired || failure.insufficientQuota() {
		cause = errInsufficientQuota
	} else if api == ResponsesAPI && response.StatusCode == http.StatusBadRequest && failure.Type == "invalid_request_error" &&
		failure.code() == "invalid_union" && failure.Param == "input" {
		cause = errResponsesInput
	}

	return &routeFailure{error: cause, reason: reason, endpoint: worker.Name, pool: worker.Pool, upstreamStatus: response.StatusCode}
}

func requestStreamUsage(body map[string]json.RawMessage) {
	if string(body["stream"]) != "true" {
		return
	}

	options := make(map[string]json.RawMessage)
	if raw := body["stream_options"]; raw != nil && json.Unmarshal(raw, &options) != nil {
		return
	}

	if options == nil || options["include_usage"] != nil {
		return
	}

	options["include_usage"] = json.RawMessage(`true`)
	body["stream_options"], _ = json.Marshal(options)
}

type requestLog struct {
	http.ResponseWriter
	logger         *log.Logger
	stats          *statistics
	progress       *progressTask
	tracked        *requestProgress
	api            string
	cause          error
	errorStatus    int
	metricBytes    int
	username       string
	keyName        string
	classifier     string
	classifyInput  string
	agentInput     string
	classifyError  string
	plannerError   string
	quotaFailed    bool
	recovery       string
	deliveryID     string
	lastDenial     toolDenial
	readsDenied    int
	editsDenied    int
	commandsDenied int
	readsNative    int
	readsMerged    int
	readsCached    int
	readsMissed    int
	planRound      int
	component      bool
	resumedBy      string
	resumeWait     time.Duration
	answerSeen     bool
	incomplete     bool
	id             uint64
	start          time.Time
	stage          string
	status         int
	firstByte      time.Duration
	firstOutput    time.Duration
	bytes          int64
	usage          *tokenUsage
	timings        *modelTimings
}

func (activity *requestLog) Unwrap() http.ResponseWriter {
	return activity.ResponseWriter
}

func (activity *requestLog) WriteHeader(status int) {
	activity.status = status
	activity.ResponseWriter.WriteHeader(status)
}

func (activity *requestLog) Write(data []byte) (int, error) {
	if activity.status == 0 {
		activity.status = http.StatusOK
	}

	if activity.bytes == 0 && len(data) > 0 {
		activity.firstByte = time.Since(activity.start)
	}

	written, err := activity.ResponseWriter.Write(data)
	activity.bytes += int64(written)
	return written, err
}

func (activity *requestLog) printf(format string, args ...any) {
	if activity.username != "" {
		format += " username=%q"
		args = append(args, activity.username)
	}

	if activity.keyName != "" {
		format += " key_name=%q"
		args = append(args, activity.keyName)
	}

	activity.logger.Printf(format, args...)
}

func (activity *requestLog) selected(api string, work Workload, worker Endpoint, needs requirements, classify time.Duration, body map[string]json.RawMessage) {
	if activity.component {
		api = worker.planningAPI
	}

	effort := cmp.Or(worker.chatToolEffort(api, body), needs.effort, worker.FixedReasoningEffort, worker.ReasoningEffort, "default")
	base, _ := url.Parse(worker.BaseURL)
	reason := ""
	if needs.escalation != "" {
		reason = " reason=" + needs.escalation
	}

	if needs.role != "" {
		reason += " task_role=" + needs.role
	}

	if needs.category != "" {
		reason += " category=" + needs.category
	}

	if needs.directReason != "" {
		reason += " workflow_reason=" + needs.directReason
	}

	activity.printf("#%d route %s -> %q host=%q model=%q api=%s effort=%s vision=%t classifier=%q classify_input=%s classify=%s%s pool=%q",
		activity.id,
		work,
		worker.Name,
		base.Host,
		worker.Model,
		api,
		effort,
		needs.vision,
		activity.classifier,
		activity.classifyInput,
		classify.Round(time.Millisecond),
		reason,
		worker.Pool)
}

func (activity *requestLog) finish(ctx context.Context) {
	elapsed := time.Since(activity.start)
	result := "done"
	if ctx.Err() != nil {
		result = "canceled"
	} else if activity.status < http.StatusOK || activity.status >= http.StatusMultipleChoices || activity.stage == "interrupted" || activity.stage == "stream_error" || activity.stage == "response_loop" {
		result = "failed"
	}

	if activity.stats != nil {
		activity.stats.finish(activity, result, elapsed)
	}

	if activity.logger == nil {
		return
	}

	details := ""
	if result != "done" {
		details = " stage=" + activity.stage
		if activity.plannerError != "" {
			details += fmt.Sprintf(" reason=%q", activity.plannerError)
		}

		if activity.stage == "classify" && activity.classifier != "" {
			details += fmt.Sprintf(" classifier=%q classify_input=%s reason=%q",
				activity.classifier,
				activity.classifyInput,
				activity.classifyError)
		}
	} else if activity.bytes > 0 {
		details = fmt.Sprintf(" first_byte=%s bytes=%d",
			activity.firstByte.Round(time.Millisecond),
			activity.bytes)
	}

	if workflow := activity.Header().Get(WorkflowHeader); workflow != "" {
		details += " workflow=" + workflow
	}

	if activity.agentInput != "" {
		details += " agent_input=" + activity.agentInput
	}

	if category := activity.Header().Get(CategoryHeader); category != "" {
		details += " category=" + category
	}

	if activity.recovery != "" {
		details += " recovery=" + activity.recovery
	}

	if activity.readsDenied > 0 {
		details += fmt.Sprintf(" reads_denied=%d", activity.readsDenied)
	}

	if activity.editsDenied > 0 {
		details += fmt.Sprintf(" edits_denied=%d", activity.editsDenied)
	}

	if activity.commandsDenied > 0 {
		details += fmt.Sprintf(" commands_denied=%d", activity.commandsDenied)
	}

	if activity.lastDenial.rule != "" {
		details += fmt.Sprintf(" read_limit=%s:%d", activity.lastDenial.rule, activity.lastDenial.limit)
	}

	if activity.readsNative > 0 {
		details += fmt.Sprintf(" reads_native=%d", activity.readsNative)
	}

	if activity.readsMerged > 0 {
		details += fmt.Sprintf(" reads_merged=%d", activity.readsMerged)
	}

	if activity.readsCached > 0 {
		details += fmt.Sprintf(" reads_cached=%d", activity.readsCached)
	}

	if activity.readsMissed > 0 {
		details += fmt.Sprintf(" reads_missed=%d", activity.readsMissed)
	}

	if activity.firstOutput > 0 {
		details += " first_output=" + activity.firstOutput.Round(time.Millisecond).String()
	}

	details += modelRates(activity.usage, activity.timings, elapsed)
	activity.printf("#%d %s workload=%s endpoint=%q status=%d total=%s%s",
		activity.id,
		result,
		cmp.Or(activity.Header().Get(WorkloadHeader), "-"),
		cmp.Or(activity.Header().Get(EndpointHeader), activity.resumedBy, "-"),
		activity.status,
		elapsed.Round(time.Millisecond),
		details)
}

func (activity *requestLog) generation(selected reservation, status int, elapsed time.Duration, usage *tokenUsage, timings *modelTimings) {
	if activity.logger == nil {
		return
	}

	worker := selected.worker
	role := plannerPool
	if selected.compacting {
		role = "compactor"
	} else if activity.component {
		role = "component"
	}

	details := ""
	if activity.classifyInput == "resume" {
		details = " slot_wait=" + activity.resumeWait.Round(time.Millisecond).String()
	}

	activity.printf("#%d generation role=%s endpoint=%q pool=%q upstream_status=%d elapsed=%s%s%s",
		activity.id,
		role,
		worker.Name,
		worker.Pool,
		status,
		elapsed.Round(time.Millisecond),
		details,
		modelRates(usage, timings, elapsed))
}

func modelRates(usage *tokenUsage, timings *modelTimings, elapsed time.Duration) string {
	details := ""
	if usage != nil {
		input := cmp.Or(usage.PromptTokens, usage.InputTokens)
		output := cmp.Or(usage.CompletionTokens, usage.OutputTokens)
		details += fmt.Sprintf(" in=%d out=%d",
			input,
			output)
		if output > 0 && elapsed > 0 {
			details += fmt.Sprintf(" avg_out=%.1ftok/s", float64(output)/elapsed.Seconds())
		}
	}

	if timings != nil {
		if timings.Prefill > 0 {
			details += fmt.Sprintf(" prefill=%.1ftok/s", timings.Prefill)
		}

		if timings.Decode > 0 {
			details += fmt.Sprintf(" decode=%.1ftok/s", timings.Decode)
		}
	}

	return details
}

type tokenUsage struct {
	PromptTokens     int           `json:"prompt_tokens"`
	CompletionTokens int           `json:"completion_tokens"`
	CachedTokens     int64         `json:"cached_tokens,omitempty"`
	PromptCacheHits  int64         `json:"prompt_cache_hit_tokens,omitempty"`
	InputTokens      int           `json:"input_tokens"`
	OutputTokens     int           `json:"output_tokens"`
	PromptDetails    *inputDetails `json:"prompt_tokens_details,omitempty"`
	InputDetails     *inputDetails `json:"input_tokens_details,omitempty"`
}

type groqStreamFields struct {
	Usage json.RawMessage
	Error string
}

type chatUsageFields struct {
	Usage *tokenUsage
	Groq  groqStreamFields `json:"x_groq"`
}

func (fields chatUsageFields) streamUsage(previous *tokenUsage) *tokenUsage {
	if fields.Usage != nil || previous != nil || fields.Groq.Usage == nil {
		return cmp.Or(fields.Usage, previous)
	}

	var usage tokenUsage
	if json.Unmarshal(fields.Groq.Usage, &usage) != nil || usage.PromptTokens == 0 && usage.CompletionTokens == 0 {
		return nil
	}

	return &usage
}

type inputDetails struct {
	CachedTokens        int64              `json:"cached_tokens"`
	CacheWriteTokens    int64              `json:"cache_write_tokens"`
	CacheWriteTokens12h int64              `json:"cache_write_tokens_12h"`
	CacheWriteDetails   *cacheWriteDetails `json:"cache_write_tokens_details"`
}

type cacheWriteDetails struct {
	TTL5mTokens  int64 `json:"ttl_5m_tokens,omitempty"`
	TTL30mTokens int64 `json:"ttl_30m_tokens"`
	TTL1hTokens  int64 `json:"ttl_1h_tokens,omitempty"`
	TTL12hTokens int64 `json:"ttl_12h_tokens"`
}

type modelTimings struct {
	Prefill float64 `json:"prompt_per_second"`
	Decode  float64 `json:"predicted_per_second"`
}

func (activity *requestLog) relay(dest io.Writer, src io.Reader, streaming bool) error {
	if activity.status != http.StatusOK {
		_, err := io.Copy(dest, src)
		return err
	}

	forwarded := io.TeeReader(src, dest)
	limit := cmp.Or(activity.metricBytes, maxMetricSize)
	if streaming {
		var pending bool
		for event, err := range sse.Read(forwarded, &sse.ReadConfig{MaxEventSize: limit}) {
			if errors.Is(err, bufio.ErrTooLong) {
				_, err = io.Copy(dest, src)
				return err
			}

			if err != nil {
				return err
			}

			if event.Data == "[DONE]" {
				pending = false
				continue
			}

			activity.observe([]byte(event.Data), &pending)
		}

		if pending && activity.stage != "stream_error" {
			activity.stage = "interrupted"
		}

		return nil
	}

	data, err := io.ReadAll(io.LimitReader(forwarded, int64(limit)+1))
	if err != nil {
		return err
	}

	if len(data) > limit {
		_, err = io.Copy(dest, src)
		return err
	}

	activity.observe(data, nil)
	return nil
}

var errResponseLoop = errors.New("LLMGW stopped repetitive output. Retry the same request for specialist escalation if available.")

func (guard *directReads) relayStream(dest io.Writer, src io.Reader, activity *requestLog) error {
	reader := bufio.NewReader(src)
	var frame bytes.Buffer
	var pending, continued bool
	for {
		line, err := reader.ReadSlice('\n')
		boundary := !continued && (bytes.Equal(line, []byte("\n")) || bytes.Equal(line, []byte("\r\n")))
		continued = errors.Is(err, bufio.ErrBufferFull)
		frame.Write(line)
		if frame.Len() > guard.limit {
			return errors.New("tool event exceeds runtime.reply_bytes")
		}

		if !boundary && (err == nil || continued) {
			continue
		}

		if boundary || (err == io.EOF && frame.Len() > 0) {
			for event, parseErr := range sse.Read(bytes.NewReader(frame.Bytes()), &sse.ReadConfig{MaxEventSize: guard.limit}) {
				if parseErr != nil {
					return parseErr
				}

				if event.Data == "[DONE]" {
					pending = false
					continue
				}

				data := []byte(event.Data)
				guard.fragment(data)
				activity.observe(data, &pending)
			}
		}

		if holdErr := guard.hold(&frame); holdErr != nil {
			return holdErr
		}

		if _, writeErr := frame.WriteTo(dest); writeErr != nil {
			return writeErr
		}

		if err == io.EOF {
			if pending && activity.stage != "stream_error" {
				activity.stage = "interrupted"
			}

			return guard.flush(dest, activity)
		}

		if err != nil && !continued {
			return err
		}
	}
}

func (activity *requestLog) observe(data []byte, pending *bool) {
	var event struct {
		chatUsageFields
		Type string
		Item struct {
			Type string
		}
		Status   string
		Delta    string
		Error    json.RawMessage
		Timings  *modelTimings
		Response struct {
			Usage *tokenUsage
		}
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      *struct{}
			Delta        struct {
				reasoningFields
				Refusal      string
				ToolCalls    []json.RawMessage `json:"tool_calls"`
				FunctionCall *struct{}         `json:"function_call"`
			}
		}
	}
	if json.Unmarshal(data, &event) != nil {
		activity.incomplete = true
		return
	}

	if event.Type == "response.completed" || event.Status == "completed" {
		activity.answerSeen = true
	} else if pending == nil && event.Status != "" {
		activity.incomplete = true
	}

	for _, choice := range event.Choices {
		if choice.FinishReason == "length" || choice.FinishReason == "content_filter" {
			activity.incomplete = true
		}

		if choice.Message != nil || pending != nil {
			activity.answerSeen = true
		}
	}

	if event.Type == "response.failed" || event.Type == "response.incomplete" || event.Type == "error" ||
		(event.Error != nil && string(event.Error) != "null") || pending != nil && event.Groq.Error != "" {
		activity.stage = "stream_error"
		activity.quotaFailed = activity.quotaFailed || parseProviderFailure(data).insufficientQuota()
	}

	if pending != nil {
		activity.usage = event.streamUsage(activity.usage)
	} else if event.Usage != nil {
		activity.usage = event.Usage
	}

	if event.Response.Usage != nil {
		activity.usage = event.Response.Usage
	}

	if event.Timings != nil {
		activity.timings = event.Timings
	}

	if pending == nil {
		return
	}

	if strings.HasPrefix(event.Type, "response.") {
		*pending = event.Type != "response.completed"
		activity.progress.responseOutput(event.Type, event.Item.Type)
	} else if len(event.Choices) > 0 {
		*pending = event.Choices[0].FinishReason == ""
		delta := event.Choices[0].Delta
		activity.progress.chatOutput(delta.reasoningFields, delta.Refusal, len(delta.ToolCalls) > 0 || delta.FunctionCall != nil)
	}

	if activity.firstOutput != 0 {
		return
	}

	switch event.Type {
	case "response.output_text.delta", "response.reasoning_text.delta", "response.reasoning_summary_text.delta", "response.function_call_arguments.delta", "response.refusal.delta":
		if event.Delta != "" {
			activity.firstOutput = time.Since(activity.start)
		}

	default:
		for _, choice := range event.Choices {
			delta := choice.Delta
			if delta.Content != "" || delta.Reasoning != "" || delta.ReasoningContent != "" || len(delta.ToolCalls) > 0 {
				activity.firstOutput = time.Since(activity.start)
				break
			}
		}
	}
}
