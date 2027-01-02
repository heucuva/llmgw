package compaction

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/heucuva/llmgw/internal/openai"
)

func TestCompletedArguments(t *testing.T) {
	long := strings.Repeat("s", 512)
	p := Policy{Methods: []string{ToolArguments}, ExcerptRunes: 64, MinSavingsBytes: 128}
	for api, history := range map[string]string{
		openai.ChatAPI:      `[{"role":"user","content":"one"},{"role":"assistant","tool_calls":[{"type":"function","id":"a","function":{"name":"edit","arguments":"{\"patch\":\"LONG\"}"}}]},{"role":"tool","tool_call_id":"a","content":"ok"},{"role":"user","content":"two"}]`,
		openai.ResponsesAPI: `[{"role":"user","content":"one"},{"type":"function_call","call_id":"a","name":"edit","arguments":"{\"patch\":\"LONG\"}"},{"type":"function_call_output","call_id":"a","output":"ok"},{"role":"user","content":"two"}]`,
	} {
		field := historyField(api)
		full := strings.Replace(history, "LONG", long, 1)
		body := map[string]json.RawMessage{field: []byte(full)}
		if !p.CompactArguments(api, body) || !strings.Contains(string(body[field]), `\"llmgw_omitted_argument_bytes\"`) ||
			!strings.Contains(string(body[field]), `"edit"`) || strings.Count(string(body[field]), `"a"`) != 2 {
			t.Fatalf("projection: %s", body[field])
		}

		for _, protected := range []string{
			strings.Replace(full, `,{"role":"user","content":"two"}`, "", 1),
			strings.Replace(full, `"a"`, `"b"`, 1),
			strings.Replace(full, `"name":`, `"signature":"signed","name":`, 1),
		} {
			body[field] = []byte(protected)
			if p.CompactArguments(api, body) || string(body[field]) != protected {
				t.Fatal("changed a protected call")
			}
		}
	}
}

func TestPolicy(t *testing.T) {
	defaults := Defaults{
		Omission: "[gap]", OverflowMessage: "overflow", CheckpointLabel: "prior",
		SummaryPrompt: "summary", SummaryLabel: "notes", SummaryMarker: "merged",
		SpecialistPool: "editor", EditProtocol: "edit",
	}
	policy := Policy{Strategy: Adaptive, Adaptive: AdaptivePolicy{TriggerPercent: 85, TargetPercent: 70}}.WithDefaults(defaults)
	if err := policy.Validate(); err != nil {
		t.Fatal(err)
	}

	if policy.EarlyTarget(850, 1000) != 0 || policy.EarlyTarget(851, 1000) != 700 || policy.InputRecounts != 5 {
		t.Fatal("adaptive trigger must be strict and use the configured target")
	}

	policy.Adaptive.Stages = []string{Ranked, Micro}
	if policy.Validate() == nil {
		t.Fatal("accepted reversed stage order")
	}
}

func TestExcerptPasses(t *testing.T) {
	policy := Policy{ExcerptRunes: 64, InputMinExcerptRunes: 8, LocalOmissionFallback: new(true), MinSavingsBytes: 1}.WithDefaults(Defaults{Omission: "\n[...]\n"})
	original := map[string]json.RawMessage{"messages": json.RawMessage(`[{"role":"assistant","content":"` + strings.Repeat("long text ", 20) + `"}]`)}
	for _, test := range []struct {
		local bool
		want  []int
	}{
		{false, []int{64, 32, 8}},
		{true, []int{64, 32, 8, 8, 4, 0}},
	} {
		strategy, err := policy.NewStrategy(openai.ChatAPI, original, test.local)
		if err != nil {
			t.Fatal(err)
		}

		var sizes []int
		for {
			pass, ok := strategy.Next(maps.Clone(original))
			if !ok {
				break
			}

			if pass.SavedBytes <= 0 || len(sizes) >= strategy.Passes() {
				t.Fatalf("invalid excerpt pass %+v", pass)
			}

			sizes = append(sizes, pass.ExcerptRunes)
		}

		if !slices.Equal(sizes, test.want) {
			t.Fatalf("local=%t got %v, want %v", test.local, sizes, test.want)
		}
	}
}

func TestAdaptivePasses(t *testing.T) {
	policy := Policy{Strategy: Adaptive, MinSavingsBytes: 1, Adaptive: AdaptivePolicy{KeepRecentTools: new(0)}}.WithDefaults(Defaults{
		Omission: "[gap]", CheckpointLabel: "[prior]",
	})
	input := `[{"role":"user","content":"opening"},{"role":"user","content":"task"},` +
		`{"type":"function_call","name":"read","call_id":"a","arguments":"{}"},` +
		`{"type":"function_call_output","call_id":"a","output":"` + strings.Repeat(`reading\n`, 80) + `done"},` +
		`{"role":"assistant","content":"` + strings.Repeat("notes ", 150) + `\nDecision: keep"},` +
		`{"role":"user","content":"latest"}]`
	original := map[string]json.RawMessage{"input": json.RawMessage(input)}
	strategy, err := policy.NewStrategy(openai.ResponsesAPI, original, false)
	if err != nil {
		t.Fatal(err)
	}

	var saved int
	for _, stage := range adaptiveStages() {
		body := maps.Clone(original)
		pass, ok := strategy.Next(body)
		if !ok || pass.Stage != stage || pass.SavedBytes <= saved || !strings.Contains(string(body["input"]), "latest") {
			t.Fatalf("expected shrinking %s pass, got %+v", stage, pass)
		}

		saved = pass.SavedBytes
	}

	if _, ok := strategy.Next(maps.Clone(original)); ok || string(original["input"]) != input {
		t.Fatal("unexpected pass or mutated source")
	}
}

func TestAdaptiveRetainedTurnOverflow(t *testing.T) {
	policy := Policy{Strategy: Adaptive, KeepLastTurns: 2, Adaptive: AdaptivePolicy{KeepRecentTools: new(1)}}.WithDefaults(Defaults{
		Omission: "\n[...]\n", CheckpointLabel: "prior",
	})
	input := `[{"role":"user","content":"request"},` +
		`{"type":"function_call","name":"read","call_id":"old","arguments":"{}"},` +
		`{"type":"function_call_output","call_id":"old","output":"` + strings.Repeat(`reading\n`, 800) + `done"},` +
		`{"role":"assistant","content":"start ` + strings.Repeat("notes ", 2000) + `end"},` +
		`{"type":"function_call","name":"read","call_id":"bad","arguments":"{}"},` +
		`{"type":"function_call_output","call_id":"bad","output":"error: ` + strings.Repeat("details ", 500) + `"},` +
		`{"type":"function_call","name":"read","call_id":"last","arguments":"{}"},` +
		`{"type":"function_call_output","call_id":"last","output":"` + strings.Repeat("recent ", 500) + `"}]`
	original := map[string]json.RawMessage{"input": json.RawMessage(input)}
	strategy, err := policy.NewStrategy(openai.ResponsesAPI, original, true)
	if err != nil {
		t.Fatal(err)
	}

	var stages []string
	var saved int
	for {
		candidate := maps.Clone(original)
		pass, ok := strategy.Next(candidate)
		if !ok {
			break
		}

		stages = append(stages, pass.Stage)
		if pass.SavedBytes <= saved || !strings.Contains(string(candidate["input"]), strings.Repeat("details ", 500)) || !strings.Contains(string(candidate["input"]), strings.Repeat("recent ", 500)) {
			t.Fatalf("non-shrinking pass or lost protected results: %+v", pass)
		}

		saved = pass.SavedBytes
	}

	if saved < 16000 || string(original["input"]) != input {
		t.Fatalf("retained turn still over budget after %v, saved %d bytes",
			stages,
			saved)
	}
}

func TestAdaptiveFallbackGuards(t *testing.T) {
	long := strings.Repeat("protected ", 400)
	input := `[{"role":"user","content":"request"},` +
		`{"role":"assistant","content":[{"type":"text","text":"` + long + `"},{"type":"image_url","image_url":{"url":"photo"}}]},` +
		`{"role":"assistant","content":[{"type":"text","text":"` + long + `","annotations":[{}]}]},` +
		`{"role":"assistant","content":"` + long + `","tool_calls":[{"id":"read"}]},` +
		`{"role":"tool","tool_call_id":"read","content":"` + long + `"},` +
		`{"role":"assistant","content":"` + strings.Repeat("eligible ", 400) + `"}]`
	original := map[string]json.RawMessage{"messages": json.RawMessage(input)}
	for _, test := range []struct {
		name     string
		policy   Policy
		provider bool
		want     bool
	}{
		{name: "local", want: true},
		{name: "provider", provider: true},
		{name: "disabled", policy: Policy{LocalOmissionFallback: new(false)}},
		{name: "explicit limit", policy: Policy{InputRecounts: 2}},
		{name: "excluded method", policy: Policy{Methods: []string{ToolExcerpts}}},
		{name: "tool stages only", policy: Policy{Adaptive: AdaptivePolicy{Stages: []string{Compress, Micro}}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			policy := test.policy
			policy.Strategy = Adaptive
			policy = policy.WithDefaults(Defaults{Omission: "[gap]"})
			strategy, err := policy.NewStrategy(openai.ChatAPI, original, !test.provider)
			if err != nil {
				t.Fatal(err)
			}

			candidate := maps.Clone(original)
			pass, ok := strategy.Next(candidate)
			if ok != test.want || ok && (pass.Stage != AssistantExcerpts || pass.SavedBytes == 0) || strings.Count(string(candidate["messages"]), long) != 4 {
				t.Fatalf("unexpected fallback or changed protected content: %+v", pass)
			}
		})
	}
}

func TestInputWindowGuards(t *testing.T) {
	const start = `[{"role":"user","content":"opening"},{"role":"user","content":"middle"},`
	const latest = `{"role":"user","content":"latest"}`
	const call = `{"type":"function_call","name":"read","call_id":"a","arguments":"{}"}`
	const result = `{"type":"function_call_output","call_id":"a","output":"data"}`
	for _, test := range []struct {
		name, api, field, data string
	}{
		{"overlapping ends", openai.ChatAPI, "messages", `[{"role":"user","content":"only turn"}]`},
		{"unmatched result", openai.ResponsesAPI, "input", start + result + `,` + latest + `]`},
		{"split call", openai.ResponsesAPI, "input", start + call + `,` + latest + `,` + result + `]`},
		{"split chat", openai.ChatAPI, "messages", start + `{"role":"assistant","tool_calls":[{"id":"a"}]},` + latest + `,{"role":"tool","tool_call_id":"a","content":"result"}]`},
		{"unknown item", openai.ResponsesAPI, "input", start + `{"type":"other"},` + latest + `]`},
		{"inline prompt", openai.ResponsesAPI, "input", `"one question"`},
	} {
		t.Run(test.name, func(t *testing.T) {
			body := map[string]json.RawMessage{test.field: json.RawMessage(test.data)}
			if !json.Valid(body[test.field]) || parseWindow(test.api, body, 1, 1).removable != 0 {
				t.Fatal("expected a valid fixture with no safe history window")
			}
		})
	}
}

func TestWindows(t *testing.T) {
	const first = `{"role":"user","content":"opening"}`
	const middle = `{"role":"user","content":"middle"}`
	const last = `{"role":"developer","content":"keep"},{"role":"user","content":"latest"}`
	for _, test := range []struct {
		keepFirst int
		want      string
	}{
		{1, first},
		{0, middle},
	} {
		body := map[string]json.RawMessage{"input": json.RawMessage(`[` + first + `,` + middle + `,` + last + `]`)}
		policy := Policy{Strategy: Middle, KeepFirstTurns: 1, KeepLastTurns: 1, InputRecounts: 3}
		if test.keepFirst == 0 {
			policy.Strategy = Rolling
		}

		strategy, err := policy.NewStrategy(openai.ResponsesAPI, body, false)
		if err != nil {
			t.Fatal(err)
		}

		pass, ok := strategy.Next(body)
		if !ok || pass.SavedBytes <= 0 || pass.RemovedTurns != 1 || string(body["input"]) != `[`+test.want+`,`+last+`]` {
			t.Fatalf("unexpected retained messages: %s", body["input"])
		}
	}
}
