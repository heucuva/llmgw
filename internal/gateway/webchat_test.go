package gateway

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/heucuva/llmgw/extension"
	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/units"
)

func TestWebChatHTTP(t *testing.T) {
	config, options, alice, calls := openAISessionFixture(t)
	peer := testPeer(t)
	const app = "ui://fixture/page"
	config.MCP = &MCPPolicy{TTL: units.Duration(time.Minute), Timeout: units.Duration(3 * time.Second), MaxBytes: 65536, MaxGrants: 2,
		Connections: map[string]MCPConnection{"demo": {URL: peer.URL, BearerEnv: "LLMGW_TEST_PEER", Users: []string{"alice"}, Tools: []string{"echo"}, Resources: []string{app}, Apps: map[string]string{app: extension.Digest([]byte("<p>hello</p>"))}}}}
	config.ListenerAccess.Users["alice"] = append(config.ListenerAccess.Users["alice"], scopeMCPRead, scopeMCPConnect, scopeMCPApp)
	primary := httptest.NewUnstartedServer(nil)
	defer primary.Close()
	browser := httptest.NewUnstartedServer(nil)
	defer browser.Close()
	config.Listen = primary.Listener.Addr().String()
	config.Sessions.WebChat = &WebChatPolicy{Listen: browser.Listener.Addr().String(), CodeTTL: units.Duration(time.Minute), GrantTTL: units.Duration(time.Hour), MaxCodes: 2, MaxGrants: 2}
	config.Sessions.MaxDetached = 1
	config.ListenerAccess.Users["alice"] = append(config.ListenerAccess.Users["alice"], scopeWebChatLogin, scopeSessionDetach, scopeStatus, scopeMemoryRead)
	config.ListenerAccess.Users["reader"] = []string{scopeWebChatLogin, scopeSessionRead}
	reader, err := options.Keys.IssueFor("reader", "client", 0, false)
	if err != nil {
		t.Fatal(err)
	}

	bob, err := options.Keys.IssueFor("bob", "client", 0, false)
	if err != nil {
		t.Fatal(err)
	}

	handler, err := NewWithOptions(config, options)
	if err != nil {
		t.Fatal(err)
	}

	defer handler.Close()
	primary.Config.Handler = handler
	browser.Config.Handler = handler.WebChat(http.NotFoundHandler())
	primary.Start()
	browser.Start()
	request := func(server *httptest.Server, auth, origin, method, path, body, tag string, want int) string {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, server.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}

		req.Header.Set("Authorization", auth)
		if origin != "" {
			req.Header.Set("Origin", origin)
		}

		if tag == "*" {
			req.Header.Set("If-None-Match", tag)
		} else if tag != "" {
			req.Header.Set("If-Match", tag)
		}

		response, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}

		defer response.Body.Close()
		data, err := io.ReadAll(response.Body)
		if err != nil || response.StatusCode != want || strings.Contains(string(data), alice) || response.Header.Get("Cache-Control") != "no-store" ||
			response.Header.Get("Set-Cookie") != "" || response.Header.Get("Access-Control-Allow-Origin") != "" {
			t.Fatalf("%s %s: got %d, want %d, or unexpected credential handling",
				method,
				path,
				response.StatusCode,
				want)
		}

		return string(data)
	}
	const issuePath = "/v1/webchat/code"
	issue := func(key string) string {
		t.Helper()
		result := request(primary, "Bearer "+key, "", "POST", issuePath, "", "", 200)
		var receipt struct{ Code, URL string }
		if json.Unmarshal([]byte(result), &receipt) != nil || receipt.Code == "" || receipt.URL != browser.URL+"/" {
			t.Fatal("invalid WebChat sign-in response")
		}

		return "Code " + receipt.Code
	}
	login := func(code string) string {
		t.Helper()
		result := request(browser, code, browser.URL, "POST", "/v1/login", "", "", 200)
		var reply struct{ Grant string }
		if json.Unmarshal([]byte(result), &reply) != nil || reply.Grant == "" {
			t.Fatal("invalid browser grant")
		}

		return "Bearer " + reply.Grant
	}
	request(primary, "Bearer "+string(bob), "", "POST", issuePath, "", "", 403)
	request(primary, "Bearer "+alice, browser.URL, "POST", issuePath, "", "", 403)
	request(primary, "Bearer "+alice, "", "POST", issuePath, "{}", "", 403)
	request(primary, "Bearer "+alice, "", "POST", issuePath+"?extra=1", "", "", 403)
	code := issue(alice)
	request(browser, code, primary.URL, "POST", "/v1/login", "", "", 403)
	request(browser, code, "", "POST", "/v1/login", "", "", 403)
	grant := login(code)
	webMCP := func(action string, input mcpInput, want int) string {
		t.Helper()
		return request(browser, grant, browser.URL, "POST", "/v1/mcp/"+action, string(planJSON(input)), "", want)
	}
	selection := mcpInput{mcpSelection: mcpSelection{Connection: "demo", Tools: []string{"echo"}, Resources: []string{app}, App: app}}
	var preview struct{ Review string }
	if json.Unmarshal([]byte(webMCP("review", selection, 200)), &preview) != nil || preview.Review == "" {
		t.Fatal("missing app review")
	}
	selection.Review = preview.Review
	var lease struct{ Grant string }
	if json.Unmarshal([]byte(webMCP("grant", selection, 200)), &lease) != nil || lease.Grant == "" {
		t.Fatal("missing app lease")
	}
	call := mcpInput{Grant: lease.Grant, Name: "demo__echo", Arguments: json.RawMessage(`{"text":"reviewed"}`)}
	webMCP("app-review", call, 403)
	if !strings.Contains(webMCP("app", mcpInput{Grant: lease.Grant}, 200), "hello") {
		t.Fatal("missing reviewed app")
	}

	webMCP("call", call, 403)
	var review mcpInput
	if json.Unmarshal([]byte(webMCP("app-review", call, 200)), &review) != nil ||
		review.Review == "" || review.Name != call.Name || string(review.Arguments) != string(call.Arguments) {
		t.Fatal("incomplete app call review")
	}

	call.Review = review.Review
	webMCP("call", call, 403)
	call.Approved = true
	other := login(issue(alice))
	request(browser, other, browser.URL, "POST", "/v1/mcp/call", string(planJSON(call)), "", 404)
	request(browser, other, browser.URL, "POST", "/v1/logout", "", "", 204)
	changed := call
	changed.Arguments = json.RawMessage(`{"text":"other"}`)
	webMCP("call", changed, 403)
	if json.Unmarshal([]byte(webMCP("app-review", call, 200)), &review) != nil {
		t.Fatal("second review failed")
	}
	webMCP("call", call, 403)
	call.Review = review.Review
	if !strings.Contains(webMCP("call", call, 200), "http-result") {
		t.Fatal("approved call failed")
	}
	webMCP("call", call, 403)
	webMCP("read", mcpInput{Grant: lease.Grant, Name: app}, 403)
	request(primary, "Bearer "+alice, "", "POST", "/v1/mcp/call", string(planJSON(mcpInput{Grant: lease.Grant})), "", 404)
	request(browser, code, browser.URL, "POST", "/v1/login", "", "", 401)
	request(browser, "Bearer "+alice, "", "GET", "/v1/sessions", "", "", 401)
	request(primary, grant, "", "GET", "/v1/sessions", "", "", 401)
	request(browser, grant, browser.URL, "POST", "/v1/sessions", `{"pinned":true}`, "", 403)
	created := request(browser, grant, browser.URL, "POST", "/v1/sessions", `{"title":"selected"}`, "", 201)
	var chat conversation
	if json.Unmarshal([]byte(created), &chat) != nil || chat.ID == "" {
		t.Fatal("missing browser session")
	}

	path, tag := "/v1/sessions/"+chat.ID, `"`+chat.Revision+`"`
	readOnly := login(issue(string(reader)))
	if result := request(browser, readOnly, "", "GET", "/v1/sessions", "", "", 200); strings.Contains(result, chat.ID) {
		t.Fatal("foreign session in browser list")
	}

	request(browser, readOnly, "", "GET", path, "", "", 404)
	request(browser, readOnly, browser.URL, "POST", "/v1/sessions", `{}`, "", 403)
	request(browser, readOnly, browser.URL, "PUT", path+"/draft", `{"user":"blocked"}`, "*", 403)
	request(browser, readOnly, browser.URL, "POST", path+"/turns", `{"id":"blocked","user":"no"}`, tag, 403)
	request(browser, readOnly, browser.URL, "POST", "/v1/logout", "", "", 204)
	request(browser, grant, browser.URL, "DELETE", path, "", tag, 405)
	request(browser, grant, browser.URL, "PATCH", path, `{"reset":true}`, tag, 405)
	for _, route := range []string{
		"/api/profile", "/livez", "/readyz", "/v1/status", "/v1/cache", "/v1/keys", "/v1/agent-cards", "/v1/research/sources", "/v1/memory/notes",
		"/v1/notifications/clients", "/v1/notifications/inbox", "/v1/attachments", "/v1/reminders", "/v1/reminders/inbox",
		path + "/control", path + "/task", path + "/shares",
	} {
		request(browser, grant, "", "GET", route, "", "", 404)
	}

	request(browser, grant, browser.URL, "POST", path+"/export", "", tag, 404)
	request(browser, grant, browser.URL, "POST", path+"/turns", `{"id":"blocked","user":"no","detach":true}`, tag, 403)
	request(browser, grant, browser.URL, "PUT", path+"/draft", `{"user":"local draft"}`, "*", 200)
	if draft := request(browser, grant, "", "GET", path+"/draft", "", "", 200); !strings.Contains(draft, "local draft") || calls.Load() != 0 {
		t.Fatal("unavailable draft or unapproved model call")
	}

	request(browser, grant, browser.URL, "POST", path+"/turns", `{"id":"first","user":"first-question"}`, tag, 200)
	if saved := sessionCall(handler, alice, "GET", "/"+chat.ID, "", ""); !strings.Contains(saved.Body.String(), "chat-answer") || calls.Load() != 1 {
		t.Fatal("browser and listener did not share the same owned session")
	}

	request(browser, grant, browser.URL, "POST", "/v1/logout", "", "", 204)
	request(browser, grant, "", "GET", path, "", "", 401)
	grant = login(issue(alice))
	webMCP("app", mcpInput{Grant: lease.Grant}, 404)
	pending := issue(alice)
	handler.mu.Lock()
	handler.change = ProfileChange{Revision: "test", State: "pending"}
	handler.mu.Unlock()
	<-handler.beginDrain("test")
	handler.endDrain(true)
	request(browser, grant, "", "GET", path, "", "", 401)
	request(browser, pending, browser.URL, "POST", "/v1/login", "", "", 401)
	grant = login(issue(alice))
	pending = issue(alice)
	if _, err := options.Keys.IssueFor("alice", "desktop", 0, true); err != nil {
		t.Fatal(err)
	}

	request(browser, grant, "", "GET", path, "", "", 401)
	request(browser, pending, browser.URL, "POST", "/v1/login", "", "", 401)
}

func TestWebChatLogout(t *testing.T) {
	started, stopped := make(chan struct{}), make(chan struct{})
	worker := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		io.Copy(io.Discard, req.Body)
		close(started)
		<-req.Context().Done()
		close(stopped)
	}))
	defer worker.Close()
	config, options, alice, _ := openAISessionFixture(t)
	config.Model(DefaultName).BaseURL = worker.URL
	browser := httptest.NewUnstartedServer(nil)
	defer browser.Close()
	config.Sessions.WebChat = &WebChatPolicy{Listen: browser.Listener.Addr().String(), CodeTTL: units.Duration(time.Minute), GrantTTL: units.Duration(time.Hour), MaxCodes: 1, MaxGrants: 1}
	config.ListenerAccess.Users["alice"] = append(config.ListenerAccess.Users["alice"], scopeWebChatLogin)
	handler, err := NewWithOptions(config, options)
	if err != nil {
		t.Fatal(err)
	}

	defer handler.Close()
	browser.Config.Handler = handler.WebChat(http.NotFoundHandler())
	browser.Start()
	created := sessionCall(handler, alice, "POST", "", `{}`, "")
	var chat conversation
	if json.Unmarshal(created.Body.Bytes(), &chat) != nil || chat.ID == "" {
		t.Fatal("missing session")
	}

	primary := httptest.NewUnstartedServer(handler)
	defer primary.Close()
	handler.mu.Lock()
	handler.config.Listen = primary.Listener.Addr().String()
	handler.mu.Unlock()
	primary.Start()
	post := func(server *httptest.Server, path, auth, body string) *http.Request {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), "POST", server.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}

		req.Header.Set("Authorization", auth)
		if server == browser {
			req.Header.Set("Origin", browser.URL)
		}

		return req
	}
	call := func(req *http.Request, status int, result any) {
		t.Helper()
		response, err := browser.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}

		defer response.Body.Close()
		if response.StatusCode != status || result != nil && json.NewDecoder(response.Body).Decode(result) != nil {
			t.Fatalf("%s: HTTP %d or invalid response", req.URL.Path, response.StatusCode)
		}
	}
	var receipt struct{ Code, Grant string }
	call(post(primary, "/v1/webchat/code", "Bearer "+alice, ""), 200, &receipt)
	call(post(browser, "/v1/login", "Code "+receipt.Code, ""), 200, &receipt)
	auth := "Bearer " + receipt.Grant
	turn := post(browser, "/v1/sessions/"+chat.ID+"/turns", auth, `{"id":"pending","user":"first-question"}`)
	turn.Header.Set("If-Match", created.Header().Get("ETag"))
	done := make(chan error, 1)
	go func() {
		response, err := browser.Client().Do(turn)
		if response != nil {
			response.Body.Close()
		}

		done <- err
	}()
	select {
	case <-started:
	case err := <-done:
		t.Fatal("turn ended before logout", err)
	}

	call(post(browser, "/v1/logout", auth, ""), 204, nil)
	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("logout did not stop attached generation")
	}

	if err := <-done; err != nil {
		t.Fatal(err)
	}

	saved := sessionCall(handler, alice, "GET", "/"+chat.ID, "", "")
	handler.mu.Lock()
	defer handler.mu.Unlock()
	if saved.Header().Get("ETag") != created.Header().Get("ETag") || handler.turns[chat.ID] != nil || handler.active != 0 {
		t.Fatal("canceled turn committed or retained capacity")
	}
}

func TestWebChatGrants(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		access := newWebChatAccess(WebChatPolicy{CodeTTL: units.Duration(time.Minute), GrantTTL: units.Duration(time.Hour), MaxCodes: 1, MaxGrants: 1})
		defer access.reset()
		entry := apikey.Entry{ID: "client", Username: "alice", Expires: time.Now().Add(3 * time.Minute)}
		issue := func() string {
			t.Helper()
			code, _, err := access.issue(entry, "owner", time.Now())
			if err != nil || code == "" {
				t.Fatal("no login code", err)
			}

			return code
		}
		old := issue()
		if _, _, err := access.issue(entry, "owner", time.Now()); !errors.Is(err, errWebChatFull) {
			t.Fatal("unbounded pending codes")
		}

		time.Sleep(time.Minute)
		if _, _, err := access.redeem(old, time.Now()); !errors.Is(err, errWebChatDenied) {
			t.Fatal("redeemed expired code")
		}

		code := issue()
		token, grant, err := access.redeem(code, time.Now())
		if err != nil || token == code || grant.entry != entry || grant.owner != "owner" || !grant.expires.Equal(entry.Expires) {
			t.Fatal("invalid grant or grant outlived the listener key")
		}

		if _, _, err := access.redeem(code, time.Now()); !errors.Is(err, errWebChatDenied) {
			t.Fatal("code replay")
		}

		next := issue()
		if _, _, err := access.redeem(next, time.Now()); !errors.Is(err, errWebChatFull) {
			t.Fatal("unbounded active browser grants")
		}

		access.revoke(token)
		if _, ok := access.lookup(token); ok || grant.ctx.Err() == nil {
			t.Fatal("logout retained access")
		}

		token, grant, err = access.redeem(next, time.Now())
		if err != nil {
			t.Fatal(err)
		}

		time.Sleep(2 * time.Minute)
		if _, ok := access.lookup(token); ok || grant.ctx.Err() == nil {
			t.Fatal("expired grant remained active")
		}
	})
}
