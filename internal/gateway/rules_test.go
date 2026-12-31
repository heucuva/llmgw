package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/heucuva/llmgw/internal/codec"
	"github.com/heucuva/llmgw/internal/decision"
	"github.com/heucuva/llmgw/internal/units"
)

func TestRoutingRules(t *testing.T) {
	const policy = `rules:
  classify:
    - when: pass == "judge"
      then: {timeout: 3s, sample_runes: 9, max_tokens: 22, max_response_bytes: 2048}
    - then: {timeout: 4s, sample_runes: 11, max_tokens: 33, max_response_bytes: 2048}
  escalation:
    - when: first_word == "skip"
      then: {skip: true}
    - when: first_turn && label == "standard"
      then:
        promote: review
        judge:
          prompt: Select a reviewer.
          ordinary: regular
          specialist: expert
          examples: [{task: Check a release., solver: expert}]
  promoted_label: [{then: simple}]
  overflow: []`
	data, err := codec.YAMLToJSON([]byte(policy))
	if err != nil {
		t.Fatal(err)
	}

	config := workloadOnlyConfig()
	if err := codec.Decode(data, &config); err != nil {
		t.Fatal(err)
	}

	config.Rules.Queue = []decision.Rule[QueueLimits]{{Then: QueueLimits{
		MaxWaiters: 8, Timeout: units.Duration(16 * time.Minute), WaitInactive: true,
	}}}
	config.Rules.Specialty = []decision.Rule[string]{{When: `first_word == "ship"`, Then: "release"}}
	var judged atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		var body struct {
			Model    string
			Messages []struct{ Content string }
			Tokens   int             `json:"max_tokens"`
			Format   json.RawMessage `json:"response_format"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}

		if body.Model != "tiny" {
			if body.Tokens != 0 || body.Format != nil {
				t.Error("classifier controls leaked into generation")
			}

			io.WriteString(out, `{}`)
			return
		}

		last := body.Messages[len(body.Messages)-1].Content
		if body.Messages[0].Content == "Select a reviewer." {
			judged.Add(1)
			if body.Tokens != 22 || last != "sh\n...\nse" || len(body.Messages) != 4 || body.Messages[2].Content != `{"solver":"expert"}` ||
				!strings.Contains(string(body.Format), `"enum":["regular","expert"]`) {
				t.Error("wrong judge request")
			}

			io.WriteString(out, `{"choices":[{"message":{"content":"{\"solver\":\"expert\"}"}}]}`)
			return
		}

		if body.Tokens != 33 || (last != "shi\n...\nase" && last != "ski\n...\nase") {
			t.Error("wrong primary classifier request")
		}

		io.WriteString(out, `{"choices":[{"message":{"content":"{\"workload\":\"standard\"}"}}]}`)
	}))
	defer server.Close()

	config.Model("classifier").Target = Target{BaseURL: server.URL, Model: "tiny"}
	config.Model(DefaultName).BaseURL = server.URL
	group := config.Pool(exceptionalPool)
	group.Strategy = specializationStrategy
	group.Classifications = []Workload{Standard}
	for _, name := range []string{"other", "expert"} {
		model := Model{Name: name, Target: Target{BaseURL: server.URL, Model: name}, Capacity: 1, APIs: []string{ChatAPI}}
		if name == "expert" {
			model.Specialties = []string{"release"}
		}

		config.Models = append(config.Models, model)
		group.Members = append(group.Members, Member{Model: name})
	}

	for _, extension := range []string{".yaml", ".json"} {
		path := filepath.Join(t.TempDir(), "custom"+extension)
		if err := config.Save(path); err != nil {
			t.Fatal(err)
		}

		loaded, err := Load(path)
		if err != nil || !reflect.DeepEqual(loaded.Rules, config.Rules) {
			t.Fatalf("rules changed on %s round trip: %v", extension, err)
		}

		config = loaded
	}

	workers := newPool(config)
	limits, err := workers.policy.queue.Decide(requestFacts{API: ResponsesAPI})
	if err != nil || !limits.WaitInactive || limits.MaxWaiters != 8 {
		t.Fatalf("inactive queue policy did not round trip: %+v %v",
			limits,
			err)
	}

	_, release, err := workers.acquire(Standard, ChatAPI, requirements{})
	if err != nil {
		t.Fatal(err)
	}

	if _, _, err := workers.acquire(Standard, ChatAPI, requirements{}); err != ErrBusy {
		t.Fatal("overflow: [] allowed a paid reservation")
	}

	release()
	handler, err := New(config)
	if err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct{ task, endpoint, label string }{
		{"skip this release", "local", "standard"},
		{"ship this release", "expert", "simple"},
		{"ship this release", "local", "standard"},
	} {
		body := `{"messages":[{"role":"user","content":"` + test.task + `"}]}`
		out := httptest.NewRecorder()
		handler.ServeHTTP(out, httptest.NewRequest(http.MethodPost, "/v1/"+ChatAPI, strings.NewReader(body)))
		if out.Code != http.StatusOK || out.Header().Get(EndpointHeader) != test.endpoint || out.Header().Get(WorkloadHeader) != test.label {
			t.Fatalf("route for %s: HTTP %d %v",
				test.task,
				out.Code,
				out.Header())
		}
	}

	if judged.Load() != 1 {
		t.Fatalf("unexpected judge calls: %d", judged.Load())
	}
}

func TestCategoryRoutePolicy(t *testing.T) {
	data, err := os.ReadFile("../../examples/routing/categories.yaml")
	if err != nil {
		t.Fatal(err)
	}

	settings, err := codec.YAMLToJSON(data)
	if err != nil {
		t.Fatal(err)
	}

	config := DefaultConfig()
	testVault(t, &config)
	large := *config.Model(DefaultName)
	large.Name = "local-large"
	config.Models = append(config.Models, large)
	for _, name := range []string{"standard", "complex"} {
		group := config.Pool(name)
		group.Members = append(group.Members, Member{Model: large.Name})
	}

	config.Pools = append(config.Pools, PoolConfig{Name: plannerPool, Members: []Member{{Model: large.Name}}})
	if err := codec.Decode(settings, &config); err != nil {
		t.Fatal(err)
	}

	for _, extension := range []string{".yaml", ".json"} {
		config.ExplicitDefaults = extension == ".json"
		path := filepath.Join(t.TempDir(), "routes"+extension)
		if err := config.Save(path); err != nil {
			t.Fatal(err)
		}

		loaded, err := Load(path)
		if err != nil || !reflect.DeepEqual(loaded.Classification.Categories, config.Classification.Categories) ||
			!reflect.DeepEqual(loaded.Rules.Route, config.Rules.Route) || !reflect.DeepEqual(loaded.Rules.Category, config.Rules.Category) {
			t.Fatal("lost category routing settings", extension, err)
		}

		if config.ExplicitDefaults && loaded.Classification.CategoryPrompt != defaultCategoryPrompt {
			t.Fatal("missing explicit category prompt")
		}

		engine := newPool(loaded).policy
		facts := categoryFacts{Label: string(Complex), Text: "[code] split this"}
		category, err := engine.category.Decide(facts)
		if err != nil || category != "programming" {
			t.Fatal("missing category override", err)
		}

		route, err := engine.route.Decide(routeFacts{facts, category})
		if err != nil || route.Workflow != reviewFlow {
			t.Fatal("missing workflow override", err)
		}

		facts.Component, facts.Role, facts.API = true, "testing", ResponsesAPI
		route, err = engine.route.Decide(routeFacts{facts, category})
		if err != nil || !reflect.DeepEqual(route.Prefer, []string{DefaultName, large.Name}) {
			t.Fatal("missing component preference", err)
		}
	}
}

func TestInvalidRules(t *testing.T) {
	for name, raw := range map[string]string{
		"unknown category": `{"category":[{"then":"missing"}]}`,
		"bad workflow":     `{"route":[{"then":{"workflow":"missing"}}]}`,
		"empty preference": `{"route":[{"then":{}}]}`,
		"missing worker":   `{"route":[{"then":{"prefer":["missing"]}}]}`,
		"classifier":       `{"route":[{"then":{"prefer":["classifier"]}}]}`,
		"duplicate worker": `{"route":[{"then":{"prefer":["local","local"]}}]}`,
		"wrong fact":       `{"escalation":[{"when":"unknown == 3","then":{"promote":"retry"}}]}`,
		"wrong type":       `{"specialty":[{"when":"runes + 1","then":"review"}]}`,
		"bad pattern":      `{"specialty":[{"when":"text matches \"[\"","then":"review"}]}`,
		"unreachable":      `{"specialty":[{"then":"first"},{"then":"last"}]}`,
		"missing fallback": `{"queue":[{"when":"vision","then":{"max_waiters":1,"timeout":"1s"}}]}`,
		"bad queue":        `{"queue":[{"then":{"max_waiters":-1,"timeout":"2s"}}]}`,
		"bad backoff":      `{"queue":[{"then":{"max_waiters":1,"timeout":"2s","initial_backoff":"1s","max_backoff":"500ms"}}]}`,
		"bad factor":       `{"queue":[{"then":{"max_waiters":1,"timeout":"2s","backoff_factor":-1}}]}`,
		"unsafe repeats":   `{"response_loop":[{"then":{"min_repeats":1,"min_runes":144,"similarity":0.85,"retry_window":"20m"}}]}`,
		"invalid retry":    `{"response_loop":[{"then":{"min_repeats":3,"min_runes":144,"similarity":0.85}}]}`,
		"bad similarity":   `{"response_loop":[{"then":{"min_repeats":3,"min_runes":144,"similarity":1.2,"retry_window":"20m"}}]}`,
		"short sample":     `{"classify":[{"then":{"timeout":"1s","sample_runes":4,"max_tokens":32,"max_response_bytes":512}}]}`,
		"unknown label":    `{"promoted_label":[{"then":"missing"}]}`,
		"bad solver":       `{"escalation":[{"then":{"promote":"check","judge":{"prompt":"Choose","ordinary":"same","specialist":"same"}}}]}`,
		"conflict":         `{"escalation":[{"then":{"promote":"check","skip":true}}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			config := DefaultConfig()
			if err := codec.Decode([]byte(raw), &config.Rules); err != nil {
				t.Fatal(err)
			}

			if err := config.Validate(); err == nil || !strings.Contains(err.Error(), "rules.") {
				t.Fatalf("expected a rule validation error, got %v", err)
			}
		})
	}
}
