package cmd

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/console"
	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/heucuva/llmgw/internal/units"
	"golang.org/x/net/dns/dnsmessage"
)

type dailyFixture struct {
	native, web, wire *httptest.Server
	options           controlOptions
	calls             atomic.Int32
	key               string
}

func newDailyFixture(t *testing.T) *dailyFixture {
	t.Helper()
	f := &dailyFixture{native: httptest.NewUnstartedServer(nil), web: httptest.NewUnstartedServer(nil), wire: httptest.NewUnstartedServer(nil)}
	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/classify/") {
			io.WriteString(w, `{"choices":[{"message":{"content":"{\"workload\":\"simple\"}"}}]}`)
			return
		}
		var input struct {
			Stream   bool
			Messages []message
		}
		if json.NewDecoder(r.Body).Decode(&input) != nil {
			t.Error("missing request")
			return
		}
		f.calls.Add(1)
		if input.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"early\"}}]}\n\n")
			w.(http.Flusher).Flush()
			select {
			case <-time.After(3500 * time.Millisecond):
			case <-r.Context().Done():
				return
			}
			io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\" arrival\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			return
		}
		text := "answer"
		if input.Messages[len(input.Messages)-1].Content == "widget" {
			text = "```chart\n{\"items\":4}\n```\n```widget-js\nfunction update(event){render([['text',typeof fetch + ':' + typeof document],['button',event==='start'?'Next':'Done'],['rect',0,0,32,32,'#aabbcc']])}\n```"
		}
		fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","content":%q},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":2}}`, text)
	}))
	t.Cleanup(worker.Close)
	cfg, options, key := sessionClientFixture(t, worker.URL)
	f.key = key
	cfg.Listen = f.native.Listener.Addr().String()
	cfg.ListenerAccess.Users["alice"] = append(cfg.ListenerAccess.Users["alice"], "control:pair", "control:admin", "control:read", "webchat:login", "sessions:live", "sessions:queue", "sessions:steer", "chat:daily")
	cfg.Sessions.MaxControlConnections = 4
	cfg.Sessions.QuotaBytes = 2 << 20
	cfg.Sessions.LiveReplayBytes = 8192
	cfg.Sessions.WebChat = &gateway.WebChatPolicy{Listen: f.web.Listener.Addr().String(), MaxCodes: 3, MaxGrants: 2, GrantTTL: units.Duration(time.Hour), CodeTTL: units.Duration(time.Minute)}
	cfg.Sessions.Daily = &gateway.DailyPolicy{Offline: true, Widgets: true}
	cfg.Sessions.Control = &gateway.ControlPolicy{Listen: f.wire.Listener.Addr().String(), MaxDevices: 4, MaxConnections: 4, AdminHTTP: true, InviteTTL: units.Duration(time.Minute)}
	cfg.Sessions.Control.NodeCommands = []string{"notify", "file.get", "file.put", "chat", "embed"}
	cfg.ListenerAccess.Users["alice"] = append(cfg.ListenerAccess.Users["alice"], "nodes:host", "nodes:files", "nodes:notify", "nodes:models")
	h, err := gateway.NewWithOptions(cfg, options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := h.Close(); err != nil {
			t.Error(err)
		}
	})
	f.native.Config.Handler = h
	f.web.Config.Handler = h.WebChat(console.WebChatAssets())
	f.wire.Config.Handler = h.Control(nil)
	f.native.Start()
	f.web.Start()
	f.wire.StartTLS()
	t.Cleanup(f.native.Close)
	t.Cleanup(f.web.Close)
	t.Cleanup(f.wire.Close)
	dir := t.TempDir()
	f.options = controlOptions{identity: filepath.Join(dir, "device"), pass: filepath.Join(dir, "secret"), ca: filepath.Join(dir, "ca.pem")}
	for path, data := range map[string][]byte{f.options.pass: []byte("independent synthetic test password"), f.options.ca: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: f.wire.Certificate().Raw})} {
		if err := apikey.WriteRecoveryFile(path, data); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("TEST_LOCAL_DAILY_KEY", key)
	return f
}

func invokeControlCLI(t *testing.T, args ...string) (string, string) {
	t.Helper()
	application := new(app)
	root := application.root()
	var out, status strings.Builder
	root.SetArgs(args)
	root.SetOut(&out)
	root.SetErr(&status)
	root.SetIn(strings.NewReader(""))
	if err := root.ExecuteContext(t.Context()); err != nil || application.path != "" {
		t.Fatalf("%s: %v, unexpected profile: %t", args[0], err, application.path != "")
	}
	return out.String(), status.String()
}

func (f *dailyFixture) pair(t *testing.T, role string) []string {
	t.Helper()
	o := f.options
	args := []string{"--identity", o.identity + role, "--unlock-file", o.pass, "--ca", o.ca}
	grant := gateway.DeviceInvite{Role: role, Scopes: []string{"control:read", "chat:daily", "sessions:read", "sessions:write", "chat"}}
	if role == "admin" {
		grant.Scopes = []string{"control:admin"}
	} else if role == "node" {
		grant.Scopes = []string{"nodes:host", "nodes:files", "nodes:models", "nodes:notify"}
		grant.Commands = []string{"notify", "file.get", "file.put", "chat", "embed"}
	} else {
		grant.Scopes = append(grant.Scopes, "nodes:files", "nodes:notify", "nodes:models")
	}
	path := filepath.Join(t.TempDir(), "request.json")
	data, err := json.Marshal(grant)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "invitation")
	invokeControlCLI(t, "control", "invite", "--api-key-env", "TEST_LOCAL_DAILY_KEY", "--listen", f.native.Listener.Addr().String(), "--input", path, "--output", dest)
	path = dest
	invokeControlCLI(t, append([]string{"control", "pair", "--address", "wss" + strings.TrimPrefix(f.wire.URL, "https"), "--input", path}, args...)...)
	return args
}

func TestControlTLSCLI(t *testing.T) {
	f := newDailyFixture(t)
	client := f.pair(t, "client")
	answer, status := invokeControlCLI(t, append([]string{"cli", "--session", "new", "from paired cli"}, client...)...)
	if answer != "answer\n" || f.calls.Load() != 1 {
		t.Fatal("paired turn failed")
	}
	id := strings.TrimPrefix(strings.TrimSpace(status), "session ")
	result, _ := invokeControlCLI(t, "cli", "--session", id, "--api-key-env", "TEST_LOCAL_DAILY_KEY", "--listen", f.native.Listener.Addr().String(), "local reply")
	if result != "answer\n" || f.calls.Load() != 2 {
		t.Fatal("continuation failed")
	}
	admin := f.pair(t, "admin")
	report, _ := invokeControlCLI(t, append([]string{"control", "call", "--method", "config.get", "--http"}, admin...)...)
	if !strings.Contains(report, "max_devices") || strings.Contains(report, f.key) || strings.Contains(report, "from paired") {
		t.Fatal("invalid config projection")
	}
}

func TestControlDiscovery(t *testing.T) {
	addr := &net.TCPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 6789}
	packet, err := controlBeacon(addr, &gateway.ControlPolicy{Discovery: "fixture", PrivateKey: "secret"})
	var decoded dnsmessage.Message
	if err != nil || decoded.Unpack(packet) != nil || !decoded.Response || len(decoded.Answers) != 3 || bytes.Contains(packet, []byte("secret")) {
		t.Fatal("unexpected discovery packet")
	}
	service, ok := decoded.Answers[1].Body.(*dnsmessage.SRVResource)
	if !ok || service.Port != 6789 || service.Target.String() != "fixture.local." || decoded.Answers[1].Header.Name.String() != "fixture._llmgw._tcp.local." {
		t.Fatal("invalid service record")
	}
	if _, _, err := (controlOptions{}).destination("ws://192.0.2.1:6789"); err == nil {
		t.Fatal("plaintext remote transport")
	}
}

func TestNodeHost(t *testing.T) {
	f := newDailyFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	connect := func(role string) deviceAccount {
		f.pair(t, role)
		opts := f.options
		opts.identity += role
		a, err := opts.account(new(app).root(), nil)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	node, client := connect("node"), connect("client")
	id := fmt.Sprintf("%x", sha256.Sum256(ed25519.NewKeyFromSeed(node.Seed).Public().(ed25519.PublicKey)))
	started, canceled := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var input struct{ Model string }
		if json.NewDecoder(r.Body).Decode(&input) != nil || input.Model != "fixed" {
			t.Error("model was not pinned")
		}
		if r.URL.Path == "/embed" {
			io.WriteString(w, `{"data":[{"embedding":[1,2]}]}`)
			return
		}
		close(started)
		select {
		case <-r.Context().Done():
			close(canceled)
		case <-ctx.Done():
		}
	}))
	defer server.Close()
	dir := t.TempDir()
	review, log := io.Pipe()
	defer review.Close()
	defer log.Close()
	terminal, keys := io.Pipe()
	defer terminal.Close()
	defer keys.Close()
	host := nodeHost{Exchange: dir, Services: map[string]nodeService{
		"chat":    {Command: "chat", URL: server.URL + "/chat", Model: "fixed"},
		"vectors": {Command: "embed", URL: server.URL + "/embed", Model: "fixed"},
	}, out: log}
	if err := host.prepare(node.Commands); err != nil {
		t.Fatal(err)
	}
	defer host.root.Close()
	paired, _, err := f.options.connect(ctx, node, "")
	if err != nil {
		t.Fatal(err)
	}
	defer paired.CloseNow()
	remote, _, err := f.options.connect(ctx, client, "")
	if err != nil {
		t.Fatal(err)
	}
	defer remote.CloseNow()
	done := make(chan error, 1)
	go func() {
		done <- host.run(ctx, paired, id, node.Commands, []string{"file.get", "file.put", "embed", "chat"}, terminal)
	}()
	go func() {
		lines := bufio.NewScanner(review)
		for lines.Scan() {
			if strings.HasPrefix(lines.Text(), "Review ") {
				name, _, _ := strings.Cut(strings.TrimPrefix(lines.Text(), "Review "), ":")
				fmt.Fprintln(keys, "deny", name)
			}
		}
	}()
	call := func(name string, in gateway.NodeCall) (gateway.NodeResult, error) {
		in.Device = id
		req, err := requestFrame(rand.Text(), "node."+name, in)
		if err != nil {
			return gateway.NodeResult{}, err
		}
		raw, err := remoteCall(ctx, remote, req)
		if err != nil {
			return gateway.NodeResult{}, err
		}
		var result gateway.NodeResult
		err = json.Unmarshal(raw, &result)
		return result, err
	}
	if _, err := call("notify", gateway.NodeCall{Text: "operator review"}); err == nil {
		t.Fatal("denied notification succeeded")
	}
	put := gateway.NodeCall{Name: "test.txt", Data: []byte("local")}
	if _, err := call("file.put", put); err != nil {
		t.Fatal(err)
	}
	if _, err := call("file.put", put); err == nil {
		t.Fatal("overwrote file")
	}
	if result, err := call("file.get", gateway.NodeCall{Name: put.Name}); err != nil || string(result.Data) != "local" {
		t.Fatal("exchange read", err)
	}
	if err := os.Link(filepath.Join(dir, put.Name), filepath.Join(dir, "linked")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"../test.txt", "linked", "sub/test.txt"} {
		if _, err := call("file.get", gateway.NodeCall{Name: name}); err == nil {
			t.Fatal("read unapproved file", name)
		}
	}
	if _, err := call("embed", gateway.NodeCall{Service: "vectors", Request: json.RawMessage(`{"input":"test"}`)}); err != nil {
		t.Fatal(err)
	}
	go func() {
		select {
		case <-started:
			fmt.Fprintln(keys, "off chat")
		case <-ctx.Done():
		}
	}()
	if _, err := call("chat", gateway.NodeCall{Service: "chat", Request: json.RawMessage(`{"messages":[{"role":"user","content":"hello"}]}`)}); err == nil {
		t.Fatal("withdrawn request succeeded")
	}
	select {
	case <-canceled:
	case <-ctx.Done():
		t.Fatal("local service not canceled")
	}
	fmt.Fprintln(keys, "stop")
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestDailyWebChat(t *testing.T) {
	if os.Getenv("LLMGW_PLAYWRIGHT_DIR") == "" {
		t.Skip("requires Playwright and matching Chromium")
	}
	f := newDailyFixture(t)
	invokeControlCLI(t, "cli", "--session", "new", "--api-key-env", "TEST_LOCAL_DAILY_KEY", "--listen", f.native.Listener.Addr().String(), "from CLI")
	r, err := http.NewRequestWithContext(t.Context(), "POST", f.native.URL+"/v1/webchat/code", nil)
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Authorization", "Bearer "+f.key)
	res, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var login struct{ Code string }
	if json.NewDecoder(res.Body).Decode(&login) != nil || login.Code == "" {
		t.Fatal("login code")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "node", filepath.Join("testdata", "daily.cjs"), f.web.URL)
	cmd.Stdin = strings.NewReader(login.Code)
	if data, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("browser: %v %.1400s", err, bytes.ReplaceAll(data, []byte(login.Code), nil))
	}
	if f.calls.Load() != 3 {
		t.Fatalf("turns submitted: %d", f.calls.Load())
	}
}
