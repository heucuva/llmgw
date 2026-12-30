package workflow

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/gateway"
)

func TestEncryptedResume(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		if requests.Add(1) == 1 {
			out.WriteHeader(http.StatusBadGateway)
			return
		}

		io.WriteString(out, `{"choices":[{"message":{"content":"second try"}}]}`)
	}))
	defer server.Close()
	config := gateway.DefaultConfig()
	config.Models[0].BaseURL = server.URL
	runner := testRunner(t, `name: demo
steps:
  - {name: prepare, type: shell, run: 'echo done >> marker'}
  - {name: note, type: store, depends_on: [prepare], prompt: 'private findings'}
  - {name: ask, type: query, depends_on: [note], prompt: '{{ steps.note.output }}'}
`, config)
	open := func() *History {
		dir := t.TempDir()
		keys := apikey.Config{Vault: filepath.Join(dir, "vault"), UnlockFile: filepath.Join(dir, "unlock")}
		if err := keys.Init(nil); err != nil {
			t.Fatal(err)
		}

		store, err := keys.Open(nil)
		if err != nil {
			t.Fatal(err)
		}

		history, err := NewHistory(runner.Profile, store)
		if err != nil {
			t.Fatal(err)
		}

		return history
	}
	history := open()
	plan, err := runner.Plan(Request{Name: "demo"}, false)
	if err != nil {
		t.Fatal(err)
	}

	failed, err := plan.Execute(t.Context(), nil, history)
	if err == nil || failed == nil || len(failed.Steps) != 3 {
		t.Fatalf("expected last step to fail: %v %v", failed, err)
	}

	path := filepath.Join(history.dir, failed.ID+".run")
	sealed, err := os.ReadFile(path)
	if err != nil || bytes.Contains(sealed, []byte("private findings")) {
		t.Fatal("missing or unencrypted run", err)
	}

	if _, err := open().Read(failed.ID); err == nil {
		t.Fatal("accepted wrong vault")
	}

	prior, err := history.Read(failed.ID)
	if err != nil || prior.Steps[1].Output != "private findings" {
		t.Fatal("missing stored findings", err)
	}

	marker := filepath.Join(runner.Directory, "marker")
	before, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}

	resume, err := runner.Resume(prior)
	if err != nil || !resume.Steps[0].Reused || resume.Steps[2].Reused || resume.Steps[2].Prompt != "private findings" {
		t.Fatal("incorrect resume preview", err)
	}

	run, err := resume.Execute(t.Context(), prior, history)
	if err != nil || run.Parent != prior.ID || run.ID == prior.ID || !run.Steps[0].Reused || run.Steps[2].Output != "second try" {
		t.Fatalf("resume: %v %v", run, err)
	}

	if after, err := os.ReadFile(marker); err != nil || !bytes.Equal(before, after) {
		t.Fatal("repeated shell work")
	}

	if original, err := os.ReadFile(path); err != nil || !bytes.Equal(sealed, original) {
		t.Fatal("overwrote parent")
	}

	if list, err := history.List(runner.Directory); err != nil || len(list) != 2 {
		t.Fatal("history", list, err)
	}

	runner.MaxItems++
	if _, err := runner.Resume(prior); err == nil {
		t.Fatal("approved a resume after settings changed")
	}

	sealed[0] ^= 1
	if err := os.WriteFile(path, sealed, 0600); err != nil {
		t.Fatal(err)
	}

	if _, err := history.Read(prior.ID); err == nil {
		t.Fatal("accepted modified history")
	}
}
