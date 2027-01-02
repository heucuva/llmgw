package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/heucuva/llmgw/internal/units"
)

func TestResearchProviders(t *testing.T) {
	const hit = `{"title":"Page","url":"https://example.org/doc","description":"snippet"}`
	replies := map[string]string{
		"brave":     `{"web":{"results":[` + hit + `]}}`,
		"searxng":   `{"results":[` + hit + `]}`,
		"tavily":    `{"results":[` + hit + `]}`,
		"exa":       `{"results":[` + hit + `]}`,
		"parallel":  `{"results":[` + hit + `]}`,
		"firecrawl": `{"success":true,"data":{"web":[` + hit + `]}}`,
		"openai":    `{"status":"completed","output":[{"type":"web_search_call","action":{"sources":[` + hit + `]}},{"type":"message","content":[{"annotations":[{"type":"url_citation","url":"https://example.org/doc","title":"Page"}]}]}],"usage":{"input_tokens":2}}`,
		"anthropic": `{"content":[{"type":"web_search_tool_result","content":[{"type":"web_search_result","title":"Page","url":"https://example.org/doc","encrypted_content":"private"}]},{"type":"text","citations":[{"url":"https://example.org/doc","title":"Page","cited_text":"snippet"}]}],"usage":{"input_tokens":2}}`,
	}
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		calls.Add(1)
		kind := strings.TrimPrefix(req.URL.Path, "/")
		key := "Authorization"
		want := "Bearer separate"
		switch kind {
		case "brave":
			key, want = "X-Subscription-Token", "separate"
		case "exa", "anthropic", "parallel":
			key, want = "X-Api-Key", "separate"
		}
		data, _ := io.ReadAll(req.Body)
		if req.Header.Get(key) != want || req.URL.Query().Get("q") != "find this" && !strings.Contains(string(data), `"find this"`) ||
			(kind == "openai" || kind == "anthropic") && !strings.Contains(string(data), `"web_search"`) {
			t.Error("unexpected search contract", kind)
		}
		out.Header().Set("Content-Type", "application/json")
		io.WriteString(out, replies[kind])
	}))
	defer server.Close()
	t.Setenv("SEARCH_FIXTURE", "separate")
	f := newMemoryFixture(t)
	grant := ResearchGrant{}
	web := &WebResearchPolicy{MaxResults: 3, Providers: map[string]SearchProvider{}, Users: map[string]ResearchGrant{}}
	for kind := range replies {
		provider := SearchProvider{Kind: kind, Endpoint: server.URL + "/" + kind, KeyEnv: "SEARCH_FIXTURE", USDPerCall: new(0.01)}
		if provider.Native() {
			provider.Model = "fixture"
		}
		grant.Providers = append(grant.Providers, kind)
		web.Providers[kind] = provider
	}
	web.Users["alice"] = grant
	f.config.Research = &ResearchPolicy{Web: web, MaxConcurrent: 1, ResponseBytes: 4096, TextBytes: 100, Timeout: units.Duration(time.Second)}
	f.config.ListenerAccess.Users["alice"] = append(f.config.ListenerAccess.Users["alice"], scopeResearchWeb, scopeResearchNative)
	f.start()
	for kind, p := range web.Providers {
		in := researchInput{Provider: kind, Query: "find this"}
		if p.Native() {
			f.request(f.alice, "POST", "/v1/research/search", string(planJSON(in)), "", 403)
			in.AllowNative = true
		}
		raw, _ := f.request(f.alice, "POST", "/v1/research/search", string(planJSON(in)), "", 200)
		var result searchResponse
		if json.Unmarshal([]byte(raw), &result) != nil || len(result.Results) != 1 || result.Results[0].URL != "https://example.org/doc" ||
			result.Usage.USD == nil || *result.Usage.USD != 0.01 || p.Native() && result.Usage.Input == nil || strings.Contains(raw, "private") {
			t.Fatal(kind, raw)
		}
	}
	if int(calls.Load()) != len(replies) || f.drain() != "" {
		t.Fatal("unexpected extra search or inference")
	}
}

func TestResearchPlanningAndCorroboration(t *testing.T) {
	f := newMemoryFixture(t)
	f.config.Prompts = ModelPrompts{ResearchSystem: "Report fixture.", ResearchPlanning: "Plan next."}
	var plans, searches atomic.Int32
	model := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		input, _ := io.ReadAll(req.Body)
		if strings.Contains(string(input), "private document") || !strings.Contains(string(input), "Report fixture. Plan next.") {
			t.Error("unexpected query planner prompt or private document disclosure")
		}
		plans.Add(1)
		workflowReply(out, `{"query":"revenue 2026"}`)
	}))
	defer model.Close()
	f.config.Model(DefaultName).BaseURL = model.URL
	search := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		searches.Add(1)
		out.Header().Set("Content-Type", "application/json")
		switch req.URL.Query().Get("q") {
		case "revenue":
			io.WriteString(out, `{"results":[{"url":"https://example.org/first","content":"Revenue was 12."}]}`)
		case "revenue 2026":
			io.WriteString(out, `{"results":[{"url":"https://example.org/more","content":"Revenue was 12."},{"url":"https://example.net/annual","content":"Annual revenue reached 12."}]}`)
		default:
			t.Error("unexpected query")
		}
	}))
	defer search.Close()
	web := &WebResearchPolicy{
		MaxResults: 3, Users: map[string]ResearchGrant{"alice": {Providers: []string{"local"}}},
		Providers: map[string]SearchProvider{"local": {Kind: "searxng", Endpoint: search.URL + "/query", USDPerCall: new(0.01)}},
		Reports: &ReportPolicy{MaxJobs: 2, MaxSources: 4, MaxBytes: 8192, ModelTokens: 128, MaxPlanningRounds: 1,
			Retention: units.Duration(time.Hour), Timeout: units.Duration(10 * time.Second)},
	}
	f.config.Research = &ResearchPolicy{Web: web, MaxConcurrent: 1, ResponseBytes: 4096, TextBytes: 512, Timeout: units.Duration(5 * time.Second)}
	f.config.ListenerAccess.Users["alice"] = append(f.config.ListenerAccess.Users["alice"], scopeResearchWeb, scopeResearchReport)
	f.start()
	run := func(in researchInput) reportView {
		t.Helper()
		raw, _ := f.request(f.alice, "POST", "/v1/research/start", string(planJSON(in)), "", 200)
		var job reportView
		if err := json.Unmarshal([]byte(raw), &job); err != nil {
			t.Fatal(err)
		}
		for until := time.Now().Add(5 * time.Second); job.State == reportRunning && time.Now().Before(until); {
			time.Sleep(10 * time.Millisecond)
			raw, _ = f.request(f.alice, "POST", "/v1/research/get", string(planJSON(researchInput{ID: job.ID})), "", 200)
			if err := json.Unmarshal([]byte(raw), &job); err != nil {
				t.Fatal(err)
			}
		}
		return job
	}

	in := researchInput{Request: "copies", Question: "Compare revenue", Documents: []researchDocument{
		{Title: "private document", Text: "Revenue was 12."}, {Title: "copy", Text: "Revenue was 12."},
	}}
	first := run(in)
	if first.State != "partial" || first.Result == nil || len(first.Result.Findings) != 2 || !strings.Contains(string(planJSON(first.Result.Gaps)), "corroboration") {
		t.Fatalf("duplicate sources: %s", planJSON(first))
	}

	in.Request, in.Provider, in.Query, in.PlanningRounds = "plan", "local", "revenue", 1
	in.Documents = in.Documents[:1]
	f.request(f.alice, "POST", "/v1/research/start", string(planJSON(in)), "", 403)
	in.AllowRouting, in.PlanningRounds = true, 2
	f.request(f.alice, "POST", "/v1/research/start", string(planJSON(in)), "", 400)
	in.PlanningRounds = 1
	job := run(in)
	if job.State != "completed" || job.Result == nil || len(job.Result.Sources) != 4 || job.Result.Sources[2].URL != "https://example.net/annual" ||
		len(job.Result.Usage) != 3 || job.Result.Usage[1].Provider != "gateway:planning" || job.Result.Usage[2].USD == nil ||
		plans.Load() != 1 || searches.Load() != 2 {
		t.Fatalf("planning: %s, plans=%d searches=%d", planJSON(job), plans.Load(), searches.Load())
	}
}

func TestResearchReports(t *testing.T) {
	f := newMemoryFixture(t)
	f.config.Prompts = ModelPrompts{ResearchSystem: "Evidence fixture.", ResearchSynthesis: "Draft.", ResearchReview: "Verify."}
	var generations atomic.Int32
	model := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		input, _ := io.ReadAll(req.Body)
		want := "Evidence fixture. Draft."
		answer := `{"findings":[{"source":1,"quote":"Revenue was 12","claim":"12 reported"},{"source":2,"quote":"made up","claim":"unsupported"}]}`
		if generations.Add(1) == 2 {
			want = "Evidence fixture. Verify."
			answer = `{"supported":[true],"gaps":[]}`
		}

		if !strings.Contains(string(input), want) {
			t.Errorf("missing research instruction %q", want)
		}

		json.NewEncoder(out).Encode(map[string]any{"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]string{"content": answer}}}})
	}))
	defer model.Close()
	f.config.Model(DefaultName).BaseURL = model.URL
	started := make(chan struct{}, 2)
	var followed atomic.Int32
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		out.Header().Set("Content-Type", "text/html")
		switch req.URL.Path {
		case "/doc":
			io.WriteString(out, `<title>Report</title><nav>ignore</nav><main><time datetime="2026"></time>Revenue was 13.<a href="/more">See more</a></main>`)
		case "/more":
			followed.Add(1)
			io.WriteString(out, `<main>Unrelated. <a href="/never">Other</a></main>`)
		case "/redirect":
			http.Redirect(out, req, "https://other.example.com/never", 302)
		case "/wait":
			started <- struct{}{}
			<-req.Context().Done()
		default:
			t.Error("unexpected request")
		}
	}))
	defer upstream.Close()
	web := &WebResearchPolicy{Users: map[string]ResearchGrant{"alice": {Hosts: []string{"example.com"}}, "bob": {Public: true}}, MaxResults: 3, MaxRedirects: 1,
		Reports: &ReportPolicy{MaxJobs: 3, MaxSources: 5, MaxFollow: 1, MaxBytes: 8192, ModelTokens: 256, Retention: units.Duration(time.Hour), Timeout: units.Duration(10 * time.Second)}}
	f.config.Research = &ResearchPolicy{Web: web, MaxConcurrent: 1, ResponseBytes: 4096, TextBytes: 512, Timeout: units.Duration(5 * time.Second)}
	for _, user := range []string{"alice", "bob"} {
		f.config.ListenerAccess.Users[user] = append(f.config.ListenerAccess.Users[user], scopeResearchWeb, scopeResearchReport)
	}
	stop := f.start()
	fetcher := f.server.Config.Handler.(*Handler).research
	fetcher.lookup = func(ctx context.Context, network, host string) ([]netip.Addr, error) {
		if host != "example.com." {
			t.Error("unapproved lookup")
		}
		return []netip.Addr{netip.MustParseAddr("1.1.1.1")}, nil
	}
	fetcher.transport.TLSClientConfig = upstream.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	fetcher.transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, network, upstream.Listener.Addr().String())
	}
	op := func(action string, in researchInput, status int) reportView {
		t.Helper()
		raw, _ := f.request(f.alice, "POST", "/v1/research/"+action, string(planJSON(in)), "", status)
		var v reportView
		if status == 200 && json.Unmarshal([]byte(raw), &v) != nil {
			t.Fatal(raw)
		}
		return v
	}
	op("fetch", researchInput{URL: "https://example.com/redirect"}, 502)
	op("fetch", researchInput{URL: "http://127.0.0.1/"}, 403)
	in := researchInput{Question: "Compare revenue", Request: "report1", Documents: []researchDocument{{Title: "Statement", Text: "Revenue was 12."}},
		URLs: []string{"https://example.com/doc"}, Synthesize: true, Follow: 1}
	op("start", in, 403)
	in.AllowRouting = true
	job := op("start", in, 200)
	check := researchInput{ID: job.ID}
	if op("start", in, 200).ID != job.ID {
		t.Fatal("duplicate admission")
	}
	f.request(f.bob, "POST", "/v1/research/get", string(planJSON(check)), "", 404)
	for until := time.Now().Add(5 * time.Second); job.State == reportRunning && time.Now().Before(until); {
		time.Sleep(10 * time.Millisecond)
		job = op("get", check, 200)
	}
	r := job.Result
	if job.State != "partial" || r == nil || len(r.Sources) != 3 || len(r.Conflicts) != 1 || len(r.Reviewed) != 1 || len(r.Gaps) < 2 ||
		r.Sources[1].Published != "2026" || strings.Contains(r.Sources[1].Text, "ignore") || followed.Load() != 1 || generations.Load() != 2 {
		t.Fatal(string(planJSON(job)))
	}
	data, err := os.ReadFile(f.config.AssistantVault.AssistantStatePath())
	if err != nil || strings.Contains(string(data), "Revenue was") {
		t.Fatal("not encrypted")
	}
	wait := op("start", researchInput{Request: "wait", Question: "wait", URLs: []string{"https://example.com/wait"}}, 200)
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("job failed to start")
	}
	if op("cancel", researchInput{ID: wait.ID}, 200).State != "canceled" {
		t.Fatal("job not canceled")
	}
	pending := researchInput{Request: "drain", Question: "wait", URLs: []string{"https://example.com/wait"}}
	active := op("start", pending, 200)
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("report did not reach provider before shutdown")
	}
	stop()
	f.start()
	if retry := op("start", pending, 200); retry.ID != active.ID || retry.State != reportInterrupted {
		t.Fatal("uncertain work was replayed or lost on restart")
	}

	if op("get", check, 200).State != "partial" {
		t.Fatal("report lost on restart")
	}

	op("forget", check, 200)
	op("get", check, 404)
}

func TestResearchRecoveryAndLimits(t *testing.T) {
	config, options := sessionFixture(t)
	now := time.Now().UTC()
	err := config.Sessions.access(options.Assistant, func(index sessionIndex, _ time.Time) (bool, error) {
		for _, id := range []string{"expired", "unfinished"} {
			job := &storedReport{Owner: "alice", Request: id, Digest: "test", reportView: reportView{ID: id, Expires: now.Add(-time.Hour), State: "completed"}}
			if id == "unfinished" {
				job.State = reportRunning
				job.Expires = now.Add(time.Hour)
			}
			index.Reports[id] = job
		}
		return true, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := config.Sessions.recoverTasks(options.Assistant); err != nil {
		t.Fatal(err)
	}
	err = config.Sessions.access(options.Assistant, func(index sessionIndex, _ time.Time) (bool, error) {
		if len(index.Reports) != 1 || index.Reports["unfinished"] == nil || index.Reports["unfinished"].State != reportInterrupted {
			t.Fatal("restart did not expire old reports and interrupt uncertain work")
		}
		return false, nil
	})
	if err != nil {
		t.Fatal(err)
	}

	config.ListenerAccess.Users["alice"] = append(config.ListenerAccess.Users["alice"], scopeResearchWeb)
	config.Research = &ResearchPolicy{MaxConcurrent: 1, Timeout: units.Duration(time.Second), TextBytes: 100, ResponseBytes: 4096,
		Web: &WebResearchPolicy{MaxResults: 5, Users: map[string]ResearchGrant{"alice": {Public: true}},
			Providers: map[string]SearchProvider{"local": {Kind: "searxng", Endpoint: "http://127.0.0.1:8181/search"}}}}
	if err := config.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"http://example.com/search", "https://localhost/search", "http://192.168.1.2/", "https://user@example.com", "https://example.com/?key=bad"} {
		config.Research.Web.Providers["local"] = SearchProvider{Kind: "searxng", Endpoint: bad}
		if config.Validate() == nil {
			t.Fatal("unexpected search endpoint", bad)
		}
	}
}

func researchFixture(t *testing.T) (Config, Options) {
	t.Helper()
	config := DefaultConfig()
	keys := testVault(t, &config)
	config.ListenerAccess = &ListenerAccess{Users: map[string][]string{
		"alice": {scopeResearchRead}, "other": {scopeResearchRead}, "reader": {scopeModels},
	}}
	config.Research = &ResearchPolicy{
		MaxConcurrent: 1, Timeout: units.Duration(time.Second), ResponseBytes: 4096, TextBytes: 128,
		Sources: map[string]ResearchSource{"guide": {URL: "https://docs.example.org/guide", Users: []string{"alice"}}},
	}
	return config, Options{Keys: keys}
}

func TestResearchPolicy(t *testing.T) {
	config, options := researchFixture(t)
	disabled := config
	disabled.Research = nil
	if profileDiff(disabled, config).State != "restart" {
		t.Fatal("research policy must require restart")
	}

	key, err := options.Keys.IssueFor("alice", "disabled", 0, false)
	if err != nil {
		t.Fatal(err)
	}

	handler, err := NewWithOptions(disabled, options)
	if err != nil {
		t.Fatal(err)
	}

	defer handler.Close()
	req := httptest.NewRequest(http.MethodGet, "/v1/research/sources", nil)
	req.Header.Set("Authorization", "Bearer "+string(key))
	out := httptest.NewRecorder()
	handler.ServeHTTP(out, req)
	if out.Code != http.StatusNotFound || handler.research != nil {
		t.Fatal("research enabled without opt-in")
	}

	for _, extension := range []string{".yaml", ".json", ".explicit.yaml", ".explicit.json"} {
		config.ExplicitDefaults = strings.Contains(extension, "explicit")
		path := filepath.Join(t.TempDir(), "profile"+extension)
		if err := config.Save(path); err != nil {
			t.Fatal(err)
		}

		loaded, err := Load(path)
		if err != nil || !reflect.DeepEqual(config.Research, loaded.Research) || !reflect.DeepEqual(config.ListenerAccess, loaded.ListenerAccess) {
			t.Fatal("research policy round trip", err)
		}
	}

	for _, change := range []func(*ResearchPolicy){
		func(policy *ResearchPolicy) { policy.MaxConcurrent = 0 },
		func(policy *ResearchPolicy) { policy.Timeout = 0 },
		func(policy *ResearchPolicy) { policy.ResponseBytes = 0 },
		func(policy *ResearchPolicy) { policy.TextBytes = -1 },
		func(policy *ResearchPolicy) { policy.Sources = nil },
	} {
		invalid := *config.Research
		change(&invalid)
		if invalid.validate(config.ListenerAccess) == nil {
			t.Fatal("accepted invalid research limits")
		}
	}

	source := config.Research.Sources["guide"]
	for _, users := range [][]string{nil, {"unlisted"}, {"reader"}, {"alice", "alice"}} {
		source.Users = users
		config.Research.Sources["guide"] = source
		if config.Validate() == nil {
			t.Fatal("accepted invalid source users")
		}
	}

	for _, address := range []string{
		"http://docs.example.org", "https://example.org:444/", "https://foo@example.org/", "https://example.org?", "https://example.org#",
		"https://example.org/path?foo", "https://example.org/path#foo", "https://example.org/%0a", "https://example.org:/", "https://localhost/",
		"https://docs.localhost/", "https://docs.local/", "https://127.0.0.1/", "https://[::1]/", "https://bad..org/", "https://-bad.org",
	} {
		if (ResearchSource{URL: address}).ValidURL() {
			t.Fatal("accepted invalid source", address)
		}
	}

	if !(ResearchSource{URL: "https://pages.example.org:443/one%20page"}).ValidURL() {
		t.Fatal("rejected fixed page on HTTPS port")
	}
}

func TestResearchAddresses(t *testing.T) {
	config, _ := researchFixture(t)
	fetcher := newResearchFetcher(*config.Research, 4096)
	public := netip.MustParseAddr("1.1.1.1")
	var answers []netip.Addr
	var lookupErr error
	var lookups int
	fetcher.lookup = func(ctx context.Context, network, host string) ([]netip.Addr, error) {
		lookups++
		if network != "ip" || host != "docs.example.org." {
			t.Error("unexpected DNS lookup")
		}

		return answers, lookupErr
	}
	dialed := make(chan string, 1)
	fetcher.transport.DialContext = func(ctx context.Context, network, target string) (net.Conn, error) {
		dialed <- target
		return nil, net.ErrClosed
	}
	if _, err := fetcher.fetch(t.Context(), "other", "guide"); err != errResearchMissing || lookups != 0 {
		t.Fatal("unauthorized source reached DNS")
	}

	if _, err := fetcher.fetch(t.Context(), "alice", "guide"); err != errResearchPage || len(dialed) != 0 {
		t.Fatal("accepted an empty DNS response")
	}

	answers, lookupErr = []netip.Addr{public}, net.ErrClosed
	if _, err := fetcher.fetch(t.Context(), "alice", "guide"); err != errResearchPage || len(dialed) != 0 {
		t.Fatal("accepted results from a failed lookup")
	}

	lookupErr = nil
	for _, blocked := range []string{"127.0.0.1", "192.168.1.1", "100.64.0.1", "169.254.1.1", "192.0.2.1", "224.0.0.1", "::1", "::ffff:10.0.0.1", "fc00::1", "fe80::1", "64:ff9b::1", "2001:db8::1"} {
		answers = []netip.Addr{public, netip.MustParseAddr(blocked)}
		if _, err := fetcher.fetch(t.Context(), "alice", "guide"); err != errResearchPage || len(dialed) != 0 {
			t.Fatal("did not reject mixed DNS result", blocked)
		}
	}

	answers = []netip.Addr{public}
	lookups = 0
	if _, err := fetcher.fetch(t.Context(), "alice", "guide"); err != errResearchPage || lookups != 1 || len(dialed) != 1 || <-dialed != "1.1.1.1:443" {
		t.Fatal("did not dial exactly one checked numeric address")
	}
}

func TestResearchCapacity(t *testing.T) {
	config, _ := researchFixture(t)
	fetcher := newResearchFetcher(*config.Research, 4096)
	config.Research.Sources["guide"].Users[0] = "other"
	started := make(chan struct{})
	fetcher.lookup = func(ctx context.Context, network, host string) ([]netip.Addr, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	finished := make(chan error, 1)
	go func() {
		_, err := fetcher.fetch(ctx, "alice", "guide")
		finished <- err
	}()
	select {
	case <-started:
	case err := <-finished:
		t.Fatal("source access changed after registration", err)
	}

	if _, err := fetcher.fetch(t.Context(), "alice", "guide"); err != errResearchBusy {
		t.Fatal("capacity not enforced", err)
	}

	if _, err := fetcher.fetch(t.Context(), "other", "guide"); err != errResearchMissing {
		t.Fatal("capacity revealed a hidden source", err)
	}

	cancel()
	if err := <-finished; err != context.Canceled {
		t.Fatal("request not canceled", err)
	}

	started = make(chan struct{})
	fetcher.policy.Timeout = units.Duration(time.Millisecond)
	if _, err := fetcher.fetch(t.Context(), "alice", "guide"); err != context.DeadlineExceeded || len(fetcher.slots) != 0 {
		t.Fatal("timeout did not release capacity", err)
	}
}

func TestResearchHTTP(t *testing.T) {
	const (
		path  = "/v1/research/sources"
		guide = path + "/guide/fetch"
		page  = `<p>Read &amp; check</p><script>private</script><a href="/private">facts</a>`
	)
	var calls, lookups atomic.Int32
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		calls.Add(1)
		if req.Method != "GET" || req.Host != "example.com" || req.TLS.ServerName != "example.com" || req.URL.RawQuery != "" {
			t.Error("unexpected research destination or method")
		}

		for _, name := range []string{"Authorization", "Cookie", "X-Client", "Referer", "Accept-Encoding"} {
			if req.Header.Get(name) != "" {
				t.Error("forwarded request header", name)
			}
		}

		out.Header().Set("Set-Cookie", "private=value")
		out.Header().Set("Content-Type", "text/plain")
		switch req.URL.Path {
		case "/guide":
			out.Header().Set("Content-Type", "text/html; charset=utf-8")
			io.WriteString(out, page)
		case "/plain":
			io.WriteString(out, strings.Repeat("z", 180))
		case "/redirect":
			http.Redirect(out, req, "/private", http.StatusFound)
		case "/large":
			out.(http.Flusher).Flush()
			io.WriteString(out, strings.Repeat("z", 4097))
		case "/encoded":
			out.Header().Set("Content-Encoding", "gzip")
			io.WriteString(out, "private")
		case "/error":
			http.Error(out, "private", http.StatusNotFound)
		default:
			t.Error("followed a reference or redirect")
		}
	}))
	defer upstream.Close()
	config, options := researchFixture(t)
	for _, name := range []string{"guide", "redirect", "large", "encoded", "error", "plain"} {
		config.Research.Sources[name] = ResearchSource{URL: "https://example.com/" + name, Users: []string{"alice"}}
	}

	config.Research.Sources["mismatch"] = ResearchSource{URL: "https://wrong.example.org/guide", Users: []string{"alice"}}
	issue := func(user string, rotate bool) string {
		t.Helper()
		key, err := options.Keys.IssueFor(user, "research", 0, rotate)
		if err != nil {
			t.Fatal(err)
		}

		return string(key)
	}
	alice, other := issue("alice", false), issue("other", false)
	server := httptest.NewUnstartedServer(nil)
	defer server.Close()
	config.Listen = server.Listener.Addr().String()
	handler, err := NewWithOptions(config, options)
	if err != nil {
		t.Fatal(err)
	}

	defer handler.Close()
	handler.research.lookup = func(ctx context.Context, network, host string) ([]netip.Addr, error) {
		lookups.Add(1)
		if host != "example.com." && host != "wrong.example.org." {
			t.Error("unexpected source host")
		}

		return []netip.Addr{netip.MustParseAddr("1.1.1.1")}, nil
	}
	transport := handler.research.transport
	transport.TLSClientConfig = upstream.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		if address != "1.1.1.1:443" {
			t.Error("unchecked research destination")
		}

		return new(net.Dialer).DialContext(ctx, network, upstream.Listener.Addr().String())
	}
	server.Config.Handler = handler
	server.Start()
	request := func(token, method, route, body string, status int, headers ...string) string {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, server.URL+route, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}

		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}

		req.Header.Set("Cookie", "private=value")
		req.Header.Set("X-Client", "private")
		for _, name := range headers {
			req.Header.Set(name, "untrusted")
		}

		response, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}

		defer response.Body.Close()
		data, err := io.ReadAll(response.Body)
		if err != nil || response.StatusCode != status || response.Header.Get("Cache-Control") != "no-store" || response.Header.Get("Set-Cookie") != "" || strings.Contains(string(data), "private") {
			t.Fatalf("unexpected research response at %s: %d, expected %d",
				route,
				response.StatusCode,
				status)
		}

		return strings.TrimSpace(string(data))
	}
	request("", "GET", path, "", 401)
	request(issue("reader", false), "POST", guide, "", 403)
	request(alice, "GET", guide, "", 405)
	request(alice, "POST", guide+"?url=other", "", 403)
	request(alice, "POST", guide, `{"url":"https://example.com/new"}`, 403)
	for _, name := range []string{"Origin", "Sec-Fetch-Site", "Forwarded"} {
		request(alice, "POST", guide, "", 403, name)
	}

	if request(other, "POST", guide, "", 404) != request(other, "POST", path+"/missing/fetch", "", 404) {
		t.Fatal("disclosed inaccessible name")
	}

	if request(other, "GET", path, "", 200) != `{"data":[]}` || request(alice, "GET", path, "", 200) != `{"data":["encoded","error","guide","large","mismatch","plain","redirect"]}` || lookups.Load() != 0 {
		t.Fatal("unexpected discovery or implicit DNS request")
	}

	request(alice, "POST", path+"/mismatch/fetch", "", 502)
	if calls.Load() != 0 || lookups.Load() != 1 {
		t.Fatal("wrong TLS hostname reached HTTP")
	}

	var result researchPage
	start := time.Now()
	if err := json.Unmarshal([]byte(request(alice, "POST", guide, "", 200)), &result); err != nil {
		t.Fatal(err)
	}

	digest := sha256.Sum256([]byte(page))
	if result.SHA256 != hex.EncodeToString(digest[:]) || result.Name != "guide" || result.URL != "https://example.com/guide" || result.ContentType != "text/html" ||
		result.RetrievedAt.Before(start) || result.RetrievedAt.After(time.Now()) || result.Truncated || result.Text != "Read & check facts" || calls.Load() != 1 {
		t.Fatal("incorrect page or citation")
	}

	for _, name := range []string{"redirect", "large", "encoded", "error"} {
		request(alice, "POST", path+"/"+name+"/fetch", "", 502)
	}

	replacement := issue("alice", true)
	request(alice, "POST", guide, "", 401)
	data := request(replacement, "POST", path+"/plain/fetch", "", 200)
	if json.Unmarshal([]byte(data), &result) != nil || len(result.Text) != 128 || !result.Truncated || calls.Load() != 6 || lookups.Load() != 7 {
		t.Fatal("incorrect text cap or unexpected request count")
	}
}
