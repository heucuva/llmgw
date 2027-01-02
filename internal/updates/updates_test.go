package updates

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestReleaseLifecycle(t *testing.T) {
	dir, source := t.TempDir(), t.TempDir()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewTLSServer(http.FileServer(http.Dir(source)))
	defer server.Close()
	o := Options{Directory: dir, Key: hex.EncodeToString(pub), Channel: "stable", Source: server.URL + "/release.json", Client: server.Client()}
	write := func(path string, data []byte) {
		t.Helper()
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	put := func(seq uint64, value string) {
		b := []byte(value)
		write(filepath.Join(source, executable()), b)
		m, err := json.Marshal(Manifest{1, "stable", seq, runtime.GOOS + "-" + runtime.GOARCH, []Artifact{{executable(), digest(b), int64(len(b)), ""}}})
		if err != nil {
			t.Fatal(err)
		}
		env, err := json.Marshal(Envelope{m, ed25519.Sign(key, m)})
		if err != nil {
			t.Fatal(err)
		}
		write(filepath.Join(source, "release.json"), env)
	}
	run := func(action string) Status {
		t.Helper()
		s, err := o.Run(t.Context(), action)
		if err != nil {
			t.Fatal(action, err)
		}
		return s
	}
	profile := filepath.Join(dir, "config.yaml")
	write(profile, []byte("unchanged"))
	put(1, "first")
	o.Channel = "preview"
	if _, err := o.Run(t.Context(), "check"); err == nil {
		t.Fatal("accepted another channel")
	}
	o.Channel = "stable"
	write(filepath.Join(source, executable()), []byte("other"))
	if _, err := o.Run(t.Context(), "stage"); err == nil {
		t.Fatal("accepted damaged binary")
	}
	put(1, "first")
	o.Revision = run("stage").Revision
	first := o.Revision
	run("install")
	if _, err := o.Run(t.Context(), "stage"); err == nil {
		t.Fatal("accepted replayed release")
	}
	active := filepath.Join(dir, executable())
	write(active, []byte("unmanaged"))
	if _, err := o.Run(t.Context(), "status"); err == nil {
		t.Fatal("reported damaged installation as healthy")
	}
	write(active, []byte("first"))
	put(2, "second")
	o.Revision = run("stage").Revision
	run("apply")
	run("rollback")
	if data, err := os.ReadFile(active); err != nil || string(data) != "first" {
		t.Fatal("incorrect rollback")
	}
	pending, err := json.Marshal(state{"stable", o.Key, o.Revision, first, 2})
	if err != nil {
		t.Fatal(err)
	}
	stale, err := json.Marshal(state{"stable", o.Key, first, "", 1})
	if err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(dir, "pending.json"), stale)
	if _, err := o.Run(t.Context(), "recover"); err == nil {
		t.Fatal("accepted stale journal")
	}
	write(filepath.Join(dir, "pending.json"), pending)
	write(active, []byte("second"))
	if !run("status").Interrupted || run("recover").Installed != 2 {
		t.Fatal("interrupted promotion not recovered")
	}
	run("uninstall")
	if _, err := os.Stat(active); !os.IsNotExist(err) {
		t.Fatal("active binary left behind")
	}
	if data, err := os.ReadFile(profile); err != nil || string(data) != "unchanged" {
		t.Fatal("profile changed")
	}
	if run("rollback").Installed != 2 {
		t.Fatal("cannot reinstate removed binary")
	}
}
