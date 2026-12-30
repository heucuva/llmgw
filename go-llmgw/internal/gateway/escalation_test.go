package gateway

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const exceptionalTask = "Derive a new algorithm for a bounded-memory multi-writer register supporting atomic snapshots under partial synchrony and crash recovery. Prove or disprove the stated progress bounds under adversarial scheduling."

func TestTaskSpecialty(t *testing.T) {
	workers := newPool(DefaultConfig())
	for text, want := range map[string]string{
		"Design a distributed service":                                                  "architecture",
		"[rescue] Diagnose this deadlock in a distributed system":                       "debugging",
		"<context>debugging</context><userRequest>Prove the lower bound.</userRequest>": "math",
		"Refactor the billing engine into modules":                                      "refactoring",
		"Try something else":                                                            "",
	} {
		if got, err := workers.policy.specialty.Decide(routingFacts{Text: userRequest(text)}); err != nil || got != want {
			t.Errorf("%q: specialty %q, want %q",
				text,
				got,
				want)
		}
	}
}

func TestExceptionalTask(t *testing.T) {
	var decisions atomic.Int32
	judge := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		var request struct {
			Messages []struct{ Content string }
		}
		if json.NewDecoder(req.Body).Decode(&request) != nil || len(request.Messages) == 0 || request.Messages[len(request.Messages)-1].Content != exceptionalTask {
			t.Error("unexpected second-pass input")
		}

		switch decisions.Add(1) {
		case 1:
			fmt.Fprint(out, `{"choices":[{"message":{"content":"{\"solver\":\"specialist\"}"}}]}`)
		case 2:
			fmt.Fprint(out, `{"choices":[{"message":{"content":"{\"solver\":\"qwen\"}"}}]}`)
		case 3:
			fmt.Fprint(out, `{"choices":[{"message":{"content":"not a decision"}}]}`)
		default:
			out.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer judge.Close()
	classifier := classifierEndpoint(Target{BaseURL: judge.URL, Model: "tiny"})
	config := DefaultConfig()
	config.Pool(exceptionalPool).Members = []Member{{Model: DefaultName}}
	workers := newPool(config)
	check := func(task string) bool {
		t.Helper()
		raw, _ := json.Marshal([]map[string]string{{"role": "user", "content": task}})
		var needs requirements
		if err := workers.evaluateEscalation(t.Context(), classifier, classifierFacts{Pass: "judge"}, raw, task, Complex, &needs); err != nil {
			t.Fatal(err)
		}

		return needs.escalation != ""
	}

	for _, ordinary := range []string{"Prove or disprove the lower bound.", strings.Repeat("Design a database with invariants. ", 10), strings.Repeat("We had several failed attempts. ", 10)} {
		if check(ordinary) || decisions.Load() != 0 {
			t.Fatal("routine task triggered the judge")
		}
	}

	for index := range 4 {
		if check(exceptionalTask) != (index == 0) {
			t.Fatalf("unexpected promotion decision at %d", index)
		}
	}
}

func TestEscalationHTTP(t *testing.T) {
	config, err := Load("../../examples/qwen4/pool.json")
	if err != nil {
		t.Fatal(err)
	}

	var judges, counts, generations atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/classifier/chat/completions":
			var request struct {
				Model    string
				Messages []struct{ Content string }
			}
			if json.NewDecoder(req.Body).Decode(&request) != nil || len(request.Messages) == 0 {
				t.Error("bad classifier request")
				return
			}

			if strings.HasPrefix(request.Messages[0].Content, "Choose the smallest sufficient solver.") {
				judges.Add(1)
				fmt.Fprint(out, `{"choices":[{"message":{"content":"{\"solver\":\"specialist\"}"}}]}`)
			} else if request.Model == "custom" {
				fmt.Fprint(out, `{"choices":[{"message":{"content":"{\"workload\":\"research\"}"}}]}`)
			} else if strings.HasPrefix(request.Messages[len(request.Messages)-1].Content, "[rescue]") {
				fmt.Fprint(out, `{"choices":[{"message":{"content":"{\"workload\":\"simple\"}"}}]}`)
			} else {
				fmt.Fprint(out, `{"choices":[{"message":{"content":"{\"workload\":\"complex\"}"}}]}`)
			}

		case "/local/chat/completions":
			fmt.Fprint(out, `{}`)

		case "/astra/responses/input_tokens":
			counts.Add(1)
			fmt.Fprint(out, `{"input_tokens":100}`)

		case "/astra/chat/completions":
			generations.Add(1)
			var body map[string]json.RawMessage
			if json.NewDecoder(req.Body).Decode(&body) != nil || string(body["max_completion_tokens"]) != "16384" || string(body["reasoning_effort"]) != `"xhigh"` {
				t.Error("promotion bypassed paid controls")
			}

			fmt.Fprint(out, `{}`)

		default:
			t.Errorf("unexpected request: %s", req.URL.Path)
		}
	}))
	defer upstream.Close()
	config.AllowRemote = true
	config.Pool(exceptionalPool).Defaults.Cooldown = testCooldown
	config.Pool(exceptionalPool).Members = []Member{{Model: "astra"}}
	config.Pool("paid-overflow").Members = nil
	config.Model("astra").Disabled = false
	for index, worker := range config.Models {
		config.Models[index].BaseURL = upstream.URL + "/" + worker.Name
		config.Models[index].KeyEnv = ""
	}

	var logs strings.Builder
	newGateway := func() http.Handler {
		t.Helper()
		handler, err := NewWithOptions(config, Options{Logger: log.New(&logs, "", 0)})
		if err != nil {
			t.Fatal(err)
		}

		return handler
	}

	handler := newGateway()
	expectedLabel := string(Complex)
	request := func(messages, endpoint, reason string) {
		t.Helper()
		logs.Reset()
		out := httptest.NewRecorder()
		body := `{"messages":[` + messages + `]}`
		handler.ServeHTTP(out, httptest.NewRequest(http.MethodPost, "/v1/"+ChatAPI, strings.NewReader(body)))
		if out.Code != http.StatusOK || out.Header().Get(EndpointHeader) != endpoint || out.Header().Get(WorkloadHeader) != expectedLabel ||
			(reason != "" && !strings.Contains(logs.String(), "reason="+reason)) || strings.Contains(logs.String(), "private") {
			t.Fatalf("unexpected route: %d %s %s",
				out.Code,
				out.Body,
				logs.String())
		}
	}

	const ordinary = `{"role":"user","content":"Design a private distributed queue"}`
	const hard = `{"role":"user","content":"` + exceptionalTask + `"}`
	const manual = `{"role":"user","content":"[rescue] private retry"}`
	request(ordinary, "local", "")
	request(ordinary+`,{"role":"assistant","content":"More?"},`+hard, "local", "")
	request(hard, "astra", "exceptional")
	request(hard, "local", "")
	handler = newGateway()
	request(manual, "astra", "rescue")
	request(hard, "local", "")
	handler = newGateway()
	request(stalledTools(), "astra", "tool_stall")
	request(stalledTools(), "local", "tool_stall_deferred")
	config.Pool(exceptionalPool).Defaults.Schedule = testSchedule(t, `{"timezone":"UTC","days":["mon"]}`)
	closed := &router{workers: newPool(config), options: Options{Logger: log.New(&logs, "", 0)}}
	closed.workers.now = func() time.Time { return time.Date(2026, time.December, 26, 12, 0, 0, 0, time.UTC) }
	handler = http.HandlerFunc(closed.route)
	request(hard, "local", "")
	request(stalledTools(), "local", "tool_stall_deferred")
	config.Pool(exceptionalPool).Defaults.Schedule = nil
	config.Classification.Labels = map[Workload]Label{"research": {Description: "Research"}}
	config.Pool("complex").Classifications = []Workload{"research"}
	config.Pool(exceptionalPool).Classifications = []Workload{"research"}
	config.Model("classifier").Model = "custom"
	expectedLabel = "research"
	handler = newGateway()
	request(hard, "local", "")
	if judges.Load() != 1 || counts.Load() != 3 || generations.Load() != 3 {
		t.Fatalf("judges=%d counts=%d generations=%d",
			judges.Load(),
			counts.Load(),
			generations.Load())
	}
}

func TestConcurrentEscalation(t *testing.T) {
	const attempts = 24
	specialist := Endpoint{Name: "paid", Workloads: []Workload{Complex}, APIs: []string{ChatAPI}, Capacity: attempts, Exceptional: true}
	second := specialist
	second.Name = "second"
	config := Config{Endpoints: []Endpoint{specialist, second}, Escalation: &EscalationPolicy{Cooldown: testCooldown}}
	checkConcurrentEscalation(t, newPool(config), attempts, 1)
	for _, name := range []string{"third", "fourth"} {
		specialist.Name, specialist.Cooldown = name, testCooldown
		config.Endpoints = append(config.Endpoints, specialist)
	}

	checkConcurrentEscalation(t, newPool(config), attempts, 3)
}

func checkConcurrentEscalation(t *testing.T, workers *pool, attempts int, want int32) {
	t.Helper()
	var reservations atomic.Int32
	var group sync.WaitGroup
	for index := range attempts {
		group.Go(func() {
			var needs requirements
			needs.taskID[0] = byte(index)
			if index%2 == 0 {
				needs.escalation = "rescue"
			}

			_, release, err := workers.acquire(Complex, ChatAPI, needs)
			if err == nil {
				reservations.Add(1)
				release()
			} else if err != ErrBusy {
				t.Error(err)
			}
		})
	}

	group.Wait()
	if reservations.Load() != want {
		t.Errorf("allowed %d concurrent paid requests, want %d",
			reservations.Load(),
			want)
	}
}

func stalledTools() string {
	const round = `,{"role":"assistant","tool_calls":[{"id":"call_%d","type":"function","function":{"name":"run","arguments":"{}"}}]},{"role":"tool","tool_call_id":"call_%d","content":"still failing"}`
	tools := `{"role":"user","content":"investigate"}`
	for index := range 3 {
		tools += fmt.Sprintf(round,
			index,
			index)
	}

	return tools
}

func TestStallAndRescue(t *testing.T) {
	workers := newPool(DefaultConfig())
	const task = `{"role":"user","content":"investigate"}`
	const rescue = `{"role":"user","content":"[rescue] try another approach"}`
	tools := stalledTools()
	answer := strings.Repeat(task+`,{"role":"assistant","content":"`+strings.Repeat("same answer ", 10)+`"},`, 3) + task
	for _, test := range []struct{ name, messages, want string }{
		{"manual", rescue, "rescue"},
		{"wrapped", `{"role":"user","content":"<context>notes</context><userRequest>[rescue] retry</userRequest>"}`, "rescue"},
		{"quoted", `{"role":"user","content":"Explain [rescue] to me"}`, ""},
		{"older marker", rescue + `,` + task, ""},
		{"tool follow-up", rescue + `,{"role":"tool","tool_call_id":"call","content":"[rescue] retry"}`, ""},
		{"same tool", tools, "tool_stall"},
		{"progress", strings.Replace(tools, "still failing", "different", 1), ""},
		{"different arguments", strings.Replace(tools, "{}", `[]`, 1), ""},
		{"wrong ID", strings.Replace(tools, "call_0", "other", 1), ""},
		{"different user request", tools + `,` + task, ""},
		{"same answers", answer, "answer_stall"},
		{"retry", strings.TrimSuffix(answer, task) + `{"role":"user","content":"Try again please"}`, "answer_stall"},
		{"new topic", strings.TrimSuffix(answer, task) + `{"role":"user","content":"What time is it?"}`, ""},
		{"different answers", strings.Replace(answer, "same", "changed", 1), ""},
		{"short answers", strings.ReplaceAll(answer, strings.Repeat("same answer ", 10), "OK"), ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			body := map[string]json.RawMessage{"messages": json.RawMessage("[" + test.messages + "]")}
			input, needs, err := inspectTask(ChatAPI, body)
			if err != nil {
				t.Fatal(err)
			}

			if err := workers.evaluateEscalation(t.Context(), Endpoint{}, classifierFacts{Pass: "judge"}, body["messages"], input.user, Standard, &needs); err != nil {
				t.Fatal(err)
			}
			if needs.escalation != test.want {
				t.Errorf("got %q, want %q",
					needs.escalation,
					test.want)
			}
		})
	}
}
