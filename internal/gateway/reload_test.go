package gateway

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/heucuva/llmgw/internal/decision"
	"github.com/heucuva/llmgw/internal/npu"
	"github.com/heucuva/llmgw/internal/units"
)

func TestProfileDiff(t *testing.T) {
	current, next := DefaultConfig(), DefaultConfig()
	next.Runtime = next.Runtime.WithDefaults()
	next.ExplicitDefaults = true
	if change := profileDiff(current, next); len(change.Fields) != 0 {
		t.Fatalf("explicit defaults changed the profile: %+v", change)
	}

	next.Rules.Queue = []decision.Rule[QueueLimits]{{Then: QueueLimits{Timeout: units.Duration(2 * time.Minute), MaxWaiters: 8}}}
	if change := profileDiff(current, next); change.State != "" || !slices.Equal(change.Fields, []string{"rules.queue"}) {
		t.Fatalf("queue change is not live: %+v", change)
	}

	next.Model(DefaultName).Capacity++
	if change := profileDiff(current, next); change.State != "pending" || !slices.Equal(change.Fields, []string{"models", "rules.queue"}) {
		t.Fatalf("mixed update was not staged as a unit: %+v", change)
	}

	next.Listen = "127.0.0.1:9999"
	if change := profileDiff(current, next); change.State != "restart" {
		t.Fatalf("listener change was not distinguished: %+v", change)
	}
}

func TestProfileReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gateway.yaml")
	config := DefaultConfig()
	handler, err := NewWithOptions(config, Options{Fingerprint: config.Fingerprint()})
	if err != nil {
		t.Fatal(err)
	}

	defer handler.Close()
	profiles := WatchProfile(handler, path, nil, nil)
	save := func() ProfileChange {
		t.Helper()
		if err := config.Save(path); err != nil {
			t.Fatal(err)
		}

		return profiles.Check()
	}
	old := handler.router.workers
	config.Rules.Queue = []decision.Rule[QueueLimits]{{Then: QueueLimits{Timeout: units.Duration(2 * time.Minute), MaxWaiters: 8}}}
	if change := save(); change.State != "" || handler.router.workers != old {
		t.Fatalf("queue rule required a reload: %+v", change)
	}

	limits, err := old.policy.queue.Decide(requestFacts{})
	if err != nil || time.Duration(limits.Timeout) != 2*time.Minute {
		t.Fatal("saved queue settings were not applied")
	}

	if err := os.WriteFile(path, []byte("invalid: yes"), 0600); err != nil {
		t.Fatal(err)
	}

	if change := profiles.Check(); change.State != "invalid" || handler.router.workers != old {
		t.Fatal("bad edit displaced the serving profile")
	}

	config.Model(DefaultName).Capacity = 2
	change := save()
	if change.State != "pending" || profiles.Request("stale") == nil {
		t.Fatal("expected a revision-bound pending change")
	}

	reader, writer := io.Pipe()
	defer writer.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		req := httptest.NewRequest(http.MethodPost, "/v1/"+ChatAPI, reader)
		handler.ServeHTTP(httptest.NewRecorder(), req)
	}()
	if _, err := io.WriteString(writer, "{"); err != nil {
		t.Fatal(err)
	}

	if err := profiles.Request(change.Revision); err != nil {
		t.Fatal(err)
	}

	drained := <-profiles.ready
	select {
	case <-drained:
		t.Fatal("reload overtook an active request")
	default:
	}

	blocked := httptest.NewRecorder()
	handler.ServeHTTP(blocked, httptest.NewRequest(http.MethodPost, "/v1/"+ResponsesAPI, strings.NewReader("{}")))
	if blocked.Code != http.StatusServiceUnavailable || blocked.Header().Get("Retry-After") == "" || handler.Status().Change.State != "draining" {
		t.Fatal("new inference was admitted while draining")
	}

	writer.Close()
	<-done
	<-drained
	config.Model(DefaultName).Capacity = 3
	config.Prompts.Decision = "Replacement decision."
	config.Prompts.ReadMatches = "{tool}: {times} during {ttl}"
	if err := config.Save(path); err != nil {
		t.Fatal(err)
	}

	profiles.apply(t.Context(), nil)
	if handler.router.workers != old || handler.Status().Change.State != "failed" {
		t.Fatal("a changed file was applied without review")
	}

	change = profiles.Check()
	if err := profiles.Request(change.Revision); err != nil {
		t.Fatal(err)
	}

	drained = <-profiles.ready
	<-drained
	profiles.apply(t.Context(), nil)
	if handler.router.workers.models[DefaultName].capacity != 3 || handler.Status().Failed != 1 || handler.Status().Change.State != "" {
		t.Fatal("did not switch pools while retaining statistics")
	}

	if history := handler.AdminFailures(); len(history) != 1 || history[0].API != ChatAPI || history[0].Stage != "input" {
		t.Fatal("lost the failed input during profile reload")
	}

	if handler.router.prompts.Decision != config.Prompts.Decision || handler.router.readLoop.matches != config.Prompts.ReadMatches {
		t.Fatal("drained reload retained stale prompts")
	}

	models := httptest.NewRecorder()
	handler.ServeHTTP(models, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	if models.Header().Get(ConfigHeader) != config.Fingerprint() {
		t.Fatal("CLI probe fingerprint was not updated")
	}
}

func TestProfileReloadPlanner(t *testing.T) {
	config := DefaultConfig()
	store := testVault(t, &config)
	specialist := *config.Model(DefaultName)
	specialist.Name, specialist.APIs = "specialist", []string{ChatAPI}
	config.Models = append(config.Models, specialist)
	members := []Member{{Model: specialist.Name}}
	config.Pool(exceptionalPool).Members = members
	config.Pools = append(config.Pools, PoolConfig{Name: plannerPool, Members: members})
	handler, err := NewWithOptions(config, Options{Keys: store})
	if err != nil {
		t.Fatal(err)
	}

	defer handler.Close()
	cache := handler.documents
	checkpoint, err := cache.PutCheckpoint("test", "saved", "test-plan")
	if err != nil {
		t.Fatal(err)
	}

	old := handler.router.workers
	until := time.Now().Add(time.Minute)
	timer := old.exceptional.slots[0].cooldown
	timer.record(until.Add(-timer.interval))
	path := filepath.Join(t.TempDir(), "profile.json")
	profiles := WatchProfile(handler, path, nil, nil)
	config.Planner.SoftRounds = new(3)
	if err := config.Save(path); err != nil {
		t.Fatal(err)
	}

	approve := func() {
		t.Helper()
		change := profiles.Check()
		if err := profiles.Request(change.Revision); err != nil {
			t.Fatal(err)
		}

		drained := <-profiles.ready
		<-drained
	}
	approve()
	profiles.apply(t.Context(), func(Config) (map[string]*npu.Service, func(bool), error) {
		return nil, nil, errors.New("could not start worker")
	})
	if handler.router.workers != old || handler.Status().Change.State != "failed" || handler.drained != nil {
		t.Fatal("failed preparation displaced the working pool or left admission closed")
	}

	approve()
	profiles.apply(t.Context(), nil)
	timer = handler.router.workers.exceptional.slots[0].cooldown
	if handler.router.workers == old || *handler.router.planning.SoftRounds != 3 || timer.remaining(until.Add(-time.Nanosecond)) != 0 || timer.remaining(until) != 1 {
		t.Fatal("reload lost cooldown state or did not update planner policy")
	}

	if id, err := handler.documents.Checkpoint("test", "test-plan"); err != nil || id != checkpoint {
		t.Fatal("compatible reload lost encrypted work")
	}

	config.Model(DefaultName).BaseURL = "http://127.0.0.1:12345/v1"
	if err := config.Save(path); err != nil {
		t.Fatal(err)
	}

	if !profiles.Check().ClearCache {
		t.Fatal("provider change should warn about retiring the cache")
	}

	approve()
	profiles.apply(t.Context(), nil)
	if handler.documents == cache || handler.router.documents != handler.documents {
		t.Fatal("provider change reused private replay state")
	}
}
