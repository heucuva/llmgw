package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/heucuva/llmgw/internal/accounting"
	"github.com/heucuva/llmgw/internal/apikey"
)

func TestQuarantineInstance(t *testing.T) {
	f := newWorkFixture(t)
	stop := f.start()
	order := f.spec("lead", "quarantined job")
	order.Trigger = &workTrigger{Source: "inbound", Overlap: "skip"}
	id := f.create(order)
	stop()

	policy, store := f.config.Sessions, f.options.Assistant
	if err := policy.Quarantine(store); err != nil {
		t.Fatal(err)
	}

	if err := policy.access(store, func(index sessionIndex, _ time.Time) (bool, error) {
		if index.Work[id].State != workHeld || index.Work[id].Approval != "" {
			t.Fatal("quarantine left a trigger active")
		}

		return false, nil
	}); err != nil {
		t.Fatal(err)
	}

	defer f.start()()
	f.request(f.bridge, "POST", "/v1/work/events/inbound/"+id, `{"id":"one","type":"ready","count":1}`, "", 409)
	if f.calls.Load() != 0 || f.delivered.Load() != 0 {
		t.Fatal("recovered action dispatched")
	}
}

func TestOperationalBilling(t *testing.T) {
	var calls atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var in struct{ Model string }
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			t.Error(err)
			return
		}

		switch in.Model {
		case "classifier":
			io.WriteString(w, `{"choices":[{"message":{"content":"{\"workload\":\"standard\"}"}}]}`)
		case "primary":
			w.WriteHeader(429)
			io.WriteString(w, `{"error":{"code":"insufficient_quota"}}`)
		case "backup":
			io.WriteString(w, `{"output_text":"done","usage":{"input_tokens":10,"input_tokens_details":{"cached_tokens":6},"output_tokens":4}}`)
		default:
			t.Error("unexpected fallback")
		}
	}))
	defer backend.Close()
	c := workloadOnlyConfig()
	c.Model("classifier").Target = Target{Model: "classifier", BaseURL: backend.URL + "/v1"}
	m := c.Model(DefaultName)
	m.Target, m.Priority = Target{Model: "primary", BaseURL: backend.URL + "/v1"}, new(1)
	backup := *m
	backup.Name, backup.Model, backup.Priority = "backup", "backup", new(2)
	c.Models = append(c.Models, backup)
	group := c.Pool("standard")
	group.Strategy = "priority"
	group.Members = append(group.Members, Member{Model: "backup"})
	c.Costs = CostPolicy{Enabled: true, PerMillion: map[string]TokenRates{"backup": {Input: new(1e6), CachedInput: new(0.5e6), Output: new(2e6)}}}
	dir := t.TempDir()
	c.Operations = &accounting.Policy{Vault: apikey.Config{Vault: filepath.Join(dir, "ops"), UnlockFile: filepath.Join(dir, "unlock")}, Days: 32, Reserve: 20, Limits: []accounting.Limit{{Window: "day", Attempts: 3}}}
	if err := c.Operations.Init("USD"); err != nil {
		t.Fatal(err)
	}
	keys := testVault(t, &c)
	c.ListenerAccess = &ListenerAccess{Users: map[string][]string{"alice": {scopeChat, scopeStatus}}}
	c.Operations.Limits[0].User = "alice"
	token, err := keys.IssueFor("alice", "accounting", 0, false)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(token)
	handler, err := NewWithOptions(c, Options{Keys: keys})
	if err != nil {
		t.Fatal(err)
	}
	defer handler.Close()
	call := func() *httptest.ResponseRecorder {
		out := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(`{"input":"private-prompt"}`))
		req.Header.Set("Authorization", "Bearer "+string(token))
		handler.ServeHTTP(out, req)
		return out
	}
	out := call()
	if out.Code != 200 || calls.Load() != 3 {
		t.Fatalf("attempts=%d status=%d %s", calls.Load(), out.Code, out.Body)
	}
	report, err := handler.operations.ledger.Report(time.Now(), true)
	if err != nil || report.Day.Calls != 3 || report.Day.Estimated != 15 || report.Day.Held != 40 || len(report.Alerts) != 1 {
		t.Fatalf("billing: %+v %v", report, err)
	}
	for _, r := range report.Receipts {
		if r.Run != out.Header().Get("X-LLMGW-Run") || r.Run == "" || r.User != "alice" {
			t.Fatal("lost request correlation")
		}
	}
	if blocked := call(); blocked.Code != 429 || calls.Load() != 3 {
		t.Fatal("expected hard limit", blocked.Code, blocked.Body)
	}
	if summary := handler.Status().Operations; summary == nil || len(summary.Users) != 0 || len(summary.Receipts) != 0 {
		t.Fatal("unexpected admin rollup")
	}
	status := httptest.NewRequest("GET", "/v1/status", nil)
	status.Header.Set("Authorization", "Bearer "+string(token))
	snapshot := httptest.NewRecorder()
	handler.ServeHTTP(snapshot, status)
	var result Status
	if err := json.Unmarshal(snapshot.Body.Bytes(), &result); err != nil || result.Operations == nil ||
		result.Operations.Day.Held != 40 || len(result.Operations.Receipts) != 0 || len(result.Operations.Users) != 0 {
		t.Fatal("listener status missing aggregate or included private details", snapshot.Code, err)
	}
	if err := os.Remove(c.Operations.Vault.AssistantStatePath()); err != nil {
		t.Fatal(err)
	}
	if blocked := call(); blocked.Code != 503 || calls.Load() != 3 || !handler.Status().Operations.Unavailable {
		t.Fatal("unavailable ledger must fail closed", blocked.Code, blocked.Body)
	}
}
