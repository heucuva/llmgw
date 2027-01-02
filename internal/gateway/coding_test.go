package gateway

import (
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/heucuva/llmgw/extension"
	"github.com/heucuva/llmgw/internal/units"
)

type codingFixture struct {
	*memoryFixture
	p *CodingPolicy
}

func newCodingFixture(t *testing.T) *codingFixture {
	t.Helper()
	t.Setenv("LLMGW_CODING_PRIVATE", "not inherited")
	path := filepath.Join(t.TempDir(), "harness.exe")
	if data, err := exec.CommandContext(t.Context(), "go", "build", "-o", path, `./testdata/coding_fixture.go`).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, data)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	p := &CodingPolicy{MaxSessions: 32, MaxConcurrent: 4, MaxBytes: 65536, Timeout: units.Duration(10 * time.Second), IdleTTL: units.Duration(time.Minute),
		Runtimes: make(map[string]CodingRuntime), Inbound: map[string]CodingTarget{"alice": {Runtime: "acp", Workspace: "project"}}}
	f := &codingFixture{memoryFixture: newMemoryFixture(t), p: p}
	f.config.Sessions.Coding = p
	for _, user := range []string{"alice", "bob"} {
		f.config.ListenerAccess.Users[user] = append(f.config.ListenerAccess.Users[user], scopeCodingRead, scopeCodingRun, scopeCodingApprove, scopeCodingImport, scopeCodingDelegate, scopeCodingA2A)
	}
	for _, name := range []string{"acp", "warm", "codex", "claude", "paid", "console", "bob"} {
		user, adapter := "alice", name
		switch name {
		case "warm":
			adapter = "acp"
		case "paid":
			adapter = "codex"
		case "console":
			adapter = "claude"
		case "bob":
			user, adapter = "bob", "acp"
		}
		home, cwd := t.TempDir(), t.TempDir()
		r := CodingRuntime{Adapter: adapter, User: user, Executable: path, SHA256: extension.Digest(data), Args: []string{name, home, cwd}, Home: home,
			Workspaces: map[string]string{"project": cwd}, Permissions: []string{"read"}}
		if name == "acp" {
			r.Peers = []string{"codex"}
		}
		p.Runtimes[name] = r
	}
	return f
}

func (f *codingFixture) op(action string, in CodingRequest, want int) CodingView {
	f.t.Helper()
	data, _ := f.request(f.alice, "POST", "/v1/coding/"+action, string(planJSON(in)), "", want)
	var result CodingView
	if strings.Contains(data, "native-secret") || want == 200 && json.Unmarshal([]byte(data), &result) != nil {
		f.t.Fatal("invalid coding response or native ID leak")
	}
	return result
}

func (f *codingFixture) startSession(name string) string {
	f.t.Helper()
	v := f.op("new", CodingRequest{CodingTarget: CodingTarget{Runtime: name, Workspace: "project"}}, 200)
	if v.ID == "" || v.Billing != "cli-managed" {
		f.t.Fatal("missing local session or billing attribution")
	}
	return v.ID
}

func (f *codingFixture) send(id, prompt string) string {
	f.t.Helper()
	v := f.op("send", CodingRequest{ID: id, MessageID: rand.Text(), Prompt: prompt}, 200)
	return v.Tasks[len(v.Tasks)-1].ID
}

func (f *codingFixture) wait(id, state string) CodingView {
	f.t.Helper()
	for deadline := time.Now().Add(6 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		v := f.op("get", CodingRequest{ID: id}, 200)
		task := v.Tasks[len(v.Tasks)-1]
		if task.State == state || state == "permission" && v.Permission != nil || state == "progress" && v.Progress != "" {
			return v
		}
		if task.State != codingRunning {
			f.t.Fatalf("unexpected coding state %s (wanted %s)", task.State, state)
		}
	}
	f.t.Fatalf("no coding state %s", state)
	return CodingView{}
}

func TestCodingLifecycle(t *testing.T) {
	f := newCodingFixture(t)
	stop := f.start()
	id := f.startSession("acp")
	f.request(f.bob, "POST", "/v1/coding/get", string(planJSON(CodingRequest{ID: id})), "", 404)
	f.op("new", CodingRequest{CodingTarget: CodingTarget{Runtime: "bob", Workspace: "project"}}, 403)
	task := f.send(id, "permission")
	v := f.wait(id, "permission")
	f.op("decide", CodingRequest{ID: id, Task: task, Review: "stale", Approved: true}, 412)
	f.op("steer", CodingRequest{ID: id, Task: task, Prompt: "no"}, 422)
	decision := CodingRequest{ID: id, Task: task, Review: v.Permission.Review, Approved: true}
	f.op("decide", decision, 200)
	result := f.wait(id, codingCompleted)
	if result.Tasks[0].Answer != "allowed" || result.Tasks[0].Usage.Input == nil || *result.Tasks[0].Usage.Input != 4 {
		t.Fatal("permission or usage missing")
	}
	f.op("decide", decision, 409)
	f.send(id, "permanent")
	if got := f.wait(id, codingCompleted).Tasks[1].Answer; got != "denied" {
		t.Fatal("permanent permission not denied")
	}
	f.send(id, "exit")
	f.wait(id, codingInterrupted)
	warm := f.startSession("warm")
	f.send(warm, "one")
	f.wait(warm, codingCompleted)
	f.send(warm, "two")
	if got := f.wait(warm, codingCompleted).Tasks[1].Answer; got != "resumed: two" {
		t.Fatal("non-resumable runtime was restarted")
	}
	stop()
	f.start()
	if !f.op("get", CodingRequest{ID: warm}, 200).Unavailable {
		t.Fatal("lost warm session was not marked unavailable")
	}
	f.op("send", CodingRequest{ID: warm, Prompt: "retry", MessageID: "retry"}, 409)
	f.send(id, "again")
	if got := f.wait(id, codingCompleted).Tasks[3].Answer; got != "resumed: again" {
		t.Fatal("explicit resume after process exit failed")
	}
	f.send(id, "proposal")
	v = f.wait(id, codingCompleted)
	if v.Proposal == nil || v.Proposal.Prompt != "check" {
		t.Fatal("missing reviewed proposal")
	}
	delegation := CodingRequest{ID: id, CodingTarget: v.Proposal.CodingTarget, MessageID: "child", Review: v.Proposal.Review, Prompt: "changed", Approved: true, Thread: "discussion"}
	f.op("delegate", delegation, 412)
	delegation.Prompt = "check"
	child := f.op("delegate", delegation, 200)
	if child.Parent != id || child.ID == id || f.wait(child.ID, codingCompleted).Tasks[0].Answer != "codex result" {
		t.Fatal("delegation was not bound to a distinct session")
	}
	if f.op("get", CodingRequest{Thread: "discussion"}, 200).ID != child.ID || f.op("delegate", delegation, 200).ID != child.ID {
		t.Fatal("thread binding or idempotency failed")
	}
	delegation.MessageID = "replay"
	f.op("delegate", delegation, 412)
	delivery := CodingRequest{ID: child.ID, Task: child.Tasks[0].ID, MessageID: "reply", Prompt: "altered", Approved: true}
	f.op("deliver", delivery, 412)
	delivery.Prompt = "codex result"
	f.op("deliver", delivery, 200)
	parent := f.wait(id, codingCompleted)
	delivered := parent.Tasks[len(parent.Tasks)-1]
	if delivered.From != child.ID || delivered.Prompt != delivery.Prompt || delivered.SourceTask != delivery.Task {
		t.Fatal("incorrect delivery provenance")
	}
	delivery.MessageID = "duplicate"
	if len(f.op("deliver", delivery, 200).Tasks) != len(parent.Tasks) {
		t.Fatal("duplicate delivery")
	}
	if f.drain() != "" {
		t.Fatal("harness reached the inference pool")
	}
}

func TestCodingDirectAdapters(t *testing.T) {
	f := newCodingFixture(t)
	f.start()
	id := f.startSession("codex")
	task := f.send(id, "steer")
	f.wait(id, "progress")
	f.op("steer", CodingRequest{ID: id, Task: task, Prompt: "adjust"}, 200)
	got := f.wait(id, codingCompleted).Tasks[0]
	if got.Answer != "steered" || len(got.Steering) != 1 || got.Steering[0] != "adjust" {
		t.Fatal("steering missing")
	}
	id = f.startSession("claude")
	for i, want := range []string{"claude new", "claude resumed"} {
		f.send(id, "prompt")
		answer := f.wait(id, codingCompleted).Tasks[i]
		if answer.Answer != want || answer.Usage.USD == nil || *answer.Usage.USD != 0.03 {
			t.Fatal("Claude identity or cost lost")
		}
	}
	for _, name := range []string{"paid", "console"} {
		id = f.startSession(name)
		f.send(id, "no fallback")
		f.wait(id, codingFailed)
		if _, err := os.Stat(filepath.Join(f.p.Runtimes[name].Home, "unexpected-start")); !os.IsNotExist(err) {
			t.Fatalf("%s started a session despite an ineligible account", name)
		}
	}

	if f.drain() != "" {
		t.Fatal("switched to paid inference")
	}
}

func TestCodingIdleAndDrain(t *testing.T) {
	f := newCodingFixture(t)
	f.p.IdleTTL = units.Duration(150 * time.Millisecond)
	stop := f.start()
	warm := f.startSession("warm")
	f.send(warm, "once")
	f.wait(warm, codingCompleted)
	for deadline := time.Now().Add(3 * time.Second); !f.op("get", CodingRequest{ID: warm}, 200).Unavailable; {
		if time.Now().After(deadline) {
			t.Fatal("idle process not released")
		}
		time.Sleep(10 * time.Millisecond)
	}
	f.op("send", CodingRequest{ID: warm, Prompt: "do not restart", MessageID: "lost"}, 410)

	id := f.startSession("acp")
	f.send(id, "wait")
	f.wait(id, "progress")
	stop()
	f.start()
	v := f.wait(id, codingInterrupted)
	if len(v.Tasks) != 1 || v.Progress != "" {
		t.Fatal("interrupted turn was replayed or partial output persisted")
	}
	f.send(id, "explicit resume")
	if f.wait(id, codingCompleted).Tasks[1].Answer != "resumed: explicit resume" {
		t.Fatal("lost native binding on drain")
	}
}

func TestCodingCatalog(t *testing.T) {
	f := newCodingFixture(t)
	r := f.p.Runtimes["claude"]
	dir := filepath.Join(r.Home, ".claude", "projects", "fixture")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	id := claudeSessionID()
	row := map[string]any{"sessionId": id, "cwd": r.Workspaces["project"], "type": "assistant", "message": map[string]string{"content": "snapshot"}}
	if err := os.WriteFile(filepath.Join(dir, id+".jsonl"), planJSON(row), 0600); err != nil {
		t.Fatal(err)
	}
	f.start()
	for _, name := range []string{"acp", "codex", "claude"} {
		in := CodingRequest{CodingTarget: CodingTarget{Runtime: name, Workspace: "project"}}
		data, _ := f.request(f.alice, "POST", "/v1/coding/catalog", string(planJSON(in)), "", 200)
		var catalog struct{ Sessions []codingCandidate }
		if json.Unmarshal([]byte(data), &catalog) != nil || len(catalog.Sessions) != 1 || strings.Contains(data, "native-secret") || strings.Contains(data, id) || strings.Contains(data, "not visible") {
			t.Fatalf("invalid %s catalog: %s", name, data)
		}
		in.Review = "unknown"
		f.op("attach", in, 412)
		in.Review = catalog.Sessions[0].Review
		v := f.op("import", in, 200)
		if !v.ReadOnly || len(v.Snapshot) != 1 || v.Snapshot[0].Text != "snapshot" {
			t.Fatalf("invalid %s snapshot", name)
		}
		f.op("send", CodingRequest{ID: v.ID, Prompt: "read-only", MessageID: "read-only"}, 409)
		attached := f.op("attach", in, 200)
		f.op("attach", in, 409)
		f.send(attached.ID, "hello")
		f.wait(attached.ID, codingCompleted)
	}
}

func TestCodingRetainedBinding(t *testing.T) {
	f := newCodingFixture(t)
	f.p.MaxSessions = 1
	stop := f.start()
	selection := CodingRequest{CodingTarget: CodingTarget{Runtime: "acp", Workspace: "project"}}
	catalog := func() []codingCandidate {
		data, _ := f.request(f.alice, "POST", "/v1/coding/catalog", string(planJSON(selection)), "", 200)
		var result struct{ Sessions []codingCandidate }
		if err := json.Unmarshal([]byte(data), &result); err != nil {
			t.Fatal(err)
		}

		return result.Sessions
	}

	items := catalog()
	if len(items) != 1 {
		t.Fatal("expected one native session")
	}

	selection.Review = items[0].Review
	session := CodingRequest{ID: f.op("attach", selection, 200).ID}
	stop()

	original := f.p.Runtimes["acp"]
	changed := original
	changed.Permissions = nil
	f.p.Runtimes["acp"] = changed
	stop = f.start()
	f.op("get", session, 404)
	f.op("forget", session, 404)
	f.op("new", CodingRequest{CodingTarget: selection.CodingTarget}, 429)
	if len(catalog()) != 0 {
		t.Fatal("retained binding exposed through native catalog")
	}
	stop()

	f.p.Runtimes["acp"] = original
	f.start()
	f.op("get", session, 200)
	f.op("forget", session, 200)
	f.startSession("acp")
}

func TestCodingA2A(t *testing.T) {
	f := newCodingFixture(t)
	var calls, canceled atomic.Int32
	peer := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Authorization") != "Bearer fixture" || req.Header.Get("A2A-Version") != "1.0" {
			t.Error("incorrect hosted authorization or protocol")
		}
		out.Header().Set("Content-Type", "application/json")
		switch req.URL.Path {
		case "/message:send":
			n := calls.Add(1)
			var send a2aSend
			if json.NewDecoder(req.Body).Decode(&send) != nil || n > 1 && send.Message.Context != "native-secret-context" {
				t.Error("invalid continuation")
			}
			io.WriteString(out, `{"task":{"id":"remote","contextId":"native-secret-context","status":{"state":"TASK_STATE_WORKING","message":{"parts":[{"text":"working"}]}}}}`)
		case "/tasks/remote":
			if calls.Load() > 1 {
				io.WriteString(out, `{"id":"remote","contextId":"native-secret-context","status":{"state":"TASK_STATE_WORKING"}}`)
				return
			}

			io.WriteString(out, `{"id":"remote","contextId":"native-secret-context","status":{"state":"TASK_STATE_COMPLETED"},"artifacts":[{"artifactId":"one","parts":[{"text":"hosted"}]}]}`)
		case "/tasks/remote:cancel":
			if canceled.Add(1) > 1 {
				io.WriteString(out, `{"id":"other","contextId":"native-secret-context","status":{"state":"TASK_STATE_CANCELED"}}`)
				return
			}

			io.WriteString(out, `{"id":"remote","contextId":"native-secret-context","status":{"state":"TASK_STATE_CANCELED"}}`)
		default:
			t.Error("unexpected A2A endpoint")
		}
	}))
	defer peer.Close()
	t.Setenv("LLMGW_TEST_HOSTED", "fixture")
	f.p.Runtimes["hosted"] = CodingRuntime{Adapter: "a2a", User: "alice", URL: peer.URL, BearerEnv: "LLMGW_TEST_HOSTED"}
	f.start()
	id := f.op("new", CodingRequest{CodingTarget: CodingTarget{Runtime: "hosted"}}, 200).ID
	f.send(id, "one")
	v := f.wait(id, codingCompleted)
	if v.Billing != "hosted-peer" || v.Tasks[0].Answer != "hosted" {
		t.Fatal("incorrect hosted task")
	}
	task := f.send(id, "two")
	f.wait(id, "progress")
	f.op("cancel", CodingRequest{ID: id, Task: task}, 200)
	f.wait(id, codingCanceled)
	if canceled.Load() != 1 {
		t.Fatal("remote cancellation not confirmed")
	}

	task = f.send(id, "three")
	f.wait(id, "progress")
	f.op("cancel", CodingRequest{ID: id, Task: task}, 200)
	v = f.wait(id, codingInterrupted)
	if len(v.Tasks) != 3 || calls.Load() != 3 || canceled.Load() != 2 {
		t.Fatal("ambiguous cancellation caused a replay or missing cancellation attempt")
	}

	card, _ := f.request(f.alice, "GET", "/.well-known/agent-card.json", "", "", 200)
	if !strings.Contains(card, "HTTP+JSON") || !strings.Contains(card, f.server.URL+"/a2a") {
		t.Fatal("missing usable card")
	}
	f.request(f.bob, "GET", "/.well-known/agent-card.json", "", "", 403)
	const body = `{"message":{"messageId":"test","role":"ROLE_USER","parts":[{"text":"permission"}]}}`
	data, _ := f.request(f.alice, "POST", "/a2a/message:send", body, "", 200)
	var response struct{ Task a2aTask }
	if json.Unmarshal([]byte(data), &response) != nil || response.Task.Status.State != "TASK_STATE_COMPLETED" || !strings.Contains(data, "denied") {
		t.Fatalf("inbound task did not deny permission: %s", data)
	}
	f.op("get", CodingRequest{ID: response.Task.Context}, 404)
	f.op("forget", CodingRequest{ID: response.Task.Context}, 404)
	again, _ := f.request(f.alice, "POST", "/a2a/message:send", body, "", 200)
	if again != data {
		t.Fatal("retried inbound message created duplicate work")
	}
	waiting := `{"message":{"messageId":"next","contextId":"` + response.Task.Context + `","role":"ROLE_USER","parts":[{"text":"wait"}]},"configuration":{"returnImmediately":true}}`
	data, _ = f.request(f.alice, "POST", "/a2a/message:send", waiting, "", 200)
	if json.Unmarshal([]byte(data), &response) != nil || response.Task.Status.State != "TASK_STATE_WORKING" {
		t.Fatal("expected asynchronous task")
	}
	path := "/a2a/tasks/" + response.Task.ID
	f.request(f.alice, "GET", path, "", "", 200)
	data, _ = f.request(f.alice, "POST", path+":cancel", "{}", "", 200)
	if !strings.Contains(data, "TASK_STATE_CANCELED") {
		t.Fatal("local task not canceled")
	}
	data, _ = f.request(f.alice, "GET", "/a2a/tasks?pageSize=1&includeArtifacts=true", "", "", 200)
	if !strings.Contains(data, `"totalSize":2`) || !strings.Contains(data, `"nextPageToken":"1"`) {
		t.Fatal("invalid task list")
	}
}
