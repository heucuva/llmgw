package gateway

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestMemoryNotes(t *testing.T) {
	config, options, alice, calls := openAISessionFixture(t)
	config.Sessions.Memory = &MemoryPolicy{MaxNotes: 2, MaxBytes: 14}
	config.ListenerAccess.Users["alice"] = append(config.ListenerAccess.Users["alice"], scopeMemoryRead, scopeMemoryWrite)
	config.ListenerAccess.Users["bob"] = []string{scopeMemoryRead, scopeMemoryWrite}
	config.ListenerAccess.Users["reader"] = []string{scopeMemoryRead}
	config.ListenerAccess.Users["writer"] = []string{scopeMemoryWrite}
	handler, err := NewWithOptions(config, options)
	if err != nil {
		t.Fatal(err)
	}

	defer handler.Close()
	issue := func(user, name string, rotate bool) string {
		t.Helper()
		key, err := options.Keys.IssueFor(user, name, 0, rotate)
		if err != nil {
			t.Fatal(err)
		}

		return string(key)
	}
	call := func(token, method, suffix, body, tag string, status int) *httptest.ResponseRecorder {
		t.Helper()
		out := assistantCall(handler, token, method, "/v1/memory/notes"+suffix, body, tag)
		if out.Code != status || out.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s %s: got %d, want %d: %s",
				method,
				suffix,
				out.Code,
				status,
				out.Body.String())
		}

		return out
	}
	const original = `{"text":"private-note"}`
	call(issue("other", "client", false), "GET", "", "", "", 403)
	call(issue("reader", "client", false), "POST", "", original, "", 403)
	call(issue("writer", "client", false), "POST", "", original, "", 403)
	call(alice, "POST", "", `{"text":" "}`, "", 400)
	call(alice, "POST", "", `{"text":"x","owner":"bob"}`, "", 400)
	call(alice, "POST", "/search", `{"query":" "}`, "", 400)
	created := call(alice, "POST", "", original, "", 201)
	var note memoryNote
	if json.Unmarshal(created.Body.Bytes(), &note) != nil || note.ID == "" || note.Text != "private-note" ||
		created.Header().Get("Location") != "/v1/memory/notes/"+note.ID || strings.Contains(created.Body.String(), "alice") {
		t.Fatal("invalid memory note representation")
	}

	path, tag := "/"+note.ID, created.Header().Get("ETag")
	sibling := issue("alice", "mobile", false)
	bob := issue("bob", "mobile", false)
	call(bob, "GET", path, "", "", 404)
	call(bob, "PUT", path, original, tag, 404)
	call(bob, "DELETE", path, "", tag, 404)
	const query = `{"query":"PrIvAtE"}`
	if found := call(bob, "POST", "/search", query, "", 200); strings.Contains(found.Body.String(), note.ID) {
		t.Fatal("foreign note matched search")
	}

	for _, result := range []*httptest.ResponseRecorder{call(sibling, "GET", "", "", "", 200), call(sibling, "POST", "/search", query, "", 200)} {
		if !strings.Contains(result.Body.String(), note.ID) || strings.Contains(result.Body.String(), "private-note") {
			t.Fatal("expected only owner metadata")
		}
	}

	call(alice, "POST", "", `{"text":"\u20ac"}`, "", 507)
	call(alice, "POST", "", `{"text":"\u00e9"}`, "", 201)
	call(alice, "POST", "", `{"text":"x"}`, "", 507)
	call(alice, "PUT", path, `{"text":"private-note!"}`, tag, 507)
	call(bob, "POST", "", original, "", 201)
	if read := call(sibling, "GET", path, "", "", 200); read.Header().Get("ETag") != tag || !strings.Contains(read.Body.String(), "private-note") {
		t.Fatal("quota failure changed a note")
	}

	if calls.Load() != 0 {
		t.Fatal("note operation invoked inference")
	}

	createdChat := sessionCall(handler, alice, "POST", "", `{}`, "")
	var chat conversation
	if json.Unmarshal(createdChat.Body.Bytes(), &chat) != nil || chat.ID == "" {
		t.Fatal("session creation failed")
	}

	turn := sessionCall(handler, alice, "POST", "/"+chat.ID+"/turns", `{"id":"send","user":"first-question"}`, createdChat.Header().Get("ETag"))
	if turn.Code != 200 || calls.Load() != 1 || strings.Contains(turn.Body.String(), "private-note") ||
		strings.Contains(sessionCall(handler, alice, "POST", "/search", query, "").Body.String(), chat.ID) {
		t.Fatal("notes crossed the session boundary")
	}

	if result := call(alice, "POST", "/search", `{"query":"first"}`, "", 200); !strings.Contains(result.Body.String(), `"data":[]`) {
		t.Fatal("session text became a note")
	}

	alice = issue("alice", "desktop", true)
	call(alice, "PUT", path, original, "", 412)
	updated := call(alice, "PUT", path, `{"text":"corrected"}`, tag, 200)
	current := updated.Header().Get("ETag")
	if current == tag || !strings.Contains(updated.Body.String(), "corrected") ||
		strings.Contains(call(alice, "POST", "/search", query, "", 200).Body.String(), note.ID) {
		t.Fatal("correction did not replace the searchable note")
	}

	call(sibling, "PUT", path, original, tag, 412)
	call(sibling, "DELETE", path, "", tag, 412)
	call(sibling, "DELETE", path, "", current, 204)
	call(alice, "GET", path, "", "", 404)
	call(alice, "POST", "", original, "", 201)
}

func TestMemoryRecallRanking(t *testing.T) {
	now := time.Now().UTC()
	index := sessionIndex{Notes: make(map[string]storedNote)}
	add := func(id, text string, updated time.Time) {
		index.Notes[id] = storedNote{Owner: "owner", Username: "alice", Note: memoryNote{
			ID: id, Text: text, Updated: updated, Recall: true,
		}}
	}
	add("best", "A-b", now.Add(-time.Hour))
	add("long", "a a a", now)
	add("short", "\u00c9", now.Add(-time.Minute))
	add("also", "b", now.Add(-time.Minute))
	add("partial", "abc", now)
	terms := map[string]bool{"a": true, "b": true, "\u00e9": true}
	limits := MemoryRecallPolicy{MaxResults: 2, MaxBytes: 20}
	hits := index.recallNotes("owner", "alice", terms, limits)
	if len(hits) != 2 || hits[0].ID != "best" || hits[1].ID != "long" || !slices.Equal(hits[1].MatchedTerms, []string{"a"}) {
		t.Fatal("distinct-word ranking, recency or result cap was not respected", hits)
	}

	limits.MaxResults, limits.MaxBytes = 5, 5
	hits = index.recallNotes("owner", "alice", terms, limits)
	if len(hits) != 2 || hits[0].ID != "best" || hits[1].ID != "also" {
		t.Fatal("expected ID tie-break, skipping oversized notes and counting UTF-8 bytes", hits)
	}

	limits.MaxBytes++
	hits = index.recallNotes("owner", "alice", terms, limits)
	if len(hits) != 3 || hits[2].Text != "\u00c9" || !slices.Equal(hits[2].MatchedTerms, []string{"\u00e9"}) {
		t.Fatal("whole Unicode note did not fit at the exact budget", hits)
	}
}

func TestMemoryRecall(t *testing.T) {
	fixture := newLibraryFixture(t, scopeMemoryRead, scopeMemoryWrite)
	users := fixture.config.ListenerAccess.Users
	users["alice"] = append(users["alice"], scopeMemoryRecall)
	users["bob"] = []string{scopeMemoryRead, scopeMemoryRecall}
	users["writer"] = []string{scopeMemoryRead, scopeMemoryWrite}
	users["only"] = []string{scopeMemoryRecall}
	memory := &MemoryPolicy{MaxNotes: 4, MaxBytes: 128}
	fixture.config.Sessions.Memory = memory
	alice := fixture.issue("alice", "desktop", false)
	sibling := fixture.issue("alice", "mobile", false)
	bob := fixture.issue("bob", "desktop", false)
	writer := fixture.issue("writer", "desktop", false)
	only := fixture.issue("only", "desktop", false)
	request := fixture.request
	const (
		notes  = "/v1/memory/notes"
		recall = notes + "/recall"
		query  = `{"query":"METRIC reports reports"}`
		marked = `{"text":"Metric reports","recall":true}`
	)
	stop := fixture.start()
	request(alice, "POST", notes, marked, "", 403)
	request(alice, "POST", notes, `{"text":"metric reports omitted"}`, "", 201)
	stop()

	for _, invalid := range []MemoryRecallPolicy{{MaxResults: 1}, {MaxBytes: 1}, {MaxResults: 5, MaxBytes: 1}, {MaxResults: 1, MaxBytes: 129}} {
		memory.Recall = &invalid
		if fixture.config.Validate() == nil {
			t.Fatal("accepted invalid recall limits")
		}
	}

	memory.Recall = &MemoryRecallPolicy{MaxResults: 3, MaxBytes: 64}
	for _, ext := range []string{".json", ".yaml"} {
		path := filepath.Join(t.TempDir(), "recall"+ext)
		fixture.config.ExplicitDefaults = ext == ".yaml"
		if err := fixture.config.Save(path); err != nil {
			t.Fatal(err)
		}

		config, err := Load(path)
		if err != nil || config.Sessions == nil || config.Sessions.Memory == nil || config.Sessions.Memory.Recall == nil ||
			*config.Sessions.Memory.Recall != *memory.Recall {
			t.Fatal("lost memory recall limits", err)
		}
	}

	stop = fixture.start()
	request(writer, "POST", notes, marked, "", 403)
	request(writer, "POST", recall, query, "", 403)
	request(only, "POST", recall, query, "", 403)
	request(bob, "POST", notes, marked, "", 403)
	for _, header := range []string{"Origin", "X-Forwarded-For", "Sec-Fetch-Site"} {
		request(alice, "POST", notes, marked, "", 403, header)
		request(alice, "POST", recall, query, "", 403, header)
	}

	request(alice, "POST", recall+"?q=metric", query, "", 403)
	request(alice, "POST", recall, `{"query":"..."}`, "", 400)
	request(alice, "POST", recall, `{"query":"metric","owner":"bob"}`, "", 400)
	request(alice, "POST", notes, `{"text":"metric","recall":false,"recall":true}`, "", 400)
	_, header := request(alice, "POST", notes, marked, "", 201)
	path, tag := header.Get("Location"), header.Get("ETag")
	stop()
	fixture.start()
	checkEmpty := func(key string) {
		t.Helper()
		if data, _ := request(key, "POST", recall, query, "", 200); !strings.Contains(data, `"data":[]`) {
			t.Fatal("unexpected recall result", data)
		}
	}
	checkEmpty(bob)
	data, _ := request(sibling, "POST", recall, query, "", 200)
	var result struct {
		Data []noteMatch `json:"data"`
	}
	if json.Unmarshal([]byte(data), &result) != nil || len(result.Data) != 1 {
		t.Fatal("expected only the opted-in note after restart", data)
	}

	hit := result.Data[0]
	if hit.Text != "Metric reports" || path != notes+"/"+hit.ID || tag != `"`+hit.Revision+`"` ||
		!slices.Equal(hit.MatchedTerms, []string{"metric", "reports"}) || strings.Contains(data, "alice") {
		t.Fatal("incorrect recall citation or explanation", data)
	}

	const fragment = `{"query":"port"}`
	if data, _ := request(alice, "POST", recall, fragment, "", 200); !strings.Contains(data, `"data":[]`) {
		t.Fatal("recall matched a word fragment")
	}

	if data, _ := request(alice, "POST", notes+"/search", fragment, "", 200); !strings.Contains(data, hit.ID) || strings.Contains(data, hit.Text) {
		t.Fatal("substring search no longer returned metadata only")
	}

	_, replaced := request(alice, "PUT", path, `{"text":"metric"}`, tag, 200)
	request(alice, "PUT", path, marked, tag, 412)
	checkEmpty(sibling)
	_, opted := request(alice, "PUT", path, marked, replaced.Get("ETag"), 200)
	if data, _ := request(sibling, "POST", recall, query, "", 200); !strings.Contains(data, opted.Get("ETag")) || strings.Contains(data, tag) {
		t.Fatal("recall did not cite the newly approved revision")
	}

	request(sibling, "DELETE", path, "", opted.Get("ETag"), 204)
	checkEmpty(alice)
}

func TestMemoryRetention(t *testing.T) {
	config, options := sessionFixture(t)
	config.ListenerAccess.Users["alice"] = append(config.ListenerAccess.Users["alice"], scopeMemoryRead, scopeMemoryWrite)
	policy := &MemoryPolicy{MaxNotes: 3, MaxBytes: 200}
	for _, invalid := range []MemoryPolicy{{MaxNotes: 1}, {MaxBytes: 100}, {MaxNotes: 1, MaxBytes: config.Sessions.QuotaBytes + 1}} {
		config.Sessions.Memory = &invalid
		if config.Validate() == nil {
			t.Fatal("accepted invalid memory limits")
		}
	}

	config.Sessions.Memory = policy
	for _, ext := range []string{".json", ".yaml"} {
		for _, explicit := range []bool{false, true} {
			path := filepath.Join(t.TempDir(), "memory"+ext)
			config.ExplicitDefaults = explicit
			if err := config.Save(path); err != nil {
				t.Fatal(err)
			}

			loaded, err := Load(path)
			if err != nil || loaded.Sessions == nil || loaded.Sessions.Memory == nil || *loaded.Sessions.Memory != *policy {
				t.Fatalf("lost memory limits in %s profile: %v",
					ext,
					err)
			}
		}
	}

	open := func() *Handler {
		t.Helper()
		handler, err := NewWithOptions(config, options)
		if err != nil {
			t.Fatal(err)
		}

		return handler
	}
	key, err := options.Keys.IssueFor("alice", "only", 0, false)
	if err != nil {
		t.Fatal(err)
	}

	handler := open()
	t.Cleanup(func() { handler.Close() })
	created := assistantCall(handler, string(key), "POST", "/v1/memory/notes", `{"text":"private-note"}`, "")
	path, tag := created.Header().Get("Location"), created.Header().Get("ETag")
	if created.Code != 201 || path == "" || handler.Close() != nil {
		t.Fatal("could not persist memory")
	}

	config.Sessions.Memory = nil
	handler = open()
	if assistantCall(handler, string(key), "GET", path, "", "").Code != 404 || sessionCall(handler, string(key), "POST", "", `{}`, "").Code != 201 {
		t.Fatal("disabling memory exposed notes or prevented normal session writes")
	}

	archive := filepath.Join(t.TempDir(), "archive")
	if err := config.Sessions.Backup(options.Assistant, archive); err != nil {
		t.Fatal(err)
	}

	for _, file := range []string{archive, config.AssistantVault.AssistantStatePath()} {
		if data, err := os.ReadFile(file); err != nil || strings.Contains(string(data), "private-note") {
			t.Fatal("missing or unencrypted assistant state")
		}
	}

	if err := handler.Close(); err != nil {
		t.Fatal(err)
	}

	config.Sessions.Memory = &MemoryPolicy{MaxNotes: 1, MaxBytes: 2}
	handler = open()
	if assistantCall(handler, string(key), "GET", path, "", "").Header().Get("ETag") != tag ||
		assistantCall(handler, string(key), "DELETE", path, "", tag).Code != 204 || handler.Close() != nil {
		t.Fatal("lower limits prevented access or deletion")
	}

	preview, err := config.Sessions.RestoreState(options.Assistant, archive, "", "")
	if err != nil || preview.Applied || preview.Notes != 1 || preview.Sessions != 1 || !preview.Replacing {
		t.Fatal("restore preview did not report both collections")
	}

	if result, err := config.Sessions.RestoreState(options.Assistant, archive, preview.Revision, archive+".old"); err != nil || !result.Applied || result.Notes != 1 {
		t.Fatal("reviewed note restore failed")
	}

	handler = open()
	if read := assistantCall(handler, string(key), "GET", path, "", ""); !strings.Contains(read.Body.String(), "private-note") {
		t.Fatal("disabled backup lost private note")
	}

	if err := options.Keys.DeleteFor("alice", "only"); err != nil {
		t.Fatal(err)
	}

	newKey, err := options.Keys.IssueFor("alice", "only", 0, false)
	if err != nil || handler.Close() != nil {
		t.Fatal("could not reissue username")
	}

	items, err := config.RelinkSession(options.Assistant, options.Keys, "alice", "", "")
	if err != nil || len(items) != 1 {
		t.Fatal("expected only the former conversation in recovery")
	}

	if _, err := config.RelinkSession(options.Assistant, options.Keys, "alice", items[0].ID, items[0].Revision); err != nil {
		t.Fatal(err)
	}

	handler = open()
	if sessionCall(handler, string(newKey), "GET", "/"+items[0].ID, "", "").Code != 200 ||
		assistantCall(handler, string(newKey), "GET", path, "", "").Code != 404 ||
		assistantCall(handler, string(newKey), "POST", "/v1/memory/notes", `{"text":"ok"}`, "").Code != 201 {
		t.Fatal("session relink transferred a note or its allowance to the new owner")
	}
}
