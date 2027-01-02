package gateway

import (
	"cmp"
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/heucuva/llmgw/internal/documents"
	"github.com/heucuva/llmgw/internal/units"
)

const (
	statusMinutes = 60
	latencyWindow = 256
)

type QueueStats struct {
	QueueFull     int64 `json:"queue_full"`
	QueueDisabled int64 `json:"queue_disabled"`
	QueueTimeout  int64 `json:"queue_timeout"`
	PoolInactive  int64 `json:"pool_inactive"`
}

type CapacityStats struct {
	QueueStats
	GatewayBusy        int64 `json:"gateway_busy"`
	CapacityRecoveries int64 `json:"capacity_recoveries"`
}

type FileReadStats struct {
	ReadsCached int64 `json:"reads_cached"`
	ReadsMissed int64 `json:"reads_missed"`
	ReadsNative int64 `json:"reads_native"`
	ReadsMerged int64 `json:"reads_merged"`
}

type Status struct {
	Media map[string]MediaStats `json:"media,omitempty"`
	CapacityStats
	FileReadStats
	ProviderAccounts map[string]providerStatus `json:"provider_accounts,omitempty"`
	LocalRuntimes    map[string]string         `json:"local_runtimes,omitempty"`
	Change           ProfileChange             `json:"profile_change,omitzero"`
	Costs            *CostReport               `json:"costs,omitempty"`
	UptimeSeconds    int64                     `json:"uptime_seconds"`
	Active           int                       `json:"active"`
	Completed        int64                     `json:"completed"`
	Failed           int64                     `json:"failed"`
	Canceled         int64                     `json:"canceled"`
	InputTokens      int64                     `json:"input_tokens"`
	OutputTokens     int64                     `json:"output_tokens"`
	MeanMS           float64                   `json:"mean_ms"`
	P95MS            float64                   `json:"p95_ms"`
	FirstOutputMS    float64                   `json:"first_output_ms"`
	OutputRate       float64                   `json:"output_rate"`
	History          []Minute                  `json:"history"`
	Pools            []PoolStatus              `json:"pools"`
	Models           []ModelStatus             `json:"models"`
}

type Minute struct {
	CapacityStats
	FileReadStats
	Time              int64   `json:"time"`
	Cost              float64 `json:"cost,omitempty"`
	Requests          int64   `json:"requests"`
	Failed            int64   `json:"failed"`
	Canceled          int64   `json:"canceled"`
	Calls             int64   `json:"calls"`
	InputTokens       int64   `json:"input_tokens"`
	OutputTokens      int64   `json:"output_tokens"`
	MeanMS            float64 `json:"mean_ms"`
	FirstOutputMS     float64 `json:"first_output_ms"`
	OutputRate        float64 `json:"output_rate"`
	ReasoningWarnings int64   `json:"reasoning_warnings"`
	ReasoningStops    int64   `json:"reasoning_stops"`
	firstSamples      int64
	outputTime        time.Duration
}

type providerStatus struct {
	keyPresent      bool
	Statement       *ProviderStatement `json:"imported_statement,omitempty"`
	State           string             `json:"state"`
	QuotaUntil      time.Time          `json:"quota_until,omitzero"`
	AccessExpiresAt time.Time          `json:"access_expires_at,omitzero"`
	Renewable       bool               `json:"renewable,omitempty"`
}

type PoolStatus struct {
	QueueStats
	Name      string        `json:"name"`
	Strategy  string        `json:"strategy"`
	Capacity  units.Slots   `json:"capacity"`
	Available units.Slots   `json:"available"`
	Active    int           `json:"active"`
	Queued    int           `json:"queued"`
	Members   []ModelStatus `json:"members"`
}

type WarmupStatus struct {
	Samples int  `json:"samples"`
	Target  int  `json:"target"`
	Failed  bool `json:"failed,omitempty"`
	Stale   bool `json:"stale,omitempty"`
}

type ModelStatus struct {
	Protocol          string        `json:"protocol,omitempty"`
	Name              string        `json:"name"`
	Active            int           `json:"active"`
	Capacity          units.Slots   `json:"capacity"`
	Available         units.Slots   `json:"available"`
	Disabled          bool          `json:"disabled,omitempty"`
	Pools             []string      `json:"pools,omitempty"`
	Warmup            *WarmupStatus `json:"warmup,omitempty"`
	Assignments       int64         `json:"assignments"`
	Continuations     int64         `json:"continuations"`
	Retries           int64         `json:"retries"`
	Calls             int64         `json:"calls"`
	ReasoningWarnings int64         `json:"reasoning_warnings"`
	ReasoningStops    int64         `json:"reasoning_stops"`
	MeanMS            float64       `json:"mean_ms"`
	Input             int64         `json:"input_tokens"`
	Output            int64         `json:"output_tokens"`
	OutputRate        float64       `json:"output_rate"`
	outputTime        time.Duration
	lastUsed          time.Time
}

type modelTotals struct {
	ModelStatus
	byPool map[string]*ModelStatus
}

type statistics struct {
	mu           sync.Mutex
	start        time.Time
	totals       Status
	minutes      []Minute
	latencies    []time.Duration
	elapsed      time.Duration
	firstOutput  time.Duration
	firstSamples int64
	outputTime   time.Duration
	models       map[string]*modelTotals
	queues       map[string]QueueStats
	costs        *costLedger
}

func (stats *statistics) configure(settings Runtime) {
	stats.minutes = make([]Minute, settings.StatusMinutes)
	stats.latencies = make([]time.Duration, settings.LatencySamples)
}

func (stats *statistics) begin() {
	stats.mu.Lock()
	defer stats.mu.Unlock()
	if stats.minutes == nil {
		stats.configure(Runtime{}.WithDefaults())
	}

	stats.totals.Active++
}

func (stats *statistics) currentMinute() *Minute {
	if stats.minutes == nil {
		stats.configure(Runtime{}.WithDefaults())
	}

	minute := time.Now().Unix() / 60
	bin := &stats.minutes[minute%int64(len(stats.minutes))]
	if bin.Time != minute*60 {
		*bin = Minute{Time: minute * 60}
	}

	return bin
}

func (stats *statistics) finish(activity *requestLog, result string, elapsed time.Duration) {
	stats.mu.Lock()
	defer stats.mu.Unlock()
	bin := stats.currentMinute()
	bin.Requests++
	totals := &stats.totals
	totals.Active--
	for _, target := range []*FileReadStats{&totals.FileReadStats, &bin.FileReadStats} {
		target.ReadsCached += int64(activity.readsCached)
		target.ReadsMissed += int64(activity.readsMissed)
		target.ReadsNative += int64(activity.readsNative)
		target.ReadsMerged += int64(activity.readsMerged)
	}

	switch result {
	case "failed":
		totals.Failed++
		bin.Failed++
	case "canceled":
		totals.Canceled++
		bin.Canceled++
	default:
		completed := bin.Requests - bin.Failed - bin.Canceled
		bin.MeanMS += (float64(elapsed)/float64(time.Millisecond) - bin.MeanMS) / float64(completed)
		stats.latencies[totals.Completed%int64(len(stats.latencies))] = elapsed
		totals.Completed++
		stats.elapsed += elapsed
	}

	if activity.firstOutput > 0 {
		bin.firstSamples++
		bin.FirstOutputMS += (float64(activity.firstOutput)/float64(time.Millisecond) - bin.FirstOutputMS) / float64(bin.firstSamples)
		stats.firstOutput += activity.firstOutput
		stats.firstSamples++
	}
}

func (stats *statistics) unavailable(pool, reason string, timeout time.Duration) *capacityError {
	stats.mu.Lock()
	defer stats.mu.Unlock()
	if stats.queues == nil {
		stats.queues = make(map[string]QueueStats)
	}

	counts := stats.queues[pool]
	for _, target := range []*QueueStats{&counts, &stats.totals.QueueStats, &stats.currentMinute().QueueStats} {
		switch reason {
		case queueFull:
			target.QueueFull++
		case queueDisabled:
			target.QueueDisabled++
		case queueTimeout:
			target.QueueTimeout++
		case poolInactive:
			target.PoolInactive++
		}
	}

	stats.queues[pool] = counts
	return &capacityError{pool: pool, reason: reason, timeout: timeout}
}

func (stats *statistics) busyResponse() {
	stats.mu.Lock()
	defer stats.mu.Unlock()
	stats.totals.GatewayBusy++
	stats.currentMinute().GatewayBusy++
}

func (stats *statistics) capacityRecovery() {
	stats.mu.Lock()
	defer stats.mu.Unlock()
	stats.totals.CapacityRecoveries++
	stats.currentMinute().CapacityRecoveries++
}

func (stats *statistics) counters(name, pool string) [2]*ModelStatus {
	if stats.models == nil {
		stats.models = make(map[string]*modelTotals)
	}

	model := stats.models[name]
	if model == nil {
		model = &modelTotals{ModelStatus: ModelStatus{Name: name}, byPool: make(map[string]*ModelStatus)}
		stats.models[name] = model
	}

	member := model.byPool[pool]
	if member == nil {
		member = &ModelStatus{Name: name}
		model.byPool[pool] = member
	}

	return [2]*ModelStatus{&model.ModelStatus, member}
}

func (stats *statistics) reserved(worker Endpoint, mode reservationMode) {
	stats.mu.Lock()
	defer stats.mu.Unlock()
	now := time.Now()
	for _, counter := range stats.counters(worker.Name, worker.Pool) {
		counter.lastUsed = now
		switch {
		case mode.retry:
			counter.Retries++
		case mode.pinned:
			counter.Continuations++
		default:
			counter.Assignments++
		}
	}
}

func (stats *statistics) reasoningWarning(name, pool string, stopped bool) {
	stats.mu.Lock()
	defer stats.mu.Unlock()
	bin := stats.currentMinute()
	bin.ReasoningWarnings++
	if stopped {
		bin.ReasoningStops++
	}

	for _, counter := range stats.counters(name, pool) {
		counter.ReasoningWarnings++
		if stopped {
			counter.ReasoningStops++
		}
	}
}

func (stats *statistics) generation(name, pool string, start time.Time, usage *tokenUsage) {
	elapsed := time.Since(start)
	stats.mu.Lock()
	defer stats.mu.Unlock()
	bin := stats.currentMinute()
	bin.Calls++
	if stats.costs != nil {
		stats.costs.record(name, usage, bin)
	}

	var input, output int64
	if usage != nil {
		input = int64(cmp.Or(usage.PromptTokens, usage.InputTokens))
		output = int64(cmp.Or(usage.CompletionTokens, usage.OutputTokens))
		stats.totals.InputTokens += input
		bin.InputTokens += input
		if output > 0 {
			bin.OutputTokens += output
			bin.outputTime += elapsed
			if bin.outputTime > 0 {
				bin.OutputRate = float64(bin.OutputTokens) / bin.outputTime.Seconds()
			}

			stats.totals.OutputTokens += output
			stats.outputTime += elapsed
		}
	}

	for _, counter := range stats.counters(name, pool) {
		if start.After(counter.lastUsed) {
			counter.lastUsed = start
		}

		counter.Calls++
		counter.MeanMS += (float64(elapsed)/float64(time.Millisecond) - counter.MeanMS) / float64(counter.Calls)
		counter.Input += input
		if output > 0 {
			counter.Output += output
			counter.outputTime += elapsed
			if counter.outputTime > 0 {
				counter.OutputRate = float64(counter.Output) / counter.outputTime.Seconds()
			}
		}
	}
}

func (stats *statistics) snapshot(pools ...PoolStatus) Status {
	stats.mu.Lock()
	defer stats.mu.Unlock()
	now := time.Now()
	result := stats.totals
	result.Costs = stats.costs.snapshot(now)
	result.Pools = pools
	memberships := make(map[string][]string)
	for index := range result.Pools {
		pool := &result.Pools[index]
		pool.QueueStats = stats.queues[pool.Name]
		for index, member := range pool.Members {
			memberships[member.Name] = append(memberships[member.Name], pool.Name)
			model := stats.models[member.Name]
			if model != nil && model.byPool[pool.Name] != nil {
				counts := *model.byPool[pool.Name]
				counts.Protocol = member.Protocol
				counts.Active, counts.Capacity = member.Active, member.Capacity
				counts.Available, counts.Disabled = member.Available, member.Disabled
				counts.Warmup = member.Warmup
				pool.Members[index] = counts
			}
		}
	}

	result.UptimeSeconds = int64(now.Sub(stats.start).Seconds())
	if result.Completed > 0 {
		result.MeanMS = float64(stats.elapsed) / float64(time.Millisecond) / float64(result.Completed)
		samples := slices.Clone(stats.latencies[:min(result.Completed, int64(len(stats.latencies)))])
		slices.Sort(samples)
		result.P95MS = float64(samples[(len(samples)*95-1)/100]) / float64(time.Millisecond)
	}

	if stats.firstSamples > 0 {
		result.FirstOutputMS = float64(stats.firstOutput) / float64(time.Millisecond) / float64(stats.firstSamples)
	}

	if stats.outputTime > 0 {
		result.OutputRate = float64(result.OutputTokens) / stats.outputTime.Seconds()
	}

	window := int64(len(stats.minutes))
	for index := range window {
		minute := now.Unix()/60 - window + 1 + index
		bin := stats.minutes[minute%window]
		if bin.Time != minute*60 {
			bin = Minute{Time: minute * 60}
		}

		result.History = append(result.History, bin)
	}

	for name, model := range stats.models {
		counts := model.ModelStatus
		counts.Pools = memberships[name]
		result.Models = append(result.Models, counts)
		delete(memberships, name)
	}

	for name, names := range memberships {
		result.Models = append(result.Models, ModelStatus{Name: name, Pools: names})
	}

	for _, model := range result.Models {
		lastUsed := func(pool string) time.Time {
			if totals := stats.models[model.Name]; totals != nil && totals.byPool[pool] != nil {
				return totals.byPool[pool].lastUsed
			}

			return time.Time{}
		}
		slices.SortFunc(model.Pools, func(left, right string) int {
			if order := lastUsed(right).Compare(lastUsed(left)); order != 0 {
				return order
			}

			return cmp.Compare(left, right)
		})
	}

	return result
}

func (workers *pool) groups() []*workerGroup {
	groups := []*workerGroup{workers.classifiers, workers.planner}
	groups = append(groups, workers.ordinary...)
	groups = append(groups, workers.exceptional)
	for _, alias := range slices.Sorted(maps.Keys(workers.embeddings)) {
		groups = append(groups, workers.embeddings[alias].group)
	}

	return slices.DeleteFunc(groups, func(group *workerGroup) bool { return group == nil })
}

func (handler *Handler) CacheUsage() documents.Usage {
	handler.mu.Lock()
	cache := handler.documents
	handler.mu.Unlock()
	return cache.Usage()
}

func (handler *Handler) Status() Status {
	handler.mu.Lock()
	policy := handler.router.workers.accounts
	handler.mu.Unlock()
	policy.refresh()
	return handler.status(true)
}

func (handler *Handler) status(admin bool) Status {
	handler.mu.Lock()
	defer handler.mu.Unlock()
	workers := handler.router.workers
	workers.mu.Lock()
	defer workers.mu.Unlock()
	now := workers.now()
	var pools []PoolStatus
	available := make(map[string]units.Slots)
	counted := make(map[*cooldown]units.Slots)
	for _, group := range append(workers.groups(), workers.inactive...) {
		if !admin && group.embedding {
			continue
		}

		pool := PoolStatus{Name: group.Name, Strategy: cmp.Or(group.Strategy, priorityStrategy), Active: group.active, Queued: len(group.waiters)}
		pool.Members = make([]ModelStatus, 0, len(group.slots)+len(group.disabled))
		for _, slot := range group.slots {
			capacity := min(slot.worker.Capacity, slot.model.capacity)
			pool.Capacity = pool.Capacity.Add(capacity)
			name := slot.worker.Name
			member := ModelStatus{Name: name, Protocol: slot.worker.Protocol, Active: slot.active, Capacity: capacity}
			if times := slot.worker.latency; times != nil {
				member.Warmup = &WarmupStatus{Target: workers.runtime.FastestSamples}
				if slot.worker.staleLatency(now) {
					member.Warmup.Stale = !times.updated.IsZero()
				} else {
					member.Warmup.Samples = len(times.samples)
					member.Warmup.Failed = times.failed
				}
			}

			if budget := units.Slots(slot.allowance(now)); budget > 0 {
				member.Available = min(slot.remaining(group), budget)
				shared := member.Available
				if timer := slot.cooldown; timer != nil {
					shared = min(shared, budget-counted[timer])
					counted[timer] += shared
				}

				if slot.worker.modelCooldown != nil {
					available[name] = available[name].Add(shared)
					pool.Available = pool.Available.Add(member.Available)
				} else {
					available[name] = available[name].Add(member.Available)
					pool.Available = pool.Available.Add(shared)
				}
			}

			pool.Members = append(pool.Members, member)
		}

		for _, member := range group.disabled {
			name := member.Model
			capacity := min(cmp.Or(member.Capacity, units.UnlimitedSlots), workers.models[name].capacity)
			pool.Members = append(pool.Members, ModelStatus{Name: name, Protocol: workers.models[name].protocol, Capacity: capacity, Disabled: true})
		}

		if group.Capacity > 0 {
			pool.Capacity = min(pool.Capacity, group.Capacity)
			pool.Available = min(pool.Available, group.Capacity.Remaining(group.active))
		}

		pools = append(pools, pool)
	}

	result := workers.stats.snapshot(pools...)
	if admin && handler.runtimes != nil {
		result.LocalRuntimes = make(map[string]string, len(handler.runtimes.servers))
		for name, server := range handler.runtimes.servers {
			result.LocalRuntimes[name] = server.Kind
		}
	}

	if !admin && result.Costs != nil {
		result.Costs.Accounts = nil
		result.Costs.Models = slices.DeleteFunc(result.Costs.Models, func(cost ModelCost) bool {
			model := handler.config.Model(cost.Name)
			return model != nil && slices.Contains(model.APIs, EmbeddingsAPI)
		})
	}

	if policy := workers.accounts; admin && policy != nil {
		result.ProviderAccounts = make(map[string]providerStatus, len(policy.accounts))
		for name := range policy.accounts {
			var status providerStatus
			if ready := policy.ready.Load(); ready != nil {
				status = (*ready)[name]
			}

			status.State = policy.state(name, now)
			if until := policy.quotas[name].quotaUntil; now.Before(until) {
				status.QuotaUntil = until
			}

			result.ProviderAccounts[name] = status
		}
	}

	if admin && handler.config.Sessions != nil && handler.config.Sessions.Media != nil {
		handler.media.mu.Lock()
		result.Media = make(map[string]MediaStats)
		for name, pool := range handler.config.Sessions.Media.Pools {
			s := handler.media.stats[name]
			s.Operation, s.Unit = pool.Operation, pool.Unit
			s.Capacity, s.Remote, s.USD = pool.Capacity, pool.remote(), pool.USD
			result.Media[name] = s
		}
		handler.media.mu.Unlock()
	}
	result.Change = handler.change
	result.Models = slices.DeleteFunc(result.Models, func(model ModelStatus) bool { return len(model.Pools) == 0 })
	for index := range result.Models {
		model := &result.Models[index]
		state := workers.models[model.Name]
		model.Protocol = state.protocol
		model.Active, model.Capacity = state.active, state.capacity
		model.Disabled = len(state.groups) == 0
		model.Available = min(available[model.Name], state.capacity.Remaining(state.active))
	}

	slices.SortFunc(result.Models, func(left, right ModelStatus) int { return cmp.Compare(left.Name, right.Name) })
	return result
}

func (handler *Handler) serveStatus(out http.ResponseWriter, req *http.Request) {
	out.Header().Set("Cache-Control", "no-store")
	out.Header().Set("Content-Type", "application/json")
	json.NewEncoder(out).Encode(handler.status(false))
}
