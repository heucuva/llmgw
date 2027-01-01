package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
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

	memory.Recall = &MemoryRecallPolicy{MaxResults: 3, MaxBytes: 64, AllowAttach: true}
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

func TestMemoryEvidence(t *testing.T) {
	fixture := newLibraryFixture(t, scopeMemoryRead, scopeMemoryWrite)
	config := &fixture.config
	users := config.ListenerAccess.Users
	users["alice"] = append(users["alice"], scopeMemoryEvidence, scopeMemoryRecall)
	users["bob"] = append(users["bob"], scopeMemoryEvidence)
	users["writer"] = []string{scopeMemoryRead, scopeMemoryWrite}
	config.Sessions.QuotaBytes = 16384
	memory := &MemoryPolicy{MaxNotes: 4, MaxBytes: 128, Recall: &MemoryRecallPolicy{MaxResults: 2, MaxBytes: 64}}
	config.Sessions.Memory = memory
	for _, invalid := range []MemoryEvidencePolicy{{MaxBytes: 20}, {MaxRevisions: 1}, {MaxRevisions: 1, MaxBytes: 16385}} {
		memory.Evidence = &invalid
		if config.Validate() == nil {
			t.Fatal("accepted invalid memory evidence limits")
		}
	}

	limits := &MemoryEvidencePolicy{MaxRevisions: 2, MaxBytes: 128}
	memory.Evidence = limits
	for _, ext := range []string{".json", ".yaml"} {
		path := filepath.Join(t.TempDir(), "evidence"+ext)
		config.ExplicitDefaults = ext == ".yaml"
		if err := config.Save(path); err != nil {
			t.Fatal(err)
		}

		loaded, err := Load(path)
		if err != nil || loaded.Sessions == nil || loaded.Sessions.Memory == nil || loaded.Sessions.Memory.Evidence == nil ||
			*loaded.Sessions.Memory.Evidence != *limits {
			t.Fatal("lost memory evidence limits", err)
		}
	}

	alice := fixture.issue("alice", "desktop", false)
	sibling := fixture.issue("alice", "mobile", false)
	bob := fixture.issue("bob", "desktop", false)
	writer := fixture.issue("writer", "desktop", false)
	request := fixture.request
	stop := fixture.start()
	const (
		notes   = "/v1/memory/notes"
		enroll  = `{"text":"first","sources":[{"label":"manual","locator":"page 12","quote":"secret excerpt"}]}`
		correct = `{"text":"second","sources":[]}`
		current = `{"text":"current","recall":true,"sources":[{"label":"secret report"}]}`
	)
	for _, invalid := range []string{`null`, `[{"label":" "}]`, `[{"label":"x","fetch":true}]`} {
		request(alice, "POST", notes, `{"text":"bad","sources":`+invalid+`}`, "", 400)
	}

	request(writer, "POST", notes, enroll, "", 403)
	request(alice, "POST", notes, enroll, "", 403, "Origin")
	_, created := request(alice, "POST", notes, `{"text":"before opt-in"}`, "", 201)
	path, tag := created.Get("Location"), created.Get("ETag")
	review := path + "/evidence"
	request(alice, "GET", review, "", "", 404)
	_, first := request(alice, "PUT", path, enroll, tag, 200)
	tag = first.Get("ETag")
	if data, _ := request(alice, "GET", review, "", "", 200); !strings.Contains(data, `"history":[]`) {
		t.Fatal("enrollment retained a revision from before opt-in")
	}

	request(bob, "GET", review, "", "", 404)
	request(bob, "DELETE", review, "", tag, 404)
	request(alice, "GET", review+"?q=x", "", "", 403)
	request(alice, "GET", review, "", "", 403, "X-Forwarded-For")
	request(alice, "PUT", path, correct, tag, 403, "Sec-Fetch-Site")
	request(alice, "PUT", path, `{"text":"silent edit"}`, tag, 409)
	_, second := request(alice, "PUT", path, correct, tag, 200)
	request(alice, "DELETE", review, "", tag, 412)
	_, latest := request(alice, "PUT", path, current, second.Get("ETag"), 200)
	tag = latest.Get("ETag")
	stop()
	archive := filepath.Join(t.TempDir(), "evidence.enc")
	if err := config.Sessions.Backup(fixture.options.Assistant, archive); err != nil {
		t.Fatal(err)
	}

	originalScopes := users["alice"]
	users["alice"] = []string{scopeMemoryRead, scopeMemoryWrite}
	stop = fixture.start()
	request(alice, "GET", path, "", "", 200)
	request(alice, "GET", review, "", "", 403)
	request(alice, "PUT", path, correct, tag, 403)
	request(alice, "DELETE", path, "", tag, 403)
	request(alice, "DELETE", review, "", tag, 403)
	stop()
	users["alice"] = originalScopes
	stop = fixture.start()
	data, header := request(sibling, "GET", review, "", "", 200)
	var result noteEvidence
	if json.Unmarshal([]byte(data), &result) != nil || header.Get("ETag") != tag || len(result.Sources) != 1 ||
		result.Sources[0].Label != "secret report" || len(result.History) != 2 || result.History[0].Text != "second" ||
		len(result.History[0].Sources) != 0 || result.History[1].Text != "first" || len(result.History[1].Sources) != 1 ||
		result.History[1].Sources[0].Quote != "secret excerpt" || result.History[1].Sources[0].Locator != "page 12" ||
		`"`+result.History[1].Revision+`"` != first.Get("ETag") || strings.Contains(data, "before opt-in") {
		t.Fatal("incorrect evidence or correction order", data)
	}

	read, _ := request(alice, "GET", path, "", "", 200)
	recalled, _ := request(alice, "POST", notes+"/recall", `{"query":"current"}`, "", 200)
	if strings.Contains(read+recalled, "secret") || strings.Contains(read+recalled, "second") || !strings.Contains(recalled, "current") {
		t.Fatal("ordinary reads or recall exposed evidence or lost the current note")
	}

	if found, _ := request(alice, "POST", notes+"/search", `{"query":"first"}`, "", 200); !strings.Contains(found, `"data":[]`) {
		t.Fatal("superseded text still matched search")
	}

	_, updated := request(alice, "PUT", path, `{"text":"next","sources":[]}`, tag, 200)
	if data, _ := request(alice, "GET", review, "", "", 200); strings.Contains(data, "secret excerpt") || !strings.Contains(data, "secret report") {
		t.Fatal("history did not trim the oldest revision")
	}

	request(alice, "DELETE", path, "", updated.Get("ETag"), 204)
	request(alice, "GET", review, "", "", 404)
	stop()
	preview, err := config.Sessions.RestoreState(fixture.options.Assistant, archive, "", "")
	if err != nil {
		t.Fatal(err)
	}

	if restored, err := config.Sessions.RestoreState(fixture.options.Assistant, archive, preview.Revision, archive+".old"); err != nil || !restored.Applied {
		t.Fatal("restore evidence", err)
	}

	memory.Evidence = nil
	stop = fixture.start()
	request(alice, "GET", review, "", "", 403)
	request(alice, "PUT", path, correct, tag, 403)
	request(alice, "DELETE", review, "", tag, 403, "Origin")
	request(alice, "DELETE", path, "", tag, 403, "Forwarded")
	purged, ordinary := request(sibling, "DELETE", review, "", tag, 200)
	if ordinary.Get("ETag") == tag || !strings.Contains(purged, `"text":"current"`) || strings.Contains(purged, "recall") {
		t.Fatal("purge failed to preserve current text with a fresh, unmarked revision")
	}

	stop()
	memory.Evidence = limits
	fixture.start()
	request(alice, "GET", review, "", "", 404)
	request(alice, "PUT", path, `{"text":"ordinary"}`, ordinary.Get("ETag"), 200)
}

func TestMemoryEvidenceQuota(t *testing.T) {
	fixture := newLibraryFixture(t, scopeMemoryRead, scopeMemoryWrite)
	config := &fixture.config
	for _, user := range []string{"alice", "bob"} {
		config.ListenerAccess.Users[user] = append(config.ListenerAccess.Users[user], scopeMemoryEvidence)
	}

	config.Sessions.Memory = &MemoryPolicy{MaxNotes: 3, MaxBytes: 64, Evidence: &MemoryEvidencePolicy{MaxRevisions: 1, MaxBytes: 6}}
	alice := fixture.issue("alice", "desktop", false)
	bob := fixture.issue("bob", "desktop", false)
	fixture.start()
	request := fixture.request
	const notes = "/v1/memory/notes"
	const cited = `{"text":"ab","sources":[{"label":"\u00e9","locator":"1","quote":"x"}]}`
	request(bob, "POST", notes, cited, "", 201)
	_, created := request(alice, "POST", notes, cited, "", 201)
	path := created.Get("Location")
	_, changed := request(alice, "PUT", path, `{"text":"cd","sources":[]}`, created.Get("ETag"), 200)
	request(alice, "POST", notes, `{"text":"other","sources":[{"label":"x"}]}`, "", 507)
	request(alice, "PUT", path, `{"text":"ef","sources":[{"label":"12345"}]}`, changed.Get("ETag"), 507)
	data, review := request(alice, "GET", path+"/evidence", "", "", 200)
	if review.Get("ETag") != changed.Get("ETag") || !strings.Contains(data, `"text":"ab"`) || !strings.Contains(data, `"text":"cd"`) {
		t.Fatal("failed edit changed the current revision or pruned history")
	}

	request(alice, "PUT", path, cited, changed.Get("ETag"), 200)
}

func TestSessionTurnNotes(t *testing.T) {
	var calls atomic.Int32
	generated := make(chan string, 4)
	release := make(chan struct{})
	provider := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		calls.Add(1)
		body, _ := io.ReadAll(req.Body)
		if strings.Contains(string(body), "source-only") || strings.Contains(string(body), "prior-only") {
			t.Error("private evidence reached a model")
		}

		if req.URL.Path == "/classify/"+ChatAPI {
			io.WriteString(out, `{"choices":[{"message":{"content":"{\"workload\":\"simple\"}"}}]}`)
			return
		}

		generated <- string(body)
		if strings.Contains(string(body), "background-question") {
			select {
			case <-release:
			case <-req.Context().Done():
				return
			}
		}

		io.WriteString(out, `{"choices":[{"finish_reason":"stop","message":{"content":"answer"}}]}`)
	}))
	t.Cleanup(provider.Close)
	fixture := newLibraryFixture(t, scopeMemoryRead, scopeMemoryWrite)
	config := &fixture.config
	config.Classification = workloadOnlyConfig().Classification
	config.Model("classifier").BaseURL = provider.URL + "/classify"
	config.Model(DefaultName).BaseURL = provider.URL
	config.Sessions.MaxDetached = 1
	config.Sessions.QuotaBytes = 16384
	limits := &MemoryRecallPolicy{MaxResults: 2, MaxBytes: 25}
	config.Sessions.Memory = &MemoryPolicy{MaxNotes: 6, MaxBytes: 256, Recall: limits,
		Evidence: &MemoryEvidencePolicy{MaxRevisions: 1, MaxBytes: 128}}
	users := config.ListenerAccess.Users
	users["alice"] = append(users["alice"], scopeMemoryRecall, scopeMemoryAttach, scopeMemoryEvidence, scopeSessionDetach)
	users["bob"] = append(users["bob"], scopeMemoryRecall, scopeChat, scopeSessionRead, scopeSessionWrite)
	alice := fixture.issue("alice", "desktop", false)
	bob := fixture.issue("bob", "desktop", false)
	request := fixture.request
	stop := fixture.start()
	const notes = "/v1/memory/notes"
	create := func(key, text string, eligible bool) turnNoteReference {
		t.Helper()
		data, _ := request(key, "POST", notes, string(planJSON(map[string]any{"text": text, "recall": eligible})), "", 201)
		var ref turnNoteReference
		if json.Unmarshal([]byte(data), &ref) != nil || ref.ID == "" || ref.Revision == "" {
			t.Fatal("missing note reference")
		}

		return ref
	}
	_, original := request(alice, "POST", notes, `{"text":"prior-only","sources":[]}`, "", 201)
	corrected, _ := request(alice, "PUT", original.Get("Location"), `{"text":"private-alpha","recall":true,"sources":[{"label":"source-only"}]}`, original.Get("ETag"), 200)
	var first turnNoteReference
	if json.Unmarshal([]byte(corrected), &first) != nil || first.Revision == "" {
		t.Fatal("missing corrected note reference")
	}

	second := create(alice, "private-beta", true)
	large := create(alice, "private-larger", true)
	hidden := create(alice, "not approved", false)
	foreign := create(bob, "private-bob", true)
	data, created := request(alice, "POST", "/v1/sessions", `{}`, "", 201)
	var chat conversation
	if json.Unmarshal([]byte(data), &chat) != nil || chat.ID == "" {
		t.Fatal("missing conversation")
	}

	base, tag := "/v1/sessions/"+chat.ID, created.Get("ETag")
	turns := base + "/turns"
	send := func(refs ...turnNoteReference) string {
		return `{"id":"one","user":"question","allow_note_routing":true,"notes":` + string(planJSON(refs)) + `}`
	}
	input := send(first, second)
	request(alice, "POST", turns, input, tag, 403)
	stop()
	limits.AllowAttach = true
	stop = fixture.start()
	request(bob, "POST", turns, input, tag, 403)
	for _, header := range []string{"Origin", "X-Forwarded-For", "Sec-Fetch-Site"} {
		request(alice, "POST", turns, input, tag, 403, header)
	}

	request(alice, "POST", turns, strings.Replace(input, `"allow_note_routing":true,`, "", 1), tag, 400)
	request(alice, "POST", turns, strings.Replace(input, `"notes"`, `"queue":true,"detach":true,"notes"`, 1), tag, 400)
	request(alice, "POST", turns, send(first, first), tag, 400)
	request(alice, "POST", turns, send(first, foreign), tag, 404)
	request(alice, "POST", turns, send(first, hidden), tag, 404)
	request(alice, "POST", turns, send(first, turnNoteReference{ID: second.ID, Revision: "old"}), tag, 412)
	request(alice, "POST", turns, send(first, large), tag, 413)
	request(alice, "POST", turns, send(first, second, large), tag, 413)
	if calls.Load() != 0 {
		t.Fatal("rejected selection reached inference")
	}

	data, committed := request(alice, "POST", turns, input, tag, 200)
	upstream := <-generated
	var payload struct {
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	if json.Unmarshal([]byte(upstream), &payload) != nil || len(payload.Messages) != 1 || payload.Messages[0].Role != "user" ||
		!strings.Contains(payload.Messages[0].Content, `["private-alpha","private-beta"]`) ||
		!strings.HasSuffix(payload.Messages[0].Content, "question") || strings.Contains(upstream, first.ID) ||
		strings.Contains(upstream, first.Revision) || strings.Contains(upstream, "private-larger") {
		t.Fatal("unexpected upstream note data, order or role")
	}

	transcript, _ := request(alice, "GET", base, "", "", 200)
	if !strings.Contains(data, `"user":"question"`) || strings.Contains(transcript+data, "private-") ||
		strings.Contains(transcript+data, first.ID) || strings.Contains(transcript+data, "note_digests") {
		t.Fatal("turn persisted or returned private reference data")
	}

	before := calls.Load()
	stop()
	fixture.start()
	request(alice, "POST", turns, input, tag, 200)
	request(alice, "POST", turns, send(second, first), tag, 409)
	request(alice, "POST", turns, `{"id":"one","user":"question"}`, tag, 409)
	if calls.Load() != before {
		t.Fatal("turn retry called a provider")
	}

	_, next := request(alice, "POST", turns, `{"id":"two","user":"follow up"}`, committed.Get("ETag"), 200)
	if body := <-generated; strings.Contains(body, "private-") || !strings.Contains(body, "answer") {
		t.Fatal("later turn inherited note text or lost the completed answer")
	}

	detached := `{"id":"three","user":"background-question","detach":true,"allow_note_routing":true,"notes":` +
		string(planJSON([]turnNoteReference{second})) + `}`
	_, accepted := request(alice, "POST", turns, detached, next.Get("ETag"), 202)
	select {
	case body := <-generated:
		if !strings.Contains(body, "private-beta") || strings.Contains(body, "private-alpha") {
			t.Fatal("incorrect detached note selection")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("detached send did not start")
	}

	request(alice, "DELETE", notes+"/"+second.ID, "", `"`+second.Revision+`"`, 204)
	close(release)
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		status, _ := request(alice, "GET", base+"/task", "", "", 200)
		if strings.Contains(status, `"state":"completed"`) {
			break
		}

		if time.Now().After(deadline) {
			t.Fatal("detached snapshot did not commit", status)
		}
	}

	_, current := request(alice, "GET", accepted.Get("Location"), "", "", 200)
	request(alice, "POST", turns, detached, next.Get("ETag"), 200)
	request(alice, "PATCH", base, `{"reset":true}`, current.Get("ETag"), 200)
	request(alice, "GET", base, "", "", 200)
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
