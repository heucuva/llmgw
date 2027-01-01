package gateway

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/documents"
	"github.com/heucuva/llmgw/internal/npu"
)

const (
	ModelID        = "llmgw"
	ConfigHeader   = "X-LLMGW-Config"
	EndpointHeader = "X-LLMGW-Endpoint"
	PoolHeader     = "X-LLMGW-Pool"
	WorkloadHeader = "X-LLMGW-Workload"
	CategoryHeader = "X-LLMGW-Category"
	WorkflowHeader = "X-LLMGW-Workflow"
	RequestTimeout = 15 * time.Minute
	maxRequestSize = 16 << 20
)

var (
	errMissingUpstreamKey = errors.New("missing API key environment variable")
	errUpstreamRedirect   = errors.New("upstream redirect rejected")
)

var client = &http.Client{
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

func (target Endpoint) post(ctx context.Context, api string, payload any) (*http.Response, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	if target.managed != nil {
		if err := target.beginRequest(); err != nil {
			return nil, err
		}

		return target.managed.Chat(ctx, data)
	}

	url := strings.TrimRight(target.BaseURL, "/") + "/" + api
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}

	request.Header.Set("Content-Type", "application/json")
	if target.KeyEnv != "" {
		key := os.Getenv(target.KeyEnv)
		if key == "" {
			return nil, fmt.Errorf("%w %s", errMissingUpstreamKey, target.KeyEnv)
		}

		request.Header.Set("Authorization", "Bearer "+key)
	}

	if err := target.beginRequest(); err != nil {
		return nil, err
	}

	response, err := client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("upstream request failed: %w", err)
	}

	if response.StatusCode >= http.StatusMultipleChoices && response.StatusCode < http.StatusBadRequest {
		response.Body.Close()
		return nil, errUpstreamRedirect
	}

	return response, nil
}

type Options struct {
	Logger       *log.Logger
	RequestUsage bool
	NPUs         map[string]*npu.Service
	Keys         *apikey.Store
	Fingerprint  string
}

type identityKey struct{}

func authenticated(keys *apikey.Store, next http.Handler) http.Handler {
	return http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		out.Header().Set("Cache-Control", "no-store")
		headers := req.Header.Values("Authorization")
		req.Header.Del("Authorization")
		var entry apikey.Entry
		var recheck func() bool
		if len(headers) == 1 {
			scheme, token, ok := strings.Cut(headers[0], " ")
			if ok && strings.EqualFold(scheme, "Bearer") {
				var err error
				entry, err = keys.Authenticate(token)
				if err != nil {
					writeError(out, http.StatusServiceUnavailable, "API key vault unavailable")
					return
				}

				if req.Method == http.MethodGet && req.URL.Path == progressPath && strings.EqualFold(req.Header.Get("Accept"), "text/event-stream") {
					recheck = func() bool {
						current, err := keys.Authenticate(token)
						return err == nil && current.ID == entry.ID
					}
				}
			}
		}

		if entry.ID == "" {
			out.Header().Set("WWW-Authenticate", `Bearer realm="llmgw"`)
			writeError(out, http.StatusUnauthorized, "valid API key required")
			return
		}

		ctx := context.WithValue(req.Context(), identityKey{}, entry)
		if recheck != nil {
			ctx = context.WithValue(ctx, progressCheckKey{}, recheck)
		}

		next.ServeHTTP(out, req.WithContext(ctx))
	})
}

type router struct {
	registry    *workflowRegistry
	session     string
	workers     *pool
	planning    planningPolicy
	readLoop    ReadLoopPolicy
	documents   *documents.Cache
	working     sync.Map
	progress    sync.Map
	history     classificationHistory
	historyMu   sync.Mutex
	historyTick uint64
	users       map[string]*userHistory
	options     Options
	requests    atomic.Uint64
}

type Handler struct {
	http.Handler
	mu        sync.Mutex
	config    Config
	change    ProfileChange
	active    int
	drained   chan struct{}
	documents *documents.Cache
	router    *router
}

func (handler *Handler) Close() error {
	return handler.documents.Close()
}

func (workers *pool) needsDocuments(policy CompactionPolicy) bool {
	return workers.planner != nil || len(workers.compactors) > 0 && *policy.OnInputOverflow && *policy.SpecialistEscalation.Enabled
}

func (gateway *router) openDocuments(config Config) (*documents.Cache, error) {
	if !config.PlannerCache.Persists() {
		return documents.New(config.PlannerCache)
	}

	if gateway.options.Keys == nil {
		return nil, errors.New("persistent planner_cache requires an unlocked vault")
	}

	aead, err := gateway.options.Keys.PlannerCipher()
	if err != nil {
		return nil, err
	}

	bindings := make(map[string]string, len(config.Models))
	for _, model := range config.Models {
		bindings[model.Name] = model.plannerBinding()
	}

	cache, err := documents.OpenPersistent(config.PlannerCache, aead, bindings)
	if err != nil {
		return nil, err
	}

	gateway.session = cache.Session()[:sessionLength]
	return cache, nil
}

func New(config Config) (*Handler, error) {
	return NewWithOptions(config, Options{})
}

func NewWithOptions(config Config, options Options) (*Handler, error) {
	if err := config.Validate(); err != nil {
		return nil, err
	}

	if config.APIKeys != nil && options.Keys == nil {
		return nil, errors.New("API key vault has not been unlocked")
	}

	workers, err := configuredPool(config, options.NPUs)
	if err != nil {
		return nil, err
	}

	api := &router{workers: workers, options: options, session: rand.Text()[:sessionLength]}
	api.registry, err = config.registry()
	if err != nil {
		return nil, err
	}
	api.planning, _ = config.Planner.compile()
	api.readLoop = config.ReadLoop.withDefaults()
	api.history.capacity = api.workers.runtime.HistoryPrefixes
	mux := http.NewServeMux()
	handler := &Handler{Handler: mux, router: api, config: config.WithPools()}
	mux.HandleFunc("GET /v1/models", func(out http.ResponseWriter, req *http.Request) {
		api.logLookup(req, "models")
		handler.mu.Lock()
		fingerprint := api.options.Fingerprint
		handler.mu.Unlock()
		if fingerprint != "" {
			out.Header().Set(ConfigHeader, fingerprint)
		}

		out.Header().Set("Content-Type", "application/json")
		json.NewEncoder(out).Encode(map[string]any{
			"object": "list",
			"data": []map[string]any{{
				"id":       ModelID,
				"object":   "model",
				"created":  0,
				"owned_by": ModelID,
			}},
		})
	})
	mux.HandleFunc("POST /v1/"+ChatAPI, handler.generate)
	mux.HandleFunc("POST /v1/"+ResponsesAPI, handler.generate)
	api.workers.stats.start = time.Now()
	mux.HandleFunc("GET /v1/status", handler.serveStatus)
	if options.Keys != nil {
		mux.HandleFunc("PATCH /v1/workflows/{name}", handler.updatePersonalWorkflow)
		mux.HandleFunc("GET "+progressPath, handler.serveProgress)
		mux.HandleFunc("GET "+progressPath+"/{snapshot}", handler.serveRunSnapshot)
		mux.HandleFunc("GET /v1/keys", api.listKeys)
		mux.HandleFunc("GET /v1/cache", handler.serveCache)
		mux.HandleFunc("GET /v1/cache/{ref}", handler.serveCache)
		handler.Handler = authenticated(options.Keys, mux)
	}

	if api.workers.needsDocuments(api.planning.Compaction) {
		cache, err := api.openDocuments(config)
		if err != nil {
			return nil, fmt.Errorf("open planner cache: %w", err)
		}

		api.documents, handler.documents = cache, cache
	}

	return handler, nil
}

func (gateway *router) logLookup(req *http.Request, resource string) apikey.Entry {
	entry, ok := req.Context().Value(identityKey{}).(apikey.Entry)
	if ok && gateway.options.Logger != nil {
		activity := requestLog{logger: gateway.options.Logger, username: entry.Username, keyName: entry.Name}
		activity.printf("#%d %s", gateway.requests.Add(1), resource)
	}

	return entry
}

func (gateway *router) listKeys(out http.ResponseWriter, req *http.Request) {
	owner := gateway.logLookup(req, "keys")
	entries, err := gateway.options.Keys.ListFor(owner)
	if err != nil {
		writeError(out, http.StatusServiceUnavailable, "API key vault unavailable")
		return
	}

	now := time.Now()
	data := make([]apikey.Metadata, 0, len(entries))
	for _, entry := range entries {
		data = append(data, entry.Metadata(now))
	}

	out.Header().Set("Content-Type", "application/json")
	json.NewEncoder(out).Encode(map[string]any{
		"object": "list",
		"data":   data,
	})
}

func normalizeResponsesEffort(body map[string]json.RawMessage) error {
	alias := body["reasoning_effort"]
	if alias == nil {
		return nil
	}

	delete(body, "reasoning_effort")
	if string(alias) == "null" {
		return nil
	}

	var reasoning map[string]json.RawMessage
	if raw := body["reasoning"]; raw != nil && json.Unmarshal(raw, &reasoning) != nil {
		return errors.New("reasoning must be an object")
	}

	if effort := reasoning["effort"]; effort != nil && string(effort) != "null" {
		var native, flat string
		if json.Unmarshal(effort, &native) != nil || json.Unmarshal(alias, &flat) != nil || native != flat {
			return errors.New("conflicting reasoning.effort and reasoning_effort")
		}

		return nil
	}

	if reasoning == nil {
		reasoning = make(map[string]json.RawMessage)
	}

	reasoning["effort"] = alias
	body["reasoning"], _ = json.Marshal(reasoning)
	return nil
}

func (gateway *router) route(out http.ResponseWriter, req *http.Request) {
	api := strings.TrimPrefix(req.URL.Path, "/v1/")
	settings := gateway.workers.runtime
	input := http.MaxBytesReader(out, req.Body, int64(settings.RequestBytes))
	entry, _ := req.Context().Value(identityKey{}).(apikey.Entry)
	activity := requestLog{ResponseWriter: out, logger: gateway.options.Logger, stage: "input", stats: gateway.workers.stats}
	activity.username = entry.Username
	activity.metricBytes = int(settings.MetricBytes)
	activity.keyName = entry.Name
	activity.id = gateway.requests.Add(1)
	activity.start = time.Now()
	activity.stats.begin()
	defer activity.finish(req.Context())
	out = &activity

	data, err := io.ReadAll(input)
	if err != nil {
		writeError(out, http.StatusRequestEntityTooLarge, fmt.Sprintf("cannot read request; limit is %d bytes", settings.RequestBytes))
		return
	}

	var body map[string]json.RawMessage
	if json.Unmarshal(data, &body) != nil || body == nil {
		writeError(out, http.StatusBadRequest, "expected a JSON object")
		return
	}

	if api == ResponsesAPI {
		if err := normalizeResponsesEffort(body); err != nil {
			writeError(out, http.StatusBadRequest, err.Error())
			return
		}
	}

	task, needs, err := gateway.workers.rules.inspectTask(api, body)
	if err != nil && !(errors.Is(err, errMissingUser) && gateway.workers.planner != nil && pendingHandoff(api, body)) {
		writeError(out, http.StatusBadRequest, err.Error())
		return
	}

	ctx, cancel := context.WithTimeout(req.Context(), time.Duration(settings.RequestTimeout))
	defer cancel()
	if entry.ID != "" {
		ids := req.Header.Values(ProgressIDHeader)
		if len(ids) > 1 || (len(ids) == 1 && !progressID.MatchString(ids[0])) {
			writeError(out, http.StatusBadRequest, ProgressIDHeader+" must be a single UUID")
			return
		}

		progress := gateway.track(entry.ID, api, req.Header.Get(ProgressIDHeader), activity.start)
		defer gateway.progress.Delete(progress.id)
		ctx = context.WithValue(ctx, progressKey{}, &progress.main)
	}

	needs.identity = entry.ID
	var control planControl
	if gateway.workers.planner != nil {
		control, err = gateway.control(api, body, req, entry.ID, task.user)
		if err != nil {
			if errors.Is(err, documents.ErrMissing) {
				activity.continuationGone("conversation checkpoint unavailable", gateway.planning.ContinuationMessage)
			} else {
				writeError(out, http.StatusBadRequest, err.Error())
			}
			return
		}
	} else if req.Header.Get(ResumeHeader) != "" {
		activity.continuationGone("planner disabled", gateway.planning.ContinuationMessage)
		return
	}

	needs.direct = req.Header.Get(RunHeader) == directFlow
	if err := gateway.selectWorkflow(req, api, body, task, &needs, &control); err != nil {
		writeError(out, http.StatusBadRequest, err.Error())
		return
	}
	planRequest := control.workflow != "" || gateway.workers.planner != nil && needs.choices == nil && !needs.direct && (control.resumeID != "" ||
		(gateway.planning.Mode == toolsMode && planningRequest(api, body)) ||
		(gateway.planning.Mode == adaptiveMode && pendingHandoff(api, body)))
	var selected reservation
	if !planRequest {
		var status int
		selected, status, err = gateway.assign(ctx, api, body, task, &needs, &activity)
		if selected.work != "" {
			out.Header().Set(WorkloadHeader, string(selected.work))
		}

		if needs.category != "" {
			out.Header().Set(CategoryHeader, needs.category)
		}

		if err != nil {
			if req.Context().Err() == nil {
				gateway.writeRouteError(&activity, status, err)
			}

			return
		}

		control.work, control.workflow, control.category = selected.work, selected.workflow, needs.category
		planRequest = selected.release == nil && control.workflow != "" && control.workflow != directFlow
		if control.workflow != "" {
			out.Header().Set(WorkflowHeader, control.workflow)
		}
	}

	if !planRequest && (control.concurrent != 0 || control.queued != nil) {
		selected.release()
		writeError(out, http.StatusBadRequest, "task limits require a named workflow")
		return
	}

	if planRequest {
		release, ok := gateway.registry.admit(entry.ID)
		if !ok {
			writeError(out, http.StatusTooManyRequests, "active workflow limit reached")
			return
		}
		defer release()
		if needs.choices != nil && catalogWorkflow(control.workflow) {
			activity.stage = "workflow"
			turn, status, err := gateway.runCatalogWorkflow(ctx, entry, needs.choices, control.workflow, task, &activity)
			if err != nil {
				gateway.writeRouteError(&activity, status, err)
				return
			}

			sendPlan(out, api, string(body["stream"]) == "true", turn)
			return
		}

		needs.choices = nil
		activity.stage = plannerPool
		turn, status, err := gateway.plan(ctx, api, body, needs, &activity, control)
		if status == http.StatusGone && control.resumeID == "" && *gateway.planning.RedeliverInterrupted && pendingHandoff(api, body) {
			if saved, ok := gateway.undelivered(entry.ID, api, body, control, &activity); ok {
				turn, err = saved, nil
			}
		}

		if err == nil && activity.deliveryID != "" {
			gateway.deliverContinuation(req, entry.ID, api, body, control, &activity, turn)
			return
		}

		if req.Context().Err() != nil {
			return
		}

		if activity.status != 0 {
			if err != nil {
				gateway.planStreamError(&activity, api, status, err)
				return
			}

			writePlanBody(out, api, true, turn)
			return
		}

		if err != nil {
			if status == http.StatusGone {
				reason := "tool continuation unavailable"
				if control.resumeID != "" {
					reason = "checkpoint unavailable"
				}

				if errors.Is(err, errContinuationClaim) {
					reason = errContinuationClaim.Error()
				} else if errors.Is(err, errWorkflowChanged) {
					reason = errWorkflowChanged.Error()
				}

				activity.continuationGone(reason, gateway.planning.ContinuationMessage)
				return
			}

			var failure *routeFailure
			var limit *completionLimitError
			switch {
			case errors.As(err, &limit):
				activity.plannerError = fmt.Sprintf("%s round=%d", limit.reason, activity.planRound)
				out.Header().Set(EndpointHeader, limit.worker.Name)
				out.Header().Set(PoolHeader, limit.worker.Pool)
				out.Header().Set("Content-Type", "application/json")
				out.WriteHeader(status)
				json.NewEncoder(out).Encode(map[string]any{"error": map[string]string{
					"type":    "gateway_error",
					"code":    completionLimitCode,
					"message": limit.Error(),
				}})
				return
			case errors.As(err, &failure):
				activity.plannerError = failure.reason
				if failure.endpoint != "" {
					out.Header().Set(EndpointHeader, failure.endpoint)
					out.Header().Set(PoolHeader, failure.pool)
				}
			}

			gateway.writeRouteError(&activity, status, err)
			return
		}

		sendPlan(out, api, string(body["stream"]) == "true", turn)
		return
	}

	attempt := 1
	for {
		activity.stage = "budget"
		request, status, err := gateway.preflight(ctx, &selected, &needs, body, nil, &activity)
		out.Header().Set(EndpointHeader, selected.worker.Name)
		out.Header().Set(PoolHeader, selected.worker.Pool)
		if err != nil {
			var failure *routeFailure
			if errors.As(err, &failure) {
				activity.plannerError = failure.reason
			}

			gateway.writeRouteError(&activity, status, err)
			return
		}

		if api == ChatAPI && !selected.worker.Exceptional {
			selected.limits, err = gateway.workers.responseLimits(selected, selected.worker)
			if err != nil {
				selected.release()
				writeError(out, http.StatusInternalServerError, "response loop rule failed")
				return
			}
		}

		stall := gateway.forward(ctx, out, request, needs, selected, &activity)
		if stall == nil {
			return
		}

		if errors.Is(stall, errInsufficientQuota) {
			if err := gateway.retryQuota(ctx, &selected, &needs, &activity, stall); err != nil {
				gateway.writeRouteError(&activity, http.StatusServiceUnavailable, err)
				return
			}

			continue
		}

		next, status, err := gateway.afterStall(ctx, selected, attempt, stall, &needs, &activity)
		if err == stall {
			if err == errResponseLoop {
				gateway.workers.rememberLoop(needs, selected.limits.RetryWindow)
			}

			code, _ := stallKind(err)
			out.Header().Set("Content-Type", "application/json")
			out.WriteHeader(status)
			json.NewEncoder(out).Encode(map[string]any{"error": map[string]string{
				"type":    "gateway_error",
				"code":    code,
				"message": err.Error(),
			}})
			return
		}

		if err != nil {
			gateway.writeRouteError(&activity, status, err)
			return
		}

		selected = next
		attempt++
	}
}

func (activity *requestLog) continuationGone(reason, message string) {
	activity.stage = plannerPool
	activity.plannerError = reason
	activity.Header().Set(WorkloadHeader, plannerPool)
	activity.Header().Set(PoolHeader, plannerPool)
	activity.Header().Set("Content-Type", "application/json")
	activity.WriteHeader(http.StatusGone)
	json.NewEncoder(activity).Encode(map[string]any{"error": map[string]any{
		"type":      "invalid_request_error",
		"code":      "planner_continuation_unavailable",
		"retryable": false,
		"message":   message,
	}})
}

func (settings Runtime) quotaError() map[string]any {
	return map[string]any{
		"type":      quotaCode,
		"code":      quotaCode,
		"retryable": false,
		"message":   *settings.QuotaMessage,
	}
}

func (gateway *router) writeRouteError(out *requestLog, status int, err error) {
	if errors.Is(err, errInsufficientQuota) {
		if out.plannerError == "" {
			out.plannerError = quotaCode
		}

		out.Header().Set("Content-Type", "application/json")
		out.WriteHeader(gateway.workers.runtime.QuotaStatus)
		json.NewEncoder(out).Encode(map[string]any{"error": gateway.workers.runtime.quotaError()})
		return
	}

	if status == http.StatusRequestEntityTooLarge {
		out.Header().Set("Content-Type", "application/json")
		out.WriteHeader(status)
		json.NewEncoder(out).Encode(map[string]any{"error": map[string]string{
			"type":    "invalid_request_error",
			"code":    "context_length_exceeded",
			"message": strings.ReplaceAll(gateway.planning.Compaction.OverflowMessage, "{error}", err.Error()),
		}})
		return
	}

	var busy *capacityError
	if errors.As(err, &busy) {
		gateway.workers.stats.busyResponse()
		delay := time.Duration(gateway.workers.runtime.RetryAfter)
		seconds := 1 + int64((delay-1)/time.Second)
		out.plannerError = fmt.Sprintf("%s pool=%s", busy.reason, busy.pool)
		out.Header().Set(PoolHeader, busy.pool)
		out.Header().Set("Retry-After", fmt.Sprint(seconds))
		out.Header().Set("Content-Type", "application/json")
		out.WriteHeader(gateway.workers.runtime.BusyStatus)
		json.NewEncoder(out).Encode(map[string]any{"error": map[string]any{
			"type":                "gateway_error",
			"code":                capacityCode,
			"retryable":           true,
			"retry_after_seconds": seconds,
			"reason":              busy.reason,
			"pool":                busy.pool,
			"message":             busy.Error(),
		}})
		return
	}

	writeError(out, status, err.Error())
}

type reservation struct {
	workflow   string
	compacting bool
	worker     Endpoint
	work       Workload
	facts      requestFacts
	queueAPI   string
	watchRetry *watchRetry
	limits     LoopLimits
	prefix     historyKey
	release    func()
}

func (gateway *router) assign(ctx context.Context, api string, body map[string]json.RawMessage, task taskInput, needs *requirements, activity *requestLog) (reservation, int, error) {
	activity.stage = "classify"
	classifyStart := time.Now()
	queueFacts := requestFacts{API: api, Vision: needs.vision, Effort: needs.effort}
	facts := queueFacts
	if activity.component {
		api = ChatAPI
		facts.API = api
	}

	history := gateway.historyFor(needs.identity)
	classifierInput := history.prepare(api, task)
	if !activity.component && !needs.direct {
		classifierInput.choices = needs.choices
	}

	needs.match = classifierInput.match
	selected := reservation{facts: facts, queueAPI: queueFacts.API, prefix: classifierInput.key, workflow: needs.workflow}
	if needs.targetPool != "" {
		selected.work = Workload(needs.targetPool)
		return gateway.reserveAnswer(ctx, body, needs, activity, selected, 0)
	}

	work := needs.workload
	if work == "" && activity.component {
		routes := gateway.planning.RoleRoutes
		if gateway.registry != nil && gateway.registry.definitions[needs.workflow] != nil {
			routes = gateway.registry.definitions[needs.workflow].RoleRoutes
		}
		work = routes[needs.role]
	}
	var err error
	if work == "" && !needs.classifierRoute && gateway.registry != nil && gateway.registry.workload.Enabled() {
		work, err = gateway.registry.workload.Decide(gateway.clues(queueFacts.API, task, body, needs, activity.component))
		if err != nil {
			return reservation{}, http.StatusInternalServerError, errors.New("workload rule failed")
		}
	}
	var classifier Endpoint
	releaseClassifier := func() {}
	activity.classifyInput = "rule"
	cache := needs.identity != "" && gateway.registry != nil && *gateway.registry.CacheWorkloads && classifierInput.choices == nil
	if work == "" && !needs.classifierRoute && cache && classifierInput.mode == "replay" && classifierInput.facts == queueFacts && classifierInput.work != "" {
		work = classifierInput.work
		activity.classifyInput = "cached"
	}

	if work == "" || gateway.workers.rules.category != nil || api == ChatAPI && gateway.workers.exceptional != nil {
		classifier, releaseClassifier, err = gateway.workers.acquireClassifier(ctx, queueFacts)
		if err != nil && ctx.Err() != nil {
			return reservation{}, http.StatusRequestTimeout, ctx.Err()
		}

		if errors.Is(err, ErrBusy) || errors.Is(err, errInsufficientQuota) {
			return reservation{}, http.StatusServiceUnavailable, err
		}

		if err != nil {
			return reservation{}, http.StatusServiceUnavailable, errors.New("no enabled classifier")
		}

		activity.classifier = classifier.Name
	}

	var failed *quotaRetry
	decide := func(run func() error) error {
		for {
			cause := run()
			if !errors.Is(cause, errInsufficientQuota) {
				return cause
			}

			gateway.workers.coolQuota(classifier.Name)
			releaseClassifier()
			if failed == nil {
				failed = &quotaRetry{rejected: make(map[string]bool)}
			}

			failed.rejected[classifier.Name] = true
			retry := requirements{retry: !classifier.IsClassifier(), quotaRetry: failed}
			next, release, err := gateway.workers.acquireWorker(ctx, Classification, ChatAPI, queueFacts, retry)
			if err != nil {
				releaseClassifier = func() {}
				return cause
			}

			classifier, releaseClassifier = next, release
			activity.classifier = next.Name
		}
	}

	routeTask := needs.category == "" && (gateway.workers.rules.category != nil || gateway.workers.policy.route.Enabled())
	var input categoryFacts
	if routeTask {
		input = categoryFacts{
			requestFacts: queueFacts, Label: string(work), Text: userRequest(task.user),
			Role: needs.role, Component: activity.component, Tools: hasToolEntries(body["tools"]) || hasToolEntries(body["functions"]),
		}
	}

	category := func() error {
		result, err := gateway.workers.taskCategory(ctx, classifier, classifierInput.mode, &input, activity)
		needs.category = result
		return err
	}
	if routeTask && needs.categoryStep != nil && gateway.workers.rules.category != nil {
		err = decide(category)
		if pool := needs.categoryStep.CategoryPool(needs.category); pool != "" {
			needs.targetPool, work = pool, Workload(pool)
			activity.classifyInput = "category"
		}
	}

	classify := err == nil && work == ""
	if classify {
		activity.classifyInput = classifierInput.mode
		workload := func() error {
			result, err := gateway.workers.classify(ctx, classifier, classifierInput, facts, activity)
			work = result
			return err
		}
		err = decide(workload)
		if (err == errClassifierContext || err == errClassifierLength || retryNPUDecision(err)) && ctx.Err() == nil {
			releaseClassifier()
			retryPool := gateway.workers.retry.Name
			if activity.logger != nil {
				activity.printf("#%d classify classifier=%q classify_input=%s reason=%q retry=local_%s",
					activity.id,
					classifier.Name,
					classifierInput.mode,
					err.Error(),
					retryPool)
			}

			classifier, releaseClassifier, err = gateway.workers.acquireWorker(ctx, Classification, ChatAPI, queueFacts, requirements{retry: true})
			if err != nil && ctx.Err() != nil {
				return reservation{}, http.StatusRequestTimeout, ctx.Err()
			}

			if err != nil {
				activity.classifyError = "no local " + retryPool + " Chat worker for classification"
				if errors.Is(err, ErrBusy) {
					activity.classifyError = "local " + retryPool + " classifiers are temporarily unavailable"
					return reservation{}, http.StatusServiceUnavailable, err
				}

				return reservation{}, http.StatusServiceUnavailable, errors.New(activity.classifyError)
			}

			activity.classifier = classifier.Name
			gateway.workers.notePrefill(classifier.Name, "", historyKey{})
			err = decide(workload)
		}
	}

	if choices := classifierInput.choices; err == nil && choices != nil && choices.selected != "" {
		releaseClassifier()
		name := choices.selected
		if flow := gateway.registry.definitions[name]; flow != nil && flow.Steps[0].Type == directFlow {
			selection, err := flow.resolveInputs(nil)
			if err != nil {
				return reservation{}, http.StatusInternalServerError, err
			}

			step := flow.Steps[0]
			needs.choices = nil
			needs.direct, needs.workflow, needs.workload = true, name, step.Workload
			needs.targetPool, needs.classifierRoute = step.TargetPool(selection.pools), selection.classify
			return gateway.assign(ctx, api, body, task, needs, activity)
		}

		return reservation{workflow: name}, 0, nil
	}

	var preference RoutePreference
	if err == nil && routeTask {
		input.Label = string(work)
		if needs.category == "" {
			err = decide(category)
		}

		if err == nil {
			preference, err = gateway.workers.policy.route.Decide(routeFacts{input, needs.category})
			if err != nil {
				err = classifierError("task routing rule failed")
			}
		}

		if len(preference.Prefer) != 0 {
			needs.route = &preference
		}
	}

	if err != nil {
		releaseClassifier()
		activity.classifyError = "classifier request failed"
		if errors.Is(err, errInsufficientQuota) {
			activity.classifyError = quotaCode
		} else if failure, ok := err.(classifierError); ok {
			activity.classifyError = failure.Error()
		}

		return reservation{}, http.StatusBadGateway, err
	}

	if classify {
		if cache {
			classifierInput.work, classifierInput.facts = work, queueFacts
		}
		history.remember(classifierInput)
	}
	var workflow string
	if needs.direct {
		workflow = directFlow
		if needs.workflow != "" {
			workflow = needs.workflow
		}
	} else if !activity.component && (needs.choices != nil || gateway.workers.planner != nil && (gateway.planning.Mode == adaptiveMode || preference.Workflow != "")) {
		if needs.choices != nil && preference.Workflow == "" {
			preference.Workflow = needs.choices.chat
		}

		workflow = gateway.planning.workflow(work, task, body, preference.Workflow)
		var definition *compiledWorkflow
		if gateway.registry != nil {
			if gateway.registry.disabled[workflow] || gateway.workers.planner == nil && gateway.registry.definitions[workflow] == nil {
				workflow = directFlow
			}

			if gateway.registry.definitions[workflow] != nil {
				definition = gateway.activeWorkflow(workflow, gateway.clues(api, task, body, needs, false))
				if definition == nil {
					workflow = directFlow
				}
			}
		}
		if definition != nil && definition.Steps[0].Type == directFlow {
			step := definition.Steps[0]
			selection, err := definition.resolveInputs(nil)
			if err != nil {
				releaseClassifier()
				return reservation{}, http.StatusInternalServerError, err
			}

			if selection.classify && !classify {
				releaseClassifier()
				needs.direct, needs.workflow, needs.classifierRoute = true, workflow, true
				needs.workload = ""
				return gateway.assign(ctx, api, body, task, needs, activity)
			}

			if target := step.TargetPool(selection.pools); target != "" {
				releaseClassifier()
				needs.targetPool = target
				selected.work, selected.workflow = Workload(target), workflow
				return gateway.reserveAnswer(ctx, body, needs, activity, selected, time.Since(classifyStart))
			}

			if label := step.Workload; label != "" {
				work = label
			}
		} else if workflow != directFlow {
			releaseClassifier()
			return reservation{work: work, workflow: workflow}, 0, nil
		}
	}

	if api == ChatAPI && gateway.workers.exceptional != nil {
		judge := func() error {
			input := classifierFacts{facts, classifier.Name, classifierInput.mode, "judge"}
			return gateway.workers.evaluateEscalation(ctx, classifier, input, body["messages"], task.user, work, needs)
		}
		if err := decide(judge); err != nil && !errors.Is(err, errInsufficientQuota) {
			releaseClassifier()
			return reservation{}, http.StatusInternalServerError, errors.New("exceptional routing rule failed")
		}
	}

	releaseClassifier()
	selected.work, selected.workflow = work, workflow
	return gateway.reserveAnswer(ctx, body, needs, activity, selected, time.Since(classifyStart))
}

func (gateway *router) reserveAnswer(ctx context.Context, body map[string]json.RawMessage, needs *requirements, activity *requestLog, selected reservation, classification time.Duration) (reservation, int, error) {
	activity.stage = "route"
	queueFacts := selected.facts
	queueFacts.API = selected.queueAPI
	worker, release, err := gateway.workers.acquireWorker(ctx, selected.work, selected.facts.API, queueFacts, *needs)
	if err != nil && ctx.Err() != nil {
		return selected, http.StatusRequestTimeout, ctx.Err()
	}

	if err != nil {
		return selected, http.StatusServiceUnavailable, err
	}

	if worker.Exceptional {
		if needs.promotedLabel != "" {
			selected.work = needs.promotedLabel
		}

		if needs.escalation == "" {
			needs.escalation = "overflow"
		}
	} else if needs.escalation != "" {
		needs.escalation += "_deferred"
	}

	needs.effort = worker.mappedEffort(needs.effort)
	if activity.logger != nil {
		activity.selected(selected.facts.API, selected.work, worker, *needs, classification, body)
	}

	selected.worker, selected.release = worker, release
	return selected, 0, nil
}

func (gateway *router) retryQuota(ctx context.Context, selected *reservation, needs *requirements, activity *requestLog, cause error) error {
	previous := selected.worker.Name
	if needs.quotaRetry == nil {
		needs.quotaRetry = &quotaRetry{rejected: make(map[string]bool), overflow: !needs.planning || activity.component}
	}

	needs.quotaRetry.rejected[previous] = true
	next, err := gateway.workers.reselect(ctx, *selected, *needs)
	if err != nil {
		if errors.Is(err, ErrUnsupported) || errors.Is(err, errInsufficientQuota) {
			return cause
		}

		return err
	}

	if activity.logger != nil {
		activity.printf("#%d quota_retry previous=%q pool=%q endpoint=%q",
			activity.id,
			previous,
			next.worker.Pool,
			next.worker.Name)
	}

	*selected = next
	selected.limits = LoopLimits{}
	needs.effort = next.worker.mappedEffort(next.facts.Effort)
	return nil
}

func (gateway *router) forward(ctx context.Context, out http.ResponseWriter, request generationRequest, needs requirements, selected reservation, activity *requestLog) (stall error) {
	defer selected.release()
	worker := selected.worker
	api, body := request.api, request.body
	reads := request.reads

	activity.stage = "upstream"
	activity.usage = nil
	if gateway.options.RequestUsage && api == ChatAPI {
		requestStreamUsage(body)
	}

	start := time.Now()
	response, err := gateway.postGeneration(ctx, selected, api, body, request.budget.limit, activity)
	if errors.Is(err, ErrBusy) {
		gateway.writeRouteError(activity, http.StatusServiceUnavailable, err)
		return nil
	}

	defer func() {
		if errors.Is(stall, errInsufficientQuota) || activity.quotaFailed {
			gateway.workers.coolQuota(worker.Name)
		}

		if ctx.Err() != context.Canceled {
			success := ctx.Err() == nil && activity.status == http.StatusOK && activity.stage == "upstream" &&
				activity.answerSeen && !activity.incomplete
			gateway.workers.recordResponse(worker, time.Since(start), success)
		}

		gateway.workers.stats.generation(worker.Name, worker.Pool, start, activity.usage)
	}()

	if errors.Is(err, errInsufficientQuota) {
		return err
	}

	if err == errReasoningStalled {
		activity.stage = "reasoning_watchdog"
		return err
	}

	if err == errResponseLoop {
		activity.stage = "response_loop"
		return err
	}

	if err != nil {
		gateway.writeRouteError(activity, http.StatusBadGateway, err)
		return
	}

	defer response.Body.Close()
	streaming := strings.HasPrefix(response.Header.Get("Content-Type"), "text/event-stream")
	activity.progress = nil
	if tracked, ok := response.Body.(*progressBody); ok {
		activity.progress = tracked.task
	}

	var source io.Reader = response.Body
	if response.StatusCode >= http.StatusBadRequest || response.StatusCode == http.StatusOK {
		var failure providerFailure
		limit := int64(gateway.workers.runtime.ErrorBytes)
		if streaming && response.StatusCode == http.StatusOK {
			failure, source = readStreamFailure(source, limit)
		} else if response.StatusCode != http.StatusOK || response.ContentLength <= limit {
			failure, source = readProviderFailure(source, limit)
		}

		if response.StatusCode == http.StatusPaymentRequired || failure.insufficientQuota() {
			return errInsufficientQuota
		}
	}

	checkReads := reads != nil && response.StatusCode == http.StatusOK
	if checkReads && !streaming {
		limit := int64(gateway.workers.runtime.ReplyBytes)
		data, err := io.ReadAll(io.LimitReader(source, limit+1))
		if err != nil {
			writeError(out, http.StatusBadGateway, "cannot read upstream response")
			return
		}

		if int64(len(data)) > limit {
			writeError(out, http.StatusBadGateway, "tool response exceeds runtime.reply_bytes")
			return
		}

		if replacement := reads.inspect(data, activity); replacement != nil {
			var updated []byte
			if activity.deniedCalls() == 0 {
				updated = reads.replaceTools(data, replacement.ToolCalls)
			}

			if updated == nil {
				activity.observe(data, nil)
				sendPlan(out, api, false, *replacement)
				return
			}

			data = updated
		}

		source = bytes.NewReader(data)
	}

	for _, name := range []string{"Content-Type", "Cache-Control", "Retry-After", "X-Request-ID"} {
		if needs.identity != "" && name == "Cache-Control" {
			continue
		}

		if value := response.Header.Get(name); value != "" {
			out.Header().Set(name, value)
		}
	}

	out.WriteHeader(response.StatusCode)
	var dest io.Writer = out
	if streaming {
		dest = streamWriter{out}
	}

	if streaming && checkReads {
		reads.limit = int(gateway.workers.runtime.ReplyBytes)
		err = reads.relayStream(dest, source, activity)
	} else {
		err = activity.relay(dest, source, streaming)
	}

	if err != nil {
		activity.stage = "interrupted"
		panic(http.ErrAbortHandler)
	}

	if needs.identity != "" && !worker.Exceptional && response.StatusCode == http.StatusOK {
		gateway.workers.notePrefill(worker.Name, needs.identity, selected.prefix)
	}

	return nil
}

func (worker Endpoint) prepare(api string, body map[string]json.RawMessage, requested string) error {
	body["model"], _ = json.Marshal(worker.Model)
	if requested != "" && len(worker.ReasoningEfforts) > 0 {
		worker.ReasoningEffort = requested
	}

	fixed := worker.FixedReasoningEffort != ""
	if !fixed && worker.ReasoningEffort == "" {
		return nil
	}

	if api == ChatAPI {
		if fixed {
			delete(body, "reasoning_effort")
		} else {
			body["reasoning_effort"], _ = json.Marshal(worker.ReasoningEffort)
		}

		return nil
	}

	var reasoning map[string]json.RawMessage
	if raw := body["reasoning"]; raw != nil && json.Unmarshal(raw, &reasoning) != nil {
		return errors.New("reasoning must be an object")
	}

	if fixed {
		delete(reasoning, "effort")
		if len(reasoning) == 0 {
			delete(body, "reasoning")
			return nil
		}
	} else {
		if reasoning == nil {
			reasoning = make(map[string]json.RawMessage)
		}

		reasoning["effort"], _ = json.Marshal(worker.ReasoningEffort)
	}

	body["reasoning"], _ = json.Marshal(reasoning)
	return nil
}

type streamWriter struct{ http.ResponseWriter }

func (stream streamWriter) Write(data []byte) (int, error) {
	written, err := stream.ResponseWriter.Write(data)
	if err == nil {
		err = http.NewResponseController(stream.ResponseWriter).Flush()
	}

	return written, err
}

func writeError(out http.ResponseWriter, status int, message string) {
	out.Header().Set("Content-Type", "application/json")
	out.WriteHeader(status)
	json.NewEncoder(out).Encode(map[string]any{"error": map[string]string{
		"message": message,
		"type":    "gateway_error",
	}})
}
