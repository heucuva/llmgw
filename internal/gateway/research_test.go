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
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/heucuva/llmgw/internal/units"
)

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
		if (ResearchSource{URL: address}).validURL() {
			t.Fatal("accepted invalid source", address)
		}
	}

	if !(ResearchSource{URL: "https://pages.example.org:443/one%20page"}).validURL() {
		t.Fatal("rejected fixed page on HTTPS port")
	}
}

func TestResearchText(t *testing.T) {
	const page = `<head><title>hidden</title></head><main>Read &amp; <b>check</b><script>hidden</script>
		<style>hidden</style><p hidden>hidden</p><aside aria-hidden="true">hidden</aside>
		<a href="https://example.org/hidden">facts</a><template>hidden</template></main>`
	result, err := extractResearchPage("text/html; charset=UTF-8", []byte(page), len(page))
	if err != nil || result.Text != "Read & check facts" || result.ContentType != "text/html" || result.Truncated {
		t.Fatal("unexpected HTML extraction", result, err)
	}

	result, err = extractResearchPage("text/plain", []byte("ab\u20ac"), 4)
	if err != nil || result.Text != "ab" || !result.Truncated {
		t.Fatal("incorrect UTF-8 truncation", result, err)
	}

	for kind, data := range map[string]string{
		"application/json": "{}", "text/plain; charset=latin1": "test", "text/html": "<script>empty</script>",
		"text/plain": "\xff", "text/plain; charset=utf-8": "x\x00y", "": "missing type",
	} {
		if page, err := extractResearchPage(kind, []byte(data), 16); err == nil || page != nil {
			t.Fatal("accepted unsupported page", kind)
		}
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
