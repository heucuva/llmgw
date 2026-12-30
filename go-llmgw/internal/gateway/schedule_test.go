package gateway

import (
	"testing"
	"time"

	"github.com/heucuva/go-llmgw/internal/codec"
	"github.com/heucuva/go-llmgw/internal/schedule"
)

func testSchedule(t *testing.T, data string) *schedule.Weekly {
	t.Helper()
	var hours schedule.Weekly
	if err := codec.Decode([]byte(data), &hours); err != nil {
		t.Fatal(err)
	}

	return &hours
}

func TestScheduledRouting(t *testing.T) {
	day := testSchedule(t, `{"timezone":"UTC","hours":["08:00-18:00"]}`)
	night := testSchedule(t, `{"timezone":"UTC","hours":["18:00-08:00"]}`)
	config := legacyConfig()
	config.Escalation = &EscalationPolicy{Cooldown: testCooldown, Schedule: day}
	config.Endpoints[0].Schedule = day
	config.Endpoints[1].Schedule = day
	classifier := config.Endpoints[1]
	classifier.Name, classifier.Schedule = "night-classifier", night
	primary := Endpoint{Name: "primary", Target: config.Endpoints[0].Target, Exceptional: true, Capacity: 1, Workloads: []Workload{Complex}, APIs: []string{ChatAPI}}
	secondary := primary
	secondary.Name, secondary.Schedule, secondary.Priority = "secondary", night, 20
	config.Endpoints = append(config.Endpoints, classifier, primary, secondary)
	if err := config.Validate(); err != nil {
		t.Fatal(err)
	}

	workers := newPool(config)
	now := time.Date(2026, time.December, 26, 17, 59, 0, 0, time.UTC)
	workers.now = func() time.Time { return now }
	reserve := func(work Workload, needs requirements, want string) func() {
		t.Helper()
		worker, release, err := workers.acquire(work, ChatAPI, needs)
		if err != nil || worker.Name != want {
			t.Fatalf("expected %s, got %q: %v",
				want,
				worker.Name,
				err)
		}

		return release
	}

	reserve(Classification, requirements{}, "classifier")()
	finish := reserve(Standard, requirements{}, DefaultName)
	reserve(Complex, requirements{escalation: "rescue"}, "primary")()
	now = now.Add(time.Minute)
	reserve(Classification, requirements{}, classifier.Name)()
	finish()
	needs := requirements{escalation: "rescue"}
	needs.taskID[0] = 1
	if workers.canEscalate(needs) {
		t.Fatal("overriding hours must not override the shared cooldown")
	}

	now = now.Add(time.Duration(testCooldown))
	if _, _, err := workers.acquire(Complex, ChatAPI, requirements{taskID: needs.taskID}); err != ErrBusy {
		t.Fatalf("scheduled closure alone must not trigger paid overflow: %v", err)
	}

	_, _, err := workers.acquireWorker(t.Context(), Complex, ChatAPI, requestFacts{API: ChatAPI}, requirements{taskID: needs.taskID})
	if busy, ok := err.(*capacityError); !ok || busy.reason != poolInactive || busy.pool == "" {
		t.Fatalf("expected a closed pool, not queue saturation or paid overflow: %v", err)
	}

	reserve(Complex, needs, secondary.Name)()
	config.Endpoints = config.Endpoints[:len(config.Endpoints)-1]
	config.Endpoints[0].Schedule = nil
	workers = newPool(config)
	workers.now = func() time.Time { return now }
	if workers.canEscalate(needs) {
		t.Fatal("closed pool should skip the second classifier judgment")
	}

	reserve(Complex, needs, DefaultName)()
	now = now.Add(14 * time.Hour)
	reserve(Complex, needs, primary.Name)()
}
