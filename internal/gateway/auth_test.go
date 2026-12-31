package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/documents"
	"github.com/heucuva/llmgw/internal/units"
)

func testVault(t *testing.T, config *Config) *apikey.Store {
	t.Helper()
	dir := t.TempDir()
	config.APIKeys = &apikey.Config{Vault: filepath.Join(dir, "vault"), UnlockFile: filepath.Join(dir, "secret")}
	if err := config.APIKeys.Init(nil); err != nil {
		t.Fatal(err)
	}

	store, err := config.APIKeys.Open(nil)
	if err != nil {
		t.Fatal(err)
	}

	return store
}

func TestListenerAuth(t *testing.T) {
	config := DefaultConfig()
	store := testVault(t, &config)
	if _, err := New(config); err == nil {
		t.Fatal("configured authentication must not silently turn off")
	}

	var logs strings.Builder
	handler, err := NewWithOptions(config, Options{Keys: store, Fingerprint: "profile", Logger: log.New(&logs, "", 0)})
	if err != nil {
		t.Fatal(err)
	}

	token, err := store.IssueFor("alice", "vscode", 0, false)
	if err != nil {
		t.Fatal(err)
	}

	bearer := "Bearer " + string(token)
	check := func(path string, want int, headers ...string) {
		t.Helper()
		logs.Reset()
		method := http.MethodPost
		if path == "models" {
			method = http.MethodGet
		}

		req := httptest.NewRequest(method, "/v1/"+path, strings.NewReader("not json"))
		for _, value := range headers {
			req.Header.Add("Authorization", value)
		}

		reply := httptest.NewRecorder()
		handler.ServeHTTP(reply, req)
		authenticated := want == http.StatusOK || want == http.StatusBadRequest
		if strings.Contains(logs.String(), `username="alice" key_name="vscode"`) != authenticated || strings.Contains(logs.String(), string(token)) {
			t.Fatalf("%s: incorrect API key logging for status %d", path, want)
		}

		challenge := reply.Header().Get("WWW-Authenticate") != ""
		if reply.Code != want || challenge != (want == http.StatusUnauthorized) ||
			(reply.Header().Get(ConfigHeader) == "profile") != (want == http.StatusOK) || strings.Contains(reply.Body.String(), string(token)) {
			t.Fatalf("%s returned %d, expected %d or incorrect auth headers", path, reply.Code, want)
		}
	}
	for _, api := range []string{"models", ChatAPI, ResponsesAPI} {
		check(api, http.StatusUnauthorized)
		check(api, http.StatusUnauthorized, "Bearer bad")
		check(api, http.StatusUnauthorized, bearer, bearer)
	}

	check("models", http.StatusOK, bearer)
	check(ChatAPI, http.StatusBadRequest, bearer)
	check(ResponsesAPI, http.StatusBadRequest, bearer)
	if err := store.DeleteFor("alice", "vscode"); err != nil {
		t.Fatal(err)
	}

	check("models", http.StatusUnauthorized, bearer)
	if err := os.Remove(config.APIKeys.Vault); err != nil {
		t.Fatal(err)
	}

	check("models", http.StatusServiceUnavailable, bearer)
}

func TestProgressScopes(t *testing.T) {
	config := DefaultConfig()
	keyless, err := New(config)
	if err != nil {
		t.Fatal(err)
	}

	reply := httptest.NewRecorder()
	keyless.ServeHTTP(reply, httptest.NewRequest(http.MethodGet, "/v1/progress", nil))
	if reply.Code != http.StatusNotFound {
		t.Fatalf("keyless progress returned HTTP %d", reply.Code)
	}

	store := testVault(t, &config)
	handler, err := NewWithOptions(config, Options{Keys: store})
	if err != nil {
		t.Fatal(err)
	}
	defer handler.Close()

	issue := func(name string) string {
		t.Helper()
		token, err := store.IssueFor("alice", name, 0, false)
		if err != nil {
			t.Fatal(err)
		}

		return string(token)
	}
	first, second := issue("editor"), issue("shell")
	owner, err := store.Authenticate(first)
	if err != nil {
		t.Fatal(err)
	}

	read := func(token string, want int) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/v1/progress", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		reply := httptest.NewRecorder()
		handler.ServeHTTP(reply, req)
		if reply.Code != want || reply.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("progress HTTP %d, want %d with no-store", reply.Code, want)
		}

		return strings.TrimSpace(reply.Body.String())
	}
	read("", http.StatusUnauthorized)
	active := handler.router.track(owner.ID, ResponsesAPI, "", time.Now())
	var items []progressItem
	if json.Unmarshal([]byte(read(first, http.StatusOK)), &items) != nil || len(items) != 1 || items[0].ID != active.id || items[0].API != ResponsesAPI {
		t.Fatal("missing active request")
	}

	if read(second, http.StatusOK) != "[]" {
		t.Fatal("sibling key saw active request")
	}

	sibling, err := store.Authenticate(second)
	if err != nil {
		t.Fatal(err)
	}

	other := handler.router.track(sibling.ID, ChatAPI, "8accf7d0-03c2-4386-a3e7-2600762a4966", time.Now())
	other.main.report(progressStage{Stage: "queued", Pool: plannerPool, Position: 2, Reason: "capacity"})
	admin := handler.AdminProgress()
	if len(admin) != 2 || !slices.ContainsFunc(admin, func(item RequestProgress) bool {
		return item.ID == other.id && item.Stage == "queued" && item.Position == 2
	}) || strings.Contains(read(first, http.StatusOK), other.id) || strings.Contains(read(second, http.StatusOK), active.id) {
		t.Fatal("admin and listener progress scopes differ from expected")
	}

	encoded, err := json.Marshal(admin)
	if err != nil || strings.Contains(string(encoded), other.clientID) || strings.Contains(string(encoded), owner.ID) || strings.Contains(string(encoded), sibling.ID) {
		t.Fatal("admin progress exposed client or key identifiers")
	}

	handler.router.progress.Delete(other.id)
	handler.router.progress.Delete(active.id)
	if read(first, http.StatusOK) != "[]" || len(handler.AdminProgress()) != 0 {
		t.Fatal("retained finished request")
	}
}

func TestProgressStream(t *testing.T) {
	const interval = 2 * time.Second
	config := DefaultConfig()
	config.Runtime.ProgressInterval = units.Duration(-interval)
	if config.Validate() == nil {
		t.Fatal("accepted a negative progress interval")
	}

	config.Runtime.ProgressInterval = units.Duration(interval)
	store := testVault(t, &config)
	handler, err := NewWithOptions(config, Options{Keys: store})
	if err != nil {
		t.Fatal(err)
	}
	defer handler.Close()
	token, err := store.IssueFor("alice", "agent", 0, false)
	if err != nil {
		t.Fatal(err)
	}

	entry, err := store.Authenticate(string(token))
	if err != nil {
		t.Fatal(err)
	}

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/v1/progress", nil)
		req.Header.Set("Authorization", "Bearer "+string(token))
		req.Header.Set("Accept", "text/event-stream")
		reply := httptest.NewRecorder()
		done := make(chan struct{})
		go func() {
			defer close(done)
			handler.ServeHTTP(reply, req)
		}()
		synctest.Wait()
		const idle = "event: progress\ndata: []\n\n"
		if !reply.Flushed || reply.Header().Get("Content-Type") != "text/event-stream" || reply.Body.String() != idle {
			t.Fatal("missing initial empty progress snapshot")
		}

		active := handler.router.track(entry.ID, ChatAPI, "", time.Now())
		active.main.report(progressStage{Stage: "planning", Phase: "workers", Round: 1})
		first, endFirst := active.main.worker(ctx)
		second, endSecond := active.main.worker(ctx)
		taskProgress(first).report(progressStage{Stage: "compacting", Pass: 2})
		taskProgress(second).report(progressStage{Stage: "generating"})
		time.Sleep(interval)
		synctest.Wait()
		body := reply.Body.String()
		if strings.Count(body, "event: progress") != 2 || !strings.Contains(body, `"elapsed_ms":2000`) || !strings.Contains(body, `"workers":[{"stage":"compacting","pass":2},{"stage":"generating"}]`) {
			t.Fatal("missing parallel worker progress at the requested interval")
		}

		endFirst()
		endSecond()
		handler.router.progress.Delete(active.id)
		time.Sleep(interval)
		synctest.Wait()
		if reply.Body.String() != body+idle {
			t.Fatal("completed requests must disappear from the next snapshot")
		}

		if _, err := store.IssueFor("alice", "agent", 0, true); err != nil {
			t.Fatal(err)
		}

		time.Sleep(interval)
		synctest.Wait()
		select {
		case <-done:
			if reply.Body.String() != body+idle {
				t.Fatal("rotated key received another frame")
			}

		default:
			t.Fatal("stream continued after credential rotation")
		}
	})
}

func TestProgressBytes(t *testing.T) {
	var task progressTask
	task.report(progressStage{Stage: "planning", Round: 2, Phase: "coordinator"})
	task.report(progressStage{Stage: "generating", Pool: plannerPool})
	body := &progressBody{ReadCloser: io.NopCloser(strings.NewReader("sample")), task: &task}
	if _, err := io.CopyN(io.Discard, body, 2); err != nil {
		t.Fatal(err)
	}

	if stage := task.snapshot(); stage.ReceivedBytes != 2 || stage.Round != 2 || stage.Phase != "coordinator" {
		t.Fatalf("partial read lost planner progress: %+v", stage)
	}

	if _, err := io.Copy(io.Discard, body); err != nil || task.snapshot().ReceivedBytes != 6 {
		t.Fatal("response bytes were not accumulated", err)
	}

	task.report(progressStage{Stage: "generating", Pool: plannerPool})
	if task.snapshot().ReceivedBytes != 0 {
		t.Fatal("next generation inherited prior response bytes")
	}
}

func TestProgressOutput(t *testing.T) {
	var task progressTask
	activity := requestLog{progress: &task, start: time.Now()}
	var pending bool
	for _, test := range []struct{ event, want string }{
		{`{"type":"response.in_progress"}`, ""},
		{`{"type":"response.output_item.added","item":{"type":"reasoning"}}`, "reasoning"},
		{`{"type":"response.output_text.delta","delta":"private text"}`, "response"},
		{`{"type":"response.function_call_arguments.delta","delta":"private arguments"}`, "tool_call"},
		{`{"choices":[{"delta":{"reasoning_content":"private reasoning"}}]}`, "reasoning"},
		{`{"choices":[{"delta":{"content":"private answer"}}]}`, "response"},
		{`{"choices":[{"delta":{"function_call":{"arguments":"private arguments"}}}]}`, "tool_call"},
		{`{"choices":[{"delta":{"reasoning":"private reasoning"}}]}`, "reasoning"},
		{`{"choices":[{"delta":{"tool_calls":[{}]}}]}`, "tool_call"},
		{`{"choices":[],"usage":{"completion_tokens":1}}`, "tool_call"},
	} {
		activity.observe([]byte(test.event), &pending)
		stage := task.snapshot()
		if stage.OutputKind != test.want || strings.Contains(string(planJSON(stage)), "private") {
			t.Fatalf("unexpected progress after %s: %+v", test.event, stage)
		}
	}

	task.report(progressStage{Stage: "generating"})
	if task.snapshot().OutputKind != "" {
		t.Fatal("new generation inherited previous output kind")
	}
}

func TestPlannerStreamProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var task progressTask
		task.report(progressStage{Stage: "generating", Pool: plannerPool, Round: 2, Phase: "coordinator"})
		reader, writer := io.Pipe()
		defer writer.Close()
		response := &http.Response{
			Header: http.Header{"Content-Type": {"text/event-stream"}},
			Body:   &progressBody{ReadCloser: reader, task: &task},
		}
		const terminal = `{"status":"completed","output":[],"usage":{"output_tokens":27}}`
		go func() {
			defer reader.Close()
			reply := watchedReply{progress: &task}
			data, err := reply.read(response, ResponsesAPI, false, Runtime{}.WithDefaults())
			if err != nil || string(data) != terminal {
				t.Errorf("unexpected terminal response: %s %v",
					data,
					err)
			}
		}()

		var received int64
		for _, test := range []struct{ event, kind string }{
			{"response.reasoning_summary_text.delta", "reasoning"},
			{"response.output_text.delta", "response"},
			{"response.function_call_arguments.delta", "tool_call"},
		} {
			count, err := fmt.Fprintf(writer, "data: {\"type\":%q,\"delta\":\"private\"}\n\n", test.event)
			if err != nil {
				t.Fatal(err)
			}

			received += int64(count)
			synctest.Wait()
			stage := task.snapshot()
			if stage.ReceivedBytes != received || stage.OutputKind != test.kind || stage.Phase != "coordinator" || stage.Round != 2 {
				t.Fatalf("wrong in-flight progress: %+v", stage)
			}
		}

		if _, err := io.WriteString(writer, `data: {"type":"response.completed","response":`+terminal+`}`+"\n\n"); err != nil {
			t.Fatal(err)
		}
	})
}

func TestRequestProgress(t *testing.T) {
	for _, api := range []string{ChatAPI, ResponsesAPI} {
		t.Run(api, func(t *testing.T) {
			ready := make(chan struct{})
			classified := make(chan string, 1)
			generated := make(chan string, 1)
			var read func() []progressItem
			handler, auth := adaptiveHandler(t, func(out http.ResponseWriter, req *http.Request) {
				<-ready
				items := read()
				if len(items) != 1 || items[0].API != api || items[0].ID == "" {
					t.Error("missing live request")
					return
				}

				item := items[0]
				if strings.HasPrefix(req.URL.Path, "/classify/") {
					if item.Stage != "classifying" {
						t.Errorf("classifier stage %q", item.Stage)
					}

					classified <- item.ID
					io.WriteString(out, `{"choices":[{"message":{"content":"{\"workload\":\"simple\"}"}}]}`)
					return
				}

				if item.Stage != "generating" || item.Pool != "simple" {
					t.Errorf("unexpected generation progress: %+v", item)
				}

				generated <- item.ID
				if api == ResponsesAPI {
					out.Header().Set("Content-Type", "text/event-stream")
					io.WriteString(out, "data: {\"type\":\"response.completed\"}\n\n")
					return
				}

				io.WriteString(out, `{"choices":[{"message":{"content":"answer"}}]}`)
			})
			read = func() []progressItem {
				req := httptest.NewRequest(http.MethodGet, "/v1/progress", nil)
				req.Header.Set("Authorization", auth)
				reply := httptest.NewRecorder()
				handler.ServeHTTP(reply, req)
				var items []progressItem
				if json.Unmarshal(reply.Body.Bytes(), &items) != nil || strings.Contains(reply.Body.String(), "private") {
					t.Error("invalid or sensitive progress")
				}

				return items
			}
			close(ready)
			body := `{"messages":[{"role":"user","content":"private task"}]}`
			if api == ResponsesAPI {
				body = `{"input":"private task","stream":true}`
			}
			req := httptest.NewRequest(http.MethodPost, "/v1/"+api, strings.NewReader(body))
			req.Header.Set("Authorization", auth)
			reply := httptest.NewRecorder()
			handler.ServeHTTP(reply, req)
			if reply.Code != http.StatusOK || len(classified) != 1 || len(generated) != 1 || len(read()) != 0 {
				t.Fatalf("unexpected inference or retained progress: HTTP %d", reply.Code)
			}

			if id := <-classified; id != <-generated || strings.Contains(reply.Body.String(), id) {
				t.Fatal("request ID changed or appeared in the inference response")
			}
		})
	}
}

func TestConcurrentProgress(t *testing.T) {
	const first = "91fdf465-3577-4532-9c36-b586353556ae"
	const second = "e2bf7c78-f369-4f48-83ce-a09242b80913"
	started := make(chan struct{}, 1)
	fail := make(chan struct{})
	release := sync.OnceFunc(func() { close(fail) })
	defer release()
	handler, auth := adaptiveHandler(t, func(out http.ResponseWriter, req *http.Request) {
		io.Copy(io.Discard, req.Body)
		if req.Header.Get(ProgressIDHeader) != "" {
			t.Error("forwarded progress identifier")
		}

		select {
		case started <- struct{}{}:
		default:
		}

		select {
		case <-req.Context().Done():
		case <-fail:
			http.Error(out, "unavailable", http.StatusBadRequest)
		}
	})
	start := func(ctx context.Context, clientID string) <-chan int {
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/responses", strings.NewReader(`{"input":"private task"}`))
		req.Header.Set("Authorization", auth)
		req.Header.Set(ProgressIDHeader, clientID)
		done := make(chan int, 1)
		go func() {
			reply := httptest.NewRecorder()
			handler.ServeHTTP(reply, req)
			done <- reply.Code
		}()

		return done
	}
	read := func() []progressItem {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/v1/progress", nil)
		req.Header.Set("Authorization", auth)
		reply := httptest.NewRecorder()
		handler.ServeHTTP(reply, req)
		var items []progressItem
		if json.Unmarshal(reply.Body.Bytes(), &items) != nil || strings.Contains(reply.Body.String(), "private") {
			t.Fatal("unexpected progress snapshot")
		}

		return items
	}

	if code := <-start(t.Context(), "private task"); code != http.StatusBadRequest {
		t.Fatalf("invalid correlation ID returned HTTP %d", code)
	}

	const timeout = 5 * time.Second
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	defer cancel()
	active := start(ctx, first)
	select {
	case <-started:
	case <-active:
		t.Fatal("request ended before reaching the provider")
	}

	otherCtx, stop := context.WithCancel(ctx)
	defer stop()
	other := start(otherCtx, second)
	items := read()
	for len(items) < 2 && ctx.Err() == nil {
		items = read()
	}

	slices.SortFunc(items, func(left, right progressItem) int { return strings.Compare(left.ClientID, right.ClientID) })
	if len(items) != 2 || items[0].ClientID != first || items[1].ClientID != second || items[0].ID == items[1].ID {
		t.Fatal("missing or ambiguous concurrent request identifiers")
	}

	stop()
	<-other
	if items := read(); len(items) != 1 || items[0].ClientID != first {
		t.Fatal("cancellation did not remove just the second request")
	}

	release()
	if code := <-active; code == http.StatusOK || ctx.Err() != nil {
		t.Fatal("failed provider request reported success")
	}

	if len(read()) != 0 {
		t.Fatal("retained failed request")
	}
}

func TestCacheScopes(t *testing.T) {
	config := DefaultConfig()
	config.PlannerCache = config.PlannerCache.WithDefaults()
	config.PlannerCache.SnapshotsPerPlan = &documents.SnapshotRetention{Full: true}
	store := testVault(t, &config)
	config.Pools = append(config.Pools, PoolConfig{Name: plannerPool, Members: []Member{{Model: DefaultName}}})
	handler, err := NewWithOptions(config, Options{Keys: store})
	if err != nil {
		t.Fatal(err)
	}
	defer handler.Close()

	issue := func(user, name string) (string, apikey.Entry) {
		t.Helper()
		token, err := store.IssueFor(user, name, 0, false)
		if err != nil {
			t.Fatal(err)
		}

		entry, err := store.Authenticate(string(token))
		if err != nil || entry.ID == "" {
			t.Fatal("cannot authenticate test key")
		}

		return string(token), entry
	}
	first, alice := issue("alice", "editor")
	second, sibling := issue("alice", "shell")
	third, bob := issue("bob", "editor")
	save := func(owner apikey.Entry, fetched time.Time) string {
		t.Helper()
		call := functionCall{ID: "private-call-id"}
		call.Function.Name, call.Function.Arguments = "example", `{"line":12}`
		plan := planState{
			API:       ChatAPI,
			Rounds:    3,
			Goal:      "private goal",
			Messages:  []planTurn{textTurn("user", "private question"), {Role: "assistant", ToolCalls: []functionCall{call}}},
			Completed: []component{{Title: "private task", Messages: []planTurn{textTurn("tool", owner.Username+" file")}}},
			Pending:   []pendingCall{{Call: call}},
			Options:   map[string]json.RawMessage{"private": planJSON("private option")},
			Files:     fileCache{Entries: []cachedRange{{Fetched: fetched, Span: fileSpan{"/src/" + owner.Username, 1, 1}}}},
		}
		id, err := handler.documents.Put(owner.ID, plan)
		if err != nil {
			t.Fatal(err)
		}

		return id
	}
	doc := save(alice, time.Now())
	save(bob, time.Now())
	save(sibling, time.Now().Add(-time.Duration(handler.router.readLoop.CacheTTL)))
	read := func(token, suffix string, want int) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/v1/cache"+suffix, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		out := httptest.NewRecorder()
		handler.ServeHTTP(out, req)
		if out.Code != want {
			t.Fatalf("cache HTTP %d, want %d", out.Code, want)
		}

		return out.Body.String()
	}
	read("", "", http.StatusUnauthorized)
	var rows []CacheNamespace
	mine := read(first, "?user=bob", http.StatusOK)
	if json.Unmarshal([]byte(mine), &rows) != nil || len(rows) != 1 || rows[0].Key != "editor" || len(rows[0].Ranges) != 1 {
		t.Fatal("expected only the authenticated key's files")
	}

	ref := "/" + rows[0].Ranges[0].Ref
	if len(rows[0].Items) != 1 || rows[0].Items[0].Ranges != 1 || rows[0].Items[0].Label != rows[0].Ranges[0].Document {
		t.Fatal("file was not linked to its stored document")
	}

	var expired []CacheNamespace
	if json.Unmarshal([]byte(read(second, "", http.StatusOK)), &expired) != nil || len(expired) != 1 || len(expired[0].Items) != 1 || len(expired[0].Ranges) != 0 {
		t.Fatal("a namespace with no fresh file ranges must still list its documents")
	}

	item := expired[0].Items[0]
	if item.Label == "" || item.Bytes != expired[0].Bytes || item.State != "stored" || !item.Expires.After(item.Accessed) || expired[0].Namespace == rows[0].Namespace {
		t.Fatal("missing document metadata or shared namespace identifier")
	}

	document := "/" + rows[0].Items[0].Label
	contents := document + "?view=contents"
	read("", contents, http.StatusUnauthorized)
	for _, token := range []string{second, third} {
		read(token, ref, http.StatusNotFound)
		read(token, document, http.StatusNotFound)
		read(token, contents, http.StatusNotFound)
	}

	out := httptest.NewRecorder()
	handler.ServeAdminCache(out, httptest.NewRequest(http.MethodGet, "/api/cache", nil))
	if json.Unmarshal(out.Body.Bytes(), &rows) != nil || len(rows) != 3 || strings.Count(out.Body.String(), `"ref"`) != 2 {
		t.Fatal("global view lost a namespace or retained expired text")
	}

	for _, secret := range []string{alice.ID, doc, "private question", "alice file"} {
		if strings.Contains(mine, secret) || strings.Contains(out.Body.String(), secret) {
			t.Fatal("inventory exposed private data")
		}
	}

	handler.router.readLoop.CacheView = cacheViewMetadata
	if metadata := read(first, "", http.StatusOK); strings.Contains(metadata, `"ref"`) || !strings.Contains(metadata, "/src/alice") {
		t.Fatal("metadata mode should list files without issuing preview references")
	}
	read(first, ref, http.StatusForbidden)
	read(first, document, http.StatusForbidden)
	read(first, contents, http.StatusForbidden)
	handler.router.readLoop.CacheView = cacheViewDisabled
	read(first, "", http.StatusForbidden)
	read(first, contents, http.StatusForbidden)
	out = httptest.NewRecorder()
	handler.ServeAdminCache(out, httptest.NewRequest(http.MethodGet, "/api/cache", nil))
	if out.Code != http.StatusForbidden {
		t.Fatal("disabled cache view still allowed administrative inventory")
	}

	handler.router.readLoop.CacheView = cacheViewPreview
	if !handler.documents.SetClaimed(alice.ID, doc, true) {
		t.Fatal("could not claim document")
	}

	active := &planState{API: ChatAPI, previewID: doc, Messages: []planTurn{textTurn("user", "new turn")}}
	handler.router.previewPlan(alice.ID, active)
	if json.Unmarshal([]byte(read(first, "", http.StatusOK)), &rows) != nil || len(rows) != 1 || len(rows[0].Items) != 1 ||
		!rows[0].Items[0].Live || rows[0].Bytes == 0 || len(rows[0].Ranges) != 0 {
		t.Fatal("resumed preview duplicated the saved document, lost its size or exposed claimed ranges")
	}

	read(second, contents, http.StatusNotFound)
	read(third, document, http.StatusNotFound)
	if !strings.Contains(read(first, contents, http.StatusOK), "new turn") {
		t.Fatal("still showing the previous snapshot during resume")
	}

	active.Components = []component{{Title: "next task"}}
	handler.router.previewPlan(alice.ID, active)
	var progress DocumentSummary
	if json.Unmarshal([]byte(read(first, document, http.StatusOK)), &progress) != nil || progress.Components != 1 ||
		!strings.Contains(read(first, contents, http.StatusOK), "next task") {
		t.Fatal("preview did not advance with the worker assignment")
	}

	handler.router.readLoop.CacheView = cacheViewMetadata
	read(first, contents, http.StatusForbidden)
	handler.router.readLoop.CacheView = cacheViewPreview
	handler.router.working.Delete(doc)
	read(first, ref, http.StatusNotFound)
	if _, err := handler.documents.SaveTurn(alice.ID, planState{}, "marker", doc, ""); err != nil {
		t.Fatal(err)
	}

	if json.Unmarshal([]byte(read(first, "", http.StatusOK)), &rows) != nil || len(rows) != 1 || len(rows[0].Items) != 2 ||
		rows[0].Items[0].State != "resumable" || rows[0].Items[1].State != "consumed" || len(rows[0].Ranges) != 0 {
		t.Fatal("missing checkpoint or consumed history in document-only namespace")
	}

	var summary DocumentSummary
	data := read(first, document, http.StatusOK)
	if json.Unmarshal([]byte(data), &summary) != nil || summary.API != ChatAPI || summary.Rounds != 3 || summary.Messages != 2 ||
		summary.Completed != 1 || summary.ComponentMessages != 1 || strings.Contains(data, "private question") || strings.Contains(data, "alice file") {
		t.Fatal("expected a structural summary without transcript content")
	}

	var transcript DocumentContents
	if err := json.Unmarshal([]byte(read(first, contents, http.StatusOK)), &transcript); err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{"private goal", "private question", "private task", "alice file", "Tool call: example", `{"line":12}`, "Pending: example"} {
		if !strings.Contains(transcript.Text, want) {
			t.Fatalf("missing transcript text %q", want)
		}
	}

	for _, secret := range []string{alice.ID, doc, "private-call-id", "private option"} {
		if strings.Contains(transcript.Text, secret) {
			t.Fatal("transcript exposed internal state")
		}
	}

	read(first, ref, http.StatusNotFound)
	if handler.documents.SetClaimed(alice.ID, doc, true) {
		t.Fatal("inspection made a consumed handoff reusable")
	}

	search, lookup := functionCall{ID: "lookup"}, functionCall{ID: "read"}
	search.Function.Name, search.Function.Arguments = "llmgw_search", `{"query":"earlier"}`
	lookup.Function.Name, lookup.Function.Arguments = "llmgw_read", `{"id":"internal-id"}`
	plan := planState{
		API: ResponsesAPI,
		Messages: []planTurn{
			{Role: "assistant", ToolCalls: []functionCall{search}},
			{Role: "tool", ToolCallID: search.ID, Content: planJSON(`[{"id":"internal-id"}]`)},
			{Role: "assistant", ToolCalls: []functionCall{lookup}},
			{Role: "tool", ToolCallID: lookup.ID, Content: planJSON(`{"content":"raw page"}`)},
		},
		Components: []component{{Title: "active", Messages: []planTurn{
			{Role: "tool", Content: json.RawMessage(`[{"type":"text","text":"two "},{"type":"text","text":"parts"}]`)},
		}}},
	}
	id, err := handler.documents.Put(bob.ID, plan)
	if err != nil {
		t.Fatal(err)
	}

	label := documentPrefix + cacheLabel("document", id)
	req := httptest.NewRequest(http.MethodGet, "/api/cache/"+label+"?view=contents", nil)
	req.SetPathValue("ref", label)
	out = httptest.NewRecorder()
	handler.ServeAdminCache(out, req)
	if out.Code != http.StatusOK || json.Unmarshal(out.Body.Bytes(), &transcript) != nil || !strings.Contains(transcript.Text, "two parts") ||
		strings.Contains(transcript.Text, "internal-id") || strings.Contains(transcript.Text, "raw page") {
		t.Fatal("admin transcript lost multipart text or exposed internal document lookups")
	}
}

func TestOwnKeys(t *testing.T) {
	config := DefaultConfig()
	handler, err := New(config)
	if err != nil {
		t.Fatal(err)
	}

	var logs strings.Builder
	request := func(method, token string, want int) string {
		t.Helper()
		logs.Reset()
		req := httptest.NewRequest(method, "/v1/keys?username=bob&user=bob", nil)
		req.Header.Set("X-User", "bob")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}

		reply := httptest.NewRecorder()
		handler.ServeHTTP(reply, req)
		if reply.Code != want || want == http.StatusOK && reply.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("key list returned %d, want %d with appropriate caching", reply.Code, want)
		}

		return reply.Body.String()
	}
	request(http.MethodGet, "", http.StatusNotFound)
	store := testVault(t, &config)
	handler, err = NewWithOptions(config, Options{Keys: store, Logger: log.New(&logs, "", 0)})
	if err != nil {
		t.Fatal(err)
	}

	issue := func(user, name string) string {
		t.Helper()
		token, err := store.IssueFor(user, name, time.Hour, false)
		if err != nil {
			t.Fatal(err)
		}

		return string(token)
	}
	alice := issue("alice", "vscode")
	issue("bob", "vscode")
	issue("alice", "laptop")
	issue("", "unassigned")
	request(http.MethodGet, "", http.StatusUnauthorized)
	request(http.MethodGet, "invalid", http.StatusUnauthorized)
	request(http.MethodDelete, alice, http.StatusMethodNotAllowed)
	body := request(http.MethodGet, alice, http.StatusOK)
	var result struct {
		Object string
		Data   []apikey.Metadata
	}
	decoder := json.NewDecoder(strings.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&result); err != nil || result.Object != "list" || len(result.Data) != 2 {
		t.Fatalf("unexpected response shape or private fields: %v", err)
	}

	for index, name := range []string{"vscode", "laptop"} {
		info := result.Data[index]
		if info.Username != "alice" || info.Name != name || info.Status != "active" || info.Duration != "1h0m0s" || info.Expires.Sub(info.Created) != time.Hour {
			t.Fatal("incorrect key metadata or another user's key")
		}
	}

	if !strings.Contains(logs.String(), `keys username="alice" key_name="vscode"`) || strings.Contains(logs.String()+body, alice) {
		t.Fatal("incorrect key list attribution or exposed token")
	}

	if err := store.DeleteFor("alice", "vscode"); err != nil {
		t.Fatal(err)
	}

	request(http.MethodGet, alice, http.StatusUnauthorized)
}

func TestUserAffinity(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Authorization") != "" {
			t.Error("listener token reached the provider")
		}

		body, err := io.ReadAll(req.Body)
		if err != nil {
			t.Error(err)
			return
		}

		if req.URL.Path == "/classify/"+ChatAPI {
			label := Simple
			if strings.Contains(string(body), "second turn") {
				label = Standard
			}

			fmt.Fprintf(out, `{"choices":[{"message":{"content":"{\"workload\":\"%s\"}"}}]}`, label)
			return
		}

		if !strings.Contains(string(body), "first turn") {
			t.Error("answer worker lost the prefix")
		}

		out.Header().Set("Cache-Control", "public")
		io.WriteString(out, `{}`)
	}))
	defer upstream.Close()
	config := workloadOnlyConfig()
	config.Model("classifier").BaseURL = upstream.URL + "/classify"
	config.Model(DefaultName).BaseURL = upstream.URL + "/first"
	second := *config.Model(DefaultName)
	second.Name, second.BaseURL, second.Priority = "second", upstream.URL+"/second", new(99)
	config.Models = append(config.Models, second)
	for _, label := range []string{"simple", "standard"} {
		group := config.Pool(label)
		group.Members = append(group.Members, Member{Model: second.Name})
	}

	store := testVault(t, &config)
	var logs strings.Builder
	handler, err := NewWithOptions(config, Options{Keys: store, Logger: log.New(&logs, "", 0)})
	if err != nil {
		t.Fatal(err)
	}

	issue := func(name string, rotate bool) string {
		t.Helper()
		token, err := store.IssueFor("shared-owner", name, 0, rotate)
		if err != nil {
			t.Fatal(err)
		}

		return string(token)
	}
	const first = `{"role":"user","content":"first turn"}`
	const next = first + `,{"role":"assistant","content":"answer"},{"role":"user","content":"second turn"}`
	check := func(name, token, messages, mode, worker string) {
		t.Helper()
		logs.Reset()
		request := httptest.NewRequest(http.MethodPost, "/v1/"+ChatAPI, strings.NewReader(`{"user":"spoof","messages":[`+messages+`]}`))
		request.Header.Set("Authorization", "Bearer "+token)
		reply := httptest.NewRecorder()
		handler.ServeHTTP(reply, request)
		if strings.Count(logs.String(), fmt.Sprintf(` username="shared-owner" key_name=%q`, name)) != 2 || strings.Contains(logs.String(), "spoof") {
			t.Fatal("route and completion must identify the authenticated key")
		}

		if reply.Code != http.StatusOK || reply.Header().Get(EndpointHeader) != worker || reply.Header().Get("Cache-Control") != "no-store" ||
			!strings.Contains(logs.String(), "classify_input="+mode) || strings.Contains(logs.String(), token) {
			t.Fatalf("expected %s on %s, got %d on %s", mode, worker, reply.Code, reply.Header().Get(EndpointHeader))
		}
	}
	alice := issue("alice", false)
	check("alice", alice, first, "history", DefaultName)
	check("bob", issue("bob", false), first, "history", second.Name)
	check("bob", issue("bob", true), next, "delta", second.Name)
	check("alice", alice, next, "delta", DefaultName)
	check("carol", issue("carol", false), next, "history", second.Name)
	check("alice", alice, next, "replay", DefaultName)
}

func TestPrefillFallback(t *testing.T) {
	config := DefaultConfig()
	config.AllowRemote = true
	remote := *config.Model(DefaultName)
	remote.Name, remote.Remote, remote.Priority = "second", true, new(99)
	config.Models = append(config.Models, remote)
	config.Pool("standard").Members = []Member{{Model: DefaultName}, {Model: remote.Name}}
	workers := newPool(config)
	needs := requirements{identity: "alice", match: historyKey{1}}
	workers.notePrefill(remote.Name, needs.identity, needs.match)
	workers.notePrefill(DefaultName, needs.identity, historyKey{2})
	reserve := func(needs requirements, want string) func() {
		t.Helper()
		worker, release, err := workers.acquire(Standard, ChatAPI, needs)
		if err != nil || worker.Name != want {
			t.Fatalf("got %q, expected %q: %v", worker.Name, want, err)
		}

		return release
	}
	release := reserve(needs, remote.Name)
	reserve(needs, DefaultName)()
	release()
	needs.localOnly = true
	reserve(needs, DefaultName)()
	reserve(requirements{}, DefaultName)()
}
