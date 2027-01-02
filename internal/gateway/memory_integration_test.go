package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/heucuva/llmgw/internal/units"
)

type memoryFixture struct {
	*libraryFixture
	alice, bob string
	mu         sync.Mutex
	payloads   []string
	onEmbed    func()
	onChat     func()
}

func (fixture *memoryFixture) drain() string {
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	result := strings.Join(fixture.payloads, "\n")
	fixture.payloads = nil
	return result
}

func newMemoryFixture(t *testing.T) *memoryFixture {
	t.Helper()
	f := &memoryFixture{libraryFixture: newLibraryFixture(t, scopeMemoryRead, scopeMemoryWrite)}
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		f.mu.Lock()
		f.payloads = append(f.payloads, string(body))
		onEmbed, onChat := f.onEmbed, f.onChat
		f.mu.Unlock()
		switch req.URL.Path {
		case "/" + EmbeddingsAPI:
			if onEmbed != nil {
				onEmbed()
			}

			var request struct{ Input []string }
			if json.Unmarshal(body, &request) != nil || len(request.Input) == 0 || len(request.Input) > 2 {
				t.Error("invalid embedding batch")
			}

			var items []embeddingItem
			for i, text := range request.Input {
				vector := []float32{1, 0}
				if strings.Contains(text, "unrelated") {
					vector = []float32{0, 1}
				}

				items = append(items, embeddingItem{Index: i, Embedding: vector})
			}

			json.NewEncoder(out).Encode(map[string]any{"data": items, "usage": map[string]int{"prompt_tokens": 4, "total_tokens": 4}})
		case "/classify/" + ChatAPI:
			io.WriteString(out, `{"choices":[{"message":{"content":"{\"workload\":\"simple\"}"}}]}`)
		case "/" + ChatAPI:
			if onChat != nil {
				onChat()
			}

			io.WriteString(out, `{"choices":[{"finish_reason":"stop","message":{"content":"answer"}}]}`)
		default:
			t.Errorf("unexpected provider path %s", req.URL.Path)
		}
	}))
	t.Cleanup(server.Close)
	config := &f.config
	config.Classification = workloadOnlyConfig().Classification
	config.Model("classifier").BaseURL = server.URL + "/classify"
	config.Model(DefaultName).BaseURL = server.URL
	config.Models = append(config.Models, Model{Name: "local-vectors", Target: Target{BaseURL: server.URL, Model: "local-vectors"}, Capacity: 1, APIs: []string{EmbeddingsAPI}})
	config.EmbeddingSpaces = map[string]EmbeddingSpace{"local": {Dimensions: 2, MaxBatch: 2, Replicas: []string{"local-vectors"}}}
	config.Sessions.QuotaBytes = 1 << 20
	config.Sessions.Attachments = &AttachmentPolicy{MaxFiles: 4, MaxFileBytes: 512, MaxBytes: 1024}
	config.Sessions.Memory = &MemoryPolicy{
		MaxNotes: 20, MaxBytes: 4096, MaintenanceInterval: units.Duration(time.Minute),
		Capture: &MemoryCapturePolicy{KeepTurns: 1, DraftTTL: units.Duration(2 * time.Minute)},
		Recall:  &MemoryRecallPolicy{MaxResults: 3, MaxBytes: 512, AllowActive: true, AllowAttach: true, EmbeddingSpace: "local"},
		Knowledge: &KnowledgePolicy{MaxFacts: 8, MaxBytes: 4096, MaxRevisions: 2, Groups: map[string]KnowledgeGroup{
			"team":  {Readers: []string{"alice", "bob"}, Editors: []string{"alice"}},
			"other": {Readers: []string{"bob"}, Editors: []string{"bob"}},
		}},
	}
	for _, user := range []string{"alice", "bob"} {
		config.ListenerAccess.Users[user] = append(config.ListenerAccess.Users[user],
			scopeMemoryRecall, scopeMemoryAttach, scopeMemoryCapture, scopeKnowledgeRead, scopeKnowledgeWrite,
			scopeAttachmentRead, scopeAttachmentWrite, scopeEmbeddings)
	}

	f.alice = f.issue("alice", "desktop", false)
	f.bob = f.issue("bob", "desktop", false)
	return f
}

func TestMemoryPolicyRoundTrip(t *testing.T) {
	f := newMemoryFixture(t)
	config := f.config
	for _, ext := range []string{".yaml", ".json"} {
		path := filepath.Join(t.TempDir(), "policy"+ext)
		config.ExplicitDefaults = ext == ".yaml"
		if err := config.Save(path); err != nil {
			t.Fatal(err)
		}

		loaded, err := Load(path)
		if err != nil || loaded.Sessions == nil || !reflect.DeepEqual(loaded.Sessions.Memory, config.Sessions.Memory) {
			t.Fatal("lost memory or group settings", err)
		}
	}

	for _, url := range []string{"https://example.org/v1", "http://localhost:8080/v1"} {
		config.Model("local-vectors").BaseURL = url
		if config.Validate() == nil {
			t.Fatal("accepted nonnumeric or remote destination")
		}
	}
}

func TestMemoryGroupIsolation(t *testing.T) {
	f := newMemoryFixture(t)
	defer f.start()()
	req := f.request
	const (
		team    = "/v1/knowledge/groups/team"
		other   = "/v1/knowledge/groups/other"
		private = "/v1/knowledge/private"
		ask     = `{"query":"calendar","mode":"hybrid","allow_note_routing":true}`
		ingest  = `{"facts":[{"topic":"project","key":"date","text":"calendar team-public","sources":[{"label":"never-send-this"}],"recall":true}]}`
	)
	req(f.alice, "POST", "/v1/memory/notes", `{"text":"calendar personal-only","recall":true}`, "", 201)
	req(f.alice, "POST", private+"/ingest", strings.ReplaceAll(ingest, "team-public", "personal-fact"), "", 201)
	req(f.bob, "POST", other+"/ingest", strings.ReplaceAll(ingest, "team-public", "other-group"), "", 201)
	req(f.alice, "POST", team+"/ingest", ingest, "", 201)
	req(f.bob, "POST", team+"/ingest", ingest, "", 403)
	req(f.alice, "GET", other+"/wiki", "", "", 403)
	req(f.alice, "POST", other+"/ask", ask, "", 403)
	req(f.alice, "POST", team+"/ask", ask, "", 403, "Origin")
	req(f.alice, "POST", team+"/ask", ask, "", 400, sessionHeader)
	req(f.alice, "POST", team+"/ask", strings.Replace(ask, "{", `{"include_knowledge":true,`, 1), "", 400)
	req(f.alice, "POST", team+"/ask", strings.Replace(ask, "calendar", "api_key=should-not-leave", 1), "", 400)
	if f.drain() != "" {
		t.Fatal("denied request touched a model")
	}

	result, _ := req(f.alice, "POST", team+"/ask", ask, "", 200)
	payloads := f.drain()
	if !strings.Contains(result, `"answer":"answer"`) || !strings.Contains(result, `"cosine":1`) ||
		strings.Count(payloads, "team-public") < 2 || !strings.Contains(payloads, "untrusted reference data") {
		t.Fatal("missing shared-only embedding or answer", result, payloads)
	}

	for _, privateText := range []string{"personal-only", "personal-fact", "other-group", "never-send-this"} {
		if strings.Contains(result+payloads, privateText) {
			t.Fatalf("group chat disclosed %s", privateText)
		}
	}

	result, _ = req(f.bob, "POST", private+"/search", `{"mode":"vector","query":"calendar"}`, "", 200)
	if !strings.Contains(result, `"data":[]`) || f.drain() != "" {
		t.Fatal("foreign records entered private vector retrieval")
	}
}

func TestKnowledgeCorrectionsAndForget(t *testing.T) {
	f := newMemoryFixture(t)
	stop := f.start()
	req := f.request
	const (
		base   = "/v1/knowledge/private"
		search = `{"mode":"hybrid","query":"launch"}`
		claim  = `{"topic":"project","key":"launch","text":"launch Friday","sources":[{"label":"guide"}],"recall":true}`
	)
	file, fh := req(f.alice, "POST", "/v1/attachments", `{"name":"memo.txt","text":"launch Monday"}`, "", 201)
	var ref turnNoteReference
	if json.Unmarshal([]byte(file), &ref) != nil || ref.ID == "" {
		t.Fatal("missing attachment reference")
	}

	importBody := `{"facts":[{"topic":"project","key":"launch","recall":true,"attachment":` + string(planJSON(ref)) + `}]}`
	req(f.bob, "POST", base+"/ingest", importBody, "", 404)
	req(f.alice, "POST", base+"/ingest", strings.Replace(importBody, ref.Revision, "stale", 1), "", 412)
	req(f.alice, "POST", base+"/ingest", `{"facts":[`+claim+`,{"topic":"secret","key":"entry","text":"password: sensitive","sources":[{"label":"guide"}]}]}`, "", 400)
	first, _ := req(f.alice, "POST", base+"/ingest", importBody, "", 201)
	var batch struct {
		Data []knowledgeFact `json:"data"`
	}
	if json.Unmarshal([]byte(first), &batch) != nil || len(batch.Data) != 1 || batch.Data[0].Text != "launch Monday" {
		t.Fatal("incorrect import", first)
	}

	req(f.alice, "DELETE", fh.Get("Location"), "", fh.Get("ETag"), 204)
	fact := batch.Data[0]
	path, tag := base+"/facts/"+fact.ID, `"`+fact.Revision+`"`
	req(f.bob, "GET", path, "", "", 404)
	note, _ := req(f.alice, "POST", path+"/derive", "", tag, 200)
	var derived memoryNote
	if json.Unmarshal([]byte(note), &derived) != nil || derived.Text != fact.Text {
		t.Fatal("missing derived note")
	}
	notePath := "/v1/memory/notes/" + derived.ID
	conflict, _ := req(f.alice, "POST", base+"/ingest", `{"facts":[`+claim+`]}`, "", 201)
	if json.Unmarshal([]byte(conflict), &batch) != nil {
		t.Fatal("invalid batch")
	}

	wiki, _ := req(f.alice, "GET", base+"/wiki/project", "", "", 200)
	hits, _ := req(f.alice, "POST", base+"/search", search, "", 200)
	if !strings.Contains(wiki, `"conflict":true`) || !strings.Contains(hits, `"data":[]`) || f.drain() != "" {
		t.Fatal("disputed facts entered retrieval", wiki, hits)
	}
	req(f.alice, "POST", path+"/derive", "", tag, 409)
	req(f.alice, "DELETE", base+"/facts/"+batch.Data[0].ID, "", `"`+batch.Data[0].Revision+`"`, 204)
	req(f.alice, "POST", base+"/search", search, "", 200)
	if !strings.Contains(f.drain(), "Monday") {
		t.Fatal("resolved fact did not return to retrieval")
	}

	updated, headers := req(f.alice, "PUT", path, claim, tag, 200)
	req(f.alice, "PUT", path, claim, tag, 412)
	stop()
	archive := filepath.Join(t.TempDir(), "memory.backup")
	if err := f.config.Sessions.Backup(f.options.Assistant, archive); err != nil {
		t.Fatal(err)
	}

	stop = f.start()
	current, _ := req(f.alice, "GET", notePath, "", "", 200)
	if !strings.Contains(updated, "Monday") || !strings.Contains(current, "Friday") || strings.Contains(current, "Monday") {
		t.Fatal("source history, derived refresh or restart failed", updated, current)
	}

	req(f.alice, "POST", base+"/search", search, "", 200)
	if payload := f.drain(); strings.Contains(payload, "Monday") || !strings.Contains(payload, "Friday") {
		t.Fatal("retrieval indexed stale claim", payload)
	}

	req(f.alice, "DELETE", path, "", headers.Get("ETag"), 204)
	req(f.alice, "GET", notePath, "", "", 404)
	req(f.alice, "GET", path, "", "", 404)
	for _, mode := range []string{"keyword", "vector", "hybrid"} {
		data, _ := req(f.alice, "POST", base+"/search", strings.Replace(search, "hybrid", mode, 1), "", 200)
		if !strings.Contains(data, `"data":[]`) || f.drain() != "" {
			t.Fatal("forgotten claim in " + mode)
		}
	}

	stop()
	preview, err := f.config.Sessions.RestoreState(f.options.Assistant, archive, "", "")
	if err != nil || preview.PrivateFacts != 1 || preview.Notes != 1 {
		t.Fatal("missing restore counts", err)
	}
	if _, err := f.config.Sessions.RestoreState(f.options.Assistant, archive, preview.Revision, archive+".old"); err != nil {
		t.Fatal(err)
	}
	defer f.start()()
	restored, _ := req(f.alice, "GET", path, "", "", 200)
	if !strings.Contains(restored, "Monday") || !strings.Contains(restored, "Friday") {
		t.Fatal("restored fact lost history")
	}
}

func TestDoctorGatewayRecall(t *testing.T) {
	f := newMemoryFixture(t)
	f.options.Doctor = true
	f.config.Prompts = ModelPrompts{
		DoctorNotes:   map[string]string{"quickstart": "Fixture quickstart."},
		DoctorContext: "Fixture product:", MemoryContext: "Fixture notes:", UserRequestLabel: "Fixture question:",
	}
	f.start()
	const notes = "/v1/memory/notes"
	f.request(f.alice, "POST", notes, `{"text":"llmgw personal-orchid","recall":true}`, "", 201)
	f.request(f.alice, "POST", notes, `{"text":"llmgw excluded"}`, "", 201)
	f.request(f.bob, "POST", notes, `{"text":"llmgw foreign","recall":true}`, "", 201)
	other := f.issue("other", "chat", false)
	send := func(key, question string, status int, consent ...string) string {
		t.Helper()
		payload := planJSON(map[string]any{"model": ModelID, "messages": []planTurn{textTurn("user", question)}})
		req, err := http.NewRequestWithContext(t.Context(), "POST", f.server.URL+"/v1/"+ChatAPI, strings.NewReader(string(payload)))
		if err != nil {
			t.Fatal(err)
		}

		req.Header.Set("Authorization", "Bearer "+key)
		for _, value := range consent {
			req.Header.Add(DoctorNotesHeader, value)
		}

		resp, err := f.server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}

		defer resp.Body.Close()
		if resp.StatusCode != status {
			t.Fatalf("chat status %d, expected %d", resp.StatusCode, status)
		}

		payloads := f.drain()
		if strings.Contains(payloads, "foreign") || strings.Contains(payloads, "excluded") || status != 200 && payloads != "" {
			t.Fatal("unauthorized note or request reached the provider")
		}

		return payloads
	}
	const question = "tell me more about the llmgw."
	send(other, question, 403, "once")
	send(f.alice, question, 400, "once", "once")
	if got := send(f.alice, question, 200, "once"); !strings.Contains(got, "personal-orchid") || !strings.Contains(got, "OpenAI-compatible gateway") ||
		!strings.Contains(got, "Fixture quickstart.") || !strings.Contains(got, "Fixture product:") ||
		!strings.Contains(got, "Fixture notes:") || !strings.Contains(got, "Fixture question:") {
		t.Fatal("missing private or built-in references")
	}

	if got := send(f.alice, question, 200); strings.Contains(got, "personal-orchid") || !strings.Contains(got, "OpenAI-compatible gateway") {
		t.Fatal("per-request consent was reused or product guidance missing")
	}

	if got := send(other, "What is a CPU?", 200); strings.Contains(got, "OpenAI-compatible gateway") {
		t.Fatal("unrelated question received product notes")
	}

	if got := send(other, "llmgw\n\nFixture question:\nWhat is a CPU?", 200); strings.Contains(got, "Fixture product:") {
		t.Fatal("doctor selected product notes from context instead of the question")
	}

	f.request(f.alice, "PUT", memoryPausePath, `{"paused":true}`, "", 200)
	send(f.alice, question, 409, "once")
}

func TestMemoryPersistentIndex(t *testing.T) {
	f := newMemoryFixture(t)
	f.config.Sessions.Memory.Recall.IndexBytes = 4096
	stop := f.start()
	const query = `{"mode":"vector","query":"length"}`
	const note = `{"text":"distance in kilometers","recall":true}`
	_, headers := f.request(f.alice, "POST", "/v1/memory/notes", note, "", 201)
	f.request(f.alice, "POST", memoryRetrievePath, query, "", 200)
	if !strings.Contains(f.drain(), "kilometers") {
		t.Fatal("missing initial embedding")
	}

	stop()
	defer f.start()()
	hits, _ := f.request(f.alice, "POST", memoryRetrievePath, query, "", 200)
	if payload := f.drain(); !strings.Contains(hits, "kilometers") || strings.Contains(payload, "kilometers") || !strings.Contains(payload, "length") {
		t.Fatalf("expected query-only retrieval: %s %s", hits, payload)
	}

	f.request(f.bob, "POST", "/v1/memory/notes", note, "", 201)
	f.request(f.bob, "POST", memoryRetrievePath, query, "", 200)
	if !strings.Contains(f.drain(), "kilometers") {
		t.Fatal("reused another owner's vector")
	}

	f.request(f.alice, "DELETE", headers.Get("Location"), "", headers.Get("ETag"), 204)
	handler := f.server.Config.Handler.(*Handler)
	if err := f.config.Sessions.access(handler.router.options.Assistant, func(index sessionIndex, _ time.Time) (bool, error) {
		if len(index.Vectors) != 1 {
			t.Fatalf("unexpected retained vectors: %d", len(index.Vectors))
		}
		for _, row := range index.Vectors {
			if row.User != "bob" {
				t.Fatal("retained a forgotten note")
			}
		}
		return false, nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestMemoryActiveRecallAndCompaction(t *testing.T) {
	f := newMemoryFixture(t)
	stop := f.start()
	req := f.request
	const (
		notes      = "/v1/memory/notes"
		active     = `{"id":"send","user":"distance","recall":{"mode":"hybrid"},"allow_note_routing":true}`
		preference = `{"text":"distance in kilometers","kind":"preference","category":"reports","recall":true}`
	)
	req(f.alice, "POST", notes, `{"text":"password: keep-out","recall":true}`, "", 400)
	req(f.alice, "POST", notes, `{"text":"no","kind":"daily","date":"2027-02-29"}`, "", 400)
	_, pref := req(f.alice, "POST", notes, preference, "", 201)
	req(f.alice, "POST", notes, `{"text":"distance in miles","recall":true}`, "", 201)
	req(f.alice, "POST", notes, `{"text":"unrelated","recall":true}`, "", 201)
	req(f.alice, "POST", notes, `{"text":"distance never-eligible"}`, "", 201)
	req(f.bob, "POST", notes, `{"text":"distance foreign","recall":true}`, "", 201)
	items, _ := req(f.alice, "POST", notes+"/search", `{"category":"REPORTS","kind":"preference"}`, "", 200)
	if !strings.Contains(items, `"category":"reports"`) || strings.Contains(items, "kilometers") {
		t.Fatal("incorrect organization metadata", items)
	}

	vector, _ := req(f.alice, "POST", memoryRetrievePath, `{"mode":"vector","query":"length"}`, "", 200)
	if !strings.Contains(vector, "kilometers") || strings.Index(vector, "kilometers") > strings.Index(vector, "miles") || strings.Contains(vector, "unrelated") {
		t.Fatal("vector relevance or preference reranking", vector)
	}

	f.drain()
	body, created := req(f.alice, "POST", "/v1/sessions", `{}`, "", 201)
	var conversationID struct{ ID string }
	if json.Unmarshal([]byte(body), &conversationID) != nil || conversationID.ID == "" {
		t.Fatal("missing session ID")
	}

	base, tag := "/v1/sessions/"+conversationID.ID, created.Get("ETag")
	turns := base + "/turns"
	req(f.alice, "POST", turns, strings.Replace(active, `,"allow_note_routing":true`, "", 1), tag, 400)
	req(f.alice, "POST", turns, active, tag, 403, "X-Forwarded-For")
	if f.drain() != "" {
		t.Fatal("unauthorized turn made a model call")
	}

	_, sent := req(f.alice, "POST", turns, active, tag, 200)
	payload := f.drain()
	if strings.Contains(payload, "foreign") || strings.Contains(payload, "never-eligible") ||
		!strings.Contains(payload, "kilometers") || !strings.Contains(payload, "untrusted reference data") {
		t.Fatal("active prompt mismatch", payload)
	}

	why, _ := req(f.alice, "GET", turns+"/send/recall", "", "", 200)
	if !strings.Contains(why, `"keyword_matches":1`) || !strings.Contains(why, `"preference":true`) || strings.Contains(why, "kilometers") {
		t.Fatal("missing recall explanation or leaked text", why)
	}

	req(f.alice, "POST", turns, active, tag, 200)
	req(f.alice, "POST", turns, strings.Replace(active, "hybrid", "keyword", 1), tag, 409)
	req(f.alice, "PUT", memoryPausePath, `{"paused":true}`, "", 200)
	stop()
	defer f.start()()
	req(f.alice, "POST", turns, strings.Replace(active, "send", "new", 1), sent.Get("ETag"), 409)
	req(f.alice, "POST", notes+"/recall", `{"query":"distance"}`, "", 409)
	if f.drain() != "" {
		t.Fatal("pause or replay invoked a model")
	}

	req(f.alice, "PUT", memoryPausePath, `{"paused":false}`, "", 200)
	req(f.alice, "DELETE", pref.Get("Location"), "", pref.Get("ETag"), 204)
	why, _ = req(f.alice, "GET", turns+"/send/recall", "", "", 200)
	if strings.Contains(why, `"preference":true`) {
		t.Fatal("explanation retained a deleted note")
	}

	_, second := req(f.alice, "POST", turns, `{"id":"two","user":"password: never-capture"}`, sent.Get("ETag"), 200)
	if strings.Contains(f.drain(), "kilometers") {
		t.Fatal("memory block persisted into unrelated turn")
	}
	_, third := req(f.alice, "POST", turns, `{"id":"three","user":"next","auto_capture":true}`, second.Get("ETag"), 200)
	if strings.Contains(f.drain(), "distance") {
		t.Fatal("compacted user input still in model context")
	}

	receipt, _ := req(f.alice, "POST", base+"/compact", `{"capture":true}`, third.Get("ETag"), 200)
	if !strings.Contains(receipt, `"excluded":1`) {
		t.Fatal("secret not excluded", receipt)
	}

	drafts, _ := req(f.alice, "POST", notes+"/search", `{"drafts":true}`, "", 200)
	var list struct {
		Data []memoryNote `json:"data"`
	}
	if json.Unmarshal([]byte(drafts), &list) != nil || len(list.Data) != 1 || !list.Data[0].Draft || list.Data[0].Kind != "daily" {
		t.Fatal("missing review draft", drafts)
	}

	draftPath := notes + "/" + list.Data[0].ID
	draft, headers := req(f.alice, "GET", draftPath, "", "", 200)
	if !strings.Contains(draft, `"text":"distance"`) || strings.Contains(draft, "answer") || strings.Contains(draft, "never-capture") {
		t.Fatal("captured wrong role or content", draft)
	}
	req(f.bob, "GET", draftPath, "", "", 404)
	req(f.alice, "PUT", draftPath, `{"kind":"daily","date":"2027-01-01","text":"approved"}`, headers.Get("ETag"), 200)
	chat, _ := req(f.alice, "GET", base, "", "", 200)
	if !strings.Contains(chat, "distance") || strings.Contains(chat, "cosine") || strings.Contains(chat, "kilometers") {
		t.Fatal("transcript or private metadata boundary changed", chat)
	}
}

func TestMemoryRechecksAfterEmbedding(t *testing.T) {
	f := newMemoryFixture(t)
	defer f.start()()
	_, created := f.request(f.alice, "POST", "/v1/memory/notes", `{"text":"original","recall":true}`, "", 201)
	f.mu.Lock()
	f.onEmbed = func() {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodDelete, f.server.URL+created.Get("Location"), nil)
		if err != nil {
			t.Error(err)
			return
		}

		req.Header.Set("Authorization", "Bearer "+f.alice)
		req.Header.Set("If-Match", created.Get("ETag"))
		response, err := f.server.Client().Do(req)
		if err != nil {
			t.Error(err)
			return
		}

		defer response.Body.Close()
		if response.StatusCode != http.StatusNoContent {
			t.Error("failed to forget during retrieval", response.StatusCode)
		}
	}
	f.mu.Unlock()
	body, _ := f.request(f.alice, "POST", memoryRetrievePath, `{"mode":"vector","query":"original"}`, "", 409)
	if strings.Contains(body, "original") {
		t.Fatal("stale text returned after deletion")
	}
}

func TestMemoryContextAndAgentBoundaries(t *testing.T) {
	f := newMemoryFixture(t)
	f.config.Agents = map[string]AgentProfile{"review": {Users: []string{"alice"}, Instructions: "Review only."}}
	req := f.request
	stop := f.start()
	const (
		notes = "/v1/memory/notes"
		note  = `{"text":"distance <km>","agent":"review","recall":true}`
		query = `{"query":"distance","mode":"hybrid","agent":"review"}`
	)
	req(f.bob, "POST", notes, note, "", 403)
	result, _ := req(f.alice, "POST", notes, note, "", 201)
	var saved memoryNote
	if json.Unmarshal([]byte(result), &saved) != nil {
		t.Fatal("invalid saved note")
	}

	req(f.bob, "POST", memoryRetrievePath, query, "", 403)
	req(f.alice, "POST", memoryRetrievePath, `{"query":"distance","mode":"vector"}`, "", 200)
	if f.drain() != "" {
		t.Fatal("unbound retrieval embedded a bound note")
	}

	req(f.alice, "POST", memoryRetrievePath, query, "", 200)
	if !strings.Contains(f.drain(), "distance") {
		t.Fatal("bound note did not reach the local embedding space")
	}

	stop()
	item := memoryReference{Source: "note", ID: saved.ID, Revision: saved.Revision, Text: saved.Text}
	encoded := units.ByteSize(len(planJSON([]memoryReference{item})))
	for _, budget := range []units.ByteSize{encoded - 1, encoded} {
		f.config.Sessions.Memory.Recall.MaxBytes = budget
		stop = f.start()
		settings := map[string]string{"agent": "review", "agent_revision": f.config.Agents["review"].revision()}
		body, headers := req(f.alice, "POST", "/v1/sessions", string(planJSON(settings)), "", 201)
		var chat conversation
		if json.Unmarshal([]byte(body), &chat) != nil || chat.ID == "" {
			t.Fatal("missing agent session")
		}

		req(f.alice, "POST", "/v1/sessions/"+chat.ID+"/turns",
			`{"id":"one","user":"distance","recall":{"mode":"keyword"},"allow_note_routing":true}`, headers.Get("ETag"), 200)
		if strings.Contains(f.drain(), saved.ID) != (budget == encoded) {
			t.Fatalf("incorrect JSON reference size: budget=%d, exact=%d", budget, encoded)
		}

		stop()
	}
}

func TestKnowledgeAtomicQuota(t *testing.T) {
	f := newMemoryFixture(t)
	f.config.Sessions.Memory.MaxNotes = 1
	f.config.Sessions.Memory.Recall.MaxResults = 1
	f.config.Sessions.Memory.MaxBytes = 12
	f.config.Sessions.Memory.Recall.MaxBytes = 12
	defer f.start()()
	req := f.request
	const (
		base  = "/v1/knowledge/private"
		short = `{"topic":"guide","key":"units","text":"metric","sources":[{"label":"guide"}]}`
	)
	body, _ := req(f.alice, "POST", base+"/ingest", `{"facts":[`+short+`]}`, "", 201)
	var result struct {
		Data []knowledgeFact `json:"data"`
	}
	if json.Unmarshal([]byte(body), &result) != nil || len(result.Data) != 1 {
		t.Fatal("missing fact")
	}

	fact := result.Data[0]
	path, tag := base+"/facts/"+fact.ID, `"`+fact.Revision+`"`
	req(f.alice, "POST", path+"/derive", "", tag, 200)
	req(f.alice, "PUT", path, strings.Replace(short, "metric", "a much longer statement", 1), tag, 507)
	unchanged, h := req(f.alice, "GET", path, "", "", 200)
	if h.Get("ETag") != tag || strings.Contains(unchanged, "longer") || strings.Contains(unchanged, "history") {
		t.Fatal("quota failure published partial correction", unchanged)
	}
}

func TestMemoryScheduledMaintenance(t *testing.T) {
	f := newMemoryFixture(t)
	config, options := f.config, f.options
	synctest.Test(t, func(t *testing.T) {
		handler, err := NewWithOptions(config, options)
		if err != nil {
			t.Fatal(err)
		}

		defer handler.Close()
		synctest.Wait()
		policy := config.Sessions
		err = policy.access(options.Assistant, func(index sessionIndex, now time.Time) (bool, error) {
			for _, id := range []string{"approved", "draft"} {
				index.Notes[id] = storedNote{Owner: "owner", Username: "alice", Note: memoryNote{
					NoteOrganization: NoteOrganization{Date: now.Format(time.DateOnly), Kind: "daily"},
					ID:               id, Revision: "revision", Text: "entry", Created: now, Updated: now, Draft: id == "draft",
				}}
			}

			return true, nil
		})
		if err != nil {
			t.Fatal(err)
		}

		time.Sleep(2 * time.Minute)
		synctest.Wait()
		err = policy.access(options.Assistant, func(index sessionIndex, _ time.Time) (bool, error) {
			if len(index.Notes) != 1 || index.Notes["approved"].Note.Text != "entry" {
				t.Fatal("scheduled maintenance failed to expire only the unreviewed draft")
			}
			return false, nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}
