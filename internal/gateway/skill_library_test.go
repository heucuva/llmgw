package gateway

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/heucuva/llmgw/extension"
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

func TestSkillSelection(t *testing.T) {
	f := skillFixture(t)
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
	if !strings.Contains(got, "resource-canary") || !strings.Contains(got, "use-short-paragraphs") {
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
