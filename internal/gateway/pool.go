package gateway

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/heucuva/llmgw/internal/routing"
	"github.com/heucuva/llmgw/internal/schedule"
	"github.com/heucuva/llmgw/internal/units"
)

type Workload = routing.Workload

const (
	Classification = routing.Classification
	Simple         = routing.Simple
	Standard       = routing.Standard
	Complex        = routing.Complex
)

var (
	ErrBusy        = errors.New("all eligible endpoints are temporarily unavailable")
	ErrUnsupported = errors.New("no enabled endpoint supports the requested workload, API, vision and reasoning requirements")
)

type inactivePool struct {
	cooldown time.Duration
}

func (inactivePool) Error() string {
	return "no matching endpoint is currently open for reservations"
}

const (
	capacityCode  = "gateway_busy"
	queueFull     = "queue_full"
	queueDisabled = "queue_disabled"
	queueTimeout  = "queue_timeout"
	poolInactive  = "pool_inactive"
)

type capacityError struct {
	pool    string
	reason  string
	timeout time.Duration
	blocked string
	pinned  string
}

func (busy *capacityError) Unwrap() error {
	return ErrBusy
}

func (busy *capacityError) Error() string {
	switch busy.reason {
	case queueTimeout:
		return fmt.Sprintf("No capacity became available in gateway pool %q within %s.", busy.pool, busy.timeout)
	case queueDisabled:
		return fmt.Sprintf("Gateway pool %q is busy and queuing is disabled for this request.", busy.pool)
	case poolInactive:
		return fmt.Sprintf("No eligible endpoint in gateway pool %q is open under its schedule or cooldown.", busy.pool)
	default:
		return fmt.Sprintf("The waiting queue for gateway pool %q is full.", busy.pool)
	}
}

type Endpoint struct {
	node      *controlHub
	extension *extensionSlot
	contract  string
	owned     *ownedRuntime
	Target
	Pool                    string           `json:"-"`
	Name                    string           `json:"name"`
	Remote                  bool             `json:"remote"`
	Disabled                bool             `json:"disabled,omitempty"`
	Priority                int              `json:"priority"`
	Capacity                units.Slots      `json:"capacity"`
	Workloads               []Workload       `json:"workloads"`
	APIs                    []string         `json:"apis"`
	Vision                  bool             `json:"vision,omitempty"`
	ReasoningEffort         string           `json:"reasoning_effort,omitempty"`
	ReasoningEfforts        []string         `json:"reasoning_efforts,omitempty"`
	FixedReasoningEffort    string           `json:"fixed_reasoning_effort,omitempty"`
	ChatToolReasoningEffort string           `json:"chat_tool_reasoning_effort,omitempty"`
	DisableChatTools        bool             `json:"disable_chat_tools,omitempty"`
	ContextTokens           units.Count      `json:"context_tokens,omitempty"`
	MaxInputTokens          units.Count      `json:"max_input_tokens,omitempty"`
	MaxOutputTokens         units.Count      `json:"max_output_tokens,omitempty"`
	TokenCounter            string           `json:"token_counter,omitempty"`
	Exceptional             bool             `json:"exceptional,omitempty"`
	Specialties             []string         `json:"specialties,omitempty"`
	Cooldown                units.Duration   `json:"cooldown,omitempty"`
	CooldownRequests        *int             `json:"cooldown_requests,omitempty"`
	Schedule                *schedule.Weekly `json:"schedule,omitempty"`
	effortMap               map[string]string
	planningAPI             string
	watchReasoning          bool
	runtime                 *Runtime
	latency                 *responseTimes
	modelCooldown           *cooldown
	reservedAt              *time.Time
	messagesCache           *messagesReplay
	messagesTurn            *messagesTurn
	messagesMetadata        *messagesMetadata
	messagesControls        *messagesControls
	accounts                *providerAccounts
}

type contextRetry struct {
	rejected map[string]bool
}

type quotaRetry struct {
	rejected map[string]bool
	overflow bool
}

type requirements struct {
	menu              *toolWindow
	pinnedInput       bool
	files             *FileInputPolicy
	controls          *messagesControls
	messages          messagesRequirements
	choices           *workflowChoices
	privateDelegation bool
	workflow          string
	followReadFlow    bool
	workload          Workload
	targetPool        string
	categoryStep      *WorkflowStep
	classifierRoute   bool
	direct            bool
	directReason      string
	role              string
	category          string
	route             *RoutePreference
	identity          string
	username          string
	match             historyKey
	contextRetry      *contextRetry
	quotaRetry        *quotaRetry
	localOnly         bool
	retry             bool
	planRetry         bool
	toolCallRetry     bool
	requireAction     bool
	vision            bool
	streaming         bool
	chatTools         bool
	planning          bool
	compacting        bool
	effort            string
	escalation        string
	promotedLabel     Workload
	specialty         string
	taskID            [sha256.Size]byte
	loopKey           [sha256.Size]byte
	loopRetry         bool
}

func (worker Endpoint) IsClassifier() bool {
	return slices.Contains(worker.Workloads, Classification)
}

func (worker Endpoint) mappedEffort(requested string) string {
	return cmp.Or(worker.effortMap[cmp.Or(requested, "default")], requested)
}

func (worker Endpoint) supports(needs requirements) bool {
	if worker.node != nil && (needs.streaming || !slices.Contains(worker.node.policy.NodeModels[worker.Name].Users, needs.username)) {
		return false
	}
	if worker.extension != nil && (needs.streaming || !worker.extension.available(needs.username)) {
		return false
	}

	if worker.owned != nil && worker.owned.ready.Load() == nil {
		return false
	}

	if needs.files != nil && needs.messages.document && !slices.Contains(needs.files.PDFModels, worker.Name) {
		return false
	}

	if needs.controls != nil && (worker.Protocol != AnthropicMessages || !needs.controls.supports(worker.Anthropic.withDefaults())) {
		return false
	}

	if worker.Protocol == GeminiGenerateContent && (!needs.messages.geminiCompatible() || needs.messages.document && !worker.Vision) {
		return false
	}

	if worker.Protocol == AnthropicMessages {
		options := worker.Anthropic.withDefaults()
		if needs.controls != nil && needs.controls.budget > 0 && worker.MaxOutputTokens > 0 && needs.controls.budget >= int(worker.MaxOutputTokens) {
			return false
		}

		if !options.supports(needs.messages) || needs.messages.document && !worker.Vision {
			return false
		}

		effort := cmp.Or(worker.mappedEffort(needs.effort), worker.ReasoningEffort)
		if !needs.controls.disablesThinking() && effort != "none" && effort != "off" && worker.FixedReasoningEffort == "" {
			if effort == "minimal" || effort != "" && !options.AdaptiveThinking || options.AdaptiveThinking && (needs.messages.forced || needs.messages.sampling) {
				return false
			}
		}
	}

	if needs.localOnly && worker.Remote {
		return false
	}

	if needs.vision && !worker.Vision {
		return false
	}

	if worker.DisableChatTools && needs.chatTools && !(needs.planning && worker.planningAPI == ResponsesAPI) {
		return false
	}

	effort := worker.mappedEffort(needs.effort)
	if needs.retry || effort == "" {
		return true
	}

	if worker.FixedReasoningEffort != "" {
		return worker.FixedReasoningEffort == effort
	}

	if len(worker.ReasoningEfforts) == 0 {
		return worker.ReasoningEffort == effort
	}

	return slices.Contains(worker.ReasoningEfforts, effort)
}

type cooldown struct {
	workers  *pool
	interval time.Duration
	limit    int
	history  []*time.Time
}

func (timer *cooldown) remaining(now time.Time) int {
	if timer == nil {
		return math.MaxInt
	}

	cutoff := now.Add(-timer.interval)
	first := sort.Search(len(timer.history), func(index int) bool {
		return timer.history[index].After(cutoff)
	})
	return timer.limit - (len(timer.history) - first)
}

func (timer *cooldown) record(now time.Time) *time.Time {
	if len(timer.history) == timer.limit {
		timer.history = timer.history[1:]
	}

	timer.history = append(timer.history, &now)
	return &now
}

func (worker Endpoint) beginRequest() error {
	timer := worker.modelCooldown
	if timer == nil {
		return nil
	}

	timer.workers.mu.Lock()
	defer timer.workers.mu.Unlock()
	now := timer.workers.now()
	if !worker.Schedule.Open(now) {
		return timer.workers.stats.unavailable(worker.Pool, poolInactive, 0)
	}

	if worker.reservedAt != nil {
		if index := slices.Index(timer.history, worker.reservedAt); index >= 0 {
			timer.history = slices.Delete(timer.history, index, index+1)
		}
	}

	if timer.remaining(now) == 0 {
		return timer.workers.stats.unavailable(worker.Pool, poolInactive, 0)
	}

	timer.record(now)
	return nil
}

type responseTimes struct {
	samples []time.Duration
	total   float64
	next    int
	failed  bool
	updated time.Time
}

func (worker Endpoint) staleLatency(now time.Time) bool {
	return now.Sub(worker.latency.updated) >= time.Duration(worker.runtime.FastestRefresh)
}

func (workers *pool) recordResponse(worker Endpoint, elapsed time.Duration, success bool) {
	times := worker.latency
	if times == nil {
		return
	}

	workers.mu.Lock()
	defer workers.mu.Unlock()
	now := workers.now()
	if worker.staleLatency(now) {
		*times = responseTimes{samples: times.samples[:0]}
	}

	times.updated = now
	times.failed = !success
	if !success {
		return
	}

	if len(times.samples) < workers.runtime.FastestSamples {
		times.samples = append(times.samples, elapsed)
	} else {
		times.total -= float64(times.samples[times.next])
		times.samples[times.next] = elapsed
		times.next = (times.next + 1) % len(times.samples)
	}

	times.total += float64(elapsed)
}

func (times *responseTimes) score() float64 {
	if times.failed {
		return math.Inf(1)
	}

	return times.total / float64(len(times.samples))
}

type slot struct {
	worker   Endpoint
	model    *modelState
	active   int
	cooldown *cooldown
	schedule *schedule.Weekly
}

type modelState struct {
	*providerQuota
	messagesCache *messagesReplay
	protocol      string
	active        int
	capacity      units.Slots
	groups        []*workerGroup
	cooldown      *cooldown
	prefill       prefill
}

func (workers *pool) coolQuota(name string) {
	workers.mu.Lock()
	defer workers.mu.Unlock()
	workers.models[name].quotaUntil = workers.now().Add(time.Duration(workers.runtime.QuotaCooldown))
}

type prefill struct {
	identity string
	prefix   historyKey
	recent   uint64
}

func (workers *pool) notePrefill(model, identity string, prefix historyKey) {
	workers.mu.Lock()
	defer workers.mu.Unlock()
	workers.tick++
	workers.models[model].prefill = prefill{identity: identity, prefix: prefix, recent: workers.tick}
}

func (cached prefill) rank(needs requirements) int {
	switch {
	case cached.identity == needs.identity && cached.prefix == needs.match:
		return 3
	case cached.identity == needs.identity:
		return 2
	case cached.identity == "":
		return 1
	default:
		return 0
	}
}

func (cached prefill) compare(other prefill, needs requirements) int {
	if order := cmp.Compare(cached.rank(needs), other.rank(needs)); order != 0 {
		return order
	}

	if cached.identity == needs.identity {
		return cmp.Compare(cached.recent, other.recent)
	}

	return cmp.Compare(other.recent, cached.recent)
}

type workerGroup struct {
	PoolConfig
	embedding bool
	slots     []slot
	byName    map[string]int
	disabled  []Member
	waiters   []chan struct{}
	next      int
	active    int
}

type pool struct {
	mu          sync.Mutex
	accounts    *providerAccounts
	stats       *statistics
	runtime     Runtime
	watchdog    ReasoningWatchdog
	models      map[string]*modelState
	tick        uint64
	classifiers *workerGroup
	planner     *workerGroup
	embeddings  map[string]embeddingGroup
	ordinary    []*workerGroup
	inactive    []*workerGroup
	retry       *workerGroup
	exceptional *workerGroup
	compactors  []*workerGroup
	rules       decisionRules
	policy      ruleEngine
	now         func() time.Time
	escalated   map[[sha256.Size]byte]bool
	loopRetries map[[sha256.Size]byte]time.Time
}

func (workers *pool) newCooldown(settings Settings) *cooldown {
	if settings.Cooldown == 0 {
		return nil
	}

	return &cooldown{workers: workers, interval: time.Duration(settings.Cooldown), limit: settings.cooldownLimit()}
}

func newPool(config Config) *pool {
	config = config.WithPools()
	rules, _ := config.Classification.rules()
	policy, _ := config.Rules.withDefaults().compile()
	workers := &pool{now: time.Now, rules: rules, policy: policy, runtime: config.Runtime.WithDefaults(), stats: &statistics{}}
	workers.stats.configure(workers.runtime)
	workers.accounts = config.providerPolicy()
	workers.watchdog = config.Watchdog.withDefaults()
	states := make(map[string]*modelState)
	workers.models = states
	for _, model := range config.Models {
		quota := new(providerQuota)
		if workers.accounts != nil && workers.accounts.quotas[model.Account] != nil {
			quota = workers.accounts.quotas[model.Account]
		}

		states[model.Name] = &modelState{providerQuota: quota, capacity: model.Capacity, protocol: model.Protocol, cooldown: workers.newCooldown(model.Settings)}
		if nativeGeneration(model.Protocol) {
			states[model.Name].messagesCache = &messagesReplay{}
		}
	}

	groups := make(map[string]*workerGroup, len(config.Pools))
	workers.embeddings = make(map[string]embeddingGroup, len(config.EmbeddingSpaces))
	for position, definition := range slices.Concat(config.Pools, config.embeddingPools()) {
		group := &workerGroup{PoolConfig: definition}
		shared := workers.newCooldown(definition.Defaults)
		for _, member := range definition.Members {
			model := config.Model(member.Model)
			worker := definition.endpoint(*model, member)
			if config.control != nil && config.control.policy.NodeModels[model.Name].Device != "" {
				worker.node = config.control
			}
			worker.contract = config.ProviderContracts[model.Name]
			for _, slot := range config.extensions {
				if slot.rule.Model == model.Name {
					worker.extension = slot
				}
			}
			if config.runtimes != nil {
				worker.owned = config.runtimes.servers[model.Name]
			}

			worker.accounts = workers.accounts
			worker.runtime = &workers.runtime
			worker.watchReasoning = definition.Name != plannerPool && definition.Name != classifierPool && definition.Name != exceptionalPool &&
				slices.Contains(workers.watchdog.Models, worker.Name)
			if worker.Disabled {
				group.disabled = append(group.disabled, member)
				continue
			}

			if worker.Remote && !config.AllowRemote {
				continue
			}

			if group.Strategy == fastestStrategy {
				worker.latency = &responseTimes{}
			}

			state := states[worker.Name]
			worker.messagesCache = state.messagesCache
			state.groups = append(state.groups, group)
			timer := shared
			if member.Cooldown != 0 {
				timer = workers.newCooldown(member.Settings)
			} else if state.cooldown != nil {
				timer = state.cooldown
				worker.modelCooldown = timer
			}

			group.slots = append(group.slots, slot{worker: worker, model: state, cooldown: timer, schedule: worker.Schedule})
		}

		if position >= len(config.Pools) {
			alias := definition.Name[len(embeddingPoolPrefix):]
			group.embedding = true
			workers.embeddings[alias] = embeddingGroup{EmbeddingSpace: config.EmbeddingSpaces[alias], group: group}
			continue
		}

		if len(group.slots) == 0 && len(group.disabled) > 0 && (definition.Name == plannerPool || definition.Name == exceptionalPool) {
			workers.inactive = append(workers.inactive, group)
		}

		if len(group.slots) > 0 && definition.Name != classifierPool {
			groups[definition.Name] = group
		}

		switch definition.Name {
		case classifierPool:
			workers.classifiers = group

		case plannerPool:
			if len(group.slots) > 0 {
				workers.planner = group
			}

		case exceptionalPool:
			if len(group.slots) > 0 {
				workers.exceptional = group
			}

		default:
			if policy.route.Enabled() {
				group.byName = make(map[string]int, len(group.slots))
				for index := range group.slots {
					group.byName[group.slots[index].worker.Name] = index
				}
			}

			workers.ordinary = append(workers.ordinary, group)
			if definition.Name == config.Classification.RetryPool {
				workers.retry = group
			}
		}
	}

	specialist := config.Planner.Compaction.withDefaults().SpecialistEscalation
	for _, name := range specialist.Pools {
		if group := groups[name]; group != nil && permitsPool(name, specialist.AllowedDestinationPools, specialist.DeniedDestinationPools) {
			workers.compactors = append(workers.compactors, group)
		}
	}

	if workers.exceptional != nil || len(workers.compactors) > 0 {
		workers.escalated = make(map[[sha256.Size]byte]bool)
	}

	slices.SortStableFunc(workers.ordinary, func(left, right *workerGroup) int {
		return cmp.Compare(left.Priority, right.Priority)
	})
	return workers
}

func (workers *pool) acquirePlanner(ctx context.Context, api string, needs requirements) (Endpoint, func(), error) {
	facts := requestFacts{API: api, Vision: needs.vision, Effort: needs.effort}
	return workers.acquireQueued(ctx, workers.planner, facts, needs)
}

func (workers *pool) acquireCoordinator(ctx context.Context, work Workload, facts requestFacts, needs requirements) (reservation, error) {
	if work == "" {
		worker, release, err := workers.acquirePlanner(ctx, facts.API, needs)
		return reservation{worker: worker, release: release, work: plannerPool, facts: facts}, err
	}

	worker, release, err := workers.waitForSlot(ctx, facts, needs.reservationMode(), func(now time.Time) (*workerGroup, int, error) {
		return workers.choose(work, ChatAPI, needs, now)
	})
	selected := reservation{worker: worker, release: release, work: work, facts: facts, queueAPI: facts.API}
	selected.facts.API = ChatAPI
	return selected, err
}

type reservationMode struct {
	pinned bool
	retry  bool
}

func (needs requirements) reservationMode() reservationMode {
	return reservationMode{retry: needs.retry || needs.planRetry}
}

func (workers *pool) resumeComponent(ctx context.Context, groupName, model string, facts requestFacts, needs requirements) (Endpoint, func(), error) {
	group := workers.exceptional
	if groupName != exceptionalPool {
		index := slices.IndexFunc(workers.ordinary, func(candidate *workerGroup) bool { return candidate.Name == groupName })
		if index < 0 {
			return Endpoint{}, nil, ErrUnsupported
		}

		group = workers.ordinary[index]
	}

	if group == nil {
		return Endpoint{}, nil, ErrUnsupported
	}

	for index := range group.slots {
		entry := &group.slots[index]
		if entry.worker.Name != model || !entry.worker.supports(needs) {
			continue
		}

		mode := reservationMode{pinned: true, retry: needs.planRetry}
		worker, release, err := workers.waitForSlot(ctx, facts, mode, func(now time.Time) (*workerGroup, int, error) {
			if !entry.worker.accountReady(needs.username, now) {
				return group, -1, ErrUnsupported
			}

			if now.Before(entry.model.quotaUntil) {
				return group, -1, errInsufficientQuota
			}

			if reason, closed := entry.inactive(now, entry.worker.modelCooldown); closed {
				return group, -1, reason
			}

			if !entry.available(group) {
				return group, -1, ErrBusy
			}

			return group, index, nil
		})
		if busy, ok := err.(*capacityError); ok {
			busy.pinned = model
		}

		return worker, release, err
	}

	return Endpoint{}, nil, ErrUnsupported
}

func (workers *pool) canEscalate(needs requirements) bool {
	workers.mu.Lock()
	defer workers.mu.Unlock()
	_, err := workers.specialist(workers.exceptional, needs, workers.now())
	return err == nil
}

func (workers *pool) specialist(group *workerGroup, needs requirements, now time.Time) (int, error) {
	if group == nil {
		return -1, ErrUnsupported
	}

	index, err := group.choose(ChatAPI, needs, now)
	if err == nil && workers.escalated[needs.taskID] {
		return -1, ErrBusy
	}

	return index, err
}

func (workers *pool) promote(group *workerGroup, needs requirements, now time.Time) (int, error) {
	index, err := workers.specialist(group, needs, now)
	if err != nil {
		return -1, err
	}

	workers.escalated[needs.taskID] = true
	delete(workers.loopRetries, needs.loopKey)
	return index, nil
}

func (workers *pool) acquireCompactor(needs requirements) (Endpoint, func(), error) {
	workers.mu.Lock()
	defer workers.mu.Unlock()
	now := workers.now()
	needs.compacting = true
	last := ErrUnsupported
	for _, group := range workers.compactors {
		var index int
		var err error
		if needs.quotaRetry == nil {
			index, err = workers.promote(group, needs, now)
		} else {
			index, err = group.choose(ChatAPI, needs, now)
		}

		if err == nil {
			return workers.reserve(group, index, now, reservationMode{retry: needs.quotaRetry != nil})
		}

		last = err
	}

	return Endpoint{}, nil, last
}

func (workers *pool) compactorRounds(worker *Endpoint, fresh bool, remaining int) int {
	workers.mu.Lock()
	defer workers.mu.Unlock()
	now := workers.now()
	position := slices.IndexFunc(workers.compactors, func(group *workerGroup) bool { return group.Name == worker.Pool })
	if position < 0 {
		return 0
	}

	group := workers.compactors[position]
	for index := range group.slots {
		entry := &group.slots[index]
		if entry.worker.Name != worker.Name {
			continue
		}

		if !fresh {
			if _, closed := entry.inactive(now, entry.cooldown); closed {
				return 0
			}

			if entry.cooldown != nil {
				worker.reservedAt = entry.cooldown.record(now)
			}
		}

		return 1 + min(remaining-1, entry.cooldown.remaining(now))
	}

	return 0
}

func (workers *pool) allowsOverflow(work Workload) bool {
	return workers.exceptional != nil && slices.Contains(workers.exceptional.Classifications, work)
}

func (workers *pool) choose(work Workload, api string, needs requirements, now time.Time) (*workerGroup, int, error) {
	if work == Classification || needs.retry {
		group := workers.classifiers
		if needs.retry {
			group = workers.retry
			needs.localOnly = true
		}

		index, err := group.choose(ChatAPI, needs, now)
		return group, index, err
	}

	var unavailable *workerGroup
	result := ErrUnsupported
	for _, group := range workers.ordinary {
		if needs.targetPool != "" {
			if group.Name == needs.targetPool {
				index, err := group.choose(api, needs, now)
				return group, index, err
			}

			continue
		}

		if !slices.Contains(group.Classifications, work) {
			continue
		}

		index, err := group.choose(api, needs, now)
		if err == nil {
			return group, index, nil
		}

		if err != ErrUnsupported && (result == ErrUnsupported || result != ErrBusy && (err == ErrBusy || err == errInsufficientQuota)) {
			unavailable = group
			result = err
		}
	}

	return unavailable, -1, result
}

func (workers *pool) acquireClassifier(ctx context.Context, facts requestFacts) (Endpoint, func(), error) {
	return workers.acquireQueued(ctx, workers.classifiers, facts, requirements{})
}

func (workers *pool) acquireQueued(ctx context.Context, group *workerGroup, facts requestFacts, needs requirements) (Endpoint, func(), error) {
	return workers.waitForSlot(ctx, facts, needs.reservationMode(), func(now time.Time) (*workerGroup, int, error) {
		index, err := group.choose(ChatAPI, needs, now)
		return group, index, err
	})
}

func (workers *pool) acquireWorker(ctx context.Context, work Workload, api string, facts requestFacts, needs requirements) (Endpoint, func(), error) {
	return workers.waitForSlot(ctx, facts, needs.reservationMode(), func(now time.Time) (*workerGroup, int, error) {
		return workers.pick(work, api, needs, now)
	})
}

func (workers *pool) responseLimits(selected reservation, worker Endpoint) (LoopLimits, error) {
	return workers.policy.responseLoop.Decide(responseFacts{selected.facts, string(selected.work), worker.Name, worker.Model})
}

type watchRetry struct {
	group    *workerGroup
	stalled  string
	eligible map[string]bool
}

func (workers *pool) reselect(ctx context.Context, previous reservation, needs requirements) (reservation, error) {
	needs.effort = previous.facts.Effort
	facts := previous.facts
	if previous.queueAPI != "" {
		facts.API = previous.queueAPI
	}

	worker, release, err := workers.waitForSlot(ctx, facts, reservationMode{retry: true}, func(now time.Time) (*workerGroup, int, error) {
		if retry := previous.watchRetry; retry != nil {
			index, err := retry.group.selectWorker(previous.facts.API, needs, now, retry.stalled, retry.eligible)
			return retry.group, index, err
		}

		switch previous.worker.Pool {
		case plannerPool:
			index, err := workers.planner.choose(ChatAPI, needs, now)
			return workers.planner, index, err
		case exceptionalPool:
			index, err := workers.exceptional.choose(ChatAPI, needs, now)
			return workers.exceptional, index, err
		default:
			if needs.quotaRetry == nil {
				return workers.choose(previous.work, previous.facts.API, needs, now)
			}

			if needs.targetPool == "" {
				preferred := needs
				preferred.targetPool = previous.worker.Pool
				if group, index, err := workers.choose(previous.work, previous.facts.API, preferred, now); err == nil {
					return group, index, nil
				}
			}

			if !needs.quotaRetry.overflow {
				return workers.choose(previous.work, previous.facts.API, needs, now)
			}

			needs.escalation = ""
			return workers.pick(previous.work, previous.facts.API, needs, now)
		}
	})
	if err != nil {
		return reservation{}, err
	}

	previous.worker, previous.release = worker, release
	return previous, nil
}

func (workers *pool) retryStalled(ctx context.Context, previous reservation, needs requirements, cause error) (reservation, error) {
	for _, group := range workers.ordinary {
		if group.Name != previous.worker.Pool {
			continue
		}

		eligible := make(map[string]bool, len(group.slots))
		for index := range group.slots {
			entry := &group.slots[index]
			if cause == errResponseLoop {
				limits, err := workers.responseLimits(previous, entry.worker)
				if err != nil {
					return reservation{}, err
				}

				eligible[entry.worker.Name] = limits.MinRepeats > 0
			} else {
				eligible[entry.worker.Name] = entry.worker.watchReasoning
			}
		}

		previous.watchRetry = &watchRetry{group: group, stalled: previous.worker.Name, eligible: eligible}
		return workers.reselect(ctx, previous, needs)
	}

	return reservation{}, ErrUnsupported
}

func (workers *pool) updateQueue(policy ruleEngine) {
	workers.mu.Lock()
	defer workers.mu.Unlock()
	workers.policy.queue = policy.queue
}

func (workers *pool) waitForSlot(ctx context.Context, facts requestFacts, mode reservationMode, pick func(time.Time) (*workerGroup, int, error)) (Endpoint, func(), error) {
	workers.mu.Lock()
	defer workers.mu.Unlock()
	limits, err := workers.policy.queue.Decide(facts)
	if err != nil {
		return Endpoint{}, nil, err
	}

	var ready chan struct{}
	var queued *workerGroup
	var notified bool
	var started, deadline time.Time
	progress := taskProgress(ctx)
	delay := time.Duration(limits.InitialBackoff)
	maximum := time.Duration(limits.MaxBackoff)
	factor := time.Duration(limits.BackoffFactor)
	for {
		if err := ctx.Err(); err != nil {
			return Endpoint{}, nil, err
		}

		now := workers.now()
		group, index, err := pick(now)
		inactive, closed := err.(inactivePool)
		switch {
		case err == nil:
			fifo := group == workers.classifiers || group == workers.planner
			if mode.pinned || !fifo || len(group.waiters) == 0 || group.waiters[0] == ready {
				return workers.reserve(group, index, now, mode)
			}

		case closed:
			if !limits.WaitInactive {
				return Endpoint{}, nil, workers.blocked(group, poolInactive, err, 0)
			}

		case err != ErrBusy:
			return Endpoint{}, nil, err
		}

		if ready == nil {
			if limits.MaxWaiters == 0 {
				return Endpoint{}, nil, workers.blocked(group, queueDisabled, err, 0)
			}

			if len(group.waiters) >= limits.MaxWaiters {
				return Endpoint{}, nil, workers.blocked(group, queueFull, err, 0)
			}

			ready = make(chan struct{}, 1)
			queued = group
			group.waiters = append(group.waiters, ready)
			defer group.dequeue(ready)

			started = time.Now()
			deadline = started.Add(time.Duration(limits.Timeout))
			defer progress.report(progressStage{Stage: "routing"})
		} else if notified && queued != workers.classifiers && queued != workers.planner {
			queued.notify(slices.Index(queued.waiters, ready) + 1)
		}

		remaining := time.Until(deadline)
		if remaining <= 0 {
			return Endpoint{}, nil, workers.blocked(group, queueTimeout, err, time.Duration(limits.Timeout))
		}

		if progress != nil {
			stage := progressStage{Stage: "queued", Pool: queued.Name, Reason: "capacity", queuedAt: started}
			stage.Position = slices.Index(queued.waiters, ready) + 1
			if closed {
				stage.Reason = "schedule"
				if inactive.cooldown > 0 {
					stage.Reason = "cooldown"
					stage.cooldownUntil = time.Now().Add(inactive.cooldown)
				}
			}

			progress.report(stage)
		}

		workers.mu.Unlock()
		timer := time.NewTimer(min(delay, remaining))
		notified = false
		select {
		case <-ready:
			notified = true
		case <-ctx.Done():
		case <-timer.C:
			if delay > maximum/factor {
				delay = maximum
			} else {
				delay *= factor
			}
		}

		timer.Stop()
		workers.mu.Lock()
	}
}

func (workers *pool) blocked(group *workerGroup, reason string, cause error, timeout time.Duration) *capacityError {
	busy := workers.stats.unavailable(group.Name, reason, timeout)
	switch inactive, closed := cause.(inactivePool); {
	case closed && inactive.cooldown > 0:
		busy.blocked = "cooldown"
	case closed:
		busy.blocked = "schedule"
	case cause == nil:
		busy.blocked = "queue_order"
	case group.Capacity > 0 && group.Capacity.Remaining(group.active) == 0:
		busy.blocked = "pool_limit"
	default:
		busy.blocked = "capacity"
	}

	return busy
}

func (group *workerGroup) dequeue(ready chan struct{}) {
	index := slices.Index(group.waiters, ready)
	group.waiters = slices.Delete(group.waiters, index, index+1)
	if index == 0 || (group.Name != classifierPool && group.Name != plannerPool) {
		group.notify(index)
	}
}

func (group *workerGroup) notify(index int) {
	if index < len(group.waiters) {
		select {
		case group.waiters[index] <- struct{}{}:
		default:
		}
	}
}

func (workers *pool) acquire(work Workload, api string, needs requirements) (Endpoint, func(), error) {
	workers.mu.Lock()
	defer workers.mu.Unlock()

	now := workers.now()
	group, best, err := workers.pick(work, api, needs, now)
	if _, closed := err.(inactivePool); closed {
		return Endpoint{}, nil, ErrBusy
	}

	if err != nil {
		return Endpoint{}, nil, err
	}

	return workers.reserve(group, best, now, needs.reservationMode())
}

func (workers *pool) pick(work Workload, api string, needs requirements, now time.Time) (*workerGroup, int, error) {
	group, best, err := workers.choose(work, api, needs, now)
	if needs.targetPool != "" && needs.categoryStep == nil {
		return group, best, err
	}

	eligible := work != Classification && !needs.retry && !needs.localOnly && api == ChatAPI
	if !eligible {
		return group, best, err
	}

	quota := err == errInsufficientQuota
	capacity := needs.targetPool == "" && (err == ErrBusy || err == ErrUnsupported)
	var overflow bool
	if (capacity || quota) && workers.allowsOverflow(work) {
		overflow, _ = workers.policy.overflow.Decide(overflowFacts{
			requestFacts:   requestFacts{API: api, Vision: needs.vision, Effort: needs.effort},
			Label:          string(work),
			Busy:           err == ErrBusy,
			Unsupported:    err == ErrUnsupported,
			QuotaExhausted: quota,
		})
	}

	if needs.escalation != "" || overflow {
		if index, specialErr := workers.promote(workers.exceptional, needs, now); specialErr == nil {
			group, best, err = workers.exceptional, index, nil
		} else if err == ErrUnsupported || (needs.loopRetry && needs.escalation != "") {
			group, err = workers.exceptional, specialErr
		}
	}

	return group, best, err
}

func (workers *pool) reserve(group *workerGroup, best int, now time.Time, mode reservationMode) (Endpoint, func(), error) {
	selected := &group.slots[best]
	worker := selected.worker
	if !mode.pinned {
		group.next = (best + 1) % len(group.slots)
	}

	if selected.cooldown != nil && (!mode.pinned || worker.modelCooldown != nil) {
		worker.reservedAt = selected.cooldown.record(now)
	}

	workers.stats.reserved(worker, mode)
	group.active++
	selected.active++
	selected.model.active++
	release := func() {
		workers.mu.Lock()
		defer workers.mu.Unlock()
		group.active--
		selected.active--
		selected.model.active--
		for _, shared := range selected.model.groups {
			shared.notify(0)
		}
	}

	return worker, release, nil
}

func (entry *slot) inactive(now time.Time, timer *cooldown) (inactivePool, bool) {
	if !entry.schedule.Open(now) {
		return inactivePool{}, true
	}

	if timer.remaining(now) == 0 {
		return inactivePool{cooldown: timer.history[0].Add(timer.interval).Sub(now)}, true
	}

	return inactivePool{}, false
}

func (entry *slot) allowance(now time.Time) int {
	if now.Before(entry.model.quotaUntil) || !entry.schedule.Open(now) {
		return 0
	}

	return entry.cooldown.remaining(now)
}

func (entry *slot) remaining(group *workerGroup) units.Slots {
	free := min(entry.worker.Capacity.Remaining(entry.active), entry.model.capacity.Remaining(entry.model.active))
	if group.Capacity > 0 {
		free = min(free, group.Capacity.Remaining(group.active))
	}

	return free
}

func (entry *slot) available(group *workerGroup) bool {
	return entry.remaining(group) > 0
}

func (group *workerGroup) choose(api string, needs requirements, now time.Time) (int, error) {
	return group.selectWorker(api, needs, now, "", nil)
}

func (group *workerGroup) selectWorker(api string, needs requirements, now time.Time, previous string, eligible map[string]bool) (int, error) {
	best := -1
	fallback := -1
	firstHealthy := -1
	result := ErrUnsupported
	affinity := needs.identity != "" && !needs.retry && group.Name != exceptionalPool && group.Name != classifierPool
	var preferred []string
	if needs.route != nil && group.byName != nil && !needs.retry && !needs.compacting {
		preferred = needs.route.Prefer
	}

	for offset := range len(preferred) + len(group.slots) {
		var index int
		if offset < len(preferred) {
			var found bool
			index, found = group.byName[preferred[offset]]
			if !found {
				continue
			}
		} else {
			index = (group.next + offset - len(preferred)) % len(group.slots)
		}

		entry := &group.slots[index]
		candidate := entry.worker
		if needs.contextRetry != nil && needs.contextRetry.rejected[candidate.Name] {
			continue
		}

		if eligible != nil && !eligible[candidate.Name] {
			continue
		}

		if ((group.Name != plannerPool || needs.compacting) && !slices.Contains(candidate.APIs, api)) || !candidate.supports(needs) {
			continue
		}

		if !candidate.accountReady(needs.username, now) {
			continue
		}

		if now.Before(entry.model.quotaUntil) || needs.quotaRetry != nil && needs.quotaRetry.rejected[candidate.Name] {
			if result != ErrBusy {
				result = errInsufficientQuota
			}

			continue
		}

		if reason, closed := entry.inactive(now, entry.cooldown); closed {
			prior, inactive := result.(inactivePool)
			if result == ErrUnsupported || (inactive && reason.cooldown > 0 && (prior.cooldown == 0 || reason.cooldown < prior.cooldown)) {
				result = reason
			}

			continue
		}

		if !entry.available(group) {
			result = ErrBusy
			continue
		}

		if previous != "" && candidate.Name == previous {
			fallback = index
			continue
		}

		if offset < len(preferred) || group.Strategy == roundRobinStrategy {
			return index, nil
		}

		if group.Strategy == fastestStrategy && !needs.retry {
			stale := candidate.staleLatency(now)
			if stale || !candidate.latency.failed {
				if firstHealthy < 0 {
					firstHealthy = index
				}

				if stale || len(candidate.latency.samples) < candidate.runtime.FastestSamples {
					return firstHealthy, nil
				}
			}

			if best >= 0 {
				if order := cmp.Compare(candidate.latency.score(), group.slots[best].worker.latency.score()); order != 0 {
					if order < 0 {
						best = index
					}

					continue
				}
			}
		} else if best >= 0 && affinity {
			order := entry.model.prefill.compare(group.slots[best].model.prefill, needs)
			if order < 0 {
				continue
			}

			if order > 0 {
				best = index
				continue
			}
		}

		if best < 0 || group.prefer(index, best, group.Strategy, needs.specialty) {
			best = index
		}
	}

	if best < 0 {
		best = fallback
	}

	if best < 0 {
		return -1, result
	}

	return best, nil
}

func (group *workerGroup) prefer(index, best int, strategy, specialty string) bool {
	candidate, current := group.slots[index].worker, group.slots[best].worker
	if strategy == specializationStrategy && specialty != "" {
		match := slices.Contains(candidate.Specialties, specialty)
		if match != slices.Contains(current.Specialties, specialty) {
			return match
		}
	}

	if candidate.Priority != current.Priority {
		return candidate.Priority < current.Priority
	}

	if candidate.Remote != current.Remote {
		return !candidate.Remote
	}

	left, right := group.slots[index].model, group.slots[best].model
	if left.capacity == right.capacity {
		return left.active < right.active
	}

	return float64(left.active)/float64(left.capacity) < float64(right.active)/float64(right.capacity)
}
