package workflow

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/heucuva/llmgw/internal/gateway"
)

func fixture(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestDiscovery(t *testing.T) {
	config := gateway.DefaultConfig()
	options := Options{Directory: t.TempDir(), Profile: filepath.Join(t.TempDir(), "config.json")}
	fixture(t, options.Profile+".workflows.yaml", "teams: {go: {detect: [go.mod]}}")
	fixture(t, filepath.Join(options.Directory, "go.mod"), "module demo")
	fixture(t, filepath.Join(options.Directory, ".llmgw", "workflows", "demo.yaml"), "name: demo")
	fixture(t, filepath.Join(options.Directory, ".llmgw", "config.json"), `{"backends":{"cli":{"command":"demo"}}}`)
	for _, trust := range []bool{false, true} {
		options.ProjectWorkflows = trust
		options.ProjectBackends = !trust
		runner, err := Open(options, config, config.WorkflowModels())
		if err != nil {
			t.Fatal(err)
		}

		if runner.Team != "go" || slices.Contains(runner.Names(), "demo") != trust || (runner.Backends["cli"].Command != "") == trust ||
			!slices.Equal(runner.Roles[defaultRole].Backends, []string{"standard/local"}) {
			t.Fatal("incorrect project trust, team or pool mapping")
		}
	}
}

func TestOrder(t *testing.T) {
	read := Step{Name: "read", Type: "shell", Run: "git status"}
	query := Step{Name: "query", Type: "query", Prompt: "Review", DependsOn: []string{"read"}}
	apply := Step{Name: "fix", Type: "apply", Source: "query", DependsOn: []string{"query"}}
	definition := Definition{Name: "audit", Steps: []Step{apply, query, read}}
	ordered, err := definition.ordered()
	if err != nil || len(ordered) != 3 || ordered[0].Name != read.Name || ordered[2].Name != apply.Name {
		t.Fatalf("unexpected order: %v, %v", ordered, err)
	}

	for _, invalid := range [][]Step{
		{read, read}, {query}, {read, apply},
		{{Name: "self", Type: "query", Prompt: "bad", DependsOn: []string{"self"}}},
		{{Name: "invalid", Type: "shell", Prompt: "bad"}},
		{{Name: "invalid", Type: "apply", Source: "read"}, read},
	} {
		definition.Steps = invalid
		if _, err := definition.ordered(); err == nil {
			t.Fatalf("accepted invalid steps: %v", invalid)
		}
	}
}

func testRunner(t *testing.T, definition string, config gateway.Config) *Runner {
	t.Helper()
	options := Options{Directory: t.TempDir(), Profile: filepath.Join(t.TempDir(), "config.yaml")}
	fixture(t, filepath.Join(filepath.Dir(options.Profile), "workflows", "demo.yaml"), definition)
	runner, err := Open(options, config, config.WorkflowModels())
	if err != nil {
		t.Fatal(err)
	}

	return runner
}

func TestPreview(t *testing.T) {
	runner := testRunner(t, `name: demo
steps:
  - {name: files, type: shell, run: 'echo {{ args.path | shell_escape }} > marker'}
  - name: review
    type: query
    depends_on: [files]
    for_each: steps.files.output | lines
    prompt: '{{ item }} {{ args.note | default("abc") | truncate_chars(2) }}'
`, gateway.DefaultConfig())
	request := Request{Name: "demo", Args: map[string]string{"path": "a'b"}}
	plan, err := runner.Plan(request, false)
	if err != nil {
		t.Fatal(err)
	}

	if plan.Steps[1].Prompt != "{{ item }} ab" || plan.Steps[0].Run != "echo "+quoteShell("a'b")+" > marker" {
		t.Fatalf("unexpected preview: %+v", plan.Steps)
	}

	vars := variables{plan: plan, step: plan.definition[1], outputs: map[string]string{"files": "one\r\ntwo\n"}}
	items, err := vars.iterations()
	if err != nil || !slices.Equal(items, []string{"one", "two"}) {
		t.Fatalf("iterations: %v %v", items, err)
	}

	for _, expression := range []string{"env.SECRET", "steps.unknown.output", "args.missing", "args.path | fake"} {
		if _, _, err := vars.evaluate(expression, false); err == nil {
			t.Fatalf("accepted %s", expression)
		}
	}

	if files, err := os.ReadDir(runner.Directory); err != nil || len(files) != 0 {
		t.Fatal("preview modified project")
	}

	preview, err := runner.Plan(Request{Name: Review}, false)
	if err != nil || len(preview.Steps) != 3 || !strings.Contains(preview.Steps[0].Run, "diff") || preview.Steps[1].Execution != parallel {
		t.Fatalf("review: %v %v", preview, err)
	}

	if !strings.HasSuffix(preview.Steps[1].Prompt, "\n{{ steps.diff.output }}") ||
		!strings.HasSuffix(preview.Steps[2].Prompt, "\nDiff: {{ steps.diff.output }}\nFindings: {{ steps.reviews.output }}") {
		t.Fatal("review preview lost the diff or findings placeholders")
	}
}

func TestApplyReviewBoundary(t *testing.T) {
	runner := testRunner(t, `name: demo
steps:
  - {name: patch, type: store, prompt: 'changes'}
  - {name: write, type: apply, depends_on: [patch], source: patch, approval_ttl: 5m}
`, gateway.DefaultConfig())
	plan, err := runner.Plan(Request{Name: "demo"}, false)
	if err != nil {
		t.Fatal(err)
	}

	step := plan.definition[1]
	if step.ApprovalTTL <= 0 || (Step{Name: "shell", Type: "shell", Run: "echo", ApprovalTTL: step.ApprovalTTL}).Validate() == nil {
		t.Fatal("approval_ttl must be exclusive to apply")
	}

	path := filepath.Join(runner.Directory, "target.txt")
	if err := os.WriteFile(path, []byte("before"), 0600); err != nil {
		t.Fatal(err)
	}

	const patch = `[{"path":"target.txt","old":"before","new":"after"}]`
	verify := func() (string, error) {
		t.Fatal("verification ran before approval")
		return "", nil
	}
	if _, err := plan.apply(step, patch, verify); err == nil {
		t.Fatal("gated apply ran without a reviewer")
	}

	var reviewed bool
	_, err = plan.applyChecked(step, patch, func(changes []*change) error {
		reviewed = len(changes) == 1 && string(changes[0].before) == "before" && string(changes[0].after) == "after"
		return context.Canceled
	}, verify)
	if data, readErr := os.ReadFile(path); err != context.Canceled || !reviewed || readErr != nil || string(data) != "before" {
		t.Fatal("review did not stop before the write", err, readErr)
	}
}

func TestApply(t *testing.T) {
	runner := testRunner(t, "", gateway.DefaultConfig())
	plan := Plan{Directory: runner.Directory, runner: runner}
	path := filepath.Join(plan.Directory, "demo.txt")
	fixture(t, path, "uncommitted\n")
	check := func(expected string) {
		t.Helper()
		if text, err := os.ReadFile(path); err != nil || string(text) != expected {
			t.Fatalf("unexpected file: %s %v", text, err)
		}
	}
	const proposal = `[{"path":"demo.txt","old":"uncommitted","new":"tested"}]`
	if _, err := plan.apply(Step{}, proposal, func() (string, error) {
		check("tested\n")
		return "", errors.New("verify")
	}); err == nil {
		t.Fatal("verification must fail")
	}

	check("uncommitted\n")
	for _, name := range []string{"../demo.txt", ".git/config", ".llmgw/config.yaml", "not-found"} {
		if _, err := plan.apply(Step{}, strings.ReplaceAll(proposal, "demo.txt", name), nil); err == nil {
			t.Fatalf("accepted invalid path %s", name)
		}
	}

	const patch = "diff --git a/demo.txt b/demo.txt\n--- a/demo.txt\n+++ b/demo.txt\n@@ -1 +1 @@\n-uncommitted\n+tested\n"
	if _, err := plan.apply(Step{}, patch, func() (string, error) { return "", nil }); err != nil {
		t.Fatal(err)
	}

	check("tested\n")
	const multiple = `[{"path":"demo.txt","old":"tested","new":"first"},{"path":"missing","old":"two","new":"second"}]`
	if _, err := plan.apply(Step{}, multiple, nil); err == nil {
		t.Fatal("expected preflight error")
	}

	check("tested\n")
	if _, err := plan.apply(Step{}, strings.ReplaceAll(proposal, "uncommitted", "tested"), func() (string, error) {
		fixture(t, path, "concurrent change\n")
		return "", errors.New("verification failed")
	}); err == nil || !strings.Contains(err.Error(), "rollback incomplete") {
		t.Fatal("expected rollback conflict", err)
	}

	check("concurrent change\n")
}

func TestReviewOverride(t *testing.T) {
	runner := testRunner(t, "", gateway.DefaultConfig())
	runner.ReviewPrompt = "Review {{ steps.diff.output }}"
	plan, err := runner.Plan(Request{Name: Review}, false)
	if err != nil || plan.Steps[1].Prompt != runner.ReviewPrompt {
		t.Fatalf("review prompt: %v %v", plan, err)
	}

	if _, _, err := (variables{plan: plan}).evaluate("args.absent | trim", false); err == nil {
		t.Fatal("missing argument passed through filter")
	}
}

func TestExecute(t *testing.T) {
	runner := testRunner(t, `name: demo
steps:
  - {name: say, type: shell, run: 'echo {{ args.note }}'}
  - {name: save, type: store, prompt: '{{ steps.say.output | trim }}', depends_on: [say]}
`, gateway.DefaultConfig())
	const note = "quoted ' text; $HOME"
	plan, err := runner.Plan(Request{Name: "demo", Args: map[string]string{"note": note}}, false)
	if err != nil {
		t.Fatal(err)
	}

	if run, err := plan.Execute(t.Context(), nil, nil); err == nil || run != nil {
		t.Fatal("store must fail before starting without a vault")
	}

	plan.definition = plan.definition[:1]
	run, err := plan.Execute(t.Context(), nil, nil)
	if err != nil || strings.TrimSpace(run.Steps[0].Output) != note || run.Persistent {
		t.Fatalf("keyless execution: %+v %v", run, err)
	}
}

func TestWorkflowCLIHelper(t *testing.T) {
	if os.Getenv("LLMGW_TEST_CLI") != "fixture" {
		return
	}

	if _, err := os.Stat("retried"); os.IsNotExist(err) {
		fixture(t, "retried", "yes")
		os.Exit(2)
	}

	io.Copy(os.Stdout, os.Stdin)
	os.Exit(0)
}

func TestCLIBackend(t *testing.T) {
	t.Setenv("LLMGW_TEST_CLI", "fixture")
	program, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	runner := testRunner(t, `name: demo
steps:
  - name: process
    type: query
    for_each: args.items | lines
    prompt: '{{ item | trim }} {{ args.items | lines | join("|") }}'
`, gateway.DefaultConfig())
	runner.Backends = map[string]Backend{"cli": {Command: program, Args: []string{"-test.run=^TestWorkflowCLIHelper$"}, MaxRetries: 1}}
	runner.Roles[defaultRole] = Role{Backends: []string{"cli"}}
	request := Request{Name: "demo", Args: map[string]string{"items": "one\ntwo"}}
	plan, err := runner.Plan(request, false)
	if err != nil || len(plan.Steps[0].Targets[0].Args) != 1 {
		t.Fatal("CLI preview", err)
	}

	run, err := plan.Execute(t.Context(), nil, nil)
	if err != nil || run.Steps[0].Output != "one one|two\ntwo one|two" || len(run.Steps[0].Calls) != 3 || run.Steps[0].Calls[1].Cost != nil {
		t.Fatalf("CLI run: %v %v", run, err)
	}

	runner.MaxItems = 1
	if _, err := runner.Plan(request, false); err == nil {
		t.Fatal("ignored max_items")
	}
}

func TestBackendModes(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/bad/chat/completions" {
			out.WriteHeader(http.StatusServiceUnavailable)
			return
		}

		io.WriteString(out, `{"choices":[{"message":{"content":"answer"}}],"usage":{"prompt_tokens":4,"completion_tokens":2}}`)
	}))
	defer server.Close()
	config := gateway.DefaultConfig()
	config.Models[0].BaseURL = server.URL + "/good"
	second := config.Models[0]
	second.Name, second.BaseURL = "other", server.URL+"/bad"
	config.Models = append(config.Models, second)
	config.Pool("standard").Members = []gateway.Member{{Model: "other"}, {Model: "local"}}
	runner := testRunner(t, "", config)
	runner.Backends = map[string]Backend{"local": {InputCost: new(1.0), OutputCost: new(3.0)}}
	for _, mode := range []string{first, parallel, fallback} {
		var calls []Call
		text, err := runner.query(t.Context(), Step{Role: defaultRole, Execution: mode, Prompt: "question"}, &calls)
		if (err == nil) != (mode == fallback) || calls[0].Error == "" {
			t.Fatalf("%s: %v %v", mode, calls, err)
		}

		if mode != first && (len(calls) != 2 || calls[1].Cost == nil || *calls[1].Cost != 0.00001 || !strings.Contains(text, "answer")) {
			t.Fatalf("%s: missing response or usage: %v", mode, calls)
		}
	}
}
