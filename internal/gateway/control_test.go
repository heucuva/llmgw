package gateway

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/heucuva/llmgw/internal/units"
)

type controlFixture struct {
	*libraryFixture
	stop    func()
	handler *Handler
	wire    *httptest.Server
	key     string
}

func newControlFixture(t *testing.T, configure ...func(*Config)) *controlFixture {
	t.Helper()
	f := newLibraryFixture(t, scopeControlRead, scopeControlPair)
	wire := httptest.NewUnstartedServer(nil)
	local := httptest.NewUnstartedServer(nil)
	f.config.Listen = local.Listener.Addr().String()
	f.config.Sessions.QuotaBytes = 1 << 20
	f.config.Sessions.Control = &ControlPolicy{Listen: wire.Listener.Addr().String(), MaxDevices: 10, MaxConnections: 10, InviteTTL: units.Duration(time.Minute), AdminHTTP: true, OpenClaw: true, NodeCommands: []string{"chat", "notify", "file.get"}}
	f.config.Sessions.Daily = &DailyPolicy{}
	f.config.ListenerAccess.Users["alice"] = append(f.config.ListenerAccess.Users["alice"], scopeDaily, scopeControlAdmin, scopeControlReload, scopeNodeHost, scopeNodeModels, scopeNodeFiles, scopeNodeNotify)
	key := f.issue("alice", "desktop", false)
	for _, apply := range configure {
		apply(&f.config)
	}
	h, err := NewWithOptions(f.config, f.options)
	if err != nil {
		t.Fatal(err)
	}

	wire.Config.Handler = h.Control(nil)
	local.Config.Handler = h
	wire.Start()
	local.Start()
	f.server = local
	stop := sync.OnceFunc(func() {
		if err := h.Close(); err != nil {
			t.Error(err)
		}
		wire.Close()
		local.Close()
	})
	t.Cleanup(stop)
	return &controlFixture{f, stop, h, wire, key}
}

func TestControlNodeRouting(t *testing.T) {
	key := ed25519.NewKeyFromSeed(make([]byte, 32))
	id := fmt.Sprintf("%x", sha256.Sum256(key.Public().(ed25519.PublicKey)))
	classifier := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/classify/") {
			t.Error("unexpected fallback")
			w.WriteHeader(500)
			return
		}
		io.WriteString(w, `{"choices":[{"message":{"content":"{\"workload\":\"simple\"}"}}]}`)
	}))
	defer classifier.Close()
	f := newControlFixture(t, func(c *Config) {
		c.AllowRemote = true
		c.Classification.Categories = map[string]Label{}
		c.Model("classifier").BaseURL = classifier.URL + "/classify"
		c.Model(DefaultName).BaseURL = classifier.URL + "/fallback"
		m := *c.Model(DefaultName)
		m.Name, m.BaseURL, m.Remote, m.DisableChatTools, m.APIs = "node_text", "https://node.invalid", true, true, []string{ChatAPI}
		c.Models = append(c.Models, m)
		c.Pool("simple").Members = []Member{{Model: m.Name}}
		c.Sessions.Control.NodeModels = map[string]NodeRoute{m.Name: {Device: id, Service: "desk", Users: []string{"alice"}}}
	})
	grant := DeviceInvite{Role: "node", Scopes: []string{scopeNodeHost, scopeNodeModels}, Commands: []string{"chat"}}
	node, _ := f.connect(grant, key, f.invite(grant), 1, true)
	prompt := `{"model":"` + ModelID + `","messages":[{"role":"user","content":"synthetic"}]}`
	makeRequest := func() *httptest.ResponseRecorder {
		return assistantCall(f.handler, f.key, "POST", "/v1/chat/completions", prompt, "")
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- makeRequest() }()
	var input NodeCall
	event := readControlTest(t, node)
	if event.Event != "node.invoke" || json.Unmarshal(event.Payload, &input) != nil || input.Service != "desk" || input.Device != id || !input.Valid() {
		t.Fatal("wrong node call")
	}
	response := NodeResult{ID: input.ID, OK: true, Response: json.RawMessage(`{"choices":[{"message":{"role":"assistant","content":"from device"},"finish_reason":"stop"}],"usage":{"prompt_tokens":8,"completion_tokens":2,"total_tokens":10}}`)}
	if err := node.Write(t.Context(), websocket.MessageText, planJSON(ControlRequest{Type: "req", Method: "node.result", ID: input.ID, Params: planJSON(response)})); err != nil {
		t.Fatal(err)
	}
	r := <-done
	if r.Code != 200 || !strings.Contains(r.Body.String(), "from device") {
		t.Fatalf("model routing %d %.200s", r.Code, r.Body.String())
	}
	measured := false
	for _, model := range f.handler.Status().Models {
		if model.Name == "node_text" && model.Input == 8 && model.Output == 2 && model.Calls == 1 {
			measured = true
		}
	}
	if !measured {
		t.Fatal("node usage missing")
	}
	f.request(f.key, "POST", "/v1/control/revoke", string(planJSON(map[string]string{"id": id})), "", 200)
	if makeRequest().Code < 400 {
		t.Fatal("revoked route dispatched")
	}
}

func TestDailyOwnerBoundary(t *testing.T) {
	f := newControlFixture(t, func(c *Config) {
		c.ListenerAccess.Users["bob"] = []string{scopeDaily, scopeSessionRead, scopeSessionWrite, scopeControlPair, scopeControlRead}
	})
	bob := f.issue("bob", "phone", false)
	raw, _ := f.request(f.key, "POST", "/v1/daily/sessions.create", `{"title":"unrelated"}`, "", 200)
	var session conversation
	if json.Unmarshal([]byte(raw), &session) != nil || session.ID == "" {
		t.Fatal("missing session")
	}
	query := string(planJSON(DailyRequest{Session: session.ID}))
	for _, action := range []string{"sessions.get", "usage.session", "sessions.activity", "draft.get"} {
		f.request(bob, "POST", "/v1/daily/"+action, query, "", 404)
	}
	grant := DeviceInvite{Role: "client", Scopes: []string{scopeControlRead, scopeDaily, scopeSessionRead}}
	key := ed25519.NewKeyFromSeed(make([]byte, 32))
	client, _ := f.connect(grant, key, f.invite(grant), 1, true)
	for _, method := range []string{"sessions.send", "draft.save", "config.get", "approvals.list", "sessions.stop", "node.chat"} {
		if controlTestCall(t, client, rand.Text(), method, DailyRequest{Session: session.ID}).OK {
			t.Fatal("unauthorized:", method)
		}
	}
	f.issue("alice", "desktop", true)
	f.connect(grant, key, "", 1, false)
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	if _, _, err := client.Read(ctx); err == nil || ctx.Err() != nil {
		t.Fatal("rotated key received an event or remained connected")
	}
}
func (f *controlFixture) invite(grant DeviceInvite) string {
	f.t.Helper()
	body, _ := f.request(f.key, "POST", "/v1/control/invite", string(planJSON(grant)), "", 200)
	var result struct{ Invite string }
	if json.Unmarshal([]byte(body), &result) != nil || result.Invite == "" {
		f.t.Fatal("no invitation")
	}
	return result.Invite
}

func TestControlQueuedAuthority(t *testing.T) {
	started := make(chan string, 3)
	next := make(chan struct{})
	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/classify/") {
			io.WriteString(w, `{"choices":[{"message":{"content":"{\"workload\":\"simple\"}"}}]}`)
			return
		}

		var input struct{ Messages []planTurn }
		if json.NewDecoder(r.Body).Decode(&input) != nil || len(input.Messages) == 0 {
			t.Error("missing model input")
			return
		}

		started <- turnText(input.Messages[len(input.Messages)-1])
		select {
		case <-next:
			io.WriteString(w, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"done"}}]}`)

		case <-r.Context().Done():
		}
	}))
	defer worker.Close()
	defer close(next)
	f := newControlFixture(t, func(c *Config) {
		c.Model("classifier").BaseURL = worker.URL + "/classify"
		c.Model(DefaultName).BaseURL = worker.URL
		c.Classification.Categories = map[string]Label{}
		c.Sessions.MaxDetached = 1
		c.Sessions.DetachedQueue = &DetachedQueuePolicy{MaxWaiting: 2, MaxPerOwner: 2, MaxFollowups: 2}
		c.ListenerAccess.Users["alice"] = append(c.ListenerAccess.Users["alice"], scopeSessionSteer, scopeSessionQueue, scopeSessionDetach)
	})
	grant := DeviceInvite{Role: "client", Scopes: []string{scopeControlRead, scopeDaily, scopeSessionRead, scopeSessionWrite, scopeSessionSteer, scopeSessionQueue, scopeSessionDetach, scopeChat}}
	first, firstID := f.connect(grant, ed25519.NewKeyFromSeed(make([]byte, 32)), f.invite(grant), 1, true)
	key := ed25519.NewKeyFromSeed([]byte(strings.Repeat("b", 32)))
	second, secondID := f.connect(grant, key, f.invite(grant), 1, true)
	raw, headers := f.request(f.key, "POST", "/v1/sessions", `{}`, "", 201)
	var session conversation
	if json.Unmarshal([]byte(raw), &session) != nil || session.ID == "" {
		t.Fatal("missing session")
	}

	wait := func(want string) {
		t.Helper()
		select {
		case got := <-started:
			if got != want {
				t.Fatalf("started %q, want %q", got, want)
			}

		case <-time.After(4 * time.Second):
			t.Fatal("turn did not start:", want)
		}
	}
	base := "/v1/sessions/" + session.ID
	f.request(f.key, "POST", base+"/turns", `{"id":"initial","user":"initial","detach":true}`, headers.Get("ETag"), 202)
	wait("initial")
	for i, client := range []*websocket.Conn{first, second} {
		id := fmt.Sprintf("queued%d", i)
		input := DailyRequest{Session: session.ID, Revision: session.Revision, Turn: id, User: id, After: "initial", Mode: modeQueue}
		reply := controlTestCall(t, client, id, "sessions.steer", input)
		if !reply.OK || !strings.Contains(string(reply.Payload), base+"/turns/"+id) {
			t.Fatal("queue admission:", string(reply.Payload))
		}
	}

	f.request(f.key, "POST", "/v1/control/revoke", string(planJSON(map[string]string{"id": secondID})), "", 200)
	f.connect(grant, key, f.invite(grant), 1, true)
	next <- struct{}{}
	wait("queued0")
	f.handler.mu.Lock()
	flight := f.handler.turns[session.ID]
	f.handler.mu.Unlock()
	if flight == nil {
		t.Fatal("queued flight missing")
	}

	device, ok := flight.ctx.Value(pairedKey{}).(pairedDevice)
	if !ok || device.ID != firstID || device.allows(scopeNodeModels) {
		t.Fatal("queued turn gained the primary key's model grants")
	}

	next <- struct{}{}
	for until := time.Now().Add(4 * time.Second); time.Now().Before(until); {
		body, _ := f.request(f.key, "GET", base+"/followups", "", "", 200)
		var rows struct {
			Data []struct {
				ID, Revision string
				Held         bool
			}
		}
		if json.Unmarshal([]byte(body), &rows) == nil && len(rows.Data) == 1 && rows.Data[0].ID == "queued1" && rows.Data[0].Held {
			f.request(f.key, "POST", base+"/followups/queued1/confirm", "", `"`+rows.Data[0].Revision+`"`, 202)
			wait("queued1")
			return
		}

		time.Sleep(10 * time.Millisecond)
	}

	t.Fatal("re-enrollment did not hold the previous device's queued turn")
}

func TestDailyReviewedActions(t *testing.T) {
	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if strings.HasPrefix(req.URL.Path, "/classify/") {
			io.WriteString(w, `{"choices":[{"message":{"content":"{\"workload\":\"simple\"}"}}]}`)
			return
		}
		data, err := io.ReadAll(req.Body)
		if err != nil || !strings.Contains(string(data), "reviewed-reference") {
			t.Error("expected one reviewed reference")
		}
		io.WriteString(w, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"completed"}}],"usage":{"prompt_tokens":8,"completion_tokens":1}}`)
	}))
	defer worker.Close()
	f := newControlFixture(t, func(c *Config) {
		c.Model("classifier").BaseURL = worker.URL + "/classify"
		c.Model(DefaultName).BaseURL = worker.URL
		c.Classification.Categories = map[string]Label{}
		c.Sessions.Sharing = &SnapshotPolicy{TTL: units.Duration(time.Minute), MaxGrants: 1}
		c.Sessions.Attachments = &AttachmentPolicy{MaxFiles: 2, MaxFileBytes: 1024, MaxBytes: 2048}
		c.ListenerAccess.ShareApproval = &ShareApprovalPolicy{TTL: units.Duration(time.Minute), MaxPending: 2}
		c.ListenerAccess.Users["alice"] = append(c.ListenerAccess.Users["alice"], scopeAttachmentRead, scopeAttachmentWrite, scopeFileRoute, scopeSessionShare)
		c.ListenerAccess.Users["bob"] = []string{scopeSessionRead, scopeDaily}
		c.ListenerAccess.Users["review"] = []string{scopeSessionRead, scopeDaily, scopeApprove}
	})
	review, bob := f.issue("review", "review", false), f.issue("bob", "recipient", false)
	call := func(key, method string, in DailyRequest, want int, out any) string {
		t.Helper()
		raw, _ := f.request(key, "POST", "/v1/daily/"+method, string(planJSON(in)), "", want)
		if out != nil && json.Unmarshal([]byte(raw), out) != nil {
			t.Fatal("invalid daily result:", method)
		}
		return raw
	}
	var session conversation
	call(f.key, "sessions.create", DailyRequest{Title: "test"}, 200, &session)
	raw, _ := f.request(f.key, "POST", "/v1/attachments", `{"name":"one.txt","text":"reviewed-reference"}`, "", 201)
	var file attachmentInfo
	if json.Unmarshal([]byte(raw), &file) != nil || file.ID == "" {
		t.Fatal("attachment metadata")
	}
	input := DailyRequest{Session: session.ID, Revision: session.Revision, Turn: "test", User: "input", Attachment: file.ID, FileRevision: file.Revision}
	call(f.key, "sessions.send", input, 403, nil)
	input.AllowFile = true
	input.FileRevision = "stale"
	call(f.key, "sessions.send", input, 412, nil)
	input.FileRevision = file.Revision
	var turn struct{ Revision string }
	call(f.key, "sessions.send", input, 200, &turn)
	if turn.Revision == "" {
		t.Fatal("committed revision missing")
	}
	var side conversation
	call(f.key, "sessions.fork", DailyRequest{Session: session.ID, Revision: turn.Revision, Title: "side"}, 200, &side)
	if side.ID == session.ID || len(side.Turns) != 1 {
		t.Fatal("branch not independent")
	}
	var approval shareApproval
	share := DailyRequest{Session: session.ID, Revision: turn.Revision, Recipient: "bob"}
	call(f.key, "sessions.share", share, 200, &approval)
	if approval.ID == "" || !strings.Contains(call(review, "approvals.list", DailyRequest{}, 200, nil), approval.ID) {
		t.Fatal("missing review")
	}
	call(review, "approvals.decide", DailyRequest{Approval: approval.ID, Decision: "approve"}, 200, nil)
	share.Approval = approval.ID
	var grant snapshotGrant
	call(f.key, "sessions.share", share, 200, &grant)
	body := call(bob, "sessions.shared", DailyRequest{Approval: grant.ID}, 200, nil)
	if !strings.Contains(body, "completed") || strings.Contains(body, "reviewed-reference") {
		t.Fatal("unexpected snapshot projection")
	}
	call(f.key, "sessions.unshare", share, 200, nil)
	call(bob, "sessions.shared", DailyRequest{Approval: grant.ID}, 404, nil)
}

func TestControlAdminProof(t *testing.T) {
	f := newControlFixture(t)
	grant := DeviceInvite{Role: "admin", Scopes: []string{scopeControlAdmin}}
	key := ed25519.NewKeyFromSeed(make([]byte, 32))
	c, _ := f.connect(grant, key, f.invite(grant), 1, true)
	if controlTestCall(t, c, "reload", "config.reload", map[string]bool{"reviewed": true}).OK {
		t.Fatal("ungranted reload")
	}
	c.CloseNow()
	post := func(path string, input any, want int, out any) {
		t.Helper()
		res, err := http.Post(f.wire.URL+path, "application/json", strings.NewReader(string(planJSON(input))))
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != want || out != nil && json.NewDecoder(res.Body).Decode(out) != nil {
			t.Fatalf("admin response %d, want %d", res.StatusCode, want)
		}
	}
	req := ControlRequest{Type: "req", ID: "one", Method: "health", Params: json.RawMessage(`{}`)}
	proof := ControlConnect{Min: 1, Max: 1, DeviceInvite: grant}
	var challenge struct{ Nonce string }
	post("/challenge", nil, 200, &challenge)
	proof.Sign(key, challenge.Nonce, req.Binding())
	req.Method = "config.get"
	post("/rpc", map[string]any{"connect": proof, "request": req}, 403, nil)
	req.Method = "health"
	post("/rpc", map[string]any{"connect": proof, "request": req}, 403, nil)
	post("/challenge", nil, 200, &challenge)
	proof.Sign(key, challenge.Nonce, req.Binding())
	var response controlFrame
	post("/rpc", map[string]any{"connect": proof, "request": req}, 200, &response)
	if !response.OK {
		t.Fatal("signed health failed")
	}
	post("/rpc", map[string]any{"connect": proof, "request": req}, 403, nil)
}

func TestControlExpiryAndRestore(t *testing.T) {
	f := newControlFixture(t)
	grant := DeviceInvite{Role: "client", Scopes: []string{scopeControlRead}}
	key := ed25519.NewKeyFromSeed(make([]byte, 32))
	hub := f.handler.config.control
	code := f.invite(grant)
	hub.mu.Lock()
	inv := hub.invites[workDigest(code)]
	inv.expires = time.Now().Add(-time.Second)
	hub.invites[workDigest(code)] = inv
	hub.mu.Unlock()
	f.connect(grant, key, code, 1, false)
	c, id := f.connect(grant, key, f.invite(grant), 1, true)
	c.CloseNow()
	backup := filepath.Join(t.TempDir(), "backup")
	p, store := f.config.Sessions, f.options.Assistant
	if err := p.Backup(store, backup); err != nil {
		t.Fatal(err)
	}
	f.request(f.key, "POST", "/v1/control/revoke", string(planJSON(map[string]string{"id": id})), "", 200)
	f.stop()
	preview, err := p.RestoreState(store, backup, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.RestoreState(store, backup, preview.Revision, filepath.Join(t.TempDir(), "rollback")); err != nil {
		t.Fatal(err)
	}
	if err := p.access(store, func(index sessionIndex, _ time.Time) (bool, error) {
		if len(index.Devices) != 0 {
			t.Error("restore reauthorized a revoked device")
		}
		return false, nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestControlOpenClaw(t *testing.T) {
	if os.Getenv("LLMGW_CONTROL_FIXTURE") == "" {
		t.Skip("set LLMGW_CONTROL_FIXTURE to disposable @openclaw/gateway-client@2026.12.25 installation")
	}
	f := newControlFixture(t)
	code := f.invite(DeviceInvite{Role: "operator", Scopes: []string{"operator.read"}})
	dir := t.TempDir()
	for _, name := range []string{"HOME", "USERPROFILE", "APPDATA", "OPENCLAW_STATE_DIR"} {
		t.Setenv(name, dir)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "node", filepath.Join("testdata", "control.mjs"), "ws"+strings.TrimPrefix(f.wire.URL, "http"))
	cmd.Stdin = strings.NewReader(code)
	if data, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("pinned client: %v: %.1400s", err, strings.ReplaceAll(string(data), code, "[redacted]"))
	}
}

type controlFrame struct {
	ID, Type, Event string
	OK              bool
	Payload         json.RawMessage
}

func readControlTest(t *testing.T, c *websocket.Conn) controlFrame {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	_, data, err := c.Read(ctx)
	var frame controlFrame
	if err != nil || json.Unmarshal(data, &frame) != nil {
		t.Fatal("control frame", err)
	}
	return frame
}

func (f *controlFixture) connect(grant DeviceInvite, key ed25519.PrivateKey, code string, version int, want bool) (*websocket.Conn, string) {
	f.t.Helper()
	t := f.t
	c, _, err := websocket.Dial(t.Context(), "ws"+strings.TrimPrefix(f.wire.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.CloseNow() })
	var challenge struct{ Nonce string }
	if json.Unmarshal(readControlTest(t, c).Payload, &challenge) != nil || challenge.Nonce == "" {
		t.Fatal("missing challenge")
	}
	input := ControlConnect{Min: version, Max: version, DeviceInvite: grant}
	input.Auth.Token = code
	input.Sign(key, challenge.Nonce, "")
	if err := c.Write(t.Context(), websocket.MessageText, planJSON(ControlRequest{Type: "req", Method: "connect", ID: "hello", Params: planJSON(input)})); err != nil {
		t.Fatal(err)
	}
	hello := readControlTest(t, c)
	if hello.OK != want {
		t.Fatalf("device hello: %v", hello.OK)
	}
	return c, input.Device.ID
}

func controlTestCall(t *testing.T, c *websocket.Conn, id, method string, input any) controlFrame {
	t.Helper()
	if err := c.Write(t.Context(), websocket.MessageText, planJSON(ControlRequest{Type: "req", Method: method, ID: id, Params: planJSON(input)})); err != nil {
		t.Fatal(err)
	}
	for {
		frame := readControlTest(t, c)
		if frame.Type == "res" {
			return frame
		}
	}
}

func TestControlDevices(t *testing.T) {
	f := newControlFixture(t)
	grant := DeviceInvite{Role: "client", Scopes: []string{scopeControlRead, scopeSessionRead, scopeSessionWrite, scopeDaily}}
	code := f.invite(grant)
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	f.connect(grant, key, code, 3, false)
	client, id := f.connect(grant, key, code, 1, true)
	f.connect(grant, key, code, 1, false)
	if controlTestCall(t, client, "denied", "config.get", struct{}{}).OK {
		t.Fatal("client gained admin")
	}
	if !controlTestCall(t, client, "create", "sessions.create", DailyRequest{Title: "owned"}).OK {
		t.Fatal("create failed")
	}
	client.CloseNow()
	client, _ = f.connect(grant, key, "", 1, true)
	if controlTestCall(t, client, "create", "sessions.create", DailyRequest{Title: "duplicate"}).OK {
		t.Fatal("replayed request")
	}
	state := controlTestCall(t, client, "read", "snapshot", struct{}{})
	if !state.OK || !strings.Contains(string(state.Payload), "owned") || strings.Contains(string(state.Payload), "duplicate") {
		t.Fatal("reconnect snapshot")
	}
	f.request(f.key, "POST", "/v1/control/revoke", string(planJSON(map[string]string{"id": id})), "", 200)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if _, _, err := client.Read(ctx); err == nil || ctx.Err() != nil {
		t.Fatal("revocation did not disconnect")
	}
	f.connect(grant, key, "", 1, false)
	grant.Scopes = append(grant.Scopes, "unknown")
	f.request(f.key, "POST", "/v1/control/invite", string(planJSON(grant)), "", 403)
	for _, name := range []string{"camera", "screen", "clipboard", "location", "desktop", "exec", "mcp", "journal"} {
		f.request(f.key, "POST", "/v1/control/invite", string(planJSON(DeviceInvite{Role: "node", Scopes: []string{scopeNodeHost}, Commands: []string{name}})), "", 403)
	}
}

func TestControlNodeWithdrawal(t *testing.T) {
	f := newControlFixture(t)
	grant := DeviceInvite{Role: "node", Scopes: []string{scopeNodeHost, scopeNodeNotify}, Commands: []string{"notify"}}
	key := ed25519.NewKeyFromSeed(make([]byte, 32))
	node, id := f.connect(grant, key, f.invite(grant), 1, true)
	filesGrant := DeviceInvite{Role: "node", Scopes: []string{scopeNodeHost, scopeNodeFiles}, Commands: []string{"file.get"}}
	files, filesID := f.connect(filesGrant, ed25519.NewKeyFromSeed([]byte(strings.Repeat("b", 32))), f.invite(filesGrant), 1, true)
	clientGrant := DeviceInvite{Role: "client", Scopes: []string{scopeControlRead, scopeNodeNotify, scopeNodeFiles}}
	client, _ := f.connect(clientGrant, ed25519.NewKeyFromSeed([]byte(strings.Repeat("a", 32))), f.invite(clientGrant), 1, true)
	if controlTestCall(t, client, "not-supported", "node.file.get", NodeCall{Device: id, Name: "example.txt"}).OK {
		t.Fatal("unadvertised capability")
	}
	if err := client.Write(t.Context(), websocket.MessageText, planJSON(ControlRequest{Type: "req", Method: "node.notify", ID: "one", Params: planJSON(NodeCall{Device: id, Text: "test"})})); err != nil {
		t.Fatal(err)
	}
	if frame := readControlTest(t, node); frame.Event != "node.invoke" {
		t.Fatal("missing invocation")
	}
	if err := node.Write(t.Context(), websocket.MessageText, planJSON(ControlRequest{Type: "req", Method: "node.permissions", ID: "off", Params: json.RawMessage(`{"commands":[]}`)})); err != nil {
		t.Fatal(err)
	}
	if r := readControlTest(t, client); r.ID != "one" || r.OK {
		t.Fatal("active command not withdrawn")
	}
	if controlTestCall(t, client, "two", "node.notify", NodeCall{Device: id, Text: "test"}).OK {
		t.Fatal("permission regained")
	}

	request := ControlRequest{Type: "req", Method: "node.file.get", ID: "three", Params: planJSON(NodeCall{Device: filesID, Name: "selected.txt"})}
	if err := client.Write(t.Context(), websocket.MessageText, planJSON(request)); err != nil {
		t.Fatal(err)
	}

	event := readControlTest(t, files)
	var selected NodeCall
	if event.Event != "node.invoke" || json.Unmarshal(event.Payload, &selected) != nil || selected.Device != filesID || selected.Name != "selected.txt" {
		t.Fatal("unsupported request was silently switched to the other node")
	}

	f.request(f.key, "POST", "/v1/control/revoke", string(planJSON(map[string]string{"id": filesID})), "", 200)
	if reply := readControlTest(t, client); reply.ID != "three" || reply.OK {
		t.Fatal("revoked node completed an outstanding request")
	}
}
