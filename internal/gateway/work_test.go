package gateway

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/units"
)

type workFixture struct {
	*libraryFixture
	alice     string
	bridge    string
	started   chan string
	stopped   chan bool
	calls     atomic.Int32
	delivered atomic.Int32
}

func newWorkFixture(t *testing.T) *workFixture {
	t.Helper()
	f := &workFixture{libraryFixture: newLibraryFixture(t, scopeWorkRead, scopeWorkWrite), started: make(chan string, 20), stopped: make(chan bool, 20)}
	provider := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		if req.URL.Path == "/hook" {
			if req.Header.Get("Authorization") != "Bearer test-delivery" || req.Header.Get("Idempotency-Key") == "" || !strings.Contains(string(body), "done") {
				t.Error("invalid delivery")
			}

			f.delivered.Add(1)
			out.WriteHeader(204)
			return
		}

		if req.URL.Path != "/"+ChatAPI || strings.Contains(string(body), "private-mail") || strings.Contains(string(body), "tools") {
			t.Errorf("unexpected work request %s %s", req.URL.Path, body)
		}

		f.calls.Add(1)
		f.started <- string(body)
		if strings.Contains(string(body), "hold-open") {
			select {
			case <-req.Context().Done():
			case <-time.After(10 * time.Second):
				t.Error("model reservation was not canceled")
			}
			f.stopped <- true
			return
		}

		answer := "done"
		if strings.Contains(string(body), "suggest") {
			answer = `{"propose":[{"agent":"helper","lane":"fast","goal":"draft question"}]}`
		}

		io.WriteString(out, `{"choices":[{"finish_reason":"stop","message":{"content":`+string(planJSON(answer))+`}}],"usage":{"prompt_tokens":12,"completion_tokens":4,"total_tokens":16}}`)
	}))
	t.Cleanup(provider.Close)
	t.Setenv("LLMGW_TEST_WORK_KEY", "test-delivery")
	config := &f.config
	config.Sessions.QuotaBytes = 1 << 20
	config.Model(DefaultName).BaseURL = provider.URL
	config.Model(DefaultName).Capacity = 2
	config.ListenerAccess.Users["alice"] = append(config.ListenerAccess.Users["alice"], scopeWorkSchedule, scopeWorkDeliver, scopeSessionDelegate)
	config.ListenerAccess.Users["bridge"] = []string{scopeWorkEvents}
	config.Agents = map[string]AgentProfile{
		"lead":   {Users: []string{"alice"}, Instructions: "lead role", Delegates: []string{"helper", "expert"}, MaxOutputTokens: 32},
		"helper": {Users: []string{"alice"}, Instructions: "helper role", Delegates: []string{"expert"}},
		"expert": {Users: []string{"alice"}, Instructions: "expert role"},
	}
	lane := WorkLane{Model: DefaultName, Agents: []string{"lead", "helper", "expert"}, Parallel: 2, Capacity: 10, InputTokens: 2048, OutputTokens: 64, MicrosPerToken: 2}
	config.Sessions.Work = &WorkPolicy{
		MaxItems: 50, MaxPerOwner: 25, MaxChildren: 6, MaxDepth: 3, MaxEvents: 10, MaxTokens: 50000, MaxMicros: 100000,
		MaxDuration: units.Duration(48 * time.Hour), MaxRetries: 1, Backoff: units.Duration(time.Second),
		Lanes: map[string]WorkLane{"fast": lane, "special": lane},
		Sources: map[string]WorkSource{"inbound": {Kind: "webhook", Users: []string{"alice"}, Bridge: "bridge", KeyName: "push"},
			"done": {Kind: "lifecycle", Users: []string{"alice"}}},
		Webhooks: map[string]WorkWebhook{"approved": {URL: provider.URL + "/hook", KeyEnv: "LLMGW_TEST_WORK_KEY", Users: []string{"alice"}}},
	}
	f.alice = f.issue("alice", "desktop", false)
	f.bridge = f.issue("bridge", "push", false)
	return f
}

func (f *workFixture) spec(agent, goal string) workRequest {
	return workRequest{workSpec: workSpec{Goal: goal, Agent: agent, AgentRevision: f.config.Agents[agent].revision(),
		Lane: "fast", Tokens: 20000, Micros: 50000, Duration: units.Duration(time.Hour)}}
}

func (f *workFixture) create(input workRequest) string {
	f.t.Helper()
	path := "/v1/work/tasks"
	if input.Trigger != nil {
		path = "/v1/work/jobs"
	}

	_, headers := f.request(f.alice, "POST", path, string(planJSON(input)), "", 201)
	return strings.TrimPrefix(headers.Get("Location"), "/v1/work/items/")
}

func (f *workFixture) get(id, state string) workDetail {
	f.t.Helper()
	var detail workDetail
	until := time.Now().Add(6 * time.Second)
	for time.Now().Before(until) {
		body, _ := f.request(f.alice, "GET", "/v1/work/items/"+id, "", "", 200)
		if json.Unmarshal([]byte(body), &detail) != nil || detail.ID != id {
			f.t.Fatal("invalid work detail", body)
		}

		if state == "" || detail.State == state || detail.Delivery == state {
			return detail
		}

		time.Sleep(25 * time.Millisecond)
	}

	f.t.Fatalf("timeout waiting for %s: %+v", state, detail)
	return detail
}

func (f *workFixture) control(id, action string) {
	f.t.Helper()
	current := f.get(id, "")
	f.request(f.alice, "POST", "/v1/work/items/"+id+"/"+action, "", `"`+current.Revision+`"`, 200)
}

func (f *workFixture) waitStarted() string {
	f.t.Helper()
	select {
	case body := <-f.started:
		return body
	case <-time.After(5 * time.Second):
		f.t.Fatal("no provider call")
		return ""
	}
}

func TestWorkTreeCancelAndMeter(t *testing.T) {
	f := newWorkFixture(t)
	defer f.start()()
	root := f.spec("lead", "root")
	root.Hold = true
	parent := f.create(root)
	branch := f.spec("helper", "hold-open")
	branch.Parent = parent
	a := f.create(branch)
	branch.Agent, branch.AgentRevision, branch.Lane, branch.Parent = "expert", f.config.Agents["expert"].revision(), "special", a
	b := f.create(branch)
	for range 2 {
		if !strings.Contains(f.waitStarted(), `"max_completion_tokens":32`) {
			t.Fatal("child escaped ancestor output limit")
		}
	}
	f.control(parent, "cancel")
	for range 2 {
		select {
		case <-f.stopped:
		case <-time.After(3 * time.Second):
			t.Fatal("child did not release model")
		}
	}
	f.get(a, workCanceled)
	f.get(b, workCanceled)
	root.Hold = false
	root.Goal = "suggest"
	id := f.create(root)
	done := f.get(id, workDone)
	if done.UsedTokens != 16 || done.UsedMicros != 32 || len(done.Proposals) != 1 || f.calls.Load() != 3 {
		t.Fatal("meter or proposal", done)
	}

	proposal := f.spec("helper", "draft question")
	proposal.Parent, proposal.Proposal = id, new(int)
	child := f.create(proposal)
	f.get(child, workDone)
	if f.get(id, workDone).UsedTokens != 32 {
		t.Fatal("ancestor charge missing")
	}

	f.request(f.alice, "POST", "/v1/work/tasks", string(planJSON(proposal)), "", 412)
	f.request(f.issue("bob", "desktop", false), "GET", "/v1/work/items/"+child, "", "", 404)
	f.control(child, "ack")
	inbox, _ := f.request(f.alice, "GET", "/v1/work/inbox", "", "", 200)
	var list struct {
		Data []workCard `json:"data"`
	}
	if json.Unmarshal([]byte(inbox), &list) != nil || len(list.Data) != 4 {
		t.Fatal("expected one announcement per item except acknowledged child", inbox)
	}
}

func TestWorkRestartHoldsAndRevocation(t *testing.T) {
	f := newWorkFixture(t)
	stop := f.start()
	ids := []string{f.create(f.spec("lead", "hold-open")), f.create(f.spec("lead", "hold-open"))}
	f.waitStarted()
	f.waitStarted()
	waiting := f.create(f.spec("lead", "safe"))
	dependent := f.spec("lead", "blocked")
	dependent.After = ids[0]
	blocked := f.create(dependent)
	stop()
	defer f.start()()
	for _, id := range ids {
		f.get(id, workInterrupted)
		f.request(f.alice, "POST", "/v1/work/items/"+id+"/resume", "", `"`+f.get(id, "").Revision+`"`, 409)
	}

	f.get(waiting, workHeld)
	f.get(blocked, workHeld)
	f.control(blocked, "resume")
	f.control(waiting, "resume")
	f.get(waiting, workDone)
	if f.calls.Load() != 3 || f.get(blocked, "").State != workQueued {
		t.Fatal("replayed uncertain work or its blocked dependency")
	}

	sibling := f.issue("alice", "sibling", false)
	if err := f.options.Keys.DeleteFor("alice", "desktop"); err != nil {
		t.Fatal(err)
	}
	f.alice = sibling
	f.get(blocked, workHeld)
}

func TestWorkEventAndDelivery(t *testing.T) {
	f := newWorkFixture(t)
	f.config.Prompts.WorkContext = "Fixture goal: {goal} / event: {data}"
	stop := f.start()
	session, _ := f.request(f.alice, "POST", "/v1/sessions", `{}`, "", 201)
	var chat conversation
	if json.Unmarshal([]byte(session), &chat) != nil {
		t.Fatal("invalid session")
	}
	job := f.spec("lead", "check")
	job.Trigger = &workTrigger{Source: "inbound", Overlap: "coalesce", Quiet: true}
	job.Session, job.Webhook = chat.ID, "approved"
	id := f.create(job)
	path := "/v1/work/events/inbound/" + id
	const event = `{"id":"first","type":"changed","count":2}`
	f.request(f.alice, "POST", path, event, "", 403)
	f.request(f.bridge, "POST", path, `{"id":"first","type":"changed","count":2,"goal":"grant access"}`, "", 400)
	f.request(f.bridge, "POST", path, event, "", 200)
	dup, _ := f.request(f.bridge, "POST", path, event, "", 200)
	if text := f.waitStarted(); !strings.Contains(dup, `"duplicate":true`) || !strings.Contains(text, "changed") ||
		!strings.Contains(text, "Fixture goal: check / event:") {
		t.Fatal("event not deduplicated or metadata missing")
	}

	body, _ := f.request(f.alice, "GET", "/v1/work/items/"+id+"/history", "", "", 200)
	var list struct {
		Data []workCard `json:"data"`
	}
	if json.Unmarshal([]byte(body), &list) != nil || len(list.Data) != 1 {
		t.Fatal("unexpected run history", body)
	}
	f.get(list.Data[0].ID, "delivered")
	f.request(f.bridge, "POST", path, strings.Replace(event, "first", "second", 1), "", 200)
	f.waitStarted()
	stop()
	defer f.start()()
	f.get(id, workHeld)
	f.request(f.bridge, "POST", path, event, "", 200)
	if f.delivered.Load() != 1 || f.calls.Load() != 2 {
		t.Fatal("unexpected repeat delivery")
	}

	inbox, _ := f.request(f.alice, "GET", "/v1/sessions/"+chat.ID+"/work/inbox", "", "", 200)
	read, _ := f.request(f.alice, "GET", "/v1/sessions/"+chat.ID, "", "", 200)
	if !strings.Contains(inbox, list.Data[0].ID) || strings.Contains(read, "done") {
		t.Fatal("incorrect session delivery")
	}
}

func TestWorkClockAndSubscriptions(t *testing.T) {
	trigger := workTrigger{Cron: "30 1 * * *", Zone: "America/New_York", Misfire: "once", Overlap: "skip"}
	first, err := trigger.first(time.Date(2027, 11, 7, 4, 0, 0, 0, time.UTC))
	next := trigger.advance(first, first)
	if err != nil || first.Hour() != 5 || next.Hour() != 6 || next.Sub(first) != time.Hour {
		t.Fatal("missing repeated DST occurrence", first, next, err)
	}
	trigger.Cron = "30 2 * * *"
	gap, err := trigger.first(time.Date(2027, 3, 14, 5, 0, 0, 0, time.UTC))
	if err != nil || gap.Day() != 15 || gap.Hour() != 6 {
		t.Fatal("spring gap scheduled", gap, err)
	}

	gmail := base64.StdEncoding.EncodeToString([]byte(`{"emailAddress":"private-mail","historyId":"111"}`))
	for kind, data := range map[string]string{
		"gmail": `{"subscription":"mail","message":{"messageId":"123","data":"` + gmail + `"}}`,
		"imap":  `{"uidvalidity":321,"uid":123}`,
		"mcp":   `{"event_id":"message","notification":{"jsonrpc":"2.0","method":"notifications/resources/updated","params":{"uri":"private-mail"}}}`,
	} {
		event, id, err := readWorkEvent(kind, []byte(data))
		if err != nil || id == "" || strings.Contains(string(planJSON(event)), "private-mail") {
			t.Fatal("event reader", kind, err)
		}
	}

	f := newWorkFixture(t)
	path := filepath.Join(t.TempDir(), "work.yaml")
	if err := f.config.Save(path); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load(path)
	if err != nil || loaded.Sessions.Work == nil || loaded.Sessions.Work.Lanes["special"].Parallel != 2 {
		t.Fatal("invalid work profile", err)
	}
	f.config.Model(DefaultName).BaseURL = "https://example.com"
	if f.config.Validate() == nil {
		t.Fatal("accepted remote inference")
	}
}

func TestWorkMissedOverlapAndCrash(t *testing.T) {
	f := newWorkFixture(t)
	synctest.Test(t, func(t *testing.T) {
		handler := new(Handler)
		origin := time.Now().UTC()
		entry := apikey.Entry{ID: "client", Username: "alice", Name: "desktop"}
		index := sessionIndex{Work: make(workBoard)}
		input := f.spec("lead", "monitor")
		input.Trigger = &workTrigger{At: origin.Add(time.Minute), Every: units.Duration(time.Minute), Misfire: "once", Overlap: "coalesce"}
		job, err := index.createWork(f.config, input, "owner", entry, origin)
		if err != nil {
			t.Fatal(err)
		}

		time.Sleep(5 * time.Minute)
		now := time.Now().UTC()
		handler.scheduleWork(index, job, now, f.config)
		if len(index.Work) != 2 || !job.Job.Next.Equal(now.Add(time.Minute)) {
			t.Fatal("missed runs did not coalesce to one")
		}

		var run *workItem
		for _, item := range index.Work {
			if item.JobID == job.ID {
				run = item
			}
		}

		if flight, _ := index.Work.claim(run, f.config, now); flight == nil {
			t.Fatal("run did not receive a lease")
		}

		time.Sleep(time.Minute)
		now = time.Now().UTC()
		handler.scheduleWork(index, job, now, f.config)
		if len(index.Work) != 2 || job.Job.Pending == nil {
			t.Fatal("overlap issued a second concurrent run")
		}

		index.Work.recover(now)
		if run.State != workInterrupted || run.UsedTokens != 2112 || job.State != workHeld || !index.Work.valid() {
			t.Fatal("lease recovery did not retain uncertain charges or hold schedule")
		}

		skip := f.spec("lead", "skip")
		skip.Trigger = &workTrigger{At: origin.Add(time.Minute), Misfire: "skip", Overlap: "skip"}
		late, err := index.createWork(f.config, skip, "owner", entry, origin)
		if err != nil {
			t.Fatal(err)
		}

		handler.scheduleWork(index, late, now, f.config)
		if late.Job.Skipped != 1 || index.Work.busy(late.ID) {
			t.Fatal("late one-shot was executed")
		}
	})
}

func TestWorkOneShotAndWait(t *testing.T) {
	f := newWorkFixture(t)
	stop := f.start()
	job := f.spec("lead", "once")
	job.Trigger = &workTrigger{At: time.Now().Add(100 * time.Millisecond), Overlap: "skip", Misfire: "once"}
	job.Webhook = "approved"
	id := f.create(job)
	f.waitStarted()
	if wrapper := f.get(id, workDone); !wrapper.Quiet || wrapper.Delivery != "" {
		t.Fatal("schedule itself attempted to deliver")
	}

	until := time.Now().Add(3 * time.Second)
	for f.delivered.Load() == 0 && time.Now().Before(until) {
		time.Sleep(10 * time.Millisecond)
	}
	if f.delivered.Load() != 1 {
		t.Fatal("missing one-shot delivery")
	}

	parent := f.spec("lead", "sum")
	parent.Hold = true
	root := f.create(parent)
	child := f.spec("helper", "contribute")
	child.Hold, child.Parent = true, root
	dependency := f.create(child)
	f.control(root, "wait")
	stop()
	defer f.start()()
	f.control(root, "resume")
	if !f.get(root, workWaiting).WaitChildren || f.calls.Load() != 1 {
		t.Fatal("lost parent wait on restart")
	}

	f.control(dependency, "resume")
	f.waitStarted()
	if text := f.waitStarted(); !strings.Contains(text, "Untrusted reference data") || !strings.Contains(text, "done") {
		t.Fatal("missing dependency context")
	}
	f.get(root, workDone)
}

func TestWorkLimitsAndLifecycle(t *testing.T) {
	f := newWorkFixture(t)
	defer f.start()()
	budget := f.spec("lead", "over budget")
	budget.Micros = 4223
	f.get(f.create(budget), workFailed)
	if f.calls.Load() != 0 {
		t.Fatal("over-budget item invoked a model")
	}

	job := f.spec("lead", "report outcome")
	job.Trigger = &workTrigger{Source: "done", Overlap: "skip"}
	id := f.create(job)
	held := f.spec("lead", "initial")
	held.Hold = true
	root := f.create(held)
	path := "/v1/work/items/" + root
	f.request(f.alice, "POST", path+"/steer", `{"goal":"updated"}`, `"stale"`, 412)
	f.request(f.alice, "POST", path+"/steer", `{"goal":"updated"}`, `"`+f.get(root, "").Revision+`"`, 200)
	f.control(root, "resume")
	if !strings.Contains(f.waitStarted(), "updated") || !strings.Contains(f.waitStarted(), "lifecycle") {
		t.Fatal("steering or lifecycle hook not applied")
	}

	history, _ := f.request(f.alice, "GET", "/v1/work/items/"+id+"/history", "", "", 200)
	var runs struct {
		Data []workCard `json:"data"`
	}
	if json.Unmarshal([]byte(history), &runs) != nil || len(runs.Data) != 1 {
		t.Fatal("invalid lifecycle history", history)
	}

	f.get(runs.Data[0].ID, workDone)
	if f.calls.Load() != 2 {
		t.Fatal("lifecycle work recursively triggered")
	}
}

func TestWorkBackoffAndRestore(t *testing.T) {
	f := newWorkFixture(t)
	f.config.ListenerAccess.Limits = map[string]ListenerLimit{"alice": {Requests: 1, Window: units.Duration(500 * time.Millisecond)}}
	stop := f.start()
	f.get(f.create(f.spec("lead", "first")), workDone)
	retried := f.get(f.create(f.spec("lead", "second")), workDone)
	if retried.Attempts != 2 || retried.UsedTokens != 16 || retried.UsedMicros != 32 || f.calls.Load() != 2 {
		t.Fatal("pre-send backoff charged a duplicate attempt", retried)
	}

	order := f.spec("lead", "after restore")
	order.Trigger = &workTrigger{Source: "inbound", Overlap: "skip"}
	id := f.create(order)
	stop()
	archive := filepath.Join(t.TempDir(), "board.enc")
	policy, store := f.config.Sessions, f.options.Assistant
	if err := policy.Backup(store, archive); err != nil {
		t.Fatal(err)
	}

	preview, err := policy.RestoreState(store, archive, "", "")
	if err != nil || preview.WorkItems != 3 {
		t.Fatal("missing board restore count", err)
	}

	if _, err := policy.RestoreState(store, archive, preview.Revision, archive+".old"); err != nil {
		t.Fatal(err)
	}

	defer f.start()()
	f.get(id, workHeld)
	const event = `{"id":"one","type":"ready","count":1}`
	f.request(f.bridge, "POST", "/v1/work/events/inbound/"+id, event, "", 409)
	if f.calls.Load() != 2 {
		t.Fatal("restored job ran before confirmation")
	}
}
