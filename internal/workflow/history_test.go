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
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/gateway"
)

func TestApplyApproval(t *testing.T) {
	config := gateway.DefaultConfig()
	runner := testRunner(t, `name: demo
steps:
  - {name: proposal, type: store, prompt: '[{"path":"target.txt","old":"before","new":"after"}]'}
  - {name: first, type: apply, source: proposal, depends_on: [proposal], verify: 'echo verified', approval_ttl: 1h}
  - {name: next, type: store, depends_on: [first], prompt: '[{"path":"target.txt","old":"after","new":"finished"}]'}
  - {name: second, type: apply, source: next, depends_on: [next], verify: 'echo verified', approval_ttl: 1h}
`, config)
	path := filepath.Join(runner.Directory, "target.txt")
	write := func(text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	check := func(text string) {
		t.Helper()
		if data, err := os.ReadFile(path); err != nil || string(data) != text {
			t.Fatalf("target: got %q, expected %q: %v",
				data,
				text,
				err)
		}
	}
	keys := apikey.Config{Vault: runner.Profile + ".vault", UnlockFile: runner.Profile + ".unlock"}
	if err := keys.Init(nil); err != nil {
		t.Fatal(err)
	}

	open := func() *History {
		t.Helper()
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
	write("before")
	plan, err := runner.Plan(Request{Name: "demo"}, false)
	if err != nil {
		t.Fatal(err)
	}

	if run, err := plan.Execute(t.Context(), nil, nil); err == nil || run != nil {
		t.Fatal("review started without encrypted history")
	}

	pending, err := plan.Execute(t.Context(), nil, open())
	if err != nil || pending.State != awaitingApproval || len(pending.Steps) != 1 || pending.Approval == nil || pending.Approval.Step != "first" ||
		pending.Approval.Patch != pending.Steps[0].Output || pending.Approval.Verify != "echo verified" || len(pending.Approval.Targets) != 1 {
		t.Fatal("missing pending patch or verification details", err)
	}

	check("before")
	history := open()
	stored, err := history.Read(pending.ID)
	if err != nil || stored.Approval == nil || stored.Approval.Digest != pending.Approval.Digest {
		t.Fatal("lost review across restart", err)
	}

	sealed, err := os.ReadFile(filepath.Join(history.dir, pending.ID+".run"))
	if err != nil || bytes.Contains(sealed, []byte("target.txt")) || bytes.Contains(sealed, []byte(pending.Approval.Digest)) {
		t.Fatal("unencrypted review", err)
	}

	resume, err := runner.Resume(stored)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := resume.Execute(t.Context(), stored, history); err == nil {
		t.Fatal("ordinary resume bypassed approval")
	}

	if _, err := resume.Approve(t.Context(), stored, history, "wrong"); err == nil {
		t.Fatal("accepted wrong digest")
	}

	digest := pending.Approval.Digest
	t.Run("busy", func(t *testing.T) {
		release, err := open().acquire(pending.ID)
		if err != nil {
			t.Fatal(err)
		}

		defer release()
		if _, err := history.Deny(pending.ID, digest); err == nil {
			t.Fatal("denied a locked run")
		}

		if _, err := resume.Approve(t.Context(), stored, history, digest); err == nil {
			t.Fatal("approved a locked run")
		}
	})
	check("before")
	write("before with independent edit")
	if _, err := resume.Approve(t.Context(), stored, history, digest); err == nil {
		t.Fatal("accepted changed target despite matching text fragment")
	}

	check("before with independent edit")
	write("before")
	second, err := resume.Approve(t.Context(), stored, history, digest)
	if err != nil || second.State != awaitingApproval || second.ID != stored.ID || len(second.Steps) != 3 || second.Steps[1].Approved != digest || second.Approval.Step != "second" {
		t.Fatal("did not stop for separate approval", err)
	}

	check("after")
	if _, err := resume.Approve(t.Context(), stored, history, digest); err == nil {
		t.Fatal("replayed approval")
	}

	if _, err := history.Deny(second.ID, digest); err == nil {
		t.Fatal("denied a different review")
	}

	refused, err := history.Deny(second.ID, second.Approval.Digest)
	if err != nil || refused.State != denied {
		t.Fatal("deny failed", err)
	}

	if _, err := runner.Resume(refused); err == nil {
		t.Fatal("resumed denied run")
	}

	write("before")
	expired, err := plan.Execute(t.Context(), nil, history)
	if err != nil {
		t.Fatal(err)
	}

	expired.Approval.Expires = time.Now().Add(-time.Second)
	if err := history.save(expired); err != nil {
		t.Fatal(err)
	}

	if _, err := resume.Approve(t.Context(), expired, history, expired.Approval.Digest); err == nil {
		t.Fatal("accepted expired review")
	}

	expired.State = applying
	if err := history.save(expired); err != nil {
		t.Fatal(err)
	}

	if _, err := runner.Resume(expired); err == nil {
		t.Fatal("replayed uncertain apply")
	}

	fixture(t, runner.definitions["demo"], `name: demo
steps:
  - {name: proposal, type: store, prompt: '[{"path":"target.txt","old":"before","new":"after"}]'}
  - {name: first, type: apply, source: proposal, depends_on: [proposal], verify: 'exit 1', approval_ttl: 1h}
`)
	failedPlan, err := runner.Plan(Request{Name: "demo"}, false)
	if err != nil {
		t.Fatal(err)
	}

	proposal, err := failedPlan.Execute(t.Context(), nil, history)
	if err != nil || proposal.Approval == nil {
		t.Fatal("expected a pending proposal before verification", err)
	}

	failed, err := failedPlan.Approve(t.Context(), proposal, history, proposal.Approval.Digest)
	if err == nil || failed == nil || failed.State != "failed" || failed.Approval != nil || failed.Steps[1].Approved != proposal.Approval.Digest {
		t.Fatal("verification failure did not consume the approval", err)
	}

	if _, err := failedPlan.Approve(t.Context(), proposal, history, proposal.Approval.Digest); err == nil {
		t.Fatal("replayed approval after verification failed")
	}

	retry, err := failedPlan.Execute(t.Context(), failed, history)
	if err != nil || retry.Approval == nil || retry.Approval.Digest == proposal.Approval.Digest {
		t.Fatal("retry did not require a fresh review", err)
	}

	check("before")
}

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
