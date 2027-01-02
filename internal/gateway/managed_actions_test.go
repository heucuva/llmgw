package gateway

import (
	"context"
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
	"testing/synctest"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/units"
)

type actionFixture struct {
	*libraryFixture
	alice, reviewer, responder, source string
}

func newActionFixture(t *testing.T) *actionFixture {
	t.Helper()
	f := &actionFixture{libraryFixture: newLibraryFixture(t, scopeToolsRead, scopeToolsInvoke)}
	f.config.Sessions.QuotaBytes = 1 << 20
	access := f.config.ListenerAccess
	access.Users["alice"] = append(access.Users["alice"], scopeFlowRun)
	access.Users["bob"] = append(access.Users["bob"], scopeDecideAction, scopeFlowAnswer)
	access.Users["reviewer"] = []string{scopeDecideAction}
	access.Users["responder"] = []string{scopeFlowAnswer}
	access.Identity = identityFixture()
	access.Identity.Tools = map[string]string{"publish": "reviewer"}
	config, _ := managedToolFixture(t)
	p := config.ManagedTools
	buildWASIFixture(t, p)
	p.InputBytes, p.OutputBytes = 4096, 128
	p.Processes = &ProcessPolicy{MaxHandles: 2, TTL: units.Duration(10 * time.Second)}
	p.MaxProgramSteps = 6
	root := t.TempDir()
	f.source = filepath.Join(root, "source.txt")
	f.write("old text")
	if err := os.WriteFile(filepath.Join(root, "private.txt"), []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}

	p.Worktrees = &WorktreePolicy{MaxTrees: 3, MaxBytes: 4096, Projects: map[string]TreeProject{
		"docs": {Root: root, Files: map[string]string{"source": "source.txt"}},
	}}
	echo := p.Tools["echo"]
	echo.Command = &WASICommand{Background: true}
	p.Tools["echo"] = echo
	mounted := echo
	mounted.Project = "docs"
	mounted.Command = &WASICommand{Mounts: []string{"source"}, Args: []string{"inspect"}, Env: map[string]string{"LABEL": "fixed"}}
	p.Tools["inspect"] = mounted
	p.Tools["program"] = ManagedTool{Kind: toolProgram, Users: []string{"alice", "bob"}, Description: "bounded program"}
	for _, kind := range []string{treeOpen, treeRead, treeSearch, treeWrite, treePatch, treeDiff, treePublish, treeDrop} {
		name := strings.TrimPrefix(kind, "tree.")
		tool := ManagedTool{Kind: kind, Users: []string{"alice", "bob"}, Project: "docs", Description: name}
		if kind == treePublish {
			tool.Verify = "echo"
		}

		p.Tools[name] = tool
	}

	f.config.ManagedTools = p
	f.alice = f.issue("alice", "client", false)
	f.reviewer = f.issue("reviewer", "sign", false)
	f.responder = f.issue("responder", "client", false)
	return f
}

func (f *actionFixture) write(text string) {
	f.t.Helper()
	if err := os.WriteFile(f.source, []byte(text), 0600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *actionFixture) expect(text string) {
	f.t.Helper()
	if data, err := os.ReadFile(f.source); err != nil || string(data) != text {
		f.t.Fatalf("expected %q, got %q: %v", text, data, err)
	}
}

func (f *actionFixture) invoke(call managedCall, status int) managedResult {
	f.t.Helper()
	body, _ := f.request(f.alice, "POST", "/tools/invoke", string(planJSON(call)), "", status)
	var result managedResult
	if json.Unmarshal([]byte(body), &result) != nil {
		f.t.Fatal("invalid tool response")
	}

	return result
}

func TestManagedSnapshotsAndPrograms(t *testing.T) {
	f := newActionFixture(t)
	p := f.config.ManagedTools
	files := p.Worktrees.Projects["docs"].Files
	files["source"] = "../source.txt"
	if f.config.Validate() == nil {
		t.Fatal("accepted traversal in registered file")
	}

	files["source"] = "source.txt"
	f.config.ListenerAccess.Identity.Tools = nil
	if f.config.Validate() == nil {
		t.Fatal("accepted unreviewed publication")
	}

	f.config.ListenerAccess.Identity.Tools = map[string]string{"publish": "reviewer"}
	f.start()
	bob := f.issue("bob", "desktop", false)
	f.request(f.alice, "POST", "/tools/invoke", `{"tool":"echo","args":{"text":null}}`, "", 400)
	tree := f.invoke(managedCall{Tool: "open", Args: map[string]string{}}, 200).Result
	ref := map[string]string{"tree": tree, "file": "source"}
	read := managedCall{Tool: "read", Args: ref}
	f.request(bob, "POST", "/tools/invoke", string(planJSON(read)), "", 404)
	f.invoke(managedCall{Tool: "read", Args: map[string]string{"tree": tree, "file": "private"}}, 404)
	f.invoke(managedCall{Tool: "patch", Args: map[string]string{"tree": tree, "file": "source", "old": "old", "text": "new"}}, 200)
	f.expect("old text")
	if got := f.invoke(managedCall{Tool: "diff", Args: ref}, 200).Result; got != `{"after":"new text","before":"old text"}` {
		t.Fatal("unexpected diff", got)
	}

	if got := f.invoke(managedCall{Tool: "search", Args: map[string]string{"tree": tree, "query": "new"}}, 200).Result; got != "source" {
		t.Fatal("search missed edited snapshot")
	}

	if got := f.invoke(managedCall{Tool: "inspect", Args: map[string]string{"tree": tree, "text": ""}}, 200); got.Result != "new text" {
		t.Fatal("WASI snapshot command did not see the scoped edit")
	}

	program := managedCall{Tool: "program", Args: map[string]string{}, Steps: []programStep{
		{Name: "first", Tool: "read", Args: ref},
		{Name: "second", Tool: "echo", Args: map[string]string{"text": "$first"}, When: &stepCondition{Ref: "first", Equals: "new text"}},
	}}
	if got := f.invoke(program, 200); got.Result != "new text" {
		t.Fatal("program did not pass the typed reference")
	}

	program.Steps = append(program.Steps, programStep{Name: "again", Tool: "echo", Args: map[string]string{"text": "$first"}})
	f.invoke(program, 409)
	program.Steps = []programStep{{Name: "denied", Tool: "publish", Args: ref}}
	f.invoke(program, 403)
	f.expect("old text")
	f.invoke(managedCall{Tool: "drop", Args: map[string]string{"tree": tree}}, 200)
	f.invoke(read, 404)
	outside := filepath.Join(t.TempDir(), "unregistered.txt")
	if err := os.WriteFile(outside, []byte("unregistered"), 0600); err != nil {
		t.Fatal(err)
	}

	if err := os.Rename(f.source, f.source+".original"); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(outside, f.source); err == nil {
		f.invoke(managedCall{Tool: "open", Args: map[string]string{}}, 404)
	} else {
		t.Log("symbolic link creation unavailable", err)
	}
}

func TestManagedBackgroundDeleteWaitsForExit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		job := &managedProcess{key: "owner", stop: cancel, done: make(chan struct{}), Expires: time.Now().Add(time.Minute)}
		tools := &managedRuntime{processes: map[string]*managedProcess{"job": job}}
		out := new(httptest.ResponseRecorder)
		go tools.processStatus(out, apikey.Entry{ID: job.key}, "job", true)
		synctest.Wait()

		// The guest has received cancellation but still owns its execution slot.
		if ctx.Err() != context.Canceled || out.Code != 0 {
			t.Errorf("before guest exit: cancellation=%v, HTTP status=%d", ctx.Err(), out.Code)
		}

		close(job.done)
		synctest.Wait()
		if out.Code != http.StatusNoContent {
			t.Errorf("after guest exit: HTTP status=%d", out.Code)
		}
	})
}

func TestManagedBackgroundLifecycle(t *testing.T) {
	f := newActionFixture(t)
	stop := f.start()
	cmd := managedCall{Tool: "echo", Args: map[string]string{"text": "wait"}, Background: true}
	const base = "/v1/tools/processes/"
	path := base + f.invoke(cmd, 202).Process
	f.request(f.issue("alice", "second", false), "GET", path, "", "", 404)
	f.request(f.alice, "DELETE", path, "", "", 204)
	f.request(f.alice, "GET", path, "", "", 404)
	cmd.Args["text"] = strings.Repeat("x", 150)
	path = base + f.invoke(cmd, 202).Process
	until := time.Now().Add(3 * time.Second)
	for {
		body, _ := f.request(f.alice, "GET", path, "", "", 200)
		var status managedProcess
		if json.Unmarshal([]byte(body), &status) != nil || time.Now().After(until) {
			t.Fatal("missing completed job", body)
		}

		if status.State == "failed" {
			t.Fatal("replacement job failed after cancellation", body)
		}

		if status.State == "completed" {
			if status.Output == nil || !status.Output.Truncated || len(status.Output.Result) != 128 {
				t.Fatal("incorrect process byte bound")
			}

			break
		}

		time.Sleep(10 * time.Millisecond)
	}

	cmd.Args["text"] = "wait"
	f.invoke(cmd, 202)
	stop()
	f.start()
	f.request(f.alice, "GET", path, "", "", 404)
}

func (f *actionFixture) publishFlow() {
	f.config.Sessions.Flows = &HostedFlowPolicy{MaxBytes: 32768, MaxSteps: 8, MaxRuns: 8, Definitions: map[string]HostedFlow{
		"edit": {Version: 1, Users: []string{"alice"}, Inputs: map[string]string{"change": "string"}, Steps: []HostedStep{
			{Name: "publish", Type: "tool", Tool: "publish", DependsOn: []string{"update"}, Args: map[string]string{"tree": "$update.result", "file": "source"}},
			{Name: "snapshot", Type: "tool", Tool: "open"},
			{Name: "update", Type: "tool", Tool: "write", DependsOn: []string{"snapshot"}, Args: map[string]string{"tree": "$snapshot.result", "file": "source", "text": "$input.change"}},
		}},
	}}
}

func (f *actionFixture) createRun(input string) (string, string) {
	f.t.Helper()
	_, h := f.request(f.alice, "POST", "/v1/flows/runs", input, "", 201)
	return h.Get("Location"), h.Get("ETag")
}

func (f *actionFixture) runTag(path string) string {
	f.t.Helper()
	_, h := f.request(f.alice, "GET", path, "", "", 200)
	return h.Get("ETag")
}

func TestHostedFlowPublication(t *testing.T) {
	f := newActionFixture(t)
	f.publishFlow()
	for _, ext := range []string{".yaml", ".json", ".explicit.yaml", ".explicit.json"} {
		f.config.ExplicitDefaults = strings.Contains(ext, "explicit")
		path := filepath.Join(t.TempDir(), "profile"+ext)
		if err := f.config.Save(path); err != nil {
			t.Fatal(err)
		}

		loaded, err := Load(path)
		if err != nil || !reflect.DeepEqual(loaded.Sessions.Flows, f.config.Sessions.Flows) || !reflect.DeepEqual(loaded.ManagedTools, f.config.ManagedTools) {
			t.Fatal("lost action settings", err)
		}
	}

	stop := f.start()
	bob := f.issue("bob", "other", false)
	req := f.request
	req(f.alice, "POST", "/v1/flows/runs", `{"name":"edit","inputs":{"change":"new"},"dry_run":true}`, "", 200)
	body, _ := req(f.alice, "GET", "/v1/flows/runs", "", "", 200)
	if !strings.Contains(body, `"data":[]`) {
		t.Fatal("dry run created history")
	}

	for _, change := range []string{"new", "fail", "last"} {
		path, tag := f.createRun(`{"name":"edit","inputs":{"change":"` + change + `"}}`)
		review := "/v1/flows/reviews/" + strings.TrimPrefix(path, "/v1/flows/runs/")
		body, _ := req(f.alice, "POST", path+"/resume", "", tag, 200)
		if !strings.Contains(body, `"state":"review"`) {
			t.Fatal("did not pause", body)
		}

		req(bob, "GET", review, "", "", 404)
		decide := func(allow bool) {
			t.Helper()
			body, h := req(f.reviewer, "GET", review, "", "", 200)
			if !strings.Contains(body, "old text") || !strings.Contains(body, change) || strings.Contains(body, `"inputs"`) {
				t.Fatal("wrong change preview", body)
			}

			req(f.reviewer, "POST", review, string(planJSON(map[string]bool{"approve": allow})), h.Get("ETag"), 200)
		}
		f.expect("old text")
		if change == "last" {
			decide(false)
			req(f.alice, "POST", path+"/resume", "", f.runTag(path), 409)
			continue
		}

		decide(true)
		if change == "new" {
			stop()
			stop = f.start()
			req(f.alice, "POST", path+"/resume", "", f.runTag(path), 409)
			decide(true)
			tag = f.runTag(path)
			f.write("concurrent")
			req(f.alice, "POST", path+"/resume", "", tag, 409)
			f.expect("concurrent")
			f.write("old text")
			req(f.alice, "POST", path+"/resume", "", tag, 200)
			req(f.alice, "POST", path+"/resume", "", tag, 412)
			f.expect("new")
			f.write("old text")
		} else {
			req(f.alice, "POST", path+"/resume", "", f.runTag(path), 502)
			f.expect("old text")
		}
	}
}

func TestHostedFlowExpirationAndRecovery(t *testing.T) {
	f := newActionFixture(t)
	f.publishFlow()
	def := f.config.Sessions.Flows.Definitions["edit"]
	def.Steps[0].TTL = units.Duration(time.Nanosecond)
	stop := f.start()
	path, tag := f.createRun(`{"name":"edit","inputs":{"change":"review"}}`)
	f.request(f.alice, "POST", path+"/resume", "", tag, 200)
	body, h := f.request(f.alice, "GET", path, "", "", 200)
	if !strings.Contains(body, `"state":"expired"`) {
		t.Fatal("expired gate remained live", body)
	}

	f.request(f.alice, "POST", path+"/resume", "", h.Get("ETag"), 409)
	f.expect("old text")
	path, _ = f.createRun(`{"name":"edit","inputs":{"change":"after-crash"}}`)
	stop()
	id := strings.TrimPrefix(path, "/v1/flows/runs/")
	err := f.config.Sessions.access(f.options.Assistant, func(index sessionIndex, now time.Time) (bool, error) {
		index.Flows[id].touch(flowBusy)
		return true, nil
	})
	if err != nil {
		t.Fatal(err)
	}

	f.start()
	body, h = f.request(f.alice, "GET", path, "", "", 200)
	if !strings.Contains(body, `"state":"interrupted"`) {
		t.Fatal("uncertain step was not interrupted")
	}

	f.request(f.alice, "POST", path+"/resume", "", h.Get("ETag"), 409)
	f.expect("old text")
}

func TestHostedFlowQuestionsAndModel(t *testing.T) {
	f := newActionFixture(t)
	f.config.Prompts.HostedFlow = "Fixture {prompt} with {data} expecting {outputs}"
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		data, _ := io.ReadAll(req.Body)
		if req.URL.Path == "/classify/"+ChatAPI {
			io.WriteString(out, `{"choices":[{"message":{"content":"{\"workload\":\"simple\"}"}}]}`)
			return
		}

		calls.Add(1)
		if !strings.Contains(string(data), `Fixture Check with {\"value\":`) || !strings.Contains(string(data), `expecting {\"ok\":\"boolean\"}`) {
			t.Error("flow prompt lost its arguments or output contract")
		}

		answer := `{"ok":true}`
		if strings.Contains(string(data), "invalid-shape") {
			answer = `{"ok":"yes"}`
		}

		io.WriteString(out, `{"choices":[{"finish_reason":"stop","message":{"content":`+string(planJSON(answer))+`}}]}`)
	}))
	t.Cleanup(server.Close)
	f.config.Classification = workloadOnlyConfig().Classification
	f.config.Model("classifier").BaseURL = server.URL + "/classify"
	f.config.Model(DefaultName).BaseURL = server.URL
	def := HostedFlow{Version: 1, Users: []string{"alice"}, Inputs: map[string]string{"items": "strings"}, Steps: []HostedStep{
		{Name: "ask", Type: "question", Responder: "responder", Prompt: "Proceed?", Outputs: map[string]string{"go": "boolean"}},
		{Name: "check", Type: "model", Prompt: "Check", DependsOn: []string{"ask"}, ForEach: "$input.items", MaxItems: 2, Args: map[string]string{"value": "$item"},
			When: &stepCondition{Ref: "$ask.go", Equals: "true"}, Outputs: map[string]string{"ok": "boolean"}},
	}}
	f.config.Sessions.Flows = &HostedFlowPolicy{MaxBytes: 32768, MaxSteps: 3, MaxRuns: 6, Definitions: map[string]HostedFlow{"test": def}}
	f.start()
	req := f.request
	req(f.alice, "POST", "/v1/flows/runs", `{"name":"test","inputs":{"items":["first"]}}`, "", 403)
	req(f.alice, "POST", "/v1/flows/runs", `{"name":"test","inputs":{"items":[null]},"allow_routing":true}`, "", 400)
	for _, test := range []struct {
		items, answer string
		status, count int
	}{
		{`["a","b"]`, "true", 200, 2}, {`["c"]`, "false", 200, 2}, {`["invalid-shape"]`, "true", 502, 3}, {`["a","b","c"]`, "true", 400, 3},
	} {
		path, tag := f.createRun(`{"name":"test","inputs":{"items":` + test.items + `},"allow_routing":true}`)
		req(f.alice, "POST", path+"/resume", "", tag, 200)
		question := "/v1/flows/questions/" + strings.TrimPrefix(path, "/v1/flows/runs/")
		_, h := req(f.responder, "GET", question, "", "", 200)
		req(f.responder, "POST", question, `{"go":"yes"}`, h.Get("ETag"), 400)
		req(f.responder, "POST", question, `{"go":`+test.answer+`}`, h.Get("ETag"), 200)
		body, _ := req(f.alice, "POST", path+"/resume", "", f.runTag(path), test.status)
		if int(calls.Load()) != test.count || test.status == 200 && !strings.Contains(body, `"state":"completed"`) {
			t.Fatal("unexpected model calls or gate state", calls.Load(), body)
		}
	}
}
