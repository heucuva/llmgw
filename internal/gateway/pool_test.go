package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/decision"
	"github.com/heucuva/llmgw/internal/units"
)

func TestPlannerPool(t *testing.T) {
	config := DefaultConfig()
	astra := *config.Model(DefaultName)
	astra.Name, astra.APIs = "astra", []string{ChatAPI}
	config.Model(DefaultName).ReasoningEfforts = []string{"low"}
	astra.ReasoningEfforts = []string{"low", "high", "xhigh"}
	astra.ReasoningEffort = "xhigh"
	config.Models = append(config.Models, astra)
	members := []Member{{Model: astra.Name}}
	config.Pool(exceptionalPool).Members = members
	config.Pools = append(config.Pools, PoolConfig{
		Name: plannerPool, Members: members,
		ReasoningEffortMap: map[string]string{"default": "high", "xhigh": "high", "max": "high"},
	})
	if config.Validate() == nil {
		t.Fatal("planner accepted anonymous clients")
	}

	dir := t.TempDir()
	config.APIKeys = &apikey.Config{Vault: filepath.Join(dir, "vault"), UnlockFile: filepath.Join(dir, "unlock")}
	if err := config.Validate(); err != nil {
		t.Fatal(err)
	}

	workers := newPool(config)
	planner, release, err := workers.acquirePlanner(t.Context(), ChatAPI, requirements{})
	if err != nil || planner.Name != astra.Name || workers.canEscalate(requirements{}) {
		t.Fatalf("planner did not reserve shared Astra capacity: %v", err)
	}

	for input, want := range map[string]string{"": "high", "xhigh": "high", "max": "high", "high": "high", "low": "low"} {
		if got := planner.mappedEffort(input); got != want {
			t.Errorf("planner effort %q mapped to %q, want %q", input, got, want)
		}
	}

	if specialist := workers.exceptional.slots[0].worker; specialist.ReasoningEffort != "xhigh" || specialist.mappedEffort("xhigh") != "xhigh" {
		t.Error("planner mapping changed exceptional effort")
	}

	release()
	if !workers.canEscalate(requirements{}) {
		t.Fatal("planning consumed the exceptional cooldown")
	}

	facts := requestFacts{API: ResponsesAPI, Effort: "xhigh"}
	needs := requirements{effort: facts.Effort, planning: true}
	if _, err := workers.acquireCoordinator(t.Context(), Complex, facts, needs); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("unsupported follow-up must not overflow to the specialist: %v", err)
	}

	worker, release, err := workers.acquire(Complex, ChatAPI, needs)
	if err != nil || !worker.Exceptional {
		t.Fatalf("expected normal overflow to remain available: %v", err)
	}

	release()
}

func TestPlannerQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		config := DefaultConfig()
		astra := *config.Model(DefaultName)
		astra.Name, astra.APIs = "astra", []string{ChatAPI}
		config.Models = append(config.Models, astra)
		members := []Member{{Model: astra.Name}}
		config.Pool(exceptionalPool).Members = members
		config.Pools = append(config.Pools, PoolConfig{Name: plannerPool, Members: members})
		config.Rules.Queue = []decision.Rule[QueueLimits]{
			{Then: QueueLimits{MaxWaiters: 1, Timeout: units.Duration(2 * time.Second)}},
		}

		workers := newPool(config)
		worker, release, err := workers.acquire(Complex, ChatAPI, requirements{escalation: "test"})
		if err != nil || worker.Name != astra.Name {
			t.Fatalf("expected exceptional reservation: %v", err)
		}

		start := time.Now()
		results := make(chan error, 1)
		wait := func(ctx context.Context) {
			_, done, err := workers.acquirePlanner(ctx, ChatAPI, requirements{})
			if err == nil {
				done()
			}

			results <- err
		}
		var progress progressTask
		go wait(context.WithValue(t.Context(), progressKey{}, &progress))
		synctest.Wait()
		if stage := progress.snapshot(); stage.Reason != "capacity" || stage.Position != 1 || stage.Pool != plannerPool {
			t.Fatalf("busy planner progress: %+v", stage)
		}

		if len(results) != 0 {
			t.Fatal("busy planner did not wait for shared capacity")
		}

		var busy *capacityError
		if _, _, err := workers.acquirePlanner(t.Context(), ChatAPI, requirements{}); !errors.As(err, &busy) || busy.reason != queueFull || busy.pool != plannerPool || !time.Now().Equal(start) {
			t.Fatal("full planner queue should immediately reject excess work")
		}

		release()
		if err := <-results; err != nil || !time.Now().Equal(start) {
			t.Fatalf("exceptional release did not wake the planner: %v", err)
		}

		_, release, err = workers.acquirePlanner(t.Context(), ChatAPI, requirements{})
		if err != nil {
			t.Fatal(err)
		}
		defer release()

		ctx, cancel := context.WithCancel(t.Context())
		go wait(ctx)
		synctest.Wait()
		cancel()
		if err := <-results; err != context.Canceled || len(workers.planner.waiters) != 0 {
			t.Fatal("canceled planner request did not leave the queue")
		}

		if _, _, err := workers.acquirePlanner(t.Context(), ChatAPI, requirements{}); !errors.As(err, &busy) || busy.reason != queueTimeout || busy.timeout != 2*time.Second || time.Since(start) != busy.timeout {
			t.Fatal("busy planner did not respect the configured timeout")
		}

		status := (&Handler{router: &router{workers: workers}}).Status()
		want := QueueStats{QueueFull: 1, QueueTimeout: 1}
		index := slices.IndexFunc(status.Pools, func(pool PoolStatus) bool { return pool.Name == plannerPool })
		if index < 0 || status.Pools[index].Queued != 0 || status.Pools[index].QueueStats != want || status.QueueStats != want {
			t.Fatalf("unexpected planner queue counts after releases, retries and cancellation: %+v", status.Pools)
		}
	})
}

func TestPlannerWaitInactive(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const cooldown = 15 * time.Minute
		config := DefaultConfig()
		model := config.Model(DefaultName)
		model.Cooldown, model.CooldownRequests = units.Duration(cooldown), new(1)
		config.Pools = append(config.Pools, PoolConfig{Name: plannerPool, Members: []Member{{Model: DefaultName}}})
		config.Rules.Queue = []decision.Rule[QueueLimits]{{Then: QueueLimits{
			MaxWaiters: 1, Timeout: units.Duration(16 * time.Minute), WaitInactive: true,
		}}}

		workers := newPool(config)
		_, release, err := workers.acquirePlanner(t.Context(), ResponsesAPI, requirements{})
		if err != nil {
			t.Fatal(err)
		}

		release()
		start := time.Now()
		result := make(chan error, 1)
		var progress progressTask
		progress.report(progressStage{Stage: "planning", Phase: "coordinator", Round: 2})
		watch := context.WithValue(t.Context(), progressKey{}, &progress)
		go func() {
			worker, done, err := workers.acquirePlanner(watch, ResponsesAPI, requirements{})
			if err == nil {
				err = worker.beginRequest()
				done()
			}

			result <- err
		}()
		synctest.Wait()
		handler := &Handler{router: &router{workers: workers}}
		status := handler.Status()
		index := slices.IndexFunc(status.Pools, func(pool PoolStatus) bool { return pool.Name == plannerPool })
		if index < 0 || status.Pools[index].Queued != 1 || status.Pools[index].Active != 0 || status.PoolInactive != 0 {
			t.Fatal("inactive planner must queue without occupying a slot")
		}

		const elapsed = 10 * time.Second
		time.Sleep(elapsed)
		if stage := progress.snapshot(); stage.Stage != "queued" || stage.Reason != "cooldown" || stage.Position != 1 || stage.Round != 2 || stage.Phase != "coordinator" || stage.QueuedMS != elapsed.Milliseconds() || stage.CooldownMS != (cooldown-elapsed).Milliseconds() {
			t.Fatalf("incorrect cooldown progress: %+v", stage)
		}

		var busy *capacityError
		if _, _, err := workers.acquirePlanner(t.Context(), ResponsesAPI, requirements{}); !errors.As(err, &busy) || busy.reason != queueFull {
			t.Fatal("an inactive pool must still enforce its waiter limit")
		}

		if err := <-result; err != nil || time.Since(start) < cooldown || time.Since(start) >= 16*time.Minute {
			t.Fatalf("planner resumed after %s: %v",
				time.Since(start),
				err)
		}

		if len(workers.planner.waiters) != 0 || workers.planner.active != 0 || progress.snapshot().Stage == "queued" {
			t.Fatal("planner left a waiter or reservation after the cooldown")
		}

		ctx, cancel := context.WithCancel(t.Context())
		go func() {
			_, _, err := workers.acquirePlanner(ctx, ResponsesAPI, requirements{})
			result <- err
		}()
		synctest.Wait()
		cancel()
		if err := <-result; !errors.Is(err, context.Canceled) || len(workers.planner.waiters) != 0 {
			t.Fatal("client cancellation did not remove an inactive planner waiter")
		}
	})
}

func TestResumedComponentReservesReopenedQuota(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const interval = 10 * time.Minute
		const timeout = 16 * time.Minute
		const agentPool = "agent-complex"
		config := DefaultConfig()
		model := config.Model(DefaultName)
		model.Capacity = 2
		model.Cooldown, model.CooldownRequests = units.Duration(interval), new(1)
		config.Pools = append(config.Pools, PoolConfig{
			Name: agentPool, Classifications: []Workload{agentPool}, Members: []Member{{Model: DefaultName}},
		})
		config.Rules.Queue = []decision.Rule[QueueLimits]{{Then: QueueLimits{
			MaxWaiters: 8, Timeout: units.Duration(timeout), WaitInactive: true,
		}}}

		workers := newPool(config)
		first, release, err := workers.acquire(Complex, ChatAPI, requirements{})
		if err != nil {
			t.Fatal(err)
		}

		if err := first.beginRequest(); err != nil {
			t.Fatal(err)
		}
		release()

		resume := func() (Endpoint, func(), error) {
			return workers.resumeComponent(t.Context(), agentPool, DefaultName, requestFacts{API: ResponsesAPI}, requirements{planning: true})
		}
		start := time.Now()
		worker, done, err := resume()
		if err != nil {
			t.Fatal(err)
		}
		defer done()

		if time.Since(start) < interval || time.Since(start) >= timeout {
			t.Fatal("expected the continuation to wait for the cooldown to reopen")
		}

		if _, other, err := workers.acquire(Complex, ChatAPI, requirements{}); err == nil {
			other()
			t.Error("a competing Chat request took the continuation's reopened quota")
		} else if !errors.Is(err, ErrBusy) {
			t.Fatal(err)
		}

		reopened := time.Now()
		result := make(chan error, 1)
		go func() {
			next, finish, err := resume()
			if err == nil {
				err = next.beginRequest()
				finish()
			}

			result <- err
		}()
		synctest.Wait()

		if err := worker.beginRequest(); err != nil {
			t.Fatalf("queued continuation failed at dispatch: %v", err)
		}

		if err := <-result; err != nil || time.Since(reopened) < interval || time.Since(reopened) >= timeout {
			t.Fatalf("second continuation should use the next allowance, got %v after %s",
				err,
				time.Since(reopened))
		}
	})
}

func TestQueueScheduleOpening(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		config := DefaultConfig()
		config.Model(DefaultName).Schedule = testSchedule(t, `{"timezone":"UTC","hours":["08:00-18:00"]}`)
		config.Rules.Queue = []decision.Rule[QueueLimits]{
			{When: `api == "responses"`, Then: QueueLimits{MaxWaiters: 1, Timeout: units.Duration(time.Minute), WaitInactive: true}},
			{Then: QueueLimits{MaxWaiters: 1, Timeout: units.Duration(time.Minute)}},
		}

		workers := newPool(config)
		start := time.Now()
		opening := time.Date(2026, time.December, 29, 8, 0, 0, 0, time.UTC)
		workers.now = func() time.Time { return opening.Add(time.Since(start) - 90*time.Second) }
		acquire := func(api string) error {
			_, release, err := workers.acquireWorker(t.Context(), Standard, api, requestFacts{API: api}, requirements{})
			if err == nil {
				release()
			}

			return err
		}

		var busy *capacityError
		if err := acquire(ChatAPI); !errors.As(err, &busy) || busy.reason != poolInactive || !time.Now().Equal(start) {
			t.Fatal("a rule without wait_inactive must still reject a closed schedule immediately")
		}

		if err := acquire(ResponsesAPI); !errors.As(err, &busy) || busy.reason != queueTimeout || time.Since(start) != time.Minute {
			t.Fatalf("closed schedule did not respect queue timeout: %v", err)
		}

		if err := acquire(ResponsesAPI); err != nil || workers.now().Before(opening) || workers.now().After(opening.Add(2*time.Second)) {
			t.Fatalf("scheduled worker did not resume on reopening: %v", err)
		}
	})
}

func TestComponentCapacityTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const timeout = 3 * time.Second
		config := DefaultConfig()
		members := []Member{{Model: DefaultName}}
		spare := *config.Model(DefaultName)
		spare.Name = "spare"
		config.Models = append(config.Models, spare)
		config.Pool(exceptionalPool).Members = []Member{{Model: DefaultName}, {Model: spare.Name}}
		config.Pools = append(config.Pools, PoolConfig{Name: plannerPool, Members: members})
		config.Rules.Queue = []decision.Rule[QueueLimits]{
			{Then: QueueLimits{MaxWaiters: 1, Timeout: units.Duration(timeout)}},
		}

		config.Planner.CapacityRecoveries = new(0)
		gateway := router{workers: newPool(config), planning: planningPolicy{PlannerPolicy: config.Planner.withDefaults()}}
		_, release, err := gateway.workers.acquirePlanner(t.Context(), ChatAPI, requirements{})
		if err != nil {
			t.Fatal(err)
		}

		part := component{Pool: exceptionalPool, Worker: DefaultName, Work: Complex, Messages: []planTurn{textTurn("user", "resume")}}
		plan := planState{Components: []component{part}, Options: make(map[string]json.RawMessage)}
		start := time.Now()
		status, err := gateway.runComponents(t.Context(), "owner", &plan, requestLog{})
		if status != http.StatusServiceUnavailable || !errors.Is(err, ErrBusy) || time.Since(start) != timeout {
			t.Fatalf("busy continuation returned HTTP %d after %s: %v",
				status,
				time.Since(start),
				err)
		}

		workers := gateway.workers
		if !workers.exceptional.slots[1].available(workers.exceptional) {
			t.Fatal("expected an idle alternative to the pinned model")
		}

		handler := &Handler{router: &gateway}
		for _, stream := range []bool{false, true} {
			activity := requestLog{
				ResponseWriter: httptest.NewRecorder(), stats: workers.stats, start: start,
				stage: plannerPool, resumedBy: "previous", api: ChatAPI,
			}
			activity.stats.begin()
			activity.Header().Set(EndpointHeader, "previous")
			activity.Header().Set(PoolHeader, plannerPool)
			if stream {
				activity.WriteHeader(http.StatusOK)
				gateway.planStreamError(&activity, ChatAPI, status, err)
			} else {
				gateway.writeRouteError(&activity, status, err)
			}

			activity.finish(t.Context())
			failure := handler.AdminFailures()[0]
			if failure.Model != "" || failure.Pinned != DefaultName || failure.Blocked != "capacity" ||
				failure.TimeoutMS != timeout.Milliseconds() || failure.Pool != part.Pool || failure.Code != queueTimeout ||
				activity.Header().Get(EndpointHeader) != "" || activity.resumedBy != "" {
				t.Fatalf("misattributed a failed reservation: %+v", failure)
			}

			if stream && (failure.Status != http.StatusOK || failure.ErrorStatus != status) || !stream && failure.Status != status {
				t.Fatalf("lost the terminal status: %+v", failure)
			}
		}

		results := make(chan error, 1)
		resume := func(ctx context.Context) {
			worker, done, err := workers.resumeComponent(ctx, part.Pool, part.Worker, requestFacts{API: ChatAPI}, requirements{})
			if err == nil {
				if worker.Name != part.Worker || worker.Pool != part.Pool {
					t.Error("continuation switched workers")
				}

				done()
			}

			results <- err
		}
		ctx, cancel := context.WithCancel(t.Context())
		go resume(ctx)
		synctest.Wait()
		cancel()
		if err := <-results; err != context.Canceled || len(workers.exceptional.waiters) != 0 {
			t.Fatal("cancelled continuation stayed in the queue")
		}

		go resume(t.Context())
		synctest.Wait()
		if len(workers.exceptional.waiters) != 1 {
			t.Fatal("expected a waiting exceptional component")
		}

		release()
		if err := <-results; err != nil || time.Since(start) != timeout || len(workers.exceptional.waiters) != 0 {
			t.Fatalf("planner release did not immediately wake the pinned component: %v", err)
		}
	})
}

func TestLiveQueueUpdate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		config := DefaultConfig()
		workers := newPool(config)
		_, release, err := workers.acquireClassifier(t.Context(), requestFacts{})
		if err != nil {
			t.Fatal(err)
		}

		defer release()
		start := time.Now()
		finished := make(chan time.Duration, 2)
		wait := func() {
			if _, _, err := workers.acquireClassifier(t.Context(), requestFacts{}); !errors.Is(err, ErrBusy) {
				t.Errorf("unexpected reservation: %v", err)
			}

			finished <- time.Since(start)
		}
		go wait()
		synctest.Wait()
		config.Rules.Queue = []decision.Rule[QueueLimits]{{Then: QueueLimits{MaxWaiters: 2, Timeout: units.Duration(2 * time.Minute)}}}
		policy, err := config.Rules.withDefaults().compile()
		if err != nil {
			t.Fatal(err)
		}

		workers.updateQueue(policy)
		go wait()
		if <-finished != 15*time.Second || <-finished != 2*time.Minute {
			t.Fatal("queue update did not preserve the old deadline and apply the new one")
		}
	})
}

func TestOrdinaryQueueEligibility(t *testing.T) {
	for _, work := range []Workload{Simple, Standard} {
		t.Run(string(work), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				config := DefaultConfig()
				other := *config.Model(DefaultName)
				other.Name, other.APIs, other.Priority = "lan", []string{ChatAPI}, new(20)
				config.Models = append(config.Models, other)
				group := config.Pool(string(work))
				group.Members = append(group.Members, Member{Model: other.Name})
				if work == Standard {
					group.Strategy = fastestStrategy
				}

				workers := newPool(config)
				_, releaseLocal, err := workers.acquire(work, ResponsesAPI, requirements{})
				if err != nil {
					t.Fatal(err)
				}

				_, releaseLAN, err := workers.acquire(work, ChatAPI, requirements{})
				if err != nil {
					t.Fatal(err)
				}

				assigned := make(chan string, 2)
				wait := func(api string) {
					worker, release, err := workers.acquireWorker(t.Context(), work, api, requestFacts{API: api}, requirements{})
					if err != nil {
						t.Error(err)
						return
					}

					assigned <- worker.Name
					release()
				}
				go wait(ResponsesAPI)
				synctest.Wait()
				go wait(ChatAPI)
				synctest.Wait()
				start := time.Now()
				releaseLAN()
				first := <-assigned
				elapsed := time.Since(start)
				releaseLocal()
				if second := <-assigned; first != other.Name || second != DefaultName || elapsed != 0 {
					t.Fatalf("got %s after %s, then %s; eligible Chat waiter should take LAN immediately", first, elapsed, second)
				}
			})
		})
	}
}

func TestWorkerBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const tick = 100 * time.Millisecond
		limits := QueueLimits{
			MaxWaiters: 1, Timeout: units.Duration(11 * tick), InitialBackoff: units.Duration(tick),
			MaxBackoff: units.Duration(4 * tick), BackoffFactor: 3,
		}
		config := DefaultConfig()
		config.Rules.Queue = []decision.Rule[QueueLimits]{{Then: limits}}
		workers := newPool(config)
		_, release, err := workers.acquire(Standard, ChatAPI, requirements{})
		if err != nil {
			t.Fatal(err)
		}

		defer release()
		start := time.Now()
		var checks []time.Duration
		workers.now = func() time.Time {
			checks = append(checks, time.Since(start))
			return time.Now()
		}
		_, _, err = workers.acquireWorker(t.Context(), Standard, ChatAPI, requestFacts{API: ChatAPI}, requirements{})
		want := []time.Duration{0, tick, 4 * tick, 8 * tick, 11 * tick}
		if !errors.Is(err, ErrBusy) || !slices.Equal(checks, want) {
			t.Fatalf("expected capped exponential checks at %v, got %v: %v",
				want,
				checks,
				err)
		}
	})
}

func TestClassifierQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const maxClassifierWaiters = 8
		workers := newPool(DefaultConfig())
		_, release, err := workers.acquireClassifier(t.Context(), requestFacts{})
		if err != nil {
			t.Fatal(err)
		}

		type result struct {
			index   int
			release func()
			err     error
		}
		start := time.Now()
		results := make(chan result, maxClassifierWaiters)
		var cancels []context.CancelFunc
		for index := range maxClassifierWaiters {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			cancels = append(cancels, cancel)
			go func() {
				_, done, err := workers.acquireClassifier(ctx, requestFacts{})
				results <- result{index, done, err}
			}()
			synctest.Wait()
		}

		if _, _, err := workers.acquireClassifier(t.Context(), requestFacts{}); !errors.Is(err, ErrBusy) || !time.Now().Equal(start) {
			t.Fatal("a full classifier queue must reject excess work immediately")
		}

		for _, index := range []int{2, 0} {
			cancels[index]()
			if got := <-results; got.index != index || got.err != context.Canceled || got.release != nil {
				t.Fatal("cancelled request consumed classifier capacity")
			}
		}

		for index := range maxClassifierWaiters {
			if index == 0 || index == 2 {
				continue
			}

			release()
			synctest.Wait()
			if len(results) != 1 || workers.classifiers.active != 1 {
				t.Fatal("expected exactly one reservation per released slot")
			}

			got := <-results
			if got.index != index || got.err != nil {
				t.Fatalf("expected request %d, got %d: %v",
					index,
					got.index,
					got.err)
			}

			release = got.release
		}

		release()
		if len(workers.classifiers.waiters) != 0 || workers.classifiers.active != 0 || !time.Now().Equal(start) {
			t.Fatal("queued work leaked capacity or waited for a timer instead of a release")
		}
	})
}

func TestClassifierCooldown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		config := DefaultConfig()
		config.Pool(classifierPool).Defaults.Cooldown = testCooldown
		workers := newPool(config)
		_, release, err := workers.acquireClassifier(t.Context(), requestFacts{})
		if err != nil {
			t.Fatal(err)
		}

		release()
		start := time.Now()
		if _, _, err := workers.acquireClassifier(t.Context(), requestFacts{}); !errors.Is(err, ErrBusy) || !time.Now().Equal(start) {
			t.Fatal("cooling classifiers should not queue requests")
		}
	})
}

func TestQueueRules(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		config := DefaultConfig()
		config.Rules.Queue = []decision.Rule[QueueLimits]{
			{When: `api == "responses"`, Then: QueueLimits{MaxWaiters: 0, Timeout: units.Duration(time.Second)}},
			{Then: QueueLimits{MaxWaiters: 1, Timeout: units.Duration(2 * time.Second)}},
		}
		if err := config.Validate(); err != nil {
			t.Fatal(err)
		}

		workers := newPool(config)
		_, release, err := workers.acquireClassifier(t.Context(), requestFacts{})
		if err != nil {
			t.Fatal(err)
		}
		defer release()

		for api, want := range map[string]time.Duration{ChatAPI: 2 * time.Second, ResponsesAPI: 0} {
			start := time.Now()
			if _, _, err := workers.acquireClassifier(t.Context(), requestFacts{API: api}); !errors.Is(err, ErrBusy) || time.Since(start) != want {
				t.Fatalf("unexpected queue wait for %s", api)
			}
		}
	})
}

func TestPoolReasoningEffortMap(t *testing.T) {
	config := DefaultConfig()
	config.Model(DefaultName).ReasoningEfforts = []string{"low"}
	config.Pool("standard").ReasoningEffortMap = map[string]string{"medium": "low", "low": "none", "default": "none"}
	if err := config.Validate(); err != nil {
		t.Fatal(err)
	}

	workers := newPool(config)
	worker, release, err := workers.acquire(Standard, ChatAPI, requirements{effort: "medium"})
	if err != nil {
		t.Fatal(err)
	}

	release()
	if worker.mappedEffort("medium") != "low" {
		t.Fatal("expected one mapping step from medium to low")
	}

	if _, _, err := workers.acquire(Standard, ChatAPI, requirements{effort: "low"}); err != ErrUnsupported {
		t.Fatal("worker does not support the mapped level none")
	}

	if _, _, err := workers.acquire(Complex, ChatAPI, requirements{effort: "medium"}); err != ErrUnsupported {
		t.Fatal("standard mapping leaked into the complex pool")
	}

	if _, _, err := workers.acquire(Standard, ChatAPI, requirements{}); err != ErrUnsupported {
		t.Fatal("omitted client effort must use the pool's default mapping")
	}

	_, release, err = workers.acquire(Classification, ChatAPI, requirements{retry: true})
	if err != nil {
		t.Fatalf("answer mapping blocked a local classification retry: %v", err)
	}

	release()
}

func TestNamedPoolReservations(t *testing.T) {
	config := DefaultConfig()
	config.Model(DefaultName).Capacity = 2
	config.Model(DefaultName).ReasoningEfforts = []string{"low", "high"}
	config.Pool("standard").Priority = 20
	config.Pools = append(config.Pools, PoolConfig{
		Name: "quick", Classifications: []Workload{Standard, Simple}, Priority: 5,
		Defaults: Settings{ReasoningEffort: "low"},
		Members:  []Member{{Model: DefaultName, Capacity: 1}},
	})
	if err := config.Validate(); err != nil {
		t.Fatal(err)
	}

	workers := newPool(config)
	reserve := func(label Workload, poolName, effort string) func() {
		t.Helper()
		worker, release, err := workers.acquire(label, ChatAPI, requirements{})
		if err != nil || worker.Pool != poolName || worker.ReasoningEffort != effort {
			t.Fatalf("%s: got %s/%q, want %s/%q: %v",
				label,
				worker.Pool,
				worker.ReasoningEffort,
				poolName,
				effort,
				err)
		}

		return release
	}

	first := reserve(Standard, "quick", "low")
	if _, _, err := workers.acquire(Standard, ChatAPI, requirements{targetPool: "quick"}); err != ErrBusy {
		t.Fatalf("explicit pool escaped to another standard pool: %v", err)
	}

	second := reserve(Standard, "standard", "")
	if _, _, err := workers.acquire(Complex, ResponsesAPI, requirements{}); err != ErrBusy {
		t.Fatal("a third pool exceeded the shared model capacity")
	}

	first()
	reserve(Simple, "simple", "")()
	reserve(Standard, "quick", "low")()
	second()
}

func TestContextExclusion(t *testing.T) {
	config := DefaultConfig()
	alternative := *config.Model(DefaultName)
	alternative.Name = "large"
	config.Models = append(config.Models, alternative)
	standard := config.Pool("standard")
	standard.Members = []Member{{Model: DefaultName, Settings: Settings{Priority: new(1)}}, {Model: alternative.Name, Settings: Settings{Priority: new(2)}}}
	workers := newPool(config)
	needs := requirements{contextRetry: &contextRetry{rejected: map[string]bool{DefaultName: true}}}
	worker, release, err := workers.acquire(Standard, ChatAPI, needs)
	if err != nil {
		t.Fatal(err)
	}

	release()
	if worker.Name != alternative.Name {
		t.Fatal("retried a model that cannot fit this request")
	}

	worker, release, err = workers.acquire(Standard, ChatAPI, requirements{})
	if err != nil {
		t.Fatal(err)
	}

	release()
	if worker.Name != DefaultName {
		t.Fatal("context exclusion leaked into the next request")
	}
}

func TestFastestPool(t *testing.T) {
	config := DefaultConfig()
	config.Runtime.FastestSamples = 2
	config.Runtime.FastestRefresh = units.Duration(time.Minute)
	other := *config.Model(DefaultName)
	other.Name, other.Priority = "lan", new(20)
	config.Models = append(config.Models, other)
	for _, label := range []string{"standard", "complex"} {
		group := config.Pool(label)
		group.Strategy = fastestStrategy
		group.Members = []Member{{Model: DefaultName}, {Model: other.Name}}
	}

	if err := config.Validate(); err != nil {
		t.Fatal(err)
	}

	workers := newPool(config)
	now := time.Unix(0, 0)
	workers.now = func() time.Time { return now }
	needs := requirements{identity: "editor", match: historyKey{1}}
	reserve := func(work Workload, want string, elapsed time.Duration) func() {
		t.Helper()
		worker, release, err := workers.acquire(work, ChatAPI, needs)
		if err != nil || worker.Name != want {
			t.Fatalf("%s picked %q, wanted %q: %v", work, worker.Name, want, err)
		}

		workers.recordResponse(worker, elapsed, true)
		workers.notePrefill(worker.Name, needs.identity, needs.match)
		return release
	}
	reserve(Standard, DefaultName, 4*time.Second)()
	reserve(Standard, other.Name, time.Second)()
	reserve(Standard, DefaultName, 4*time.Second)()
	reserve(Standard, other.Name, time.Second)()
	reserve(Complex, DefaultName, time.Second)()
	reserve(Complex, other.Name, 4*time.Second)()
	reserve(Complex, DefaultName, time.Second)()
	reserve(Complex, other.Name, 4*time.Second)()
	reserve(Complex, DefaultName, time.Second)()
	release := reserve(Standard, other.Name, time.Second)
	reserve(Standard, DefaultName, 4*time.Second)()
	release()
	resumed, release, err := workers.resumeComponent(t.Context(), "standard", DefaultName, requestFacts{API: ChatAPI}, needs)
	if err != nil || resumed.Name != DefaultName {
		t.Fatalf("pinned continuation moved to %q: %v", resumed.Name, err)
	}

	release()
	reserve(Standard, other.Name, 6*time.Second)()
	reserve(Standard, other.Name, 6*time.Second)()
	reserve(Standard, DefaultName, 4*time.Second)()
	now = now.Add(time.Minute / 2)
	reserve(Standard, DefaultName, 4*time.Second)()
	now = now.Add(time.Minute / 2)
	reserve(Standard, other.Name, time.Second)()
	reserve(Standard, DefaultName, 4*time.Second)()
	reserve(Standard, other.Name, time.Second)()
	workers.recordResponse(resumed, time.Millisecond, false)
	reserve(Standard, other.Name, time.Second)()
	now = now.Add(time.Minute)
	reserve(Standard, DefaultName, time.Second)()
	reserve(Standard, other.Name, time.Second)()
	reserve(Standard, DefaultName, time.Second)()
}

func TestFastestWarmup(t *testing.T) {
	config := DefaultConfig()
	config.Runtime.FastestSamples = 2
	for _, name := range []string{"first", "third"} {
		model := *config.Model(DefaultName)
		model.Name, model.Priority = name, new(20)
		config.Models = append(config.Models, model)
	}

	group := config.Pool("standard")
	group.Strategy = fastestStrategy
	group.Members = []Member{{Model: "first"}, {Model: DefaultName}, {Model: "third"}}
	workers := newPool(config)
	now := time.Unix(0, 0)
	workers.now = func() time.Time { return now }
	handler := &Handler{router: &router{workers: workers}}
	checkWarmup := func(want WarmupStatus) {
		t.Helper()
		for _, pool := range handler.Status().Pools {
			if pool.Name == group.Name {
				got := pool.Members[0].Warmup
				if got == nil || *got != want {
					t.Fatalf("first worker warm-up: got %+v, want %+v", got, want)
				}

				return
			}
		}

		t.Fatal("missing standard pool")
	}
	checkWarmup(WarmupStatus{Target: 2})
	needs := requirements{identity: "editor", match: historyKey{1}}
	assign := func(want string, elapsed time.Duration) {
		t.Helper()
		worker, release, err := workers.acquire(Standard, ChatAPI, needs)
		if err != nil || worker.Name != want {
			t.Fatalf("picked %q, wanted %q: %v", worker.Name, want, err)
		}

		defer release()
		workers.notePrefill(worker.Name, needs.identity, needs.match)
		workers.recordResponse(worker, elapsed, true)
	}

	assign("first", 3*time.Second)
	assign(DefaultName, 2*time.Second)
	checkWarmup(WarmupStatus{Samples: 1, Target: 2})
	resumed, release, err := workers.resumeComponent(t.Context(), group.Name, "first", requestFacts{API: ChatAPI}, needs)
	if err != nil || resumed.Name != "first" {
		t.Fatalf("resumed %q, wanted first: %v", resumed.Name, err)
	}

	workers.recordResponse(resumed, 3*time.Second, true)
	release()
	assign("third", time.Second)
	assign("first", 3*time.Second)
	assign(DefaultName, 2*time.Second)
	assign("third", time.Second)
	assign("third", time.Second)
	checkWarmup(WarmupStatus{Samples: 2, Target: 2})
	workers.recordResponse(resumed, time.Second, false)
	checkWarmup(WarmupStatus{Samples: 2, Target: 2, Failed: true})
	now = now.Add(time.Duration(workers.runtime.FastestRefresh))
	checkWarmup(WarmupStatus{Target: 2, Stale: true})
}

func TestRankedWorkers(t *testing.T) {
	for _, strategy := range []string{priorityStrategy, roundRobinStrategy, fastestStrategy} {
		t.Run(strategy, func(t *testing.T) {
			config := DefaultConfig()
			group := config.Pool(string(Standard))
			group.Strategy = strategy
			for _, name := range []string{"second", "first"} {
				model := *config.Model(DefaultName)
				model.Name, model.Capacity, model.APIs = name, 1, []string{ChatAPI}
				config.Models = append(config.Models, model)
				group.Members = append(group.Members, Member{Model: name})
			}

			config.Rules.Route = []decision.Rule[RoutePreference]{{Then: RoutePreference{Prefer: []string{"first", "second"}}}}
			workers := newPool(config)
			needs := requirements{identity: "editor", match: historyKey{1}, route: &config.Rules.Route[0].Then}
			workers.notePrefill(DefaultName, needs.identity, needs.match)
			reserve := func(work Workload, api, want string) func() {
				t.Helper()
				worker, release, err := workers.acquire(work, api, needs)
				if err != nil || worker.Name != want {
					t.Fatalf("ranked selection got %q, want %q: %v",
						worker.Name,
						want,
						err)
				}

				return release
			}

			reserve(Simple, ChatAPI, DefaultName)()
			reserve(Standard, ResponsesAPI, DefaultName)()
			first := reserve(Standard, ChatAPI, "first")
			second := reserve(Standard, ChatAPI, "second")
			reserve(Standard, ChatAPI, DefaultName)()
			first()
			second()
			needs.contextRetry = &contextRetry{rejected: map[string]bool{"first": true}}
			reserve(Standard, ChatAPI, "second")()
		})
	}
}

func TestAuthenticatedRoundRobin(t *testing.T) {
	config := DefaultConfig()
	for _, name := range []string{"second", "third"} {
		model := *config.Model(DefaultName)
		model.Name = name
		config.Models = append(config.Models, model)
		for _, label := range []string{"standard", "complex"} {
			group := config.Pool(label)
			group.Strategy = roundRobinStrategy
			group.Members = append(group.Members, Member{Model: name})
		}
	}

	workers := newPool(config)
	needs := requirements{identity: "editor", match: historyKey{1}}
	reserve := func(work Workload, want string) func() {
		t.Helper()
		worker, release, err := workers.acquire(work, ChatAPI, needs)
		if err != nil || worker.Name != want {
			t.Fatalf("%s picked %q, wanted %q: %v", work, worker.Name, want, err)
		}

		workers.notePrefill(worker.Name, needs.identity, needs.match)
		return release
	}
	reserve(Standard, DefaultName)()
	reserve(Standard, "second")()
	reserve(Complex, DefaultName)()
	resumed, release, err := workers.resumeComponent(t.Context(), "standard", DefaultName, requestFacts{API: ChatAPI}, needs)
	if err != nil || resumed.Name != DefaultName {
		t.Fatalf("continuation moved to %q: %v", resumed.Name, err)
	}

	release()
	reserve(Standard, "third")()
	reserve(Complex, "second")()
	release = reserve(Standard, DefaultName)
	reserve(Complex, "third")()
	reserve(Complex, "second")()
	release()
}

func TestModelCooldownRequests(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, request *http.Request) {
		out.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	config := DefaultConfig()
	model := config.Model(DefaultName)
	model.BaseURL = server.URL
	model.Cooldown = testCooldown
	model.Schedule = testSchedule(t, `{"timezone":"UTC","days":["mon","tue","wed","thu","fri"],"hours":["09:00-17:00"]}`)
	workers := newPool(config)
	now := time.Date(2026, time.December, 28, 9, 0, 0, 0, time.UTC)
	workers.now = func() time.Time { return now }
	worker, release, err := workers.acquire(Standard, ChatAPI, requirements{})
	if err != nil {
		t.Fatal(err)
	}

	post := func(want error) {
		t.Helper()
		response, err := worker.post(t.Context(), ChatAPI, struct{}{})
		if response != nil {
			response.Body.Close()
		}

		if !errors.Is(err, want) {
			t.Fatalf("send: got %v, want %v", err, want)
		}
	}
	now = now.Add(time.Minute)
	post(nil)
	post(ErrBusy)
	release()
	now = now.Add(time.Duration(testCooldown) - time.Nanosecond)
	if _, _, err := workers.acquire(Simple, ChatAPI, requirements{}); !errors.Is(err, ErrBusy) {
		t.Fatalf("fresh assignment in another pool bypassed the interval: %v", err)
	}

	facts := requestFacts{API: ChatAPI}
	if _, _, err := workers.resumeComponent(t.Context(), worker.Pool, worker.Name, facts, requirements{}); !errors.Is(err, ErrBusy) {
		t.Fatalf("tool continuation bypassed the interval: %v", err)
	}

	now = now.Add(time.Nanosecond)
	worker, release, err = workers.resumeComponent(t.Context(), worker.Pool, worker.Name, facts, requirements{})
	if err != nil {
		t.Fatal(err)
	}

	post(nil)
	release()
	now = time.Date(2026, time.December, 28, 16, 59, 59, 0, time.UTC)
	worker, release, err = workers.acquire(Standard, ChatAPI, requirements{})
	if err != nil {
		t.Fatal(err)
	}

	defer release()
	now = now.Add(time.Second)
	post(ErrBusy)
}

func TestRollingModelCooldown(t *testing.T) {
	config := DefaultConfig()
	model := config.Model(DefaultName)
	model.Cooldown, model.CooldownRequests = testCooldown, new(2)
	workers := newPool(config)
	now := time.Unix(0, 0)
	workers.now = func() time.Time { return now }
	worker, release, err := workers.acquire(Standard, ChatAPI, requirements{})
	if err != nil {
		t.Fatal(err)
	}

	now = now.Add(time.Minute)
	first := now
	if err := worker.beginRequest(); err != nil {
		t.Fatal(err)
	}

	now = now.Add(time.Minute)
	if err := worker.beginRequest(); err != nil {
		t.Fatalf("second send: %v", err)
	}

	if err := worker.beginRequest(); !errors.Is(err, ErrBusy) {
		t.Fatalf("third send bypassed the limit: %v", err)
	}

	release()
	reloaded := newPool(config)
	reloaded.inherit(workers)
	reloaded.now = workers.now
	workers = reloaded
	now = first.Add(time.Duration(testCooldown) - time.Nanosecond)
	if _, _, err := workers.acquire(Simple, ChatAPI, requirements{}); !errors.Is(err, ErrBusy) {
		t.Fatalf("another pool reopened before the first dispatch expired: %v", err)
	}

	facts := requestFacts{API: ChatAPI}
	if _, _, err := workers.resumeComponent(t.Context(), worker.Pool, worker.Name, facts, requirements{}); !errors.Is(err, ErrBusy) {
		t.Fatalf("pinned continuation bypassed the limit: %v", err)
	}

	now = now.Add(time.Nanosecond)
	worker, release, err = workers.resumeComponent(t.Context(), worker.Pool, worker.Name, facts, requirements{})
	if err != nil {
		t.Fatal(err)
	}

	defer release()
	if err := worker.beginRequest(); err != nil {
		t.Fatalf("first allowance did not reopen: %v", err)
	}

	if err := worker.beginRequest(); !errors.Is(err, ErrBusy) {
		t.Fatalf("both allowances reopened together: %v", err)
	}

	now = now.Add(time.Minute)
	if err := worker.beginRequest(); err != nil {
		t.Fatalf("second allowance did not reopen: %v", err)
	}
}

func TestOverlappingCooldownReservations(t *testing.T) {
	config := DefaultConfig()
	model := config.Model(DefaultName)
	model.Capacity, model.Cooldown, model.CooldownRequests = 3, testCooldown, new(2)
	workers := newPool(config)
	workers.now = func() time.Time { return time.Unix(0, 0) }
	first, releaseFirst, err := workers.acquire(Standard, ChatAPI, requirements{})
	if err != nil {
		t.Fatal(err)
	}

	defer releaseFirst()
	second, releaseSecond, err := workers.acquire(Simple, ChatAPI, requirements{})
	if err != nil {
		t.Fatal(err)
	}

	defer releaseSecond()
	if _, _, err := workers.acquire(Complex, ChatAPI, requirements{}); err != ErrBusy {
		t.Fatalf("third reservation bypassed the shared limit: %v", err)
	}

	if err := second.beginRequest(); err != nil {
		t.Fatal(err)
	}

	if err := second.beginRequest(); !errors.Is(err, ErrBusy) {
		t.Fatalf("retry used the other reservation: %v", err)
	}

	if err := first.beginRequest(); err != nil {
		t.Fatalf("first reservation lost its allowance: %v", err)
	}
}

func TestPoolTimersAndStrategy(t *testing.T) {
	config := DefaultConfig()
	other := *config.Model(DefaultName)
	other.Name, other.Priority = "backup", new(50)
	config.Models = append(config.Models, other)
	standard := config.Pool("standard")
	standard.Members = append(standard.Members, Member{Model: other.Name})
	standard.Capacity, standard.Strategy = 1, roundRobinStrategy
	standard.Defaults.Cooldown = units.Duration(time.Minute)
	workers := newPool(config)
	now := time.Unix(0, 0)
	workers.now = func() time.Time { return now }
	first, release, err := workers.acquire(Standard, ChatAPI, requirements{})
	if err != nil || first.Name != DefaultName {
		t.Fatal("expected the first member")
	}

	now = now.Add(time.Minute)
	if _, _, err := workers.acquire(Standard, ChatAPI, requirements{}); err != ErrBusy {
		t.Fatal("pool capacity exceeded despite idle backup model")
	}

	release()
	second, release, err := workers.acquire(Standard, ChatAPI, requirements{})
	if err != nil || second.Name != other.Name {
		t.Fatal("pool did not rotate independently of model priorities")
	}

	release()
	if _, _, err := workers.acquire(Standard, ChatAPI, requirements{}); err != ErrBusy {
		t.Fatal("pool timer was not shared")
	}

	config.Model(DefaultName).Cooldown = units.Duration(time.Minute)
	config.Pool("simple").Members[0].Cooldown = units.Duration(time.Second)
	config.Pool("simple").Members[0].CooldownRequests = new(2)
	workers = newPool(config)
	workers.now = func() time.Time { return now }
	_, release, err = workers.acquire(Complex, ChatAPI, requirements{})
	if err != nil {
		t.Fatal(err)
	}

	release()
	second, release, err = workers.acquire(Standard, ChatAPI, requirements{})
	if err != nil || second.Name != other.Name {
		t.Fatal("model cooldown did not span pools")
	}

	release()
	for range 2 {
		_, release, err = workers.acquire(Simple, ChatAPI, requirements{})
		if err != nil {
			t.Fatal("member timer was not independent")
		}

		release()
	}

	if _, _, err := workers.acquire(Simple, ChatAPI, requirements{}); err != ErrBusy {
		t.Fatalf("member exceeded its own allowance: %v", err)
	}
}

func TestQuotaRetryPrefersCurrentPool(t *testing.T) {
	config := DefaultConfig()
	primary := *config.Model(DefaultName)
	primary.Name = "primary"
	backup := primary
	backup.Name = "backup"
	config.Models = append(config.Models, primary, backup)
	config.Pool("simple").Classifications = []Workload{Simple, Standard}
	config.Pool("simple").Priority = 10
	group := config.Pool("standard")
	group.Priority = 20
	group.Members = []Member{{Model: primary.Name}, {Model: backup.Name}}
	workers := newPool(config)
	_, unblock, err := workers.acquire(Simple, ChatAPI, requirements{})
	if err != nil {
		t.Fatal(err)
	}

	worker, release, err := workers.acquire(Standard, ChatAPI, requirements{})
	if err != nil {
		t.Fatal(err)
	}

	unblock()
	workers.coolQuota(worker.Name)
	release()
	previous := reservation{worker: worker, facts: requestFacts{API: ChatAPI}, work: Standard}
	needs := requirements{quotaRetry: &quotaRetry{rejected: map[string]bool{worker.Name: true}, overflow: true}}
	next, err := workers.reselect(t.Context(), previous, needs)
	if err != nil {
		t.Fatal(err)
	}

	defer next.release()
	if next.worker.Pool != group.Name || next.worker.Name == worker.Name {
		t.Fatalf("wanted backup in %s, got %s in %s",
			group.Name,
			next.worker.Name,
			next.worker.Pool)
	}
}

func TestCustomOverflow(t *testing.T) {
	config := DefaultConfig()
	config.Classification.Labels = map[Workload]Label{"research": {Description: "Compare evidence"}}
	config.Pool("complex").Classifications = []Workload{Complex, "research"}
	config.Models = append(config.Models, Model{Name: "specialist", Target: Target{BaseURL: OllamaURL, Model: "large"}, Capacity: 1, APIs: []string{ChatAPI}})
	group := config.Pool(exceptionalPool)
	group.Classifications = []Workload{"research"}
	group.Members = []Member{{Model: "specialist"}}
	if err := config.Validate(); err != nil {
		t.Fatal(err)
	}

	workers := newPool(config)
	_, release, err := workers.acquire(Complex, ChatAPI, requirements{})
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	if _, _, err := workers.acquire(Complex, ChatAPI, requirements{}); err != ErrBusy {
		t.Fatal("unlisted classification escaped to exceptional overflow")
	}

	if _, _, err := workers.acquire("research", ChatAPI, requirements{targetPool: "complex"}); err != ErrBusy {
		t.Fatalf("explicit pool escaped to exceptional overflow: %v", err)
	}

	worker, release, err := workers.acquire("research", ChatAPI, requirements{})
	if err != nil || !worker.Exceptional {
		t.Fatal("configured label could not use exceptional overflow")
	}

	release()
	if _, _, err := workers.acquire("research", ChatAPI, requirements{taskID: [sha256.Size]byte{1}}); err != ErrBusy {
		t.Fatal("custom classification bypassed the shared cooldown")
	}

	group.Classifications = []Workload{Complex}
	workers = newPool(config)
	workers.coolQuota(DefaultName)
	if _, _, err := workers.acquire(Complex, ChatAPI, requirements{targetPool: "complex"}); err != errInsufficientQuota {
		t.Fatalf("fixed stage escaped to a specialist after a quota failure: %v", err)
	}

	category := requirements{targetPool: "complex", categoryStep: &WorkflowStep{}}
	worker, release, err = workers.acquire(Complex, ChatAPI, category)
	if err != nil || !worker.Exceptional {
		t.Fatalf("eligible quota-exhausted category did not overflow: %v", err)
	}

	release()
}

func TestRouting(t *testing.T) {
	local := Endpoint{Name: "local", Capacity: 1, Workloads: []Workload{Simple}, APIs: []string{"responses"}}
	second := local
	second.Name = "second"
	public := local
	public.Name = "public"
	public.Remote = true
	public.Workloads = append(public.Workloads, Complex)
	endpoints := []Endpoint{public, local, second}
	workers := newPool(Config{Endpoints: endpoints})

	reserve := func(name string) func() {
		t.Helper()
		worker, release, err := workers.acquire(Simple, ResponsesAPI, requirements{})
		if err != nil || worker.Name != name {
			t.Fatalf("want %s, got %s: %v",
				name,
				worker.Name,
				err)
		}

		return release
	}

	first := reserve("local")
	defer reserve("second")()
	if _, _, err := workers.acquire(Simple, ResponsesAPI, requirements{}); err != ErrBusy {
		t.Fatalf("saturated local pool: %v", err)
	}

	if _, _, err := workers.acquire(Complex, ResponsesAPI, requirements{}); err != ErrUnsupported {
		t.Fatalf("remote-only workload: %v", err)
	}

	first()
	reserve("local")()
	workers = newPool(Config{Endpoints: endpoints, AllowRemote: true})
	defer reserve("local")()
	defer reserve("second")()
	reserve("public")()
}

func TestPrioritiesAndCapabilities(t *testing.T) {
	primary := Endpoint{Name: "primary", Capacity: 1, Priority: 10, Workloads: []Workload{Simple}, APIs: []string{ChatAPI}}
	backup := Endpoint{Name: "backup", Capacity: 4, Priority: 20, Workloads: []Workload{Simple, Complex}, APIs: []string{ChatAPI, ResponsesAPI}}
	public := backup
	public.Name = "public"
	public.Remote = true
	public.Priority = 30
	workers := newPool(Config{Endpoints: []Endpoint{public, backup, primary}, AllowRemote: true})
	for _, task := range []struct {
		work Workload
		api  string
		want string
	}{
		{Simple, ChatAPI, "primary"},
		{Simple, ChatAPI, "backup"},
		{Complex, ChatAPI, "backup"},
		{Simple, ResponsesAPI, "backup"},
		{Complex, ResponsesAPI, "backup"},
		{Complex, ChatAPI, "public"},
	} {
		worker, release, err := workers.acquire(task.work, task.api, requirements{})
		if err != nil {
			t.Fatal(err)
		}

		defer release()
		if worker.Name != task.want {
			t.Fatalf("got %s, want %s",
				worker.Name,
				task.want)
		}
	}

	if _, _, err := workers.acquire(Standard, ChatAPI, requirements{}); err != ErrUnsupported {
		t.Fatalf("unsupported task: %v", err)
	}
}

func TestWorkerRequirements(t *testing.T) {
	fixed := Endpoint{ReasoningEffort: "high"}
	adjustable := Endpoint{Vision: true, ReasoningEffort: "xhigh", ReasoningEfforts: []string{"low", "high", "xhigh"}}
	for _, test := range []struct {
		worker Endpoint
		needs  requirements
		want   bool
	}{
		{Endpoint{}, requirements{}, true},
		{Endpoint{}, requirements{effort: "high"}, false},
		{fixed, requirements{}, true},
		{fixed, requirements{effort: "high"}, true},
		{fixed, requirements{effort: "low"}, false},
		{fixed, requirements{vision: true, effort: "high"}, false},
		{adjustable, requirements{vision: true, effort: "low"}, true},
		{adjustable, requirements{vision: true, effort: "medium"}, false},
	} {
		if test.worker.supports(test.needs) != test.want {
			t.Errorf("worker %+v: requirements %+v, want %t",
				test.worker,
				test.needs,
				test.want)
		}
	}
}

func TestCapabilityRouting(t *testing.T) {
	primary := Endpoint{Name: "fixed", FixedReasoningEffort: "low", Workloads: []Workload{Standard}, APIs: []string{ChatAPI}, Capacity: 1}
	backup := Endpoint{Name: "adjustable", Vision: true, ReasoningEfforts: []string{"low", "high"}, Workloads: primary.Workloads, APIs: primary.APIs, Capacity: 1, Priority: 10}
	workers := newPool(Config{Endpoints: []Endpoint{primary, backup}})
	for _, needs := range []requirements{{effort: "high"}, {vision: true, effort: "low"}} {
		worker, release, err := workers.acquire(Standard, ChatAPI, needs)
		if err != nil || worker.Name != backup.Name {
			t.Fatalf("%+v: selected %s: %v",
				needs,
				worker.Name,
				err)
		}

		if _, _, err := workers.acquire(Standard, ChatAPI, needs); err != ErrBusy {
			t.Fatalf("expected busy, got %v", err)
		}

		release()
	}

	worker, release, err := workers.acquire(Standard, ChatAPI, requirements{effort: "low"})
	if err != nil || worker.Name != primary.Name {
		t.Fatal("matching fixed worker was skipped")
	}

	defer release()
	if _, _, err := workers.acquire(Standard, ChatAPI, requirements{effort: "xhigh"}); err != ErrUnsupported {
		t.Fatalf("expected unsupported, got %v", err)
	}
}

func TestQwenPool(t *testing.T) {
	config, err := Load("../../examples/qwen4/pool.json")
	if err != nil {
		t.Fatal(err)
	}

	if err := config.Validate(); err != nil {
		t.Fatal(err)
	}

	if config.AllowRemote || len(config.Models) != 4 || !config.Models[2].Disabled || config.Pool(classifierPool).Members[0].Model != "classifier" {
		t.Fatal("expected three answering workers and a classifier with LAN and paid overflow initially off")
	}

	workers := newPool(config)
	var needs requirements
	reserve := func(work Workload, name string) func() {
		t.Helper()
		worker, release, err := workers.acquire(work, ChatAPI, needs)
		if err != nil || worker.Name != name {
			t.Fatalf("%s: got %q, want %q: %v",
				work,
				worker.Name,
				name,
				err)
		}

		return release
	}

	busy := func(work Workload, api string) {
		t.Helper()
		if worker, _, err := workers.acquire(work, api, requirements{}); err != ErrBusy {
			t.Fatalf("expected busy for %s on %s, got %q: %v",
				work,
				api,
				worker.Name,
				err)
		}
	}

	local := reserve(Simple, "local")
	busy(Complex, ChatAPI)
	local()

	config.AllowRemote = true
	workers = newPool(config)
	local = reserve(Standard, "local")
	lan := reserve(Standard, "qwen-lan")
	busy(Complex, ChatAPI)
	local()
	lan()

	config.Models[2].Disabled = false
	workers = newPool(config)
	for _, identity := range []string{"alice", "bob", "carol"} {
		needs.identity = identity
		release := reserve(Complex, "local")
		workers.notePrefill("local", identity, needs.match)
		release()
	}

	workers.notePrefill("astra", needs.identity, needs.match)
	reserve(Standard, "local")()
	local = reserve(Complex, "local")
	busy(Complex, ResponsesAPI)
	lan = reserve(Complex, "qwen-lan")
	busy(Simple, ChatAPI)
	busy(Standard, ChatAPI)
	busy(Complex, ResponsesAPI)
	astra := reserve(Complex, "astra")
	busy(Complex, ChatAPI)
	astra()
	lan()
	reserve(Complex, "qwen-lan")()
	local()
	reserve(Complex, "local")()
}

func TestEscalationAllowance(t *testing.T) {
	config := legacyConfig()
	config.AllowRemote = true
	config.Escalation = &EscalationPolicy{Cooldown: testCooldown}
	paid := Endpoint{Name: "paid", Target: Target{BaseURL: "https://example.com/v1", Model: "paid"}, Remote: true,
		Capacity: 1, Workloads: []Workload{Complex}, APIs: []string{ChatAPI}, Exceptional: true}
	config.Endpoints = append(config.Endpoints, paid)
	if err := config.Validate(); err != nil {
		t.Fatal(err)
	}

	workers := newPool(config)
	now := time.Unix(0, 0)
	workers.now = func() time.Time { return now }
	first := requirements{escalation: "stall", taskID: sha256.Sum256([]byte("first"))}
	second := requirements{taskID: sha256.Sum256([]byte("second"))}
	reserve := func(needs requirements, want string) func() {
		t.Helper()
		worker, release, err := workers.acquire(Complex, ChatAPI, needs)
		if err != nil || worker.Name != want {
			t.Fatalf("expected %s, got %q: %v",
				want,
				worker.Name,
				err)
		}

		return release
	}

	reserve(first, "paid")()
	now = now.Add(time.Duration(testCooldown) - time.Nanosecond)
	if workers.canEscalate(second) {
		t.Fatal("releasing a slot reset the cooldown")
	}

	local := reserve(second, DefaultName)
	if _, _, err := workers.acquire(Complex, ChatAPI, second); err != ErrBusy {
		t.Fatalf("ordinary overflow bypassed cooldown: %v", err)
	}

	now = now.Add(time.Nanosecond)
	if workers.canEscalate(first) || !workers.canEscalate(second) {
		t.Fatal("repeat protection must be task-specific")
	}

	reserve(second, "paid")()
	local()
	now = now.Add(time.Duration(testCooldown))
	reserve(first, DefaultName)()
	config.AllowRemote = false
	workers = newPool(config)
	reserve(first, DefaultName)()
}

func TestIndependentCooldown(t *testing.T) {
	shared := Endpoint{Name: "shared", Exceptional: true, Capacity: 2, Workloads: []Workload{Complex}, APIs: []string{ChatAPI}}
	other := shared
	other.Name = "other"
	independent := shared
	independent.Name = "independent"
	independent.Cooldown = units.Duration(250 * time.Millisecond)
	independent.Specialties = []string{"debugging"}
	for _, strategy := range []string{priorityStrategy, roundRobinStrategy, specializationStrategy} {
		t.Run(strategy, func(t *testing.T) {
			workers := newPool(Config{Endpoints: []Endpoint{shared, other, independent}, Escalation: &EscalationPolicy{Cooldown: testCooldown, Strategy: strategy}})
			now := time.Unix(0, 0)
			workers.now = func() time.Time { return now }
			reserve := func(id byte, want string) {
				t.Helper()
				needs := requirements{escalation: "rescue"}
				needs.taskID[0] = id
				if id == 3 {
					needs.specialty = "debugging"
				}

				if workers.canEscalate(needs) != (want != "") {
					t.Fatalf("incorrect eligibility for task %d", id)
				}

				worker, release, err := workers.acquire(Complex, ChatAPI, needs)
				if want == "" && err == ErrBusy {
					return
				}

				if err != nil || worker.Name != want {
					t.Fatalf("want %q, got %q: %v",
						want,
						worker.Name,
						err)
				}

				release()
			}

			reserve(1, "shared")
			reserve(1, "")
			reserve(2, "independent")
			now = now.Add(250*time.Millisecond - time.Nanosecond)
			reserve(3, "")
			now = now.Add(time.Nanosecond)
			reserve(3, "independent")
			now = time.Unix(0, 0).Add(time.Duration(testCooldown) - time.Nanosecond)
			reserve(4, "independent")
			now = now.Add(time.Nanosecond)
			reserve(5, "shared")
		})
	}
}

func TestSpecialistStrategies(t *testing.T) {
	first := Endpoint{Name: "primary", Exceptional: true, Priority: 10, Capacity: 1, Workloads: []Workload{Complex}, APIs: []string{ChatAPI}}
	second := first
	second.Name, second.Priority, second.Vision = "second", 20, true
	second.Specialties = []string{"debugging"}
	for _, test := range []struct{ strategy, initial, next string }{
		{"", "primary", "primary"},
		{priorityStrategy, "primary", "primary"},
		{roundRobinStrategy, "primary", "second"},
		{specializationStrategy, "second", "primary"},
	} {
		t.Run(test.strategy, func(t *testing.T) {
			workers := newPool(Config{Endpoints: []Endpoint{first, second}, Escalation: &EscalationPolicy{Cooldown: testCooldown, Strategy: test.strategy}})
			initial := requirements{escalation: "rescue", specialty: "debugging", taskID: sha256.Sum256([]byte("one"))}
			next := requirements{specialty: "math", taskID: sha256.Sum256([]byte("two"))}
			worker, release, err := workers.acquire(Standard, ChatAPI, initial)
			if err != nil || worker.Name != test.initial {
				t.Fatalf("promotion: %s %v",
					worker.Name,
					err)
			}

			release()
			if _, _, err := workers.acquire(Complex, ChatAPI, next); err != ErrBusy {
				t.Fatal("second specialist bypassed shared cooldown")
			}

			workers.now = func() time.Time { return time.Now().Add(time.Duration(testCooldown)) }
			if workers.canEscalate(initial) || !workers.canEscalate(requirements{vision: true}) {
				t.Fatal("wrong repeat or capability eligibility")
			}

			worker, release, err = workers.acquire(Complex, ChatAPI, next)
			if err != nil || worker.Name != test.next {
				t.Fatalf("overflow: %s %v",
					worker.Name,
					err)
			}

			release()
		})
	}
}

func TestSpread(t *testing.T) {
	small := Endpoint{Name: "small", Capacity: 2, Workloads: []Workload{Simple}, APIs: []string{ChatAPI}}
	large := small
	large.Name = "large"
	large.Capacity = 4
	workers := newPool(Config{Endpoints: []Endpoint{small, large}})
	for _, want := range []string{"small", "large", "large"} {
		worker, release, err := workers.acquire(Simple, ChatAPI, requirements{})
		if err != nil || worker.Name != want {
			t.Fatalf("expected %s, got %s: %v",
				want,
				worker.Name,
				err)
		}

		defer release()
	}
}

func TestConcurrentCapacity(t *testing.T) {
	const requests = 50
	worker := Endpoint{Name: "first", Capacity: 3, Workloads: []Workload{Simple}, APIs: []string{ChatAPI}}
	other := worker
	other.Name = "second"
	workers := newPool(Config{Endpoints: []Endpoint{worker, other}})
	slots := make(chan func(), requests)
	var group sync.WaitGroup
	for range requests {
		group.Go(func() {
			_, release, err := workers.acquire(Simple, ChatAPI, requirements{})
			if err == nil {
				slots <- release
			} else if err != ErrBusy {
				t.Errorf("unexpected error: %v", err)
			}
		})
	}

	group.Wait()
	close(slots)
	if len(slots) != 2*int(worker.Capacity) {
		t.Fatalf("reserved %d slots", len(slots))
	}

	for release := range slots {
		release()
	}
}
