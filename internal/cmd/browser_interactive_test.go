package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestBrowserWorkspace(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	for _, name := range []string{"../other", "dir/file", ".env", `..\other`, "file:stream"} {
		if browserSave(root, name, []byte("bad")) == nil {
			t.Fatal("unconfined path", name)
		}
	}
	if browserSave(root, "safe.txt", []byte("original")) != nil || browserSave(root, "safe.txt", []byte("replace")) == nil {
		t.Fatal("expected create without overwriting")
	}
	if data, err := browserUpload(root, "safe.txt"); err != nil || string(data) != "original" {
		t.Fatal("upload changed")
	}
	for _, origin := range []string{"file:///test", "http://example.org", "https://user@example.org", "http://127.0.0.1/folder"} {
		opts := browserOptions{origins: []string{origin}, timeout: time.Second}
		if _, err := opts.destinations(t.Context()); err == nil {
			t.Fatal("unexpected origin", origin)
		}
	}
}

func TestBrowserInteractive(t *testing.T) {
	dir := os.Getenv("LLMGW_PLAYWRIGHT_DIR")
	if dir == "" {
		t.Skip("set LLMGW_PLAYWRIGHT_DIR to a trusted Playwright package with headed Chromium")
	}
	home := t.TempDir()
	for _, name := range []string{"APPDATA", "HOME", "XDG_CONFIG_HOME"} {
		t.Setenv(name, home)
	}
	base, err := os.UserConfigDir()
	if err != nil || !strings.HasPrefix(base, home) {
		t.Fatal("expected disposable profile storage")
	}
	var foreign, posted atomic.Int32
	blocked := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { foreign.Add(1) }))
	defer blocked.Close()
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprintf(w, `<!doctype html><p id="status"></p><img src="%s/blocked"><form action="/submit" method="post">
			<label>Subject<input name="subject"></label><input type="password" value="never-print"><input type="file" aria-label="Attachment">
			<button type="button" onclick="confirm('Continue?')">Ask</button><button>Send</button></form>
			<a download href="/file">Export</a><script>document.querySelector('#status').textContent=localStorage.flag?'returning':'fresh';localStorage.flag="private-storage-token"</script>`, blocked.URL)
		case "/file":
			w.Header().Set("Content-Disposition", "attachment; filename=untrusted.txt")
			io.WriteString(w, "received")
		case "/submit":
			if r.Method == "POST" && r.FormValue("subject") == "checked" {
				posted.Add(1)
			}
			io.WriteString(w, "Submitted")
		default:
			w.WriteHeader(404)
		}
	}))
	defer site.Close()
	work := t.TempDir()
	if err := os.WriteFile(filepath.Join(work, "fixture.txt"), []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"first", "ephemeral", "resume"} {
		t.Run(mode, func(t *testing.T) {
			var reviews []string
			denyNext := false
			options := browserOptions{directory: dir, workspace: work, origins: []string{site.URL}, timeout: 8 * time.Second, lifetime: time.Minute,
				unlock: func(bool) ([]byte, error) { return []byte("test-only passphrase"), nil },
				approve: func(message string) bool {
					reviews = append(reviews, message)
					allow := !denyNext
					denyNext = false
					return allow
				}}
			if mode != "ephemeral" {
				options.profile = "fixture"
			}
			ctx, cancel := context.WithCancel(t.Context())
			in, commands := io.Pipe()
			output, out := io.Pipe()
			done := make(chan error, 1)
			go func() {
				err := options.run(ctx, in, out)
				out.CloseWithError(err)
				done <- err
			}()
			defer func() {
				cancel()
				commands.Close()
				output.Close()
				<-done
			}()
			encoder, decoder := json.NewEncoder(commands), json.NewDecoder(output)
			type item struct {
				Ref, Name string
				Manual    bool
			}
			type result struct {
				Tab, Text, Dialog string
				Elements          []item
				Downloads         []string
			}
			tab := ""
			call := func(action browserAction, reject bool) result {
				t.Helper()
				if action.Action != "" {
					action.Tab = tab
					if err := encoder.Encode(action); err != nil {
						t.Fatal(err)
					}
				}
				var reply browserReply
				if err := decoder.Decode(&reply); err != nil {
					t.Fatal(action.Action, err)
				}
				if (reply.Error != "") != reject || strings.Contains(string(reply.Result), "never-print") ||
					strings.Contains(string(reply.Result), "private-storage-token") || len(reply.Storage) > 0 {
					t.Fatalf("unexpected %s reply: %+v", action.Action, reply)
				}
				var v result
				if len(reply.Result) > 0 && reply.Result[0] == '{' {
					if err := json.Unmarshal(reply.Result, &v); err != nil {
						t.Fatal(err)
					}
				}
				return v
			}
			call(browserAction{}, false)
			tab = call(browserAction{Action: "new"}, false).Tab
			call(browserAction{Action: "navigate", URL: blocked.URL}, true)
			call(browserAction{Action: "navigate", URL: site.URL}, false)
			snapshot := call(browserAction{Action: "snapshot"}, false)
			if (mode == "resume") != strings.Contains(snapshot.Text, "returning") || mode != "resume" && !strings.Contains(snapshot.Text, "fresh") {
				t.Fatal("incorrect browser state", snapshot.Text)
			}
			if mode == "first" {
				ref := func(name string) string {
					for _, el := range snapshot.Elements {
						if el.Name == name {
							return el.Ref
						}
					}
					t.Fatalf("missing element %s: %+v", name, snapshot)
					return ""
				}
				call(browserAction{Action: "fill", Ref: ref("manual input"), Value: "denied"}, true)
				old := ref("Subject")
				call(browserAction{Action: "handoff"}, false)
				call(browserAction{Action: "fill", Ref: old, Value: "stale"}, true)
				snapshot = call(browserAction{Action: "snapshot"}, false)
				call(browserAction{Action: "fill", Ref: ref("Subject"), Value: "checked"}, false)
				call(browserAction{Action: "upload", Ref: ref("Attachment"), File: "fixture.txt"}, false)
				call(browserAction{Action: "screenshot", File: "page.png"}, false)
				call(browserAction{Action: "click", Ref: ref("Ask")}, false)
				call(browserAction{Action: "dialog", Value: "accept"}, false)
				call(browserAction{Action: "click", Ref: ref("Export")}, false)
				for until := time.Now().Add(3 * time.Second); len(snapshot.Downloads) == 0 && time.Now().Before(until); {
					time.Sleep(30 * time.Millisecond)
					snapshot = call(browserAction{Action: "snapshot"}, false)
				}
				if len(snapshot.Downloads) != 1 {
					t.Fatal("missing download")
				}
				call(browserAction{Action: "download", Ref: snapshot.Downloads[0], File: "report.txt"}, false)
				denyNext = true
				call(browserAction{Action: "click", Ref: ref("Send")}, true)
				if posted.Load() != 0 {
					t.Fatal("submitted before confirmation")
				}
				call(browserAction{Action: "click", Ref: ref("Send")}, false)
				if posted.Load() != 1 || len(reviews) < 10 {
					t.Fatal("missing review or submission", reviews)
				}
			}
			if mode == "resume" {
				call(browserAction{Action: "revoke"}, false)
			} else {
				call(browserAction{Action: "close"}, false)
			}
			if err := decoder.Decode(&browserReply{}); err != io.EOF {
				t.Fatal("unexpected browser exit", err)
			}
			if mode == "resume" {
				if _, lock, _, err := options.openProfile(); err == nil {
					lock.Close()
					t.Fatal("revoked profile reopened")
				}
			}
		})
		if t.Failed() {
			break
		}
	}
	if foreign.Load() != 0 {
		t.Fatal("visited an unapproved origin")
	}
	data, err := os.ReadFile(filepath.Join(work, "report.txt"))
	if err != nil || string(data) != "received" {
		t.Fatal("missing download")
	}
	png, err := os.ReadFile(filepath.Join(work, "page.png"))
	if err != nil || !bytes.HasPrefix(png, []byte("\x89PNG")) {
		t.Fatal("missing screenshot")
	}

	in, writer := io.Pipe()
	defer writer.Close()
	options := browserOptions{directory: dir, workspace: work, origins: []string{site.URL}, timeout: 5 * time.Second, lifetime: 2 * time.Second}
	if err := options.run(t.Context(), in, io.Discard); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("idle browser did not expire: %v", err)
	}
}
