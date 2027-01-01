package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/heucuva/llmgw/internal/units"
)

func TestReminderState(t *testing.T) {
	config, _ := sessionFixture(t)
	policy := config.Sessions
	for _, invalid := range []ReminderPolicy{
		{MaxReminders: 1}, {MaxBytes: 1}, {MaxReminders: 1, MaxBytes: policy.QuotaBytes + 1},
		{MaxReminders: 1, MaxBytes: 1, MinInterval: units.Duration(59 * time.Second)},
	} {
		policy.Reminders = &invalid
		if config.Validate() == nil {
			t.Fatal("accepted invalid reminder policy")
		}
	}

	policy.Reminders = &ReminderPolicy{MaxReminders: 2, MaxBytes: 6, MinInterval: units.Duration(time.Minute)}
	for _, extension := range []string{".json", ".yaml"} {
		for _, explicit := range []bool{false, true} {
			path := filepath.Join(t.TempDir(), "profile"+extension)
			config.ExplicitDefaults = explicit
			if err := config.Save(path); err != nil {
				t.Fatal(err)
			}

			loaded, err := Load(path)
			if err != nil || loaded.Sessions == nil || loaded.Sessions.Reminders == nil || *loaded.Sessions.Reminders != *policy.Reminders {
				t.Fatal("lost reminder policy", err)
			}
		}
	}

	now := time.Now().UTC()
	index, changed, err := policy.decode([]byte(`{"version":1,"sessions":{}}`), now)
	if err != nil || changed {
		t.Fatal("old snapshot requires migration", err)
	}

	item := storedReminder{Owner: "original", Username: "alice", Reminder: reminder{
		ID: "first", Revision: "review", Created: now, Due: now.Add(time.Hour), Text: "call",
	}}
	if err := index.addReminder(*policy.Reminders, item); err != nil {
		t.Fatal(err)
	}

	second := item
	second.Reminder.ID, second.Reminder.Text = "second", "\u20ac"
	if index.addReminder(*policy.Reminders, second) != errReminderQuota {
		t.Fatal("did not count UTF-8 bytes")
	}

	list := func(at time.Time, inbox bool) []reminder {
		return index.listReminders("original", "alice", at, inbox, ReminderPolicy{})
	}
	due := item.Reminder.Due
	if len(list(now, true)) != 0 || list(now, false)[0].State != reminderScheduled || len(list(due, true)) != 1 ||
		len(index.listReminders("reissued", "alice", due, false, ReminderPolicy{})) != 0 || len(index.listReminders("original", "bob", due, false, ReminderPolicy{})) != 0 {
		t.Fatal("incorrect scheduled or due visibility")
	}

	data, err := json.Marshal(index)
	if err != nil {
		t.Fatal(err)
	}

	policy.Reminders = nil
	later := due.Add(24 * time.Hour)
	index, changed, err = policy.decode(data, later)
	if err != nil || changed || len(list(later, true)) != 1 || list(later, true)[0].Text != "" {
		t.Fatal("missed reminder lost or exposed text in metadata", err)
	}

	item.Reminder.Acknowledged = &later
	index.Reminders[item.Reminder.ID] = item
	if len(list(later, true)) != 0 || list(later, false)[0].State != reminderAcknowledged {
		t.Fatal("acknowledgment did not retain the record outside the inbox")
	}

	item.Reminder.Acknowledged = &now
	index.Reminders[item.Reminder.ID] = item
	data, err = json.Marshal(index)
	if err != nil {
		t.Fatal(err)
	}

	if _, _, err := policy.decode(data, later); err == nil {
		t.Fatal("accepted acknowledgment before the due time")
	}
}

type libraryFixture struct {
	config  Config
	options Options
	server  *httptest.Server
	t       *testing.T
}

func newLibraryFixture(t *testing.T, read, write string) *libraryFixture {
	t.Helper()
	config, options := sessionFixture(t)
	access := config.ListenerAccess.Users
	access["alice"] = append(access["alice"], read, write)
	access["bob"] = []string{read, write}
	access["reader"] = []string{read}
	access["writer"] = []string{write}
	return &libraryFixture{config: config, options: options, t: t}
}

func (fixture *libraryFixture) issue(user, name string, rotate bool) string {
	fixture.t.Helper()
	key, err := fixture.options.Keys.IssueFor(user, name, 0, rotate)
	if err != nil {
		fixture.t.Fatal(err)
	}

	return string(key)
}

func (fixture *libraryFixture) start() func() {
	fixture.t.Helper()
	local := httptest.NewUnstartedServer(nil)
	fixture.config.Listen = local.Listener.Addr().String()
	handler, err := NewWithOptions(fixture.config, fixture.options)
	if err != nil {
		local.Close()
		fixture.t.Fatal(err)
	}

	local.Config.Handler = handler
	local.Start()
	fixture.server = local
	stop := sync.OnceFunc(func() {
		local.Close()
		if err := handler.Close(); err != nil {
			fixture.t.Error(err)
		}
	})
	fixture.t.Cleanup(stop)
	return stop
}

func (fixture *libraryFixture) request(key, method, path, body, tag string, status int, headers ...string) (string, http.Header) {
	fixture.t.Helper()
	if key != "" {
		key = "Bearer " + key
	}

	return fixture.authorized(key, method, path, body, tag, status, headers...)
}

func (fixture *libraryFixture) authorized(authorization, method, path, body, tag string, status int, headers ...string) (string, http.Header) {
	t, server := fixture.t, fixture.server
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, server.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}

	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}

	if tag != "" {
		req.Header.Set("If-Match", tag)
	}

	for _, header := range headers {
		req.Header.Add(header, "untrusted")
	}

	response, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}

	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	if err != nil || response.StatusCode != status || response.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("%s %s: got %d, wanted %d",
			method,
			path,
			response.StatusCode,
			status)
	}

	return string(data), response.Header
}

func TestReminderAnchoredSlots(t *testing.T) {
	due := time.Date(2030, 6, 20, 9, 0, 0, 123, time.UTC)
	item := reminder{Due: due, Interval: units.Duration(15 * time.Minute), State: reminderDue}
	// The outage exceeds the range of time.Duration.
	now := due.AddDate(500, 0, 0).Add(38 * time.Minute)
	if err := item.advance(now); err != nil || !item.Due.Equal(now.Add(7*time.Minute)) {
		t.Fatal("long outage shifted the original slots", item.Due, err)
	}

	if err := item.advance(item.Due); err != nil || !item.Due.Equal(now.Add(22*time.Minute)) {
		t.Fatal("exact deadline did not advance to the following slot", item.Due, err)
	}

	item.Due = time.Date(9999, 12, 31, 23, 55, 0, 0, time.UTC)
	if item.advance(item.Due) != errReminderRange {
		t.Fatal("accepted an unrepresentable future slot")
	}
}

func TestReminderWorker(t *testing.T) {
	fixture := newLibraryFixture(t, scopeReminderRead, scopeReminderWrite)
	alice := fixture.issue("alice", "client", false)
	config, options := fixture.config, fixture.options
	config.Sessions.Reminders = &ReminderPolicy{MaxReminders: 1, MaxBytes: 32, MinInterval: units.Duration(time.Minute)}
	local, err := net.ResolveTCPAddr("tcp", config.Listen)
	if err != nil {
		t.Fatal(err)
	}

	synctest.Test(t, func(t *testing.T) {
		handler, err := NewWithOptions(config, options)
		if err != nil {
			t.Fatal(err)
		}

		defer handler.Close()
		synctest.Wait()
		request := func(method, path, body, tag string, status int) *httptest.ResponseRecorder {
			t.Helper()
			ctx := context.WithValue(t.Context(), http.LocalAddrContextKey, local)
			req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
			req.Host, req.RemoteAddr = config.Listen, config.Listen
			req.Header.Set("Authorization", "Bearer "+alice)
			if tag != "" {
				req.Header.Set("If-Match", tag)
			}

			out := httptest.NewRecorder()
			handler.ServeHTTP(out, req)
			if out.Code != status {
				t.Fatalf("%s %s: got %d, want %d: %s", method, path, out.Code, status, out.Body)
			}

			return out
		}
		const base = "/v1/reminders"
		due := time.Now().UTC().Add(time.Minute)
		body := `{"text":"check queue","due_at":"` + due.Format(time.RFC3339) + `","interval":"2m"}`
		created := request("POST", base, body, "", 201)
		path, tag := created.Header().Get("Location"), created.Header().Get("ETag")
		id := strings.TrimPrefix(path, base+"/")
		check := func(state string, at time.Time) {
			t.Helper()
			synctest.Wait()
			err := config.Sessions.access(options.Assistant, func(index sessionIndex, _ time.Time) (bool, error) {
				item := index.Reminders[id].Reminder
				if item.State != state || !item.Due.Equal(at) || len(index.Reminders) != 1 {
					t.Errorf("stored occurrence: %s %v, want %s %v", item.State, item.Due, state, at)
				}

				return false, nil
			})
			if err != nil {
				t.Fatal(err)
			}
		}
		check(reminderScheduled, due)
		time.Sleep(time.Minute)
		check(reminderDue, due)
		time.Sleep(5 * time.Minute)
		check(reminderDue, due)
		inbox := request("GET", base+"/inbox", "", "", 200).Body.String()
		if strings.Count(inbox, id) != 1 || strings.Contains(inbox, "check queue") || !strings.Contains(inbox, `"interval":"2m"`) {
			t.Fatal("inbox duplicated the occurrence or disclosed reminder text")
		}

		ack := request("POST", path+"/acknowledge", "", tag, 200)
		request("POST", path+"/acknowledge", "", tag, 412)
		check(reminderScheduled, due.Add(6*time.Minute))
		paused := request("POST", path+"/pause", "", ack.Header().Get("ETag"), 200)
		time.Sleep(7 * time.Minute)
		check(reminderPaused, due.Add(6*time.Minute))
		if strings.Contains(request("GET", base+"/inbox", "", "", 200).Body.String(), id) {
			t.Fatal("paused series in inbox")
		}

		resumed := request("POST", path+"/resume", "", paused.Header().Get("ETag"), 200)
		check(reminderScheduled, due.Add(14*time.Minute))
		request("DELETE", path, "", resumed.Header().Get("ETag"), 204)
		time.Sleep(3 * time.Minute)
		request("GET", path, "", "", 404)
	})
}

func TestReminderSeriesPolicy(t *testing.T) {
	fixture := newLibraryFixture(t, scopeReminderRead, scopeReminderWrite)
	policy := fixture.config.Sessions
	policy.Reminders = &ReminderPolicy{MaxReminders: 2, MaxBytes: 64}
	alice := fixture.issue("alice", "owner", false)
	bob := fixture.issue("bob", "other", false)
	reader := fixture.issue("reader", "reader", false)
	const base = "/v1/reminders"
	const body = `{"text":"private","due_at":"2099-06-01T12:00:00Z","interval":"2m"}`
	request := fixture.request
	stop := fixture.start()
	request(alice, "POST", base, body, "", 400)
	stop()

	policy.Reminders.MinInterval = units.Duration(2 * time.Minute)
	stop = fixture.start()
	for _, interval := range []string{`"119s"`, `"0s"`, `null`, `123`, `"weekly"`} {
		request(alice, "POST", base, strings.Replace(body, `"2m"`, interval, 1), "", 400)
	}

	_, header := request(alice, "POST", base, body, "", 201)
	path, tag := header.Get("Location"), header.Get("ETag")
	request(bob, "POST", path+"/pause", "", tag, 404)
	request(reader, "POST", path+"/pause", "", tag, 403)
	request(alice, "POST", path+"/resume", "", tag, 409)
	request(alice, "POST", path+"/pause", "", "", 412)
	request(alice, "POST", path+"/pause", "", tag, 403, "Origin")
	_, one := request(alice, "POST", base, `{"text":"once","due_at":"2099-06-01T12:00:00Z"}`, "", 201)
	request(alice, "POST", one.Get("Location")+"/pause", "", one.Get("ETag"), 409)
	stop()

	id := strings.TrimPrefix(path, base+"/")
	if err := policy.access(fixture.options.Assistant, func(index sessionIndex, now time.Time) (bool, error) {
		stored := index.Reminders[id]
		stored.Reminder.Created = now.Add(-48 * time.Hour)
		stored.Reminder.Due = now.Add(-24 * time.Hour)
		index.Reminders[id] = stored
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}

	for _, minimum := range []units.Duration{0, units.Duration(3 * time.Minute)} {
		policy.Reminders.MinInterval = minimum
		stop = fixture.start()
		if data, _ := request(alice, "GET", path, "", "", 200); !strings.Contains(data, `"state":"suspended"`) {
			t.Fatal("series should be suspended")
		}

		if data, _ := request(alice, "GET", base+"/inbox", "", "", 200); strings.Contains(data, id) {
			t.Fatal("suspended series in inbox")
		}

		request(alice, "POST", path+"/acknowledge", "", tag, 409)
		stop()
	}

	policy.Reminders.MinInterval = units.Duration(time.Minute)
	stop = fixture.start()
	if err := policy.access(fixture.options.Assistant, func(index sessionIndex, _ time.Time) (bool, error) {
		if index.Reminders[id].Reminder.State != reminderDue {
			t.Error("startup did not persist the overdue occurrence")
		}

		return false, nil
	}); err != nil {
		t.Fatal(err)
	}

	if data, _ := request(alice, "GET", base+"/inbox", "", "", 200); strings.Count(data, id) != 1 {
		t.Fatal("expected one overdue occurrence after restart")
	}

	_, paused := request(alice, "POST", path+"/pause", "", tag, 200)
	stop()
	policy.Reminders.MinInterval = 0
	archive := filepath.Join(t.TempDir(), "paused")
	if err := policy.Backup(fixture.options.Assistant, archive); err != nil {
		t.Fatal(err)
	}

	stop = fixture.start()
	request(alice, "DELETE", path, "", paused.Get("ETag"), 204)
	stop()
	preview, err := policy.RestoreState(fixture.options.Assistant, archive, "", "")
	if err != nil || preview.Reminders != 2 {
		t.Fatal("missing suspended series in backup", err)
	}

	if result, err := policy.RestoreState(fixture.options.Assistant, archive, preview.Revision, archive+".old"); err != nil || !result.Applied {
		t.Fatal("could not restore paused series", err)
	}

	policy.Reminders.MinInterval = units.Duration(time.Minute)
	fixture.start()
	sibling := fixture.issue("alice", "mobile", false)
	if data, _ := request(sibling, "GET", path, "", "", 200); !strings.Contains(data, `"state":"paused"`) || !strings.Contains(data, `"interval":"2m"`) {
		t.Fatal("manual pause or interval lost across restore")
	}
}

func TestReminderHTTP(t *testing.T) {
	fixture := newLibraryFixture(t, scopeReminderRead, scopeReminderWrite)
	config, options := &fixture.config, fixture.options
	issue, start, request := fixture.issue, fixture.start, fixture.request
	alice := issue("alice", "desktop", false)
	bob := issue("bob", "client", false)
	const base = "/v1/reminders"
	const inbox = base + "/inbox"
	stop := start()
	request(alice, "GET", base, "", "", 404)
	stop()
	config.Sessions.Reminders = &ReminderPolicy{MaxReminders: 1, MaxBytes: 12}
	stop = start()
	const text = "private-time"
	due := time.Now().In(time.FixedZone("test", -5*60*60)).Add(24 * time.Hour).Truncate(time.Second)
	body := `{"text":"` + text + `","due_at":"` + due.Format(time.RFC3339) + `"}`
	request("", "GET", base, "", "", 401)
	request(issue("other", "client", false), "GET", base, "", "", 403)
	request(issue("reader", "client", false), "POST", base, body, "", 403)
	request(issue("writer", "client", false), "POST", base, body, "", 403)
	for _, header := range []string{"Origin", "Sec-Fetch-Site", "X-Forwarded-For"} {
		request(alice, "POST", base, body, "", 403, header)
	}

	for _, invalid := range []string{
		`{"text":"bad","due_at":"2001-01-01T00:00:00Z"}`,
		`{"text":"bad","due_at":"2099-01-01T00:00:00"}`,
		`{"text":"bad","due_at":"2099-01-01T00:00:00+24:00"}`,
		`{"text":" ","due_at":"2099-01-01T00:00:00Z"}`,
		`{"owner":"bob",` + body[1:], `{"text":"duplicate",` + body[1:],
	} {
		request(alice, "POST", base, invalid, "", 400)
	}

	chatData, chat := request(alice, "POST", "/v1/sessions", `{}`, "", 201)
	var session conversation
	if json.Unmarshal([]byte(chatData), &session) != nil || session.ID == "" || chat.Get("ETag") == "" {
		t.Fatal("missing conversation ID or revision")
	}

	created, header := request(alice, "POST", base, body, "", 201)
	var item reminder
	if json.Unmarshal([]byte(created), &item) != nil || !item.Due.Equal(due) || item.Text != text || strings.Contains(created, "alice") {
		t.Fatal("incorrect reminder response")
	}

	path, tag := header.Get("Location"), header.Get("ETag")
	if path != base+"/"+item.ID || tag != `"`+item.Revision+`"` {
		t.Fatal("missing location or revision")
	}

	ack := path + "/acknowledge"
	request(alice, "POST", base, body, "", 507)
	request(alice, "POST", ack, "", tag, 409)
	request(bob, "GET", path, "", "", 404)
	request(bob, "POST", ack, "", tag, 404)
	request(bob, "DELETE", path, "", tag, 404)
	request(bob, "POST", base, body, "", 201)
	if data, _ := request(alice, "GET", inbox, "", "", 200); !strings.Contains(data, `"data":[]`) {
		t.Fatal("future reminder in inbox")
	}

	if data, _ := request(alice, "GET", base, "", "", 200); !strings.Contains(data, `"state":"scheduled"`) || strings.Contains(data, text) {
		t.Fatal("unexpected scheduled metadata", data)
	}

	stop()
	if err := config.Sessions.access(options.Assistant, func(index sessionIndex, now time.Time) (bool, error) {
		stored := index.Reminders[item.ID]
		stored.Reminder.Created, stored.Reminder.Due = now.Add(-48*time.Hour), now.Add(-24*time.Hour)
		index.Reminders[item.ID] = stored
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}

	archive := filepath.Join(t.TempDir(), "archive")
	config.Sessions.Reminders = nil
	if err := config.Sessions.Backup(options.Assistant, archive); err != nil {
		t.Fatal(err)
	}

	for _, file := range []string{archive, config.AssistantVault.AssistantStatePath()} {
		if data, err := os.ReadFile(file); err != nil || strings.Contains(string(data), text) {
			t.Fatal("missing or plaintext assistant state", err)
		}
	}

	config.Sessions.Reminders = &ReminderPolicy{MaxReminders: 1, MaxBytes: 1}
	stop = start()
	sibling := issue("alice", "mobile", false)
	alice = issue("alice", "desktop", true)
	for _, key := range []string{alice, sibling} {
		if data, _ := request(key, "GET", inbox, "", "", 200); !strings.Contains(data, item.ID) || !strings.Contains(data, `"state":"due"`) || strings.Contains(data, text) {
			t.Fatal("overdue reminder missing after restart")
		}
	}

	request(alice, "POST", ack, "", "", 412)
	request(alice, "POST", ack, "", tag, 412, "If-Match")
	request(alice, "POST", ack, `{}`, tag, 400)
	_, updated := request(sibling, "POST", ack, "", tag, 200)
	current := updated.Get("ETag")
	request(alice, "POST", ack, "", tag, 412)
	request(alice, "POST", ack, "", current, 409)
	request(alice, "DELETE", path, "", tag, 412)
	if data, _ := request(alice, "GET", inbox, "", "", 200); !strings.Contains(data, `"data":[]`) {
		t.Fatal("acknowledged reminder still due")
	}

	if data, _ := request(alice, "GET", path, "", "", 200); !strings.Contains(data, text) || !strings.Contains(data, "acknowledged_at") {
		t.Fatal("acknowledged reminder not retained")
	}

	request(alice, "DELETE", path, "", current, 204)
	request(alice, "GET", path, "", "", 404)
	if _, read := request(alice, "GET", "/v1/sessions/"+session.ID, "", "", 200); read.Get("ETag") != chat.Get("ETag") {
		t.Fatal("reminder operation changed a conversation")
	}

	stop()
	preview, err := config.Sessions.RestoreState(options.Assistant, archive, "", "")
	if err != nil || preview.Reminders != 2 || preview.Sessions != 1 || preview.Applied {
		t.Fatal("incorrect reminder restore preview", err)
	}

	if restored, err := config.Sessions.RestoreState(options.Assistant, archive, preview.Revision, archive+".old"); err != nil || !restored.Applied || restored.Reminders != 2 {
		t.Fatal("restore failed", err)
	}

	start()
	request(alice, "GET", path, "", "", 200)
	for _, name := range []string{"desktop", "mobile"} {
		if err := options.Keys.DeleteFor("alice", name); err != nil {
			t.Fatal(err)
		}
	}

	request(issue("alice", "desktop", false), "GET", path, "", "", 404)
}
