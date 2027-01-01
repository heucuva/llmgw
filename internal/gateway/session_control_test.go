package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/heucuva/llmgw/internal/units"
)

func TestSessionControl(t *testing.T) {
	config, options := sessionFixture(t)
	config.ListenerAccess.Users["alice"] = append(config.ListenerAccess.Users["alice"], scopeControlRead)
	config.ListenerAccess.Users["other"] = []string{scopeControlRead}
	config.ListenerAccess.Users["reader"] = []string{scopeSessionRead, scopeControlRead}
	issue := func(user string, rotate bool) string {
		t.Helper()
		key, err := options.Keys.IssueFor(user, "test", 0, rotate)
		if err != nil {
			t.Fatal(err)
		}

		return string(key)
	}
	alice := issue("alice", false)
	server := httptest.NewUnstartedServer(nil)
	defer server.Close()
	config.Listen = server.Listener.Addr().String()
	config.Runtime.ProgressInterval = units.Duration(time.Second)
	handler, err := NewWithOptions(config, options)
	if err != nil {
		t.Fatal(err)
	}

	created := sessionCall(handler, alice, "POST", "", `{"title":"private-title"}`, "")
	var chat conversation
	if json.Unmarshal(created.Body.Bytes(), &chat) != nil || chat.ID == "" ||
		sessionCall(handler, alice, "GET", "/"+chat.ID+"/control", "", "").Code != 404 {
		t.Fatal("control route was not disabled by default")
	}

	if err := handler.Close(); err != nil {
		t.Fatal(err)
	}

	config.Sessions.MaxControlConnections = 1
	handler, err = NewWithOptions(config, options)
	if err != nil {
		t.Fatal(err)
	}

	defer handler.Close()
	server.Config.Handler = handler
	server.Start()
	if err := config.Sessions.access(options.Assistant, func(index sessionIndex, now time.Time) (bool, error) {
		session := index.Sessions[chat.ID]
		session.Draft = &sessionDraft{User: "private-draft", Revision: "current"}
		session.Conversation.Turns = []sessionTurn{
			{ID: "first", Cursor: "before", User: "private-input", Assistant: "private-answer"},
			{ID: "second", Cursor: "after", User: "private-next", Assistant: "private-other"},
		}
		session.Conversation.touch(now, *config.Sessions)
		chat = session.Conversation
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	dial := func(token, protocol string, headers http.Header, status int) *websocket.Conn {
		t.Helper()
		if headers == nil {
			headers = make(http.Header)
		}

		headers.Set("Authorization", "Bearer "+token)
		url := "ws://" + config.Listen + "/v1/sessions/" + chat.ID + "/control"
		conn, response, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPClient: server.Client(), HTTPHeader: headers, Subprotocols: []string{protocol}})
		if response == nil || response.StatusCode != status || (err == nil) != (status == 101) {
			if response == nil {
				t.Fatalf("missing upgrade response: %v", err)
			}

			t.Fatalf("upgrade: got %d, want %d: %v",
				response.StatusCode,
				status,
				err)
		}

		if conn != nil {
			t.Cleanup(func() { conn.CloseNow() })
			if conn.Subprotocol() != "llmgw.session.v1" {
				t.Fatal("wrong negotiated version")
			}
		}

		return conn
	}
	read := func(conn *websocket.Conn, kind string) map[string]any {
		t.Helper()
		message, data, err := conn.Read(ctx)
		var event map[string]any
		if err != nil || message != websocket.MessageText || json.Unmarshal(data, &event) != nil || event["type"] != kind ||
			strings.Contains(string(data), "private-") || strings.Contains(string(data), "alice") {
			t.Fatalf("unexpected or non-private %s frame: %v",
				kind,
				err)
		}

		return event
	}
	dial("invalid", sessionProtocol, nil, 401)
	dial(issue("bob", false), sessionProtocol, nil, 403)
	dial(issue("other", false), sessionProtocol, nil, 403)
	dial(issue("reader", false), sessionProtocol, nil, 404)
	dial(alice, "llmgw.session.v2", nil, 400)
	dial(alice, sessionProtocol, http.Header{"Origin": {server.URL}}, 403)
	dial(alice, sessionProtocol, http.Header{"X-Forwarded-For": {"127.0.0.1"}}, 403)
	dial(alice, sessionProtocol, http.Header{"Last-Event-Id": {"stale"}}, 410)
	conn := dial(alice, sessionProtocol, http.Header{"Last-Event-Id": {"before"}}, 101)
	if frame := read(conn, "turn"); len(frame) != 2 || frame["cursor"] != "after" {
		t.Fatal("missed cursor or disclosed extra turn fields")
	}

	snapshot := read(conn, "session")
	if len(snapshot) != 5 || snapshot["revision"] != chat.Revision || snapshot["turns"] != float64(2) || snapshot["cursor"] != "after" || snapshot["task"] != nil {
		t.Fatal("invalid reconnect snapshot")
	}

	dial(alice, sessionProtocol, nil, 503)
	if err := config.Sessions.access(options.Assistant, func(index sessionIndex, now time.Time) (bool, error) {
		receipt := newSessionReceipt("second", now)
		receipt.finish(taskCompleted, now)
		index.Sessions[chat.ID].Receipt = receipt
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}

	update := read(conn, "session")
	task, ok := update["task"].(map[string]any)
	if !ok || task["state"] != "completed" || task["id"] != "second" || len(task) != 4 || update["revision"] != chat.Revision {
		t.Fatal("receipt change without a revision change was lost")
	}

	closed := func(conn *websocket.Conn) {
		t.Helper()
		if _, _, err := conn.Read(ctx); err == nil || ctx.Err() != nil {
			t.Fatalf("control socket did not close promptly: %v", err)
		}
	}
	alice = issue("alice", true)
	closed(conn)
	conn = dial(alice, sessionProtocol, nil, 101)
	read(conn, "session")
	handler.mu.Lock()
	handler.change = ProfileChange{State: "pending", Revision: "reload"}
	handler.mu.Unlock()
	drained := handler.beginDrain("reload")
	closed(conn)
	select {
	case <-drained:
		handler.endDrain(true)
	case <-ctx.Done():
		t.Fatal("control stream held up reload")
	}

	conn = dial(alice, sessionProtocol, nil, 101)
	read(conn, "session")
	handler.mu.Lock()
	var released <-chan struct{}
	for done := range handler.controls {
		released = done
	}

	handler.mu.Unlock()
	if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"send"}`)); err != nil {
		t.Fatal(err)
	}

	if _, _, err := conn.Read(ctx); websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
		t.Fatalf("unexpected response to a client data frame: %v", err)
	}

	select {
	case <-released:
	case <-ctx.Done():
		t.Fatal("rejected client command held a control slot")
	}
}
