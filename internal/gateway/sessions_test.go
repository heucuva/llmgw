package gateway

import (
	"context"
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
	"testing/synctest"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/units"
)

func sessionFixture(t *testing.T) (Config, Options) {
	t.Helper()
	config := DefaultConfig()
	keys := testVault(t, &config)
	dir := t.TempDir()
	config.AssistantVault = &apikey.Config{Vault: filepath.Join(dir, "data"), UnlockFile: filepath.Join(dir, "unlock")}
	config.Sessions = &SessionPolicy{IdleTTL: units.Duration(time.Hour), QuotaBytes: 4096}
	config.ListenerAccess = &ListenerAccess{Users: map[string][]string{
		"alice": {scopeSessionRead, scopeSessionWrite, scopeChat}, "bob": {scopeSessionRead, scopeSessionWrite}, "other": {scopeChat},
	}}
	if err := config.AssistantVault.InitAssistant(nil); err != nil {
		t.Fatal(err)
	}

	store, err := config.AssistantVault.OpenAssistant(nil)
	if err != nil || config.Sessions.Initialize(store) != nil {
		t.Fatalf("initialize assistant: %v", err)
	}

	return config, Options{Keys: keys, Assistant: store}
}

func sessionCall(handler *Handler, token, method, path, body, tag string) *httptest.ResponseRecorder {
	return assistantCall(handler, token, method, "/v1/sessions"+path, body, tag)
}

func assistantCall(handler *Handler, token, method, path, body, tag string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	if tag == "*" {
		req.Header.Set("If-None-Match", tag)
	} else if tag != "" {
		req.Header.Set("If-Match", tag)
	}

	out := httptest.NewRecorder()
	handler.ServeHTTP(out, req)
	return out
}

func TestWebChatPolicy(t *testing.T) {
	config, _ := sessionFixture(t)
	config.ListenerAccess.Users["alice"] = append(config.ListenerAccess.Users["alice"], scopeWebChatLogin)
	policy := WebChatPolicy{Listen: "127.0.0.1:8081", CodeTTL: units.Duration(time.Minute), GrantTTL: units.Duration(time.Hour), MaxCodes: 3, MaxGrants: 4}
	config.Sessions.WebChat = &policy
	for _, ext := range []string{".json", ".yaml"} {
		path := filepath.Join(t.TempDir(), "webchat"+ext)
		config.ExplicitDefaults = ext == ".yaml"
		if err := config.Save(path); err != nil {
			t.Fatal(err)
		}

		loaded, err := Load(path)
		if err != nil || loaded.Sessions == nil || loaded.Sessions.WebChat == nil || *loaded.Sessions.WebChat != policy {
			t.Fatal("lost webchat policy", err)
		}
	}

	for _, address := range []string{"localhost:8888", "0.0.0.0:8888", "[::1]:0", config.Listen} {
		invalid := policy
		invalid.Listen = address
		config.Sessions.WebChat = &invalid
		if config.Validate() == nil {
			t.Fatalf("accepted webchat address %s", address)
		}
	}

	policy.MaxCodes = 0
	config.Sessions.WebChat = &policy
	if config.Validate() == nil {
		t.Fatal("accepted unbounded webchat codes")
	}
}

func TestSessionRetention(t *testing.T) {
	config, options := sessionFixture(t)
	config.Sessions.MaxChildren, config.Sessions.MaxDetached = 3, 2
	config.Sessions.MaxControlConnections = 4
	config.ListenerAccess.Users["alice"] = append(config.ListenerAccess.Users["alice"], scopeControlRead)
	policy := *config.Sessions
	for _, ext := range []string{".json", ".yaml"} {
		path := filepath.Join(t.TempDir(), "profile"+ext)
		config.ExplicitDefaults = ext == ".yaml"
		if err := config.Save(path); err != nil {
			t.Fatal(err)
		}

		loaded, err := Load(path)
		if err != nil || loaded.Sessions == nil || *loaded.Sessions != policy {
			t.Fatal("session settings lost during profile round trip")
		}
	}

	for _, invalid := range []SessionPolicy{{IdleTTL: policy.IdleTTL}, {QuotaBytes: policy.QuotaBytes},
		{IdleTTL: policy.IdleTTL, QuotaBytes: policy.QuotaBytes, MaxControlConnections: -1},
		{IdleTTL: policy.IdleTTL, QuotaBytes: policy.QuotaBytes, MaxChildren: 1},
		{IdleTTL: policy.IdleTTL, QuotaBytes: policy.QuotaBytes, MaxChildren: -1}} {
		other := config
		other.Sessions = &invalid
		if other.Validate() == nil {
			t.Fatal("accepted missing session retention or quota")
		}
	}

	start := time.Now().UTC().Add(-2 * time.Hour)
	chat := conversation{ID: "fixture", Created: start}
	chat.touch(start, policy)
	index := sessionIndex{Version: sessionFormat, Sessions: map[string]*storedSession{
		chat.ID: {Owner: "former", Username: "alice", Conversation: chat},
	}}
	data := planJSON(index)
	before, changed, err := policy.decode(data, chat.Expires.Add(-time.Nanosecond))
	if err != nil || changed || len(before.Sessions) != 1 {
		t.Fatal("session expired early")
	}

	child := conversation{ID: "child", Parent: chat.ID, Created: start.Add(time.Minute), Agent: "review", AgentRevision: "first"}
	child.touch(child.Created, policy)
	index.Sessions[child.ID] = &storedSession{Owner: "former", Username: "alice", Conversation: child, Receipt: newSessionReceipt("job", child.Created)}
	data = planJSON(index)
	bounded, changed, err := policy.decode(data, chat.Expires.Add(-time.Nanosecond))
	if err != nil || !changed || len(bounded.Sessions) != 2 || !bounded.Sessions[child.ID].Conversation.Expires.Equal(chat.Expires) {
		t.Fatal("child did not inherit parent expiry")
	}

	policy.IdleTTL *= 2
	after, changed, err := policy.decode(data, chat.Expires)
	if err != nil || !changed || len(after.Sessions) != 0 {
		t.Fatal("increased TTL restored expired session")
	}

	if err := options.Assistant.State(int64(policy.QuotaBytes), true, func([]byte) ([]byte, error) { return data, nil }); err != nil {
		t.Fatal(err)
	}

	archive := filepath.Join(t.TempDir(), "archive")
	if err := policy.Backup(options.Assistant, archive); err != nil {
		t.Fatal(err)
	}

	if err := options.Assistant.State(int64(policy.QuotaBytes), false, func(plain []byte) ([]byte, error) {
		if strings.Contains(string(plain), "former") {
			t.Fatal("expired session still stored after cleanup")
		}

		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}

	if err := os.Remove(config.AssistantVault.Vault); err != nil {
		t.Fatal(err)
	}

	if config.AssistantVault.InitAssistant(nil) == nil {
		t.Fatal("created a replacement vault alongside existing state")
	}
}

func TestSessionGrantLimits(t *testing.T) {
	var queue shareApprovals
	now := time.Now()
	first := snapshotGrant{ID: "first", session: "session", Recipient: "bob", Expires: now.Add(time.Minute)}
	second := snapshotGrant{ID: "second", session: "session", Recipient: "carol", Expires: now.Add(time.Hour)}
	if queue.grantSnapshot(first, 1, now) != nil || queue.grantSnapshot(second, 1, now) != errApprovalFull {
		t.Fatal("grant cap not enforced")
	}

	if items := queue.snapshots("session", now); len(items) != 1 || items[0].ID != first.ID {
		t.Fatal("grant cap evicted an active recipient")
	}

	if queue.grantSnapshot(second, 1, first.Expires) != nil {
		t.Fatal("expired grant did not release capacity")
	}

	queue.invalidate("")
	if len(queue.snapshots("session", now)) != 0 {
		t.Fatal("reload retained snapshot grants")
	}
}

func TestSessionSnapshots(t *testing.T) {
	config, options := sessionFixture(t)
	config.Sessions.Sharing = &SnapshotPolicy{TTL: units.Duration(time.Minute), MaxGrants: 1}
	if config.Validate() == nil {
		t.Fatal("allowed snapshot sharing without an independent approval policy")
	}

	config.ListenerAccess.Users["alice"] = []string{scopeSessionRead, scopeSessionWrite, scopeSessionShare, scopeApprove}
	config.ListenerAccess.Users["reviewer"] = []string{scopeApprove}
	config.ListenerAccess.ShareApproval = &ShareApprovalPolicy{TTL: units.Duration(time.Minute), MaxPending: 2}
	handler, err := NewWithOptions(config, options)
	if err != nil {
		t.Fatal(err)
	}

	issue := func(user string, rotate bool) string {
		t.Helper()
		token, err := options.Keys.IssueFor(user, "client", 0, rotate)
		if err != nil {
			t.Fatal(err)
		}

		return string(token)
	}
	alice, bob, reviewer := issue("alice", false), issue("bob", false), issue("reviewer", false)
	created := sessionCall(handler, alice, "POST", "", `{"title":"private-title"}`, "")
	var chat conversation
	if json.Unmarshal(created.Body.Bytes(), &chat) != nil || chat.ID == "" {
		t.Fatal("create session failed")
	}

	appendTurn := func(id string) string {
		t.Helper()
		var tag string
		if err := config.Sessions.access(options.Assistant, func(index sessionIndex, now time.Time) (bool, error) {
			current := &index.Sessions[chat.ID].Conversation
			current.Turns = append(current.Turns, sessionTurn{ID: id, User: "prompt-" + id, Assistant: "reply-" + id})
			current.touch(now, *config.Sessions)
			tag = `"` + current.Revision + `"`
			return true, nil
		}); err != nil {
			t.Fatal(err)
		}

		return tag
	}
	base := "/v1/sessions/" + chat.ID
	target := base + "/shares/bob"
	tag := appendTurn("first")
	call := func(token, method, path, body, approval string, want int) string {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("If-Match", tag)
		if approval != "" {
			req.Header.Set(approvalHeader, approval)
		}

		out := httptest.NewRecorder()
		handler.ServeHTTP(out, req)
		result := out.Body.String()
		if out.Code != want || strings.Contains(result, "private-title") || !strings.HasPrefix(path, "/v1/session-shares/") && strings.Contains(result, "prompt-") {
			t.Fatalf("%s %s: unexpected disclosure or status %d; wanted %d", method, path, out.Code, want)
		}

		return result
	}
	approve := func() string {
		t.Helper()
		var receipt shareApproval
		body := call(alice, "POST", target, "", "", 202)
		if json.Unmarshal([]byte(body), &receipt) != nil || receipt.Action != "sessions.snapshot" || receipt.Change.Turns == 0 || receipt.Target != target {
			t.Fatal("invalid snapshot receipt")
		}

		path := "/v1/approvals/" + receipt.ID
		call(alice, "POST", path, `{"decision":"approve"}`, "", 403)
		call(reviewer, "GET", path, "", "", 200)
		call(reviewer, "POST", path, `{"decision":"approve"}`, "", 200)
		return receipt.ID
	}
	grant := func() string {
		t.Helper()
		approval := approve()
		var snapshot snapshotGrant
		if json.Unmarshal([]byte(call(alice, "POST", target, "", approval, 200)), &snapshot) != nil || snapshot.ID == "" || snapshot.Recipient != "bob" {
			t.Fatal("invalid snapshot grant")
		}

		call(alice, "POST", target, "", approval, 403)
		return "/v1/session-shares/" + snapshot.ID
	}
	call(bob, "POST", base+"/shares/alice", "", "", 403)
	view := grant()
	tag = appendTurn("second")
	content := call(bob, "GET", view, "", "", 200)
	if !strings.Contains(content, "reply-first") || strings.Contains(content, "second") {
		t.Fatal("snapshot exposed later turns or lost approved prefix")
	}

	call(alice, "GET", view, "", "", 404)
	call(bob, "GET", base, "", "", 404)
	call(bob, "POST", base+"/fork", `{}`, "", 404)
	call(bob, "PATCH", view, `{}`, "", 405)
	stale := approve()
	call(alice, "DELETE", target, "", "", 204)
	call(bob, "GET", view, "", "", 404)
	call(alice, "POST", target, "", stale, 403)
	stale = approve()
	tag = appendTurn("third")
	call(alice, "POST", target, "", stale, 403)
	view = grant()
	bob = issue("bob", true)
	call(bob, "GET", view, "", "", 200)
	if err := options.Keys.DeleteFor("bob", "client"); err != nil {
		t.Fatal(err)
	}

	bob = issue("bob", false)
	call(bob, "GET", view, "", "", 404)
	view = grant()
	if err := handler.Close(); err != nil {
		t.Fatal(err)
	}

	handler, err = NewWithOptions(config, options)
	if err != nil {
		t.Fatal(err)
	}

	defer handler.Close()
	call(bob, "GET", view, "", "", 404)
	view = grant()
	if sessionCall(handler, alice, "PATCH", "/"+chat.ID, `{"reset":true}`, tag).Code != 200 {
		t.Fatal("session reset failed")
	}

	tag = appendTurn("after-reset")
	call(bob, "GET", view, "", "", 404)
}

func TestSessionRecovery(t *testing.T) {
	config, options := sessionFixture(t)
	old, err := options.Keys.IssueFor("alice", "client", 0, false)
	if err != nil {
		t.Fatal(err)
	}

	handler, err := NewWithOptions(config, options)
	if err != nil {
		t.Fatal(err)
	}

	for range 2 {
		if sessionCall(handler, string(old), "POST", "", `{"title":"private title"}`, "").Code != 201 {
			t.Fatal("create session failed")
		}
	}

	options.Keys = testVault(t, &config)
	if _, err := options.Keys.IssueFor("alice", "client", 0, false); err != nil {
		t.Fatal(err)
	}

	preview := func() SessionRecovery {
		t.Helper()
		items, err := config.RelinkSession(options.Assistant, options.Keys, "alice", "", "")
		if err != nil || len(items) != 2 || items[0].Applied || strings.Contains(string(planJSON(items)), "private title") {
			t.Fatalf("recovery preview: %v", err)
		}

		return items[0]
	}
	apply := func(item SessionRecovery) error {
		_, err := config.RelinkSession(options.Assistant, options.Keys, "alice", item.ID, item.Revision)
		return err
	}
	stale := preview()
	if _, err := os.Stat(config.APIKeys.OwnerPath()); !os.IsNotExist(err) {
		t.Fatal("preview wrote a listener identity")
	}

	if apply(stale) == nil {
		t.Fatal("relinked while serving")
	}

	if err := handler.Close(); err != nil {
		t.Fatal(err)
	}

	current, err := options.Keys.IssueFor("alice", "client", 0, true)
	if err != nil || apply(stale) == nil {
		t.Fatal("relink survived destination rotation")
	}

	selected := preview()
	if err := config.Sessions.access(options.Assistant, func(index sessionIndex, now time.Time) (bool, error) {
		parent := index.Sessions[selected.ID]
		child := conversation{ID: "child", Parent: selected.ID, Agent: "review", AgentRevision: "initial", Created: now}
		child.touch(now, *config.Sessions)
		index.Sessions[child.ID] = &storedSession{Owner: parent.Owner, Username: parent.Username, Conversation: child, Receipt: newSessionReceipt("task", now)}
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}

	if apply(selected) == nil {
		t.Fatal("unreviewed child removed during relink")
	}

	selected = preview()
	if selected.Children != 1 {
		t.Fatal("missing child count in relink preview")
	}

	if _, err := config.Sessions.recoverTasks(options.Assistant); err != nil || apply(selected) == nil {
		t.Fatal("changed child task did not invalidate relink preview")
	}

	selected = preview()
	if err := apply(selected); err != nil {
		t.Fatal(err)
	}

	if apply(selected) == nil {
		t.Fatal("replayed recovery link")
	}

	handler, err = NewWithOptions(config, options)
	if err != nil {
		t.Fatal(err)
	}

	defer handler.Close()
	list := sessionCall(handler, string(current), "GET", "", "", "")
	if !strings.Contains(list.Body.String(), selected.ID) || strings.Count(list.Body.String(), "private title") != 1 {
		t.Fatal("relink did not isolate the reviewed conversation")
	}
}

func TestSessionArchive(t *testing.T) {
	config, options := sessionFixture(t)
	config.ListenerAccess.Users["alice"] = []string{scopeSessionRead, scopeSessionWrite, scopeSessionTransfer}
	config.ListenerAccess.Users["bob"] = config.ListenerAccess.Users["alice"]
	config.ListenerAccess.Users["other"] = []string{scopeSessionRead, scopeSessionWrite}
	handler, err := NewWithOptions(config, options)
	if err != nil {
		t.Fatal(err)
	}

	defer handler.Close()
	issue := func(username string, rotate bool) string {
		t.Helper()
		key, err := options.Keys.IssueFor(username, "desktop", 0, rotate)
		if err != nil {
			t.Fatal(err)
		}

		return string(key)
	}
	alice, bob, other := issue("alice", false), issue("bob", false), issue("other", false)
	created := sessionCall(handler, alice, "POST", "", `{"title":"private-title","pinned":true}`, "")
	var original conversation
	if json.Unmarshal(created.Body.Bytes(), &original) != nil || original.ID == "" {
		t.Fatal("missing session")
	}

	if err := config.Sessions.access(options.Assistant, func(index sessionIndex, now time.Time) (bool, error) {
		session := index.Sessions[original.ID]
		session.Draft = &sessionDraft{Revision: "version", User: "unsubmitted"}
		session.ResponseID = "resp_private"
		session.Conversation.Turns = []sessionTurn{{ID: "old", Cursor: "previous", User: "private-question", Assistant: "private-answer"}}
		session.Conversation.touch(now, *config.Sessions)
		original = session.Conversation
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}

	path, tag := "/"+original.ID+"/export", `"`+original.Revision+`"`
	if sessionCall(handler, alice, "POST", path, "", created.Header().Get("ETag")).Code != 412 ||
		sessionCall(handler, bob, "POST", path, "", tag).Code != 404 ||
		sessionCall(handler, other, "POST", path, "", tag).Code != 403 {
		t.Fatal("unapproved session export")
	}

	out := sessionCall(handler, alice, "POST", path, "", tag)
	archive := out.Body.String()
	if out.Code != 200 || out.Header().Get("Content-Type") != "application/octet-stream" || len(archive) == 0 || strings.Contains(archive, "private-") {
		t.Fatal("missing or plaintext archive")
	}

	importCopy := func(token, body string, status int) *httptest.ResponseRecorder {
		t.Helper()
		result := sessionCall(handler, token, "POST", "/import", body, "")
		if result.Code != status || strings.Contains(result.Body.String(), "private-answer") {
			t.Fatalf("unexpected import receipt: got %d, want %d",
				result.Code,
				status)
		}

		return result
	}
	importCopy(other, archive, 403)
	importCopy(bob, archive, 400)
	importCopy(alice, archive[1:], 400)
	importCopy(alice, strings.Repeat("x", int(config.Sessions.QuotaBytes)+1), 413)
	state, err := os.ReadFile(config.AssistantVault.AssistantStatePath())
	if err != nil {
		t.Fatal(err)
	}

	importCopy(alice, string(state), 400)
	alice = issue("alice", true)
	imported := importCopy(alice, archive, 201)
	if err := config.Sessions.access(options.Assistant, func(index sessionIndex, now time.Time) (bool, error) {
		var receipt conversation
		if json.Unmarshal(imported.Body.Bytes(), &receipt) != nil || len(index.Sessions) != 2 || receipt.ID == original.ID || index.Sessions[receipt.ID] == nil {
			t.Fatal("import did not create exactly one independent session")
		}

		copySession := index.Sessions[receipt.ID]
		chat := copySession.Conversation
		if chat.Title != original.Title || chat.Revision == original.Revision || len(chat.Turns) != 1 || chat.Pinned || chat.Archived ||
			copySession.ResponseID != "" || copySession.Draft != nil || chat.Turns[0].User != "private-question" || chat.Turns[0].Assistant != "private-answer" ||
			chat.Turns[0].ID == "old" || chat.Turns[0].Cursor == "previous" || index.Sessions[original.ID].Draft == nil {
			t.Fatal("import lost content, transferred private state or modified the source")
		}

		return false, nil
	}); err != nil {
		t.Fatal(err)
	}

	if err := options.Keys.DeleteFor("alice", "desktop"); err != nil {
		t.Fatal(err)
	}

	importCopy(issue("alice", false), archive, 400)
}

func TestSessionEvents(t *testing.T) {
	config, options := sessionFixture(t)
	const interval = 2 * time.Second
	config.Runtime.ProgressInterval = units.Duration(interval)
	key, err := options.Keys.IssueFor("alice", "one", 0, false)
	if err != nil {
		t.Fatal(err)
	}

	handler, err := NewWithOptions(config, options)
	if err != nil {
		t.Fatal(err)
	}

	created := sessionCall(handler, string(key), "POST", "", `{"title":"synthetic-private"}`, "")
	var chat conversation
	if json.Unmarshal(created.Body.Bytes(), &chat) != nil || chat.ID == "" {
		t.Fatal("missing session")
	}

	if err := config.Sessions.access(options.Assistant, func(index sessionIndex, now time.Time) (bool, error) {
		current := &index.Sessions[chat.ID].Conversation
		current.Turns = []sessionTurn{
			{ID: "first", Cursor: "before", User: "private-one", Assistant: "private-answer"},
			{ID: "second", Cursor: "after", User: "private-two", Assistant: "private-next"},
		}
		current.touch(now, *config.Sessions)
		chat = *current
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}

	if err := handler.Close(); err != nil {
		t.Fatal(err)
	}

	handler, err = NewWithOptions(config, options)
	if err != nil {
		t.Fatal(err)
	}

	defer handler.Close()
	fork := sessionCall(handler, string(key), "POST", "/"+chat.ID+"/fork", `{}`, `"`+chat.Revision+`"`)
	var copyChat conversation
	if json.Unmarshal(fork.Body.Bytes(), &copyChat) != nil || copyChat.ID == "" {
		t.Fatal("fork creation failed")
	}

	request := func(ctx context.Context, id string) *http.Request {
		req := httptest.NewRequestWithContext(ctx, "GET", "/v1/sessions/"+id+"/events", nil)
		req.Header.Set("Authorization", "Bearer "+string(key))
		req.Header.Set("Last-Event-ID", "before")
		return req
	}
	missing := httptest.NewRecorder()
	handler.ServeHTTP(missing, request(t.Context(), copyChat.ID))
	if missing.Code != http.StatusGone {
		t.Fatal("fork inherited a cursor")
	}

	rotate := make(chan struct{})
	rotated := make(chan error)
	go func() {
		select {
		case <-t.Context().Done():
			return
		case <-rotate:
			_, err := options.Keys.IssueFor("alice", "one", 0, true)
			rotated <- err
		}
	}()

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		reply := httptest.NewRecorder()
		done := make(chan struct{})
		go func() {
			defer close(done)
			handler.ServeHTTP(reply, request(ctx, chat.ID))
		}()
		synctest.Wait()
		body := reply.Body.String()
		if !reply.Flushed || !strings.Contains(body, "id: after\nevent: turn") || !strings.Contains(body, `"second"`) ||
			strings.Contains(body, "first") || strings.Contains(body, "private") || !strings.Contains(body, "event: session") {
			t.Fatal("reconnect repeated earlier data, disclosed text or missed a committed turn")
		}

		close(rotate)
		if err := <-rotated; err != nil {
			t.Fatal(err)
		}

		time.Sleep(interval)
		synctest.Wait()
		select {
		case <-done:
			if reply.Body.String() != body {
				t.Fatal("rotated client received another event")
			}
		default:
			t.Fatal("rotation left session events open")
		}
	})
}

func TestSessionDetach(t *testing.T) {
	started := make(chan struct{}, 1)
	finish := make(chan struct{})
	fail := make(chan struct{})
	stopped := make(chan struct{}, 1)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		io.Copy(io.Discard, req.Body)
		if req.URL.Path == "/classify/"+ChatAPI {
			io.WriteString(out, `{"choices":[{"message":{"content":"{\"workload\":\"simple\"}"}}]}`)
			return
		}

		calls.Add(1)
		started <- struct{}{}
		select {
		case <-finish:
			io.WriteString(out, `{"choices":[{"finish_reason":"stop","message":{"content":"synthetic-answer"}}]}`)
		case <-fail:
			io.WriteString(out, `{"choices":[{"finish_reason":"length","message":{"content":"synthetic-incomplete"}}]}`)
		case <-req.Context().Done():
			stopped <- struct{}{}
		}
	}))
	defer server.Close()
	config, options := sessionFixture(t)
	config.Classification = workloadOnlyConfig().Classification
	config.Model("classifier").BaseURL = server.URL + "/classify"
	config.Model(DefaultName).BaseURL = server.URL
	config.Sessions.MaxDetached = 1
	config.ListenerAccess.Users["alice"] = append(config.ListenerAccess.Users["alice"], scopeSessionDetach)
	config.ListenerAccess.Users["bob"] = append(config.ListenerAccess.Users["bob"], scopeChat)
	handler, err := NewWithOptions(config, options)
	if err != nil {
		t.Fatal(err)
	}

	defer handler.Close()
	issue := func(user, name string) string {
		t.Helper()
		key, err := options.Keys.IssueFor(user, name, 0, false)
		if err != nil {
			t.Fatal(err)
		}

		return string(key)
	}
	alice, sibling, bob := issue("alice", "one"), issue("alice", "two"), issue("bob", "one")
	create := func() (string, string) {
		t.Helper()
		out := sessionCall(handler, alice, "POST", "", `{}`, "")
		var chat conversation
		if json.Unmarshal(out.Body.Bytes(), &chat) != nil || chat.ID == "" {
			t.Fatal("missing session")
		}

		return "/" + chat.ID + "/turns", out.Header().Get("ETag")
	}
	path, tag := create()
	other, otherTag := create()
	checkTask := func(path, expected string) {
		t.Helper()
		url := strings.TrimSuffix(path, "/turns") + "/task"
		out := sessionCall(handler, sibling, "GET", url, "", "")
		var receipt struct {
			ID      string    `json:"id"`
			State   string    `json:"state"`
			Started time.Time `json:"started_at"`
			Updated time.Time `json:"updated_at"`
		}
		if out.Code != 200 || json.Unmarshal(out.Body.Bytes(), &receipt) != nil || receipt.ID != "send" || receipt.State != expected ||
			receipt.Started.IsZero() || receipt.Updated.Before(receipt.Started) || strings.Contains(out.Body.String(), "synthetic") ||
			strings.Contains(out.Body.String(), "hello") || sessionCall(handler, bob, "GET", url, "", "").Code != 404 {
			t.Fatalf("missing or non-private task receipt for %s", expected)
		}
	}

	const detached = `{"id":"send","user":"hello","detach":true}`
	if sessionCall(handler, bob, "POST", path, detached, tag).Code != 403 {
		t.Fatal("missing detach permission was ignored")
	}

	start := func(path, tag string) <-chan struct{} {
		t.Helper()
		ctx, cancel := context.WithCancel(t.Context())
		req := httptest.NewRequestWithContext(ctx, "POST", "/v1/sessions"+path, strings.NewReader(detached))
		req.Header.Set("Authorization", "Bearer "+alice)
		req.Header.Set("If-Match", tag)
		out := httptest.NewRecorder()
		handler.ServeHTTP(out, req)
		cancel()
		if out.Code != 202 || out.Header().Get("Location") != "/v1/sessions"+path+"/send" {
			t.Fatalf("unexpected detach acknowledgment %d", out.Code)
		}

		<-started
		handler.mu.Lock()
		defer handler.mu.Unlock()
		flight := handler.turns[strings.TrimSuffix(strings.TrimPrefix(path, "/"), "/turns")]
		if flight == nil || handler.active != 1 || handler.detached != 1 {
			t.Fatal("disconnected request lost its admitted turn")
		}

		return flight.done
	}
	done := start(path, tag)
	archive := filepath.Join(t.TempDir(), "running")
	if err := config.Sessions.Backup(options.Assistant, archive); err != nil {
		t.Fatal(err)
	}

	checkTask(path, "running")
	if sessionCall(handler, sibling, "GET", path+"/send", "", "").Code != 202 ||
		sessionCall(handler, bob, "DELETE", path+"/send", "", "").Code != 404 ||
		sessionCall(handler, alice, "POST", other, detached, otherTag).Code != 429 {
		t.Fatal("reattachment, owner check or capacity limit failed")
	}

	finish <- struct{}{}
	<-done
	checkTask(path, "completed")
	result := sessionCall(handler, sibling, "GET", path+"/send", "", "")
	if result.Code != 200 || !strings.Contains(result.Body.String(), "synthetic-answer") ||
		sessionCall(handler, alice, "DELETE", path+"/send", "", "").Code != 409 {
		t.Fatal("committed detached answer unavailable or canceled after commit")
	}

	done = start(other, otherTag)
	if sessionCall(handler, sibling, "DELETE", other+"/send", "", "").Code != 204 {
		t.Fatal("owner could not cancel the detached turn")
	}

	<-stopped
	<-done
	checkTask(other, "canceled")
	if sessionCall(handler, alice, "GET", other+"/send", "", "").Code != 404 {
		t.Fatal("canceled turn appeared in transcript")
	}

	done = start(other, otherTag)
	fail <- struct{}{}
	<-done
	checkTask(other, "failed")
	if sessionCall(handler, sibling, "GET", other+"/send", "", "").Code != 404 {
		t.Fatal("partial answer committed after failure")
	}

	ctx, cancel := context.WithCancel(t.Context())
	req := httptest.NewRequestWithContext(ctx, "POST", "/v1/sessions"+other, strings.NewReader(`{"id":"attached","user":"hello"}`))
	req.Header.Set("Authorization", "Bearer "+alice)
	req.Header.Set("If-Match", otherTag)
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		handler.ServeHTTP(httptest.NewRecorder(), req)
	}()
	<-started
	cancel()
	<-stopped
	<-ended
	done = start(other, otherTag)
	if err := handler.Close(); err != nil {
		t.Fatal(err)
	}

	<-stopped
	<-done
	revision, _, _, err := config.Sessions.Restore(options.Assistant, archive, "", "")
	if err != nil {
		t.Fatal(err)
	}

	if _, _, _, err := config.Sessions.Restore(options.Assistant, archive, revision, filepath.Join(t.TempDir(), "rollback")); err != nil {
		t.Fatal(err)
	}

	handler, err = NewWithOptions(config, options)
	if err != nil {
		t.Fatal(err)
	}

	defer handler.Close()
	checkTask(path, "interrupted")
	if err := config.Sessions.access(options.Assistant, func(index sessionIndex, now time.Time) (bool, error) {
		session := index.Sessions[strings.TrimSuffix(strings.TrimPrefix(path, "/"), "/turns")]
		if session.Receipt == nil || session.Receipt.State != taskInterrupted || len(session.Conversation.Turns) != 0 || calls.Load() != 5 {
			t.Fatal("startup did not persist interruption or retried the task")
		}

		return false, nil
	}); err != nil {
		t.Fatal(err)
	}

	base := strings.TrimSuffix(path, "/turns")
	if sessionCall(handler, alice, "PATCH", base, `{"reset":true}`, tag).Code != 200 ||
		sessionCall(handler, sibling, "GET", base+"/task", "", "").Code != 404 {
		t.Fatal("reset left a task receipt")
	}
}

func TestSessionQueuePolicy(t *testing.T) {
	config, _ := sessionFixture(t)
	config.ListenerAccess.Users["alice"] = append(config.ListenerAccess.Users["alice"], scopeSessionDetach, scopeSessionQueue)
	limits := DetachedQueuePolicy{MaxWaiting: 3, MaxPerOwner: 2}
	config.Sessions.DetachedQueue = &limits
	if config.Validate() == nil {
		t.Fatal("queue enabled without detached slots")
	}

	config.Sessions.MaxDetached = 1
	for _, invalid := range []DetachedQueuePolicy{{MaxWaiting: 2}, {MaxPerOwner: 1}, {MaxWaiting: 1, MaxPerOwner: 2}} {
		config.Sessions.DetachedQueue = &invalid
		if config.Validate() == nil {
			t.Fatal("accepted invalid detached queue limits")
		}
	}

	config.Sessions.DetachedQueue = &limits
	for _, ext := range []string{".json", ".yaml"} {
		path := filepath.Join(t.TempDir(), "profile"+ext)
		config.ExplicitDefaults = ext == ".yaml"
		if err := config.Save(path); err != nil {
			t.Fatal(err)
		}

		loaded, err := Load(path)
		if err != nil || loaded.Sessions == nil || loaded.Sessions.DetachedQueue == nil || *loaded.Sessions.DetachedQueue != limits {
			t.Fatal("lost detached queue policy", err)
		}
	}
}

func TestSessionQueue(t *testing.T) {
	started := make(chan string, 1)
	finish := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		if req.URL.Path == "/classify/"+ChatAPI {
			io.WriteString(out, `{"choices":[{"message":{"content":"{\"workload\":\"simple\"}"}}]}`)
			return
		}

		select {
		case started <- string(body):
		case <-req.Context().Done():
			return
		}

		select {
		case <-finish:
			io.WriteString(out, `{"choices":[{"finish_reason":"stop","message":{"content":"synthetic-answer"}}]}`)
		case <-req.Context().Done():
		}
	}))
	defer server.Close()
	fixture := newLibraryFixture(t, scopeSessionDetach, scopeSessionQueue)
	config, options := fixture.config, fixture.options
	config.Classification = workloadOnlyConfig().Classification
	config.Model("classifier").BaseURL = server.URL + "/classify"
	config.Model(DefaultName).BaseURL = server.URL
	config.Sessions.MaxDetached = 1
	config.Sessions.QuotaBytes = 32768
	config.Sessions.DetachedQueue = &DetachedQueuePolicy{MaxWaiting: 2, MaxPerOwner: 1}
	config.ListenerAccess.Users["bob"] = config.ListenerAccess.Users["alice"]
	config.ListenerAccess.Users["other"] = config.ListenerAccess.Users["alice"]
	config.ListenerAccess.Users["reader"] = []string{scopeSessionRead, scopeSessionWrite, scopeChat, scopeSessionDetach}
	alice := fixture.issue("alice", "desktop", false)
	sibling := fixture.issue("alice", "mobile", false)
	bob := fixture.issue("bob", "desktop", false)
	other := fixture.issue("other", "desktop", false)
	reader := fixture.issue("reader", "desktop", false)
	start := func() *Handler {
		t.Helper()
		handler, err := NewWithOptions(config, options)
		if err != nil {
			t.Fatal(err)
		}

		return handler
	}
	handler := start()
	defer func() { handler.Close() }()
	call := func(key, method, path, body, tag string, status int) *httptest.ResponseRecorder {
		t.Helper()
		out := sessionCall(handler, key, method, path, body, tag)
		if out.Code != status {
			t.Fatalf("%s %s: got %d, want %d: %s",
				method,
				path,
				out.Code,
				status,
				out.Body)
		}

		return out
	}
	create := func(key string) (string, string) {
		t.Helper()
		out := call(key, "POST", "", `{}`, "", 201)
		var chat conversation
		if json.Unmarshal(out.Body.Bytes(), &chat) != nil || chat.ID == "" {
			t.Fatal("missing session ID")
		}

		return "/" + chat.ID, out.Header().Get("ETag")
	}
	await := func(path, prompt string) <-chan struct{} {
		t.Helper()
		select {
		case body := <-started:
			if !strings.Contains(body, prompt) {
				t.Fatalf("unexpected dispatch, expected %q", prompt)
			}

		case <-time.After(5 * time.Second):
			t.Fatalf("missing dispatch of %q", prompt)
		}

		handler.mu.Lock()
		defer handler.mu.Unlock()
		flight := handler.turns[path[1:]]
		if flight == nil || handler.detached != 1 {
			t.Fatal("missing detached slot")
		}

		return flight.done
	}
	const (
		blocker = `{"id":"busy","user":"blocker","detach":true}`
		first   = `{"id":"send","user":"private-first","detach":true,"queue":true}`
		second  = `{"id":"send","user":"private-second","detach":true,"queue":true}`
		turn    = "/turns/send"
	)
	a, tagA := create(alice)
	b, tagB := create(bob)
	c, tagC := create(other)
	extra, tagExtra := create(alice)
	call(reader, "POST", a+"/turns", first, tagA, 403)
	call(alice, "POST", a+"/turns", `{"id":"send","user":"test","queue":true}`, tagA, 400)
	call(other, "POST", c+"/turns", blocker, tagC, 202)
	done := await(c, "blocker")
	draft := call(alice, "PUT", a+"/draft", `{"user":"private-first"}`, "*", 200).Header().Get("ETag")
	input := strings.TrimSuffix(first, "}") + `,"draft_revision":` + draft + `}`
	queued := call(alice, "POST", a+"/turns", input, tagA, 202)
	if queued.Header().Get("Location") != "/v1/sessions"+a+turn || !strings.Contains(queued.Body.String(), `"state":"queued"`) {
		t.Fatal("missing queue acknowledgment or location")
	}

	call(alice, "PUT", a+"/draft", `{"user":"new draft"}`, draft, 200)
	call(alice, "POST", a+"/turns", first, tagA, 409)
	call(alice, "PATCH", a, `{"title":"changed"}`, tagA, 409)
	call(alice, "POST", extra+"/turns", first, tagExtra, 429)
	call(bob, "POST", b+"/turns", second, tagB, 202)
	full, fullTag := create(other)
	call(other, "POST", full+"/turns", first, fullTag, 429)
	call(bob, "GET", a+turn+"/pending", "", "", 404)
	call(bob, "DELETE", a+turn, "", "", 404)
	for _, path := range []string{a, a + "/task", a + turn} {
		status := 200
		if path == a+turn {
			status = 202
		}

		if strings.Contains(call(sibling, "GET", path, "", "", status).Body.String(), "private-first") {
			t.Fatal("waiting text leaked outside private review")
		}
	}

	archive := filepath.Join(t.TempDir(), "queued")
	if err := config.Sessions.Backup(options.Assistant, archive); err != nil {
		t.Fatal(err)
	}

	finish <- struct{}{}
	<-done
	done = await(a, "private-first")
	call(sibling, "GET", a+turn+"/pending", "", "", 404)
	finish <- struct{}{}
	<-done
	done = await(b, "private-second")
	if !strings.Contains(call(alice, "GET", a+"/draft", "", "", 200).Body.String(), "new draft") {
		t.Fatal("queued commit cleared the replacement draft")
	}

	call(alice, "GET", a+turn, "", "", 200)
	call(alice, "POST", extra+"/turns", first, tagExtra, 202)
	if err := options.Keys.DeleteFor("alice", "desktop"); err != nil {
		t.Fatal(err)
	}

	call(other, "POST", full+"/turns", second, fullTag, 202)
	finish <- struct{}{}
	<-done
	done = await(full, "private-second")
	held := call(sibling, "GET", extra+turn+"/pending", "", "", 200)
	if !strings.Contains(held.Body.String(), `"state":"held"`) {
		t.Fatal("revoked submission was not held")
	}

	another, tagAnother := create(sibling)
	call(sibling, "POST", another+"/turns", first, tagAnother, 429)
	call(sibling, "POST", extra+turn+"/confirm", "", tagExtra, 412)
	call(sibling, "POST", extra+turn+"/confirm", "", held.Header().Get("ETag"), 202)
	call(sibling, "POST", extra+turn+"/confirm", "", held.Header().Get("ETag"), 412)
	next := config
	next.Models = append([]Model(nil), config.Models...)
	next.Model(DefaultName).Capacity++
	if change := handler.stage(next, "reload"); change.State != "pending" {
		t.Fatal("expected a draining profile change")
	}

	drained := handler.beginDrain("reload")
	finish <- struct{}{}
	<-done
	<-drained
	if err := handler.replace(next, nil); err != nil {
		t.Fatal(err)
	}

	handler.endDrain(true)
	if !strings.Contains(call(sibling, "GET", extra+"/task", "", "", 200).Body.String(), `"state":"held"`) {
		t.Fatal("routing reload did not require fresh consent")
	}

	call(sibling, "DELETE", extra+turn, "", "", 204)
	call(sibling, "GET", extra+turn+"/pending", "", "", 404)
	if err := handler.Close(); err != nil {
		t.Fatal(err)
	}

	revision, _, _, err := config.Sessions.Restore(options.Assistant, archive, "", "")
	if err != nil {
		t.Fatal(err)
	}

	if _, applied, _, err := config.Sessions.Restore(options.Assistant, archive, revision, archive+".old"); err != nil || !applied {
		t.Fatal("restore queued work", err)
	}

	limits := config.Sessions.DetachedQueue
	config.Sessions.DetachedQueue = nil
	handler = start()
	held = call(sibling, "GET", a+turn+"/pending", "", "", 200)
	if !strings.Contains(held.Body.String(), `"state":"held"`) || !strings.Contains(held.Body.String(), "private-first") ||
		!strings.Contains(call(other, "GET", c+"/task", "", "", 200).Body.String(), `"state":"interrupted"`) {
		t.Fatal("restored work not held or running work not interrupted")
	}

	call(other, "POST", full+"/turns", second, fullTag, 403)
	call(sibling, "POST", a+turn+"/confirm", "", held.Header().Get("ETag"), 404)
	if err := handler.Close(); err != nil {
		t.Fatal(err)
	}

	config.Sessions.DetachedQueue = limits
	handler = start()
	call(sibling, "POST", a+turn+"/confirm", "", held.Header().Get("ETag"), 412)
	held = call(sibling, "GET", a+turn+"/pending", "", "", 200)
	call(bob, "POST", a+turn+"/confirm", "", held.Header().Get("ETag"), 404)
	call(sibling, "POST", a+turn+"/confirm", "", held.Header().Get("ETag"), 202)
	done = await(a, "private-first")
	call(other, "POST", full+"/turns", second, fullTag, 202)
	call(other, "DELETE", full+turn, "", "", 204)
	call(bob, "PATCH", b, `{"reset":true}`, tagB, 200)
	call(bob, "GET", b+turn+"/pending", "", "", 404)
	finish <- struct{}{}
	<-done
	call(sibling, "GET", a+turn, "", "", 200)
}

func TestSessionTurns(t *testing.T) {
	config, options := sessionFixture(t)
	var calls atomic.Int32
	rotated := make(chan []byte, 1)
	started, release := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/classify/"+ChatAPI {
			io.WriteString(out, `{"choices":[{"message":{"content":"{\"workload\":\"simple\"}"}}]}`)
			return
		}

		body, _ := io.ReadAll(req.Body)
		if req.Header.Get("Authorization") != "" || !strings.Contains(string(body), "synthetic-first") {
			t.Error("invalid upstream turn")
		}

		switch calls.Add(1) {
		case 1:
			close(started)
			select {
			case <-release:
			case <-req.Context().Done():
				return
			}
		case 2:
			if !strings.Contains(string(body), "synthetic-answer") {
				t.Error("missing previous assistant reply")
			}
		case 3:
			io.WriteString(out, `{"choices":[{"finish_reason":"length","message":{"content":"truncated"}}]}`)
			return
		case 4:
			token, err := options.Keys.IssueFor("alice", "desktop", 0, true)
			if err != nil {
				t.Error(err)
			}

			rotated <- token
			io.WriteString(out, `{"choices":[{"finish_reason":"stop","message":{"content":"late-reply"}}]}`)
			return
		}

		io.WriteString(out, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"synthetic-answer"}}]}`)
	}))
	defer server.Close()
	config.Classification = workloadOnlyConfig().Classification
	config.Model("classifier").BaseURL = server.URL + "/classify"
	config.Model(DefaultName).BaseURL = server.URL
	handler, err := NewWithOptions(config, options)
	if err != nil {
		t.Fatal(err)
	}

	defer handler.Close()
	key, err := options.Keys.IssueFor("alice", "desktop", 0, false)
	if err != nil {
		t.Fatal(err)
	}

	call := func(method, path, body, tag string) *httptest.ResponseRecorder {
		return sessionCall(handler, string(key), method, path, body, tag)
	}
	created := call("POST", "", `{}`, "")
	var chat conversation
	if json.Unmarshal(created.Body.Bytes(), &chat) != nil || chat.ID == "" {
		t.Fatal("missing session")
	}

	path, tag := "/"+chat.ID+"/turns", created.Header().Get("ETag")
	draftPath := "/" + chat.ID + "/draft"
	draft := call("PUT", draftPath, `{"user":"synthetic-first"}`, "*")
	var original sessionDraft
	if draft.Code != 200 || json.Unmarshal(draft.Body.Bytes(), &original) != nil || original.Revision == "" || calls.Load() != 0 {
		t.Fatal("saving a draft failed or dispatched a model")
	}

	if call("PUT", draftPath, `{"user":"other"}`, "*").Code != 412 ||
		call("POST", path, `{"id":"one","user":"synthetic-first","draft_revision":"stale"}`, tag).Code != 412 {
		t.Fatal("stale draft accepted")
	}

	first := string(planJSON(map[string]string{"id": "one", "user": original.User, "draft_revision": original.Revision}))
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- call("POST", path, first, tag) }()
	select {
	case <-started:
	case result := <-done:
		t.Fatalf("first turn never reached worker: %d %s", result.Code, result.Body.String())
	}

	duplicate := call("POST", path, first, tag)
	next := call("PUT", draftPath, `{"user":"next"}`, draft.Header().Get("ETag"))
	close(release)
	reply := <-done
	if duplicate.Code != 409 || reply.Code != 200 || !strings.Contains(reply.Body.String(), "synthetic-answer") {
		t.Fatalf("concurrent turn statuses %d and %d", duplicate.Code, reply.Code)
	}

	if retry := call("POST", path, first, tag); retry.Body.String() != reply.Body.String() || calls.Load() != 1 {
		t.Fatal("retry dispatched a second generation")
	}

	if call("POST", path, `{"id":"one","user":"changed"}`, tag).Code != 409 {
		t.Fatal("turn id accepted with new arguments")
	}

	var followup sessionDraft
	if next.Code != 200 || json.Unmarshal(next.Body.Bytes(), &followup) != nil || followup.User != "next" ||
		call("GET", draftPath, "", "").Body.String() != next.Body.String() || calls.Load() != 1 {
		t.Fatal("a concurrent draft edit was lost or auto-submitted")
	}

	secondBody := string(planJSON(map[string]string{"id": "two", "user": followup.User, "draft_revision": followup.Revision}))
	second := call("POST", path, secondBody, reply.Header().Get("ETag"))
	if call("GET", draftPath, "", "").Code != 404 {
		t.Fatal("submitted draft was not cleared")
	}

	if second.Code != 200 || call("POST", path, `{"id":"three","user":"more"}`, second.Header().Get("ETag")).Code != 502 {
		t.Fatal("unexpected continuation or truncated turn status")
	}

	late := call("POST", path, `{"id":"four","user":"last"}`, second.Header().Get("ETag"))
	if late.Code != 503 || strings.Contains(late.Body.String(), "late-reply") || calls.Load() != 4 {
		t.Fatal("stale key received a late result")
	}

	key = <-rotated
	result := call("GET", "/"+chat.ID, "", "")
	if json.Unmarshal(result.Body.Bytes(), &chat) != nil || len(chat.Turns) != 2 || strings.Contains(result.Body.String(), "late-reply") {
		t.Fatal("unexpected saved transcript")
	}
}

func openAISessionFixture(t *testing.T) (Config, Options, string, *atomic.Int32) {
	t.Helper()
	config, options := sessionFixture(t)
	config.ListenerAccess.Users["bob"] = append(config.ListenerAccess.Users["bob"], scopeChat)
	key, err := options.Keys.IssueFor("alice", "desktop", 0, false)
	if err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		data, _ := io.ReadAll(req.Body)
		if strings.Contains(string(data), "private-note") {
			t.Error("private memory sent to classifier or worker")
		}

		if req.Header.Get(sessionHeader) != "" || req.Header.Get("If-Match") != "" || req.Header.Get("Authorization") != "" ||
			strings.Contains(string(data), "previous_response_id") || strings.Contains(string(data), "pretend-owner") {
			t.Error("session or caller identity forwarded upstream")
		}

		if req.URL.Path == "/classify/"+ChatAPI {
			io.WriteString(out, `{"choices":[{"message":{"content":"{\"workload\":\"simple\"}"}}]}`)
			return
		}

		var body map[string]json.RawMessage
		if json.Unmarshal(data, &body) != nil || string(body["store"]) != "false" || !strings.Contains(string(data), "first-question") {
			t.Error("invalid session generation request")
		}

		if calls.Add(1) > 1 && !strings.Contains(string(data), "first-answer") {
			t.Error("prior answer absent from the assembled transcript")
		}

		switch req.URL.Path {
		case "/" + ResponsesAPI:
			if strings.Contains(string(data), "truncate") {
				io.WriteString(out, `{"status":"incomplete","output":[]}`)
				return
			}

			io.WriteString(out, `{"object":"response","id":"remote-id","status":"completed","output":[
				{"type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"first-","annotations":[]}]},
				{"type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"answer","annotations":[]}]}
			],"usage":{"input_tokens":5,"output_tokens":2,"total_tokens":7}}`)
		case "/" + ChatAPI:
			io.WriteString(out, `{"object":"chat.completion","id":"remote-chat","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"chat-answer"}}]}`)
		default:
			t.Error("unexpected model request")
		}
	}))
	t.Cleanup(server.Close)
	config.Classification = workloadOnlyConfig().Classification
	config.Model("classifier").BaseURL = server.URL + "/classify"
	config.Model(DefaultName).BaseURL = server.URL
	return config, options, string(key), &calls
}

func TestSessionOpenAI(t *testing.T) {
	config, options, alice, calls := openAISessionFixture(t)
	open := func() *Handler {
		t.Helper()
		handler, err := NewWithOptions(config, options)
		if err != nil {
			t.Fatal(err)
		}

		return handler
	}
	handler := open()
	t.Cleanup(func() { handler.Close() })
	created := sessionCall(handler, alice, "POST", "", `{}`, "")
	var chat conversation
	if json.Unmarshal(created.Body.Bytes(), &chat) != nil || chat.ID == "" {
		t.Fatal("missing session")
	}

	call := func(key, api, id, tag, input string, status int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest("POST", "/v1/"+api, strings.NewReader(input))
		req.Header.Set("Authorization", "Bearer "+key)
		if id != "" {
			req.Header.Set(sessionHeader, id)
		}

		if tag != "" {
			req.Header.Set("If-Match", tag)
		}

		out := httptest.NewRecorder()
		handler.ServeHTTP(out, req)
		if out.Code != status || strings.Contains(out.Body.String(), "remote-id") || status != 200 && strings.Contains(out.Body.String(), "first-answer") {
			t.Fatalf("unexpected session reply: %d (want %d) %s",
				out.Code,
				status,
				out.Body.String())
		}

		return out
	}
	issue := func(username string) string {
		t.Helper()
		key, err := options.Keys.IssueFor(username, "alternate", 0, false)
		if err != nil {
			t.Fatal(err)
		}

		return string(key)
	}
	bob, other, sibling := issue("bob"), issue("other"), issue("alice")
	tag := created.Header().Get("ETag")
	const start = `{"model":"llmgw","input":"first-question","user":"pretend-owner","store":true}`
	call(other, ResponsesAPI, chat.ID, tag, start, 403)
	call(bob, ResponsesAPI, chat.ID, tag, start, 404)
	call(alice, ResponsesAPI, chat.ID, "", start, 412)
	call(alice, ResponsesAPI, chat.ID, tag, `{"model":"llmgw","input":"no","store":false}`, 400)
	call(alice, ResponsesAPI, chat.ID, tag, `{"model":"llmgw","input":"no","stream":true}`, 400)
	call(alice, ResponsesAPI, chat.ID, tag, `{"model":"llmgw","input":"no","instructions":[{"role":"user"}]}`, 400)
	call(alice, ChatAPI, chat.ID, tag, `{"model":"llmgw","messages":[{"role":"assistant","content":"spoof"}]}`, 400)
	first := call(alice, ResponsesAPI, chat.ID, tag, start, 200)
	var result struct{ ID string }
	if json.Unmarshal(first.Body.Bytes(), &result) != nil || !strings.HasPrefix(result.ID, "resp_") || calls.Load() != 1 {
		t.Fatal("expected one generation with a local continuation ID")
	}

	if err := handler.Close(); err != nil {
		t.Fatal(err)
	}

	handler = open()
	next := string(planJSON(map[string]string{"model": ModelID, "input": "next", "previous_response_id": result.ID}))
	call(alice, ResponsesAPI, "", "", next, 400)
	call(bob, ResponsesAPI, chat.ID, "", next, 404)
	call(alice, ResponsesAPI, chat.ID, tag, next, 412)
	fork := sessionCall(handler, alice, "POST", "/"+chat.ID+"/fork", `{}`, first.Header().Get("ETag"))
	var branch conversation
	if json.Unmarshal(fork.Body.Bytes(), &branch) != nil || branch.ID == "" {
		t.Fatal("fork failed")
	}

	call(alice, ResponsesAPI, branch.ID, "", next, 404)
	call(alice, ResponsesAPI, chat.ID, "", strings.Replace(next, `"next"`, `"truncate"`, 1), 502)
	second := call(sibling, ResponsesAPI, chat.ID, "", next, 200)
	var continued struct{ ID string }
	if json.Unmarshal(second.Body.Bytes(), &continued) != nil || continued.ID == result.ID || continued.ID == "" {
		t.Fatal("response ID was not advanced")
	}

	call(alice, ResponsesAPI, chat.ID, "", next, 404)
	call(alice, ChatAPI, chat.ID, second.Header().Get("ETag"), `{"model":"llmgw","messages":[{"role":"user","content":"third"}]}`, 200)
	call(alice, ResponsesAPI, chat.ID, "", strings.Replace(next, result.ID, continued.ID, 1), 404)
	saved := sessionCall(handler, alice, "GET", "/"+chat.ID, "", "")
	if json.Unmarshal(saved.Body.Bytes(), &chat) != nil || len(chat.Turns) != 3 || chat.Turns[2].Assistant != "chat-answer" || calls.Load() != 4 {
		t.Fatal("unexpected session history or inference count")
	}
}

func TestSessionOpenAISDK(t *testing.T) {
	dir := os.Getenv("LLMGW_OPENAI_SDK_DIR")
	if dir == "" {
		t.Skip("set LLMGW_OPENAI_SDK_DIR to a directory with openai installed")
	}

	config, options, key, calls := openAISessionFixture(t)
	handler, err := NewWithOptions(config, options)
	if err != nil {
		t.Fatal(err)
	}

	defer handler.Close()
	listener := httptest.NewServer(handler)
	defer listener.Close()
	const script = `
const assert = require('node:assert/strict');
const { OpenAI } = require('openai');
const client = new OpenAI({baseURL:process.argv[1], apiKey:process.env.FIXTURE_KEY, maxRetries:0});
(async () => {
  const created = await fetch(process.argv[1]+'/sessions', {method:'POST', headers:{Authorization:'Bearer '+process.env.FIXTURE_KEY}, body:'{}'});
  assert.equal(created.status, 201);
  const session = await created.json();
  const headers = {'X-LLMGW-Session':session.id};
  const first = await client.responses.create({model:'llmgw',input:'first-question'}, {headers:{...headers,'If-Match':created.headers.get('etag')}});
  assert.match(first.id, /^resp_/);
  assert.equal(first.output_text,'first-answer');
  assert.equal(first.usage.total_tokens,7);
  const request = {model:'llmgw',input:'next',previous_response_id:first.id};
  await assert.rejects(client.responses.create(request), error => error.status === 400);
  const next = await client.responses.create(request, {headers}).withResponse();
  assert.equal(next.data.previous_response_id,first.id);
  assert.notEqual(next.data.id,first.id);
  const chat = await client.chat.completions.create({model:'llmgw',messages:[{role:'user',content:'third'}]}, {headers:{...headers,'If-Match':next.response.headers.get('etag')}});
  assert.equal(chat.choices[0].message.content,'chat-answer');
})().catch(error => { console.error(error.name, error.status, error.message); process.exitCode = 1; });`
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, "node", "-e", script, listener.URL+"/v1")
	command.Dir = dir
	command.Env = []string{"SystemRoot=" + os.Getenv("SystemRoot"), "FIXTURE_KEY=" + key}
	if output, err := command.CombinedOutput(); err != nil || calls.Load() != 3 {
		t.Fatalf("OpenAI session SDK check failed: %v\n%s",
			err,
			output)
	}
}

func TestSessions(t *testing.T) {
	config, options := sessionFixture(t)
	if _, err := NewWithOptions(config, Options{Keys: options.Keys}); err == nil {
		t.Fatal("opened sessions without the independent assistant vault")
	}

	open := func() *Handler {
		t.Helper()
		handler, err := NewWithOptions(config, options)
		if err != nil {
			t.Fatal(err)
		}

		return handler
	}
	handler := open()
	issue := func(user string, rotate bool) string {
		t.Helper()
		token, err := options.Keys.IssueFor(user, "device", 0, rotate)
		if err != nil {
			t.Fatal(err)
		}

		return string(token)
	}
	alice, bob, other := issue("alice", false), issue("bob", false), issue("other", false)
	call := func(token, method, path, body, tag string, want int) *httptest.ResponseRecorder {
		t.Helper()
		out := sessionCall(handler, token, method, path, body, tag)
		if out.Code != want || strings.Contains(out.Body.String(), `"owner"`) {
			t.Fatalf("%s %s: got %d, want %d", method, path, out.Code, want)
		}

		return out
	}
	call(other, "GET", "", "", "", 403)
	created := call(alice, "POST", "", `{"title":"synthetic-private"}`, "", 201)
	var chat conversation
	if json.Unmarshal(created.Body.Bytes(), &chat) != nil || chat.ID == "" || chat.Expires.Sub(chat.Updated) != time.Hour {
		t.Fatal("invalid session receipt")
	}

	path, tag := "/"+chat.ID, created.Header().Get("ETag")
	if _, err := NewWithOptions(config, options); err == nil {
		t.Fatal("concurrent listener opened the same session state")
	}

	backup := filepath.Join(t.TempDir(), "sessions")
	if err := config.Sessions.Backup(options.Assistant, backup); err != nil {
		t.Fatal(err)
	}

	preview, _, count, err := config.Sessions.Restore(options.Assistant, backup, "", "")
	if err != nil || count != 1 {
		t.Fatal("online backup or preview failed")
	}

	if _, _, _, err := config.Sessions.Restore(options.Assistant, backup, preview, backup+".old"); err == nil {
		t.Fatal("restore replaced live session data")
	}

	if data, err := os.ReadFile(config.AssistantVault.AssistantStatePath()); err != nil || strings.Contains(string(data), "synthetic-private") {
		t.Fatal("session metadata was not encrypted")
	}

	call(bob, "GET", path, "", "", 404)
	call(bob, "DELETE", path, "", tag, 404)
	draft := call(alice, "PUT", path+"/draft", `{"user":"unsubmitted"}`, "*", 200)
	call(bob, "GET", path+"/draft", "", "", 404)
	if strings.Contains(call(alice, "GET", path, "", "", 200).Body.String(), "unsubmitted") {
		t.Fatal("draft leaked into transcript")
	}

	if strings.Contains(call(bob, "GET", "", "", "", 200).Body.String(), chat.ID) {
		t.Fatal("cross-owner session listing")
	}

	call(alice, "POST", "", `{"title":"`+strings.Repeat("x", 4096)+`"}`, "", 507)
	if err := handler.Close(); err != nil {
		t.Fatal(err)
	}

	handler = open()
	defer handler.Close()
	alice = issue("alice", true)
	call(alice, "GET", path, "", "", 200)
	if !strings.Contains(call(alice, "POST", "/search", `{"query":"PRIVATE"}`, "", 200).Body.String(), chat.ID) {
		t.Fatal("private search failed")
	}

	updated := call(alice, "PATCH", path, `{"pinned":true,"archived":true}`, tag, 200)
	call(alice, "DELETE", path, "", tag, 412)
	tag = updated.Header().Get("ETag")
	fork := call(alice, "POST", path+"/fork", `{}`, tag, 201)
	var copyChat conversation
	if json.Unmarshal(fork.Body.Bytes(), &copyChat) != nil || copyChat.ID == "" {
		t.Fatal("invalid fork")
	}

	call(alice, "GET", "/"+copyChat.ID+"/draft", "", "", 404)
	call(alice, "GET", path+"/draft", "", "", 200)
	call(alice, "DELETE", path+"/draft", "", draft.Header().Get("ETag"), 204)
	call(alice, "DELETE", path, "", tag, 204)
	call(alice, "GET", path, "", "", 404)
	if err := options.Keys.DeleteFor("alice", "device"); err != nil {
		t.Fatal(err)
	}

	if strings.Contains(call(issue("alice", false), "GET", "", "", "", 200).Body.String(), "synthetic-private") {
		t.Fatal("reused username inherited a conversation")
	}
}
