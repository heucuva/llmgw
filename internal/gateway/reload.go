package gateway

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/heucuva/llmgw/internal/npu"
)

type ProfileChange struct {
	State      string   `json:"state"`
	Fields     []string `json:"fields,omitempty"`
	ClearCache bool     `json:"clear_cache,omitempty"`
	Revision   string   `json:"-"`
}

func (config Config) Fingerprint() string {
	data, _ := json.Marshal(config)
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func effectiveProfile(config Config) map[string]json.RawMessage {
	config.ExplicitDefaults = true
	config.templates = nil
	var fields map[string]json.RawMessage
	json.Unmarshal(planJSON(config.fileSettings()), &fields)
	for _, section := range []string{"rules", "runtime"} {
		var entries map[string]json.RawMessage
		json.Unmarshal(fields[section], &entries)
		delete(fields, section)
		for name, value := range entries {
			fields[section+"."+name] = value
		}
	}

	return fields
}

func (model Model) plannerBinding() string {
	return string(planJSON([]string{model.BaseURL, model.Model, model.KeyEnv, model.PlanningAPI}))
}

func profileDiff(current, next Config) ProfileChange {
	before, after := effectiveProfile(current), effectiveProfile(next)
	var change ProfileChange
	for name := range before {
		if _, exists := after[name]; !exists {
			after[name] = nil
		}
	}

	for name, value := range after {
		if bytes.Equal(value, before[name]) {
			continue
		}

		change.Fields = append(change.Fields, name)
		switch name {
		case "runtime.cli_responses", "runtime.cli_show_route", "runtime.status_json", "runtime.status_costs", "runtime.status_watch",
			"runtime.cache_json", "runtime.cache_documents", "runtime.npu_tokens", "runtime.npu_port",
			"runtime.workflow_directory", "runtime.workflow_output", "runtime.workflow_debug",
			"rules.queue", "runtime.profile_interval", "runtime.progress_interval", "runtime.profile_indent", "runtime.help_width", "runtime.probe_timeout",
			"runtime.console_bytes", "runtime.console_key_bytes", "runtime.refresh_interval", "runtime.refresh_timeout", "runtime.scroll_margin":
		case "listen", "api_keys", "admin", "runtime.quiet", "runtime.request_usage", "runtime.workflow_team",
			"runtime.header_bytes", "runtime.header_timeout", "runtime.read_timeout", "runtime.idle_timeout", "runtime.ollama_binary":
			change.State = "restart"
		default:
			if change.State == "" {
				change.State = "pending"
			}
		}
	}

	slices.Sort(change.Fields)
	if planner := current.Pool(plannerPool); planner != nil && !planner.Disabled {
		updated := next.Pool(plannerPool)
		change.ClearCache = updated == nil || updated.Disabled || slices.Contains(change.Fields, "planner_cache")
		for _, model := range current.Models {
			other := next.Model(model.Name)
			if other == nil || other.plannerBinding() != model.plannerBinding() {
				change.ClearCache = true
				break
			}
		}

		if change.ClearCache && current.PlannerCache.Persists() {
			change.State = "restart"
		}
	}

	return change
}

func configuredPool(config Config, services map[string]*npu.Service) (*pool, error) {
	ledger, err := newCostLedger(config.WithPools())
	if err != nil {
		return nil, err
	}

	workers := newPool(config)
	workers.stats.costs = ledger
	for index := range workers.classifiers.slots {
		classifier := &workers.classifiers.slots[index].worker
		if classifier.NPU == nil {
			continue
		}

		classifier.managed = services[classifier.Name]
		if classifier.managed == nil {
			return nil, fmt.Errorf("managed classifier %q has not been started", classifier.Name)
		}

		classifier.Model = classifier.managed.Name()
	}

	return workers, nil
}

func (handler *Handler) stage(next Config, revision string) ProfileChange {
	change := profileDiff(handler.config, next)
	handler.mu.Lock()
	defer handler.mu.Unlock()
	if change.State != "" {
		change.Revision = revision
		handler.change = change
		return change
	}

	if slices.Contains(change.Fields, "rules.queue") {
		policy, _ := next.Rules.withDefaults().compile()
		handler.router.workers.updateQueue(policy)
	}

	handler.config = next
	handler.router.options.Fingerprint = next.Fingerprint()
	handler.change = ProfileChange{}
	return change
}

func (handler *Handler) beginDrain(revision string) <-chan struct{} {
	handler.mu.Lock()
	defer handler.mu.Unlock()
	if handler.change.Revision != revision || (handler.change.State != "pending" && handler.change.State != "failed") {
		return nil
	}

	handler.change.State = "draining"
	handler.drained = make(chan struct{})
	if handler.active == 0 {
		close(handler.drained)
	}

	return handler.drained
}

func (handler *Handler) endDrain(success bool) {
	handler.mu.Lock()
	defer handler.mu.Unlock()
	handler.drained = nil
	if success {
		handler.change = ProfileChange{}
	} else {
		handler.change.State = "failed"
	}
}

type membership struct{ pool, model string }

func (workers *pool) memberships() map[membership]*slot {
	entries := make(map[membership]*slot)
	for _, group := range workers.groups() {
		for index := range group.slots {
			entry := &group.slots[index]
			entries[membership{group.Name, entry.worker.Name}] = entry
		}
	}

	return entries
}

func (workers *pool) inherit(old *pool) {
	costs := workers.stats.costs
	if workers.runtime.StatusMinutes == old.runtime.StatusMinutes && workers.runtime.LatencySamples == old.runtime.LatencySamples {
		workers.stats = old.stats
	} else {
		workers.stats.start = time.Now()
	}

	workers.stats.inheritCosts(old.stats, costs)
	if workers.escalated != nil && old.escalated != nil {
		workers.escalated = old.escalated
	}

	workers.loopRetries = old.loopRetries
	previous := old.memberships()
	sources := make(map[*cooldown]map[*cooldown]bool)
	for member, entry := range workers.memberships() {
		original := previous[member]
		if original == nil {
			continue
		}

		worker, priorWorker := &entry.worker, original.worker
		if worker.latency != nil && priorWorker.latency != nil && workers.runtime.FastestSamples == old.runtime.FastestSamples &&
			worker.Target == priorWorker.Target && worker.planningAPI == priorWorker.planningAPI &&
			worker.ReasoningEffort == priorWorker.ReasoningEffort && worker.FixedReasoningEffort == priorWorker.FixedReasoningEffort &&
			worker.ChatToolReasoningEffort == priorWorker.ChatToolReasoningEffort &&
			maps.Equal(worker.effortMap, priorWorker.effortMap) {
			worker.latency = priorWorker.latency
		}

		timer, prior := entry.cooldown, original.cooldown
		if timer == nil || prior == nil || len(prior.history) == 0 {
			continue
		}

		if sources[timer] == nil {
			sources[timer] = make(map[*cooldown]bool)
		}

		sources[timer][prior] = true
	}

	for timer, inherited := range sources {
		for prior := range inherited {
			timer.history = append(timer.history, prior.history...)
		}

		slices.SortFunc(timer.history, func(left, right *time.Time) int { return left.Compare(*right) })
		if excess := len(timer.history) - timer.limit; excess > 0 {
			timer.history = slices.Clone(timer.history[excess:])
		}
	}
}

func (handler *Handler) replace(next Config, services map[string]*npu.Service) error {
	workers, err := configuredPool(next, services)
	if err != nil {
		return err
	}

	handler.mu.Lock()
	defer handler.mu.Unlock()
	if handler.drained == nil || handler.active != 0 {
		return fmt.Errorf("gateway is not drained")
	}

	api := handler.router
	cache := handler.documents
	registry, err := next.registry()
	if err != nil {
		return err
	}
	planning, _ := next.Planner.compile()
	if !workers.needsDocuments(planning.Compaction) {
		cache = nil
	} else if cache == nil || handler.change.ClearCache {
		cache, err = api.openDocuments(next)
		if err != nil {
			return err
		}
	}

	if cache != handler.documents {
		if err := handler.documents.Close(); err != nil && api.options.Logger != nil {
			api.options.Logger.Print("could not remove retired planner cache")
		}

		api.documents, handler.documents = cache, cache
	}

	workers.inherit(api.workers)
	api.workers = workers
	api.registry = registry
	api.planning = planning
	api.readLoop = next.ReadLoop.withDefaults()
	api.options.NPUs = services
	api.options.Fingerprint = next.Fingerprint()
	api.history = classificationHistory{capacity: workers.runtime.HistoryPrefixes}
	api.users = nil
	handler.config = next
	return nil
}

func (handler *Handler) generate(out http.ResponseWriter, req *http.Request) {
	handler.mu.Lock()
	if handler.drained != nil {
		delay := time.Duration(handler.router.workers.runtime.RetryAfter)
		handler.mu.Unlock()
		out.Header().Set("Retry-After", fmt.Sprint(1+int64((delay-1)/time.Second)))
		writeError(out, http.StatusServiceUnavailable, "gateway is draining for a profile reload; retry shortly")
		return
	}

	handler.active++
	handler.mu.Unlock()
	defer handler.finishRequest()
	handler.router.route(out, req)
}

func (handler *Handler) finishRequest() {
	handler.mu.Lock()
	defer handler.mu.Unlock()
	handler.active--
	if handler.drained != nil && handler.active == 0 {
		close(handler.drained)
	}
}
