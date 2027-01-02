package gateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/heucuva/llmgw/internal/units"
)

func createConversation(t *testing.T, f *memoryFixture, body string) (string, string) {
	t.Helper()
	data, headers := f.request(f.alice, "POST", "/v1/sessions", body, "", 201)
	var chat conversation
	if json.Unmarshal([]byte(data), &chat) != nil || chat.ID == "" {
		t.Fatal("expected session ID")
	}

	return "/v1/sessions/" + chat.ID, headers.Get("ETag")
}

func TestSessionIncognito(t *testing.T) {
	f := newMemoryFixture(t)
	f.config.ListenerAccess.Users["alice"] = append(f.config.ListenerAccess.Users["alice"], scopeIncognito, scopeSessionTransfer)
	p := &IncognitoPolicy{Model: DefaultName, TTL: units.Duration(time.Minute), MaxSessions: 2, MaxTurns: 2, MaxBytes: 4096}
	f.config.Sessions.Incognito = p
	model := f.config.Model(DefaultName)
	local := model.BaseURL
	for _, wrong := range []string{"https://example.invalid", "http://localhost:8888"} {
		model.BaseURL = wrong
		if f.config.Validate() == nil {
			t.Fatal("accepted nonnumeric or remote private model")
		}
	}

	model.BaseURL = local
	sibling := f.issue("alice", "phone", false)
	stop := f.start()
	req := f.request
	const root = "/v1/incognito"
	req(f.alice, "POST", root, "", "", 403, "Origin")
	_, created := req(f.alice, "POST", root, "", "", 201)
	base, tag := created.Get("Location"), created.Get("ETag")
	req(sibling, "GET", base, "", "", 404)
	const marker = "private-canary-42"
	const first = `{"id":"first","user":"` + marker + `"}`
	_, reply := req(f.alice, "POST", base+"/turns", first, tag, 200)
	req(f.alice, "POST", base+"/turns", first, tag, 200)
	req(f.alice, "POST", base+"/turns", `{"id":"second","user":"more"}`, reply.Get("ETag"), 200)
	if payloads := f.drain(); strings.Count(payloads, marker) != 2 || strings.Count(payloads, `"store":false`) != 2 || strings.Count(payloads, "\n") != 1 {
		t.Fatal("incognito input was replayed, classified or lost")
	}

	req(f.alice, "POST", base+"/turns", `{"id":"third","user":"more"}`, "", 412)
	req(f.alice, "POST", base+"/turns", `{"id":"fourth","user":"tools","tools":[]}`, "", 400)
	private := "/v1/sessions/" + strings.TrimPrefix(base, root+"/")
	req(f.alice, "POST", private+"/export", "", tag, 404)
	body, _ := req(f.alice, "POST", "/v1/sessions/search", `{"query":"`+marker+`"}`, "", 200)
	if !strings.Contains(body, `"data":[]`) {
		t.Fatal("incognito session found by durable search")
	}

	if err := f.options.Assistant.State(int64(f.config.Sessions.QuotaBytes), false, func(data []byte) ([]byte, error) {
		if bytes.Contains(data, []byte(marker)) || bytes.Contains(data, []byte(strings.TrimPrefix(base, root+"/"))) {
			t.Fatal("incognito data persisted")
		}

		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}

	f.alice = f.issue("alice", "desktop", true)
	req(f.alice, "GET", base, "", "", 404)
	_, created = req(f.alice, "POST", root, "", "", 201)
	stop()
	p.TTL = units.Duration(50 * time.Millisecond)
	f.start()
	req(f.alice, "GET", created.Get("Location"), "", "", 404)
	_, created = req(f.alice, "POST", root, "", "", 201)
	time.Sleep(70 * time.Millisecond)
	req(f.alice, "GET", created.Get("Location"), "", "", 404)
}

func TestSessionThread(t *testing.T) {
	f := newMemoryFixture(t)
	access := f.config.ListenerAccess
	access.Users["alice"] = append(access.Users["alice"], scopePair, scopeSessionLink)
	access.Users["bridge"] = []string{scopeBridge}
	access.Profiles = map[string]AccessProfile{"chat": {Scopes: AccessRule{Allow: []string{scopeChat}}}}
	access.Identity = identityFixture()
	sender := IdentitySender{Account: "ac", Channel: "local", Peer: "member"}
	access.Identity.Registrations = map[string]IdentityRegistration{
		"inbox": {Sender: sender, User: "alice", Bridge: "bridge", KeyName: "client", Profile: "chat"},
	}
	access.Identity.Bindings = []IdentityBinding{{Account: "ac", Peer: "member", Thread: "release", Agent: "lead"}}
	f.config.Sessions.AllowThreadLinks = true
	agent := AgentProfile{Users: []string{"alice"}, Instructions: "bounded text"}
	f.config.Agents = map[string]AgentProfile{"lead": agent}
	bridge := f.issue("bridge", "client", false)
	phone := f.issue("alice", "phone", false)
	stop := f.start()
	req := f.request
	const links = "/v1/identity/links/inbox"
	const resolve = "/v1/session-links/resolve"
	const thread = `{"registration":"inbox","thread":"release"}`
	base, tag := createConversation(t, f, `{"agent":"lead","agent_revision":"`+agent.revision()+`"}`)
	req(f.alice, "PUT", base+"/thread", thread, tag, 404)
	body, _ := req(f.alice, "POST", links+"/code", "", "", 200)
	var code struct{ Code string }
	if json.Unmarshal([]byte(body), &code) != nil {
		t.Fatal("missing pairing code")
	}

	req(bridge, "POST", links+"/redeem", string(planJSON(map[string]any{"sender": sender, "code": code.Code})), "", 200)
	_, linked := req(f.alice, "PUT", base+"/thread", thread, tag, 200)
	_, saved := req(f.alice, "POST", base+"/turns", `{"id":"one","user":"private-marker"}`, linked.Get("ETag"), 200)
	f.drain()
	req(bridge, "POST", resolve, thread, "", 403)
	req(bridge, "POST", links+"/ask", string(planJSON(bridgeQuestion{sender, "release", "question", true})), "", 200)
	if strings.Contains(f.drain(), "private-marker") {
		t.Fatal("paired question used private conversation")
	}

	req(phone, "POST", resolve, strings.Replace(thread, "release", "other", 1), "", 404)
	fork, etag := req(phone, "POST", base+"/fork", `{}`, saved.Get("ETag"), 201)
	var copy conversation
	if json.Unmarshal([]byte(fork), &copy) != nil {
		t.Fatal("invalid fork")
	}

	req(phone, "PUT", "/v1/sessions/"+copy.ID+"/thread", thread, etag.Get("ETag"), 409)
	stop()
	f.start()
	req(phone, "POST", resolve, thread, "", 404)
	req(phone, "POST", links+"/confirm", "", "", 200)
	body, _ = req(phone, "POST", resolve, thread, "", 200)
	if !strings.Contains(body, strings.TrimPrefix(base, "/v1/sessions/")) || strings.Contains(body, "private-marker") {
		t.Fatal("wrong binding or transcript disclosure")
	}

	f.issue("bridge", "client", true)
	req(phone, "POST", resolve, thread, "", 404)
	req(phone, "DELETE", links, "", "", 200)
	req(phone, "GET", base, "", "", 200)
}

func TestSessionToolHistory(t *testing.T) {
	f := newMemoryFixture(t)
	f.config.Sessions.ToolHistoryBytes = 2048
	f.config.ListenerAccess.Users["alice"] = append(f.config.ListenerAccess.Users["alice"], scopeSessionTools, scopeSessionTransfer)
	stop := f.start()
	req := f.request
	base, tag := createConversation(t, f, `{}`)
	const calls = `{"role":"assistant","tool_calls":[{"id":"id_a","type":"function","function":{"name":"lookup","arguments":"{}"}}]}`
	const result = `{"role":"tool","tool_call_id":"id_a","content":"secret-output"}`
	const start = `{"id":"one","user":"my question","allow_tool_routing":true,"tool_messages":[`
	const valid = start + calls + `,` + result + `]}`
	for _, bad := range []string{calls, result, calls + "," + result + "," + result, result + "," + calls,
		calls + "," + strings.Replace(result, "id_a", "missing", 1), strings.Replace(calls, "{}", "[]", 1) + "," + result} {
		req(f.alice, "POST", base+"/turns", start+bad+`]}`, tag, 400)
	}

	req(f.alice, "POST", base+"/turns", strings.Replace(valid, "true", "false", 1), tag, 403)
	req(f.alice, "POST", base+"/turns", valid, tag, 403, "Origin")
	if f.drain() != "" {
		t.Fatal("invalid tool data reached inference")
	}

	_, saved := req(f.alice, "POST", base+"/turns", valid, tag, 200)
	req(f.alice, "POST", base+"/turns", valid, tag, 200)
	req(f.alice, "POST", base+"/turns", strings.Replace(valid, "secret-output", "changed", 1), tag, 409)
	req(f.alice, "POST", base+"/turns", strings.Replace(valid, `"one"`, `"two"`, 1), saved.Get("ETag"), 409)
	if data := f.drain(); !strings.Contains(data, "secret-output") || !strings.Contains(data, `"tool_call_id":"id_a"`) {
		t.Fatal("client exchange missing from provider history")
	}

	stop()
	f.start()
	data, _ := req(f.alice, "GET", base+"/turns/one/tools", "", "", 200)
	if !strings.Contains(data, "secret-output") {
		t.Fatal("missing private tool history after restart")
	}

	data, _ = req(f.alice, "GET", base, "", "", 200)
	if strings.Contains(data, "secret-output") || strings.Contains(data, "lookup") {
		t.Fatal("private tool history in transcript")
	}

	archive, _ := req(f.alice, "POST", base+"/export", "", saved.Get("ETag"), 200)
	_, imported := req(f.alice, "POST", "/v1/sessions/import", archive, "", 201)
	body, _ := req(f.alice, "POST", base+"/fork", `{}`, saved.Get("ETag"), 201)
	var fork conversation
	if json.Unmarshal([]byte(body), &fork) != nil {
		t.Fatal("invalid fork")
	}

	req(f.alice, "GET", "/v1/sessions/"+fork.ID+"/turns/one/tools", "", "", 404)
	req(f.alice, "GET", imported.Get("Location")+"/turns/one/tools", "", "", 404)
	_, saved = req(f.alice, "POST", base+"/turns", `{"id":"two","user":"more"}`, saved.Get("ETag"), 200)
	if strings.Contains(f.drain(), "secret-output") {
		t.Fatal("tool history replayed without consent")
	}

	_, saved = req(f.alice, "POST", base+"/turns", `{"id":"three","user":"again","allow_tool_routing":true}`, saved.Get("ETag"), 200)
	if !strings.Contains(f.drain(), "secret-output") {
		t.Fatal("tool history not included with explicit consent")
	}

	_, compact := req(f.alice, "POST", base+"/compact", `{"capture":false}`, saved.Get("ETag"), 200)
	req(f.alice, "POST", base+"/turns", `{"id":"four","user":"next","allow_tool_routing":true}`, compact.Get("ETag"), 200)
	if payload := f.drain(); strings.Contains(payload, "secret-output") || strings.Contains(payload, "id_a") {
		t.Fatal("compaction split or retained an excluded group")
	}
}

type conversationFixture struct {
	*memoryFixture
	phone   string
	started chan string
	next    chan struct{}
}

func newConversationFixture(t *testing.T) *conversationFixture {
	t.Helper()
	f := &conversationFixture{memoryFixture: newMemoryFixture(t), started: make(chan string, 16), next: make(chan struct{}, 8)}
	f.phone = f.issue("alice", "phone", false)
	p := f.config.Sessions
	p.MaxDetached, p.MaxControlConnections, p.LiveReplayBytes = 2, 3, 10
	p.DetachedQueue = &DetachedQueuePolicy{MaxWaiting: 8, MaxPerOwner: 6, MaxFollowups: 4}
	f.config.ListenerAccess.Users["alice"] = append(f.config.ListenerAccess.Users["alice"], scopeSessionSteer, scopeSessionQueue, scopeSessionDetach, scopeSessionLive)
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		var body struct {
			Messages []planTurn `json:"messages"`
			Stream   bool       `json:"stream"`
		}
		if json.NewDecoder(req.Body).Decode(&body) != nil || len(body.Messages) == 0 {
			t.Error("invalid model payload")
			return
		}

		user := turnText(body.Messages[len(body.Messages)-1])
		f.started <- user
		wait := func() bool {
			select {
			case <-req.Context().Done():
				return false
			case <-f.next:
				return true
			case <-time.After(8 * time.Second):
				t.Error("model not released")
				return false
			}
		}
		if body.Stream {
			out.Header().Set("Content-Type", "text/event-stream")
			for _, part := range []string{"alpha", "bravo", "delta"} {
				io.WriteString(out, `data: {"choices":[{"index":0,"delta":{"content":"`+part+`"}}]}`+"\r\n\r\n")
				out.(http.Flusher).Flush()
				if !wait() {
					return
				}
			}

			io.WriteString(out, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			return
		}

		if user == "block" && !wait() {
			return
		}

		if user == "branch" && strings.Contains(string(planJSON(body.Messages)), "block") {
			t.Error("fork inherited uncommitted input")
		}

		io.WriteString(out, `{"choices":[{"finish_reason":"stop","message":{"content":"done"}}]}`)
	}))
	t.Cleanup(server.Close)
	f.config.Model(DefaultName).BaseURL = server.URL
	f.config.Model(DefaultName).Capacity = 2
	return f
}

func (f *conversationFixture) wantStart(t *testing.T, expected string) {
	t.Helper()
	select {
	case got := <-f.started:
		if got != expected {
			t.Fatalf("started %q, expected %q", got, expected)
		}
	case <-time.After(4 * time.Second):
		t.Fatalf("did not start %q", expected)
	}
}

func (f *conversationFixture) waitSession(t *testing.T, base, text string) (string, string) {
	t.Helper()
	var data string
	for until := time.Now().Add(4 * time.Second); time.Now().Before(until); {
		var header http.Header
		data, header = f.request(f.phone, "GET", base, "", "", 200)
		if strings.Contains(data, text) {
			return data, header.Get("ETag")
		}

		time.Sleep(10 * time.Millisecond)
	}

	t.Fatalf("missing %q in %s", text, data)
	return "", ""
}

func TestSessionFollowupModes(t *testing.T) {
	f := newConversationFixture(t)
	f.config.Sessions.Incognito = &IncognitoPolicy{Model: DefaultName, TTL: units.Duration(time.Minute), MaxSessions: 1, MaxTurns: 2, MaxBytes: 2048}
	f.config.Sessions.ToolHistoryBytes = 2048
	for _, ext := range []string{".json", ".yaml", ".explicit.json", ".explicit.yaml"} {
		path := filepath.Join(t.TempDir(), "config"+ext)
		f.config.ExplicitDefaults = strings.Contains(ext, "explicit")
		if err := f.config.Save(path); err != nil {
			t.Fatal(err)
		}

		got, err := Load(path)
		if err != nil || !reflect.DeepEqual(got.Sessions, f.config.Sessions) {
			t.Fatal("session controls lost on profile round trip", err)
		}
	}

	f.start()
	req := f.request
	base, tag := createConversation(t, f.memoryFixture, `{}`)
	const first = `{"id":"first","user":"block","detach":true}`
	req(f.alice, "POST", base+"/turns", first, tag, 202)
	f.wantStart(t, "block")
	req(f.phone, "POST", base+"/turns", first, tag, 409)
	req(f.phone, "POST", base+"/followups", `{"id":"tail","after":"first","mode":"queue","user":"later"}`, tag, 202)
	const steer = `{"id":"priority","after":"first","user":"focus"}`
	req(f.phone, "POST", base+"/followups", steer, tag, 202)
	req(f.phone, "POST", base+"/followups", steer, tag, 202)
	req(f.phone, "POST", base+"/followups", strings.Replace(steer, "focus", "different", 1), tag, 409)
	const fork = `{"id":"child","after":"first","mode":"fork","user":"branch"}`
	_, loc := req(f.phone, "POST", base+"/followups", fork, tag, 202)
	branch := strings.TrimSuffix(loc.Get("Location"), "/turns/child")
	if branch == base {
		t.Fatal("no branch created")
	}

	f.wantStart(t, "branch")
	f.waitSession(t, branch, `"id":"child"`)
	req(f.phone, "POST", base+"/followups", fork, tag, 202)
	f.next <- struct{}{}
	f.wantStart(t, "focus")
	f.wantStart(t, "later")
	body, tag := f.waitSession(t, base, `"id":"tail"`)
	if strings.Count(body, `"assistant":"done"`) != 3 || strings.Contains(body, "branch") {
		t.Fatal("turn ordering or duplicate fork")
	}

	req(f.alice, "POST", base+"/turns", `{"id":"second","user":"block","detach":true}`, tag, 202)
	f.wantStart(t, "block")
	req(f.phone, "POST", base+"/followups", `{"id":"urgent","after":"second","mode":"stop_and_send","user":"replace"}`, tag, 202)
	f.wantStart(t, "replace")
	body, _ = f.waitSession(t, base, `"id":"urgent"`)
	if strings.Contains(body, `"id":"second"`) {
		t.Fatal("interrupted turn committed")
	}
}

func TestSessionFollowupRecovery(t *testing.T) {
	f := newConversationFixture(t)
	stop := f.start()
	base, tag := createConversation(t, f.memoryFixture, `{}`)
	req := f.request
	req(f.alice, "POST", base+"/turns", `{"id":"first","user":"block","detach":true}`, tag, 202)
	f.wantStart(t, "block")
	req(f.phone, "POST", base+"/followups", `{"id":"second","after":"first","user":"paused"}`, tag, 202)
	req(f.phone, "DELETE", base+"/turns/first", "", "", 204)
	held, _ := f.waitSession(t, base+"/followups", `"held":true`)
	var list struct{ Data []struct{ Revision string } }
	if json.Unmarshal([]byte(held), &list) != nil || len(list.Data) != 1 {
		t.Fatal("missing held item")
	}

	old := list.Data[0].Revision
	stop()
	f.start()
	held, _ = req(f.phone, "GET", base+"/followups", "", "", 200)
	if json.Unmarshal([]byte(held), &list) != nil || len(list.Data) != 1 || list.Data[0].Revision == old {
		t.Fatal("stale review survived restart")
	}

	confirm := base + "/followups/second/confirm"
	req(f.phone, "POST", confirm, "", `"`+old+`"`, 412)
	req(f.phone, "POST", confirm, "", `"`+list.Data[0].Revision+`"`, 202)
	f.wantStart(t, "paused")
	f.waitSession(t, base, `"id":"second"`)
}

func TestSessionFollowupAuthority(t *testing.T) {
	f := newConversationFixture(t)
	f.start()
	base, tag := createConversation(t, f.memoryFixture, `{}`)
	req := f.request
	req(f.alice, "POST", base+"/turns", `{"id":"first","user":"block","detach":true}`, tag, 202)
	f.wantStart(t, "block")
	req(f.phone, "POST", base+"/followups", `{"id":"second","after":"first","user":"waiting"}`, tag, 202)
	req(f.alice, "GET", base+"/turns/second", "", "", 202)
	f.phone = f.issue("alice", "phone", true)
	f.next <- struct{}{}
	data, _ := f.waitSession(t, base+"/followups", `"held":true`)
	var list struct{ Data []struct{ Revision string } }
	if json.Unmarshal([]byte(data), &list) != nil || len(list.Data) != 1 {
		t.Fatal("expected one held turn")
	}

	req(f.phone, "DELETE", base+"/followups/second", "", `"stale"`, 412)
	req(f.phone, "DELETE", base+"/followups/second", "", `"`+list.Data[0].Revision+`"`, 204)
	req(f.alice, "GET", base+"/turns/second", "", "", 404)
	if len(f.started) != 0 {
		t.Fatal("follow-up started under a rotated key")
	}
}

func TestSessionContinuationExpiry(t *testing.T) {
	config, options, key, calls := openAISessionFixture(t)
	handler, err := NewWithOptions(config, options)
	if err != nil {
		t.Fatal(err)
	}

	defer handler.Close()
	created := sessionCall(handler, key, "POST", "", `{}`, "")
	var chat conversation
	if json.Unmarshal(created.Body.Bytes(), &chat) != nil || chat.ID == "" {
		t.Fatal("missing session")
	}

	send := func(body string, status int) string {
		t.Helper()
		r := httptest.NewRequest("POST", "/v1/"+ResponsesAPI, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+key)
		r.Header.Set(sessionHeader, chat.ID)
		r.Header.Set("If-Match", created.Header().Get("ETag"))
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("expected %d, got %d", status, w.Code)
		}

		return w.Body.String()
	}
	response := send(`{"model":"llmgw","input":"first-question","store":true}`, 200)
	var result struct{ ID string }
	if json.Unmarshal([]byte(response), &result) != nil || result.ID == "" {
		t.Fatal("missing continuation ID")
	}

	if err := config.Sessions.access(options.Assistant, func(index sessionIndex, now time.Time) (bool, error) {
		c := &index.Sessions[chat.ID].Conversation
		c.Created, c.Updated, c.Expires = now.Add(-2*time.Hour), now.Add(-2*time.Hour), now.Add(-time.Hour)
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}

	send(`{"model":"llmgw","input":"next","previous_response_id":"`+result.ID+`"}`, 404)
	if calls.Load() != 1 {
		t.Fatal("expired continuation reached inference")
	}
}

func TestSessionLiveReconnect(t *testing.T) {
	f := newConversationFixture(t)
	f.start()
	base, tag := createConversation(t, f.memoryFixture, `{}`)
	req := f.request
	req(f.alice, "POST", base+"/turns", `{"id":"first","user":"stream","detach":true,"live":true}`, tag, 202)
	f.wantStart(t, "stream")
	path := base + "/turns/first/live"
	req(f.phone, "GET", path, "", "", 404)
	req(f.alice, "GET", path, "", "", 410, "Last-Event-ID")
	attach := func(cursor string, status int) *http.Response {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		t.Cleanup(cancel)
		r, _ := http.NewRequestWithContext(ctx, "GET", f.server.URL+path, nil)
		r.Header.Set("Authorization", "Bearer "+f.alice)
		if cursor != "" {
			r.Header.Set("Last-Event-ID", cursor)
		}

		res, err := f.server.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}

		t.Cleanup(func() { res.Body.Close() })
		if res.StatusCode != status {
			t.Fatalf("expected %d, got %d", status, res.StatusCode)
		}

		return res
	}
	delta := func(reader *bufio.Scanner, text string) string {
		t.Helper()
		var cursor string
		for reader.Scan() {
			if id, ok := strings.CutPrefix(reader.Text(), "id: "); ok {
				cursor = id
			}

			if strings.HasPrefix(reader.Text(), "data: ") {
				if cursor == "" || reader.Text() != `data: {"text":"`+text+`"}` {
					t.Fatal("unexpected live frame", reader.Text())
				}

				return cursor
			}
		}

		t.Fatal("missing delta", text, reader.Err())
		return ""
	}
	res := attach("", 200)
	cursor := delta(bufio.NewScanner(res.Body), "alpha")
	res.Body.Close()
	f.next <- struct{}{}
	res = attach(cursor, 200)
	stream := bufio.NewScanner(res.Body)
	delta(stream, "bravo")
	f.next <- struct{}{}
	delta(stream, "delta")
	gap := attach("", 200)
	scanner := bufio.NewScanner(gap.Body)
	if !scanner.Scan() || scanner.Text() != "event: gap" {
		t.Fatal("missing bounded replay gap")
	}

	gap.Body.Close()
	if err := f.options.Assistant.State(int64(f.config.Sessions.QuotaBytes), false, func(data []byte) ([]byte, error) {
		if bytes.Contains(data, []byte("alpha")) {
			t.Fatal("partial answer persisted")
		}

		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}

	f.next <- struct{}{}
	var end bool
	for stream.Scan() {
		end = end || stream.Text() == "event: end"
	}

	if !end || stream.Err() != nil {
		t.Fatal("missing terminal event", stream.Err())
	}

	f.waitSession(t, base, "alphabravodelta")
}

func TestSessionLiveInterrupted(t *testing.T) {
	f := newConversationFixture(t)
	f.start()
	base, tag := createConversation(t, f.memoryFixture, `{}`)
	req := f.request
	req(f.alice, "POST", base+"/turns", `{"id":"one","user":"stream","detach":true,"live":true}`, tag, 202)
	f.wantStart(t, "stream")
	req(f.phone, "DELETE", base+"/turns/one", "", "", 204)
	f.waitSession(t, base+"/task", `"canceled"`)
	body, _ := req(f.alice, "GET", base, "", "", 200)
	if strings.Contains(body, `"turns"`) {
		t.Fatal("canceled stream committed a partial turn")
	}

	req(f.alice, "GET", base+"/turns/one/live", "", "", 404)
}

func TestSessionSimultaneousShareRevocation(t *testing.T) {
	f := newConversationFixture(t)
	testMCPPolicy(f.memoryFixture)
	f.config.Sessions.Sharing = &SnapshotPolicy{TTL: units.Duration(time.Minute), MaxGrants: 1}
	access := f.config.ListenerAccess
	access.ShareApproval = &ShareApprovalPolicy{TTL: units.Duration(time.Minute), MaxPending: 1}
	access.Users["alice"] = append(access.Users["alice"], scopeSessionShare)
	access.Users["bob"] = append(access.Users["bob"], scopeSessionRead)
	access.Users["review"] = []string{scopeApprove}
	review := f.issue("review", "review", false)
	f.start()
	req := f.request
	base, tag := createConversation(t, f.memoryFixture, `{}`)
	_, sent := req(f.alice, "POST", base+"/turns", `{"id":"one","user":"public"}`, tag, 200)
	f.wantStart(t, "public")
	tag = sent.Get("ETag")
	path := base + "/shares/bob"
	body, _ := req(f.alice, "POST", path, "", tag, 202)
	var approval shareApproval
	if json.Unmarshal([]byte(body), &approval) != nil {
		t.Fatal("approval unavailable")
	}

	req(review, "POST", "/v1/approvals/"+approval.ID, `{"decision":"approve"}`, "", 200)
	r, _ := http.NewRequestWithContext(t.Context(), "POST", f.server.URL+path, nil)
	r.Header.Set("If-Match", tag)
	r.Header.Set(approvalHeader, approval.ID)
	r.Header.Set("Authorization", "Bearer "+f.alice)
	res, err := f.server.Client().Do(r)
	if err != nil {
		t.Fatal(err)
	}

	defer res.Body.Close()
	var grant snapshotGrant
	if json.NewDecoder(res.Body).Decode(&grant) != nil || grant.ID == "" {
		t.Fatal("grant unavailable")
	}

	shared := "/v1/session-shares/" + grant.ID
	req(f.bob, "GET", shared, "", "", 200)
	lease := testLease(t, f.libraryFixture, f.bob, mcpSelection{Snapshots: []string{grant.ID}})
	params := `{"uri":"llmgw://snapshots/` + grant.ID + `"}`
	if !strings.Contains(scopedRequest(t, f.memoryFixture, f.bob, lease, "resources/read", params), "public") {
		t.Fatal("shared snapshot missing")
	}
	status := make(chan int, 2)
	var wg sync.WaitGroup
	for _, key := range []string{f.alice, f.phone} {
		wg.Go(func() {
			r, _ := http.NewRequestWithContext(t.Context(), "POST", f.server.URL+base+"/turns", strings.NewReader(`{"id":"two","user":"block","detach":true}`))
			r.Header.Set("Authorization", "Bearer "+key)
			r.Header.Set("If-Match", tag)
			res, err := f.server.Client().Do(r)
			if err != nil {
				t.Error(err)
				status <- 0
				return
			}

			res.Body.Close()
			status <- res.StatusCode
		})
	}

	wg.Wait()
	a, b := <-status, <-status
	if min(a, b) != 202 || max(a, b) != 409 {
		t.Fatalf("simultaneous sends: %d, %d", a, b)
	}

	f.wantStart(t, "block")
	req(f.phone, "DELETE", path, "", "", 204)
	req(f.bob, "GET", shared, "", "", 404)
	if strings.Contains(scopedRequest(t, f.memoryFixture, f.bob, lease, "resources/read", params), "public") {
		t.Fatal("revoked snapshot remained accessible")
	}
	f.next <- struct{}{}
	f.waitSession(t, base, `"id":"two"`)
	req(f.bob, "GET", shared, "", "", 404)
	if len(f.started) != 0 {
		t.Fatal("duplicate model dispatch")
	}
}
