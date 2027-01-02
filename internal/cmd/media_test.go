package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/heucuva/llmgw/internal/console"
	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/heucuva/llmgw/internal/units"
)

func mediaClientFixture(t *testing.T) (string, string, string, *atomic.Int32) {
	t.Helper()
	calls := new(atomic.Int32)
	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/media" {
			var request struct {
				Operation, Prompt string
				Data              []byte
			}
			if json.NewDecoder(r.Body).Decode(&request) != nil {
				t.Error("media payload")
				return
			}
			if request.Operation == "speech" {
				if request.Prompt != "answer" {
					t.Error("wrong reply")
				}
				json.NewEncoder(w).Encode(map[string]any{"type": "audio/wav", "data": gateway.MediaWAV(make([]byte, 24000))})
			} else {
				if len(request.Data) <= 44 {
					t.Error("missing samples")
				}
				calls.Add(1)
				io.WriteString(w, `{"text":"recognized"}`)
			}
			return
		}
		data, err := io.ReadAll(r.Body)
		if err != nil || !bytes.Contains(data, []byte("recognized")) || bytes.Contains(data, []byte("UklGR")) || len(data) > 12000 {
			t.Error("unexpected inference input")
		}
		if strings.HasPrefix(r.URL.Path, "/classify/") {
			io.WriteString(w, `{"choices":[{"message":{"content":"{\"workload\":\"simple\"}"}}]}`)
			return
		}
		io.WriteString(w, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"answer"}}]}`)
	}))
	t.Cleanup(worker.Close)
	cfg, options, key := sessionClientFixture(t, worker.URL)
	server, browser := httptest.NewUnstartedServer(nil), httptest.NewUnstartedServer(nil)
	cfg.Listen = server.Listener.Addr().String()
	cfg.ListenerAccess.Users["alice"] = append(cfg.ListenerAccess.Users["alice"], "webchat:login", "talk:use", "media:read", "media:write", "media:run", "sessions:queue")
	cfg.Sessions.QuotaBytes = 2 << 20
	cfg.Sessions.DetachedQueue = &gateway.DetachedQueuePolicy{MaxWaiting: 2, MaxPerOwner: 1}
	cfg.Sessions.WebChat = &gateway.WebChatPolicy{Listen: browser.Listener.Addr().String(), CodeTTL: units.Duration(time.Minute), GrantTTL: units.Duration(time.Hour), MaxCodes: 2, MaxGrants: 2}
	pool := gateway.MediaPool{Protocol: "worker", Operation: "transcribe", Model: "test", Capacity: 1, Endpoints: []string{worker.URL + "/media"}, Unit: "call", Users: []string{"alice"}}
	cfg.Sessions.Media = &gateway.MediaPolicy{MaxFiles: 2, MaxFileBytes: 1 << 20, MaxBytes: 1 << 20, MaxPages: 2, MaxPixels: 1024, MaxConcurrent: 2,
		Timeout: units.Duration(10 * time.Second), TTL: units.Duration(time.Hour), MaxDuration: units.Duration(10 * time.Second), Pools: map[string]gateway.MediaPool{"listen": pool}}
	pool.Operation = "speech"
	pool.Voices = map[string]gateway.MediaVoice{"reader": {Voice: "fixture"}}
	cfg.Sessions.Media.Pools["say"] = pool
	handler, err := gateway.NewWithOptions(cfg, options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := handler.Close(); err != nil {
			t.Error(err)
		}
	})
	server.Config.Handler = handler
	browser.Config.Handler = handler.WebChat(console.WebChatAssets())
	server.Start()
	browser.Start()
	t.Cleanup(server.Close)
	t.Cleanup(browser.Close)
	return cfg.Listen, browser.URL, key, calls
}

func TestMediaCLI(t *testing.T) {
	listen, _, key, calls := mediaClientFixture(t)
	t.Setenv("LLMGW_TEST_MEDIA", key)
	invoke := func(ok bool, args ...string) string {
		t.Helper()
		root := newRoot()
		root.SetArgs(append(args, "--listen", listen, "--api-key-env", "LLMGW_TEST_MEDIA"))
		var result strings.Builder
		root.SetOut(&result)
		root.SetErr(io.Discard)
		if err := root.ExecuteContext(t.Context()); (err == nil) != ok {
			t.Fatalf("%s: %v", args[1], err)
		}
		return result.String()
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "sample.wav")
	sound := gateway.MediaWAV(make([]byte, 4800))
	if err := os.WriteFile(path, sound, 0600); err != nil {
		t.Fatal(err)
	}
	var file gateway.MediaInfo
	if json.Unmarshal([]byte(invoke(true, "media", "upload", "--type", "audio/wav", "--input", path)), &file) != nil || file.ID == "" {
		t.Fatal("upload")
	}
	invoke(false, "media", "get", "--id", file.ID, "--output", path)
	dest := filepath.Join(dir, "copy.wav")
	invoke(true, "media", "get", "--id", file.ID, "--output", dest)
	if data, err := os.ReadFile(dest); err != nil || !bytes.Equal(data, sound) {
		t.Fatal("download")
	}
	invoke(true, "media", "delete", "--id", file.ID)
	if !strings.Contains(invoke(true, "talk", "listen", "--input", path, "--pool", "listen"), "recognized") {
		t.Fatal("file speech")
	}
	saved := localTalk
	defer func() { localTalk = saved }()
	localTalk = talkDevice{capture: func(context.Context, io.Writer, time.Duration) ([]byte, error) { return bytes.Clone(sound), nil }}
	invoke(true, "talk", "listen", "--mic", "--pool", "listen")
	localTalk.capture = func(context.Context, io.Writer, time.Duration) ([]byte, error) { return nil, context.Canceled }
	invoke(false, "talk", "listen", "--mic", "--pool", "listen")
	if calls.Load() != 2 || strings.TrimSpace(invoke(true, "media", "list")) != "[]" {
		t.Fatal("canceled or retained recording")
	}
}

func TestTalkWebChat(t *testing.T) {
	if os.Getenv("LLMGW_PLAYWRIGHT_DIR") == "" {
		t.Skip("requires a trusted Playwright package and matching Chromium")
	}
	listen, url, key, calls := mediaClientFixture(t)
	r, err := http.NewRequestWithContext(t.Context(), "POST", "http://"+listen+"/v1/webchat/code", nil)
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Authorization", "Bearer "+key)
	res, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var login struct{ Code string }
	if json.NewDecoder(res.Body).Decode(&login) != nil || login.Code == "" {
		t.Fatal("login code")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "node", filepath.Join("testdata", "media.cjs"), url)
	cmd.Stdin = strings.NewReader(login.Code)
	if result, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("synthetic WebChat: %v %s", err, result)
	}
	if calls.Load() != 1 {
		t.Fatalf("unexpected transcription calls: %d", calls.Load())
	}
}
