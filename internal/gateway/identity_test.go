package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/heucuva/llmgw/internal/units"
)

func identityFixture() *IdentityPolicy {
	return &IdentityPolicy{TTL: units.Duration(time.Minute), MaxPending: 6, MaxReceipts: 5}
}

func TestIdentityLinks(t *testing.T) {
	f := newMemoryFixture(t)
	access := f.config.ListenerAccess
	access.Users["alice"] = append(access.Users["alice"], scopePair, scopeReceipts)
	access.Users["bridge"] = []string{scopeBridge}
	access.Profiles = map[string]AccessProfile{"questions": {Scopes: AccessRule{Allow: []string{scopeChat}}}}
	access.Identity = identityFixture()
	sender := IdentitySender{Account: "ac", Channel: "local", Peer: "member", Group: "team", Device: "phone"}
	access.Identity.Registrations = map[string]IdentityRegistration{
		"phone": {Sender: sender, User: "alice", Bridge: "bridge", KeyName: "inbox", Profile: "questions"},
	}
	f.config.Agents = map[string]AgentProfile{
		"one": {Users: []string{"alice"}, Instructions: "first-role"},
		"two": {Users: []string{"alice"}, Instructions: "second-role", Projects: map[string]string{"red": t.TempDir()}},
	}
	routes := []IdentityBinding{
		{Account: "ac", Peer: "member", Thread: "release", Agent: "two", Project: "red"},
		{Account: "ac", Agent: "two"},
		{Account: "ac", Peer: "member", Agent: "one"},
	}
	access.Identity.Bindings = append(slices.Clone(routes), routes[0])
	if f.config.Validate() == nil {
		t.Fatal("accepted ambiguous route")
	}

	access.Identity.Bindings = routes
	for _, ext := range []string{".yaml", ".json", ".explicit.yaml", ".explicit.json"} {
		f.config.ExplicitDefaults = strings.Contains(ext, "explicit")
		path := filepath.Join(t.TempDir(), "profile"+ext)
		if err := f.config.Save(path); err != nil {
			t.Fatal(err)
		}

		loaded, err := Load(path)
		if err != nil || !reflect.DeepEqual(loaded.ListenerAccess, access) {
			t.Fatal("lost identity policy", err)
		}
	}

	bridge, other := f.issue("bridge", "inbox", false), f.issue("bridge", "other", false)
	stop := f.start()
	const base = "/v1/identity/links/phone"
	ask := bridgeQuestion{Sender: sender, Thread: "release", Text: "new question", AllowRouting: true}
	req := f.request
	req(bridge, "POST", base+"/ask", string(planJSON(ask)), "", 403)
	req(f.bob, "POST", base+"/code", "", "", 403)
	pair := func() string {
		t.Helper()
		body, _ := req(f.alice, "POST", base+"/code", "", "", 200)
		var code struct{ Code string }
		if json.Unmarshal([]byte(body), &code) != nil || code.Code == "" {
			t.Fatal("missing code")
		}

		return string(planJSON(map[string]any{"sender": sender, "code": code.Code}))
	}
	code := pair()
	req(other, "POST", base+"/redeem", code, "", 403)
	req(bridge, "POST", base+"/redeem", code, "", 200)
	req(bridge, "POST", base+"/redeem", code, "", 403)
	req(bridge, "POST", base+"/ask", strings.Replace(string(planJSON(ask)), "member", "unknown", 1), "", 403)
	ask.AllowRouting = false
	req(bridge, "POST", base+"/ask", string(planJSON(ask)), "", 403)
	ask.AllowRouting = true
	if f.drain() != "" {
		t.Fatal("unauthorized inference")
	}

	reply, _ := req(bridge, "POST", base+"/ask", string(planJSON(ask)), "", 200)
	if !strings.Contains(reply, `"project":"red"`) || !strings.Contains(reply, `"agent":"two"`) || !strings.Contains(f.drain(), "second-role") {
		t.Fatal("specific thread did not override peer")
	}

	ask.Thread, ask.Text = "different", "next question"
	f.alice = f.issue("alice", "desktop", true)
	stop()
	stop = f.start()
	req(bridge, "POST", base+"/ask", string(planJSON(ask)), "", 403)
	req(f.alice, "POST", base+"/confirm", "", "", 200)
	req(bridge, "POST", base+"/ask", string(planJSON(ask)), "", 200)
	if payload := f.drain(); !strings.Contains(payload, "first-role") || strings.Contains(payload, "second-role") || strings.Contains(payload, "new question") {
		t.Fatal("stateless paired request inherited another context")
	}

	req(f.alice, "DELETE", base, "", "", 200)
	req(bridge, "POST", base+"/ask", string(planJSON(ask)), "", 403)
	code = pair()
	req(bridge, "POST", base+"/redeem", code, "", 200)
	receipts, _ := req(f.alice, "GET", "/v1/identity/receipts", "", "", 200)
	if strings.Contains(receipts, "question") || strings.Contains(receipts, "code") || strings.Count(receipts, `"outcome"`) != 5 {
		t.Fatal("unbounded or unredacted decision history")
	}

	stop()
	bridge = f.issue("bridge", "inbox", true)
	stop = f.start()
	req(f.alice, "POST", base+"/confirm", "", "", 403)
	req(bridge, "POST", base+"/redeem", pair(), "", 200)
	if err := f.options.Keys.DeleteFor("alice", "desktop"); err != nil {
		t.Fatal(err)
	}

	f.alice = f.issue("alice", "desktop", false)
	req(bridge, "POST", base+"/ask", string(planJSON(ask)), "", 403)
	stop()
	access.Identity.TTL = units.Duration(time.Nanosecond)
	f.start()
	req(bridge, "POST", base+"/redeem", pair(), "", 403)
}

func TestIdentityNarrowing(t *testing.T) {
	f := newWorkFixture(t)
	access := f.config.ListenerAccess
	access.UserProfiles = map[string]string{"alice": "narrow"}
	access.Profiles = map[string]AccessProfile{"narrow": {
		Scopes:       AccessRule{Deny: []string{scopeWorkSchedule}},
		Destinations: AccessRule{Allow: []string{"approved"}, Deny: []string{"approved"}},
		Limit:        &ListenerLimit{Requests: 2, Window: units.Duration(time.Minute)},
	}}
	f.start()
	input := f.spec("lead", "test")
	input.Webhook = "approved"
	f.request(f.alice, "POST", "/v1/work/tasks", string(planJSON(input)), "", 403)
	sibling := f.issue("alice", "alternate", false)
	f.request(sibling, "POST", "/v1/work/jobs", string(planJSON(input)), "", 403)
	f.request(f.issue("alice", "desktop", true), "GET", "/v1/work", "", "", 429)
	if f.calls.Load() != 0 || f.delivered.Load() != 0 {
		t.Fatal("denied destination executed")
	}
}

func TestIdentityWebhookReview(t *testing.T) {
	f := newWorkFixture(t)
	policy := identityFixture()
	policy.Webhooks = map[string]string{"approved": "reviewer"}
	f.config.ListenerAccess.Identity = policy
	f.config.ListenerAccess.Users["reviewer"] = []string{scopeDecideAction}
	reviewer := f.issue("reviewer", "sign", false)
	stop := f.start()
	input := f.spec("lead", "answer")
	input.Webhook = "approved"
	id := f.create(input)
	path := "/v1/work/items/" + id
	review := func() string {
		t.Helper()
		item := f.get(id, "held")
		tag := `"` + item.Revision + `"`
		f.request(f.alice, "POST", path+"/resume", "", tag, 403)
		body, _ := f.request(f.alice, "POST", path+"/review", "", tag, 202)
		var ticket reviewTicket
		if json.Unmarshal([]byte(body), &ticket) != nil || ticket.ID == "" {
			t.Fatal("missing review")
		}

		approval := "/v1/actions/" + ticket.ID
		body, _ = f.request(reviewer, "GET", approval, "", "", 200)
		var action reviewedAction
		if json.Unmarshal([]byte(body), &action) != nil || action.Input != `{"id":"`+id+`","result":"done"}` || !strings.HasSuffix(action.URL, "/hook") {
			t.Fatal("reviewer did not see exact delivery")
		}

		f.request(reviewer, "POST", approval, `{"approve":true}`, "", 200)
		if f.delivered.Load() != 0 {
			t.Fatal("approval alone sent a delivery")
		}

		return `{"approval":"` + ticket.ID + `"}`
	}
	body := review()
	stop()
	f.start()
	tag := `"` + f.get(id, "held").Revision + `"`
	f.request(f.alice, "POST", path+"/resume", body, tag, 403)
	f.request(f.alice, "POST", path+"/resume", review(), tag, 200)
	f.get(id, "delivered")
	if f.delivered.Load() != 1 || f.calls.Load() != 1 {
		t.Fatal("expected one generation and exactly one approved send")
	}
}

func TestIdentityToolReview(t *testing.T) {
	config, options := sessionFixture(t)
	config.Sessions.QuotaBytes = 1 << 20
	tools, _ := managedToolFixture(t)
	config.ManagedTools = tools.ManagedTools
	buildWASIFixture(t, config.ManagedTools)
	access := config.ListenerAccess
	access.Users["reader"] = []string{scopeToolsRead, scopeToolsInvoke}
	access.Users["alice"] = append(access.Users["alice"], scopeToolsRead, scopeToolsInvoke, scopeReceipts, scopeDecideAction)
	access.Users["reviewer"] = []string{scopeDecideAction}
	access.Identity = identityFixture()
	access.Identity.Tools = map[string]string{"echo": "reviewer"}
	access.UserProfiles = map[string]string{"reader": "narrow"}
	access.Profiles = map[string]AccessProfile{"narrow": {Tools: AccessRule{Deny: []string{"echo"}}}}
	config.Agents = map[string]AgentProfile{
		"edit": {Users: []string{"alice"}, Instructions: "edit", Tools: &AgentToolPolicy{Allow: []string{"echo"}, Limit: ListenerLimit{Requests: 1, Window: units.Duration(time.Minute)}}},
	}
	f := &libraryFixture{config: config, options: options, t: t}
	alice := f.issue("alice", "desktop", false)
	sibling := f.issue("alice", "phone", false)
	reviewer := f.issue("reviewer", "sign", false)
	reader := f.issue("reader", "client", false)
	f.start()
	const invoke = "/tools/invoke"
	const args = `"tool":"echo","args":{"text":"unique-input"}`
	agent := `"agent":"edit","agent_revision":"` + config.Agents["edit"].revision() + `",`
	f.request(reader, "GET", "/v1/tools/echo", "", "", 404)
	f.request(reader, "POST", invoke, "{"+args+"}", "", 404)
	f.request(alice, "POST", invoke, "{"+args+"}", "", 403)
	review := func() string {
		t.Helper()
		body, _ := f.request(alice, "POST", invoke, `{"review":true,`+agent+args+`}`, "", 202)
		var ticket reviewTicket
		if json.Unmarshal([]byte(body), &ticket) != nil || ticket.ID == "" {
			t.Fatal("missing review")
		}

		path := "/v1/actions/" + ticket.ID
		f.request(alice, "POST", path, `{"approve":true}`, "", 403)
		body, _ = f.request(reviewer, "GET", path, "", "", 200)
		if !strings.Contains(body, `"input":"unique-input"`) {
			t.Fatal("missing exact tool input")
		}

		f.request(reviewer, "POST", path, `{"approve":true}`, "", 200)
		return `{"approval":"` + ticket.ID + `",` + agent + args + `}`
	}
	body := review()
	f.request(sibling, "POST", invoke, body, "", 403)
	f.request(alice, "POST", invoke, strings.Replace(body, "unique-input", "changed", 1), "", 403)
	f.request(alice, "POST", invoke, strings.Replace(body, agent, "", 1), "", 403)
	status := make(chan int, 2)
	for range 2 {
		go func() {
			req, err := http.NewRequestWithContext(t.Context(), "POST", f.server.URL+invoke, strings.NewReader(body))
			if err != nil {
				status <- 0
				return
			}

			req.Header.Set("Authorization", "Bearer "+alice)
			res, err := f.server.Client().Do(req)
			if err != nil {
				status <- 0
				return
			}

			defer res.Body.Close()
			io.Copy(io.Discard, res.Body)
			status <- res.StatusCode
		}()
	}

	got := []int{<-status, <-status}
	slices.Sort(got)
	if !slices.Equal(got, []int{200, 403}) {
		t.Fatal("approval consumption was not atomic", got)
	}

	f.request(alice, "POST", invoke, review(), "", 429)
	receipts, _ := f.request(alice, "GET", "/v1/identity/receipts", "", "", 200)
	if strings.Contains(receipts, "unique-input") || strings.Contains(receipts, "changed") {
		t.Fatal("tool arguments leaked into receipts")
	}

	body = review()
	f.issue("reviewer", "sign", true)
	f.request(alice, "POST", invoke, body, "", 403)
}
