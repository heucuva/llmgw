package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/heucuva/llmgw/internal/adminauth"
	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/diagnostics"
	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/heucuva/llmgw/internal/recovery"
	"github.com/heucuva/llmgw/internal/telemetry"
	"github.com/heucuva/llmgw/internal/units"
	"github.com/heucuva/llmgw/internal/workflow"
	"github.com/spf13/cobra"
)

const doctorCanary = "synthetic-private-value"

func doctorProfile(t *testing.T) (gateway.Config, string) {
	t.Helper()
	dir := t.TempDir()
	cfg := gateway.DefaultConfig()
	cfg.Runtime.WorkflowDirectory = dir
	cfg.Runtime.Quiet = new(true)
	// Even an accidental probe must not touch a developer's running gateway or models.
	unexpected := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		t.Errorf("unexpected %s %s", req.Method, req.URL.Path)
		w.WriteHeader(http.StatusBadRequest)
	})
	listener := httptest.NewServer(unexpected)
	t.Cleanup(listener.Close)
	provider := httptest.NewServer(unexpected)
	t.Cleanup(provider.Close)
	cfg.Listen = listener.Listener.Addr().String()
	for i := range cfg.Models {
		cfg.Models[i].BaseURL = provider.URL + "/v1"
	}

	return cfg, filepath.Join(dir, "profile.yaml")
}

func doctorCommand(t *testing.T, args ...string) *cobra.Command {
	t.Helper()
	cmd, _, err := newRoot().Find([]string{"doctor"})
	if err != nil {
		t.Fatal(err)
	}

	if err := cmd.ParseFlags(args); err != nil {
		t.Fatal(err)
	}

	cmd.SetContext(t.Context())
	cmd.SetIn(strings.NewReader(""))
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	return cmd
}

func doctorJSON(t *testing.T, path string, input io.Reader, args ...string) doctorReport {
	t.Helper()
	root := newRoot()
	var out, stderr strings.Builder
	root.SetOut(&out)
	root.SetErr(&stderr)
	root.SetIn(input)
	root.SetArgs(append([]string{"--config", path, "doctor", "--json"}, args...))
	err := root.ExecuteContext(t.Context())
	if strings.Contains(out.String()+stderr.String(), doctorCanary) {
		t.Fatal("doctor leaked private input")
	}

	var report doctorReport
	if json.Unmarshal([]byte(out.String()), &report) != nil || len(report.Checks) == 0 || (err != nil) != (report.Failed > 0) {
		t.Fatalf("unexpected exit or invalid report: %v\n%s\n%s", err, out.String(), stderr.String())
	}

	counts := map[string]int{}
	for _, item := range report.Checks {
		counts[item.Status]++
		if item.Check == "" || item.Detail == "" || (item.Status == "fail" || item.Status == "warn" || item.Status == "sugg") && item.Advice == "" {
			t.Fatalf("incomplete finding: %+v", item)
		}
	}

	if counts["pass"] != report.Passed || counts["warn"] != report.Warnings ||
		counts["fail"] != report.Failed || counts["skip"] != report.Skipped ||
		counts["sugg"] != report.Suggestions ||
		report.Passed+report.Warnings+report.Failed+report.Skipped+report.Suggestions != len(report.Checks) {
		t.Fatalf("summary disagrees with findings: %+v", report)
	}

	return report
}

func wantFinding(t *testing.T, report doctorReport, check, status, detail string) {
	t.Helper()
	for _, item := range report.Checks {
		if item.Check == check && item.Status == status && strings.Contains(item.Detail, detail) {
			return
		}
	}

	t.Fatalf("missing %s %s %q in %+v", status, check, detail, report.Checks)
}

func TestDoctorReport(t *testing.T) {
	var report doctorReport
	report.pass("Local", "ready")
	report.warn("Listener", "stopped", "start it")
	report.suggest("Privacy", "logging", "optional")
	report.skip("Remote", "offline")
	var out bytes.Buffer
	if err := report.print(&out, "console"); err != nil || !strings.Contains(out.String(), "-> start it") ||
		!strings.Contains(out.String(), "SUGG") || !strings.Contains(out.String(), "1 passed, 1 warnings, 0 failed, 1 skipped, 1 suggestions") {
		t.Fatalf("nonfatal report: %v\n%s", err, out.String())
	}

	report.fail("Storage", "missing", "restore it")
	want := []doctorFinding{
		{"pass", "Local", "ready", ""},
		{"warn", "Listener", "stopped", "start it"},
		{"sugg", "Privacy", "logging", "optional"},
		{"skip", "Remote", "offline", ""},
		{"fail", "Storage", "missing", "restore it"},
	}
	for _, format := range []string{"console", "json", "quiet"} {
		t.Run(format, func(t *testing.T) {
			out.Reset()
			if err := report.print(&out, format); err == nil {
				t.Fatal("failure lost in output mode")
			}

			switch format {
			case "quiet":
				if out.Len() != 0 {
					t.Fatal("quiet mode wrote output")
				}

			case "json":
				var parsed doctorReport
				if json.Unmarshal(out.Bytes(), &parsed) != nil || !slices.Equal(parsed.Checks, want) || parsed.Failed != 1 {
					t.Fatal("incorrect JSON findings", out.String())
				}

			case "console":
				for _, label := range []string{"PASS", "WARN", "SKIP", "FAIL", "restore it", "1 failed"} {
					if !strings.Contains(out.String(), label) {
						t.Fatalf("missing %q: %s", label, out.String())
					}
				}
			}

			reader, writer := io.Pipe()
			reader.Close()
			defer writer.Close()
			if format != "quiet" && !errors.Is(report.print(writer, format), io.ErrClosedPipe) {
				t.Fatal("output failure lost when reporting failed checks")
			}
		})
	}
}

func TestDoctorPolicyAndStorage(t *testing.T) {
	cfg, path := doctorProfile(t)
	cfg.APIKeys = &apikey.Config{Vault: path + ".keys", UnlockFile: path + ".unlock"}
	cfg.AssistantVault = &apikey.Config{Vault: path + ".assistant"}
	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}

	missing := doctorJSON(t, path, strings.NewReader(""), "--offline")
	wantFinding(t, missing, "Listener keys", "pass", "")
	wantFinding(t, missing, "Listener permissions", "warn", "")
	wantFinding(t, missing, "Listener owners", "warn", "")
	wantFinding(t, missing, "Storage", "fail", "listener vault: missing")
	wantFinding(t, missing, "Storage", "fail", "listener unlock file: missing")
	wantFinding(t, missing, "Workflows", "pass", "")
	if _, err := os.Stat(cfg.APIKeys.Vault); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("inspection initialized a vault")
	}

	bundle := diagnostics.Bundle{
		Policy: diagnostics.PolicyReport{Checks: map[string]string{
			"listener_authentication": "pass", "listener_scopes": "pass",
			"inference_limits": "pass", "persistent_admin": "pass",
		}},
		Stores: recovery.Inventory{Present: 1, External: 1, Components: map[string]string{
			"listener_vault": "present", "listener_passphrase": "external",
		}},
	}
	var healthy doctorReport
	healthy.policyAndStorage(bundle)
	if healthy.Passed != 5 || healthy.Warnings+healthy.Failed != 0 {
		t.Fatalf("present files or external passphrase misclassified: %+v", healthy)
	}

	bundle.Policy.Checks["inference_limits"] = "warning"
	bundle.Stores.Components["listener_owners"] = "unavailable"
	bundle.Stores.Gaps++
	var broken doctorReport
	broken.policyAndStorage(bundle)
	wantFinding(t, broken, "Storage", "fail", "listener owners: unavailable")
	wantFinding(t, broken, "Inference limits", "warn", "")
}

func TestDoctorRoutingAndPrivacy(t *testing.T) {
	const env = "LLMGW_TEST_DOCTOR_ACCOUNT"
	past := time.Unix(1, 0)
	cfg, _ := doctorProfile(t)
	cfg.ProviderAccounts = map[string]gateway.ProviderAccount{
		"disabled": {Disabled: true}, "expired": {ExpiresAt: &past}, "active": {KeyEnv: env},
	}
	cfg.Models = []gateway.Model{
		{Name: "inactive", Disabled: true, Target: gateway.Target{Account: "expired"}},
		{Name: "available", Target: gateway.Target{Account: "active"}},
	}
	t.Setenv(env, doctorCanary)
	var healthy doctorReport
	healthy.routingAndPrivacy(cfg)
	wantFinding(t, healthy, "Routing", "pass", "1 enabled")
	wantFinding(t, healthy, "Model prompts", "pass", "fit within")
	if healthy.Warnings+healthy.Failed != 0 || len(healthy.Checks) != 2 {
		t.Fatal("disabled model or configured credentials caused warnings", healthy)
	}

	t.Setenv(env, "")
	cfg.Runtime.Quiet = new(false)
	cfg.Telemetry = &telemetry.Policy{OTLP: "https://collector.invalid"}
	cfg.Models = append(cfg.Models,
		gateway.Model{Name: "blocked", Target: gateway.Target{Account: "disabled"}},
		gateway.Model{Name: "old", Target: gateway.Target{Account: "expired"}},
		gateway.Model{Name: "direct", Target: gateway.Target{KeyEnv: env}})
	var degraded doctorReport
	degraded.routingAndPrivacy(cfg)
	wantFinding(t, degraded, "Provider credentials", "warn", env+" missing for available, direct")
	wantFinding(t, degraded, "Provider account", "warn", "blocked: disabled")
	wantFinding(t, degraded, "Provider account", "warn", "old: expired")
	wantFinding(t, degraded, "Privacy", "sugg", "logging")
	wantFinding(t, degraded, "Privacy", "sugg", "telemetry")

	cfg.Models = cfg.Models[:1]
	cfg.Telemetry = nil
	cfg.Runtime.RequestUsage = new(true)
	var empty doctorReport
	empty.routingAndPrivacy(cfg)
	wantFinding(t, empty, "Routing", "fail", "")
	if empty.Warnings != 0 || empty.Suggestions != 0 {
		t.Fatal("doctor proposed incompatible request logging repair")
	}
}

func TestDoctorWorkflowIsolation(t *testing.T) {
	cfg, path := doctorProfile(t)
	cfg.Planner.ToolSelection.Enabled = new(false)
	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}

	project := filepath.Join(cfg.Runtime.WorkflowDirectory, ".llmgw")
	definitions := filepath.Join(project, "workflows")
	if err := os.MkdirAll(definitions, 0700); err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{"first", "second"} {
		if err := os.WriteFile(filepath.Join(definitions, name+".yaml"), []byte("invalid: "+doctorCanary), 0600); err != nil {
			t.Fatal(err)
		}
	}

	settings := workflow.Settings{Backends: map[string]workflow.Backend{
		"missing": {Command: filepath.Join(project, doctorCanary), Args: []string{doctorCanary}},
		"off":     {Command: doctorCanary, Enabled: new(false)},
	}}
	data, err := json.Marshal(settings)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(project, "config.json"), data, 0600); err != nil {
		t.Fatal(err)
	}

	untrusted := doctorJSON(t, path, strings.NewReader(""), "--offline")
	wantFinding(t, untrusted, "Tool selection", "pass", "Disabled by configuration")
	if !slices.Equal(untrusted.Workflows, []string{workflow.Review}) || untrusted.Failed != 0 {
		t.Fatal("project definitions loaded without trust")
	}

	trusted := doctorJSON(t, path, strings.NewReader(""), "--offline", "--allow-project-workflows", "--allow-project-backends", "--debug")
	wantFinding(t, trusted, "Workflows", "pass", "1 definitions")
	wantFinding(t, trusted, "Workflow first", "fail", "")
	wantFinding(t, trusted, "Workflow second", "fail", "")
	wantFinding(t, trusted, "Backend missing", "warn", "unavailable")
	if trusted.Failed != 2 || trusted.Warnings != untrusted.Warnings+1 {
		t.Fatal("did not isolate bad definitions or disabled backend", trusted.Checks)
	}
}

func TestDoctorLocalAuthorization(t *testing.T) {
	cfg, path := doctorProfile(t)
	cfg.Admin = &adminauth.Config{Mode: adminauth.Vault, Vault: &apikey.Config{
		Vault: path + ".admin", UnlockFile: path + ".unlock",
	}}
	cfg.Runtime.WorkflowDirectory = path + ".absent"
	if err := cfg.Admin.Vault.Init(nil); err != nil {
		t.Fatal(err)
	}

	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}

	denied := doctorJSON(t, path, strings.NewReader("yes\n"), "--admin-key-file", path+".missing", "--fix", "--deep")
	wantFinding(t, denied, "Administration", "fail", "")
	wantFinding(t, denied, "Protected checks", "skip", "")
	if len(denied.Workflows) != 0 || recovery.Path(cfg.Runtime.WorkflowDirectory, true) != "missing" {
		t.Fatal("performed protected operations without proof")
	}

	root := newRoot()
	root.SetArgs([]string{"--config", path, "doctor", "--offline", "--admin-browser"})
	if err := root.ExecuteContext(t.Context()); err == nil || !strings.Contains(err.Error(), "local administrator") {
		t.Fatalf("expected browser sign-in rejection: %v", err)
	}

	primary, err := adminauth.Open(*cfg.Admin, nil)
	if err != nil {
		t.Fatal(err)
	}

	key, err := primary.Issue(false)
	if err != nil {
		t.Fatal(err)
	}

	defer clear(key)
	if err := os.WriteFile(path+".key", key, 0600); err != nil {
		t.Fatal(err)
	}

	allowed := doctorJSON(t, path, strings.NewReader("yes\n"), "--admin-key-file", path+".key", "--offline", "--fix")
	wantFinding(t, allowed, "Repair", "pass", "Created")
	wantFinding(t, allowed, "Workflows", "pass", "")
	if allowed.Failed != 0 {
		t.Fatal("valid proof rejected", allowed)
	}
}

func TestDoctorListenerResponses(t *testing.T) {
	const env = "LLMGW_TEST_DOCTOR_HEALTH"
	t.Setenv(env, doctorCanary)
	for _, test := range []struct {
		name     string
		key      bool
		code     int
		header   string
		check    string
		status   string
		contains string
	}{
		{"different service", false, 200, "", "Gateway", "warn", "without"},
		{"stale profile", false, 200, "stale", "Gateway", "warn", "differs"},
		{"no model route", false, 404, "", "Gateway", "warn", "/v1/models"},
		{"no health grant", true, 404, "", "Gateway", "warn", "does not expose"},
		{"key required", false, 403, "", "Gateway", "warn", "health not verified"},
		{"wrong key", true, 401, "", "Gateway", "fail", "rejected"},
		{"wrong scope", true, 403, "", "Gateway", "fail", "rejected"},
		{"redirect", true, 302, "", "Gateway /livez", "fail", "302"},
		{"not live", true, 503, "", "Gateway /livez", "fail", "503"},
		{"ready", true, 200, "", "Gateway /readyz", "pass", "200"},
		{"timeout", false, 0, "", "Gateway", "warn", "Timed out"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var calls atomic.Int32
			local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				n := calls.Add(1)
				path, token := "/v1/models", ""
				if test.key {
					path, token = "/livez", "Bearer "+doctorCanary
					if n == 2 && test.code == http.StatusOK {
						path = "/readyz"
					}
				}

				if req.Method != http.MethodGet || req.URL.Path != path || req.Header.Get("Authorization") != token {
					t.Error("unexpected request or credential")
				}

				if test.code == 0 {
					<-req.Context().Done()
					return
				}

				w.Header().Set("Location", "/must-not-follow")
				w.Header().Set(gateway.ConfigHeader, test.header)
				http.Error(w, doctorCanary, test.code)
			}))
			defer local.Close()
			cfg, _ := doctorProfile(t)
			cfg.Listen = local.Listener.Addr().String()
			var flags []string
			if test.key {
				flags = []string{"--api-key-env", env}
			}

			if test.code == 0 {
				cfg.Runtime.ProbeTimeout = units.Duration(150 * time.Millisecond)
			}

			var report doctorReport
			report.gateway(doctorCommand(t, flags...), cfg, nil)
			wantFinding(t, report, test.check, test.status, test.contains)
			if test.key && test.code == http.StatusOK {
				wantFinding(t, report, "Gateway /livez", "pass", "")
			}

			if calls.Load() != int32(len(report.Checks)) && test.code != 0 {
				t.Fatal("followed a redirect or probed after a failed check")
			}
		})
	}

	cfg, path := doctorProfile(t)
	var missing, invalid, stopped doctorReport
	missing.gateway(doctorCommand(t, "--api-key-file", path+".missing"), cfg, nil)
	wantFinding(t, missing, "Gateway", "fail", "read the listener key")
	cfg.Listen = "[invalid"
	invalid.gateway(doctorCommand(t), cfg, nil)
	wantFinding(t, invalid, "Gateway", "fail", "Invalid")
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		panic(http.ErrAbortHandler)
	}))
	defer local.Close()
	cfg.Listen = local.Listener.Addr().String()
	stopped.gateway(doctorCommand(t), cfg, nil)
	wantFinding(t, stopped, "Gateway", "warn", "No response")
}

func TestDoctorCatalogPolicy(t *testing.T) {
	var calls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		calls.Add(1)
		if req.URL.Path != "/v1/models" || req.Method != http.MethodGet || req.Header.Get("Authorization") != "Bearer "+doctorCanary {
			t.Error("unexpected provider method, path or credentials")
		}

		io.WriteString(w, `{"data":[{"id":"advertised"}]}`)
	}))
	defer provider.Close()
	cfg, path := doctorProfile(t)
	base := provider.URL + "/v1"
	cfg.ProviderVault = &apikey.Config{Vault: path + ".providers", UnlockFile: path + ".unlock"}
	cfg.DefaultProviderAccount = "team"
	cfg.ProviderAccounts = map[string]gateway.ProviderAccount{"team": {BaseURL: base, Vault: true}}
	for i := range cfg.Models {
		cfg.Models[i].Target = gateway.Target{BaseURL: base, Account: "team", Model: cfg.Models[i].Name}
	}

	cfg.Models[0].Model = "advertised"
	var unavailable doctorReport
	unavailable.catalogs(doctorCommand(t), cfg)
	wantFinding(t, unavailable, "Catalog "+cfg.Models[0].Name, "fail", "vault unavailable")
	if err := cfg.ProviderVault.InitProviders(nil); err != nil {
		t.Fatal(err)
	}

	store, err := cfg.ProviderVault.OpenProviders(nil)
	if err != nil {
		t.Fatal(err)
	}

	if err := cfg.BindProviderStore(store); err != nil {
		t.Fatal(err)
	}

	if err := cfg.SetProviderKey("team", []byte(doctorCanary)); err != nil {
		t.Fatal(err)
	}

	var live doctorReport
	live.catalogs(doctorCommand(t), cfg)
	wantFinding(t, live, "Catalog "+cfg.Models[0].Name, "pass", "advertised")
	wantFinding(t, live, "Catalog "+cfg.Models[1].Name, "warn", "not advertised")
	if calls.Load() != 1 {
		t.Fatal("expected one GET per shared account")
	}

	past := time.Unix(1, 0)
	for _, account := range []gateway.ProviderAccount{{Disabled: true}, {ExpiresAt: &past}, {OAuth: &gateway.ProviderOAuth{}}} {
		cfg.ProviderAccounts["team"] = account
		var report doctorReport
		report.catalogs(doctorCommand(t), cfg)
		if report.Skipped != len(cfg.Models) {
			t.Fatalf("ineligible provider was contacted: %+v", report)
		}
	}

	cfg.Models[0].Disabled = true
	cfg.Models[1].Protocol = gateway.OllamaChat
	var skipped doctorReport
	skipped.catalogs(doctorCommand(t), cfg)
	if len(skipped.Checks) != 1 || skipped.Skipped != 1 || calls.Load() != 1 {
		t.Fatalf("disabled or unsupported registration probed: %+v", skipped)
	}
}

func TestDoctorRepairBoundaries(t *testing.T) {
	cfg, path := doctorProfile(t)
	cfg.Runtime.WorkflowDirectory = filepath.Join(filepath.Dir(path), "absent", "child")
	cfg.Telemetry = &telemetry.Policy{OTLP: "https://collector.invalid"}
	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}

	report := doctorJSON(t, path, strings.NewReader("yes\nno\n"), "--offline", "--fix", "--suggestions")
	wantFinding(t, report, "Workflow repair", "fail", "")
	wantFinding(t, report, "Repair", "skip", "Privacy")
	if recovery.Path(filepath.Dir(cfg.Runtime.WorkflowDirectory), true) != "missing" {
		t.Fatal("created missing ancestors")
	}

	overridden := doctorJSON(t, path, strings.NewReader("no\n"), "--offline", "--fix", "--dir", path+".override")
	wantFinding(t, overridden, "Workflow directory", "warn", path+".override")
	if overridden.Failed != 0 || recovery.Path(path+".override", true) != "missing" {
		t.Fatal("repaired a command-line override")
	}

	readErr := doctorJSON(t, path, iotest.ErrReader(io.ErrUnexpectedEOF), "--offline", "--fix")
	wantFinding(t, readErr, "Repair", "fail", "unexpected EOF")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	cmd := doctorCommand(t, "--fix", "--suggestions")
	cmd.SetContext(ctx)
	cmd.SetIn(strings.NewReader("yes\nyes\n"))
	var cancelled doctorReport
	if err := cancelled.repair(cmd, path, cfg); err != nil || cancelled.Skipped != 2 {
		t.Fatalf("cancelled consent: %v %+v", err, cancelled)
	}

	updated := cfg
	updated.Runtime.Quiet = new(false)
	updated.Telemetry = nil
	if !sameDoctorProfile(cfg, updated) {
		t.Fatal("reviewable privacy edits were rejected")
	}

	updated.Runtime.WorkflowDirectory = path + ".changed"
	if sameDoctorProfile(cfg, updated) {
		t.Fatal("unrelated edit accepted during privacy repair")
	}

	current, err := gateway.Load(path)
	if err != nil || current.Telemetry == nil {
		t.Fatal("profile changed without affirmative consent")
	}
}

func TestDoctorInteractive(t *testing.T) {
	cfg, path := doctorProfile(t)
	cfg.Runtime.WorkflowDirectory = path + ".workspace"
	cfg.Runtime.WorkflowOutput = "quiet"
	cfg.Telemetry = &telemetry.Policy{OTLP: "https://collector.invalid"}
	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}

	invoke := func(input string) (string, string) {
		t.Helper()
		root := newRoot()
		var out, review strings.Builder
		root.SetArgs([]string{"--config", path, "doctor", "--interactive", "--offline", "--suggestions"})
		root.SetIn(strings.NewReader(input))
		root.SetOut(&out)
		root.SetErr(&review)
		if err := root.ExecuteContext(t.Context()); err != nil {
			t.Fatal(err, out.String(), review.String())
		}

		return out.String(), review.String()
	}

	out, review := invoke("/cancel\nyes\n")
	if !strings.Contains(out, "Review canceled") || strings.Count(review, "[y/N]") != 1 ||
		recovery.Path(cfg.Runtime.WorkflowDirectory, true) != "missing" {
		t.Fatal("cancel did not stop the review", out, review)
	}

	out, review = invoke("yes\n\n")
	finding := strings.Index(review, "Workflow directory: Missing")
	create := strings.Index(review, "Create the configured workflow directory")
	privacy := strings.Index(review, "Back up the profile")
	if finding < 0 || create <= finding || privacy <= create || !strings.Contains(out, "Privacy settings unchanged") ||
		strings.Contains(out, "skipped project checks") || recovery.Path(cfg.Runtime.WorkflowDirectory, true) != "present" {
		t.Fatal("expected findings before consent, then a fresh report", out, review)
	}

	out, review = invoke("yes\n")
	if !strings.Contains(out, "Backup:") || strings.Contains(out, "Optional telemetry is enabled") ||
		strings.Count(review, "[y/N]") != 1 {
		t.Fatal("expected only the remaining privacy repair", out, review)
	}

	out, review = invoke("")
	if !strings.Contains(review, "No automatic repairs") || strings.Contains(review, "[y/N]") || !strings.Contains(out, "0 failed") {
		t.Fatal("repeated an applied repair", out, review)
	}
}

func TestDoctorTerminalConfirmation(t *testing.T) {
	prompt := newConfirmationPrompt("Doctor", "profile.yaml", "Create directory?")
	prompt.Update(tea.WindowSizeMsg{Width: 80, Height: 20})
	if view := prompt.View().Content; !strings.Contains(view, "Doctor") || !strings.Contains(view, "Create directory?") {
		t.Fatal("missing doctor question in terminal", view)
	}

	enter := tea.KeyPressMsg{Code: tea.KeyEnter}
	prompt.Update(enter)
	if !prompt.submitted || prompt.answer != "no" {
		t.Fatal("Enter must leave the profile unchanged")
	}

	prompt = newConfirmationPrompt("Doctor", "profile.yaml", "Create directory?")
	prompt.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	if prompt.submitted {
		t.Fatal("moving selection must not approve a repair")
	}

	prompt.Update(enter)
	if !prompt.submitted || prompt.answer != "yes" {
		t.Fatal("selected repair was not confirmed")
	}
}

func screenLine(t *testing.T, s *doctorScreen, text string) {
	t.Helper()
	s.Update(tea.PasteMsg{Content: text})
	_, action := s.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if action != nil {
		message := action()
		if _, quit := message.(tea.QuitMsg); quit {
			t.Fatal("unexpected terminal exit")
		}

		s.Update(message)
	}
}

func TestDoctorProviderEnvironment(t *testing.T) {
	const key = "LLMGW_DOCTOR_OVERRIDE"
	t.Setenv(key, "")
	var requests atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		expected := doctorCanary
		if requests.Add(1) == 2 {
			expected = "inherited"
		}

		if req.Method != http.MethodGet || req.URL.Path != "/v1/models" || req.Header.Get("Authorization") != "Bearer "+expected {
			t.Error("catalog request did not use the expected provider credential")
		}

		io.WriteString(w, `{"data":[{"id":"fixture"}]}`)
	}))
	defer provider.Close()
	cfg, path := doctorProfile(t)
	for i := range cfg.Models {
		cfg.Models[i].Target = gateway.Target{BaseURL: provider.URL + "/v1", Model: "fixture", KeyEnv: key}
	}

	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}

	file := filepath.Join(filepath.Dir(path), ".env")
	if err := os.WriteFile(file, []byte(key+"="+doctorCanary+"\n"), 0600); err != nil {
		t.Fatal(err)
	}

	for _, value := range []string{"", "inherited"} {
		t.Setenv(key, value)
		if err := bindEnvironment(doctorCommand(t, "--env-file", file), &cfg); err != nil {
			t.Fatal(err)
		}

		var report doctorReport
		report.catalogs(doctorCommand(t), cfg)
		if report.Passed != len(cfg.Models) || os.Getenv(key) != value {
			t.Fatal("unexpected credential scope or provider discovery failure")
		}
	}

	if requests.Load() != 2 {
		t.Fatal("expected one catalog request per check")
	}
}

func TestDoctorScreenDeepCheck(t *testing.T) {
	var requests atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet || req.URL.Path != "/v1/models" {
			t.Errorf("unexpected provider request: %s %s", req.Method, req.URL.Path)
		}

		if requests.Add(1) > 1 {
			http.Error(w, doctorCanary, http.StatusBadGateway)
			return
		}

		io.WriteString(w, `{"data":[{"id":"fixture"}]}`)
	}))
	defer provider.Close()
	listener := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer listener.Close()
	cfg, path := doctorProfile(t)
	cfg.Listen = listener.Listener.Addr().String()
	for i := range cfg.Models {
		cfg.Models[i].Target = gateway.Target{BaseURL: provider.URL + "/v1", Model: "fixture"}
	}

	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}

	options := workflow.Options{Profile: path}
	s := newDoctorScreen(doctorCommand(t, "--interactive"), options)
	s.Update(s.Init()())
	wantFinding(t, s.report, "Provider catalogs", "skip", "/check --deep")
	screenLine(t, s, "/check --deep")
	wantFinding(t, s.report, "Catalog "+cfg.Models[0].Name, "pass", "advertised")
	screenLine(t, s, "/check")
	wantFinding(t, s.report, "Provider catalogs", "skip", "")
	screenLine(t, s, "/check --deep extra")
	if requests.Load() != 1 || !strings.Contains(s.status, "Usage:") {
		t.Fatal("deep checks must be explicit and apply to one run only")
	}

	screenLine(t, s, "/check --deep")
	wantFinding(t, s.report, "Catalog "+cfg.Models[0].Name, "fail", "Catalog request failed")
	offline := newDoctorScreen(doctorCommand(t, "--interactive", "--offline"), options)
	offline.Update(offline.Init()())
	screenLine(t, offline, "/check --deep")
	if requests.Load() != 2 || !strings.Contains(offline.status, "--offline") {
		t.Fatal("interactive check must respect offline mode")
	}
}

func TestDoctorScreenSuggestions(t *testing.T) {
	cfg, path := doctorProfile(t)
	cfg.Runtime.Quiet = new(false)
	cfg.Telemetry = &telemetry.Policy{OTLP: "https://collector.invalid"}
	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}

	root := newRoot()
	root.SetArgs([]string{"--config", path, "doctor", "--offline", "--suggestions"})
	root.SetErr(io.Discard)
	root.SetOut(io.Discard)
	if err := root.ExecuteContext(t.Context()); err == nil || !strings.Contains(err.Error(), "--fix or --interactive") {
		t.Fatal("unpaired suggestion flag accepted", err)
	}

	s := newDoctorScreen(doctorCommand(t, "--interactive", "--offline"), workflow.Options{Profile: path})
	s.Update(tea.WindowSizeMsg{Width: 120, Height: 50})
	s.Update(s.Init()())
	if s.report.Suggestions != 2 || !strings.Contains(s.View().Content, "SUGG") ||
		len(s.steps) != 1 || !strings.Contains(s.steps[0].title, "administrator") {
		t.Fatal("startup should display, but not offer, both suggestions", s.View().Content)
	}

	screenLine(t, s, "/issues")
	if strings.Contains(s.View().Content, "SUGG") {
		t.Fatal("suggestions counted as issues")
	}

	screenLine(t, s, "/fix --suggestions extra")
	if !strings.Contains(s.status, "Usage:") || len(s.steps) != 0 {
		t.Fatal("invalid repair option triggered review")
	}

	screenLine(t, s, "/fix --suggestions")
	if len(s.steps) != 2 || !strings.Contains(s.steps[0].title, "request logging") || !strings.Contains(s.steps[0].title, "telemetry") {
		t.Fatal("opt-in did not include both suggestions")
	}

	screenLine(t, s, "")
	screenLine(t, s, "/fix")
	if len(s.steps) != 1 || !strings.Contains(s.steps[0].title, "administrator") {
		t.Fatal("one-shot option leaked into normal review")
	}

	screenLine(t, s, "/check")
	if s.report.Suggestions != 2 || len(s.steps) != 0 {
		t.Fatal("declining with Enter should not change settings or repeat prompts")
	}
}

func TestDoctorScreenAccess(t *testing.T) {
	cfg, path := doctorProfile(t)
	cfg.Runtime.Quiet = new(false)
	cfg.APIKeys = &apikey.Config{Vault: path + ".listener", UnlockFile: path + ".unlock"}
	if err := cfg.APIKeys.Init(nil); err != nil {
		t.Fatal(err)
	}

	cfg.Admin = &adminauth.Config{Mode: adminauth.Ephemeral, MaxPending: 23}
	// Keep the required model assignments but omit implicit routing defaults.
	cfg.Pools = slices.DeleteFunc(cfg.Pools, func(pool gateway.PoolConfig) bool { return len(pool.Members) == 0 })
	cfg.Classification.RetryPool = ""
	sparse, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(path, sparse, 0600); err != nil {
		t.Fatal(err)
	}

	contents := func() []byte {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}

		return data
	}

	options := workflow.Options{Profile: path}
	s := newDoctorScreen(doctorCommand(t, "--interactive", "--offline"), options)
	if !s.allowed {
		_, err := gateway.Load(path)
		t.Fatal("invalid fixture", err, s.report.Checks)
	}

	s.Update(tea.WindowSizeMsg{Width: 120, Height: 32})
	s.Update(s.Init()())
	before := contents()
	screenLine(t, s, "yes")
	for _, invalid := range []string{"alice!", "alice=unknown", "alice=chat,chat", "alice=chat; alice=health:read"} {
		screenLine(t, s, invalid)
		if !s.mapping || !strings.Contains(s.status, "Invalid mapping") {
			t.Fatal("invalid listener mapping accepted", invalid)
		}
	}

	const grants = "Alice=models:read; monitor=health:read"
	screenLine(t, s, grants)
	view := s.View().Content
	if !strings.Contains(view, "Alice=models:read") || !strings.Contains(view, "monitor=health:read") ||
		!strings.Contains(view, "unassigned keys lose access") {
		t.Fatal("missing deny-by-default preview", view)
	}

	screenLine(t, s, "")
	screenLine(t, s, "yes")
	if !strings.Contains(s.preview, diagnostics.AdminKeyPath(path)) {
		t.Fatal("did not show the admin key path")
	}

	screenLine(t, s, "/cancel")
	if !bytes.Equal(before, contents()) || recovery.Path(path+".admin", true) != "missing" {
		t.Fatal("declined enrollment wrote changes")
	}

	screenLine(t, s, "/fix --suggestions")
	screenLine(t, s, "yes")
	afterPrivacy := contents()
	screenLine(t, s, "yes")
	screenLine(t, s, grants)
	screenLine(t, s, "yes")
	afterGrants := contents()
	if s.cfg.ListenerAccess == nil || !s.allowed || !s.current() {
		t.Fatal("listener settings failed to apply", s.status)
	}

	screenLine(t, s, "yes")
	screenLine(t, s, "yes")
	if !s.allowed || !s.current() || s.cfg.Admin.Mode != adminauth.Vault || s.cfg.Admin.MaxPending != 23 {
		t.Fatal("administrator settings failed to apply", s.status)
	}

	if s.report.Suggestions != 0 || !*s.cfg.Runtime.Quiet || len(s.cfg.ListenerAccess.Users) != 2 ||
		!slices.Equal(s.cfg.ListenerAccess.Users["Alice"], []string{"models:read"}) ||
		!slices.Equal(s.cfg.ListenerAccess.Users["monitor"], []string{"health:read"}) {
		t.Fatal("unexpected changes to reviewed settings")
	}

	backups, err := filepath.Glob(path + ".*.bak")
	if err != nil || len(backups) != 3 {
		t.Fatal("expected one exact backup per approval", err)
	}

	for _, expected := range [][]byte{before, afterPrivacy, afterGrants} {
		if !slices.ContainsFunc(backups, func(name string) bool {
			data, err := os.ReadFile(name)
			return err == nil && bytes.Equal(expected, data)
		}) {
			t.Fatal("missing exact rollback copy")
		}
	}

	keyPath := diagnostics.AdminKeyPath(path)
	key, err := os.ReadFile(keyPath)
	if err != nil || len(key) == 0 || bytes.Contains(contents(), key) || strings.Contains(strings.Join(s.log, "\n"), string(bytes.TrimSpace(key))) {
		t.Fatal("missing or disclosed administrator key")
	}

	defer clear(key)
	s.Update(tea.WindowSizeMsg{Width: 200, Height: 24})
	screenLine(t, s, "/check")
	view = s.View().Content
	if !strings.Contains(view, `--admin-key-file "`+keyPath+`"`) || strings.Contains(view, string(bytes.TrimSpace(key))) {
		t.Fatal("the main screen must retain the admin key option, not the key")
	}

	report := doctorJSON(t, path, strings.NewReader(""), "--offline", "--admin-key-file", keyPath)
	wantFinding(t, report, "Administrator", "pass", "")
	wantFinding(t, report, "Listener permissions", "pass", "")
	wantFinding(t, report, "Workflows", "pass", "")
	screenLine(t, s, "/fix")
	if len(s.steps) != 0 {
		t.Fatal("offered to replace existing access settings")
	}
}

func TestDoctorListenerPicker(t *testing.T) {
	cfg, path := doctorProfile(t)
	cfg.APIKeys = &apikey.Config{Vault: path + ".listener", UnlockFile: path + ".unlock"}
	if err := cfg.APIKeys.Init(nil); err != nil {
		t.Fatal(err)
	}

	cfg.ListenerAccess = &gateway.ListenerAccess{
		Users:        map[string][]string{"alice": {"group:staff"}, "bob": {"role:monitor"}},
		Roles:        map[string][]string{"reader": {"models:read"}},
		Groups:       map[string][]string{"staff": {"role:reader"}},
		Profiles:     map[string]gateway.AccessProfile{"read": {Scopes: gateway.AccessRule{Allow: []string{"models:read"}}}},
		UserProfiles: map[string]string{"alice": "read"},
	}
	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}

	s := newDoctorScreen(doctorCommand(t, "--interactive", "--offline"), workflow.Options{Profile: path})
	s.Update(s.Init()())
	screenLine(t, s, "/access")
	s.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	screenLine(t, s, "")
	if s.picker == nil || s.picker.name != "alice" || !strings.Contains(s.View().Content, "[x] group:staff") {
		t.Fatal("existing listener grants not loaded")
	}

	s.Update(tea.KeyPressMsg{Code: ' ', Text: " "})
	screenLine(t, s, "")
	if !strings.Contains(s.preview, "SUPERUSER") || !strings.Contains(s.preview, "Effective permissions: models:read") ||
		strings.Contains(s.preview, "health:read") {
		t.Fatal("missing profile-restricted superuser review", s.preview)
	}

	screenLine(t, s, "")
	if !slices.Equal(s.cfg.ListenerAccess.Users["alice"], []string{"group:staff"}) {
		t.Fatal("default choice should not edit grants")
	}

	screenLine(t, s, "/access")
	screenLine(t, s, "alice")
	s.Update(tea.PasteMsg{Content: "super"})
	s.Update(tea.KeyPressMsg{Code: ' ', Text: " "})
	screenLine(t, s, "")
	screenLine(t, s, "yes")
	current, err := gateway.Load(path)
	if err != nil || !s.current() || !slices.Equal(current.ListenerAccess.Users["alice"], []string{"group:staff", "*"}) ||
		!slices.Equal(current.ListenerAccess.Users["bob"], []string{"role:monitor"}) || current.ListenerAccess.UserProfiles["alice"] != "read" {
		t.Fatal("picker did not preserve the policy", err)
	}
}

func TestDoctorInferenceLimitReview(t *testing.T) {
	cfg, path := doctorProfile(t)
	cfg.APIKeys = &apikey.Config{Vault: path + ".listener", UnlockFile: path + ".unlock"}
	if err := cfg.APIKeys.Init(nil); err != nil {
		t.Fatal(err)
	}

	existing := gateway.ListenerLimit{Requests: 9, Window: units.Duration(time.Minute)}
	cfg.ListenerAccess = &gateway.ListenerAccess{
		Users: map[string][]string{
			"alice": {"*"}, "indexer": {"group:staff"}, "monitor": {"health:read"},
			"limited": {"chat"}, "profiled": {"chat"}, "denied": {"role:chat"},
		},
		Groups: map[string][]string{"staff": {"embeddings"}},
		Limits: map[string]gateway.ListenerLimit{"limited": existing},
		Profiles: map[string]gateway.AccessProfile{
			"capped": {Limit: &existing}, "blocked": {Scopes: gateway.AccessRule{Deny: []string{"chat"}}},
		},
		UserProfiles: map[string]string{"profiled": "capped", "denied": "blocked"},
	}
	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}

	s := newDoctorScreen(doctorCommand(t, "--interactive", "--offline"), workflow.Options{Profile: path})
	s.Update(s.Init()())
	wantFinding(t, s.report, "Inference limits", "warn", "")
	start := func() {
		t.Helper()
		screenLine(t, s, "no") // Keep ephemeral administration.
		screenLine(t, s, "yes")
		if !s.limitPrompt || !strings.Contains(s.preview, "alice, indexer") {
			t.Fatal("missing inference limit input or affected users", s.preview)
		}
	}

	start()
	for _, invalid := range []string{"0/1m", "30/0s", "20/invalid", "2", "3.4/1h"} {
		screenLine(t, s, invalid)
		if !s.limitPrompt || !strings.Contains(s.status, "positive") {
			t.Fatal("invalid limit not rejected", invalid)
		}
	}

	screenLine(t, s, "25/30s")
	if !strings.Contains(s.preview, "25 requests per 30s") || !strings.Contains(s.preview, "Backup:") {
		t.Fatal("missing review of rates and backup", s.preview)
	}

	screenLine(t, s, "")
	if !s.current() || len(s.cfg.ListenerAccess.Limits) != 1 {
		t.Fatal("declining changed limits")
	}

	screenLine(t, s, "/fix")
	start()
	screenLine(t, s, "25/30s")
	screenLine(t, s, "yes")
	wantFinding(t, s.report, "Inference limits", "pass", "")
	current, err := gateway.Load(path)
	if err != nil {
		t.Fatal(err)
	}

	limits := current.ListenerAccess.Limits
	want := gateway.ListenerLimit{Requests: 25, Window: units.Duration(30 * time.Second)}
	if len(limits) != 3 || limits["alice"] != want || limits["indexer"] != want || limits["limited"] != existing ||
		*current.ListenerAccess.Profiles["capped"].Limit != existing {
		t.Fatal("batch limit affected the wrong users")
	}
}

func TestDoctorScreenHealthKey(t *testing.T) {
	var probes atomic.Int32
	var missing atomic.Bool
	listener := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/v1/models":
			if req.Header.Get("Authorization") != "" {
				t.Error("sent a health key to the model endpoint")
			}

			w.WriteHeader(http.StatusUnauthorized)
		case "/livez", "/readyz":
			probes.Add(1)
			if req.Header.Get("Authorization") != "Bearer "+doctorCanary {
				w.WriteHeader(http.StatusForbidden)
			} else if missing.Load() {
				w.WriteHeader(http.StatusNotFound)
			}
		default:
			t.Error("unexpected gateway request", req.URL.Path)
		}
	}))
	defer listener.Close()
	cfg, path := doctorProfile(t)
	cfg.Listen = listener.Listener.Addr().String()
	cfg.APIKeys = &apikey.Config{Vault: path + ".listener", UnlockFile: path + ".unlock"}
	cfg.ListenerAccess = &gateway.ListenerAccess{Users: map[string][]string{"monitor": {"health:read"}}}
	if err := cfg.APIKeys.Init(nil); err != nil {
		t.Fatal(err)
	}

	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}

	s := newDoctorScreen(doctorCommand(t, "--interactive"), workflow.Options{Profile: path})
	s.Update(s.Init()())
	wantFinding(t, s.report, "Gateway", "warn", "401")
	start := func() {
		t.Helper()
		screenLine(t, s, "no") // No administrator change.
		screenLine(t, s, "yes")
		if !s.healthPrompt {
			t.Fatal("missing session-only health prompt")
		}
	}

	start()
	screenLine(t, s, "")
	screenLine(t, s, "/fix")
	start()
	screenLine(t, s, "/cancel")
	if probes.Load() != 0 || s.healthKey != nil {
		t.Fatal("empty or canceled key used")
	}

	screenLine(t, s, "/fix")
	start()
	screenLine(t, s, "incorrect")
	wantFinding(t, s.report, "Gateway", "fail", "rejected")
	if s.healthKey != nil || probes.Load() != 1 {
		t.Fatal("rejected key retained or reused")
	}

	screenLine(t, s, "/fix")
	start()
	s.Update(tea.PasteMsg{Content: doctorCanary})
	if view := s.View().Content; strings.Contains(view, doctorCanary) || !strings.Contains(view, "***") {
		t.Fatal("health key entry not masked")
	}

	screenLine(t, s, "")
	wantFinding(t, s.report, "Gateway /livez", "pass", "")
	wantFinding(t, s.report, "Gateway /readyz", "pass", "")
	screenLine(t, s, "/check")
	if probes.Load() != 5 || s.report.retryHealth || len(s.steps) != 0 {
		t.Fatal("session did not reuse the accepted health key")
	}

	screenLine(t, s, "/chat")
	if !s.login || s.chat.token != nil || strings.Contains(strings.Join(s.log, ""), doctorCanary) ||
		strings.Contains(s.View().Content, doctorCanary) || !s.current() {
		t.Fatal("health key leaked into chat, local profile or history")
	}

	screenLine(t, s, "/back")
	missing.Store(true)
	screenLine(t, s, "/check")
	wantFinding(t, s.report, "Gateway", "warn", "does not expose")
	if len(s.steps) != 1 || !strings.Contains(s.steps[0].title, "Restart") || !strings.Contains(s.steps[0].title, cfg.Listen) {
		t.Fatal("missing restart guidance")
	}

	screenLine(t, s, "/fix")
	if len(s.steps) != 2 || s.report.retryHealth {
		t.Fatal("missing health route prompted for a different credential")
	}

	screenLine(t, s, "no")
	screenLine(t, s, "yes")
	if len(s.steps) != 1 || !strings.Contains(s.View().Content, "404") || probes.Load() != 7 {
		t.Fatal("retry did not show the persistent 404 and offer another attempt", s.status)
	}

	screenLine(t, s, "no")
	screenLine(t, s, "/check")
	if len(s.steps) != 0 || probes.Load() != 8 {
		t.Fatal("an ordinary check reopened the skipped retry")
	}

	screenLine(t, s, "/fix")
	screenLine(t, s, "no")
	missing.Store(false)
	screenLine(t, s, "yes")
	wantFinding(t, s.report, "Gateway /readyz", "pass", "")
	if !s.current() || s.healthPrompt || s.report.missingHealth != "" || !strings.Contains(s.status, "200") {
		t.Fatal("retry unexpectedly changed the profile or requested a new key")
	}
}

func TestDoctorServiceReview(t *testing.T) {
	cfg, path := doctorStoppedProfile(t)
	s := newDoctorScreen(doctorCommand(t, "--interactive"), workflow.Options{Profile: path})
	s.Update(s.Init()())
	screenLine(t, s, "no")
	calls := 0
	s.manageService = func(ctx context.Context, profile string, restart bool) error {
		calls++
		if profile != path || restart {
			t.Fatal("unexpected service target")
		}

		return errors.New("service registration does not match")
	}

	screenLine(t, s, "/service")
	screenLine(t, s, "no")
	if calls != 0 || !s.canControl("service") || !s.canControl("temporary") {
		t.Fatal("declined service start did not leave the session-only option available")
	}

	screenLine(t, s, "/service")
	screenLine(t, s, "yes")
	if calls != 1 || !strings.Contains(s.status, "registration") || !s.canControl("serve") {
		t.Fatal("missing manual fallback for an unverified service")
	}

	screenLine(t, s, "/serve")
	screenLine(t, s, "yes")
	s.Update(tea.PasteMsg{Content: doctorCanary})
	if view := s.View().Content; !s.controlCode || strings.Contains(view, doctorCanary) || !strings.Contains(view, "***") {
		t.Fatal("serve code was not masked")
	}

	s.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	listener := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/livez" && req.URL.Path != "/readyz" {
			t.Error("unexpected non-health request")
		}
	}))
	defer listener.Close()
	cfg.Listen = listener.Listener.Addr().String()
	cfg.ListenerAccess.Users["monitor"] = []string{"health:read"}
	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}

	s = newDoctorScreen(doctorCommand(t, "--interactive"), workflow.Options{Profile: path})
	s.autoHealth, s.report.missingHealth = "monitor", "/livez"
	s.restartGuide(false)
	s.manageService = func(ctx context.Context, profile string, restart bool) error {
		calls++
		if profile != path || !restart {
			t.Fatal("expected a restart of the selected profile")
		}

		return nil
	}

	screenLine(t, s, "/service")
	_, run := s.Update(tea.PasteMsg{Content: "yes"})
	if run != nil || calls != 1 {
		t.Fatal("service restarted without confirmation")
	}

	_, run = s.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	_, recheck := s.Update(run())
	s.Update(recheck())
	if calls != 2 || !strings.Contains(s.status, "200") {
		t.Fatal("approved service restart did not recheck the listener", s.status)
	}

	s.offline = true
	s.guideActivation()
	if s.canControl("service") || s.canControl("serve") {
		t.Fatal("offline mode exposed a gateway control")
	}

	cfg.Listen = "0.0.0.0:8080"
	if err := new(temporaryGateway).start(t.Context(), path, cfg, false, false); err == nil || !strings.Contains(err.Error(), "loopback") {
		t.Fatal("temporary activation accepted a public listener")
	}
}

func TestDoctorTerminalTemporaryGateway(t *testing.T) {
	cfg, path := doctorStoppedProfile(t)
	cfg.ListenerAccess.Users["monitor"] = []string{"health:read"}
	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cmd := doctorCommand(t, "--interactive")
	cmd.SetContext(ctx)
	s := newDoctorScreen(cmd, workflow.Options{Profile: path})
	defer s.temporary.stop()
	s.Update(s.Init()())
	if !strings.Contains(s.View().Content, "/temporary") {
		t.Fatal("session start was not offered alongside the initial review")
	}

	screenLine(t, s, "/temporary")
	screenLine(t, s, "no")
	if s.temporary.running() || !s.canStartTemporary() {
		t.Fatal("declined temporary start did not leave the option available")
	}

	screenLine(t, s, "/temporary")
	for run := s.submitLine("", "yes"); run != nil; {
		_, run = s.Update(run())
	}

	if !s.temporary.running() || !s.healthPrompt || s.temporary.address != cfg.Listen {
		t.Fatal("temporary start did not use the configured port", s.status)
	}

	screenLine(t, s, "/generate")
	wantFinding(t, s.report, "Gateway /readyz", "pass", "200")
	if len(s.steps) != 1 || !strings.Contains(s.steps[0].title, "administrator") {
		t.Fatal("temporary start discarded an unrelated repair")
	}

	cancel()
	select {
	case <-s.temporary.done:
	case <-time.After(5 * time.Second):
		t.Fatal("temporary gateway outlived doctor")
	}
}

func TestDoctorGenerateHealth(t *testing.T) {
	cfg, path := doctorProfile(t)
	cfg.APIKeys = &apikey.Config{Vault: path + ".keys", UnlockFile: path + ".unlock"}
	if err := cfg.APIKeys.Init(nil); err != nil {
		t.Fatal(err)
	}

	store, err := cfg.APIKeys.Open(nil)
	if err != nil {
		t.Fatal(err)
	}

	cfg.ListenerAccess = &gateway.ListenerAccess{Users: map[string][]string{"probe": {"health:read"}}}
	server := httptest.NewUnstartedServer(nil)
	cfg.Listen = server.Listener.Addr().String()
	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}

	handler, err := gateway.NewWithOptions(cfg, gateway.Options{Keys: store})
	if err != nil {
		t.Fatal(err)
	}

	defer handler.Close()
	server.Config.Handler = handler
	server.Start()
	defer server.Close()
	s := newDoctorScreen(doctorCommand(t, "--interactive"), workflow.Options{Profile: path})
	s.Update(s.Init()())
	screenLine(t, s, "no")
	screenLine(t, s, "yes")
	if !strings.Contains(s.View().Content, "/generate") {
		t.Fatal("missing generation shortcut")
	}

	_, run := s.Update(tea.KeyPressMsg{Code: tea.KeyF2})
	if run == nil {
		t.Fatal("F2 did not start health checks")
	}

	s.Update(run())
	wantFinding(t, s.report, "Gateway /livez", "pass", "200")
	wantFinding(t, s.report, "Gateway /readyz", "pass", "200")
	if entries, err := store.List(); err != nil || len(entries) != 0 || s.healthKey != nil || s.autoHealth != "probe" {
		t.Fatal("expected only the dedicated username to persist", err)
	}

	screenLine(t, s, "/chat")
	if !s.login || s.chat.token != nil {
		t.Fatal("generated key used for chat")
	}
}

func TestDoctorFullScreen(t *testing.T) {
	const variable = "LLMGW_DOCTOR_SYNTHETIC"
	t.Setenv(variable, "")
	cfg, path := doctorProfile(t)
	for i := range cfg.Models {
		cfg.Models[i].KeyEnv = variable
	}

	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}

	s := newDoctorScreen(doctorCommand(t, "--offline", "--interactive"), workflow.Options{Profile: path})
	s.Update(tea.WindowSizeMsg{Width: 85, Height: 20})
	s.Update(s.Init()())
	if view := s.View(); !view.AltScreen || strings.Count(view.Content, "\n") != 19 || !strings.Contains(view.Content, ".env") {
		t.Fatal("expected full screen with a pinned review prompt", view.Content)
	}

	wantFinding(t, s.report, "Provider credentials", "warn", variable+" missing for local, classifier")
	screenLine(t, s, "yes")
	if !slices.Equal(s.keys, []string{variable}) {
		t.Fatal("shared variable prompted more than once", s.keys)
	}

	s.Update(tea.PasteMsg{Content: doctorCanary})
	if strings.Contains(s.View().Content, doctorCanary) || !strings.Contains(s.View().Content, "***") {
		t.Fatal("secret was not masked")
	}

	s.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	file := filepath.Join(filepath.Dir(path), ".env")
	if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("wrote before confirmation")
	}

	screenLine(t, s, "yes")
	if !s.cfg.HasProviderKey(variable) || os.Getenv(variable) != "" || strings.Contains(s.View().Content, doctorCanary) {
		t.Fatal("secret not scoped to session")
	}

	screenLine(t, s, "no") // Leave administration unchanged and finish the review.
	for _, check := range s.report.Checks {
		if check.Check == "Provider credentials" || strings.HasPrefix(check.Check, "Backend ") {
			t.Fatal("stale or duplicate credential warnings", check)
		}
	}

	without := doctorJSON(t, path, strings.NewReader(""), "--offline")
	with := doctorJSON(t, path, strings.NewReader(""), "--offline", "--env-file", file)
	if without.Warnings != with.Warnings+1 {
		t.Fatal("expected exactly one additional warning without --env-file")
	}

	screenLine(t, s, "/chat")
	if s.talking {
		t.Fatal("offline mode enabled chat")
	}

	for _, text := range []string{"/issues", "/log", "/help", "/check", "/all"} {
		screenLine(t, s, text)
		if !s.View().AltScreen || strings.Contains(s.View().Content, doctorCanary) {
			t.Fatal("unexpected exit or credential in console history")
		}
	}

	for _, key := range []tea.KeyPressMsg{{Code: tea.KeyEsc}, {Code: 'c', Mod: tea.ModCtrl}, {Code: 'd', Mod: tea.ModCtrl}} {
		if _, action := s.Update(key); action != nil {
			t.Fatal("cancel must not exit")
		}
	}

	for _, text := range []string{"/exit", "/quit", "/q"} {
		s.Update(tea.PasteMsg{Content: text})
		_, action := s.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
		if _, ok := action().(tea.QuitMsg); !ok {
			t.Fatal("exit alias did not close the console")
		}
	}
}

func TestDoctorScreenChat(t *testing.T) {
	var turns atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/v1/models" && req.Method == http.MethodGet {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		turns.Add(1)
		body, _ := io.ReadAll(req.Body)
		if req.URL.Path != "/v1/chat/completions" || req.Method != http.MethodPost ||
			req.Header.Get("Authorization") != "Bearer "+doctorCanary ||
			!bytes.Contains(body, []byte("hello gateway")) || bytes.Contains(body, []byte(doctorCanary)) ||
			bytes.Contains(body, []byte("profile.yaml")) || bytes.Contains(body, []byte("local input")) {
			t.Error("unexpected chat request or leaked diagnostics")
		}

		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"synthetic reply\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer server.Close()
	cfg, path := doctorProfile(t)
	cfg.Listen = server.Listener.Addr().String()
	cfg.APIKeys = &apikey.Config{Vault: path + ".keys", UnlockFile: path + ".unlock"}
	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}

	s := newDoctorScreen(doctorCommand(t, "--interactive"), workflow.Options{Profile: path})
	s.Update(s.Init()())
	screenLine(t, s, "local input")
	screenLine(t, s, "/chat")
	screenLine(t, s, doctorCanary)
	screenLine(t, s, "/help")
	if !s.talking || s.page != "Help" || turns.Load() != 0 {
		t.Fatal("help left chat or contacted the model")
	}

	screenLine(t, s, "/notes local input")
	if turns.Load() != 0 {
		t.Fatal("private recall routed outside a temporary gateway")
	}

	screenLine(t, s, "hello gateway")
	if !strings.Contains(s.View().Content, "synthetic reply") || strings.Contains(s.View().Content, doctorCanary) {
		t.Fatal("chat did not isolate credentials from conversation")
	}

	screenLine(t, s, "/back")
	screenLine(t, s, "local input")
	if turns.Load() != 1 || s.talking {
		t.Fatal("model contacted outside chat")
	}
}

func TestDoctorConsoleLifetime(t *testing.T) {
	cfg, path := doctorProfile(t)
	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	screen := newDoctorScreen(doctorCommand(t, "--offline", "--interactive"), workflow.Options{Profile: path})
	ready := make(chan struct{}, 1)
	var out bytes.Buffer
	program := tea.NewProgram(screen, tea.WithContext(ctx), tea.WithInput(nil), tea.WithOutput(&out),
		tea.WithoutSignalHandler(), tea.WithWindowSize(90, 24), tea.WithFilter(func(_ tea.Model, msg tea.Msg) tea.Msg {
			if _, ok := msg.(doctorReport); ok {
				ready <- struct{}{}
			}

			return msg
		}))
	done := make(chan error, 1)
	go func() {
		_, err := program.Run()
		done <- err
	}()

	for _, command := range []string{"/check", "/q"} {
		select {
		case <-ready:
			program.Send(tea.PasteMsg{Content: command})
			program.Send(tea.KeyPressMsg{Code: tea.KeyEnter})
		case err := <-done:
			t.Fatalf("console closed before %s: %v", command, err)
		case <-ctx.Done():
			t.Fatal("doctor never completed")
		}
	}

	if err := <-done; err != nil || len(screen.report.Checks) == 0 || out.Len() == 0 {
		t.Fatalf("expected an interactive report and clean exit: %v", err)
	}
}

type doctorAnswer func([]byte) (int, error)

func (answer doctorAnswer) Read(dst []byte) (int, error) {
	return answer(dst)
}

func TestDoctorRepairConcurrentEdit(t *testing.T) {
	for _, test := range []struct {
		name, reason string
		beforePlan   bool
	}{
		{"after preview", "stale", false},
		{"after admin authorization", "changed after authorization", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg, path := doctorProfile(t)
			cfg.Telemetry = &telemetry.Policy{OTLP: "https://collector.invalid"}
			if test.beforePlan {
				cfg.Runtime.WorkflowDirectory = path + ".absent"
			}

			if err := cfg.Save(path); err != nil {
				t.Fatal(err)
			}

			// Swap in a different valid profile while the operator reviews the first prompt.
			answer := doctorAnswer(func(dst []byte) (int, error) {
				cfg.Runtime.WorkflowDirectory = path + ".replacement"
				if err := cfg.Save(path); err != nil {
					t.Fatal(err)
				}

				if test.beforePlan {
					return copy(dst, "no\nyes\n"), io.EOF
				}

				return copy(dst, "yes\n"), io.EOF
			})
			report := doctorJSON(t, path, answer, "--offline", "--fix", "--suggestions")
			wantFinding(t, report, "Repair", "fail", test.reason)
			wantFinding(t, report, "Profile", "fail", "changed during review")
			current, err := gateway.Load(path)
			if err != nil || current.Telemetry == nil || current.Runtime.WorkflowDirectory != cfg.Runtime.WorkflowDirectory {
				t.Fatal("repair overwrote concurrent changes")
			}

			if backups, err := filepath.Glob(path + ".*.bak"); err != nil || len(backups) != 0 {
				t.Fatal("stale approval reached backup creation")
			}
		})
	}

	cfg, path := doctorProfile(t)
	var report doctorReport
	if err := report.repair(doctorCommand(t, "--fix", "--suggestions"), path, cfg); err == nil || len(report.Checks) != 0 {
		t.Fatal("repair reported success for a missing profile")
	}
}
