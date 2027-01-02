package gateway

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/heucuva/llmgw/extension"
	"github.com/heucuva/llmgw/internal/units"
)

func TestExtensionBinaryPolicy(t *testing.T) {
	pin := ExtensionBinary{Executable: filepath.Join(t.TempDir(), "service.exe"), SHA256: strings.Repeat("a", 64)}
	versions := map[string]ExtensionBinary{"1": pin}
	for _, rule := range []ExtensionRule{
		{Capability: extension.Service, Versions: versions, Args: []string{"mixed"}},
		{Capability: extension.Service, Versions: map[string]ExtensionBinary{}},
		{Capability: extension.Service, Versions: map[string]ExtensionBinary{"0": pin}},
		{Capability: extension.Service, Versions: map[string]ExtensionBinary{"01": pin}},
		{Capability: extension.Service, Versions: map[string]ExtensionBinary{"1": {Executable: pin.Executable}}},
		{Capability: extension.Filter, Versions: versions},
	} {
		if rule.validateBinaries() == nil {
			t.Fatalf("accepted invalid binary settings: %+v", rule)
		}
	}
}

func TestExtensionLifecycle(t *testing.T) {
	path, digest := buildExtensionFixture(t)
	next, nextDigest := buildExtensionEdition(t, "second")
	f := newMemoryFixture(t)
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	users := []string{"alice"}
	rule := ExtensionRule{Publisher: "publisher", Feed: "local", Capability: extension.Service, Users: users, Executable: path, SHA256: digest, Args: []string{"service"}}
	provider := rule
	provider.Capability, provider.Model = extension.Provider, DefaultName
	rule = ExtensionRule{Publisher: "publisher", Feed: "local", Capability: extension.Service, Users: users,
		Versions: map[string]ExtensionBinary{
			"1": {Executable: path, SHA256: digest, Args: []string{"service"}},
			"2": {Executable: next, SHA256: nextDigest, Args: []string{"upgraded"}},
			"3": {Executable: next, SHA256: nextDigest, Args: []string{"unhealthy"}},
		}}
	model := f.config.Model(DefaultName)
	model.BaseURL, model.APIs = "http://127.0.0.1:1", []string{ChatAPI}
	filter := ExtensionRule{Publisher: "publisher", Feed: "local", Capability: extension.Filter, Users: users}
	p := &ExtensionPolicy{MaxConcurrent: 2, PackageBytes: 32 << 20, MemoryBytes: 64 << 20, InputBytes: 65536, OutputBytes: 65536, Timeout: units.Duration(5 * time.Second),
		Publishers: map[string][]byte{"publisher": pub}, Feeds: map[string]ExtensionFeed{"local": {Directory: dir}},
		Slots: map[string]ExtensionRule{"echo": rule, "model": provider, "filter": filter}}
	p.Directory = t.TempDir()
	f.config.Extensions = p
	for _, user := range []string{"alice", "bob"} {
		f.config.ListenerAccess.Users[user] = append(f.config.ListenerAccess.Users[user], scopeExtensions)
	}
	cfg, _ := managedToolFixture(t)
	buildWASIFixture(t, cfg.ManagedTools)
	wasm, err := os.ReadFile(cfg.ManagedTools.Tools["echo"].Module)
	if err != nil {
		t.Fatal(err)
	}
	write := func(name string, rev uint64, data []byte, bad bool) {
		t.Helper()
		hash := digest
		if data != nil {
			hash = extension.Digest(data)
		} else if name == "echo" && rev > 1 {
			hash = nextDigest
		}
		m := extension.Manifest{API: extension.Version, Name: name, Description: "fixture", Publisher: "publisher", Revision: rev, Capability: p.Slots[name].Capability, Digest: hash}
		pkg, err := extension.Sign(m, data, priv)
		if err != nil {
			t.Fatal(err)
		}
		if bad {
			pkg.Signature[0] ^= 1
		}
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%s-%d.llmgw", name, rev)), planJSON(pkg), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("echo", 1, nil, true)
	write("model", 1, nil, false)
	write("filter", 1, wasm, false)
	stop := f.start()
	h := f.server.Config.Handler.(*Handler)
	control := func(name, action string, revision uint64, review string, success bool) map[string]any {
		t.Helper()
		result, err := h.ControlExtension(t.Context(), name, action, ExtensionControl{Revision: revision, Review: review})
		if (err == nil) != success {
			t.Fatalf("%s %s: unexpected result %v", name, action, err)
		}
		if err != nil {
			return nil
		}
		return result.(map[string]any)
	}
	control("echo", "preview", 1, "", false)
	write("echo", 1, nil, false)
	for _, name := range []string{"echo", "filter", "model"} {
		preview := control(name, "preview", 1, "", true)
		control(name, "install", 1, "stale", false)
		state := control(name, "install", 1, preview["review"].(string), true)
		if state["enabled"] != false {
			t.Fatal("install ran package")
		}
		control(name, "enable", 0, "", true)
	}
	invoke := func(key, name, text string, status int) {
		t.Helper()
		body, _ := f.request(key, "POST", "/v1/extensions/"+name, `{"input":"`+text+`"}`, "", status)
		if status == 200 && !strings.Contains(body, text) {
			t.Fatalf("bad output %q", body)
		}
	}
	invoke(f.bob, "echo", "blocked", 404)
	invoke(f.alice, "echo", "crash", 502)
	if control("echo", "status", 0, "", true)["failed"] != true {
		t.Fatal("crash not reported")
	}
	invoke(f.alice, "echo", "recovered", 200)
	invoke(f.alice, "filter", "wasi", 200)
	base, tag := createConversation(t, f, `{}`)
	answer, _ := f.request(f.alice, "POST", base+"/turns", `{"id":"one","user":"test generation"}`, tag, 200)
	if !strings.Contains(answer, "fixture answer") {
		t.Fatal("extension model not routed")
	}

	_, needs, err := inspectTask(ChatAPI, map[string]json.RawMessage{
		"messages": planJSON([]planTurn{textTurn("user", "streamed")}), "stream": planJSON(true),
	})
	if err != nil {
		t.Fatal(err)
	}
	needs.username = "alice"
	worker := Endpoint{extension: h.config.extensions["model"]}
	if worker.supports(needs) || !(Endpoint{}).supports(needs) {
		t.Fatal("streaming must skip non-streaming extension models before routing")
	}

	write("filter", 2, []byte("invalid-wasm"), false)
	control("filter", "preview", 2, "", false)
	invoke(f.alice, "filter", "prior", 200)
	checkVersion := func(want string) {
		t.Helper()
		body, _ := f.request(f.alice, "POST", "/v1/extensions/echo", `{"input":"version"}`, "", 200)
		if strings.TrimSpace(body) != `{"output":"`+want+`"}` {
			t.Fatalf("wrong executable or arguments: %s", body)
		}
	}

	checkVersion("first:service")
	write("echo", 2, nil, false)
	preview := control("echo", "preview", 2, "", true)
	control("echo", "upgrade", 2, preview["review"].(string), true)
	checkVersion("second:upgraded")
	write("echo", 3, nil, false)
	preview = control("echo", "preview", 3, "", true)
	control("echo", "upgrade", 3, preview["review"].(string), false)
	checkVersion("second:upgraded")
	state := control("echo", "rollback", 0, "", true)
	if state["installed"].(extension.Manifest).Revision != 1 {
		t.Fatal("wrong rollback version")
	}
	checkVersion("first:service")
	done := make(chan error, 1)
	go func() {
		_, err := h.config.extensions["echo"].invoke(t.Context(), "alice", extension.Service, json.RawMessage(`"slow"`))
		done <- err
	}()
	for deadline := time.Now().Add(time.Second); len(h.config.extensions["echo"].capacity) == 0; {
		if time.Now().After(deadline) {
			t.Fatal("call not admitted")
		}
		time.Sleep(time.Millisecond)
	}
	control("echo", "disable", 0, "", true)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	invoke(f.alice, "echo", "blocked", 404)
	stop()
	f.start()
	h = f.server.Config.Handler.(*Handler)
	if state := control("echo", "status", 0, "", true); state["enabled"] != false || state["installed"].(extension.Manifest).Revision != 1 {
		t.Fatal("expected disabled, verified rollback after restart")
	}
	control("echo", "enable", 0, "", true)
	checkVersion("first:service")
	write("echo", 4, nil, false)
	control("echo", "preview", 4, "", false)
	control("echo", "preview", 2, "", true)
}

func TestClawHubFixtures(t *testing.T) {
	var buf bytes.Buffer
	writer := gzip.NewWriter(&buf)
	archive := tar.NewWriter(writer)
	for name, text := range map[string]string{
		"package.json": `{"name":"brief","version":"1.0.0","openclaw":{"template":"CLAW.md"}}`,
		"CLAW.md":      "---\nschemaVersion: 1\nagent:\n  id: brief\n  name: Brief\n  description: Write a brief\n---\nWrite a brief.",
	} {
		if err := archive.WriteHeader(&tar.Header{Name: "package/" + name, Mode: 0644, Size: int64(len(text))}); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(archive, text); err != nil {
			t.Fatal(err)
		}
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	for family, data := range map[string][]byte{"template": buf.Bytes(), "skill": []byte("---\nname: brief\ndescription: Write a brief\n---\nDraft instructions")} {
		a := HubArtifact{Family: family, Name: "brief", Version: "1.0.0", DisplayName: "Brief", Changelog: "First release", SHA256: extension.Digest(data)}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == "GET" {
				if r.Header.Get("Authorization") != "" {
					t.Error("search or import received credentials")
				}
				if r.URL.Path == "/api/v1/packages/search" {
					if r.URL.Query().Get("family") != family || r.URL.Query().Get("q") != "brief" {
						t.Error("wrong catalog family")
					}
					io.WriteString(w, `{"results":[]}`)
				} else {
					w.Write(data)
				}
				return
			}
			path, field := "/api/v1/skills", "files"
			if family == "template" {
				path, field = "/api/v1/packages", "clawpack"
			}
			if r.URL.Path != path || r.Header.Get("Authorization") != "Bearer fixture" || r.ParseMultipartForm(4<<20) != nil {
				t.Error("wrong publish contract")
				w.WriteHeader(400)
				return
			}
			file, _, err := r.FormFile(field)
			if err != nil {
				t.Error(err)
				return
			}
			defer file.Close()
			content, err := io.ReadAll(file)
			if err != nil || !bytes.Equal(content, data) {
				t.Error("artifact was altered")
			}
			var payload map[string]any
			if json.Unmarshal([]byte(r.FormValue("payload")), &payload) != nil || payload["version"] != "1.0.0" || family == "template" && payload["expectedArtifactSha256"] != a.SHA256 ||
				family == "skill" && payload["slug"] != "brief" {
				t.Error("wrong release metadata")
			}
			io.WriteString(w, `{"ok":true}`)
		}))
		t.Cleanup(server.Close)
		for _, action := range []string{"search", "import", "publish"} {
			if _, err := a.exchange(t.Context(), server.URL, action, "brief", "fixture", data); err != nil {
				t.Fatalf("%s %s: %v", family, action, err)
			}
		}
		a.SHA256 = strings.Repeat("0", 64)
		if _, err := a.exchange(t.Context(), server.URL, "publish", "", "fixture", data); err == nil {
			t.Fatal("published unreviewed artifact")
		}
	}
}
