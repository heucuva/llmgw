package gateway

import (
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/heucuva/llmgw/internal/documents"
	"github.com/heucuva/llmgw/internal/units"
)

func readLoopCall(name, arguments string) functionCall {
	call := functionCall{ID: "call-" + name, Type: "function"}
	call.Function.Name, call.Function.Arguments = name, arguments
	return call
}

func TestReadLoopProfile(t *testing.T) {
	config := DefaultConfig()
	config.ExplicitDefaults = true
	config.ReadLoop = ReadLoopPolicy{
		ReadTools: []string{"peek"}, MaxIdentical: 1, MaxCorrections: new(0), Guidance: "Move on.",
		ReadTTL:       units.Duration(12 * time.Second),
		ActionHistory: 12, MaxIdenticalCommands: new(3), MaxIdenticalEdits: new(0), MaxBackgroundStarts: new(0),
		EditNotice: "Check the diff.", CommandNotice: "Check the terminal.", BackgroundNotice: "Use sync.",
		ActionStopReply: "No progress.", EditFailure: `^unchanged`,
		CacheRanges: new(0), CacheTTL: units.Duration(45 * time.Second), CacheReject: `^unavailable`, CacheView: cacheViewMetadata,
		ShellTools: []string{"ps"}, PreferNative: new(false), MaxMergeLines: 500, PageLines: 25, MaxSequential: new(0),
		FileGuidance: "Use {reader}.", PageMessage: "Stop after {limit}.",
	}
	path := filepath.Join(t.TempDir(), "read.yaml")
	if err := config.Save(path); err != nil {
		t.Fatal(err)
	}

	loaded, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}

	policy := loaded.ReadLoop.withDefaults()
	if policy.ReadTTL != units.Duration(12*time.Second) || (ReadLoopPolicy{CacheTTL: policy.CacheTTL}).withDefaults().ReadTTL != defaultReadTTL {
		t.Fatal("read TTL did not round trip independently of the file cache")
	}

	if policy.ActionHistory != 12 || *policy.MaxIdenticalCommands != 3 || *policy.MaxIdenticalEdits != 0 || *policy.MaxBackgroundStarts != 0 || !policy.editFailure.MatchString("unchanged") || policy.ActionStopReply != "No progress." {
		t.Fatal("configured action guard did not round trip")
	}

	if *policy.CacheRanges != 0 || time.Duration(policy.CacheTTL) != 45*time.Second || !policy.cacheReject.MatchString("unavailable") || policy.CacheView != cacheViewMetadata {
		t.Fatal("configured file cache controls did not round trip")
	}

	if *policy.PreferNative || *policy.MaxSequential != 0 || policy.PageLines != 25 || policy.MaxMergeLines != 500 || !matchesTool(policy.ShellTools, "ps") || policy.FileGuidance != "Use {reader}." || policy.pageNotice() != "Stop after 0." {
		t.Fatal("configured native file controls did not round trip")
	}

	var window readWindow
	read := readLoopCall("peek", `{}`)
	if *policy.MaxCorrections != 0 || window.check(policy, read) != "" || !strings.HasSuffix(window.check(policy, read), policy.Guidance) {
		t.Fatal("configured read limits did not round trip")
	}

	policy.Enabled = new(false)
	if window.check(policy, read) != "" || window.Total != 1 {
		t.Fatal("disabled guard consumed read budget")
	}

	for _, invalid := range []ReadLoopPolicy{
		{ReadTTL: -1}, {ReadTTL: units.Duration(500 * time.Millisecond)}, {ReadTTL: units.Duration(1500 * time.Millisecond)},
		{ActionHistory: -1}, {ActionHistory: 1, MaxIdenticalCommands: new(2)},
		{MaxIdenticalEdits: new(-1)}, {MaxIdenticalCommands: new(-1)}, {MaxBackgroundStarts: new(-2)},
		{EditFailure: "["}, {EditFailure: ".*"}, {EditNotice: " "}, {BackgroundNotice: " "}, {ActionStopReply: " "},
		{CacheRanges: new(-1)}, {CacheTTL: -1}, {CacheReject: "["}, {CacheReject: ".*"}, {CacheView: "unknown"},
		{MaxReads: -1}, {MaxIdentical: -1}, {MaxCorrections: new(-1)}, {EditTools: []string{"READ"}}, {Guidance: " "},
		{MaxSequential: new(-1)}, {PageLines: -1}, {MaxMergeLines: -1}, {ShellTools: []string{" "}}, {FileGuidance: " "}, {PageMessage: " "},
	} {
		config.ReadLoop = invalid
		if err := config.Validate(); err == nil {
			t.Fatal("accepted invalid read_loop settings")
		}
	}
}

func TestShellFileRead(t *testing.T) {
	policy := ReadLoopPolicy{MaxIdentical: 1}.withDefaults()
	const path = `\\NAS\home\project\EntityServer\M_Character_Stream.cpp`
	const command = `Get-Content "` + path + `" | Select-Object -Skip 3094 -First 75`
	terminal := func(command string) functionCall {
		return readLoopCall("run_in_terminal", string(planJSON(map[string]string{"command": command, "mode": "sync"})))
	}

	span, ok := policy.shellRead(terminal(command))
	if !ok || span != (fileSpan{Path: path, Start: 3095, End: 3169}) {
		t.Fatalf("wrong file range: %+v", span)
	}

	var window readWindow
	if window.check(policy, terminal(command)) != "" || window.check(policy, readLoopCall("read_file", string(planJSON(span)))) == "" {
		t.Fatal("equivalent native and shell reads must share the read budget")
	}

	for _, options := range []map[string]any{{"mode": "async"}, {"isBackground": true}, {"script": "extra"}, {"cmd": command}} {
		options["command"] = command
		if _, ok := policy.shellRead(readLoopCall("run_in_terminal", string(planJSON(options)))); ok {
			t.Fatal("rewrote an ambiguous or background request")
		}
	}

	for _, other := range []string{command + "; Get-Date", command + " | Measure-Object", `Get-Content "$path" | Select -First 10`, `Get-Content 'D:\*.go' | Select -First 1`, `Get-Content 'relative' | Select -First 1`, `Get-Content 'D:\test' | Select -First 0`, `Get-Content 'D:\test' | Select -Skip 9223372036854775807 -First 2`} {
		if _, ok := policy.shellRead(terminal(other)); ok {
			t.Errorf("unexpected shell conversion: %s", other)
		}
	}
}

const fileSchema = `{"type":"object","properties":{"filePath":{"type":"string"},"startLine":{"type":"integer","minimum":1},"endLine":{"type":"number"}},"required":["filePath","startLine","endLine"],"additionalProperties":false}`

func fileTools() []planTool {
	return []planTool{
		{Type: "function", Function: functionSpec{Name: "run_in_terminal", Parameters: json.RawMessage(`{"type":"object","properties":{"command":{"type":"string"}}}`)}},
		{Type: "function", Function: functionSpec{Name: "read_file", Parameters: json.RawMessage(fileSchema)}},
	}
}

func TestFileBatch(t *testing.T) {
	policy := ReadLoopPolicy{MaxMergeLines: 150}.withDefaults()
	tools := fileTools()
	reader := policy.reader(tools, nil)
	const path = `\\NAS\home\project\file.cpp`
	shell := readLoopCall("run_in_terminal", string(planJSON(map[string]string{"command": `Get-Content '` + path + `' | Select-Object -Skip 3094 -First 75`})))
	native := readLoopCall("read_file", string(planJSON(fileSpan{path, 3170, 3244})))
	activity := &requestLog{}
	calls, changed := reader.batch(policy, []pendingCall{{Call: shell}, {Call: native}}, activity)
	if !changed || len(calls) != 1 || calls[0].Call.ID != shell.ID || calls[0].Call.Function.Name != "read_file" || calls[0].Call.Function.Arguments != string(planJSON(fileSpan{path, 3095, 3244})) {
		t.Fatalf("expected a single native call: %+v", calls)
	}

	var restored planState
	if err := json.Unmarshal(planJSON(planState{Pending: calls, Components: []component{{}}}), &restored); err != nil {
		t.Fatal(err)
	}

	restored.toolResult(restored.Pending[0], planJSON("combined text"))
	turns := restored.Components[0].Messages
	if len(turns) != 2 || turns[0].ToolCallID != shell.ID || turnText(turns[0]) != "combined text" || turns[1].ToolCallID != native.ID || !strings.Contains(turnText(turns[1]), shell.ID) {
		t.Fatal("combined result was not linked to each original call after restore")
	}

	if result, _ := reader.batch(policy, []pendingCall{{Call: shell}, {Call: native, Component: 1}}, activity); len(result) != 2 {
		t.Fatal("merged across workers")
	}

	for _, span := range []fileSpan{{path, 3171, 3180}, {path, 3170, 3245}, {"another", 3170, 3180}} {
		other := readLoopCall("read_file", string(planJSON(span)))
		if result, _ := reader.batch(policy, []pendingCall{{Call: shell}, {Call: other}}, activity); len(result) != 2 {
			t.Errorf("merged disjoint or oversized ranges: %+v", span)
		}
	}

	edit := readLoopCall("edit", `{}`)
	if result, _ := reader.batch(policy, []pendingCall{{Call: shell}, {Call: edit}, {Call: native}}, activity); len(result) != 3 || result[1].Call != edit {
		t.Fatal("collapsed across a non-read operation")
	}

	for _, invalid := range []fileReader{
		policy.reader(tools[:1], nil), policy.reader(tools[1:], nil), policy.reader(tools, planJSON("none")),
		policy.reader(tools, json.RawMessage(`{"type":"function","name":"run_in_terminal"}`)),
		ReadLoopPolicy{PreferNative: new(false)}.withDefaults().reader(tools, nil),
	} {
		if result, changed := invalid.batch(policy, []pendingCall{{Call: shell}}, activity); changed || result[0].Call != shell {
			t.Error("changed a restricted or undeclared call")
		}
	}

	for _, schema := range []string{`{}`, strings.Replace(fileSchema, `"required":[`, `"required":["encoding",`, 1), strings.Replace(fileSchema, `"number"`, `"integer","maximum":100`, 1)} {
		tools[1].Function.Parameters = json.RawMessage(schema)
		if _, changed := policy.reader(tools, nil).batch(policy, []pendingCall{{Call: shell}}, activity); changed {
			t.Error("incompatible read schema accepted")
		}
	}
}

func TestFileCache(t *testing.T) {
	policy := ReadLoopPolicy{CacheRanges: new(2)}.withDefaults()
	now := time.Now().UTC()
	var plan planState
	plan.Components = []component{{}}
	remember := func(path, text string) fileSpan {
		span := fileSpan{path, 3095, 3097}
		part := &plan.Components[0]
		entry := cachedRange{Span: span, Fetched: now, Turn: len(part.Messages)}
		part.Messages = append(part.Messages, textTurn("tool", text))
		plan.rememberFile(entry, policy, now)
		return span
	}

	first := remember(`\\NAS\home\src\sample.cpp`, "first\r\nsecond\r\nthird")
	second := remember(`D:\src\another.cpp`, "one\ntwo\nthree\n")
	if got := plan.cachedFile(fileSpan{first.Path, 3096, 3096}, policy, now); string(got) != `"second\r\n"` {
		t.Fatalf("wrong slice: %s", got)
	}

	if !plan.Files.filter.Insert([]byte("not-the-file")) || plan.cachedFile(fileSpan{"not-the-file", 3095, 3097}, policy, now) != nil {
		t.Fatal("a positive fingerprint substituted a different file")
	}

	remember(`D:\src\third.cpp`, "third\nexample\nfile")
	if plan.cachedFile(second, policy, now) != nil || plan.cachedFile(fileSpan{first.Path, 3094, 3095}, policy, now) != nil {
		t.Fatal("evicted or partially covered range hit")
	}

	plan.Completed, plan.Components = plan.Components, nil
	var restored planState
	data := planJSON(plan)
	if strings.Count(string(data), "second") != 1 || json.Unmarshal(data, &restored) != nil || restored.Files.filter != nil {
		t.Fatal("expected only transcript references in serialized cache")
	}

	if restored.cachedFile(first, policy, now) == nil || restored.cachedFile(first, policy, now.Add(time.Duration(policy.CacheTTL))) != nil {
		t.Fatal("restored entry did not respect absolute TTL")
	}

	plan = planState{Components: []component{{}}}
	for _, output := range []string{"error: denied\nexample\nerror", "too\nshort", "too\nmany\nlines\nhere", "one\ntwo\n[truncated]", ""} {
		span := remember(`D:\src\bad`, output)
		if plan.cachedFile(span, policy, now) != nil {
			t.Fatal("cached incomplete or erroneous output")
		}
	}
}

func TestMixedFileReads(t *testing.T) {
	policy := ReadLoopPolicy{MaxReads: 2, MaxIdentical: 1}.withDefaults()
	const path = `/workspace/example.go`
	read := func(id string, start, end int) functionCall {
		call := readLoopCall("read_file", string(planJSON(fileSpan{path, start, end})))
		call.ID = id
		return call
	}

	plan := planState{Tools: fileTools(), Components: []component{{}, {}}}
	plan.reader = policy.reader(plan.Tools, nil)
	plan.prepareFiles(policy, "owner")
	activity := &requestLog{}
	plan.Pending = []pendingCall{{Call: read("first", 1, 3)}}
	plan.screenReads(policy, activity)
	if len(plan.Pending) != 1 || plan.Pending[0].ReadAt.IsZero() {
		t.Fatal("a miss must request a real client tool")
	}

	plan.toolResult(plan.Pending[0], planJSON("one\ntwo\nthree"))
	plan.returnedFile(plan.Pending[0], policy)
	plan.Pending = []pendingCall{
		{Component: 1, Call: read("left", 1, 2)},
		{Component: 1, Call: read("right", 3, 3)},
		{Component: 1, Call: read("missing", 4, 5)},
	}
	plan.screenReads(policy, activity)
	turns := plan.Components[1].Messages
	if len(plan.Pending) != 1 || plan.Pending[0].Call.ID != "missing" || len(turns) != 2 || turns[0].ToolCallID != "left" || turnText(turns[0]) != "one\ntwo\nthree" || turns[1].ToolCallID != "right" || !strings.Contains(turnText(turns[1]), "combined_with") {
		t.Fatal("a mixed batch lost joined IDs or resent a cached range")
	}

	plan.Pending = []pendingCall{{Component: 1, Call: read("again", 1, 3)}}
	plan.screenReads(policy, activity)
	turns = plan.Components[1].Messages
	if len(plan.Pending) != 0 || len(turns) != 3 || turns[2].ToolCallID != "again" || turnText(turns[2]) != "one\ntwo\nthree" {
		t.Fatal("a cached result was blocked by the client read limits")
	}

	if plan.Reads.Total != 2 || activity.readsCached != 2 || activity.readsMissed != 2 || activity.readsDenied != 0 {
		t.Fatal("cache hits must not consume the client read budget")
	}

	plan.Pending = []pendingCall{{Component: 1, Call: read("over-limit", 6, 7)}}
	plan.screenReads(policy, activity)
	if len(plan.Pending) != 0 || activity.readsDenied != 1 || activity.readsMissed != 2 {
		t.Fatal("an uncached read bypassed the client read limit")
	}

	plan.Reads = readWindow{}
	plan.resetWorkerReads()
	plan.Pending = []pendingCall{{Call: read("old", 1, 3)}, {Call: readLoopCall("apply_patch", `{}`)}}
	plan.screenReads(policy, activity)
	if len(plan.Pending) != 2 || len(plan.Files.Entries) != 0 || !plan.Pending[0].ReadAt.IsZero() {
		t.Fatal("used or retained cache data across a mutation")
	}
}

func TestReadTTLWithCache(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		policy := ReadLoopPolicy{MaxReads: 1, ReadTTL: units.Duration(2 * time.Second), CacheTTL: units.Duration(10 * time.Second)}.withDefaults()
		plan := planState{Tools: fileTools()}
		plan.reader = policy.reader(plan.Tools, nil)
		plan.prepareFiles(policy, "owner")
		activity := &requestLog{}
		read := func(path string) {
			call := readLoopCall("read_file", string(planJSON(fileSpan{path, 1, 1})))
			plan.Pending = []pendingCall{{Component: plannerCaller, Call: call}}
			plan.screenReads(policy, activity)
		}

		read("/first.go")
		plan.toolResult(plan.Pending[0], planJSON("first"))
		plan.returnedFile(plan.Pending[0], policy)
		time.Sleep(time.Second)
		read("/first.go")
		read("/second.go")
		if activity.readsDenied != 1 || activity.readsCached != 1 || plan.Reads.Total != 1 {
			t.Fatal("cache hit changed the active read budget")
		}

		time.Sleep(time.Second)
		read("/first.go")
		if activity.readsCached != 2 || plan.Reads.Total != 0 || plan.Reads.Streak != 0 || len(plan.Reads.Buckets) != 0 {
			t.Fatal("cache hit or denial extended the original read lifetime")
		}

		read("/second.go")
		if len(plan.Pending) != 1 || activity.readsMissed != 2 || plan.Reads.Total != 1 {
			t.Fatal("uncached read did not regain its allowance")
		}
	})
}

func TestWorkerReadStreaks(t *testing.T) {
	policy := ReadLoopPolicy{MaxReads: 4, ReadTTL: units.Duration(10 * time.Second)}.withDefaults()
	plan := planState{Components: []component{{}, {}}}
	search := readLoopCall("grep_search", `{"query":"same"}`)
	check := func(component int, second int64, call functionCall, rule string) toolDenial {
		t.Helper()
		caller := &plan.Reads.callerReads
		if component != plannerCaller {
			caller = &plan.Components[component].callerReads
		}

		denial := plan.Reads.screen(policy, call, caller, second)
		if denial.rule != rule {
			t.Fatalf("caller %d at %d: got %q, want %q",
				component,
				second,
				denial.rule,
				rule)
		}

		return denial
	}

	check(0, 10, search, "")
	check(plannerCaller, 11, search, "")
	check(0, 12, search, "")
	data := planJSON(plan)
	plan = planState{}
	if err := json.Unmarshal(data, &plan); err != nil {
		t.Fatal(err)
	}

	denial := check(0, 13, search, "max_identical")
	if !strings.Contains(denial.matches, "00:00:10Z, 1970-01-01T00:00:12Z") || strings.Contains(denial.matches, "00:00:11Z") {
		t.Fatalf("worker streak included another caller: %s", denial.matches)
	}

	check(1, 14, readLoopCall("grep_search", `{"query":"other"}`), "")
	check(plannerCaller, 15, search, "max_reads")
	check(0, 20, search, "")
	check(0, 21, search, "max_identical")
}

func TestWorkflowReadLimits(t *testing.T) {
	config := DefaultConfig()
	config.ReadLoop = ReadLoopPolicy{MaxReads: 20, MaxIdentical: 10}
	flow := config.enrolledBuiltins()[agentWorkflow]
	flow.ReadLoop = WorkflowReadLimits{MaxIdentical: 1, MaxCorrections: new(0), MaxSequential: new(0)}
	config.Workflows = map[string]WorkflowDefinition{agentWorkflow: flow}
	path := filepath.Join(t.TempDir(), "workflow.yaml")
	if err := config.Save(path); err != nil {
		t.Fatal(err)
	}

	loaded, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}

	registry, err := loaded.registry()
	if err != nil {
		t.Fatal(err)
	}

	gateway := router{registry: registry, readLoop: loaded.ReadLoop.withDefaults()}
	policy := gateway.readPolicy(agentWorkflow)
	if policy.MaxReads != 20 || *policy.MaxSequential != 0 || gateway.readPolicy(chatWorkflow).MaxIdentical != 10 {
		t.Fatal("workflow settings replaced inherited limits or affected another workflow")
	}

	search := readLoopCall("grep_search", `{"query":"same"}`)
	history := []planTurn{textTurn("user", "inspect"), {Role: "assistant", ToolCalls: []functionCall{search}},
		{Role: "tool", ToolCallID: search.ID, Content: planJSON("found")}}
	body := map[string]json.RawMessage{"messages": planJSON(history)}
	for range 2 {
		plan, err := gateway.startPlan(ChatAPI, body, "owner", planControl{workflow: agentWorkflow})
		if err != nil {
			t.Fatal(err)
		}

		tools := planTools{gateway: &gateway, plan: plan, activity: &requestLog{}}
		plan.Pending = []pendingCall{{Component: plannerCaller, Call: search}}
		if !tools.Deliver(false) || len(plan.Pending) != 1 || plan.Reads.Total != 1 {
			t.Fatal("fresh workflow imported another run's reads")
		}

		if !tools.Deliver(false) || len(plan.Pending) != 0 || !strings.Contains(turnText(plan.Messages[len(plan.Messages)-1]), "max_identical = 1") {
			t.Fatal("workflow repeat and correction limits were not applied")
		}
	}

	flow.ReadLoop.MaxIdentical = -1
	config.Workflows[agentWorkflow] = flow
	if err := config.Validate(); err == nil || !strings.Contains(err.Error(), "workflows.agent") {
		t.Fatalf("invalid workflow limit not identified: %v", err)
	}
}

func TestPlannerAndWorkerReadBudget(t *testing.T) {
	policy := ReadLoopPolicy{MaxReads: 1, MaxIdentical: 1, MaxCorrections: new(0)}.withDefaults()
	read := func(caller int, id string, start, end int) pendingCall {
		call := readLoopCall("read_file", string(planJSON(fileSpan{"/workspace/source.cpp", start, end})))
		call.ID = id
		return pendingCall{Component: caller, Call: call}
	}

	for _, source := range []int{plannerCaller, 0} {
		plan := planState{Tools: fileTools(), Components: []component{{}}}
		plan.reader = policy.reader(plan.Tools, nil)
		plan.prepareFiles(policy, "owner")
		activity := &requestLog{}
		tools := planTools{gateway: &router{readLoop: policy}, plan: &plan, activity: activity}
		plan.Pending = []pendingCall{read(source, "first", 1, 3)}
		if !tools.Deliver(false) || len(plan.Pending) != 1 {
			t.Fatal("the initial read must reach the client")
		}

		plan.toolResult(plan.Pending[0], planJSON("one\ntwo\nthree"))
		plan.returnedFile(plan.Pending[0], policy)
		for _, caller := range []int{plannerCaller, 0} {
			plan.Pending = []pendingCall{read(caller, "local", 2, 2), read(caller, "miss", 5, 6)}
			if tools.Deliver(false) || len(plan.Pending) != 0 {
				t.Fatal("a locally fulfilled read was treated as a fully blocked batch")
			}

			turns := plan.Messages
			if caller != plannerCaller {
				turns = plan.Components[caller].Messages
			}

			if len(turns) < 2 || turnText(turns[len(turns)-2]) != "two\n" || turnText(turns[len(turns)-1]) != policy.notice(true) {
				t.Fatal("expected a local slice and a denial only for the uncached range")
			}
		}

		if activity.readsCached != 2 || activity.readsDenied != 2 || plan.Reads.Total != 1 || plan.Reads.Corrections != 0 {
			t.Fatal("only the initial read should be charged")
		}

		plan.Pending = []pendingCall{read(source, "blocked", 7, 9)}
		if !tools.Deliver(false) || len(plan.Pending) != 0 || !strings.Contains(turnText(plan.Messages[len(plan.Messages)-1]), "read_loop.max_reads = 1") {
			t.Fatal("a fully blocked client batch must still stop at the correction limit")
		}
	}
}

func TestLocalLookupWithBlockedRead(t *testing.T) {
	cache, err := documents.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()

	policy := ReadLoopPolicy{MaxReads: 1, MaxCorrections: new(0)}.withDefaults()
	plan := planState{Tools: fileTools(), Reads: readWindow{Total: 1}}
	tools := planTools{gateway: &router{readLoop: policy, documents: cache}, plan: &plan, activity: &requestLog{}}
	tools.policy.MaxCalls = 2
	tools.needs.identity = "owner"
	lookup := readLoopCall("llmgw_search", `{"query":"inventory"}`)
	read := readLoopCall("read_file", `{"filePath":"/workspace/source.cpp","startLine":1,"endLine":10}`)
	plan.Messages = []planTurn{{Role: "assistant", ToolCalls: []functionCall{lookup, read}}}
	if err := tools.Dispatch(false); err != nil {
		t.Fatal(err)
	}

	if tools.Deliver(false) || len(plan.Pending) != 0 || plan.Lookups != 1 || plan.Reads.Total != 1 || plan.Reads.Corrections != 0 {
		t.Fatal("a local document lookup must return to the planner without consuming a client correction")
	}

	plan.Pending = []pendingCall{{Component: plannerCaller, Call: read}}
	if !tools.Deliver(false) || len(plan.Pending) != 0 {
		t.Fatal("an earlier lookup bypassed the guard on a later batch")
	}
}

func TestReadLimitKeepsQueuedWork(t *testing.T) {
	policy := ReadLoopPolicy{MaxReads: 1, MaxCorrections: new(0)}.withDefaults()
	plan := planState{Components: []component{{}}, Options: map[string]json.RawMessage{"parallel_tool_calls": planJSON(false)}}
	tools := planTools{gateway: &router{readLoop: policy}, plan: &plan, activity: &requestLog{}}
	plan.Pending = []pendingCall{
		{Call: readLoopCall("grep_search", `{"query":"first"}`)},
		{Call: readLoopCall("file_search", `{"query":"*.cpp"}`)},
		{Call: readLoopCall("create_file", `{"filePath":"/workspace/new.go","content":"package inventory"}`)},
	}
	if !tools.Deliver(true) || len(plan.Pending) != 1 || len(plan.Queued) != 2 {
		t.Fatal("expected one client search with two calls queued")
	}

	tools.Drain()
	if tools.Deliver(true) || len(plan.Pending) != 0 || len(plan.Queued) != 1 || plan.Reads.Corrections != 0 {
		t.Fatal("a blocked search stopped the queue before the edit")
	}

	tools.Drain()
	if !tools.Deliver(true) || len(plan.Pending) != 1 || plan.Pending[0].Call.Function.Name != "create_file" || plan.Reads.Total != 1 {
		t.Fatal("the permitted edit did not reach the client")
	}
}

func TestFileCacheHandoff(t *testing.T) {
	config := DefaultConfig()
	store := testVault(t, &config)
	config.PlannerCache = config.PlannerCache.WithDefaults()
	config.PlannerCache.Persistent, config.PlannerCache.Directory = new(true), t.TempDir()
	policy := config.ReadLoop.withDefaults()
	open := func() *router {
		t.Helper()
		gateway := &router{readLoop: policy, options: Options{Keys: store}}
		gateway.planning.MissingToolState = "error"
		cache, err := gateway.openDocuments(config)
		if err != nil {
			t.Fatal(err)
		}

		gateway.documents = cache
		t.Cleanup(func() { cache.Close() })
		return gateway
	}

	const owner = "key-one"
	const path = `D:\src\private.go`
	read := func(id string, line int) pendingCall {
		call := readLoopCall("read_file", string(planJSON(fileSpan{path, line, line})))
		call.ID = id
		return pendingCall{Call: call}
	}

	plan := &planState{API: ChatAPI, Tools: fileTools(), Components: []component{{}}}
	plan.reader = policy.reader(plan.Tools, nil)
	plan.prepareFiles(policy, owner)
	plan.Pending = []pendingCall{read("private", 1)}
	plan.screenReads(policy, &requestLog{})
	plan.toolResult(plan.Pending[0], json.RawMessage(`[{"type":"text","text":"private sample"}]`))
	plan.returnedFile(plan.Pending[0], policy)
	plan.Pending = []pendingCall{read("pending", 5)}
	plan.screenReads(policy, &requestLog{})
	gateway := open()
	reply, _, err := gateway.recordPlan(owner, plan)
	if err != nil || len(reply.ToolCalls) != 1 || strings.Contains(string(planJSON(reply)), "private sample") {
		t.Fatal("invalid public handoff", err)
	}

	if err := gateway.documents.Close(); err != nil {
		t.Fatal(err)
	}

	gateway = open()
	output := textTurn("tool", "more lines")
	output.ToolCallID = reply.ToolCalls[0].ID
	body := map[string]json.RawMessage{"messages": planJSON([]planTurn{reply, output})}
	if _, err := gateway.startPlan(ChatAPI, body, "key-two", planControl{}); !errors.Is(err, documents.ErrMissing) {
		t.Fatal("another key could resume a private file handoff")
	}

	restored, err := gateway.startPlan(ChatAPI, body, owner, planControl{})
	if err != nil {
		t.Fatal(err)
	}

	restored.reader = policy.reader(restored.Tools, nil)
	restored.prepareFiles(policy, owner)
	restored.Pending = []pendingCall{read("hit", 1)}
	restored.screenReads(policy, &requestLog{})
	turns := restored.Components[0].Messages
	if len(restored.Pending) != 0 || len(turns) != 3 || turns[2].ToolCallID != "hit" || string(turns[2].Content) != string(turns[0].Content) {
		t.Fatal("restart lost the cached text block or private call ID")
	}

	for _, choice := range []string{"required", "none"} {
		copyPlan := *restored
		copyPlan.Options = map[string]json.RawMessage{"tool_choice": planJSON(choice)}
		copyPlan.prepareFiles(policy, owner)
		if len(copyPlan.Files.Entries) != 0 {
			t.Fatal("forced tool choice allowed cached data")
		}
	}

	for _, restricted := range []ReadLoopPolicy{{CacheRanges: new(0)}, {CacheReject: "^private"}} {
		copyPlan := *restored
		copyPlan.prepareFiles(restricted.withDefaults(), owner)
		if len(copyPlan.Files.Entries) != 0 {
			t.Fatal("tighter policy retained cached data")
		}
	}

	changed := *restored
	changed.Tools = fileTools()
	changed.Tools[1].Function.Description = "different workspace reader"
	changed.prepareFiles(policy, owner)
	if len(changed.Files.Entries) != 0 {
		t.Fatal("changed reader retained old contents")
	}

	restored.Pending = []pendingCall{read("failed", 10)}
	restored.screenReads(policy, &requestLog{})
	restored.toolResult(restored.Pending[0], planJSON("Permission denied"))
	restored.returnedFile(restored.Pending[0], policy)
	if len(restored.Files.Entries) != 0 {
		t.Fatal("failed read left stale file contents")
	}
}

func TestReadEnvelope(t *testing.T) {
	for api, body := range map[string]string{
		ChatAPI:      `{"id":"sample-id","usage":{"total_tokens":42},"choices":[{"message":{"content":"preserved","tool_calls":[]}}]}`,
		ResponsesAPI: `{"id":"sample-id","usage":{"total_tokens":42},"output":[{"type":"reasoning","encrypted_content":"preserved"},{"type":"function_call","call_id":"call-read_file"},{"type":"function_call","call_id":"merged"}]}`,
	} {
		guard := directReads{api: api}
		result := string(guard.replaceTools([]byte(body), []functionCall{readLoopCall("read_file", `{}`)}))
		if !strings.Contains(result, "preserved") || !strings.Contains(result, "sample-id") || !strings.Contains(result, `"total_tokens":42`) || strings.Contains(result, "merged") || !strings.Contains(result, "read_file") {
			t.Fatalf("%s lost non-tool output: %s", api, result)
		}
	}
}

func TestNativeReadDispatch(t *testing.T) {
	const path = `\\NAS\home\source\sample.cpp`
	lines := strings.Repeat("synthetic lines\n", 150)
	page := func(id string, skip int) functionCall {
		command := `Get-Content "` + path + `" | Select-Object -Skip ` + strconv.Itoa(skip) + ` -First 75`
		call := readLoopCall("run_in_terminal", string(planJSON(map[string]string{"command": command, "mode": "sync", "goal": "inspect"})))
		call.ID = id
		return call
	}

	for _, api := range []string{ChatAPI, ResponsesAPI} {
		for _, planned := range []bool{false, true} {
			t.Run(api+"/planned="+strconv.FormatBool(planned), func(t *testing.T) {
				mock := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
					if strings.HasPrefix(req.URL.Path, "/classifier/") {
						io.WriteString(out, `{"choices":[{"message":{"content":"{\"workload\":\"simple\"}"}}]}`)
						return
					}

					var request struct {
						Messages []planTurn
						Stream   bool
					}
					data, _ := io.ReadAll(req.Body)
					if json.Unmarshal(data, &request) != nil || !strings.Contains(string(data), "prefer read_file") {
						t.Error("missing native read guidance")
					}

					reply := planTurn{Role: "assistant", ToolCalls: []functionCall{page("first", 3094), page("second", 3169)}}
					if !planned {
						sendPlan(out, api, request.Stream, reply)
						return
					}

					last := request.Messages[len(request.Messages)-1]
					if strings.HasPrefix(req.URL.Path, "/planner/") {
						if last.Role == "user" {
							reply.ToolCalls = []functionCall{readLoopCall("llmgw_delegate", `{"task":"inspect source"}`)}
						} else {
							reply = textTurn("assistant", turnText(last))
						}
					} else if last.ToolCallID == "cached" {
						if turnText(last) != "synthetic lines\n" {
							t.Error("missing cached line under original worker ID")
						}

						reply = textTurn("assistant", "inspected once")
					} else if last.Role == "tool" {
						prior := request.Messages[len(request.Messages)-2]
						if last.ToolCallID != "second" || prior.ToolCallID != "first" || turnText(prior) != lines || !strings.Contains(turnText(last), "combined_with") || strings.Count(string(data), "synthetic lines") != 150 {
							t.Error("combined worker reply duplicated or missing")
						}

						repeated := readLoopCall("read_file", string(planJSON(fileSpan{path, 3100, 3100})))
						repeated.ID = "cached"
						reply.ToolCalls = []functionCall{repeated}
					}

					sendPlan(out, ChatAPI, false, reply)
				}))
				defer mock.Close()

				config := workloadOnlyConfig()
				config.Router.Default = legacyRouting
				config.Model("classifier").BaseURL = mock.URL + "/classifier"
				config.Model(DefaultName).BaseURL = mock.URL + "/worker"
				var logs strings.Builder
				options := Options{Logger: log.New(&logs, "", 0)}
				var auth string
				if planned {
					config.ReadLoop.MaxReads = 1
					config.ReadLoop.MaxCorrections = new(0)
					options.Keys = testVault(t, &config)
					token, err := options.Keys.IssueFor("tester", "editor", 0, false)
					if err != nil {
						t.Fatal(err)
					}

					auth = "Bearer " + string(token)
					planner := *config.Model(DefaultName)
					planner.Name, planner.BaseURL = "coordinator", mock.URL+"/planner"
					config.Models = append(config.Models, planner)
					config.Pools = append(config.Pools, PoolConfig{Name: plannerPool, Members: []Member{{Model: planner.Name}}})
				}

				handler, err := NewWithOptions(config, options)
				if err != nil {
					t.Fatal(err)
				}
				defer handler.Close()

				user := textTurn("user", "inspect source")
				body := map[string]any{"messages": []planTurn{user}, "tools": fileTools()}
				if api == ResponsesAPI {
					delete(body, "messages")
					body["input"] = []planTurn{user}
					var tools []map[string]any
					for _, tool := range fileTools() {
						tools = append(tools, map[string]any{"type": "function", "name": tool.Function.Name, "parameters": tool.Function.Parameters})
					}

					body["tools"] = tools
				}

				post := func() string {
					t.Helper()
					request := httptest.NewRequest(http.MethodPost, "/v1/"+api, strings.NewReader(string(planJSON(body))))
					request.Header.Set("Authorization", auth)
					out := httptest.NewRecorder()
					handler.ServeHTTP(out, request)
					if out.Code != http.StatusOK {
						t.Fatalf("HTTP %d: %s", out.Code, out.Body.String())
					}

					return out.Body.String()
				}

				body["stream"] = true
				if stream := post(); !strings.Contains(stream, "read_file") || !strings.Contains(stream, "3244") || strings.Contains(stream, "Get-Content") || strings.Contains(stream, "run_in_terminal") {
					t.Fatal("stream did not contain a combined native read")
				}

				body["stream"] = false
				result := post()
				var response struct {
					Choices []struct{ Message planTurn }
					Output  []responseTool
				}
				if err := json.Unmarshal([]byte(result), &response); err != nil {
					t.Fatal(err)
				}

				var calls []functionCall
				if api == ChatAPI {
					calls = response.Choices[0].Message.ToolCalls
				} else {
					for _, item := range response.Output {
						calls = append(calls, item.call())
					}
				}

				if len(calls) != 1 || calls[0].Function.Name != "read_file" || calls[0].Function.Arguments != string(planJSON(fileSpan{path, 3095, 3244})) {
					t.Fatal("expected one exact native read")
				}

				if !strings.Contains(logs.String(), "reads_native=2 reads_merged=1") || strings.Contains(logs.String(), "sample.cpp") {
					t.Fatal("expected anonymous read statistics")
				}

				if !planned {
					return
				}

				if api == ChatAPI {
					body["messages"] = []planTurn{user, response.Choices[0].Message, {Role: "tool", ToolCallID: calls[0].ID, Content: planJSON(lines)}}
				} else {
					body["input"] = []any{map[string]string{"type": "function_call_output", "call_id": calls[0].ID, "output": lines}}
				}

				if !strings.Contains(post(), "inspected once") || !strings.Contains(logs.String(), "reads_cached=1") || !strings.Contains(logs.String(), "reads_missed=1") || strings.Contains(logs.String(), "reads_denied=") {
					t.Fatal("planner did not complete the cached follow-up after using its only client read")
				}

				status := handler.Status()
				if status.ReadsCached != 1 || status.ReadsMissed != 2 || status.ReadsNative != 4 || status.ReadsMerged != 2 {
					t.Fatalf("unexpected file cache activity: %+v", status.FileReadStats)
				}

				get := func(path string) []byte {
					req := httptest.NewRequest(http.MethodGet, "/v1/cache"+path, nil)
					req.Header.Set("Authorization", auth)
					out := httptest.NewRecorder()
					handler.ServeHTTP(out, req)
					if out.Code != http.StatusOK || out.Header().Get("Cache-Control") != "no-store" {
						t.Fatalf("cache view: HTTP %d", out.Code)
					}

					return out.Body.Bytes()
				}
				var rows []CacheNamespace
				data := get("")
				if json.Unmarshal(data, &rows) != nil || len(rows) != 1 || len(rows[0].Ranges) != 1 || strings.Contains(string(data), "synthetic lines") {
					t.Fatalf("expected one saved file range without content: %s", data)
				}

				file := rows[0].Ranges[0]
				var preview CachePreview
				if json.Unmarshal(get("/"+file.Ref), &preview) != nil || preview.Text != lines || !file.Saved || file.Path != path || file.Start != 3095 || file.End != 3244 {
					t.Fatal("expected exactly the original combined client read")
				}
			})
		}
	}
}

func TestSequentialReads(t *testing.T) {
	policy := ReadLoopPolicy{}.withDefaults()
	page := func(start, end int) functionCall {
		return readLoopCall("read_file", string(planJSON(fileSpan{`D:\src\sample.cpp`, start, end})))
	}

	first := readLoopCall("run_in_terminal", `{"command":"Get-Content 'D:\\src\\sample.cpp' | Select -Skip 3094 -First 75"}`)
	second, third := page(3170, 3244), page(3245, 3319)
	turns := []planTurn{textTurn("user", "task"), {Role: "assistant", ToolCalls: []functionCall{first, second}}}
	window := policy.history(replayReads(turns, nil))
	if window.check(policy, third) != policy.pageNotice() || window.check(policy, page(3245, 3500)) != "" {
		t.Fatal("small sequential pages should prompt a focused read, not prevent it")
	}

	for _, next := range []functionCall{page(4000, 4074), readLoopCall("grep_search", `{"query":"symbol"}`)} {
		window = policy.history(replayReads(turns, nil))
		if window.check(policy, next) != "" || window.check(policy, third) != "" {
			t.Fatal("a targeted lookup did not interrupt paging")
		}
	}

	plan := planState{Components: []component{{}, {}}}
	activity := &requestLog{}
	for _, call := range []functionCall{first, second, third} {
		plan.Pending = []pendingCall{{Call: call}}
		plan.screenReads(policy, activity)
	}

	if activity.readsDenied != 1 || len(plan.Pending) != 0 || len(plan.Components[0].Messages) != 1 || turnText(plan.Components[0].Messages[0]) != policy.pageNotice() {
		t.Fatal("worker did not receive paging correction")
	}

	if plan.Reads.Total != 2 || !strings.Contains(activity.stopReply(policy), "read_loop.max_sequential = 2") {
		t.Fatal("distinct small pages must report the paging rule and count only forwarded reads")
	}

	plan.Pending = []pendingCall{{Component: 1, Call: third}}
	plan.screenReads(policy, activity)
	if len(plan.Pending) != 1 {
		t.Fatal("another worker inherited the paging sequence")
	}

	policy.MaxSequential = new(0)
	window = policy.history(replayReads(turns, nil))
	if window.check(policy, third) != "" {
		t.Fatal("disabled paging guard denied a read")
	}
}

func TestReadLoopWindow(t *testing.T) {
	policy := ReadLoopPolicy{ReadTTL: units.Duration(3 * time.Second), MaxReads: 3}.withDefaults()
	var window readWindow
	read := readLoopCall("read_file", `{"path":"one"}`)
	search := readLoopCall("grep_search", `{"query":"other"}`)
	check := func(second int64, call functionCall, rule string) {
		t.Helper()
		if got := window.screen(policy, call, &window.callerReads, second); got.rule != rule {
			t.Fatalf("at %d: got %q, want %q", second, got.rule, rule)
		}
	}

	check(100, read, "")
	check(100, search, "")
	check(101, read, "")
	check(102, search, "max_reads")
	if len(window.Buckets) != 2 || window.Buckets[0].Count != 2 {
		t.Fatal("expected only occupied seconds to hold admitted reads")
	}

	data := planJSON(window)
	window = readWindow{}
	if err := json.Unmarshal(data, &window); err != nil {
		t.Fatal(err)
	}

	check(103, read, "")
	check(103, read, "max_identical")
	if window.Total != 2 || window.Streak != 2 {
		t.Fatal("expiry did not subtract just the oldest second after handoff")
	}

	check(104, read, "")
	check(200, search, "")
	if window.Total != 1 || window.Streak != 1 || len(window.Buckets) != 1 {
		t.Fatal("inactive reads did not expire")
	}

	var worker callerReads
	page := func(second int64, start int) string {
		call := readLoopCall("read_file", string(planJSON(fileSpan{"/one", start, start + 9})))
		return window.screen(policy, call, &worker, second).rule
	}

	if page(300, 1) != "" || page(301, 11) != "" || page(302, 21) != "max_sequential" || page(303, 21) != "" || worker.Paging.Pages != 2 {
		t.Fatal("worker paging did not roll forward with the read window")
	}
}

func TestReadLoopMatchDetails(t *testing.T) {
	policy := ReadLoopPolicy{ReadTTL: units.Duration(30 * time.Second)}.withDefaults()
	read := readLoopCall("read_file", string(planJSON(fileSpan{`D:\private.txt`, 11, 20})))
	other := readLoopCall("read_file", string(planJSON(fileSpan{`D:\private.txt`, 31, 40})))
	shell := readLoopCall("powershell", `{"command":"Get-Content 'D:\\private.txt' | Select -Skip 10 -First 10"}`)
	var window readWindow
	for _, step := range []struct {
		second int64
		call   functionCall
	}{{1, read}, {15, read}, {20, other}, {20, shell}, {31, read}} {
		if denial := window.screen(policy, step.call, &window.callerReads, step.second); denial.message != "" {
			t.Fatalf("unexpected denial at second %d: %s",
				step.second,
				denial.message)
		}
	}

	activity := &requestLog{}
	activity.denyTool(policy, read, window.screen(policy, read, &window.callerReads, 32))
	reply := activity.stopReply(policy)
	for _, want := range []string{
		"read_loop.max_identical = 2", "read_file (lines 11-20)", "rolling 30s window",
		"1970-01-01T00:00:20Z, 1970-01-01T00:00:31Z", "Consecutive matches",
	} {
		if !strings.Contains(reply, want) {
			t.Fatalf("missing %q in %q", want, reply)
		}
	}

	for _, unwanted := range []string{"private.txt", "Get-Content", "00:00:01Z", "00:00:15Z", "00:00:32Z"} {
		if strings.Contains(reply, unwanted) {
			t.Fatalf("disclosed arguments or counted an unrelated, expired or blocked read: %s", reply)
		}
	}

	policy.StopReply = "Blocked by {rule}."
	if activity.stopReply(policy) != "Blocked by max_identical." {
		t.Fatal("added details to a custom reply without {matches}")
	}
}

func TestReadLoopSearchMatches(t *testing.T) {
	gateway := router{readLoop: ReadLoopPolicy{}.withDefaults()}
	turns := []planTurn{textTurn("user", "inspect")}
	for index, query := range []string{"private", "other", "private", "different"} {
		call := readLoopCall("grep_search", string(planJSON(map[string]string{"query": query})))
		call.ID = strconv.Itoa(index)
		turns = append(turns, planTurn{Role: "assistant", ToolCalls: []functionCall{call}},
			planTurn{Role: "tool", ToolCallID: call.ID, Content: planJSON("no results")})
	}

	body := map[string]json.RawMessage{
		"messages": planJSON(turns),
		"tools":    json.RawMessage(`[{"type":"function","function":{"name":"grep_search"}}]`),
	}
	guard := gateway.directReads(ChatAPI, "owner", directFlow, body)
	if guard == nil || strings.Contains(string(body["messages"]), defaultReadGuidance) {
		t.Fatal("nonconsecutive searches triggered a repeat warning on replay")
	}

	guard.complete = true
	search := readLoopCall("grep_search", `{"query":"private"}`)
	activity := &requestLog{}
	if guard.filter([]functionCall{search, search}, activity) != nil || guard.window.Total != 6 {
		t.Fatal("a revisit should start a fresh streak without resetting the rolling total")
	}

	stop := guard.filter([]functionCall{search}, activity)
	if stop == nil {
		t.Fatal("third consecutive search was not blocked")
	}

	reply := turnText(*stop)
	if !strings.Contains(reply, "grep_search") || !strings.Contains(reply, "rolling 5m window") ||
		!strings.Contains(reply, "(x2)") || strings.Contains(reply, "private") {
		t.Fatalf("expected two matches in one second without the search text: %s", reply)
	}
}

func TestReadLoop(t *testing.T) {
	policy := ReadLoopPolicy{}.withDefaults()
	var window readWindow
	read := readLoopCall("read_file", `{"path":"a","options":[{"end":2,"start":1}]}`)
	reordered := readLoopCall("READ_FILE", `{ "options": [{"start":1, "end":2}],"path":"a"}`)
	if window.check(policy, read) != "" || window.check(policy, reordered) != "" || !strings.Contains(window.check(policy, read), "same file") {
		t.Fatal("expected the third equivalent call to be denied")
	}

	if window.Total != 2 || window.Streak != 2 {
		t.Fatal("a locally rejected duplicate consumed the client read budget")
	}

	for index := 2; index < policy.MaxReads; index++ {
		if window.check(policy, readLoopCall("glob", `{"query":`+strconv.Itoa(index)+`}`)) != "" {
			t.Fatal("a distinct search was denied early")
		}
	}

	if window.check(policy, readLoopCall("terminal", `{}`)) != "" || !strings.Contains(window.check(policy, read), "40 file reads") || window.Total != policy.MaxReads {
		t.Fatal("only reads admitted for client execution should count toward the total")
	}

	edit := readLoopCall("apply_patch", `{}`)
	turns := []planTurn{textTurn("user", "task"), {Role: "assistant", ToolCalls: []functionCall{read, read, edit}}, {Role: "tool", ToolCallID: read.ID, Content: planJSON("edit complete")}}
	window = policy.history(replayReads(turns, nil))
	if window.check(policy, read) == "" {
		t.Fatal("edit proposal or unrelated output reset the window")
	}

	for _, reset := range []planTurn{{Role: "tool", ToolCallID: edit.ID, Content: planJSON("edit complete")}, textTurn("user", "new task")} {
		window = policy.history(replayReads(append(turns, reset), nil))
		if window.check(policy, read) != "" || window.Total != 1 {
			t.Fatal("edit result or new user turn did not reset the window")
		}
	}
}

func TestRepeatedEdits(t *testing.T) {
	policy := ReadLoopPolicy{MaxIdentical: 1}.withDefaults()
	read := readLoopCall("read_file", `{"filePath":"/fixture.go","startLine":1,"endLine":5}`)
	edit := readLoopCall("replace_string_in_file", `{"filePath":"/fixture.go","oldString":"one","newString":"two","explanation":"fix"}`)
	retry := readLoopCall("replace_string_in_file", `{"explanation":"retry","newString":"two","filePath":"/fixture.go","oldString":"one"}`)
	retry.ID = "new-id"
	for _, result := range []string{"", `{"changed":false}`, `{"isError":true}`, "Edited fixture.go +0 -0", "Error: patch failed", "Successfully updated"} {
		window := policy.history(replayReads([]planTurn{
			textTurn("user", "fix this"), {Role: "assistant", ToolCalls: []functionCall{read, edit}},
			{Role: "tool", ToolCallID: edit.ID, Content: planJSON(result)},
		}, nil))
		var restored readWindow
		if json.Unmarshal(planJSON(window), &restored) != nil || restored.check(policy, retry) != policy.EditNotice {
			t.Fatal("an edit result or a different explanation allowed an identical edit")
		}

		if (restored.check(policy, read) == "") != (result == "Successfully updated") {
			t.Fatal("only a successful edit should reset the read guard")
		}

		if restored.check(policy, readLoopCall("replace_string_in_file", `{"filePath":"/fixture.go","oldString":"two","newString":"three"}`)) != "" {
			t.Fatal("blocked a distinct edit to the same file")
		}
	}

	var window readWindow
	if window.check(policy, readLoopCall("replace_string_in_file", `{"filePath":"/fixture.go","oldString":"same","newString":"same"}`)) == "" {
		t.Fatal("admitted an unchanged replacement")
	}
}

func TestUnchangedPatch(t *testing.T) {
	policy := ReadLoopPolicy{}.withDefaults()
	for _, test := range []struct {
		body    string
		blocked bool
	}{
		{"*** Update File: /test.go\n@@\n context\n-return value\n+return value", true},
		{"*** Update File: /test.go\n@@\n context", true},
		{"*** Update File: /test.go\n@@\n-old\n+old\n@@\n-x\n+y", false},
		{"*** Update File: /test.go\n-line\n context\n+line", false},
		{"*** Update File: /test.go\n-line\n+ line", false},
		{"*** Update File: /test.go\n*** Move to: /other.go", false},
		{"*** Add File: /test.go\n+new", false},
		{"*** Delete File: /test.go", false},
	} {
		var window readWindow
		input := "*** Begin Patch\n" + test.body + "\n*** End Patch\n"
		call := readLoopCall("apply_patch", string(planJSON(map[string]string{"input": input})))
		if blocked := window.check(policy, call) != ""; blocked != test.blocked {
			t.Errorf("unexpected patch decision for %q", test.body)
		}
	}

	var window readWindow
	same := readLoopCall("multi_replace_string_in_file", `{"replacements":[{"oldString":"a","newString":"a"}]}`)
	mixed := readLoopCall("multi_replace_string_in_file", `{"replacements":[{"oldString":"a","newString":"a"},{"oldString":"b","newString":"c"}]}`)
	if window.check(policy, same) == "" || window.check(policy, mixed) != "" {
		t.Fatal("multi-edit should be blocked only if every replacement is unchanged")
	}
}

func TestActionHistory(t *testing.T) {
	policy := ReadLoopPolicy{ActionHistory: 2}.withDefaults()
	patch := "*** Begin Patch\n*** Update File: /test.go\n-old\n+new\n*** End Patch"
	edit := readLoopCall("apply_patch", string(planJSON(map[string]string{"input": patch, "explanation": "first"})))
	retry := readLoopCall("apply_patch", string(planJSON(map[string]string{"input": strings.ReplaceAll(patch, "\n", "\r\n") + "\r\n", "explanation": "again"})))
	var window readWindow
	if window.check(policy, edit) != "" || window.check(policy, retry) != policy.EditNotice {
		t.Fatal("patch was repeated with different metadata and line endings")
	}

	for _, dir := range []string{"first", "second", "third", "first"} {
		command := readLoopCall("run_in_terminal", string(planJSON(map[string]string{"command": "go test", "cwd": dir})))
		if window.check(policy, command) != "" || window.check(policy, command) != policy.CommandNotice {
			t.Fatal("command path or history eviction was ignored")
		}
	}

	if len(window.Commands) != 2 || window.check(policy, edit) == "" || strings.Contains(string(planJSON(window)), "go test") {
		t.Fatal("histories should be independent, bounded and retain fingerprints only")
	}
}

func TestCommandLoop(t *testing.T) {
	policy := ReadLoopPolicy{}.withDefaults()
	start := readLoopCall("run_in_terminal", `{"mode":"async","command":"go test ./...","goal":"test"}`)
	other := readLoopCall("run_in_terminal", `{"isBackground":true,"command":"go build ."}`)
	repeat := readLoopCall("run_in_terminal", `{"mode":"sync","cmd":" go test ./... ","timeout":2000,"explanation":"retry"}`)
	var window readWindow
	if window.check(policy, start) != "" || window.check(policy, other) != policy.BackgroundNotice || window.check(policy, repeat) != policy.CommandNotice {
		t.Fatal("background quota or normalized command repeat missed")
	}

	window.editResult(policy, planJSON("Edited +0 -0"))
	if window.check(policy, repeat) == "" {
		t.Fatal("unchanged edit allowed the same command to run again")
	}

	window.editResult(policy, planJSON("Successfully applied"))
	if window.check(policy, other) == "" || window.check(policy, repeat) != "" || window.Total != 0 {
		t.Fatal("an edit should permit a new test, not another background start")
	}

	plan := planState{Components: []component{{}, {}}, Pending: []pendingCall{{Call: start}, {Component: 1, Call: other}}}
	activity := &requestLog{}
	plan.screenReads(policy, activity)
	if len(plan.Pending) != 1 || activity.commandsDenied != 1 || activity.deniedCalls() != 1 || len(plan.Components[1].Messages) != 1 || turnText(plan.Components[1].Messages[0]) != policy.BackgroundNotice {
		t.Fatal("components did not share the background budget or receive local denials")
	}

	policy.MaxBackgroundStarts, policy.MaxIdenticalCommands = new(-1), new(0)
	if window.check(policy, start) != "" || window.check(policy, start) != "" {
		t.Fatal("explicit command opt-outs were ignored")
	}
}

func TestActionDispatch(t *testing.T) {
	patch := "*** Begin Patch\n*** Update File: /fixture_test.go\n-return nil\n+return nil\n*** End Patch"
	var calls []functionCall
	for index := range 2 {
		call := readLoopCall("apply_patch", string(planJSON(map[string]string{"input": patch})))
		call.ID = "edit-" + strconv.Itoa(index)
		calls = append(calls, call)
	}

	for index := range 6 {
		command := "go test ./package" + strconv.Itoa(index)
		call := readLoopCall("run_in_terminal", string(planJSON(map[string]string{"command": command, "mode": "async"})))
		call.ID = "start-" + strconv.Itoa(index)
		calls = append(calls, call)
	}

	for _, api := range []string{ChatAPI, ResponsesAPI} {
		for _, planned := range []bool{false, true} {
			t.Run(api+"/planned="+strconv.FormatBool(planned), func(t *testing.T) {
				mock := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
					if strings.HasPrefix(req.URL.Path, "/classifier/") {
						io.WriteString(out, `{"choices":[{"message":{"content":"{\"workload\":\"simple\"}"}}]}`)
						return
					}

					var request struct{ Stream bool }
					if err := json.NewDecoder(req.Body).Decode(&request); err != nil {
						t.Error(err)
						return
					}

					upstream := api
					if planned {
						upstream = ChatAPI
					}

					sendPlan(out, upstream, request.Stream, planTurn{Role: "assistant", ToolCalls: calls})
				}))
				defer mock.Close()

				config := workloadOnlyConfig()
				config.Router.Default = legacyRouting
				config.Model("classifier").BaseURL = mock.URL + "/classifier"
				config.Model(DefaultName).BaseURL = mock.URL
				var logs strings.Builder
				options := Options{Logger: log.New(&logs, "", 0)}
				var auth string
				if planned {
					options.Keys = testVault(t, &config)
					token, err := options.Keys.IssueFor("tester", "client", 0, false)
					if err != nil {
						t.Fatal(err)
					}

					auth = "Bearer " + string(token)
					config.Pools = append(config.Pools, PoolConfig{Name: plannerPool, Members: []Member{{Model: DefaultName}}})
				}

				handler, err := NewWithOptions(config, options)
				if err != nil {
					t.Fatal(err)
				}
				defer handler.Close()

				user := textTurn("user", "run tests")
				body := map[string]any{
					"messages": []planTurn{user},
					"tools":    json.RawMessage(`[{"type":"function","function":{"name":"apply_patch","parameters":{"type":"object"}}},{"type":"function","function":{"name":"run_in_terminal","parameters":{"type":"object"}}}]`),
				}
				if api == ResponsesAPI {
					delete(body, "messages")
					body["input"] = []planTurn{user}
					body["tools"] = json.RawMessage(`[{"type":"function","name":"apply_patch","parameters":{"type":"object"}},{"type":"function","name":"run_in_terminal","parameters":{"type":"object"}}]`)
				}

				post := func() string {
					t.Helper()
					req := httptest.NewRequest(http.MethodPost, "/v1/"+api, strings.NewReader(string(planJSON(body))))
					req.Header.Set("Authorization", auth)
					out := httptest.NewRecorder()
					handler.ServeHTTP(out, req)
					if out.Code != http.StatusOK {
						t.Fatalf("HTTP %d: %s", out.Code, out.Body.String())
					}

					return out.Body.String()
				}

				first := post()
				var reply struct {
					Choices []struct{ Message planTurn }
					Output  []responseTool
				}
				if err := json.Unmarshal([]byte(first), &reply); err != nil {
					t.Fatal(err)
				}

				if api == ChatAPI {
					if len(reply.Choices) != 1 || len(reply.Choices[0].Message.ToolCalls) != 1 {
						t.Fatal("expected one public terminal request")
					}

					assistant := reply.Choices[0].Message
					body["messages"] = []planTurn{user, assistant, {Role: "tool", ToolCallID: assistant.ToolCalls[0].ID, Content: planJSON("started")}}
				} else {
					if len(reply.Output) != 1 {
						t.Fatal("expected one public Responses request")
					}

					item := reply.Output[0]
					body["input"] = []any{user, map[string]string{"type": "function_call", "name": item.Name, "arguments": item.Arguments, "call_id": item.CallID}, map[string]string{"type": "function_call_output", "call_id": item.CallID, "output": "started"}}
				}

				if !strings.Contains(first, "package0") || !strings.Contains(logs.String(), "edits_denied=2 commands_denied=5") || strings.Contains(logs.String(), "fixture_test.go") {
					t.Fatal("unexpected initial dispatch or diagnostics")
				}

				body["stream"] = true
				if second := post(); !strings.Contains(second, defaultActionStop) || strings.Contains(second, "apply_patch") || strings.Contains(second, "run_in_terminal") {
					t.Fatal("repeat crossed the tool-result boundary or leaked into the stream")
				}
			})
		}
	}
}

func TestDirectWorkflowReadIsolation(t *testing.T) {
	mock := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		if strings.HasPrefix(req.URL.Path, "/classifier/") {
			io.WriteString(out, `{"choices":[{"message":{"content":"{\"workload\":\"simple\"}"}}]}`)
			return
		}

		var input struct{ Messages []planTurn }
		if err := json.NewDecoder(req.Body).Decode(&input); err != nil {
			t.Error(err)
			return
		}

		search := readLoopCall("grep_search", `{"query":"same"}`)
		search.ID = strconv.Itoa(len(input.Messages))
		workflowReply(out, "", search)
	}))
	defer mock.Close()
	config := workloadOnlyConfig()
	config.Model("classifier").BaseURL = mock.URL + "/classifier"
	config.Model(DefaultName).BaseURL = mock.URL
	config.ReadLoop.MaxIdentical = 2
	steps := []WorkflowStep{{Name: "answer", Type: directFlow, Workload: Simple}}
	config.Workflows = map[string]WorkflowDefinition{
		"short": {Steps: steps, ReadLoop: WorkflowReadLimits{MaxIdentical: 1}},
		"long":  {Steps: steps},
	}
	config.Router.Selectable = []string{"short", "long"}
	handler, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	defer handler.Close()

	turns := []planTurn{textTurn("user", "inspect")}
	request := func(workflow string, limit string) {
		t.Helper()
		body := map[string]any{
			"messages": turns,
			"tools":    json.RawMessage(`[{"type":"function","function":{"name":"grep_search"}}]`),
		}
		headers := map[string]string{}
		if workflow != "" {
			headers[WorkflowHeader] = workflow
		}

		out := workflowPost(handler, "", ChatAPI, body, headers)
		var reply struct{ Choices []struct{ Message planTurn } }
		if out.Code != http.StatusOK || json.Unmarshal(out.Body.Bytes(), &reply) != nil || len(reply.Choices) != 1 {
			t.Fatalf("workflow %q: %s", workflow, out.Body)
		}

		turn := reply.Choices[0].Message
		if limit != "" {
			if len(turn.ToolCalls) != 0 || !strings.Contains(turnText(turn), "max_identical = "+limit) {
				t.Fatalf("workflow %q did not enforce limit %s", workflow, limit)
			}

			return
		}

		if len(turn.ToolCalls) != 1 {
			t.Fatalf("workflow %q inherited a previous run: %s", workflow, turnText(turn))
		}

		turns = append(turns, turn, planTurn{Role: "tool", ToolCallID: turn.ToolCalls[0].ID, Content: planJSON("found")})
	}

	request("short", "")
	request("", "1")
	request("long", "")
	request("long", "")
	request("long", "2")
	request("short", "")
	request("short", "1")
}

func TestDirectReadTTL(t *testing.T) {
	for _, api := range []string{ChatAPI, ResponsesAPI} {
		t.Run(api, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				gateway := router{readLoop: ReadLoopPolicy{ReadTTL: units.Duration(2 * time.Second), MaxIdentical: 1}.withDefaults()}
				read := readLoopCall("grep_search", `{"query":"project"}`)
				user := textTurn("user", "inspect")
				request := func(owner string, replay bool) *directReads {
					history := []any{user}
					body := make(map[string]json.RawMessage)
					if api == ChatAPI {
						if replay {
							history = append(history, planTurn{Role: "assistant", ToolCalls: []functionCall{read}})
						}

						body["messages"] = planJSON(history)
						body["tools"] = planJSON([]functionCall{read})
					} else {
						if replay {
							history = append(history, map[string]string{"type": "function_call", "call_id": read.ID, "name": read.Function.Name, "arguments": read.Function.Arguments})
						}

						body["input"] = planJSON(history)
						body["tools"] = planJSON([]map[string]string{{"type": "function", "name": read.Function.Name}})
					}

					return gateway.directReads(api, owner, directFlow, body)
				}

				guard := request("alice", false)
				guard.complete = true
				guard.filter([]functionCall{read}, &requestLog{})
				time.Sleep(1900 * time.Millisecond)
				if request("alice", true).window.Total != 1 || request("bob", true).window.Total != 1 {
					t.Fatal("unexpired read not counted")
				}

				time.Sleep(100 * time.Millisecond)
				if request("alice", true).window.Total != 0 || request("bob", true).window.Total != 1 {
					t.Fatal("history replay renewed the read or shared timestamps across owners")
				}

				time.Sleep(time.Second)
				if request("bob", true).window.Total != 0 {
					t.Fatal("an imported read was renewed on replay")
				}
			})
		})
	}
}

func TestReadTTLToPlanner(t *testing.T) {
	gateway := router{readLoop: ReadLoopPolicy{ReadTTL: units.Duration(5 * time.Second)}.withDefaults()}
	turns := []planTurn{textTurn("user", "research")}
	first := readLoopCall("file_search", `{"query":"first"}`)
	second := readLoopCall("grep_search", `{"query":"second"}`)
	timeline := gateway.readTimeline(ChatAPI, "owner")
	replayReads(turns, timeline)
	now := time.Now().Unix()
	timeline.issued([]functionCall{first}, now-5)
	timeline.issued([]functionCall{second}, now)
	for _, call := range []functionCall{first, second} {
		turns = append(turns, planTurn{Role: "assistant", ToolCalls: []functionCall{call}},
			planTurn{Role: "tool", ToolCallID: call.ID, Content: planJSON("found")})
	}

	body := map[string]json.RawMessage{"messages": planJSON(turns)}
	plan, err := gateway.startPlan(ChatAPI, body, "owner", planControl{})
	if err != nil {
		t.Fatal(err)
	}

	if plan.Reads.Total != 1 || plan.Reads.LastReadKey != readFingerprint(second) {
		t.Fatal("planner did not inherit only the unexpired direct read")
	}
}

func TestDirectReadLoop(t *testing.T) {
	for _, api := range []string{ChatAPI, ResponsesAPI} {
		t.Run(api, func(t *testing.T) {
			read := readLoopCall("grep_search", `{"query":"private"}`)
			edit := readLoopCall("edit", `{}`)
			mock := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
				if strings.HasPrefix(req.URL.Path, "/classifier/") {
					io.WriteString(out, `{"choices":[{"message":{"content":"{\"workload\":\"simple\"}"}}]}`)
					return
				}

				data, _ := io.ReadAll(req.Body)
				if !strings.Contains(string(data), defaultReadGuidance) {
					t.Error("missing pre-generation guidance")
				}

				var input struct{ Stream bool }
				if err := json.Unmarshal(data, &input); err != nil {
					t.Error(err)
				}

				if input.Stream && api == ChatAPI {
					out.Header().Set("Content-Type", "text/event-stream")
					io.WriteString(out, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call-grep_search","type":"function","function":{"name":"grep_search","arguments":"{\"query\":"}}]}}]}`+"\n\n")
					out.(http.Flusher).Flush()
					io.WriteString(out, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"private\"}"}},{"index":1,"id":"call-edit","type":"function","function":{"name":"edit","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`+"\n\ndata: [DONE]\n\n")
					return
				}

				sendPlan(out, api, input.Stream, planTurn{Role: "assistant", ToolCalls: []functionCall{read, edit}})
			}))
			defer mock.Close()
			config := workloadOnlyConfig()
			config.Model("classifier").BaseURL = mock.URL + "/classifier"
			config.Model(DefaultName).BaseURL = mock.URL
			config.ReadLoop.MaxIdentical = 1
			handler, err := New(config)
			if err != nil {
				t.Fatal(err)
			}
			defer handler.Close()

			user := textTurn("user", "inspect files")
			body := map[string]any{
				"messages": []planTurn{user, {Role: "assistant", ToolCalls: []functionCall{read}}, {Role: "tool", ToolCallID: read.ID, Content: planJSON("found")}},
				"tools":    json.RawMessage(`[{"type":"function","function":{"name":"grep_search"}},{"type":"function","function":{"name":"edit"}}]`),
			}
			if api == ResponsesAPI {
				delete(body, "messages")
				body["input"] = []any{user, map[string]string{"type": "function_call", "call_id": read.ID, "name": read.Function.Name, "arguments": read.Function.Arguments}, map[string]string{"type": "function_call_output", "call_id": read.ID, "output": "found"}}
				body["tools"] = json.RawMessage(`[{"type":"function","name":"grep_search"},{"type":"function","name":"edit"}]`)
			}

			for _, stream := range []bool{false, true} {
				body["stream"] = stream
				out := httptest.NewRecorder()
				handler.ServeHTTP(out, httptest.NewRequest(http.MethodPost, "/v1/"+api, strings.NewReader(string(planJSON(body)))))
				if out.Code != http.StatusOK || strings.Contains(out.Body.String(), "private") || strings.Contains(out.Body.String(), read.Function.Name) || !strings.Contains(out.Body.String(), edit.ID) {
					t.Fatalf("mixed tool response was not filtered (stream=%t)", stream)
				}

				if api == ResponsesAPI && stream && strings.Count(out.Body.String(), "event: response.created") != 1 {
					t.Error("filtered stream restarted the Responses envelope")
				}
			}
		})
	}
}

func TestDistinctSearchStop(t *testing.T) {
	policy := ReadLoopPolicy{MaxReads: 2}.withDefaults()
	guard := directReads{policy: policy, complete: true}
	activity := &requestLog{}
	for _, query := range []string{"inventory", "stock"} {
		call := readLoopCall("grep_search", string(planJSON(map[string]string{"query": query})))
		if guard.filter([]functionCall{call}, activity) != nil {
			t.Fatal("blocked a search before the total limit")
		}
	}

	reply := guard.filter([]functionCall{readLoopCall("file_search", `{"query":"*.go"}`)}, activity)
	if reply == nil || !strings.Contains(turnText(*reply), "read_loop.max_reads = 2). The blocked calls") || strings.Contains(turnText(*reply), "repeated") {
		t.Fatal("distinct searches must report the total limit, not a repeated call")
	}

	policy.StopReply = "Blocked by {rule} at {limit}."
	if activity.stopReply(policy) != "Blocked by max_reads at 2." {
		t.Fatal("the configured read stop reply did not use the triggering limit")
	}
}

func TestReadLoopInterruptedBatch(t *testing.T) {
	policy := ReadLoopPolicy{MaxIdentical: 1}.withDefaults()
	read := readLoopCall("read", `{}`)
	edit := readLoopCall("edit", `{}`)
	guard := directReads{policy: policy, api: ChatAPI}
	guard.window.check(policy, read)
	data := planJSON(map[string]any{"choices": []any{map[string]any{
		"finish_reason": "length", "message": planTurn{Role: "assistant", ToolCalls: []functionCall{read, edit}},
	}}})
	if turn := guard.inspect(data, &requestLog{}); turn == nil || len(turn.ToolCalls) > 0 || !strings.Contains(turnText(*turn), "read_loop.max_identical = 1") {
		t.Fatal("filtered response promoted a truncated batch to an executable edit")
	}
}
