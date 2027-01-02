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
	"testing"
	"time"

	"github.com/heucuva/llmgw/extension"
	"github.com/heucuva/llmgw/internal/units"
)

func skillFixture(t *testing.T) *memoryFixture {
	t.Helper()
	f := newMemoryFixture(t)
	f.config.Sessions.Skills = &SkillPolicy{MaxSkills: 8, MaxVersions: 3, MaxBytes: 8192, ContextBytes: 4096}
	for _, name := range []string{"alice", "bob"} {
		f.config.ListenerAccess.Users[name] = append(f.config.ListenerAccess.Users[name], scopeSkillRead, scopeSkillUse, scopeSkillWrite, scopeSkillShare)
	}
	return f
}

func TestSkillSuggestions(t *testing.T) {
	f := skillFixture(t)
	f.config.Sessions.Skills.SuggestionSpace = "local"
	data := []byte("---\nname: brief\ndescription: Write a brief\n---\nprivate-instruction")
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "brief"), 0700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(dir, "brief", skillFilename), data, 0600); err != nil {
		t.Fatal(err)
	}

	f.config.Sessions.Skills.Roots = []SkillRoot{{
		Source: "bundled", Directory: dir, Users: []string{"alice", "bob"},
		Pins: map[string]SkillPin{"brief": {SHA256: extension.Digest(data)}},
	}}
	f.config.ListenerAccess.Users["bob"] = slices.DeleteFunc(f.config.ListenerAccess.Users["bob"], func(s string) bool { return s == scopeSkillUse })
	f.config.ListenerAccess.Users["bob"] = append(f.config.ListenerAccess.Users["bob"], scopeChat, scopeSessionRead, scopeSessionWrite)
	browser := httptest.NewUnstartedServer(nil)
	defer browser.Close()
	f.config.Sessions.WebChat = &WebChatPolicy{Listen: browser.Listener.Addr().String(), CodeTTL: units.Duration(time.Minute), GrantTTL: units.Duration(time.Hour), MaxCodes: 2, MaxGrants: 2}
	f.config.ListenerAccess.Users["alice"] = append(f.config.ListenerAccess.Users["alice"], scopeWebChatLogin)
	f.start()
	browser.Config.Handler = f.server.Config.Handler.(*Handler).WebChat(http.NotFoundHandler())
	browser.Start()
	base, tag := createConversation(t, f, `{}`)
	const input = `{"id":"one","user":"summarize this"}`
	reply, saved := f.request(f.alice, "POST", base+"/turns", input, tag, 200)
	if !strings.Contains(reply, `"skill_suggestions":["brief"]`) || strings.Contains(reply, "Write a brief") ||
		strings.Contains(f.drain(), "private-instruction") {
		t.Fatalf("expected a name-only recommendation: %s", reply)
	}

	history, _ := f.request(f.alice, "GET", base, "", "", 200)
	if strings.Contains(history, "brief") {
		t.Fatal("stored a suggestion as conversation history")
	}

	code, _ := f.request(f.alice, "POST", "/v1/webchat/code", "", "", 200)
	var receipt struct{ Code string }
	if err := json.Unmarshal([]byte(code), &receipt); err != nil {
		t.Fatal(err)
	}
	post := func(path, auth, body, revision string, status int) string {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), "POST", browser.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Origin", browser.URL)
		req.Header.Set("Authorization", auth)
		if revision != "" {
			req.Header.Set("If-Match", revision)
		}

		response, err := browser.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		data, err := io.ReadAll(response.Body)
		if err != nil || response.StatusCode != status {
			t.Fatalf("WebChat %s: %d %v", path, response.StatusCode, err)
		}
		return string(data)
	}
	var login struct{ Grant string }
	if err := json.Unmarshal([]byte(post("/v1/login", "Code "+receipt.Code, "", "", 200)), &login); err != nil {
		t.Fatal(err)
	}
	auth := "Bearer " + login.Grant
	post(base+"/turns", auth, `{"id":"two","user":"write","skills":[{"id":"x","revision":"y"}],"allow_skill_routing":true}`, saved.Get("ETag"), 403)
	web := post(base+"/turns", auth, `{"id":"two","user":"summarize"}`, saved.Get("ETag"), 200)
	if !strings.Contains(web, `"skill_suggestions":["brief"]`) || strings.Contains(web, "private-instruction") ||
		strings.Contains(web, "Write a brief") || strings.Contains(web, "bundled:") || strings.Contains(f.drain(), "private-instruction") {
		t.Fatal("WebChat must show names only without routing skill content")
	}

	session, headers := f.request(f.bob, "POST", "/v1/sessions", `{}`, "", 201)
	var chat conversation
	if err := json.Unmarshal([]byte(session), &chat); err != nil {
		t.Fatal(err)
	}
	reply, _ = f.request(f.bob, "POST", "/v1/sessions/"+chat.ID+"/turns", input, headers.Get("ETag"), 200)
	if strings.Contains(reply, "skill_suggestions") || strings.Contains(f.drain(), "brief") {
		t.Fatal("recommended a skill without use permission")
	}
}

func TestSkillSelection(t *testing.T) {
	f := skillFixture(t)
	f.config.Prompts.SkillContext = "Fixture skill guidance:"
	p := f.config.Sessions.Skills
	agent := AgentProfile{Users: []string{"alice"}, Instructions: "help"}
	f.config.Agents = map[string]AgentProfile{"lead": agent}
	data := []byte("---\nname: brief\ndescription: Write a brief\n---\nuse-short-paragraphs")
	for _, source := range []string{"bundled", "managed", "personal"} {
		root := SkillRoot{Directory: t.TempDir(), Source: source, Users: []string{"alice"}, Agents: []string{"lead"}, Pins: make(map[string]SkillPin)}
		base := filepath.Join(root.Directory, "brief")
		if err := os.Mkdir(base, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(base, skillFilename), data, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(base, "notes.txt"), []byte("resource-canary"), 0600); err != nil {
			t.Fatal(err)
		}
		if source != "personal" {
			root.Pins["brief"] = SkillPin{SHA256: extension.Digest(data), Resources: map[string]string{"notes.txt": extension.Digest([]byte("resource-canary"))}}
		}
		root.Pins["other"] = SkillPin{SHA256: extension.Digest(data), Platforms: []string{"unsupported"}}
		p.Roots = append(p.Roots, root)
	}
	stop := f.start()
	base, tag := createConversation(t, f, `{"agent":"lead","agent_revision":"`+agent.revision()+`"}`)
	in := skillRequest{Session: filepath.Base(base)}
	body, _ := f.request(f.alice, "POST", "/v1/skills/list", string(planJSON(in)), "", 200)
	var result struct{ Skills []skillView }
	if json.Unmarshal([]byte(body), &result) != nil || !strings.Contains(body, "unreviewed") || !strings.Contains(body, "unsupported platform") ||
		!strings.Contains(body, "shadowing denied") || strings.Contains(body, "resource-canary") {
		t.Fatalf("unexpected review list %s", body)
	}
	in.skillReference = result.Skills[0].skillReference
	preview, _ := f.request(f.alice, "POST", "/v1/skills/preview", string(planJSON(in)), "", 200)
	if !strings.Contains(preview, "resource-canary") {
		t.Fatal("resource missing from review")
	}
	send := func(body string, want int) string {
		t.Helper()
		_, headers := f.request(f.alice, "POST", base+"/turns", body, tag, want)
		if want == 200 {
			tag = headers.Get("ETag")
		}
		return f.drain()
	}
	selection := string(planJSON([]skillReference{in.skillReference}))
	send(`{"id":"one","user":"manual","skills":`+selection+`}`, 403)
	got := send(`{"id":"one","user":"manual","allow_skill_routing":true,"skills":`+selection+`}`, 200)
	if !strings.Contains(got, "resource-canary") || !strings.Contains(got, "use-short-paragraphs") || !strings.Contains(got, "Fixture skill guidance:") {
		t.Fatal("reviewed instructions missing")
	}
	in.Trigger, in.AllowRouting = "draft brief", true
	f.request(f.alice, "POST", "/v1/skills/auto", string(planJSON(in)), "", 200)
	stop()
	f.start()
	if strings.Contains(send(`{"id":"two","user":"plain"}`, 200), "resource-canary") {
		t.Fatal("skill leaked across turns")
	}
	if !strings.Contains(send(`{"id":"three","user":"draft brief"}`, 200), "resource-canary") {
		t.Fatal("durable trigger missing")
	}
	if err := os.WriteFile(filepath.Join(p.Roots[0].Directory, "brief", "notes.txt"), []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := send(`{"id":"four","user":"draft brief"}`, 412); got != "" {
		t.Fatal("stale skill routed")
	}
}

func TestSkillLearning(t *testing.T) {
	f := skillFixture(t)
	f.start()
	base, tag := createConversation(t, f, `{}`)
	f.request(f.alice, "POST", base+"/turns", `{"id":"one","user":"sample"}`, tag, 200)
	f.drain()
	op := func(key, action string, in skillRequest, want int) string {
		t.Helper()
		data, _ := f.request(key, "POST", "/v1/skills/"+action, string(planJSON(in)), "", want)
		return data
	}
	draft := func(action string, in skillRequest) skillReference {
		t.Helper()
		data := op(f.alice, action, in, 200)
		var result struct {
			ID    string
			Draft skillVersion
		}
		if json.Unmarshal([]byte(data), &result) != nil || result.Draft.Revision == "" {
			t.Fatal("draft missing")
		}
		return skillReference{result.ID, result.Draft.Revision}
	}
	in := skillRequest{Name: "learned", Session: filepath.Base(base), Turn: "one"}
	op(f.alice, "generate", in, 400)
	in.AllowRouting = true
	ref := draft("generate", in)
	if !strings.Contains(f.drain(), "sample") {
		t.Fatal("selected turn not routed")
	}
	ref = draft("draft", skillRequest{skillReference: ref, Text: "edited-instructions"})
	in = skillRequest{skillReference: ref, Recipient: "bob"}
	op(f.alice, "publish", in, 200)
	op(f.bob, "preview", in, 404)
	op(f.alice, "share", in, 200)
	if !strings.Contains(op(f.bob, "preview", in, 200), "edited-instructions") {
		t.Fatal("shared review missing")
	}
	op(f.bob, "undo", in, 404)
	op(f.alice, "revoke", in, 200)
	op(f.bob, "preview", in, 404)
	second := draft("draft", skillRequest{skillReference: ref, Text: "replacement"})
	op(f.alice, "publish", skillRequest{skillReference: second}, 200)
	op(f.alice, "undo", skillRequest{skillReference: second}, 200)
	history := op(f.alice, "history", in, 200)
	if !strings.Contains(history, "edited-instructions") || strings.Contains(history, "replacement") || !strings.Contains(history, "generate:") {
		t.Fatal("undo lost provenance or prior revision")
	}
}

func TestSkillLessonSelection(t *testing.T) {
	f := skillFixture(t)
	f.config.Prompts.SkillDraft = "Draft fixture lesson."
	f.config.Sessions.Skills.MaxBytes = 128
	f.config.Sessions.Skills.ContextBytes = 128
	f.start()
	base, tag := createConversation(t, f, `{}`)
	for _, text := range []string{"first-example", "unselected", "last-example", strings.Repeat("x", 128)} {
		_, headers := f.request(f.alice, "POST", base+"/turns", string(planJSON(map[string]string{
			"id": text[:5], "user": text,
		})), tag, 200)
		tag = headers.Get("ETag")
	}
	f.drain()

	in := skillRequest{Name: "lesson", Session: filepath.Base(base), AllowRouting: true}
	for _, tc := range []struct {
		turns []string
		want  int
	}{
		{[]string{}, 400},
		{[]string{"first", "first"}, 400},
		{[]string{"first", "missing"}, 404},
		{[]string{"first", "xxxxx"}, 413},
	} {
		in.Turns = tc.turns
		f.request(f.alice, "POST", "/v1/skills/generate", string(planJSON(in)), "", tc.want)
	}

	in.Turns, in.Turn = []string{"last-", "first"}, "first"
	f.request(f.alice, "POST", "/v1/skills/generate", string(planJSON(in)), "", 400)
	in.Turn = ""
	draft, _ := f.request(f.alice, "POST", "/v1/skills/draft", string(planJSON(in)), "", 200)
	if !strings.Contains(draft, `"text":"answer\n\nanswer"`) || f.drain() != "" {
		t.Fatal("local draft did not use just the selected answers or unexpectedly contacted a model")
	}

	result, _ := f.request(f.alice, "POST", "/v1/skills/generate", string(planJSON(in)), "", 200)
	payload := f.drain()
	first, last := strings.Index(payload, "first-example"), strings.Index(payload, "last-example")
	if last < 0 || first <= last || strings.Contains(payload, "unselected") || !strings.Contains(result, ":last-,first:") ||
		!strings.Contains(payload, "Draft fixture lesson.") {
		t.Fatal("lesson or saved provenance did not preserve the exact ordered selection")
	}
}

func TestSkillGenerationAdmission(t *testing.T) {
	f := skillFixture(t)
	f.config.Sessions.Skills.MaxSkills = 1
	f.start()
	base, tag := createConversation(t, f, `{}`)
	f.request(f.alice, "POST", base+"/turns", `{"id":"one","user":"sample"}`, tag, 200)
	f.drain()

	op := func(key, action string, in skillRequest, want int) string {
		t.Helper()
		data, _ := f.request(key, "POST", "/v1/skills/"+action, string(planJSON(in)), "", want)
		return data
	}
	create := func(key string) skillReference {
		t.Helper()
		var result struct {
			ID    string
			Draft skillVersion
		}
		data := op(key, "draft", skillRequest{Name: "lesson", Text: "existing"}, 200)
		if err := json.Unmarshal([]byte(data), &result); err != nil {
			t.Fatal(err)
		}
		return skillReference{ID: result.ID, Revision: result.Draft.Revision}
	}

	alice, bob := create(f.alice), create(f.bob)
	private := skillRequest{skillReference: bob}
	before := op(f.bob, "history", private, 200)
	in := skillRequest{Name: "lesson", Session: filepath.Base(base), Turn: "one", AllowRouting: true}
	op(f.alice, "generate", in, 413)
	in.Name = strings.Repeat("a", skillNameLimit+1)
	op(f.alice, "generate", in, 400)
	in.Name, in.skillReference = "lesson", bob
	op(f.alice, "generate", in, 404)
	in.skillReference = skillReference{ID: alice.ID, Revision: "stale"}
	op(f.alice, "generate", in, 412)
	if f.drain() != "" {
		t.Fatal("inadmissible draft incurred inference")
	}

	// Simulate a concurrent edit while the provider has the request.
	f.mu.Lock()
	f.onChat = func() {
		err := f.config.Sessions.access(f.options.Assistant, func(index sessionIndex, _ time.Time) (bool, error) {
			index.Skills[alice.ID].Draft.Revision = "edited"
			return true, nil
		})
		if err != nil {
			t.Error(err)
		}
	}
	f.mu.Unlock()
	in.skillReference = alice
	op(f.alice, "generate", in, 412)
	if !strings.Contains(f.drain(), "sample") {
		t.Fatal("expected an admitted request before the edit")
	}

	f.mu.Lock()
	f.onChat = nil
	f.mu.Unlock()
	in.Revision, in.Name = "edited", ""
	var result struct{ Draft skillVersion }
	text := op(f.alice, "generate", in, 200)
	if json.Unmarshal([]byte(text), &result) != nil || !strings.HasPrefix(result.Draft.Source, "generate:") {
		t.Fatal("regeneration did not replace manual provenance")
	}

	in = skillRequest{skillReference: skillReference{ID: alice.ID, Revision: result.Draft.Revision}}
	op(f.alice, "publish", in, 200)
	op(f.alice, "undo", in, 200)
	if op(f.bob, "history", private, 200) != before {
		t.Fatal("undo changed a different user's lesson")
	}
}
