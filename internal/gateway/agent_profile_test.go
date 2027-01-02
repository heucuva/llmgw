package gateway

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/heucuva/llmgw/internal/units"
)

func TestAgentWorkspaceTurns(t *testing.T) {
	f := newMemoryFixture(t)
	config := &f.config
	config.Prompts = ModelPrompts{NoteContext: "note-framing", WorkspaceContext: "project-framing", UserRequestLabel: "current-query"}
	config.ListenerAccess.Users["alice"] = append(config.ListenerAccess.Users["alice"], scopeWorkspace)
	config.AgentTemplates = map[string]AgentTemplate{"editor": {Version: 1, Instructions: "template-instruction"}}
	config.AgentTeams = map[string]AgentTeam{"reviewers": {Guidance: "team-instruction"}}
	config.Agents = make(map[string]AgentProfile)
	write := func(root, name, text string) string {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, name), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}

		sum := sha256.Sum256([]byte(text))
		return hex.EncodeToString(sum[:])
	}
	for _, name := range []string{"red", "blue"} {
		root := t.TempDir()
		hash := write(root, "guide.txt", name+"-guide")
		write(root, "source.txt", name+"-reference")
		config.Agents[name] = AgentProfile{
			Template: "editor", Team: "reviewers", Identity: name + "-identity", Personality: name + "-voice", Bootstrap: name + "-start",
			Users: []string{"alice"}, Instructions: name + "-policy", Projects: map[string]string{"release": root}, PreferenceBytes: 64,
			Workspace: &AgentWorkspace{MaxBytes: 128, Projects: map[string]map[string]WorkspaceFile{
				"release": {"manual": {Path: "source.txt"}, "guide": {Path: "guide.txt", GuidanceSHA256: hash}},
			}},
		}
	}

	for _, ext := range []string{".json", ".yaml", ".explicit.json", ".explicit.yaml"} {
		config.ExplicitDefaults = strings.Contains(ext, "explicit")
		path := filepath.Join(t.TempDir(), "agent"+ext)
		if err := config.Save(path); err != nil {
			t.Fatal(err)
		}

		loaded, err := Load(path)
		if err != nil || !reflect.DeepEqual(loaded.Agents, config.Agents) || loaded.resolvedAgent("red").revision() != config.resolvedAgent("red").revision() {
			t.Fatal("agent configuration did not round trip", err)
		}
	}

	stop := f.start()
	req := f.request
	create := func(name string) (string, string) {
		t.Helper()
		settings := map[string]string{"agent": name, "project": "release", "agent_revision": config.resolvedAgent(name).revision()}
		body, h := req(f.alice, "POST", "/v1/sessions", string(planJSON(settings)), "", 201)
		var chat conversation
		if json.Unmarshal([]byte(body), &chat) != nil || chat.ID == "" {
			t.Fatal("missing agent session")
		}

		return "/v1/sessions/" + chat.ID, h.Get("ETag")
	}
	red, tag := create("red")
	blue, blueTag := create("blue")
	req(f.alice, "POST", "/v1/memory/notes", `{"agent":"red","text":"private-choice","kind":"preference","recall":true}`, "", 201)
	req(f.alice, "GET", red+"/workspace/manual", "", "", 403, "Origin")
	req(f.alice, "GET", red+"/workspace/unknown", "", "", 404)
	body, _ := req(f.alice, "GET", red+"/workspace/manual", "", "", 200)
	var preview struct{ Revision, Text string }
	if json.Unmarshal([]byte(body), &preview) != nil || preview.Revision == "" || preview.Text != "red-reference" || strings.Contains(body, "source.txt") {
		t.Fatal("invalid file preview")
	}

	turn := `{"id":"first","user":"read this","allow_note_routing":true,"include_preferences":true,"allow_workspace_routing":true,"workspace":{"guidance":true,"files":[{"name":"manual","revision":"` + preview.Revision + `"}]}}`
	req(f.alice, "POST", red+"/turns", strings.Replace(turn, `"allow_workspace_routing":true,`, "", 1), tag, 403)
	req(f.alice, "POST", blue+"/turns", turn, blueTag, 412)
	root := config.Agents["red"].Projects["release"]
	write(root, "guide.txt", "different")
	req(f.alice, "POST", red+"/turns", turn, tag, 412)
	write(root, "guide.txt", "red-guide")
	write(root, "source.txt", "changed")
	req(f.alice, "POST", red+"/turns", turn, tag, 412)
	write(root, "source.txt", "red-reference")
	if f.drain() != "" {
		t.Fatal("unreviewed workspace content was sent")
	}

	_, h := req(f.alice, "POST", red+"/turns", turn, tag, 200)
	payload := f.drain()
	for _, value := range []string{"red-reference", "red-guide", "private-choice", "red-identity", "red-voice", "red-start", "red-policy",
		"team-instruction", "template-instruction", "note-framing", "project-framing", "current-query"} {
		if !strings.Contains(payload, value) {
			t.Fatalf("missing %s", value)
		}
	}

	if strings.Contains(payload, "blue-") || strings.Contains(payload, "source.txt") {
		t.Fatal("unrelated file or agent context sent")
	}

	req(f.alice, "POST", red+"/turns", turn, tag, 200)
	req(f.alice, "POST", red+"/turns", `{"id":"first","user":"read this"}`, tag, 409)
	if f.drain() != "" {
		t.Fatal("retry resubmitted context")
	}

	_, h = req(f.alice, "POST", red+"/turns", `{"id":"second","user":"another"}`, h.Get("ETag"), 200)
	tag = h.Get("ETag")
	if payload := f.drain(); strings.Contains(payload, "red-reference") || strings.Contains(payload, "red-guide") ||
		strings.Contains(payload, "private-choice") || strings.Contains(payload, "current-query") {
		t.Fatal("workspace or preferences persisted into another turn")
	}

	req(f.alice, "POST", blue+"/turns", `{"id":"first","user":"blue question","allow_note_routing":true,"include_preferences":true,"allow_workspace_routing":true,"workspace":{"guidance":true}}`, blueTag, 200)
	if payload := f.drain(); !strings.Contains(payload, "blue-guide") || strings.Contains(payload, "red-") || strings.Contains(payload, "private-choice") || strings.Contains(payload, "another") {
		t.Fatal("agents did not have separate contexts")
	}

	stop()
	next := *config
	next.AgentTemplates = map[string]AgentTemplate{"editor": {Version: 2, Instructions: "template-instruction"}}
	if profileDiff(*config, next).State != "restart" {
		t.Fatal("template upgrade was hot reloaded")
	}

	config.AgentTemplates = next.AgentTemplates
	stop = f.start()
	req(f.alice, "POST", red+"/turns", `{"id":"third","user":"upgrade"}`, tag, 409)
	stop()
	delete(config.Agents, "red")
	f.start()
	req(f.alice, "POST", red+"/turns", `{"id":"third","user":"removed"}`, tag, 409)
	body, _ = req(f.alice, "GET", red, "", "", 200)
	if !strings.Contains(body, "another") || strings.Contains(body, "red-reference") || f.drain() != "" {
		t.Fatal("removal damaged private history or allowed stale generation")
	}
}

func TestAgentWorkspaceAndMemoryLimits(t *testing.T) {
	f := newMemoryFixture(t)
	limit := units.ByteSize(4)
	root := t.TempDir()
	files := map[string]WorkspaceFile{"sample": {Path: "../outside.txt"}}
	agent := AgentProfile{Users: []string{"alice"}, Instructions: "only", MemoryBytes: &limit, PreferenceBytes: 16, Projects: map[string]string{"alpha": root},
		Workspace: &AgentWorkspace{MaxBytes: 6, Projects: map[string]map[string]WorkspaceFile{"alpha": files}}}
	f.config.Agents = map[string]AgentProfile{"limited": agent}
	if f.config.Validate() == nil {
		t.Fatal("accepted escaping filename")
	}

	files["sample"] = WorkspaceFile{Path: "safe.txt"}
	if err := os.WriteFile(filepath.Join(root, "safe.txt"), []byte(`"""`), 0600); err != nil {
		t.Fatal(err)
	}

	_, revision, err := agent.projectText("alpha", "sample", 6)
	if err != nil {
		t.Fatal(err)
	}

	selection := workspaceSelection{Files: []workspaceReference{{Name: "sample", Revision: revision}}}
	if _, err := agent.workspaceContext("alpha", selection); err != errWorkspaceBudget {
		t.Fatal("accepted escaped JSON beyond the workspace budget", err)
	}

	f.start()
	req := f.request
	body, _ := req(f.alice, "POST", "/v1/memory/notes", `{"text":"oversize","kind":"preference","agent":"limited","recall":true}`, "", 201)
	var note memoryNote
	if json.Unmarshal([]byte(body), &note) != nil {
		t.Fatal("missing preference")
	}

	body, h := req(f.alice, "POST", "/v1/sessions", `{"agent":"limited","agent_revision":"`+agent.revision()+`"}`, "", 201)
	var chat conversation
	if json.Unmarshal([]byte(body), &chat) != nil {
		t.Fatal("missing chat")
	}

	path := "/v1/sessions/" + chat.ID + "/turns"
	for _, selection := range []string{`"include_preferences":true`, `"notes":[{"id":"` + note.ID + `","revision":"` + note.Revision + `"}]`} {
		req(f.alice, "POST", path, `{"id":"one","user":"question","allow_note_routing":true,`+selection+`}`, h.Get("ETag"), 413)
	}

	req(f.alice, "POST", path, `{"id":"one","user":"oversize","allow_note_routing":true,"recall":{"mode":"keyword"}}`, h.Get("ETag"), 200)
	if payload := f.drain(); strings.Contains(payload, note.ID) || !strings.Contains(payload, "oversize") {
		t.Fatal("active recall ignored agent memory cap")
	}
}

func agentFixture(t *testing.T) (Config, Options, string, string, *atomic.Int32) {
	t.Helper()
	config, options := sessionFixture(t)
	config.ListenerAccess.Users["alice"] = append(config.ListenerAccess.Users["alice"], scopeModels, scopeRun)
	config.ListenerAccess.Users["bob"] = append(config.ListenerAccess.Users["bob"], scopeChat, scopeModels)
	config.Agents = map[string]AgentProfile{
		"review": {Users: []string{"alice"}, Instructions: "private-review"},
		"write":  {Users: []string{"alice", "bob"}, Instructions: "private-write"},
	}
	issue := func(username string) string {
		t.Helper()
		key, err := options.Keys.IssueFor(username, "work", 0, false)
		if err != nil {
			t.Fatal(err)
		}

		return string(key)
	}
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		data, err := io.ReadAll(req.Body)
		if err != nil || strings.Contains(string(data), "hidden-root") || strings.Contains(string(data), "project-alpha") {
			t.Error("unreadable model request or workspace metadata sent to a model")
		}

		if req.URL.Path == "/classify/"+ChatAPI {
			io.WriteString(out, `{"choices":[{"message":{"content":"{\"workload\":\"simple\"}"}}]}`)
			return
		}

		calls.Add(1)
		var body struct {
			Model        string
			Instructions string
			Messages     []struct{ Role, Content string }
			Completion   int `json:"max_completion_tokens"`
			Output       int `json:"max_output_tokens"`
		}
		if json.Unmarshal(data, &body) != nil || body.Model != config.Model(DefaultName).Model {
			t.Error("agent request did not reach the selected registered model")
		}

		switch req.URL.Path {
		case "/" + ChatAPI:
			if strings.Contains(string(data), "budget-test") && body.Completion != 27 {
				t.Errorf("Chat completion cap = %d, want 27", body.Completion)
			}

			if len(body.Messages) < 2 || body.Messages[0].Role != "system" || body.Messages[0].Content != "private-review" {
				t.Error("missing review agent instructions")
			}

			io.WriteString(out, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"review-result"}}]}`)
		case "/" + ResponsesAPI:
			if strings.Contains(string(data), "budget-test") && body.Output != 16 {
				t.Errorf("Responses cap = %d, want lower caller limit 16", body.Output)
			}

			if body.Instructions != "private-write\n\nextra" {
				t.Error("writing agent did not retain its own instructions first")
			}

			io.WriteString(out, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"write-result"}]}]}`)
		default:
			t.Error("unexpected upstream operation")
		}
	}))
	t.Cleanup(server.Close)
	config.Classification = workloadOnlyConfig().Classification
	config.Model("classifier").BaseURL = server.URL + "/classify"
	config.Model(DefaultName).BaseURL = server.URL
	return config, options, issue("alice"), issue("bob"), &calls
}

func TestAgentProfile(t *testing.T) {
	config, _ := sessionFixture(t)
	config.Agents = map[string]AgentProfile{"review": {
		Users: []string{"alice"}, Instructions: "line one\nline two", Projects: map[string]string{"alpha": filepath.Join(t.TempDir(), "absent")},
		Limit: &ListenerLimit{Requests: 2, Window: units.Duration(time.Minute)}, MaxOutputTokens: 27,
	}}
	for _, extension := range []string{".yaml", ".json", ".explicit.yaml", ".explicit.json"} {
		config.ExplicitDefaults = strings.Contains(extension, "explicit")
		path := filepath.Join(t.TempDir(), "profile"+extension)
		if err := config.Save(path); err != nil {
			t.Fatal(err)
		}

		loaded, err := Load(path)
		if err != nil || !reflect.DeepEqual(loaded.Agents, config.Agents) {
			t.Fatalf("agent profile: %v", err)
		}
	}

	changed := config
	changed.Agents = nil
	if profileDiff(config, changed).State != "restart" {
		t.Fatal("agent removal should require restart")
	}

	for _, invalid := range []AgentProfile{
		{Users: []string{"alice"}, Instructions: " "},
		{Users: []string{"alice", "alice"}, Instructions: "duplicate"},
		{Users: []string{"unknown"}, Instructions: "unlisted"},
		{Users: []string{"bob"}, Instructions: "missing chat permission"},
		{Users: []string{"alice"}, Instructions: "relative", Projects: map[string]string{"alpha": "relative"}},
		{Users: []string{"alice"}, Instructions: "bad name", Projects: map[string]string{"../alpha": t.TempDir()}},
		{Users: []string{"alice"}, Instructions: "bad limit", Limit: &ListenerLimit{Requests: 2}},
		{Users: []string{"alice"}, Instructions: "bad cap", MaxOutputTokens: -1},
		{Instructions: "no audience"},
	} {
		changed.Agents = map[string]AgentProfile{"review": invalid}
		if changed.Validate() == nil {
			t.Fatal("accepted invalid agent definition")
		}
	}
}

func TestAgentCardPolicy(t *testing.T) {
	config, _ := sessionFixture(t)
	config.ListenerAccess.Users["alice"] = append(config.ListenerAccess.Users["alice"], scopeAgentCardsRead)
	config.Agents = map[string]AgentProfile{"review": {Users: []string{"alice"}, Instructions: "private"}}
	revision := config.Agents["review"].revision()
	config.AgentCards = map[string]string{"review": "Reviews text"}
	for _, extension := range []string{".yaml", ".json", ".explicit.yaml", ".explicit.json"} {
		config.ExplicitDefaults = strings.Contains(extension, "explicit")
		path := filepath.Join(t.TempDir(), "profile"+extension)
		if err := config.Save(path); err != nil {
			t.Fatal(err)
		}

		loaded, err := Load(path)
		if err != nil || !reflect.DeepEqual(loaded.AgentCards, config.AgentCards) || loaded.Agents["review"].revision() != revision {
			t.Fatal("card or agent revision changed during profile round trip", err)
		}
	}

	changed := config
	changed.AgentCards = map[string]string{"review": "New description"}
	if profileDiff(config, changed).State != "restart" || changed.Agents["review"].revision() != revision {
		t.Fatal("publishing needs a restart without changing session pins")
	}

	for _, invalid := range []map[string]string{{"unknown": "text"}, {"review": "  "}, {"review": "line\nbreak"}, {"review": "\xff"}} {
		changed.AgentCards = invalid
		if changed.Validate() == nil {
			t.Fatal("invalid card accepted")
		}
	}
}

func TestAgentCardsHTTP(t *testing.T) {
	config, options, alice, bob, calls := agentFixture(t)
	users := config.ListenerAccess.Users
	users["alice"] = []string{scopeChat, scopeAgentCardsRead}
	users["bob"] = append(users["bob"], scopeAgentCardsRead)
	users["models"] = []string{scopeChat, scopeModels}
	users["catalog"] = []string{scopeAgentCardsRead}
	issue := func(user string, rotate bool) string {
		t.Helper()
		key, err := options.Keys.IssueFor(user, "work", 0, rotate)
		if err != nil {
			t.Fatal(err)
		}

		return string(key)
	}
	config.Agents["unpublished"] = AgentProfile{Users: []string{"alice", "bob"}, Instructions: "private"}
	write := config.Agents["write"]
	write.Users = append(write.Users, "models")
	write.Projects = map[string]string{"project-alpha": filepath.Join(t.TempDir(), "hidden-root")}
	write.Delegates = []string{"unpublished"}
	config.Agents["write"] = write
	config.AgentCards = map[string]string{"review": "Review text", "write": "Draft text"}
	server := httptest.NewUnstartedServer(nil)
	defer server.Close()
	config.Listen = server.Listener.Addr().String()
	handler, err := NewWithOptions(config, options)
	if err != nil {
		t.Fatal(err)
	}

	defer handler.Close()
	server.Config.Handler = handler
	server.Start()
	const path = "/v1/agent-cards"
	request := func(token, method, route string, status int, headers ...string) string {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, server.URL+route, nil)
		if err != nil {
			t.Fatal(err)
		}

		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}

		for _, name := range headers {
			req.Header.Set(name, "untrusted")
		}

		response, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}

		defer response.Body.Close()
		data, err := io.ReadAll(response.Body)
		if err != nil || response.StatusCode != status || response.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("%s: got %d, expected %d, read error: %v",
				route,
				response.StatusCode,
				status,
				err)
		}

		return strings.TrimSpace(string(data))
	}
	request("", "GET", path, 401)
	request(issue("models", false), "GET", path+"/write", 403)
	request(alice, "GET", "/v1/models", 403)
	request(alice, "POST", path+"/write", 405)
	request(alice, "GET", path+"?name=write", 403)
	request(alice, "GET", "/.well-known/agent-card.json", 404)
	request(alice, "POST", "/message:send", 404)
	for _, name := range []string{"Origin", "Sec-Fetch-Site", "Forwarded", "X-Forwarded-For"} {
		request(alice, "GET", path, 403, name)
	}

	if request(issue("catalog", false), "GET", path, 200) != `{"data":[]}` {
		t.Fatal("scope alone exposed cards")
	}

	missing := request(bob, "GET", path+"/missing", 404)
	if request(bob, "GET", path+"/review", 404) != missing || request(bob, "GET", path+"/unpublished", 404) != missing {
		t.Fatal("private card existence disclosed")
	}

	const reviewCard = `{"object":"llmgw.agent-card.v1","name":"review","description":"Review text","a2a_operations":[]}`
	const writeCard = `{"object":"llmgw.agent-card.v1","name":"write","description":"Draft text","a2a_operations":[]}`
	if request(alice, "GET", path, 200) != `{"data":[`+reviewCard+`,`+writeCard+`]}` || request(bob, "GET", path, 200) != `{"data":[`+writeCard+`]}` ||
		request(bob, "GET", path+"/write", 200) != writeCard {
		t.Fatal("unexpected card visibility, ordering or fields")
	}

	replacement := issue("alice", true)
	request(alice, "GET", path, 401)
	if request(replacement, "GET", path+"/review", 200) != reviewCard || calls.Load() != 0 {
		t.Fatal("card discovery failed after rotation or performed inference")
	}
}

func TestAgentRouting(t *testing.T) {
	config, options, alice, bob, calls := agentFixture(t)
	handler, err := NewWithOptions(config, options)
	if err != nil {
		t.Fatal(err)
	}

	defer handler.Close()
	call := func(key, path, input string, status int) string {
		t.Helper()
		method := http.MethodGet
		if input != "" {
			method = http.MethodPost
		}

		req := httptest.NewRequest(method, "/v1/"+path, strings.NewReader(input))
		req.Header.Set("Authorization", "Bearer "+key)
		out := httptest.NewRecorder()
		handler.ServeHTTP(out, req)
		if out.Code != status || strings.Contains(out.Body.String(), "private-") || strings.Contains(out.Body.String(), "alice") {
			t.Fatalf("%s: got %d, expected %d or private fields disclosed",
				path,
				out.Code,
				status)
		}

		return out.Body.String()
	}
	call(alice, "agent-cards", "", 404)
	if strings.Contains(call(bob, "models", "", 200), "agent:review") ||
		!strings.Contains(call(alice, "models/agent:review", "", 200), config.Agents["review"].revision()) {
		t.Fatal("incorrect agent discovery")
	}

	call(bob, "models/agent:review", "", 404)
	const review = `{"model":"agent:review","messages":[{"role":"user","content":"check this"}],"user":"alice"}`
	call(bob, ChatAPI, review, 404)
	call(alice, ChatAPI, strings.Replace(review, "review", "missing", 1), 404)
	call(alice, ChatAPI, review, 200)
	call(bob, ResponsesAPI, `{"model":"agent:write","input":"draft this","instructions":"extra"}`, 200)
	if calls.Load() != 2 {
		t.Fatal("unexpected generation count")
	}
}

func TestAgentAllowances(t *testing.T) {
	config, options, alice, bob, calls := agentFixture(t)
	config.Sessions.MaxDetached = 1
	config.ListenerAccess.Users["alice"] = append(config.ListenerAccess.Users["alice"], scopeSessionDetach)
	for name, agent := range config.Agents {
		agent.MaxOutputTokens = 27
		agent.Limit = &ListenerLimit{Requests: 2, Window: units.Duration(time.Minute)}
		config.Agents[name] = agent
	}

	handler, err := NewWithOptions(config, options)
	if err != nil {
		t.Fatal(err)
	}

	defer handler.Close()
	call := func(key, api, body string, status int) {
		t.Helper()
		req := httptest.NewRequest("POST", "/v1/"+api, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		out := httptest.NewRecorder()
		handler.ServeHTTP(out, req)
		if out.Code != status || status == 429 && out.Header().Get("Retry-After") == "" {
			t.Fatalf("agent request: got %d, want %d: %s",
				out.Code,
				status,
				out.Body.String())
		}
	}
	bound := planJSON(map[string]string{"agent": "review", "agent_revision": config.Agents["review"].revision()})
	created := sessionCall(handler, alice, "POST", "", string(bound), "")
	var chat conversation
	if json.Unmarshal(created.Body.Bytes(), &chat) != nil || chat.ID == "" {
		t.Fatal("expected a bound session")
	}

	path := "/" + chat.ID + "/turns"
	first := sessionCall(handler, alice, "POST", path, `{"id":"one","user":"budget-test"}`, created.Header().Get("ETag"))
	if first.Code != 200 {
		t.Fatal("session request failed")
	}

	const review = `{"model":"agent:review","messages":[{"role":"user","content":"budget-test"}],"max_tokens":80}`
	call(alice, ChatAPI, review, 200)
	rotated, err := options.Keys.IssueFor("alice", "work", 0, true)
	if err != nil {
		t.Fatal(err)
	}

	alice = string(rotated)
	call(alice, ChatAPI, review, 429)
	blocked := sessionCall(handler, alice, "POST", path, `{"id":"two","user":"budget-test","detach":true}`, first.Header().Get("ETag"))
	if blocked.Code != 429 || blocked.Header().Get("Retry-After") == "" || handler.detached != 0 {
		t.Fatal("exhausted agent admitted detached work or omitted retry delay")
	}

	const write = `{"model":"agent:write","input":"budget-test","instructions":"extra","max_output_tokens":16}`
	call(alice, ResponsesAPI, write, 200)
	call(alice, ResponsesAPI, write, 200)
	call(alice, ResponsesAPI, write, 429)
	call(bob, ResponsesAPI, write, 200)
	if calls.Load() != 5 {
		t.Fatal("unexpected number of paid requests")
	}
}

func TestAgentProject(t *testing.T) {
	config, options, alice, _, calls := agentFixture(t)
	root := filepath.Join(t.TempDir(), "hidden-root")
	agent := config.Agents["review"]
	agent.Projects = map[string]string{"project-alpha": root}
	config.Agents["review"] = agent
	handler, err := NewWithOptions(config, options)
	if err != nil {
		t.Fatal(err)
	}

	defer handler.Close()
	req := httptest.NewRequest("GET", "/v1/models/agent:review", nil)
	req.Header.Set("Authorization", "Bearer "+alice)
	model := httptest.NewRecorder()
	handler.ServeHTTP(model, req)
	if !strings.Contains(model.Body.String(), `"projects":["project-alpha"]`) || strings.Contains(model.Body.String(), "hidden-root") {
		t.Fatal("unexpected project disclosure")
	}

	bind := func(project string) string {
		return string(planJSON(map[string]string{"agent": "review", "agent_revision": agent.revision(), "project": project}))
	}
	if sessionCall(handler, alice, "POST", "", `{"project":"project-alpha"}`, "").Code != 400 ||
		sessionCall(handler, alice, "POST", "", bind("unknown"), "").Code != 409 {
		t.Fatal("unassigned or unknown project allowed")
	}

	created := sessionCall(handler, alice, "POST", "", bind("project-alpha"), "")
	var chat conversation
	if json.Unmarshal(created.Body.Bytes(), &chat) != nil || chat.Project != "project-alpha" || strings.Contains(created.Body.String(), "hidden-root") {
		t.Fatal("invalid session project metadata")
	}

	path := "/" + chat.ID
	turn := sessionCall(handler, alice, "POST", path+"/turns", `{"id":"first","user":"review"}`, created.Header().Get("ETag"))
	if turn.Code != 200 || calls.Load() != 1 {
		t.Fatal("nonexistent root prevented direct generation")
	}

	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatal("project root was created")
	}

	tag := turn.Header().Get("ETag")
	change := string(planJSON(map[string]string{"agent": "write", "agent_revision": config.Agents["write"].revision()}))
	if sessionCall(handler, alice, "PATCH", path, change, tag).Code != 409 {
		t.Fatal("project transferred implicitly to a different agent")
	}

	unbound := sessionCall(handler, alice, "PATCH", path, bind(""), tag)
	if unbound.Code != 200 || strings.Contains(unbound.Body.String(), "project-alpha") {
		t.Fatal("explicit project removal failed")
	}

	changed := agent
	changed.Projects = map[string]string{"project-alpha": filepath.Join(root, "changed")}
	if changed.revision() == agent.revision() {
		t.Fatal("project root change did not affect the agent revision")
	}
}

func TestAgentDelegation(t *testing.T) {
	config, options := sessionFixture(t)
	config.Sessions.MaxDetached, config.Sessions.MaxChildren = 2, 1
	config.ListenerAccess.Users["alice"] = append(config.ListenerAccess.Users["alice"], scopeSessionDelegate, scopeSessionDetach, scopeSessionTransfer)
	config.ListenerAccess.Users["bob"] = append(config.ListenerAccess.Users["bob"], scopeChat, scopeSessionDetach)
	config.Agents = map[string]AgentProfile{
		"lead":    {Users: []string{"alice"}, Instructions: "parent-secret", Delegates: []string{"review", "private"}, MaxOutputTokens: 22},
		"review":  {Users: []string{"alice"}, Instructions: "child-only", Delegates: []string{"lead"}, MaxOutputTokens: 55},
		"private": {Users: []string{"bob"}, Instructions: "unavailable"},
	}
	started, finish, stopped := make(chan struct{}, 1), make(chan struct{}), make(chan struct{}, 1)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		data, _ := io.ReadAll(req.Body)
		if strings.Contains(string(data), "parent-secret") || strings.Contains(string(data), "draft-secret") {
			t.Error("parent text sent to a child model")
		}

		if req.URL.Path == "/classify/"+ChatAPI {
			io.WriteString(out, `{"choices":[{"message":{"content":"{\"workload\":\"simple\"}"}}]}`)
			return
		}

		var body struct {
			Messages []struct{ Role, Content string }
			Limit    int `json:"max_completion_tokens"`
		}
		if json.Unmarshal(data, &body) != nil || len(body.Messages) != 2 || body.Messages[0].Content != "child-only" ||
			body.Messages[1].Content != "explicit-task" || body.Limit != 22 {
			t.Error("unexpected child context or output limit")
		}

		calls.Add(1)
		started <- struct{}{}
		select {
		case <-finish:
			io.WriteString(out, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"child-answer"}}]}`)
		case <-req.Context().Done():
			stopped <- struct{}{}
		}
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
	issue := func(username string) string {
		t.Helper()
		key, err := options.Keys.IssueFor(username, "work", 0, false)
		if err != nil {
			t.Fatal(err)
		}

		return string(key)
	}
	alice, bob := issue("alice"), issue("bob")
	bind := string(planJSON(map[string]string{"agent": "lead", "agent_revision": config.Agents["lead"].revision()}))
	created := sessionCall(handler, alice, "POST", "", bind, "")
	var parent conversation
	if json.Unmarshal(created.Body.Bytes(), &parent) != nil || parent.ID == "" {
		t.Fatal("missing parent")
	}

	if err := config.Sessions.access(options.Assistant, func(index sessionIndex, now time.Time) (bool, error) {
		session := index.Sessions[parent.ID]
		session.Conversation.Turns = []sessionTurn{{ID: "first", User: "parent-secret", Assistant: "prior-answer"}}
		session.Draft = &sessionDraft{Revision: "first", User: "draft-secret"}
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}

	path, tag := "/"+parent.ID, created.Header().Get("ETag")
	request := func(agent, id string) string {
		return string(planJSON(map[string]string{"agent": agent, "agent_revision": config.Agents[agent].revision(), "id": id, "user": "explicit-task"}))
	}
	task := request("review", "evaluate")
	if sessionCall(handler, bob, "POST", path+"/children", task, tag).Code != 403 ||
		sessionCall(handler, alice, "POST", path+"/children", request("private", "hidden"), tag).Code != 403 ||
		sessionCall(handler, alice, "POST", path+"/children", request("lead", "self"), tag).Code != 403 ||
		sessionCall(handler, alice, "POST", path+"/children", task, `"stale"`).Code != 412 {
		t.Fatal("delegation policy not enforced")
	}

	start := func() (string, <-chan struct{}) {
		t.Helper()
		out := sessionCall(handler, alice, "POST", path+"/children", task, tag)
		var result struct{ Session string }
		if out.Code != 202 || json.Unmarshal(out.Body.Bytes(), &result) != nil || result.Session == "" ||
			out.Header().Get("Location") != "/v1/sessions/"+result.Session+"/turns/evaluate" {
			t.Fatalf("unexpected child admission %d %s",
				out.Code,
				out.Body.String())
		}

		<-started
		handler.mu.Lock()
		defer handler.mu.Unlock()
		return "/" + result.Session, handler.turns[result.Session].done
	}
	child, done := start()
	if sessionCall(handler, alice, "POST", path+"/children", task, tag).Code != 409 ||
		sessionCall(handler, alice, "POST", path+"/children", request("review", "another"), tag).Code != 429 ||
		sessionCall(handler, bob, "GET", child, "", "").Code != 404 {
		t.Fatal("duplicate, capacity or privacy boundary failed")
	}

	finish <- struct{}{}
	<-done
	result := sessionCall(handler, alice, "GET", child, "", "")
	childTag := result.Header().Get("ETag")
	if !strings.Contains(result.Body.String(), "child-answer") || strings.Contains(result.Body.String(), "parent-secret") ||
		strings.Contains(sessionCall(handler, alice, "GET", path, "", "").Body.String(), "child-answer") ||
		sessionCall(handler, alice, "POST", child+"/children", request("lead", "nested"), childTag).Code != 403 ||
		sessionCall(handler, alice, "POST", child+"/fork", `{}`, childTag).Code != 403 ||
		sessionCall(handler, alice, "POST", child+"/export", "", childTag).Code != 403 {
		t.Fatal("child result leaked, was not retained, or allowed further action")
	}

	if sessionCall(handler, alice, "DELETE", child, "", childTag).Code != 204 {
		t.Fatal("owner could not remove a finished child")
	}

	child, done = start()
	if sessionCall(handler, bob, "POST", path+"/children/cancel", "", tag).Code != 404 ||
		sessionCall(handler, alice, "POST", path+"/children/cancel", "", `"wrong"`).Code != 412 {
		t.Fatal("unauthorized child cancellation")
	}

	cancel := sessionCall(handler, alice, "POST", path+"/children/cancel", "", tag)
	if cancel.Code != 200 || !strings.Contains(cancel.Body.String(), `"canceled":1`) {
		t.Fatal("child cancellation not acknowledged")
	}

	<-stopped
	<-done
	if !strings.Contains(sessionCall(handler, alice, "GET", child+"/task", "", "").Body.String(), `"canceled"`) ||
		!strings.Contains(sessionCall(handler, alice, "GET", path, "", "").Body.String(), "prior-answer") {
		t.Fatal("cancel lost the parent transcript or child outcome")
	}

	childTag = sessionCall(handler, alice, "GET", child, "", "").Header().Get("ETag")
	if sessionCall(handler, alice, "DELETE", child, "", childTag).Code != 204 {
		t.Fatal("owner could not remove a canceled child")
	}

	child, done = start()
	if sessionCall(handler, alice, "PATCH", path, `{"reset":true}`, tag).Code != 200 {
		t.Fatal("parent reset failed")
	}

	<-stopped
	<-done
	if sessionCall(handler, alice, "GET", child, "", "").Code != 404 || calls.Load() != 3 {
		t.Fatal("child survived parent reset or replayed work")
	}
}

func TestAgentSession(t *testing.T) {
	config, options, alice, bob, calls := agentFixture(t)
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
	bind := func(name string) string {
		return string(planJSON(map[string]string{"agent": name, "agent_revision": config.Agents[name].revision()}))
	}
	original := bind("review")
	if sessionCall(handler, bob, "POST", "", original, "").Code != 409 ||
		sessionCall(handler, alice, "POST", "", `{"agent":"review"}`, "").Code != 400 {
		t.Fatal("unavailable or unpinned agent assigned")
	}

	created := sessionCall(handler, alice, "POST", "", original, "")
	var chat conversation
	if created.Code != 201 || json.Unmarshal(created.Body.Bytes(), &chat) != nil || chat.AgentRevision != config.Agents["review"].revision() {
		t.Fatal("missing saved agent binding")
	}

	path := "/" + chat.ID
	call := func(model, tag string, status int) {
		t.Helper()
		body := planJSON(map[string]string{"model": model, "input": "write this", "instructions": "extra"})
		req := httptest.NewRequest("POST", "/v1/"+ResponsesAPI, strings.NewReader(string(body)))
		req.Header.Set("Authorization", "Bearer "+alice)
		req.Header.Set(sessionHeader, chat.ID)
		req.Header.Set("If-Match", tag)
		out := httptest.NewRecorder()
		handler.ServeHTTP(out, req)
		if out.Code != status || status == 200 && !strings.Contains(out.Body.String(), `"model":"agent:write"`) {
			t.Fatalf("stateful %s: %d %s",
				model,
				out.Code,
				out.Body.String())
		}
	}
	call(ModelID, created.Header().Get("ETag"), 409)
	first := sessionCall(handler, alice, "POST", path+"/turns", `{"id":"one","user":"review this"}`, created.Header().Get("ETag"))
	if first.Code != 200 || !strings.Contains(first.Body.String(), "review-result") {
		t.Fatal("agent not used for session turn")
	}

	tag := first.Header().Get("ETag")
	for _, removed := range []bool{false, true} {
		if err := handler.Close(); err != nil {
			t.Fatal(err)
		}

		if removed {
			delete(config.Agents, "review")
		} else {
			config.Agents["review"] = AgentProfile{Users: []string{"alice"}, Instructions: "changed"}
		}

		handler = open()
		read := sessionCall(handler, alice, "GET", path, "", "")
		if read.Code != 200 || !strings.Contains(read.Body.String(), "review-result") || read.Header().Get("ETag") != tag {
			t.Fatal("profile change hid or changed the transcript")
		}

		if sessionCall(handler, alice, "POST", path+"/turns", `{"id":"two","user":"try again"}`, tag).Code != 409 ||
			sessionCall(handler, alice, "PATCH", path, original, tag).Code != 409 {
			t.Fatal("stale profile allowed a send or rebind")
		}

		call("agent:review", tag, 409)
	}

	if calls.Load() != 1 || sessionCall(handler, alice, "PATCH", path, bind("write"), created.Header().Get("ETag")).Code != 412 {
		t.Fatal("blocked requests dispatched or stale metadata accepted")
	}

	rebound := sessionCall(handler, alice, "PATCH", path, bind("write"), tag)
	if rebound.Code != 200 || rebound.Header().Get("ETag") == tag {
		t.Fatal("explicit rebind failed")
	}

	call("agent:write", rebound.Header().Get("ETag"), 200)
	if calls.Load() != 2 {
		t.Fatal("rebind did not restore generation")
	}
}
