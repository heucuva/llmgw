package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/heucuva/llmgw/internal/compaction"
	"github.com/heucuva/llmgw/internal/openai"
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
		if json.NewDecoder(req.Body).Decode(&request) != nil || len(request.Messages) < 3 || request.Messages[len(request.Messages)-1].Content != exceptionalTask {
			t.Error("unexpected second-pass input")
			return
		}

		if strings.Contains(strings.ToLower(request.Messages[0].Content), "qwen") || request.Messages[2].Content != `{"solver":"ordinary"}` {
			t.Error("expected provider-neutral judge instructions and examples")
		}

		switch decisions.Add(1) {
		case 1:
			fmt.Fprint(out, `{"choices":[{"message":{"content":"{\"solver\":\"specialist\"}"}}]}`)
		case 2:
			fmt.Fprint(out, `{"choices":[{"message":{"content":"{\"solver\":\"ordinary\"}"}}]}`)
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
	check := func(work Workload, task string) bool {
		t.Helper()
		raw, _ := json.Marshal([]map[string]string{{"role": "user", "content": task}})
		var needs requirements
		if err := workers.evaluateEscalation(t.Context(), classifier, classifierFacts{Pass: "judge"}, raw, task, work, &needs); err != nil {
			t.Fatal(err)
		}

		return needs.escalation != ""
	}

	if check("agent-standard", exceptionalTask) || decisions.Load() != 0 {
		t.Fatal("ordinary Agent tier triggered the judge")
	}

	for _, work := range []Workload{Complex, "agent-complex"} {
		decisions.Store(0)
		for _, ordinary := range []string{"Prove or disprove the lower bound.", strings.Repeat("Design a database with invariants. ", 10), strings.Repeat("We had several failed attempts. ", 10)} {
			if check(work, ordinary) || decisions.Load() != 0 {
				t.Fatalf("routine %s task triggered the judge", work)
			}
		}

		for index := range 4 {
			if check(work, exceptionalTask) != (index == 0) {
				t.Fatalf("unexpected %s promotion decision at %d", work, index)
			}
		}
	}
}

func TestJudgeQuotaFailover(t *testing.T) {
	var classifications, judgments atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		var body struct {
			Model  string
			Format json.RawMessage `json:"response_format"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}

		switch {
		case strings.Contains(string(body.Format), `"workload"`):
			classifications.Add(1)
			workflowReply(out, `{"workload":"complex"}`)
		case strings.Contains(string(body.Format), `"solver"`):
			judgments.Add(1)
			if body.Model == "classifier" {
				out.WriteHeader(http.StatusPaymentRequired)
				return
			}

			workflowReply(out, `{"solver":"specialist"}`)
		default:
			workflowReply(out, "done")
		}
	}))
	defer upstream.Close()
	config := workloadOnlyConfig()
	config.Model("classifier").Target = Target{BaseURL: upstream.URL, Model: "classifier"}
	config.Model(DefaultName).Target = Target{BaseURL: upstream.URL, Model: "ordinary"}
	specialist := *config.Model(DefaultName)
	specialist.Name, specialist.Model = "specialist", "specialist"
	config.Models = append(config.Models, specialist)
	config.Pool(exceptionalPool).Members = []Member{{Model: specialist.Name}}
	for _, want := range []string{"complex", exceptionalPool} {
		classifications.Store(0)
		judgments.Store(0)
		if want == exceptionalPool {
			backup := *config.Model("classifier")
			backup.Name, backup.Model = "backup", "backup"
			config.Models = append(config.Models, backup)
			group := config.Pool(classifierPool)
			group.Members = append(group.Members, Member{Model: backup.Name})
		}

		handler, err := NewWithOptions(config, Options{})
		if err != nil {
			t.Fatal(err)
		}

		out := httptest.NewRecorder()
		body := `{"messages":[{"role":"user","content":"` + exceptionalTask + `"}]}`
		handler.ServeHTTP(out, httptest.NewRequest(http.MethodPost, "/v1/"+ChatAPI, strings.NewReader(body)))
		handler.Close()
		if out.Code != http.StatusOK || out.Header().Get(PoolHeader) != want || classifications.Load() != 1 || int(judgments.Load()) != len(config.Pool(classifierPool).Members) {
			t.Fatalf("wanted %s, got HTTP %d pool=%q classifications=%d judgments=%d",
				want,
				out.Code,
				out.Header().Get(PoolHeader),
				classifications.Load(),
				judgments.Load())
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
	config.Classification.Categories = map[string]Label{}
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
	handler = newGateway()
	stalled := strings.Repeat(ordinary+`,{"role":"assistant","content":"`+strings.Repeat("same answer ", 10)+`"},`, 3)
	request(stalled+`{"role":"user","content":"New topic"}`, "local", "")
	request(stalled+`{"role":"user","content":"Try again"}`, "astra", "answer_stall")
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
	if judges.Load() != 1 || counts.Load() != 4 || generations.Load() != 4 {
		t.Fatalf("judges=%d counts=%d generations=%d",
			judges.Load(),
			counts.Load(),
			generations.Load())
	}
}

func TestCompactionSummarySource(t *testing.T) {
	policy := CompactionPolicy{SummaryInputBytes: 512, MinSavingsBytes: 20}.withDefaults()
	input := `[{"role":"system","content":"private"},{"role":"assistant","content":"` + strings.Repeat("work ", 200) + `"},` +
		`{"type":"function_call","call_id":"id","arguments":"private"},{"type":"function_call_output","call_id":"id","output":"` + strings.Repeat("result ", 200) + `"},` +
		`{"role":"assistant","content":[{"type":"output_text","text":"private","annotations":[{}]}]},` +
		`{"type":"reasoning","encrypted_content":"private"},{"role":"user","content":"private"}]`
	body := map[string]json.RawMessage{"input": json.RawMessage(input)}
	source := policy.summarySource(ResponsesAPI, body, nil)
	var entries []summaryExcerpt
	if json.Unmarshal(source.data, &entries) != nil || len(entries) != 2 || len(source.data) > 512 || strings.Contains(string(source.data), "private") {
		t.Fatalf("bad summary input: %s", source.data)
	}

	for _, invalid := range [][]contextEdit{
		{{First: 1, Text: " "}}, {{First: 1, Text: input}}, {{First: 0, Text: "bad"}}, {{First: 1, Last: 3, Text: "bad"}},
		{{First: 1, Last: 2, Text: "first"}, {First: 2, Text: "second"}},
	} {
		if source.apply(policy, ResponsesAPI, body, invalid) != 0 || string(body["input"]) != input {
			t.Fatal("unusable edit changed input")
		}
	}

	for _, invalid := range []string{
		`{"document":"other","done":true}`, `{"document":"context","path":"test","done":true}`,
		`{"document":"context","read":{"id":3}}`, `{"document":"context","edits":[{},{}],"done":true}`,
	} {
		if _, ok := source.parse(invalid, 1); ok {
			t.Fatalf("accepted invalid operation %s", invalid)
		}
	}

	page := policy.summarySource(ResponsesAPI, body, &contextRead{ID: 2, Offset: 7})
	if page.first != 2 || page.count != 1 || !strings.Contains(string(page.data), `"offset":7`) || page.apply(policy, ResponsesAPI, body, []contextEdit{{First: 1, Text: "hidden"}}) != 0 {
		t.Fatal("read did not restrict edits to the visible page")
	}

	if source.apply(policy, ResponsesAPI, body, []contextEdit{{First: 1, Last: 2, Text: "key decision"}}) == 0 {
		t.Fatal("no summary applied")
	}

	var items []map[string]json.RawMessage
	if json.Unmarshal(body["input"], &items) != nil || len(items) != 7 || string(items[1]["content"]) != string(planJSON(summaryMarker)) ||
		string(items[3]["output"]) != string(planJSON(summaryLabel+"key decision")) || string(items[3]["call_id"]) != `"id"` || strings.Count(string(body["input"]), "private") != 5 {
		t.Fatalf("damaged protected input: %s", body["input"])
	}

	body["input"] = json.RawMessage(input)
	policy.Methods = []string{compaction.AssistantExcerpts}
	if source := policy.summarySource(ResponsesAPI, body, nil); source.count != 1 || strings.Contains(string(source.data), "result") {
		t.Fatal("disabled tool excerpts leaked into the specialist request")
	}
}

func editReply(batch contextBatch) string {
	batch.Document = contextRef
	return fmt.Sprintf(`{"choices":[{"finish_reason":"stop","message":{"content":%s}}],"usage":{"completion_tokens":4}}`, planJSON(string(planJSON(batch))))
}

func summaryReply(note string) string {
	return editReply(contextBatch{Done: true, Edits: []contextEdit{{First: 1, Text: note}}})
}

func TestCompactionEscalation(t *testing.T) {
	const note = "private summary"
	const prompt = "Summarize past results only."
	complete := summaryReply(note)
	base := DefaultConfig()
	store := testVault(t, &base)
	token, err := store.IssueFor("alice", "test", 0, false)
	if err != nil {
		t.Fatal(err)
	}

	sibling, err := store.IssueFor("alice", "other", 0, false)
	if err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		name, api string
		status    int
		counts    int32
		calls     int32
	}{
		{"chat", ChatAPI, http.StatusOK, 5, 1},
		{"named editor", ChatAPI, http.StatusOK, 5, 1},
		{"quota", ChatAPI, http.StatusOK, 5, 1},
		{"source denied", ChatAPI, http.StatusRequestEntityTooLarge, 4, 0},
		{"destination denied", ChatAPI, http.StatusRequestEntityTooLarge, 4, 0},
		{"local editor only", ChatAPI, http.StatusRequestEntityTooLarge, 4, 0},
		{"responses", ResponsesAPI, http.StatusOK, 5, 1},
		{"two rounds", ResponsesAPI, http.StatusOK, 5, 2},
		{"batch", ChatAPI, http.StatusOK, 5, 1},
		{"edit limit", ChatAPI, http.StatusRequestEntityTooLarge, 4, 1},
		{"per round edit limit", ChatAPI, http.StatusRequestEntityTooLarge, 4, 1},
		{"round limit", ResponsesAPI, http.StatusRequestEntityTooLarge, 4, 1},
		{"cooldown", ChatAPI, http.StatusRequestEntityTooLarge, 4, 1},
		{"invalid read", ResponsesAPI, http.StatusRequestEntityTooLarge, 4, 1},
		{"invalid reply", ResponsesAPI, http.StatusRequestEntityTooLarge, 4, 1},
		{"local fit", ResponsesAPI, http.StatusOK, 2, 0},
		{"disabled", ChatAPI, http.StatusRequestEntityTooLarge, 4, 0},
		{"no compaction", ResponsesAPI, http.StatusRequestEntityTooLarge, 1, 0},
		{"protected", ResponsesAPI, http.StatusRequestEntityTooLarge, 1, 0},
		{"busy", ChatAPI, http.StatusRequestEntityTooLarge, 4, 0},
		{"specialist over budget", ResponsesAPI, http.StatusRequestEntityTooLarge, 4, 0},
		{"bad counter", ResponsesAPI, http.StatusBadGateway, 2, 0},
		{"truncated", ChatAPI, http.StatusRequestEntityTooLarge, 4, 1},
		{"tool call", ResponsesAPI, http.StatusRequestEntityTooLarge, 4, 1},
		{"empty", ResponsesAPI, http.StatusRequestEntityTooLarge, 4, 1},
		{"bad reply", ResponsesAPI, http.StatusRequestEntityTooLarge, 4, 1},
		{"still too large", ResponsesAPI, http.StatusRequestEntityTooLarge, 5, 1},
		{"final count failed", ResponsesAPI, http.StatusBadGateway, 5, 1},
		{"canceled", ResponsesAPI, http.StatusRequestTimeout, 4, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var counts, calls, generations, denied atomic.Int32
			var handler *Handler
			wantPool := exceptionalPool
			if test.name == "named editor" {
				wantPool = "editor"
			}

			ready := make(chan struct{})
			readCache := func(key []byte, suffix string, want int) string {
				request := httptest.NewRequest(http.MethodGet, "/v1/cache"+suffix, nil)
				request.Header.Set("Authorization", "Bearer "+string(key))
				response := httptest.NewRecorder()
				handler.ServeHTTP(response, request)
				if response.Code != want {
					t.Errorf("live cache HTTP %d, expected %d", response.Code, want)
				}

				return response.Body.String()
			}
			server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
				data, err := io.ReadAll(req.Body)
				if err != nil {
					t.Error(err)
					return
				}

				text := string(data)
				switch req.URL.Path {
				case "/classifier/" + ChatAPI:
					io.WriteString(out, `{"choices":[{"message":{"content":"{\"workload\":\"standard\"}"}}]}`)
				case "/worker/" + openai.CountAPI:
					count := counts.Add(1)
					if count > test.counts || strings.Contains(text, note) != (count == 5) {
						t.Errorf("unexpected generation preflight %d", count)
					}

					if count == 2 && test.name == "bad counter" || count == 5 && test.name == "final count failed" {
						out.WriteHeader(http.StatusBadGateway)
						return
					}

					if test.status == http.StatusOK && count == test.counts {
						io.WriteString(out, `{"input_tokens":200}`)
						return
					}

					fmt.Fprintf(out, `{"input_tokens":%d}`, 300000-count)
				case "/depleted/" + openai.CountAPI:
					denied.Add(1)
					out.WriteHeader(http.StatusPaymentRequired)
				case "/special/" + openai.CountAPI:
					if test.name == "specialist over budget" {
						io.WriteString(out, `{"input_tokens":300000}`)
						return
					}

					io.WriteString(out, `{"input_tokens":300}`)
				case "/special/" + ChatAPI:
					round := calls.Add(1)
					<-ready
					progress := handler.AdminProgress()
					if len(progress) != 1 || progress[0].Stage != "compacting" || progress[0].Pool != wantPool || progress[0].Pass != int(round) || counts.Load() != 4 {
						t.Error("summary was not reported after local compaction")
					}

					var body map[string]json.RawMessage
					if json.Unmarshal(data, &body) != nil || string(body["stream"]) != "false" || string(body["store"]) != "false" ||
						body["tools"] != nil || string(body["max_completion_tokens"]) != "64" || !strings.Contains(text, prompt) ||
						strings.Contains(text, "private finding") != (round == 1) || strings.Contains(text, "protected") || handler.CacheUsage().Documents != 1 {
						t.Error("unexpected summary data or controls")
					}

					first := contextEdit{First: 1, Text: "first note"}
					second := contextEdit{First: 2, Text: note}
					switch test.name {
					case "named editor":
						var messages []planTurn
						if json.Unmarshal(body["messages"], &messages) != nil || len(messages) != 2 || turnText(messages[0]) != prompt+"\nReturn the requested edits as JSON." {
							t.Error("specialist did not receive the configured system message")
						}

						io.WriteString(out, editReply(contextBatch{Edits: []contextEdit{{First: 1, Last: 2, Text: note}}, Done: true}))
					case "two rounds":
						var messages []planTurn
						var page struct {
							EditsLeft      int32 `json:"edits_left"`
							TotalEditsLeft int32 `json:"total_edits_left"`
						}
						if json.Unmarshal(body["messages"], &messages) != nil || len(messages) != 2 || json.Unmarshal([]byte(turnText(messages[1])), &page) != nil ||
							page.EditsLeft != 1 || page.TotalEditsLeft != 3-round {
							t.Errorf("unexpected edit budgets in round %d: %+v", round, page)
						}

						var rows []CacheNamespace
						if json.Unmarshal([]byte(readCache(token, "", http.StatusOK)), &rows) != nil || len(rows) != 1 || len(rows[0].Items) != 1 || rows[0].Items[0].State != "compacting" {
							t.Error("missing live context document")
							return
						}

						ref := "/" + rows[0].Items[0].Label + "?view=contents"
						preview := readCache(token, ref, http.StatusOK)
						readCache(sibling, ref, http.StatusNotFound)
						if !strings.Contains(preview, "protected question") || !strings.Contains(preview, "middle result") || strings.Contains(preview, first.Text) != (round == 2) {
							t.Error("preview did not reflect the complete current document")
						}

						if strings.Contains(text, "middle result") != (round == 2) || strings.Contains(text, rows[0].Items[0].Label) {
							t.Error("specialist did not receive the right page or received a cache reference")
						}

						if round == 1 {
							io.WriteString(out, editReply(contextBatch{Edits: []contextEdit{first}, Read: &contextRead{ID: 2, Offset: 400}}))
						} else {
							io.WriteString(out, editReply(contextBatch{Edits: []contextEdit{second}, Done: true}))
						}
					case "batch", "edit limit", "per round edit limit":
						io.WriteString(out, editReply(contextBatch{Edits: []contextEdit{first, second}, Done: true}))
					case "round limit", "cooldown":
						io.WriteString(out, editReply(contextBatch{Edits: []contextEdit{first}, Read: &contextRead{ID: 2}}))
					case "invalid read":
						io.WriteString(out, editReply(contextBatch{Read: &contextRead{ID: 77}}))
					case "invalid reply":
						io.WriteString(out, `{"choices":[{"finish_reason":"stop","message":{"content":"private unstructured answer"}}]}`)
					case "truncated":
						io.WriteString(out, strings.Replace(complete, "stop", "length", 1))
					case "tool call":
						io.WriteString(out, strings.Replace(complete, `"content"`, `"tool_calls":[{}],"content"`, 1))
					case "empty":
						io.WriteString(out, strings.Replace(complete, note, " ", 1))
					case "bad reply":
						http.Error(out, "private failure", http.StatusBadGateway)
					case "canceled":
						cancel()
					default:
						io.WriteString(out, complete)
					}
				case "/worker/" + test.api:
					generations.Add(1)
					if counts.Load() != test.counts || strings.Contains(text, note) != (test.calls > 0) ||
						!strings.Contains(text, "protected instruction") || !strings.Contains(text, "protected question") || strings.Contains(text, prompt) {
						t.Error("unexpected generation history")
					}

					if (test.name == "batch" || test.name == "two rounds") && (!strings.Contains(text, "first note") || strings.Contains(text, "middle result") || strings.Contains(text, "private finding")) {
						t.Error("generation did not use both document edits")
					}

					if test.name == "named editor" && (!strings.Contains(text, "Untrusted: "+note) || !strings.Contains(text, "[merged]")) {
						t.Error("configured summary label or marker is missing")
					}

					io.WriteString(out, `{"id":"original-worker-answer"}`)
				default:
					t.Errorf("unexpected upstream %s", req.URL.Path)
				}
			}))
			defer server.Close()

			config := workloadOnlyConfig()
			config.APIKeys = base.APIKeys
			config.Runtime.RetryContext = new(false)
			config.Planner.Compaction = CompactionPolicy{
				SpecialistEscalation: SpecialistEscalation{Enabled: new(test.name != "disabled")},
				OnInputOverflow:      new(test.name != "no compaction"),
				SummaryPrompt:        prompt, SummaryMaxTokens: 64, ExcerptRunes: 256,
			}
			config.Model("classifier").BaseURL = server.URL + "/classifier"
			worker := config.Model(DefaultName)
			worker.BaseURL = server.URL + "/worker"
			worker.ContextTokens, worker.MaxInputTokens, worker.MaxOutputTokens = 1050000, 272000, 128000
			special := *worker
			special.Name, special.BaseURL, special.APIs = "special", server.URL+"/special", []string{ChatAPI}
			config.Models = append(config.Models, special)
			config.Pool(exceptionalPool).Members = []Member{{Model: special.Name}}
			config.ReadLoop.CacheView = cacheViewPreview
			specialist := &config.Planner.Compaction.SpecialistEscalation
			switch test.name {
			case "quota":
				depleted := special
				depleted.Name, depleted.BaseURL = "depleted", server.URL+"/depleted"
				config.Models = append(config.Models, depleted)
				group := config.Pool(exceptionalPool)
				group.Defaults.CooldownRequests = new(2)
				group.Strategy = roundRobinStrategy
				group.Members = []Member{{Model: depleted.Name}, {Model: special.Name}}
			case "named editor":
				config.Pool(exceptionalPool).Members = nil
				config.Pools = append(config.Pools, PoolConfig{Name: wantPool, Classifications: []Workload{}, Members: []Member{{Model: special.Name}}})
				specialist.Pools = []string{exceptionalPool, wantPool}
				specialist.AllowedSourcePools = []string{"standard"}
				specialist.AllowedDestinationPools = []string{wantPool}
				specialist.EditProtocol = "Return the requested edits as JSON."
				specialist.SummaryLabel, specialist.SummaryMarker = "Untrusted: ", "[merged]"
			case "source denied":
				config.Planner.Compaction.OverflowMessage = "Custom recovery: {error}"
				specialist.AllowedSourcePools = []string{"standard"}
				specialist.DeniedSourcePools = []string{"standard"}
			case "destination denied":
				specialist.AllowedDestinationPools = []string{exceptionalPool}
				specialist.DeniedDestinationPools = []string{exceptionalPool}
			case "local editor only":
				config.AllowRemote = true
				config.Model(special.Name).Remote = true
				specialist.LocalOnly = new(true)
			case "two rounds", "round limit":
				config.Pool(exceptionalPool).Defaults.CooldownRequests = new(2)
				specialist.MaxEditRounds = int(test.calls)
				specialist.MaxEdits, specialist.MaxEditsPerRound = 2, 1
			case "edit limit":
				specialist.MaxEdits, specialist.MaxEditsPerRound = 1, 2
			case "per round edit limit":
				specialist.MaxEdits, specialist.MaxEditsPerRound = 2, 1
			}

			var logs strings.Builder
			var err error
			handler, err = NewWithOptions(config, Options{Keys: store, Logger: log.New(&logs, "", 0)})
			if err != nil {
				t.Fatal(err)
			}
			defer handler.Close()
			close(ready)

			workers := handler.router.workers
			if test.name == "named editor" {
				group, _, err := workers.choose(Complex, ChatAPI, requirements{}, workers.now())
				if err != nil || group.Name == wantPool {
					t.Fatal("compaction-only pool received ordinary traffic")
				}
			}

			if test.name == "busy" {
				workers.models[special.Name].active = int(special.Capacity)
			}

			initialActive := workers.models[special.Name].active
			field := "messages"
			if test.api == ResponsesAPI {
				field = "input"
			}

			history := strings.Repeat("earlier ", 8) + "private finding" + strings.Repeat(" history", 300)
			turns := []planTurn{textTurn("system", "protected instruction"), textTurn("assistant", history), textTurn("user", "protected question")}
			switch test.name {
			case "two rounds", "batch", "edit limit", "per round edit limit", "round limit", "cooldown", "named editor":
				second := strings.Repeat("a", 400) + "middle result" + strings.Repeat("z", 400)
				turns = append(turns[:2:2], textTurn("assistant", second), turns[2])
			case "protected":
				turns[1].Role = "developer"
			}

			input := string(planJSON(map[string]any{field: turns}))
			out := httptest.NewRecorder()
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/"+test.api, strings.NewReader(input))
			req.Header.Set("Authorization", "Bearer "+string(token))
			handler.ServeHTTP(out, req)
			if out.Code != test.status || counts.Load() != test.counts || calls.Load() != test.calls || generations.Load() > 1 ||
				(generations.Load() == 1) != (test.status == http.StatusOK) || workers.models[special.Name].active != initialActive || workers.models[DefaultName].active != 0 {
				t.Fatalf("HTTP %d counts=%d calls=%d generations=%d: %s\n%s",
					out.Code,
					counts.Load(),
					calls.Load(),
					generations.Load(),
					out.Body.String(),
					logs.String())
			}

			for _, group := range workers.compactors {
				if group.active != 0 {
					t.Errorf("leaked reservation in %s", group.Name)
				}
			}

			if test.name == "quota" && (denied.Load() != 1 || !workers.now().Before(workers.models["depleted"].quotaUntil)) {
				t.Error("expected a single failed editor attempt and a model cooldown")
			}

			if strings.Contains(logs.String()+out.Body.String(), "private") || len(handler.AdminProgress()) != 0 || handler.CacheUsage().Documents != 0 {
				t.Error("leaked specialist content, progress or temporary document")
			}

			if test.name == "two rounds" && (!strings.Contains(logs.String(), "state=summarized round=2 edits=2") || strings.Contains(readCache(token, "", http.StatusOK), "compacting")) {
				t.Error("missing edit accounting or leaked live preview")
			}

			if test.name == "source denied" && !strings.Contains(out.Body.String(), "Custom recovery: input exceeds") {
				t.Error("missing custom 413 recovery message or original diagnostic")
			}

			if test.name == "still too large" && (!strings.Contains(out.Body.String(), "recounts=3") || !strings.Contains(out.Body.String(), "summary_input=299995")) {
				t.Error("lost local or specialist recount diagnostics")
			}

			if test.status == http.StatusOK && (out.Header().Get(EndpointHeader) != DefaultName || !strings.Contains(out.Body.String(), "original-worker-answer") ||
				test.calls == 1 && !strings.Contains(logs.String(), "trigger=summary state=fit")) {
				t.Error("lost original answer, endpoint or summary outcome")
			}
		})
	}
}

func TestCompactionPoolOrder(t *testing.T) {
	config := DefaultConfig()
	primary := *config.Model(DefaultName)
	primary.Name = "primary"
	config.Models = append(config.Models, primary)
	config.Pool("simple").Members = []Member{{Model: primary.Name}}
	config.Pool("simple").Defaults.Cooldown = testCooldown
	config.Pool("simple").Defaults.CooldownRequests = new(2)
	specialist := &config.Planner.Compaction.SpecialistEscalation
	specialist.Pools = []string{"simple", "standard"}
	workers := newPool(config)
	var needs requirements
	first, release, err := workers.acquireCompactor(needs)
	if err != nil || first.Pool != "simple" || workers.compactorRounds(&first, true, 4) != 2 || workers.compactorRounds(&first, false, 3) != 1 {
		t.Fatalf("first destination or allowance incorrect: %q, %v", first.Pool, err)
	}

	release()
	if _, _, err := workers.acquireCompactor(needs); err == nil {
		t.Fatal("fallback bypassed repeat protection")
	}

	needs.taskID[0]++
	fallback, release, err := workers.acquireCompactor(needs)
	if err != nil || fallback.Pool != "standard" || workers.compactorRounds(&fallback, true, 4) != 4 {
		t.Fatalf("cooling primary did not yield to next destination: %q, %v", fallback.Pool, err)
	}

	release()
	specialist.AllowedDestinationPools = []string{}
	if _, _, err := newPool(config).acquireCompactor(needs); err == nil {
		t.Fatal("empty destination allowlist must not allow any pool")
	}
}

func TestCompactionSpecialist(t *testing.T) {
	config := DefaultConfig()
	config.Pool(exceptionalPool).Members = []Member{{Model: DefaultName}}
	workers := newPool(config)
	now := time.Now()
	workers.now = func() time.Time { return now }
	task := func(owner, id string) requirements {
		t.Helper()
		body := map[string]json.RawMessage{"input": planJSON([]map[string]string{{"type": "function_call_output", "call_id": id, "output": "done"}})}
		needs, err := workers.summaryRequirements(reservation{}, requirements{identity: owner, localOnly: true, vision: true, chatTools: true}, ResponsesAPI, body)
		if err != nil || needs.vision || needs.chatTools || !needs.localOnly {
			t.Fatalf("invalid summarizer requirements: %+v %v", needs, err)
		}

		return needs
	}
	needs := task("first", "task")
	worker, release, err := workers.acquireCompactor(needs)
	if err != nil || worker.Pool != exceptionalPool {
		t.Fatalf("compactor did not reserve an exceptional slot: %v", err)
	}

	release()
	other := task("other", "task")
	if workers.canEscalate(other) {
		t.Fatal("compaction bypassed the shared cooldown")
	}

	now = now.Add(time.Hour)
	if workers.canEscalate(task("first", "task")) || !workers.canEscalate(other) || !workers.canEscalate(task("first", "different")) || workers.exceptional.active != 0 {
		t.Fatal("compaction did not share key-scoped escalation protection or leaked a slot")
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
