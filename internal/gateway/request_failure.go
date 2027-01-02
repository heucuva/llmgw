package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"
)

const recentFailureLimit = 100

// RequestFailure is an admin-only terminal outcome, not an upstream attempt.
type RequestFailure struct {
	Number         uint64    `json:"number"`
	ID             string    `json:"id,omitempty"`
	Time           time.Time `json:"time"`
	ElapsedMS      int64     `json:"elapsed_ms"`
	API            string    `json:"api"`
	Username       string    `json:"username,omitempty"`
	Workflow       string    `json:"workflow,omitempty"`
	Stage          string    `json:"stage"`
	Round          int       `json:"round,omitempty"`
	Status         int       `json:"status"`
	ErrorStatus    int       `json:"error_status,omitempty"`
	UpstreamStatus int       `json:"upstream_status,omitempty"`
	Pool           string    `json:"pool,omitempty"`
	Model          string    `json:"model,omitempty"`
	Code           string    `json:"code"`
	Reason         string    `json:"reason"`
	Blocked        string    `json:"blocked,omitempty"`
	Pinned         string    `json:"pinned,omitempty"`
	TimeoutMS      int64     `json:"timeout_ms,omitempty"`
}

func (activity *requestLog) capacityFailure(busy *capacityError) {
	activity.plannerError = fmt.Sprintf("%s pool=%s", busy.reason, busy.pool)
	// A direct context retry still reports the model that counted the input.
	// A planner's previous endpoint, however, did not handle the queued work.
	if activity.stage == plannerPool || activity.stage == "stream_error" {
		activity.Header().Del(EndpointHeader)
		activity.resumedBy = ""
	}

	activity.Header().Set(PoolHeader, busy.pool)
}

func (activity *requestLog) failureSnapshot(elapsed time.Duration) RequestFailure {
	var header http.Header
	if activity.ResponseWriter != nil {
		header = activity.Header()
	}

	f := RequestFailure{
		Number: activity.id, Time: time.Now().UTC(), ElapsedMS: elapsed.Milliseconds(),
		API: activity.api, Username: activity.username, Workflow: header.Get(WorkflowHeader),
		Stage: activity.stage, Round: activity.planRound, Status: activity.status, ErrorStatus: activity.errorStatus,
		Pool: header.Get(PoolHeader), Model: header.Get(EndpointHeader),
	}
	if tracked := activity.tracked; tracked != nil {
		f.ID = tracked.id
		if f.Workflow == "" {
			tracked.main.mu.Lock()
			f.Workflow = tracked.main.workflow
			tracked.main.mu.Unlock()
		}
	}

	// Never retain raw errors, response bodies, prompts, key identities or client IDs.
	var busy *capacityError
	var route *routeFailure
	var limit *completionLimitError
	if errors.As(activity.cause, &route) && route.endpoint != "" {
		f.Pool, f.Model = route.pool, route.endpoint
		f.UpstreamStatus = route.upstreamStatus
	}

	switch {
	case errors.As(activity.cause, &busy):
		// The last planner is not the worker that failed to get a reservation.
		f.Model, f.Pool = "", busy.pool
		f.Code, f.Reason = busy.reason, busy.Error()
		f.Blocked, f.Pinned, f.TimeoutMS = busy.blocked, busy.pinned, busy.timeout.Milliseconds()
	case errors.Is(activity.cause, errMissingAction):
		f.Code, f.Reason = "missing_action", errMissingAction.Error()
		f.UpstreamStatus = http.StatusOK
	case errors.Is(activity.cause, errInvalidBatch):
		f.Code, f.Reason = "invalid_tool_batch", errInvalidBatch.Error()
		f.UpstreamStatus = http.StatusOK
	case errors.Is(activity.cause, errInsufficientQuota) || activity.quotaFailed:
		f.Code, f.Reason = quotaCode, "Provider quota exhausted"
	case errors.As(activity.cause, &limit):
		f.Code, f.Reason = completionLimitCode, "Model reached the completion limit"
		f.Pool, f.Model = limit.worker.Pool, limit.worker.Name
	case errors.Is(activity.cause, ErrUnsupported):
		f.Model = ""
		f.Code, f.Reason = "unsupported", "No eligible model supports this request"
	case f.UpstreamStatus >= http.StatusBadRequest:
		f.Code, f.Reason = "upstream_failed", http.StatusText(f.UpstreamStatus)
	case errors.Is(activity.cause, errReasoningStalled):
		f.Code, f.Reason = "reasoning_stalled", "Model reasoning stalled"
	case errors.Is(activity.cause, errResponseLoop):
		f.Code, f.Reason = "response_loop", "Model repeated its response"
	case errors.Is(activity.cause, context.DeadlineExceeded):
		f.Code, f.Reason = "timeout", "Request deadline exceeded"
	case f.Status == http.StatusRequestEntityTooLarge:
		f.Code, f.Reason = "request_too_large", "Request exceeded the input or context limit"
	case f.Status == http.StatusGone && f.Stage == plannerPool:
		f.Code, f.Reason = "planner_continuation_unavailable", "Planner continuation or checkpoint unavailable"
	case f.Stage == "stream_error":
		f.Code, f.Reason = "stream_error", "Generation failed after the response started"
	case f.Stage == "interrupted":
		f.Code, f.Reason = "interrupted", "Response interrupted before completion"
	case f.Stage == "response_loop" || f.Stage == "reasoning_watchdog":
		f.Code, f.Reason = f.Stage, "Generation stopped by the loop guard"
	case f.Stage == "classify":
		f.Code, f.Reason = "classification_failed", "Could not classify the request"
	case f.Stage == plannerPool:
		f.Code, f.Reason = "planner_failed", "Planner or delegated generation failed"
	case f.Stage == "upstream":
		f.Code, f.Reason = "upstream_failed", "Upstream request failed"
	default:
		f.Code, f.Reason = "request_failed", http.StatusText(f.Status)
	}

	return f
}

func (handler *Handler) AdminFailures() []RequestFailure {
	handler.mu.Lock()
	stats := handler.router.workers.stats
	handler.mu.Unlock()
	stats.mu.Lock()
	defer stats.mu.Unlock()

	count := min(stats.failureCount, recentFailureLimit)
	items := make([]RequestFailure, count)
	for i := range count {
		items[i] = stats.failures[(stats.failureCount-1-i)%recentFailureLimit]
	}

	return items
}
