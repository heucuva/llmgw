package gateway

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/units"
)

func notificationSettings() NotificationPolicy {
	return NotificationPolicy{
		CodeTTL: units.Duration(time.Minute), GrantTTL: units.Duration(time.Hour), MaxClients: 1, MaxMessages: 1, TextBytes: 4,
	}
}

func TestNotificationPolicy(t *testing.T) {
	config := DefaultConfig()
	testVault(t, &config)
	config.ListenerAccess = &ListenerAccess{Users: map[string][]string{"alice": {scopeNotifyPair, scopeNotifySend}}}
	before := config
	policy := notificationSettings()
	config.Notifications = &policy
	if profileDiff(before, config).State != "restart" || policy.validate(nil) == nil {
		t.Fatal("notification policy requires listener permissions and a restart")
	}

	for _, change := range []func(*NotificationPolicy){
		func(policy *NotificationPolicy) { policy.CodeTTL = 0 }, func(policy *NotificationPolicy) { policy.GrantTTL = 0 },
		func(policy *NotificationPolicy) { policy.MaxClients = 0 }, func(policy *NotificationPolicy) { policy.MaxMessages = 0 },
		func(policy *NotificationPolicy) { policy.TextBytes = 0 },
	} {
		invalid := policy
		change(&invalid)
		if invalid.validate(config.ListenerAccess) == nil {
			t.Fatal("accepted missing notification limit")
		}
	}

	for _, extension := range []string{".json", ".yaml"} {
		for _, explicit := range []bool{false, true} {
			config.ExplicitDefaults = explicit
			path := filepath.Join(t.TempDir(), "profile"+extension)
			if err := config.Save(path); err != nil {
				t.Fatal(err)
			}

			loaded, err := Load(path)
			if err != nil || loaded.Notifications == nil || *loaded.Notifications != policy {
				t.Fatal("lost notification policy", err)
			}
		}
	}
}

func TestNotificationState(t *testing.T) {
	now := time.Now().UTC()
	entry := apikey.Entry{Username: "alice", ID: "one", Expires: now.Add(5 * time.Minute)}
	other := apikey.Entry{Username: "alice", ID: "two"}
	active := map[string]apikey.Entry{entry.ID: entry, other.ID: other}
	hub := newNotificationHub(notificationSettings())
	first, code, err := hub.issue(entry, "desk", now)
	if err != nil || code == "" || first.Paired || !first.Expires.Equal(now.Add(time.Minute)) {
		t.Fatal("incorrect pending client", err)
	}

	if _, _, err := hub.issue(entry, "mobile", now); err != errNotifyFull {
		t.Fatal("pending code did not consume capacity")
	}

	if _, _, err := hub.redeem(code, first.Expires); err != errNotifyDenied {
		t.Fatal("accepted expired code")
	}

	now = first.Expires
	hub.prune(active, now)
	first, code, err = hub.issue(entry, "desk", now)
	if err != nil {
		t.Fatal(err)
	}

	paired, grant, err := hub.redeem(code, now)
	if err != nil || !paired.Paired || paired.ID != first.ID || grant == code || !paired.Expires.Equal(entry.Expires) || hub.lookup(code, true) != nil {
		t.Fatal("invalid client exchange", err)
	}

	if _, _, err := hub.redeem(code, now); err != errNotifyDenied {
		t.Fatal("reused a pairing code")
	}

	if _, err := hub.send(other, first.ID, "test", now); err != errNotifyMissing {
		t.Fatal("sibling sent to paired client")
	}

	if _, err := hub.send(entry, first.ID, "\u20ac\u20ac", now); err != errNotifyLarge {
		t.Fatal("ignored UTF-8 bytes")
	}

	id, err := hub.send(entry, first.ID, "test", now)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := hub.send(entry, first.ID, "more", now); err != errNotifyFull {
		t.Fatal("overfilled inbox")
	}

	client := hub.lookup(grant, true)
	if client == nil || len(client.inbox) != 1 || client.inbox[0].Text != "test" || client.acknowledge(id) != nil || client.acknowledge(id) != errNotifyMissing {
		t.Fatal("incorrect acknowledgment")
	}

	if _, err := hub.send(entry, first.ID, "next", now); err != nil {
		t.Fatal(err)
	}

	hub.prune(active, entry.Expires)
	if hub.lookup(grant, true) != nil || len(hub.clients) != 0 {
		t.Fatal("expired grant retained inbox")
	}
}

func TestNotificationHTTP(t *testing.T) {
	const (
		base    = "/v1/notifications"
		clients = base + "/clients"
		redeem  = base + "/redeem"
		inbox   = base + "/inbox"
		pair    = `{"name":"desk"}`
		text    = `{"text":"test"}`
	)
	fixture := newLibraryFixture(t, scopeNotifyPair, scopeNotifySend)
	fixture.config.Sessions, fixture.config.AssistantVault, fixture.options.Assistant = nil, nil, nil
	owner := fixture.issue("alice", "one", false)
	sibling := fixture.issue("alice", "two", false)
	request := fixture.request
	receive := func(auth, method, path string, status int, headers ...string) string {
		t.Helper()
		data, _ := fixture.authorized(auth, method, path, "", "", status, headers...)
		return strings.TrimSpace(data)
	}
	stop := fixture.start()
	request(owner, "GET", clients, "", "", 404)
	stop()
	policy := notificationSettings()
	fixture.config.Notifications = &policy
	stop = fixture.start()
	request("", "GET", clients, "", "", 401)
	request(fixture.issue("writer", "send", false), "POST", clients, pair, "", 403)
	request(owner, "POST", clients, `{"name":"bad/path"}`, "", 400)
	request(owner, "POST", clients, `{"name":"desk","action":"other"}`, "", 400)
	request(owner, "POST", clients, pair, "", 403, "Origin")
	request(owner, "POST", clients+"?x=1", pair, "", 403)
	type credential struct {
		Client notificationInfo `json:"client"`
		Code   string           `json:"code"`
		Grant  string           `json:"grant"`
	}
	issue := func(key string) credential {
		t.Helper()
		data, _ := request(key, "POST", clients, pair, "", 201)
		var issued credential
		if json.Unmarshal([]byte(data), &issued) != nil || issued.Code == "" || issued.Grant != "" || issued.Client.Paired || issued.Client.ID == "" || issued.Client.Name != "desk" {
			t.Fatal("incorrect pending client")
		}

		return issued
	}
	issued := issue(owner)
	client := clients + "/" + issued.Client.ID
	send := client + "/messages"
	code := "Code " + issued.Code
	request(owner, "POST", clients, pair, "", 409)
	request(owner, "POST", clients, `{"name":"another"}`, "", 429)
	request(owner, "POST", send, text, "", 404)
	request(owner, "POST", redeem, "", "", 401)
	request(owner, "GET", inbox, "", "", 401)
	for _, header := range []string{"Origin", "Sec-Fetch-Site", "Forwarded"} {
		receive(code, "POST", redeem, 403, header)
	}

	receive(code, "POST", redeem, 401, "Authorization")
	receive(code, "GET", inbox, 401)
	fixture.authorized(code, "POST", redeem, "{}", "", 400)
	type exchange struct {
		status int
		issued credential
	}
	results := make(chan exchange, 2)
	for range 2 {
		go func() {
			var result exchange
			defer func() { results <- result }()
			req, err := http.NewRequestWithContext(t.Context(), "POST", fixture.server.URL+redeem, nil)
			if err != nil {
				t.Error(err)
				return
			}

			req.Header.Set("Authorization", code)
			response, err := fixture.server.Client().Do(req)
			if err != nil {
				t.Error(err)
				return
			}

			defer response.Body.Close()
			result.status = response.StatusCode
			if response.Header.Get("Cache-Control") != "no-store" || json.NewDecoder(response.Body).Decode(&result.issued) != nil {
				t.Error("invalid code exchange response")
			}
		}()
	}

	first, second := <-results, <-results
	if first.status != 200 {
		first, second = second, first
	}

	if first.status != 200 || second.status != 401 || first.issued.Grant == "" || first.issued.Code != "" || second.issued.Grant != "" ||
		!first.issued.Client.Paired || first.issued.Client.ID != issued.Client.ID {
		t.Fatal("expected exactly one receive grant")
	}

	grant := "Grant " + first.issued.Grant
	receive(code, "POST", redeem, 401)
	receive(grant, "GET", clients, 401)
	receive(grant, "GET", "/v1/models", 401)
	receive(grant, "POST", redeem, 401)
	receive(grant, "POST", send, 401)
	receive(grant, "GET", inbox, 403, "Origin")
	if receive(grant, "GET", inbox, 200) != `{"data":[]}` {
		t.Fatal("unexpected initial inbox")
	}

	request(sibling, "POST", send, text, "", 404)
	request(sibling, "DELETE", client, "", "", 404)
	if list, _ := request(sibling, "GET", clients, "", "", 200); strings.TrimSpace(list) != `{"data":[]}` {
		t.Fatal("sibling learned pairing state")
	}

	partner := issue(sibling)
	var other credential
	if json.Unmarshal([]byte(receive("Code "+partner.Code, "POST", redeem, 200)), &other) != nil || other.Grant == "" {
		t.Fatal("missing sibling grant")
	}

	request(fixture.issue("reader", "pair", false), "POST", send, text, "", 403)
	request(owner, "POST", send, `{"text":"large"}`, "", 413)
	request(owner, "POST", send, `{"text":" "}`, "", 400)
	request(owner, "POST", send, `{"text":"test","link":"other"}`, "", 400)
	posted, _ := request(owner, "POST", send, text, "", 201)
	var receipt struct{ ID string }
	if json.Unmarshal([]byte(posted), &receipt) != nil || receipt.ID == "" || strings.Contains(posted, "test") {
		t.Fatal("unexpected notification receipt")
	}

	request(owner, "POST", send, text, "", 429)
	if list, _ := request(owner, "GET", clients, "", "", 200); !strings.Contains(list, issued.Client.ID) || strings.Contains(list, "test") || strings.Contains(list, issued.Code) || strings.Contains(list, first.issued.Grant) {
		t.Fatal("notification catalog exposed private data")
	}

	poll := receive(grant, "GET", inbox, 200)
	if !strings.Contains(poll, "test") || !strings.Contains(poll, receipt.ID) || receive(grant, "GET", inbox, 200) != poll || receive("Grant "+other.Grant, "GET", inbox, 200) != `{"data":[]}` {
		t.Fatal("wrong recipient or destructive inbox read")
	}

	ack := inbox + "/" + receipt.ID + "/acknowledge"
	receive("Grant "+other.Grant, "POST", ack, 404)
	receive(grant, "POST", ack, 204)
	receive(grant, "POST", ack, 404)
	request(owner, "POST", send, text, "", 201)
	request(owner, "DELETE", client, "", "", 204)
	receive(grant, "GET", inbox, 401)
	pending := issue(owner)
	fixture.issue("alice", "one", true)
	receive("Code "+pending.Code, "POST", redeem, 401)
	fixture.issue("alice", "two", true)
	receive("Grant "+other.Grant, "GET", inbox, 401)
	third := fixture.issue("alice", "three", false)
	pending = issue(third)
	handler := fixture.server.Config.Handler.(*Handler)
	handler.mu.Lock()
	handler.change = ProfileChange{State: "pending", Revision: "review"}
	handler.mu.Unlock()
	drained := handler.beginDrain("review")
	if drained == nil {
		t.Fatal("could not start notification drain")
	}

	<-drained
	receive("Code "+pending.Code, "POST", redeem, 503)
	handler.endDrain(false)
	receive("Code "+pending.Code, "POST", redeem, 401)
	pending = issue(third)
	stop()
	fixture.start()
	receive("Code "+pending.Code, "POST", redeem, 401)
}
