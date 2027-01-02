package cmd

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/heucuva/llmgw/internal/accounting"
	"github.com/heucuva/llmgw/internal/adminauth"
	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/codec"
	"github.com/heucuva/llmgw/internal/console"
	"github.com/heucuva/llmgw/internal/documents"
	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/heucuva/llmgw/internal/npu"
	"github.com/heucuva/llmgw/internal/telemetry"
	"github.com/heucuva/llmgw/internal/units"
	"github.com/heucuva/llmgw/internal/workflow"
)

func TestDiagnosticsCheck(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "private-profile.json")
	config := gateway.DefaultConfig()
	save := func() {
		t.Helper()
		if err := config.Save(path); err != nil {
			t.Fatal(err)
		}
	}
	run := func(success bool, flags ...string) policyReport {
		t.Helper()
		root := newRoot()
		root.SetArgs(append([]string{"diagnostics", "check", path}, flags...))
		var output, diagnostics strings.Builder
		root.SetOut(&output)
		root.SetErr(&diagnostics)
		err := root.ExecuteContext(t.Context())
		if (err == nil) != success || err != nil && strings.Contains(err.Error(), "private-") || diagnostics.Len() != 0 {
			t.Fatal("unexpected diagnostic result or identifying error")
		}

		var report policyReport
		if json.Unmarshal([]byte(output.String()), &report) != nil || strings.Contains(output.String(), "private-") ||
			strings.Contains(output.String(), "789123") || strings.Contains(output.String(), filepath.Base(dir)) {
			t.Fatal("expected redacted policy JSON")
		}

		if report.Passed+report.Errors+report.Warnings+report.Skipped != len(report.Checks) {
			t.Fatal("policy totals do not match findings")
		}

		return report
	}
	if report := run(false); report.Checks["profile"] != "missing" || report.Errors != 1 {
		t.Fatal("missing profile not reported")
	}

	save()
	defaults := run(true)
	if defaults.Warnings != 2 || defaults.Skipped != 2 || defaults.Checks["listener_authentication"] != "warning" ||
		defaults.Checks["persistent_admin"] != "warning" || !reflect.DeepEqual(defaults, run(false, "--strict")) {
		t.Fatalf("unexpected default policy report: %+v", defaults)
	}

	config.APIKeys = &apikey.Config{Vault: filepath.Join(dir, "private-keys")}
	config.Admin = &adminauth.Config{Mode: adminauth.RSA, PublicKey: filepath.Join(dir, "private-admin")}
	save()
	if report := run(true); report.Warnings != 1 || report.Checks["listener_scopes"] != "warning" {
		t.Fatal("expected unscoped key warning")
	}

	config.ListenerAccess = &gateway.ListenerAccess{Users: map[string][]string{"private-monitor": {"health:read"}}}
	save()
	if report := run(true, "--strict"); report.Skipped != 1 || report.Checks["inference_limits"] != "not_applicable" {
		t.Fatal("health-only access should not require inference limits")
	}

	access := config.ListenerAccess
	access.Users["private-user"] = []string{"chat", "embeddings"}
	access.Users["private-indexer"] = []string{"embeddings"}
	access.Limits = map[string]gateway.ListenerLimit{"private-user": {Requests: 789123, Window: units.Duration(time.Minute)}}
	save()
	if report := run(false, "--strict"); report.Warnings != 1 || report.Checks["inference_limits"] != "warning" {
		t.Fatal("missing embedding user limit not reported")
	}

	access.Limits["private-indexer"] = access.Limits["private-user"]
	path = filepath.Join(dir, "private-profile.yaml")
	save()
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	if report := run(true, "--strict"); report.Passed != 5 {
		t.Fatalf("unexpected strict policy report: %+v", report)
	}

	if after, err := os.ReadFile(path); err != nil || !slices.Equal(before, after) {
		t.Fatal("diagnostic check modified profile")
	}

	if files, err := os.ReadDir(dir); err != nil || len(files) != 2 {
		t.Fatal("diagnostic check created files")
	}

	if report := run(false, "--profile-bytes", "1"); report.Checks["profile"] != "unavailable" || len(report.Checks) != 1 {
		t.Fatal("expected bounded profile read")
	}

	if err := os.WriteFile(path, []byte("listen: private-invalid\n"), 0600); err != nil {
		t.Fatal(err)
	}

	if report := run(false); report.Checks["profile"] != "invalid" || len(report.Checks) != 1 {
		t.Fatal("invalid profile had policy findings")
	}
}

func TestRecoveryInventory(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "private-profile.yaml")
	config := gateway.DefaultConfig()
	config.APIKeys = &apikey.Config{Vault: filepath.Join(dir, "private-listener"), UnlockFile: filepath.Join(dir, "private-unlock")}
	config.ProviderVault = &apikey.Config{Vault: filepath.Join(dir, "private-provider")}
	config.AssistantVault = &apikey.Config{Vault: filepath.Join(dir, "private-assistant")}
	config.ListenerAccess = &gateway.ListenerAccess{Users: map[string][]string{"private-user": {"sessions:read"}}}
	config.Sessions = &gateway.SessionPolicy{IdleTTL: units.Duration(time.Hour), QuotaBytes: 4096}
	config.Admin = &adminauth.Config{Mode: adminauth.Vault, Vault: &apikey.Config{Vault: filepath.Join(dir, "private-admin")}}
	if err := config.Save(path); err != nil {
		t.Fatal(err)
	}

	run := func(success bool, args ...string) recoveryInventory {
		t.Helper()
		root := newRoot()
		var output, diagnostics strings.Builder
		root.SetArgs(append([]string{"recovery", "inventory"}, args...))
		root.SetOut(&output)
		root.SetErr(&diagnostics)
		root.SetIn(strings.NewReader(""))
		err := root.ExecuteContext(t.Context())
		if (err == nil) != success {
			t.Fatalf("unexpected inventory exit: %v", err)
		}

		combined := output.String() + diagnostics.String()
		if err != nil {
			combined += err.Error()
		}

		if strings.Contains(combined, "private-") || strings.Contains(combined, filepath.Base(dir)) {
			t.Fatal("inventory leaked profile or path data")
		}

		var report recoveryInventory
		if json.Unmarshal([]byte(output.String()), &report) != nil {
			t.Fatal("expected a JSON inventory")
		}

		return report
	}
	missing := run(false, path)
	if missing.Gaps != 7 || missing.Present != 1 || missing.External != 3 || missing.Components["listener_owners"] != "missing" || missing.Components["assistant_state"] != "missing" {
		t.Fatalf("unexpected missing inventory: %+v", missing)
	}

	for _, file := range []string{
		config.APIKeys.Vault, config.APIKeys.OwnerPath(), config.APIKeys.UnlockFile, config.ProviderVault.Vault,
		config.AssistantVault.Vault, config.AssistantVault.AssistantStatePath(), config.Admin.Vault.Vault,
	} {
		if err := os.WriteFile(file, []byte("private-not-a-vault"), 0600); err != nil {
			t.Fatal(err)
		}
	}

	report := run(true, path)
	if report.Gaps != 0 || report.Present != 8 || report.External != 3 || report.Components["provider_passphrase"] != "external" {
		t.Fatalf("unexpected presence inventory: %+v", report)
	}

	if files, err := os.ReadDir(dir); err != nil || len(files) != 8 {
		t.Fatal("inventory created unexpected files")
	}

	if report := run(false, path, "--profile-bytes", "1"); report.Gaps != 1 || len(report.Components) != 1 {
		t.Fatal("oversized profile was inspected")
	}

	if report := run(false, filepath.Join(dir, "private-absent.yaml")); report.Components["profile"] != "missing" {
		t.Fatal("missing profile was not reported")
	}

	if report := run(false, dir); report.Components["profile"] != "unavailable" {
		t.Fatal("directory accepted as a profile")
	}

	if err := os.WriteFile(path, []byte(`listen: private-invalid-address`), 0600); err != nil {
		t.Fatal(err)
	}

	if report := run(false, path); report.Components["profile"] != "invalid" || len(report.Components) != 1 {
		t.Fatal("invalid profile dependencies were reported")
	}

	config.Sessions = nil
	config.Admin = &adminauth.Config{
		Mode: adminauth.RSA, PublicKey: filepath.Join(dir, "private-key.pem"),
		PasskeysFile: filepath.Join(dir, "private-passkeys.json"), ConsoleSettingsFile: filepath.Join(dir, "private-ui.json"),
		OIDC: &adminauth.Provider{
			Issuer: "https://private-issuer.invalid", ClientID: "private-client", Subjects: []string{"private-subject"}, SecretEnv: "private-env",
		},
	}
	path = filepath.Join(dir, "private-profile.json")
	if err := config.Save(path); err != nil {
		t.Fatal(err)
	}

	report = run(false, path)
	if report.Gaps != 3 || report.External != 4 || report.Components["admin_private_key"] != "external" ||
		report.Components["admin_oidc"] != "external" || report.Components["assistant_state"] != "present" {
		t.Fatalf("unexpected admin or disabled session inventory: %+v", report)
	}

	for _, args := range [][]string{
		nil, {path, path}, {path, "--config", path}, {path, "--admin-key-file", path}, {path, "--admin-browser"},
		{path, "--admin-passphrase"}, {path, "--assistant-passphrase"}, {path, "--provider-passphrase"}, {path, "--profile-bytes", "private-value"},
	} {
		root := newRoot()
		var output strings.Builder
		root.SetArgs(append([]string{"recovery", "inventory"}, args...))
		root.SetOut(&output)
		root.SetErr(&output)
		if err := root.ExecuteContext(t.Context()); err == nil || strings.Contains(err.Error(), "private-") || output.Len() != 0 {
			t.Fatal("invalid or identifying inventory invocation")
		}
	}
}

func runRecovery(t *testing.T, success bool, args ...string) coreReport {
	t.Helper()
	root := newRoot()
	var output, diagnostics strings.Builder
	root.SetIn(strings.NewReader(""))
	root.SetOut(&output)
	root.SetErr(&diagnostics)
	root.SetArgs(append([]string{"recovery"}, args...))
	err := root.ExecuteContext(t.Context())
	if (err == nil) != success || diagnostics.Len() != 0 || err != nil && output.Len() != 0 {
		t.Fatalf("unexpected recovery %s result: %v", args[0], err)
	}

	if strings.Contains(output.String(), "private-") || err != nil && strings.Contains(err.Error(), "private-") {
		t.Fatal("recovery leaked private values")
	}

	var report coreReport
	if success && json.Unmarshal([]byte(output.String()), &report) != nil {
		t.Fatal("missing recovery report")
	}

	return report
}

func TestServiceRecipe(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	for _, args := range [][]string{
		{"--config", path, "setup", "--non-interactive", "--listen", "127.0.0.1:18280"},
		{"service", "check", path},
	} {
		root := newRoot()
		root.SetArgs(args)
		root.SetIn(strings.NewReader(""))
		root.SetOut(io.Discard)
		if err := root.ExecuteContext(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Fatal("unexpected setup dependencies", entries, err)
	}
}

func TestInertMigrationCLI(t *testing.T) {
	dir := t.TempDir()
	source, target := filepath.Join(dir, "source.json"), filepath.Join(dir, "stage.enc")
	pass := filepath.Join(dir, "archive.pass")
	secret := []byte("private offline fixture phrase")
	if err := os.WriteFile(pass, secret, 0600); err != nil {
		t.Fatal(err)
	}
	profile := filepath.Join(dir, "profile.yaml")
	cfg := gateway.DefaultConfig()
	if err := cfg.Save(profile); err != nil {
		t.Fatal(err)
	}
	run := func(success bool, args ...string) string {
		t.Helper()
		root := newRoot()
		var output strings.Builder
		root.SetOut(&output)
		root.SetArgs(append([]string{"migrate", "openclaw", source, target, "--against", profile, "--passphrase-file", pass}, args...))
		err := root.ExecuteContext(t.Context())
		if (err == nil) != success || strings.Contains(output.String(), "private") {
			t.Fatal("unexpected migration result", err)
		}
		if !success {
			return ""
		}
		var report struct {
			Revision               string
			Conflicts, Unsupported int
		}
		if json.Unmarshal([]byte(output.String()), &report) != nil || report.Revision == "" || report.Conflicts != 1 || report.Unsupported < 1 {
			t.Fatal("missing migration findings")
		}
		return report.Revision
	}
	data := []byte(`{"agents":{"list":[{"id":"` + cfg.Models[0].Name + `"}]},"apiKey":"private-secret","messages":[{"role":"user","content":"private-text"}]}`)
	if err := os.WriteFile(source, data, 0600); err != nil {
		t.Fatal(err)
	}
	revision := run(true)
	if err := os.WriteFile(source, append(data, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	run(false, "--apply", revision)
	run(true, "--apply", run(true))
	sealed, err := os.ReadFile(target)
	if err != nil || bytes.Contains(sealed, []byte("private")) {
		t.Fatal("missing or unprotected migration stage")
	}
	plain, err := apikey.OpenRecovery(sealed, secret)
	if err != nil || !bytes.Contains(plain, []byte("private-text")) || bytes.Contains(plain, []byte("private-secret")) {
		t.Fatal("incorrect migration stage", err)
	}
}

func TestRecoveryCoreRoundTrip(t *testing.T) {
	source := t.TempDir()
	dir := t.TempDir()
	profile := filepath.Join(source, "private-profile.yaml")
	archive := filepath.Join(dir, "private-backup.enc")
	target := filepath.Join(dir, "private-restored")
	secret := filepath.Join(dir, "private-secret")
	if err := os.WriteFile(secret, []byte("private-archive-phrase\r\n"), 0600); err != nil {
		t.Fatal(err)
	}

	vault := func(name string) *apikey.Config {
		return &apikey.Config{Vault: filepath.Join(source, name), UnlockFile: filepath.Join(source, name+".key")}
	}
	config := gateway.DefaultConfig()
	config.APIKeys, config.AssistantVault, config.ProviderVault = vault("keys"), vault("data"), vault("provider")
	config.Sessions = &gateway.SessionPolicy{IdleTTL: units.Duration(time.Hour), QuotaBytes: 4096}
	config.ListenerAccess = &gateway.ListenerAccess{Users: map[string][]string{"private-user": {"sessions:read", "sessions:write"}}}
	for _, err := range []error{config.APIKeys.Init(nil), config.AssistantVault.InitAssistant(nil), config.ProviderVault.InitProviders(nil), config.Save(profile)} {
		if err != nil {
			t.Fatal(err)
		}
	}

	listener, err := config.APIKeys.Open(nil)
	if err != nil {
		t.Fatal(err)
	}

	key, err := listener.IssueFor("private-user", "client", 0, false)
	if err != nil {
		t.Fatal(err)
	}

	defer clear(key)
	assistant, err := config.AssistantVault.OpenAssistant(nil)
	if err != nil || config.Sessions.Initialize(assistant) != nil {
		t.Fatal("cannot initialize assistant")
	}

	backup := []string{"backup", profile, archive, "--passphrase-file", secret}
	runRecovery(t, false, backup...) // Owner records do not exist yet.
	session := func(cfg gateway.Config, keys *apikey.Store, store *apikey.AssistantStore, method string) *gateway.Handler {
		t.Helper()
		providers, err := cfg.ProviderVault.OpenProviders(nil)
		if err != nil || cfg.BindProviderStore(providers) != nil {
			t.Fatal("cannot open the provider vault for this instance")
		}

		handler, err := gateway.NewWithOptions(cfg, gateway.Options{Keys: keys, Assistant: store})
		if err != nil {
			t.Fatal(err)
		}

		var body io.Reader
		if method == http.MethodPost {
			body = strings.NewReader(`{"title":"private-conversation"}`)
		}

		request := httptest.NewRequestWithContext(t.Context(), method, "/v1/sessions", body)
		request.Header.Set("Authorization", "Bearer "+string(key))
		out := httptest.NewRecorder()
		handler.ServeHTTP(out, request)
		if method == http.MethodPost && out.Code != http.StatusCreated ||
			method == http.MethodGet && (out.Code != http.StatusOK || !strings.Contains(out.Body.String(), "private-conversation")) {
			handler.Close()
			t.Fatalf("session %s failed: %d", method, out.Code)
		}

		return handler
	}
	handler := session(config, listener, assistant, http.MethodPost)
	runRecovery(t, false, backup...) // A live session store holds the lock.
	handler.Close()
	report := runRecovery(t, true, backup...)
	t.Run("locked instance", func(t *testing.T) {
		root := t.TempDir()
		if err := os.WriteFile(filepath.Join(root, "result.txt"), []byte("private-result"), 0600); err != nil {
			t.Fatal(err)
		}
		object, destination := archive+".instance", target+"-instance"
		instance := config
		instance.Telemetry = &telemetry.Policy{Prometheus: "127.0.0.1:9109"}
		instance.Operations = &accounting.Policy{Vault: *vault("operations"), Days: 32, Reserve: 7}
		if err := instance.Operations.Init("USD"); err != nil {
			t.Fatal(err)
		}
		ledger, err := instance.Operations.Open("USD")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ledger.Reserve(time.Now(), "run", "private-user", "worker", "model"); err != nil {
			t.Fatal(err)
		}
		instanceFile := filepath.Join(source, "instance.json")
		if err := instance.Save(instanceFile); err != nil {
			t.Fatal(err)
		}
		runRecovery(t, true, "backup", instanceFile, object, "--instance", "--artifact", root, "--passphrase-file", secret)
		restore := []string{"restore", object, destination, "--passphrase-file", secret}
		preview := runRecovery(t, true, restore...)
		if !preview.Locked || preview.Resources != 1 {
			t.Fatal("missing locked snapshot")
		}
		runRecovery(t, true, append(restore, "--apply", preview.Revision)...)
		path := filepath.Join(destination, "config.json")
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatal("published before independent unlock")
		}
		review := runRecovery(t, true, "release", destination)
		for name, vault := range map[string]*apikey.Config{"listener": config.APIKeys, "provider": config.ProviderVault, "assistant": config.AssistantVault} {
			unlock, err := os.ReadFile(vault.UnlockFile)
			if err != nil || os.WriteFile(filepath.Join(destination, name+".unlock"), unlock, 0600) != nil {
				t.Fatal("resupply failed")
			}
		}
		runRecovery(t, false, "release", destination, "--apply", "stale")
		runRecovery(t, false, "release", destination, "--apply", review.Revision)
		unlock, err := os.ReadFile(instance.Operations.Vault.UnlockFile)
		if err != nil || os.WriteFile(filepath.Join(destination, "operations.unlock"), unlock, 0600) != nil {
			t.Fatal("missing independent operations unlock")
		}
		runRecovery(t, true, "release", destination, "--apply", review.Revision)
		recovered, err := gateway.Load(path)
		if err != nil {
			t.Fatal(err)
		}
		if recovered.Telemetry != nil || recovered.Operations == nil || !slices.Equal(recovered.ListenerAccess.Users["private-user"], []string{"sessions:read"}) {
			t.Fatal("expected isolated local access")
		}
		restoredLedger, err := recovered.Operations.Open("USD")
		if err != nil {
			t.Fatal(err)
		}
		if totals, err := restoredLedger.Report(time.Now(), false); err != nil || totals.Day.Calls != 1 || totals.Day.Held != 7 {
			t.Fatal("missing operational holds", err)
		}
		keys, err := recovered.APIKeys.Open(nil)
		if err != nil {
			t.Fatal(err)
		}
		store, err := recovered.AssistantVault.OpenAssistant(nil)
		if err != nil {
			t.Fatal(err)
		}
		session(recovered, keys, store, http.MethodGet).Close()
		if data, err := os.ReadFile(filepath.Join(destination, "recovered", "artifact", "result.txt")); err != nil || string(data) != "private-result" {
			t.Fatal("artifact not recovered")
		}
	})
	if len(report.Components) != 6 || !slices.Contains(report.Components, "listener_owners") || len(report.External) != 3 {
		t.Fatalf("unexpected coverage: %+v", report)
	}

	runRecovery(t, false, backup...)
	sealed, err := os.ReadFile(archive)
	if err != nil || bytes.Contains(sealed, []byte("private-")) {
		t.Fatal("expected an encrypted archive")
	}

	restore := []string{"restore", archive, target, "--passphrase-file", secret}
	preview := runRecovery(t, true, restore...)
	if preview.Applied || preview.Revision == "" || !reflect.DeepEqual(preview.Components, report.Components) {
		t.Fatal("invalid restore preview")
	}

	runRecovery(t, false, "restore", archive, target+"-other", "--passphrase-file", secret, "--apply", preview.Revision)
	runRecovery(t, false, "restore", archive, target, "--passphrase-file", secret, "--apply", "stale")
	if _, err := os.Lstat(target); !os.IsNotExist(err) {
		t.Fatal("preview or stale apply wrote files")
	}

	apply := append(restore, "--apply", preview.Revision)
	if !runRecovery(t, true, apply...).Applied {
		t.Fatal("restore was not applied")
	}

	runRecovery(t, false, apply...)
	restored, err := gateway.Load(filepath.Join(target, "config.json"))
	if err != nil {
		t.Fatal(err)
	}

	for old, next := range map[*apikey.Config]*apikey.Config{
		config.APIKeys: restored.APIKeys, config.AssistantVault: restored.AssistantVault, config.ProviderVault: restored.ProviderVault,
	} {
		if next == nil || filepath.Dir(next.Vault) != target || filepath.Dir(next.UnlockFile) != target {
			t.Fatal("restored vault still points outside the destination")
		}

		if _, err := os.Lstat(next.UnlockFile); !os.IsNotExist(err) {
			t.Fatal("unlock file was included")
		}

		unlock, err := os.ReadFile(old.UnlockFile)
		if err != nil || os.WriteFile(next.UnlockFile, unlock, 0600) != nil {
			t.Fatal("could not supply independent unlock file")
		}
	}

	keys, err := restored.APIKeys.Open(nil)
	if err != nil {
		t.Fatal(err)
	}

	store, err := restored.AssistantVault.OpenAssistant(nil)
	if err != nil {
		t.Fatal(err)
	}

	session(restored, keys, store, http.MethodGet).Close()
	session(config, listener, assistant, http.MethodGet).Close()
}

func TestRecoveryCoreRejections(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "private-profile.json")
	archive := filepath.Join(dir, "private-core")
	target := filepath.Join(dir, "private-target")
	pass := filepath.Join(dir, "private-phrase")
	config := gateway.DefaultConfig()
	config.Admin = &adminauth.Config{Mode: adminauth.Vault, Vault: &apikey.Config{
		Vault: filepath.Join(dir, "private-admin"), UnlockFile: filepath.Join(dir, "private-unlock"),
	}}
	if config.Admin.Vault.Init(nil) != nil || config.Save(path) != nil {
		t.Fatal("cannot initialize admin profile")
	}

	primary, err := adminauth.Open(*config.Admin, nil)
	if err != nil {
		t.Fatal(err)
	}

	key, err := primary.Issue(false)
	if err != nil {
		t.Fatal(err)
	}

	defer clear(key)
	adminKey := filepath.Join(dir, "private-admin-key")
	if os.WriteFile(adminKey, key, 0600) != nil || os.WriteFile(pass, []byte("private-example-phrase"), 0600) != nil {
		t.Fatal("cannot create recovery fixtures")
	}

	runRecovery(t, false, "backup", path, archive, "--passphrase-file", pass)
	runRecovery(t, false, "backup", path, archive, "--admin-key-file", adminKey)
	runRecovery(t, false, "backup", path, archive, "--admin-key-file", adminKey, "--passphrase-file", config.Admin.Vault.UnlockFile)
	runRecovery(t, true, "backup", path, archive, "--admin-key-file", adminKey, "--passphrase-file", pass)
	preview := runRecovery(t, true, "restore", archive, target, "--passphrase-file", pass)
	if !slices.Contains(preview.External, "admin_unlock_file") || !slices.Contains(preview.Components, "admin_vault") {
		t.Fatal("missing admin dependencies")
	}

	runRecovery(t, false, "restore", archive, target, "--passphrase-file", adminKey)
	sealed, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}

	for _, index := range []int{0, len(sealed) - 1} {
		sealed[index] ^= 1
		if err := os.WriteFile(archive, sealed, 0600); err != nil {
			t.Fatal(err)
		}

		runRecovery(t, false, "restore", archive, target, "--passphrase-file", pass, "--apply", preview.Revision)
		sealed[index] ^= 1
	}

	if _, err := os.Lstat(target); !os.IsNotExist(err) {
		t.Fatal("failed verification created a destination")
	}

	replacement := archive + ".new"
	runRecovery(t, true, "backup", path, replacement, "--admin-key-file", adminKey, "--passphrase-file", pass)
	runRecovery(t, false, "restore", replacement, target, "--passphrase-file", pass, "--apply", preview.Revision)
	next := runRecovery(t, true, "restore", replacement, target, "--passphrase-file", pass)
	runRecovery(t, true, "restore", replacement, target, "--passphrase-file", pass, "--apply", next.Revision)
	restored, err := gateway.Load(filepath.Join(target, "config.json"))
	if err != nil || restored.Admin == nil || restored.Admin.Vault == nil || filepath.Dir(restored.Admin.Vault.Vault) != target {
		t.Fatal("restored administration is not isolated")
	}

	original, err := os.ReadFile(path)
	if err != nil || os.Truncate(config.Admin.Vault.Vault, maxCoreBytes-int64(len(original))+1) != nil {
		t.Fatal("cannot prepare oversized dependency")
	}

	if _, err := collectCore(path, original, corePaths(config, false)); !errors.Is(err, errCoreSize) {
		t.Fatalf("combined archive limit was not enforced: %v", err)
	}
}

func TestRecoveryLocalFiles(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "profile.yaml")
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}

	for _, path := range []string{file, dir, "relative", "//not-local.invalid/share/file"} {
		if recoveryFile(path) != "unavailable" {
			t.Fatal("accepted a non-local, empty or non-regular file")
		}
	}

	if err := os.WriteFile(file, []byte("sample"), 0600); err != nil {
		t.Fatal(err)
	}

	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Skip("symlink creation unavailable")
	}

	if recoveryFile(filepath.Join(link, "profile.yaml")) != "unavailable" {
		t.Fatal("followed a linked profile directory")
	}
}

func TestAssistantCommands(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "profile.yaml")
	config := gateway.DefaultConfig()
	if err := config.Save(path); err != nil {
		t.Fatal(err)
	}

	run := func(success bool, args ...string) string {
		t.Helper()
		root := newRoot()
		root.SetArgs(append([]string{"-c", path, "assistant"}, args...))
		var result strings.Builder
		root.SetIn(strings.NewReader("synthetic-not-a-terminal"))
		root.SetOut(&result)
		root.SetErr(&result)
		if err := root.ExecuteContext(t.Context()); (err == nil) != success || strings.Contains(result.String(), "synthetic-") {
			t.Fatalf("assistant %s: %v", args[0], err)
		}

		return result.String()
	}
	run(false, "init")
	config.AssistantVault = &apikey.Config{Vault: filepath.Join(dir, "assistant"), UnlockFile: filepath.Join(dir, "data.unlock")}
	if err := config.Save(path); err != nil {
		t.Fatal(err)
	}

	run(false, "init", "--assistant-passphrase")
	run(true, "init")
	run(false, "init")
	run(false, "remove-slot", "file")
	run(false, "rekey", "passphrase")
	run(false, "rekey", "other")
	run(true, "rekey", "file")
	if _, err := config.AssistantVault.OpenAssistant(nil); err != nil {
		t.Fatal(err)
	}

	config.APIKeys = &apikey.Config{Vault: filepath.Join(dir, "listener")}
	config.ListenerAccess = &gateway.ListenerAccess{Users: map[string][]string{"alice": {"sessions:read", "sessions:write"}}}
	config.Sessions = &gateway.SessionPolicy{IdleTTL: units.Duration(time.Hour), QuotaBytes: 4096}
	if err := config.Save(path); err != nil {
		t.Fatal(err)
	}

	backup := filepath.Join(dir, "backup")
	run(false, "backup", backup)
	run(true, "init-state")
	run(false, "init-state")
	run(false, "backup", config.APIKeys.Vault)
	run(false, "backup", config.APIKeys.OwnerPath())
	run(false, "backup", config.AssistantVault.AssistantLockPath())
	run(true, "backup", backup)
	run(false, "backup", backup)
	var preview struct {
		Revision                      string
		Replacing, Applied            bool
		Notes, Reminders, Attachments *int
	}
	if json.Unmarshal([]byte(run(true, "restore", backup)), &preview) != nil || preview.Applied || !preview.Replacing ||
		preview.Revision == "" || preview.Notes == nil || *preview.Notes != 0 || preview.Reminders == nil || *preview.Reminders != 0 ||
		preview.Attachments == nil || *preview.Attachments != 0 {
		t.Fatal("invalid restore preview")
	}

	run(false, "restore", backup, "--apply", preview.Revision)
	run(true, "restore", backup, "--apply", preview.Revision, "--rollback", backup+".previous")
}

func TestProviderCommands(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		out.Header().Set("Content-Type", "application/json")
		switch req.URL.Path {
		case "/chat/completions":
			var payload struct {
				Tokens   int `json:"max_completion_tokens"`
				Messages []struct{ Content string }
			}
			if json.NewDecoder(req.Body).Decode(&payload) != nil || payload.Tokens != 19 || len(payload.Messages) != 1 ||
				payload.Messages[0].Content != "fixture" || req.Header.Get("Authorization") != "Bearer synthetic-provider-key" {
				t.Error("unexpected probe or ignored flags")
			}

			io.WriteString(out, `{"choices":[{"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],"private":"synthetic-hidden"}`)
			return
		case "/device":
			io.WriteString(out, `{"verification_uri":"http://`+req.Host+`/activate","user_code":"TEST-CODE","device_code":"synthetic-device","interval":1,"expires_in":60}`)
			return
		case "/token":
			io.WriteString(out, `{"token_type":"bearer","access_token":"synthetic-provider-key","expires_in":300}`)
			return
		case "/revoke":
			if req.PostFormValue("token") != "synthetic-provider-key" || req.PostFormValue("token_type_hint") != "access_token" {
				t.Error("unexpected access token revocation")
			}

			return
		}

		if req.Header.Get("Authorization") != "Bearer synthetic-provider-key" {
			t.Error("unexpected provider key")
		}

		io.WriteString(out, `{"data":[{"id":"discovered"}]}`)
	}))
	defer server.Close()
	dir := t.TempDir()
	path := filepath.Join(dir, "profile.yaml")
	config := gateway.DefaultConfig()
	config.ProviderVault = &apikey.Config{Vault: filepath.Join(dir, "providers"), UnlockFile: filepath.Join(dir, "unlock")}
	config.ProviderAccounts = map[string]gateway.ProviderAccount{"team": {BaseURL: server.URL, Vault: true}}
	config.DefaultProviderAccount = "team"
	config.Model(gateway.DefaultName).Target = gateway.Target{Account: "team", Model: "fixture", BaseURL: server.URL}
	if err := config.Save(path); err != nil {
		t.Fatal(err)
	}

	run := func(input string, success bool, args ...string) string {
		t.Helper()
		root := newRoot()
		root.SetArgs(append([]string{"-c", path}, args...))
		var result strings.Builder
		root.SetIn(strings.NewReader(input))
		root.SetOut(&result)
		root.SetErr(&result)
		err := root.ExecuteContext(t.Context())
		if (err == nil) != success || strings.Contains(result.String(), "synthetic-") {
			t.Fatalf("unexpected result for %s", args[0])
		}

		return result.String()
	}
	run("", true, "models")
	run("", false, "models", "--probe", gateway.DefaultName)
	run("", false, "models", "--capability", "chat")
	run("", false, "models", "--probe-prompt", "fixture")
	run("", false, "models", "--discover", gateway.DefaultName, "--probe", gateway.DefaultName, "--capability", "chat")
	run("", true, "providers", "init")
	run("", false, "providers", "init")
	run("", false, "providers", "set", "team", "--key-stdin")
	run("synthetic-provider-key\r\n", true, "providers", "set", "team", "--key-stdin")
	if !strings.Contains(run("", true, "models", "--discover", gateway.DefaultName), "discovered") {
		t.Fatal("provider discovery failed")
	}

	run("", true, "providers", "remove", "team")
	run("", false, "models", "--discover", gateway.DefaultName)
	run("", false, "providers", "login", "team")
	run("", false, "providers", "revoke", "team")
	account := config.ProviderAccounts["team"]
	account.OAuth = &gateway.ProviderOAuth{
		Issuer: server.URL, ClientID: "test", Scopes: []string{"read"}, DeviceEndpoint: server.URL + "/device",
		TokenEndpoint: server.URL + "/token", RevokeEndpoint: server.URL + "/revoke",
	}
	config.ProviderAccounts["team"] = account
	if err := config.Save(path); err != nil {
		t.Fatal(err)
	}

	run("ignored", false, "providers", "set", "team", "--key-stdin")
	prompt := run("", true, "providers", "login", "team")
	if !strings.Contains(prompt, "TEST-CODE") || !strings.Contains(prompt, server.URL+"/activate") {
		t.Fatal("missing verification prompt")
	}

	run("", true, "models", "--discover", gateway.DefaultName)
	result := run("", true, "models", "--probe", gateway.DefaultName, "--capability", "chat", "--probe-tokens", "19", "--probe-prompt", "fixture")
	var check struct {
		Registration, Capability string
		Matched                  bool
	}
	if json.Unmarshal([]byte(result), &check) != nil || !check.Matched || check.Registration != gateway.DefaultName || check.Capability != "chat" {
		t.Fatal("invalid probe result")
	}

	run("", true, "providers", "revoke", "team")
	run("", false, "models", "--discover", gateway.DefaultName)
}

func TestModelsCommand(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		if req.Header.Get("X-Api-Key") != "fixture-key" {
			t.Error("unexpected provider contact")
		}

		io.WriteString(out, `{"data":[{"id":"discovered"}]}`)
	}))
	defer server.Close()
	config := gateway.DefaultConfig()
	config.Model(gateway.DefaultName).Target = gateway.Target{
		Protocol: gateway.AnthropicMessages, BaseURL: server.URL, Model: "offline", KeyEnv: "FIXTURE_CATALOG_KEY",
	}
	path := filepath.Join(t.TempDir(), "profile.yaml")
	if err := config.Save(path); err != nil {
		t.Fatal(err)
	}

	for _, discover := range []bool{false, true} {
		args := []string{"-c", path, "models"}
		want := "offline"
		t.Setenv("FIXTURE_CATALOG_KEY", "")
		if discover {
			t.Setenv("FIXTURE_CATALOG_KEY", "fixture-key")
			args = append(args, "--discover", gateway.DefaultName)
			want = "discovered"
		}

		var result strings.Builder
		root := newRoot()
		root.SetArgs(args)
		root.SetOut(&result)
		if err := root.ExecuteContext(t.Context()); err != nil {
			t.Fatal(err)
		}

		if !json.Valid([]byte(result.String())) || !strings.Contains(result.String(), want) || strings.Contains(result.String(), "fixture-key") {
			t.Error("wrong catalog or exposed key")
		}
	}
}

func TestKeyDurationUnits(t *testing.T) {
	if duration, err := apikey.ParseLifetime("2 DAYS 1 hour"); err != nil || duration != 49*time.Hour {
		t.Fatalf("key duration: %v, %v", duration, err)
	}

	for _, invalid := range []string{"never", "0 days", "1.5d", "999 ms", "1 month"} {
		if _, err := apikey.ParseLifetime(invalid); err == nil {
			t.Errorf("accepted invalid key duration %q", invalid)
		}
	}
}

func TestExtensionInspectCommand(t *testing.T) {
	dir := t.TempDir()
	manifest := filepath.Join(dir, "manifest.json")
	module := filepath.Join(dir, "trap.wasm")
	const trapOnStart = "\x00asm\x01\x00\x00\x00\x01\x04\x01\x60\x00\x00\x03\x02\x01\x00" +
		"\x07\x0a\x01\x06_start\x00\x00\x08\x01\x00\x0a\x05\x01\x03\x00\x00\x0b"
	write := func(path, data string) string {
		t.Helper()
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}

		digest := sha256.Sum256([]byte(data))
		return hex.EncodeToString(digest[:])
	}
	moduleHash := write(module, trapOnStart)
	text := `{"api_version":"llmgw.extension.v1","name":"trap","revision":1,"capability":"wasi-text-filter","description":"Synthetic test","module_sha256":"` + moduleHash + `"}`
	pin := write(manifest, text)
	invoke := func(success bool, flags ...string) string {
		t.Helper()
		root := newRoot()
		var output strings.Builder
		root.SetOut(&output)
		root.SetArgs(append([]string{"extensions", "inspect", manifest, module}, flags...))
		if err := root.ExecuteContext(t.Context()); (err == nil) != success || !success && output.Len() != 0 {
			t.Fatal("unexpected inspection result", err)
		}

		return output.String()
	}
	invoke(false)
	invoke(false, "--sha256", moduleHash)
	invoke(false, "--sha256", pin, "--config", filepath.Join(dir, "missing"))
	invoke(false, "--sha256", pin, "--admin-browser")
	invoke(false, "--sha256", pin, "--manifest-bytes", "1")
	invoke(false, "--sha256", pin, "--module-bytes", "1")
	invoke(false, "--sha256", pin, "--memory-bytes", "1")
	var preview gateway.ExtensionPreview
	if err := json.Unmarshal([]byte(invoke(true, "--sha256", pin)), &preview); err != nil {
		t.Fatal(err)
	}

	tool := preview.Tools["trap"]
	if preview.ManifestSHA256 != pin || tool.SHA256 != moduleHash || tool.Module != module || tool.Users == nil || len(tool.Users) != 0 {
		t.Fatal("unexpected registration preview")
	}

	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 2 {
		t.Fatal("inspection created files", err)
	}

	for path, expected := range map[string]string{module: trapOnStart, manifest: text} {
		if data, err := os.ReadFile(path); err != nil || string(data) != expected {
			t.Fatal("inspection modified input", err)
		}
	}

	missingEntry := write(module, "\x00asm\x01\x00\x00\x00")
	pin = write(manifest, strings.Replace(text, moduleHash, missingEntry, 1))
	invoke(false, "--sha256", pin)
}

func TestSkillInspectCommand(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "check-data")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}

	const text = "---\nname: check-data\ndescription: Check data\ncustom: private\n---\nSee private.txt."
	path := filepath.Join(dir, "SKILL.md")
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}

	digest := sha256.Sum256([]byte(text))
	pin := hex.EncodeToString(digest[:])
	invoke := func(success bool, args ...string) {
		t.Helper()
		application := new(app)
		root := application.root()
		var output strings.Builder
		root.SetOut(&output)
		root.SetArgs(append([]string{"skills", "inspect"}, args...))
		err := root.ExecuteContext(t.Context())
		if (err == nil) != success || !success && output.Len() != 0 || strings.Contains(output.String(), "private") {
			t.Fatal("unexpected inspection result", err)
		}

		if !success {
			return
		}

		var report gateway.SkillInspection
		if err := json.Unmarshal([]byte(output.String()), &report); err != nil || report.SHA256 != pin || report.Name != "check-data" || len(report.Unsupported) != 1 || application.path != "" {
			t.Fatal("incorrect inspection report or loaded a profile", err)
		}
	}
	invoke(true, path)
	invoke(true, path, "--sha256", pin, "--skill-bytes", "512")
	invoke(false, path, "--sha256=")
	invoke(false, path, "--sha256", strings.Repeat("0", 64))
	invoke(false, path, "--skill-bytes", "1")
	invoke(false, path, "--skill-bytes", "0")
	invoke(false, path, "--config", filepath.Join(dir, "missing"))
	invoke(false, path, "--assistant-passphrase")
	invoke(false, path, "--admin-browser")
	invoke(false, dir)
	invoke(false, path, path)
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Fatal("inspection created files", err)
	}

	if data, err := os.ReadFile(path); err != nil || string(data) != text {
		t.Fatal("inspection changed the skill", err)
	}
}

func TestBrowserPreviewCommand(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "page.html")
	if err := os.WriteFile(path, []byte("<p>sample</p>"), 0600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("PATH", t.TempDir())
	for _, args := range [][]string{
		{path}, {path, "--playwright", "relative"}, {path, "--playwright", dir, "--html-bytes", "2"},
		{path, "--playwright", dir, "--text-bytes", "0"}, {path, "--playwright", dir, "--width", "0"},
		{path, "--playwright", dir, "--height", "-1"}, {path, "--playwright", dir, "--timeout", "0s"},
		{dir, "--playwright", dir}, {path, path, "--playwright", dir},
		{path, "--playwright", dir, "--config", "missing"}, {path, "--playwright", dir, "--admin-browser"},
		{path, "--playwright", dir, "--provider-passphrase"}, {path, "--playwright", dir, "--assistant-passphrase"},
	} {
		root := newRoot()
		var output strings.Builder
		root.SetOut(&output)
		root.SetArgs(append([]string{"browser", "preview"}, args...))
		if err := root.ExecuteContext(t.Context()); err == nil || errors.Is(err, exec.ErrNotFound) || output.Len() != 0 {
			t.Fatal("invalid preview request accepted", args)
		}
	}

	for _, invalid := range []string{"\xff", "bad\x00html"} {
		if err := os.WriteFile(path, []byte(invalid), 0600); err != nil {
			t.Fatal(err)
		}

		root := newRoot()
		root.SetArgs([]string{"browser", "preview", path, "--playwright", dir})
		if err := root.ExecuteContext(t.Context()); err == nil || !strings.Contains(err.Error(), "UTF-8") {
			t.Fatal("invalid HTML reached the runtime", err)
		}
	}
}

func TestBrowserPreviewPlaywright(t *testing.T) {
	directory := os.Getenv("LLMGW_PLAYWRIGHT_DIR")
	if directory == "" {
		t.Skip("set LLMGW_PLAYWRIGHT_DIR to a local Playwright package with Chromium")
	}

	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		requests.Add(1)
		io.WriteString(out, "private")
	}))
	defer server.Close()
	dir := t.TempDir()
	path := filepath.Join(dir, "offline sample.html")
	page := strings.ReplaceAll(`<!doctype html><head>
		<meta http-equiv="refresh" content="0;url=TARGET">
		<link rel="stylesheet" href="TARGET"><style>
		@import url('TARGET'); body { background: url('TARGET'); }
		@media (max-width: 600px) { .large {display:none} }
		</style></head><body onload="document.body.remove()">
		<img src="TARGET"><iframe src="TARGET"></iframe><script>document.body.remove()</script>
		<p hidden>private</p><input value="private"><span style="display:none">private</span>
		<a href="TARGET" download>Read &amp; check&#x20ac;</a><span class="large"> wide</span></body>`, "TARGET", server.URL)
	if err := os.WriteFile(path, []byte(page), 0600); err != nil {
		t.Fatal(err)
	}

	for _, variable := range []string{"TEMP", "TMP", "TMPDIR"} {
		t.Setenv(variable, dir)
	}

	t.Setenv("NODE_OPTIONS", "--require=not-a-preview-dependency")
	preview := func(args ...string) browserSnapshot {
		t.Helper()
		application := new(app)
		root := application.root()
		var output strings.Builder
		root.SetOut(&output)
		root.SetArgs(append([]string{"browser", "preview", path, "--playwright", directory}, args...))
		if err := root.ExecuteContext(t.Context()); err != nil {
			t.Fatal(err)
		}

		var snapshot browserSnapshot
		if application.path != "" || json.Unmarshal([]byte(output.String()), &snapshot) != nil || requests.Load() != 0 || strings.Contains(output.String(), "private") {
			t.Fatal("loaded profile, made a network request or published hidden content")
		}

		return snapshot
	}
	if result := preview(); result != (browserSnapshot{Width: 1280, Height: 720, Text: "Read & check\u20ac wide"}) {
		t.Fatal("unexpected default snapshot", result)
	}

	if result := preview("--width", "360", "--height", "640"); result != (browserSnapshot{Width: 360, Height: 640, Text: "Read & check\u20ac"}) {
		t.Fatal("viewport layout was ignored", result)
	}

	if result := preview("--text-bytes", "13"); result.Text != "Read & check" || !result.Truncated {
		t.Fatal("incorrect UTF-8 text cap", result)
	}

	options := browserPreview{directory: directory, htmlBytes: 4096, textBytes: 256, width: 640, height: 480, timeout: time.Millisecond}
	if result, err := options.render(t.Context(), path); !errors.Is(err, context.DeadlineExceeded) || result != nil {
		t.Fatal("preview ignored the startup deadline", err)
	}

	ordinary := t.TempDir()
	if err := os.WriteFile(filepath.Join(ordinary, "index.js"), []byte(`process.exit(0)`), 0600); err != nil {
		t.Fatal(err)
	}

	options.directory, options.timeout = ordinary, time.Second
	if result, err := options.render(t.Context(), path); err == nil || result != nil {
		t.Fatal("loaded a directory without a Playwright manifest")
	}

	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 || entries[0].Name() != filepath.Base(path) {
		t.Fatal("preview left temporary data or a download", err)
	}
}

func TestDoctorGateway(t *testing.T) {
	var probes, discoveries atomic.Int32
	var protected atomic.Bool
	var fingerprint string
	local := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		probes.Add(1)
		switch req.URL.Path {
		case "/v1/models":
			if protected.Load() {
				http.Error(w, "private listener response", http.StatusUnauthorized)
				return
			}

			w.Header().Set(gateway.ConfigHeader, fingerprint)

		case "/livez", "/readyz":
			if req.Header.Get("Authorization") != "Bearer test-monitor" {
				t.Error("missing scoped key")
			}

			if req.URL.Path == "/readyz" {
				w.WriteHeader(http.StatusServiceUnavailable)
			}

		default:
			t.Errorf("unexpected probe: %s", req.URL.Path)
		}
	}))
	defer local.Close()
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet || req.URL.Path != "/v1/models" || req.Header.Get("Authorization") != "" {
			t.Error("expected only catalog discovery without a listener token")
		}

		if discoveries.Add(1) > 1 {
			http.Error(w, "private provider response", http.StatusBadGateway)
			return
		}

		io.WriteString(w, `{"data":[{"id":"fixture-model"}]}`)
	}))
	defer provider.Close()

	path := filepath.Join(t.TempDir(), "profile.yaml")
	cfg := gateway.DefaultConfig()
	cfg.Listen = local.Listener.Addr().String()
	for i := range cfg.Models {
		cfg.Models[i].BaseURL = provider.URL + "/v1"
		cfg.Models[i].Model = "fixture-model"
	}
	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}
	loaded, err := gateway.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	fingerprint = loaded.Fingerprint()
	local.Start()
	invoke := func(fail bool, args ...string) string {
		t.Helper()
		root := newRoot()
		var out strings.Builder
		root.SetOut(&out)
		root.SetArgs(append([]string{"--config", path, "doctor"}, args...))
		err := root.ExecuteContext(t.Context())
		if (err != nil) != fail {
			t.Fatalf("doctor %v: %v\n%s", args, err, out.String())
		}
		return out.String()
	}

	if output := invoke(false); !strings.Contains(output, "Local API responding") || !strings.Contains(output, "Routing") ||
		!strings.Contains(output, "warnings") || probes.Load() != 1 || discoveries.Load() != 0 {
		t.Fatal("expected readable, local-only report", output)
	}
	if output := invoke(false, "--offline", "--output", "quiet"); output != "" || probes.Load() != 1 {
		t.Fatal("offline probe or unexpected output")
	}
	t.Setenv("LLMGW_TEST_MONITOR", "test-monitor")
	output := invoke(true, "--json", "--deep", "--api-key-env", "LLMGW_TEST_MONITOR")
	var report doctorReport
	if json.Unmarshal([]byte(output), &report) != nil || report.Failed != 1 || !strings.Contains(output, "/readyz") ||
		!strings.Contains(output, "Registered model advertised") || strings.Contains(output, "test-monitor") ||
		probes.Load() != 3 || discoveries.Load() != 1 {
		t.Fatal("expected scoped readiness failure and one shared catalog check", output)
	}

	protected.Store(true)
	if output := invoke(false); !strings.Contains(output, "health:read") || strings.Contains(output, "private listener") {
		t.Fatal("expected a health key suggestion, not a prompt or response body", output)
	}

	output = invoke(true, "--deep", "--json")
	if !json.Valid([]byte(output)) || !strings.Contains(output, "Catalog request failed") ||
		strings.Contains(output, "private") || discoveries.Load() != 2 {
		t.Fatal("expected one failed request without exposing either response", output)
	}
}

func TestDoctorBrokenProfile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "profile.yaml")
	for _, state := range []string{"missing", "invalid"} {
		if state == "invalid" {
			if err := os.WriteFile(path, []byte("listen: [private-value"), 0600); err != nil {
				t.Fatal(err)
			}
		}

		root := newRoot()
		var out strings.Builder
		root.SetOut(&out)
		root.SetArgs([]string{"--config", path, "doctor", "--json", "--offline"})
		err := root.ExecuteContext(t.Context())
		var report doctorReport
		if err == nil || json.Unmarshal([]byte(out.String()), &report) != nil || report.Failed != 1 ||
			!strings.Contains(out.String(), state) || !strings.Contains(out.String(), "setup") || strings.Contains(out.String(), "private-value") {
			t.Fatalf("%s profile: %v %s", state, err, out.String())
		}
	}
}

func TestDoctorReviewedFixes(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "profile.yaml")
	cfg := gateway.DefaultConfig()
	cfg.Runtime.WorkflowDirectory = filepath.Join(dir, "workflows")
	cfg.Telemetry = &telemetry.Policy{OTLP: "https://private-collector.invalid"}
	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	invoke := func(input string, args ...string) string {
		t.Helper()
		root := newRoot()
		var out, prompts strings.Builder
		root.SetIn(strings.NewReader(input))
		root.SetOut(&out)
		root.SetErr(&prompts)
		root.SetArgs(append([]string{"--config", path, "doctor", "--offline", "--json"}, args...))
		if err := root.ExecuteContext(t.Context()); err != nil || !json.Valid([]byte(out.String())) || strings.Contains(out.String(), "private-collector") {
			t.Fatalf("doctor: %v %s", err, out.String())
		}
		return prompts.String()
	}

	if strings.Contains(invoke("yes\nyes\n"), "[y/N]") {
		t.Fatal("ordinary doctor offered a repair")
	}

	invoke("", "--fix")
	if _, err := os.Stat(cfg.Runtime.WorkflowDirectory); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("doctor created a directory without confirmation")
	}

	if prompts := invoke("y\nn\n", "--fix", "--suggestions"); strings.Count(prompts, "[y/N]") != 2 {
		t.Fatal("missing separate confirmations", prompts)
	}

	if info, err := os.Stat(cfg.Runtime.WorkflowDirectory); err != nil || !info.IsDir() {
		t.Fatal("confirmed repair did not create the configured directory")
	}

	if raw, err := os.ReadFile(path); err != nil || !bytes.Equal(raw, before) {
		t.Fatal("declined privacy repair changed profile")
	}

	if prompts := invoke("yes\n", "--fix"); strings.Contains(prompts, "[y/N]") {
		t.Fatal("ordinary --fix offered optional changes", prompts)
	}

	if err := os.Remove(cfg.Runtime.WorkflowDirectory); err != nil {
		t.Fatal(err)
	}

	invoke("n\nyes\n", "--fix", "--suggestions")
	if _, err := os.Stat(cfg.Runtime.WorkflowDirectory); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("privacy confirmation also created a directory")
	}

	updated, err := gateway.Load(path)
	if err != nil || updated.Telemetry != nil {
		t.Fatal("privacy repair did not apply", err)
	}
	backups, err := filepath.Glob(path + ".*.bak")
	if err != nil || len(backups) != 1 {
		t.Fatal("expected one backup")
	}
	if raw, err := os.ReadFile(backups[0]); err != nil || !bytes.Equal(before, raw) {
		t.Fatal("backup does not match original")
	}
}

func TestWorkflowDoctorMissingDirectory(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	missing := filepath.Join(dir, "workflows")
	config := gateway.DefaultConfig()
	config.Runtime.WorkflowDirectory = missing
	if err := config.Save(path); err != nil {
		t.Fatal(err)
	}

	invoke := func(args ...string) (string, string, error) {
		root := newRoot()
		var output, diagnostics strings.Builder
		root.SetOut(&output)
		root.SetErr(&diagnostics)
		root.SetArgs(append([]string{"--config", path}, args...))
		err := root.ExecuteContext(t.Context())
		return output.String(), diagnostics.String(), err
	}

	output, warning, err := invoke("doctor", "--offline", "--output", "json")
	var report struct {
		Workflows []string
		Backends  []workflow.Status
	}
	if err != nil || json.Unmarshal([]byte(output), &report) != nil ||
		!slices.Contains(report.Workflows, workflow.Review) || len(report.Backends) == 0 {
		t.Fatalf("expected offline checks to continue: %s %v", output, err)
	}

	if !strings.Contains(warning, "warning:") || !strings.Contains(warning, missing) || !strings.Contains(warning, "--dir") {
		t.Fatalf("missing actionable directory warning: %q", warning)
	}

	if _, err := os.Stat(missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("doctor created the missing directory")
	}

	if _, _, err := invoke("run", workflow.Review, "--dry-run"); err == nil {
		t.Fatal("workflow execution accepted a missing project")
	}

	if _, warning, err := invoke("doctor", "--offline", "--dir", dir); err != nil || warning != "" {
		t.Fatalf("valid project override: %q %v", warning, err)
	}

	if _, _, err := invoke("doctor", "--offline", "--dir", path); err == nil {
		t.Fatal("accepted a regular file as a project directory")
	}

	if _, _, err := invoke("init", "--global"); err != nil {
		t.Fatal(err)
	}

	output, warning, err = invoke("doctor", "--offline", "--json", "--dir", filepath.Join(dir, "missing"))
	if err != nil || warning == "" || !strings.Contains(output, `"ask"`) {
		t.Fatalf("global workflow not checked: %s %q %v", output, warning, err)
	}
}

func TestWorkflowCommands(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "profile.json")
	config := gateway.DefaultConfig()
	config.Runtime.WorkflowDirectory, config.Runtime.WorkflowOutput = dir, "json"
	if err := config.Save(path); err != nil {
		t.Fatal(err)
	}

	invoke := func(args ...string) (string, error) {
		root := newRoot()
		var result strings.Builder
		root.SetOut(&result)
		root.SetArgs(append([]string{"-c", path}, args...))
		err := root.ExecuteContext(t.Context())
		return result.String(), err
	}
	if _, err := invoke("init", "--project"); err != nil {
		t.Fatal(err)
	}

	if _, err := invoke("validate", "ask"); err == nil {
		t.Fatal("trusted project by default")
	}

	text, err := invoke("run", "ask", "question=hello", "--dry-run", "--allow-project-workflows")
	if err != nil || !json.Valid([]byte(text)) || !strings.Contains(text, `"prompt":"hello"`) {
		t.Fatalf("dry run: %s %v", text, err)
	}

	if text, err := invoke("workflows", "--output", "quiet"); err != nil || text != "" {
		t.Fatalf("explicit workflow output did not override the profile: %q, %v", text, err)
	}

	if text, err := invoke("workflows"); err != nil || !strings.Contains(text, `"agent"`) || !strings.Contains(text, `"repository-review"`) {
		t.Fatal("missing inference or local workflow", text, err)
	}
	definition := filepath.Join(dir, "summary.yaml")
	if err := os.WriteFile(definition, []byte("steps: [{name: answer, type: direct}]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := invoke("workflows", "delete", "agent"); err == nil {
		t.Fatal("deleted workflow without confirmation")
	}
	for _, args := range [][]string{
		{"create", "summary", definition}, {"edit", "agent", definition}, {"disable", "agent"},
		{"enable", "agent"}, {"delete", "agent", "--yes"}, {"restore", "agent", "--yes"}, {"delete", "summary", "--yes"},
	} {
		if _, err := invoke(append([]string{"workflows"}, args...)...); err != nil {
			t.Fatal(args, err)
		}
	}
	if text, err := invoke("workflows", "show", "agent"); err != nil || !hasAgentStages(text) {
		t.Fatal("expected restored agent pipeline", err)
	}

	if _, err := invoke("runs", "list"); err == nil {
		t.Fatal("expected keyless history error")
	}
}

func TestWorkflowApprovalCommand(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "profile.json")
	config := gateway.DefaultConfig()
	config.Runtime.WorkflowDirectory, config.Runtime.WorkflowOutput = dir, "json"
	config.APIKeys = &apikey.Config{Vault: path + ".vault", UnlockFile: path + ".unlock"}
	if err := config.APIKeys.Init(nil); err != nil {
		t.Fatal(err)
	}

	if err := config.Save(path); err != nil {
		t.Fatal(err)
	}

	definitions := filepath.Join(dir, "workflows")
	if err := os.Mkdir(definitions, 0700); err != nil {
		t.Fatal(err)
	}

	const definition = `name: edit
steps:
  - {name: proposal, type: store, prompt: '[{"path":"target.txt","old":"original","new":"approved"}]'}
  - {name: write, type: apply, source: proposal, depends_on: [proposal], verify: 'echo checked', approval_ttl: 1h}
`
	if err := os.WriteFile(filepath.Join(definitions, "edit.yaml"), []byte(definition), 0600); err != nil {
		t.Fatal(err)
	}

	target := filepath.Join(dir, "target.txt")
	invoke := func(success bool, args ...string) string {
		t.Helper()
		root := newRoot()
		var result strings.Builder
		root.SetOut(&result)
		root.SetArgs(append([]string{"-c", path}, args...))
		if err := root.ExecuteContext(t.Context()); (err == nil) != success {
			t.Fatalf("workflow command %v: %v",
				args,
				err)
		}

		return result.String()
	}
	for _, decision := range []string{"--deny", "--approve"} {
		if err := os.WriteFile(target, []byte("original"), 0600); err != nil {
			t.Fatal(err)
		}

		var pending workflow.Run
		if err := json.Unmarshal([]byte(invoke(false, "run", "edit")), &pending); err != nil || pending.Approval == nil || pending.State != "awaiting_approval" {
			t.Fatal("missing pending review", err)
		}

		digest := pending.Approval.Digest
		text := invoke(true, "runs", "show", pending.ID, "--output", "console")
		for _, expected := range []string{digest, "target.txt", "echo checked", "original", "approved", "Before SHA-256", "After SHA-256"} {
			if !strings.Contains(text, expected) {
				t.Fatal("missing review detail", expected)
			}
		}

		if preview := invoke(true, "runs", "resume", pending.ID, "--dry-run"); !strings.Contains(preview, digest) {
			t.Fatal("dry run omitted review")
		}

		invoke(false, "runs", "resume", pending.ID)
		invoke(false, "runs", "resume", pending.ID, "--approve", "wrong")
		invoke(false, "runs", "resume", pending.ID, "--approve", digest, "--dry-run")
		invoke(false, "runs", "resume", pending.ID, "--approve", digest, "--deny", digest)
		if data, err := os.ReadFile(target); err != nil || string(data) != "original" {
			t.Fatal("target changed before decision", err)
		}

		state, expected := "denied", "original"
		if decision == "--approve" {
			state, expected = "completed", "approved"
		}

		var decided workflow.Run
		if err := json.Unmarshal([]byte(invoke(true, "runs", "resume", pending.ID, decision, digest)), &decided); err != nil || decided.State != state || decided.ID != pending.ID {
			t.Fatal("unexpected decision", err, decided.State)
		}

		invoke(false, "runs", "resume", pending.ID, "--approve", digest)
		if data, err := os.ReadFile(target); err != nil || string(data) != expected {
			t.Fatal("wrong final target", err)
		}
	}
}

func hasAgentStages(text string) bool {
	data, err := codec.YAMLToJSON([]byte(text))
	var output struct {
		gateway.WorkflowDefinition
		Definition *gateway.WorkflowDefinition `json:"definition"`
	}
	if err != nil || json.Unmarshal(data, &output) != nil {
		return false
	}

	if output.Definition != nil {
		output.WorkflowDefinition = *output.Definition
	}

	return slices.EqualFunc(output.Steps, []string{"plan", "build", "execute", "synthesize"}, func(step gateway.WorkflowStep, kind string) bool {
		return step.Type == kind
	})
}

func TestLocalRuntimeCommand(t *testing.T) {
	config := gateway.DefaultConfig()
	m := config.Model(gateway.DefaultName)
	m.BaseURL, m.APIs = "http://127.0.0.1:32177/v1", []string{gateway.ChatAPI}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(dir, "test.yaml")
	model := filepath.Join(dir, "test.gguf")
	if err := os.WriteFile(model, []byte("GGUF"), 0600); err != nil {
		t.Fatal(err)
	}

	config.LocalRuntimes = &gateway.LocalRuntimePolicy{Budget: 32, Servers: map[string]gateway.LocalServer{
		gateway.DefaultName: {Kind: "llama-server", Memory: 16, Executable: filepath.Join(dir, "test"), SHA256: strings.Repeat("a", 64), GGUF: model, GGUFSHA256: strings.Repeat("b", 64)},
	}}
	if err := config.Save(path); err != nil {
		t.Fatal(err)
	}

	handler, err := gateway.New(config)
	if err != nil {
		t.Fatal(err)
	}

	defer handler.Close()
	server := httptest.NewUnstartedServer(nil)
	host := server.Listener.Addr().String()
	_, port, _ := net.SplitHostPort(host)
	web, key := console.New(host, path, handler, nil, nil, time.ParseDuration)
	server.Config.Handler = web
	server.Start()
	defer server.Close()
	const variable = "LLMGW_TEST_ADMIN_CONSOLE"
	invoke := func(token string) (string, error) {
		t.Setenv(variable, token)
		root := newRoot()
		var result strings.Builder
		root.SetOut(&result)
		root.SetArgs([]string{"-c", path, "models", "runtime", gateway.DefaultName, "status", "--web-port", port, "--console-key-env", variable})
		err := root.ExecuteContext(t.Context())
		return result.String(), err
	}
	if _, err := invoke("not-an-admin"); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatal("missing admin authentication", err)
	}
	if text, err := invoke(key); err != nil || !strings.Contains(text, `"fits":true`) || !strings.Contains(text, `"gguf_bytes":4`) {
		t.Fatal("runtime status", text, err)
	}
}

func TestLiveWorkflowCommands(t *testing.T) {
	t.Run("keyless", func(t *testing.T) { testLiveWorkflowCommands(t, false) })
	t.Run("keyed", func(t *testing.T) { testLiveWorkflowCommands(t, true) })
}

func testLiveWorkflowCommands(t *testing.T, keyed bool) {
	model := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		io.WriteString(out, `{"choices":[{"message":{"role":"assistant","content":"from mock"},"finish_reason":"stop"}]}`)
	}))
	defer model.Close()
	path := filepath.Join(t.TempDir(), "profile.yaml")
	config := gateway.DefaultConfig()
	config.Model(gateway.DefaultName).BaseURL = model.URL
	if err := json.Unmarshal([]byte(`{"answer":{
		"inputs":{"tier":{"type":"select","label":"Tier","default":"simple","options":[
			{"value":"simple","label":"Low"},{"value":"high","label":"High","pool":"complex"}]}},
		"steps":[{"name":"answer","type":"direct","pool_from":"tier"}]}}`), &config.Workflows); err != nil {
		t.Fatal(err)
	}
	var store *apikey.Store
	const listenerEnv = "LLMGW_TEST_WORKFLOW_LISTENER"
	if keyed {
		config.APIKeys = &apikey.Config{Vault: path + ".vault", UnlockFile: path + ".unlock"}
		if err := config.APIKeys.Init(nil); err != nil {
			t.Fatal(err)
		}

		var err error
		store, err = config.APIKeys.Open(nil)
		if err != nil {
			t.Fatal(err)
		}

		token, err := store.IssueFor("owner", "editor", time.Hour, false)
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv(listenerEnv, string(token))
	}

	if err := config.Save(path); err != nil {
		t.Fatal(err)
	}

	config, err := gateway.Load(path)
	if err != nil {
		t.Fatal(err)
	}

	handler, err := gateway.NewWithOptions(config, gateway.Options{Keys: store})
	if err != nil {
		t.Fatal(err)
	}
	defer handler.Close()
	server := httptest.NewUnstartedServer(nil)
	host := server.Listener.Addr().String()
	_, port, err := net.SplitHostPort(host)
	if err != nil {
		t.Fatal(err)
	}

	web, key := console.New(host, path, handler, store, config.APIKeys, time.ParseDuration)
	server.Config.Handler = web
	server.Start()
	defer server.Close()
	const variable = "LLMGW_TEST_SESSION"
	invoke := func(args ...string) (string, error) {
		root := newRoot()
		var result strings.Builder
		root.SetIn(strings.NewReader(""))
		root.SetOut(&result)
		root.SetArgs(append([]string{"-c", path, "workflows", "--live", "--web-port", port, "--console-key-env", variable}, args...))
		err := root.ExecuteContext(t.Context())
		return result.String(), err
	}
	t.Setenv(variable, "not-an-admin")
	if _, err := invoke(); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatal("expected console authentication", err)
	}

	t.Setenv(variable, key)
	if !chatManagementCommand("workflows") || chatManagementCommand("run") {
		t.Fatal("incorrect interactive workflow commands")
	}

	if text, err := invoke("show", "agent", "--definition"); err != nil || !hasAgentStages(text) || strings.Contains(text, "permissions") {
		t.Fatal("expected editable definition", err)
	}

	args := []string{"run", "answer", "a", "question"}
	if keyed {
		if _, err := invoke(args...); err == nil || !strings.Contains(err.Error(), "api-key-env") {
			t.Fatal("missing listener key accepted", err)
		}
		if text, err := invoke(append(args, "--api-key-name", "owner/editor")...); err != nil || !strings.Contains(text, "from mock") {
			t.Fatal("named run failed", err)
		}

		args = append(args, "--api-key-env", listenerEnv)
	}

	if text, err := invoke(args...); err != nil || !strings.Contains(text, "from mock") {
		t.Fatal("live run failed", text, err)
	}

	if text, err := invoke(append(args, "--input", "tier=high", "--output", "json")...); err != nil || !strings.Contains(text, `"tier":"high"`) {
		t.Fatal("workflow selection was not recorded", text, err)
	}

	if _, err := invoke(append(args, "--input", "tier=planner")...); err == nil {
		t.Fatal("undeclared workflow choice accepted")
	}

	if text, err := invoke("history"); err != nil || !strings.Contains(text, "persistent") {
		t.Fatal("missing history response", err)
	}

	if _, err := invoke("disable", "agent"); err != nil {
		t.Fatal(err)
	}

	if text, err := invoke("list"); err != nil || !strings.Contains(text, "disabled") {
		t.Fatal("missing disabled workflow", err)
	}
}

func TestKeyCommands(t *testing.T) {
	dir := t.TempDir()
	config := gateway.DefaultConfig()
	config.APIKeys = &apikey.Config{Vault: filepath.Join(dir, "keys"), UnlockFile: filepath.Join(dir, "secret"), DefaultDuration: "11d"}
	config.ExplicitDefaults = true
	path := filepath.Join(dir, "profile.yaml")
	if err := config.Save(path); err != nil {
		t.Fatal(err)
	}

	run := func(args ...string) string {
		t.Helper()
		root := newRoot()
		var result strings.Builder
		root.SetOut(&result)
		root.SetArgs(append([]string{"--config", path, "keys"}, args...))
		if err := root.ExecuteContext(t.Context()); err != nil {
			t.Fatal(err)
		}

		return strings.TrimSpace(result.String())
	}
	run("init")
	if version := run("version"); !strings.Contains(version, "Vault v2 (current)") {
		t.Fatalf("wrong initialized version: %s", version)
	}

	if result := run("upgrade"); !strings.Contains(result, "no changes") {
		t.Fatalf("unexpected upgrade result: %s", result)
	}

	if _, err := apikey.ParseLifetime("never"); err == nil {
		t.Fatal("never should not be accepted as a duration")
	}

	first := run("create", "alice", "--duration", "90d")
	run("create", "bob", "--duration", "forever")
	run("rekey", "file")
	listing := run("list")
	columns := strings.Join(strings.Fields(listing), " ")
	if !strings.HasPrefix(first, "llmgw_") || strings.Contains(listing, "llmgw_") || !strings.Contains(listing, "90d") || !strings.Contains(columns, "forever never active") {
		t.Fatal("unexpected list output")
	}

	if run("rotate", "alice") == first || run("list") != listing {
		t.Fatal("rotation should change only the token")
	}

	run("delete", "alice")
	if strings.Contains(run("list"), "alice") {
		t.Fatal("deleted name is still listed")
	}

	run("assign", "bob", "--user", "bob", "--name", "vscode")
	client := run("create", "vscode", "--user", "alice", "--duration", "7d")
	run("create", "laptop", "--user", "alice")
	owned := run("list", "--user", "alice")
	if !strings.Contains(owned, "USERNAME") || strings.Count(owned, "alice") != 2 || strings.Contains(owned, "bob") ||
		!strings.Contains(owned, "7d") || !strings.Contains(owned, "11d") || !strings.Contains(owned, "laptop") || strings.Contains(owned, client) {
		t.Fatal("incorrect filtered admin key list")
	}

	if run("rotate", "vscode", "--user", "alice") == client || run("list", "--user", "alice") != owned {
		t.Fatal("namespaced CLI rotation changed metadata or retained the token")
	}

	run("delete", "vscode", "--user", "alice")
	if strings.Contains(run("list", "--user", "alice"), "vscode") || !strings.Contains(run("list", "--user", "bob"), "vscode") {
		t.Fatal("namespaced deletion affected the wrong user")
	}
}

func TestPreviousVaultCLI(t *testing.T) {
	previous := os.Getenv("LLMGW_TEST_V1_EXE")
	if previous == "" {
		t.Skip("set LLMGW_TEST_V1_EXE to a gateway using vault v1")
	}

	dir := t.TempDir()
	config := gateway.DefaultConfig()
	config.APIKeys = &apikey.Config{Vault: filepath.Join(dir, "keys"), UnlockFile: filepath.Join(dir, "unlock")}
	path := filepath.Join(dir, "profile.yaml")
	if err := config.Save(path); err != nil {
		t.Fatal(err)
	}

	old := func(args ...string) *exec.Cmd {
		return exec.CommandContext(t.Context(), previous, append([]string{"-c", path, "keys"}, args...)...)
	}
	if err := old("init").Run(); err != nil {
		t.Fatal(err)
	}

	if version, err := config.APIKeys.Version(); err != nil || version != 1 {
		t.Fatal("expected a v1 executable")
	}

	token, err := old("create", "example", "--duration", "never").Output()
	if err != nil {
		t.Fatal(err)
	}

	defer clear(token)
	root := newRoot()
	root.SetArgs([]string{"-c", path, "keys", "upgrade"})
	root.SetOut(io.Discard)
	if err := root.ExecuteContext(t.Context()); err != nil {
		t.Fatal(err)
	}

	if err := old("delete", "example").Run(); err == nil {
		t.Fatal("previous gateway deleted a v2 key")
	}

	store, err := config.APIKeys.Open(nil)
	if err != nil {
		t.Fatal(err)
	}

	if entry, err := store.Authenticate(strings.TrimSpace(string(token))); err != nil || entry.Name != "example" {
		t.Fatal("original token did not survive the upgrade")
	}
}

func TestOllamaNoPrune(t *testing.T) {
	t.Setenv("OLLAMA_NOPRUNE", "0")
	cmd := ollamaCommand(t.Context(), gateway.Runtime{}, "serve")
	if !slices.Contains(cmd.Environ(), "OLLAMA_NOPRUNE=1") {
		t.Fatal("Ollama child must override inherited OLLAMA_NOPRUNE=0")
	}

	if os.Getenv("OLLAMA_NOPRUNE") != "0" {
		t.Fatal("Ollama command changed the parent environment")
	}
}

func TestOllamaProbeCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		cancel()
		<-req.Context().Done()
	}))
	defer server.Close()

	config := gateway.DefaultConfig()
	config.Runtime.OllamaPort = uint16(server.Listener.Addr().(*net.TCPAddr).Port)
	config.Models[0].BaseURL = server.URL + "/v1"
	application := app{reuseOllamaOnly: true}
	if _, err := application.startOllama(ctx, config); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation during readiness probe, got %v", err)
	}
}

func sessionClientFixture(t *testing.T, worker string) (gateway.Config, gateway.Options, string) {
	t.Helper()
	dir := t.TempDir()
	config := gateway.DefaultConfig()
	config.Runtime.WorkflowDirectory = dir
	config.Classification.Categories = map[string]gateway.Label{}
	config.Model("classifier").BaseURL = worker + "/classify"
	config.Model(gateway.DefaultName).BaseURL = worker + "/answer"
	config.APIKeys = &apikey.Config{Vault: filepath.Join(dir, "keys"), UnlockFile: filepath.Join(dir, "listener.unlock")}
	config.AssistantVault = &apikey.Config{Vault: filepath.Join(dir, "data"), UnlockFile: filepath.Join(dir, "assistant.unlock")}
	config.ListenerAccess = &gateway.ListenerAccess{Users: map[string][]string{"alice": {"sessions:read", "sessions:write", "sessions:detach", "chat"}}}
	config.Sessions = &gateway.SessionPolicy{IdleTTL: units.Duration(time.Hour), QuotaBytes: 8192, MaxDetached: 1}
	if err := config.APIKeys.Init(nil); err != nil {
		t.Fatal(err)
	}

	keys, err := config.APIKeys.Open(nil)
	if err != nil {
		t.Fatal(err)
	}

	key, err := keys.IssueFor("alice", "terminal", 0, false)
	if err != nil {
		t.Fatal(err)
	}

	if err := config.AssistantVault.InitAssistant(nil); err != nil {
		t.Fatal(err)
	}

	store, err := config.AssistantVault.OpenAssistant(nil)
	if err != nil || config.Sessions.Initialize(store) != nil {
		t.Fatal("assistant fixture unavailable")
	}

	return config, gateway.Options{Keys: keys, Assistant: store}, string(key)
}

func TestServeWebChat(t *testing.T) {
	worker := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		if strings.HasPrefix(req.URL.Path, "/classify/") {
			io.WriteString(out, `{"choices":[{"message":{"content":"{\"workload\":\"simple\"}"}}]}`)
			return
		}

		io.WriteString(out, `{"choices":[{"message":{"role":"assistant","content":"Synthetic answer"},"finish_reason":"stop"}]}`)
	}))
	defer worker.Close()
	config, _, key := sessionClientFixture(t, worker.URL)
	reserve := func() net.Listener {
		t.Helper()
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}

		return listener
	}
	native, browser := reserve(), reserve()
	defer browser.Close()
	config.Listen = native.Addr().String()
	native.Close()
	config.ListenerAccess.Users["alice"] = append(config.ListenerAccess.Users["alice"], "webchat:login")
	config.Sessions.WebChat = &gateway.WebChatPolicy{
		Listen: browser.Addr().String(), CodeTTL: units.Duration(time.Minute), GrantTTL: units.Duration(time.Hour), MaxCodes: 3, MaxGrants: 4,
	}
	path := filepath.Join(t.TempDir(), "profile.yaml")
	if err := config.Save(path); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	serve := func(output io.Writer) error {
		root := newRoot()
		root.SetErr(output)
		root.SetOut(io.Discard)
		root.SetArgs([]string{"--config", path, "serve", "--quiet"})
		return root.ExecuteContext(ctx)
	}
	if err := serve(io.Discard); err == nil || !strings.Contains(err.Error(), "listen for WebChat") {
		t.Fatalf("occupied WebChat port: %v", err)
	}

	browser.Close()
	reader, writer := io.Pipe()
	defer reader.Close()
	done := make(chan error, 1)
	go func() {
		done <- serve(writer)
		writer.Close()
	}()
	base := "http://" + config.Sessions.WebChat.Listen + "/"
	lines := bufio.NewScanner(reader)
	var announced, serving bool
	for lines.Scan() {
		if lines.Text() == "WebChat: "+base {
			announced = true
		}

		if strings.HasPrefix(lines.Text(), "Serving ") {
			serving = true
			break
		}
	}

	if !announced || !serving {
		t.Fatal("listeners not announced")
	}

	go io.Copy(io.Discard, reader)
	const variable = "LLMGW_TEST_WEBCHAT"
	t.Setenv(variable, key)
	application := new(app)
	root := application.root()
	var receipt strings.Builder
	root.SetOut(&receipt)
	root.SetErr(io.Discard)
	root.SetArgs([]string{"webchat", "--listen", config.Listen, "--api-key-env", variable})
	if err := root.ExecuteContext(ctx); err != nil || application.path != "" || strings.Contains(receipt.String(), key) {
		t.Fatalf("profile-free webchat: %v", err)
	}

	fields := strings.Split(strings.TrimSpace(receipt.String()), "\n")
	if len(fields) != 3 || fields[0] != "WebChat: "+base || !strings.HasPrefix(fields[2], "Expires: ") {
		t.Fatal("unexpected sign-in receipt")
	}

	code := strings.TrimPrefix(fields[1], "One-time code: ")
	for asset, status := range map[string]int{
		"": 200, "webchat.js": 200, "webchat.css": 200, "conversation.js": 200, "vendor.js": 200, "manrope.woff2": 200, "theme.js": 200,
		"app.js": 404, "index.html": 404, "api/profile": 404, "v1/login": 200,
	} {
		method := http.MethodGet
		if asset == "v1/login" {
			method = http.MethodPost
		}

		req, err := http.NewRequestWithContext(ctx, method, base+asset, nil)
		if err != nil {
			t.Fatal(err)
		}

		if method == http.MethodPost {
			req.Header.Set("Origin", strings.TrimSuffix(base, "/"))
			req.Header.Set("Authorization", "Code "+code)
		}

		response, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}

		data, err := io.ReadAll(response.Body)
		response.Body.Close()
		if err != nil || response.StatusCode != status || len(data) == 0 || response.Header.Get("Cache-Control") != "no-store" ||
			!strings.Contains(response.Header.Get("Content-Security-Policy"), "frame-ancestors 'none'") ||
			asset == "" && (!strings.Contains(string(data), `src="/webchat.js"`) || !strings.Contains(string(data), `src="/theme.js"`) ||
				!strings.Contains(string(data), `value="system" aria-label="System" checked`)) {
			t.Fatalf("WebChat /%s: HTTP %d or invalid content", asset, response.StatusCode)
		}
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	for _, address := range []string{config.Listen, config.Sessions.WebChat.Listen} {
		probe, err := net.Listen("tcp", address)
		if err != nil {
			t.Fatal("gateway retained a listener:", err)
		}

		probe.Close()
	}
}

func TestServeLifecycle(t *testing.T) {
	t.Run("--web", func(t *testing.T) {
		testServeLifecycle(t, "--web", t.TempDir(), true)
	})
	t.Run("--console-only", func(t *testing.T) {
		testServeLifecycle(t, "--console-only", "", false)
	})
	t.Run("override", func(t *testing.T) {
		testServeLifecycle(t, "--console-only", filepath.Join(t.TempDir(), "missing"), true, "--workflow-dir", t.TempDir())
	})
	t.Run("disable", func(t *testing.T) {
		testServeLifecycle(t, "--console-only", t.TempDir(), false, "--workflow-dir=")
	})
}

func testServeLifecycle(t *testing.T, mode, directory string, workflows bool, flags ...string) {
	dir := t.TempDir()
	config := gateway.DefaultConfig()
	config.Runtime.WorkflowDirectory = dir
	if directory != "" {
		config.Admin = &adminauth.Config{Mode: adminauth.Ephemeral, WorkflowDirectory: directory}
	}

	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	config.Listen = listener.Addr().String()
	listener.Close()
	for index := range config.Models {
		config.Models[index].BaseURL = "http://127.0.0.1:1/v1"
	}

	config.APIKeys = &apikey.Config{Vault: filepath.Join(dir, "keys"), UnlockFile: filepath.Join(dir, "unlock")}
	if err := config.APIKeys.Init(nil); err != nil {
		t.Fatal(err)
	}

	config.PlannerCache = config.PlannerCache.WithDefaults()
	config.PlannerCache.Persistent, config.PlannerCache.Directory = new(true), dir
	config.Pools = append(config.Pools, gateway.PoolConfig{Name: "planner", Members: []gateway.Member{{Model: gateway.DefaultName}}})
	path := filepath.Join(dir, "profile.yaml")
	if err := config.Save(path); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	root := newRoot()
	reader, writer := io.Pipe()
	defer reader.Close()
	root.SetIn(strings.NewReader(""))
	root.SetErr(writer)
	args := []string{"--config", path, "serve", mode, "--web-port", "0"}
	root.SetArgs(append(args, flags...))
	done := make(chan error, 1)
	go func() {
		done <- root.ExecuteContext(ctx)
		writer.Close()
	}()

	lines := bufio.NewScanner(reader)
	var host, key string
	sequence := []string{"restart", "stop", "start", "exit"}
	if mode == "--console-only" {
		sequence = append([]string{"start"}, sequence...)
	}

	var actions int
	for lines.Scan() {
		line := lines.Text()
		switch {
		case strings.HasPrefix(line, "Console: "):
			host = strings.TrimPrefix(line, "Console: ")
		case strings.HasPrefix(line, "Temporary console key: "):
			if key != "" {
				t.Fatal("console unexpectedly restarted")
			}

			key = strings.TrimPrefix(line, "Temporary console key: ")
		case strings.HasPrefix(line, "Gateway unavailable:"):
			t.Fatal(line)
		case strings.HasPrefix(line, "Serving "), strings.HasPrefix(line, "Gateway stopped."):
			if key == "" || host == "" || actions >= len(sequence) {
				t.Fatal("unexpected console lifecycle")
			}

			action := sequence[actions]
			if action == "exit" {
				actions++
				cancel()
				continue
			}
			if action == "start" {
				probe, err := net.Listen("tcp", config.Listen)
				if err != nil {
					t.Fatal("stopped gateway held its port:", err)
				}

				probe.Close()
			}

			if action == "restart" {
				status, err := http.NewRequestWithContext(ctx, http.MethodGet, host+"api/status", nil)
				if err != nil {
					t.Fatal(err)
				}

				status.Header.Set("Authorization", "Bearer "+key)
				response, err := http.DefaultClient.Do(status)
				if err != nil {
					t.Fatal(err)
				}

				var state struct {
					Workflows bool `json:"workflows"`
				}
				err = json.NewDecoder(response.Body).Decode(&state)
				response.Body.Close()
				if err != nil || response.StatusCode != http.StatusOK || state.Workflows != workflows {
					t.Fatalf("console status: %d, workflows=%t, %v",
						response.StatusCode,
						state.Workflows,
						err)
				}

				if err := os.Rename(path, path+".offline"); err != nil {
					t.Fatal(err)
				}

				check, err := http.NewRequestWithContext(ctx, http.MethodPost, host+"api/restart", nil)
				if err != nil {
					t.Fatal(err)
				}

				check.Header.Set("Authorization", "Bearer "+key)
				rejected, err := http.DefaultClient.Do(check)
				if err != nil {
					t.Fatal(err)
				}

				rejected.Body.Close()
				if rejected.StatusCode != http.StatusConflict {
					t.Fatal("accepted a restart without a readable profile")
				}

				if mode == "--web" {
					changed := config
					changed.Runtime.WorkflowTeam = "another-team"
					if err := changed.Save(path); err != nil {
						t.Fatal(err)
					}

					rejected, err = http.DefaultClient.Do(check)
					if err != nil {
						t.Fatal(err)
					}

					rejected.Body.Close()
					if rejected.StatusCode != http.StatusConflict {
						t.Fatal("accepted an inference-only restart with a changed console team")
					}
				}

				if err := os.Rename(path+".offline", path); err != nil {
					t.Fatal(err)
				}
			}

			req, err := http.NewRequestWithContext(ctx, http.MethodPost, host+"api/"+action, nil)
			if err != nil {
				t.Fatal(err)
			}

			req.Header.Set("Authorization", "Bearer "+key)
			response, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}

			response.Body.Close()
			if response.StatusCode != http.StatusAccepted {
				t.Fatalf("%s: %d", action, response.StatusCode)
			}

			actions++
		}
	}

	if err := <-done; err != nil || actions != len(sequence) {
		t.Fatalf("serve lifecycle after %d actions: %v", actions, err)
	}
}

func TestMemoryListenerClose(t *testing.T) {
	listener := newMemoryListener(t.Context())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := listener.dial(ctx, "tcp", "unused"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled dial: %v", err)
	}

	accepted := make(chan error, 1)
	go func() {
		_, err := listener.Accept()
		accepted <- err
	}()
	listener.Close()
	if err := <-accepted; !errors.Is(err, net.ErrClosed) {
		t.Fatalf("accept after close: %v", err)
	}

	if _, err := listener.dial(t.Context(), "tcp", "unused"); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("dial after close: %v", err)
	}
}

func TestCLIInMemory(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	address := listener.Addr().String()
	listener.Close()
	received := make(chan struct{})
	worker := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		if strings.HasPrefix(req.URL.Path, "/classify/") {
			io.WriteString(out, `{"choices":[{"message":{"content":"{\"workload\":\"simple\"}"}}]}`)
			return
		}

		probe, err := net.Listen("tcp4", address)
		if err != nil {
			t.Errorf("CLI occupied the gateway port during inference: %v", err)
		} else {
			probe.Close()
		}

		out.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(out, `data: {"choices":[{"delta":{"content":"local"}}]}`+"\n\n")
		if err := http.NewResponseController(out).Flush(); err != nil {
			t.Error(err)
		}

		select {
		case <-received:
		case <-time.After(5 * time.Second):
			t.Error("first chunk did not reach the CLI before stream completion")
		}

		io.WriteString(out, "data: [DONE]\n\n")
	}))
	defer worker.Close()

	config := gateway.DefaultConfig()
	config.Listen = address
	config.Classification.Categories = map[string]gateway.Label{}
	config.Model("classifier").BaseURL = worker.URL + "/classify"
	config.Model(gateway.DefaultName).BaseURL = worker.URL + "/answer"
	path := filepath.Join(t.TempDir(), "profile.json")
	if err := config.Save(path); err != nil {
		t.Fatal(err)
	}

	reader, writer := io.Pipe()
	defer reader.Close()
	root := newRoot()
	root.SetArgs([]string{"--config", path, "cli", "hello"})
	root.SetOut(writer)
	go func() { writer.CloseWithError(root.ExecuteContext(t.Context())) }()
	chunk := make([]byte, len("local"))
	if _, err := io.ReadFull(reader, chunk); err != nil {
		t.Fatal(err)
	}

	close(received)
	rest, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}

	if result := string(chunk) + string(rest); result != "local\n" {
		t.Errorf("unexpected local reply: %q", result)
	}
}

func TestAuthenticatedCLI(t *testing.T) {
	dir := t.TempDir()
	config := gateway.DefaultConfig()
	config.APIKeys = &apikey.Config{Vault: filepath.Join(dir, "keys"), UnlockFile: filepath.Join(dir, "unlock")}
	if err := config.APIKeys.Init(nil); err != nil {
		t.Fatal(err)
	}

	store, err := config.APIKeys.Open(nil)
	if err != nil {
		t.Fatal(err)
	}

	token, err := store.Issue("cli", 0, false)
	if err != nil {
		t.Fatal(err)
	}

	clientFile := filepath.Join(dir, "client")
	if err := os.WriteFile(clientFile, token, 0600); err != nil {
		t.Fatal(err)
	}

	worker := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Authorization") != "" {
			t.Error("listener token reached upstream")
		}

		if strings.HasPrefix(req.URL.Path, "/classify/") {
			io.WriteString(out, `{"choices":[{"message":{"content":"{\"workload\":\"simple\"}"}}]}`)
			return
		}

		out.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(out, `data: {"choices":[{"delta":{"content":"ok"}}]}`+"\n\ndata: [DONE]\n\n")
	}))
	defer worker.Close()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	config.Listen = listener.Addr().String()
	listener.Close()
	config.Classification.Categories = map[string]gateway.Label{}
	config.Model("classifier").BaseURL = worker.URL + "/classify"
	config.Model(gateway.DefaultName).BaseURL = worker.URL + "/answer"
	path := filepath.Join(dir, "profile.json")
	if err := config.Save(path); err != nil {
		t.Fatal(err)
	}

	chat := func() (string, error) {
		root := newRoot()
		root.SetArgs([]string{"--config", path, "cli", "--api-key-file", clientFile, "hello"})
		var result strings.Builder
		root.SetOut(&result)
		err := root.ExecuteContext(t.Context())
		return result.String(), err
	}
	if answer, err := chat(); err != nil || answer != "ok\n" {
		t.Fatalf("in-memory authentication failed: %v", err)
	}

	const tokenEnv = "LLMGW_TEST_STATUS_TOKEN"
	t.Setenv(tokenEnv, string(token))
	checkAttached := func() {
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		ready := make(chan struct{})
		application := &app{ready: func() { close(ready) }}
		server := application.root()
		server.SetArgs([]string{"--config", path, "serve", "--quiet"})
		server.SetErr(io.Discard)
		done := make(chan error, 1)
		go func() { done <- server.ExecuteContext(ctx) }()
		select {
		case <-ready:
		case err := <-done:
			t.Fatalf("service exited before startup: %v", err)
		case <-ctx.Done():
			t.Fatalf("waiting for service startup: %v", ctx.Err())
		}

		defer func() {
			cancel()
			if err := <-done; err != nil {
				t.Error(err)
			}
		}()

		status := newRoot()
		status.SetArgs([]string{"status", "--watch", "0s", "-c", path, "--api-key-env", tokenEnv, "--json"})
		var snapshot strings.Builder
		status.SetOut(&snapshot)
		status.SetErr(&snapshot)
		if err := status.ExecuteContext(ctx); err != nil || !strings.Contains(snapshot.String(), `"completed"`) || strings.Contains(snapshot.String(), string(token)) {
			t.Fatalf("environment-authenticated status failed: %v", err)
		}

		if answer, err := chat(); err != nil || answer != "ok\n" {
			t.Fatalf("client did not attach: %v", err)
		}

		if err := store.Delete("cli"); err != nil {
			t.Fatal(err)
		}

		if _, err := chat(); err == nil || !strings.Contains(err.Error(), "cannot attach") {
			t.Fatalf("expected rejection by running gateway: %v", err)
		}
	}
	checkAttached()

	if _, err := chat(); err == nil || !strings.Contains(err.Error(), "401 Unauthorized") {
		t.Fatalf("expected in-memory rejection of revoked key: %v", err)
	}
}

func TestNPUHardware(t *testing.T) {
	dir := os.Getenv("LLMGW_TEST_XDNA1_BIN")
	if dir == "" {
		t.Skip("set LLMGW_TEST_XDNA1_BIN to exercise managed and standalone XDNA1")
	}

	listen := func() net.Listener {
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}

		return listener
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	worker := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		out.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(out, `data: {"choices":[{"delta":{"content":"local answer"},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
	}))
	defer worker.Close()
	config := gateway.DefaultConfig()
	listener := listen()
	config.Listen = listener.Addr().String()
	listener.Close()
	config.Model(gateway.DefaultName).BaseURL = worker.URL
	path := filepath.Join(t.TempDir(), "test.yaml")
	if err := config.Save(path); err != nil {
		t.Fatal(err)
	}

	before, _ := os.ReadFile(path)
	root := newRoot()
	var result strings.Builder
	root.SetOut(&result)
	root.SetErr(io.Discard)
	root.SetArgs([]string{"--config", path, "cli", "--classifier-npu", "xdna1", "--npu-bin", dir, "What does CPU stand for?"})
	if err := root.ExecuteContext(ctx); err != nil {
		t.Fatal(err)
	}

	after, err := os.ReadFile(path)
	if err != nil || string(before) != string(after) || !strings.Contains(result.String(), "local answer") {
		t.Fatal("managed classification failed or changed the source profile")
	}

	t.Run("attach", func(t *testing.T) {
		classifier := config.Model("classifier")
		classifier.BaseURL = ""
		classifier.NPU = &npu.Config{Backend: npu.XDNA1, BinDir: dir}
		managedPath := filepath.Join(t.TempDir(), "managed.yaml")
		if err := config.Save(managedPath); err != nil {
			t.Fatal(err)
		}

		serverCtx, stop := context.WithCancel(ctx)
		status, log := io.Pipe()
		server := newRoot()
		server.SetArgs([]string{"--config", managedPath, "serve", "--quiet"})
		server.SetErr(log)
		finished := make(chan error, 1)
		go func() {
			finished <- server.ExecuteContext(serverCtx)
			log.Close()
		}()
		defer func() {
			stop()
			status.Close()
			if err := <-finished; err != nil {
				t.Error(err)
			}
		}()

		lines := bufio.NewScanner(status)
		var ready, dispatched bool
		for lines.Scan() {
			if strings.Contains(lines.Text(), "NPU dispatch verified") {
				dispatched = true
			}

			if strings.HasPrefix(lines.Text(), "Serving ") {
				ready = true
				break
			}
		}

		if err := lines.Err(); err != nil {
			t.Fatalf("read managed worker startup: %v", err)
		}

		if !ready || !dispatched {
			t.Fatal("managed server did not start a verified worker")
		}

		go io.Copy(io.Discard, status)
		var output, diagnostics strings.Builder
		client := newRoot()
		client.SetArgs([]string{"--config", managedPath, "cli", "What does CPU stand for?"})
		client.SetOut(&output)
		client.SetErr(&diagnostics)
		if err := client.ExecuteContext(ctx); err != nil {
			t.Fatal(err)
		}

		if !strings.Contains(output.String(), "local answer") || strings.Contains(diagnostics.String(), "NPU dispatch") {
			t.Fatal("CLI did not reuse the running managed classifier")
		}
	})

	listener = listen()
	defer listener.Close()
	cmd := npuCommand()
	cmd.SetContext(ctx)
	cmd.SetErr(io.Discard)
	done := make(chan error, 1)
	go func() {
		done <- serveNPU(cmd, listener, npu.Config{Backend: npu.XDNA1, BinDir: dir}, "qwen2.5:0.5b", 16, gateway.Runtime{}.WithDefaults())
	}()
	body := `{"model":"qwen2.5:0.5b","prompt":"Calculate 4 + 5. Reply only with digits.","stream":false,"options":{"temperature":0}}`
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+listener.Addr().String()+"/api/generate", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}

	response, err := chatClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}

	defer response.Body.Close()
	var answer struct {
		Done     bool
		Response string
	}
	if json.NewDecoder(response.Body).Decode(&answer) != nil || !answer.Done || strings.TrimSpace(answer.Response) != "9" {
		t.Errorf("standalone NPU generation failed: HTTP %d", response.StatusCode)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestNPUCommand(t *testing.T) {
	for _, test := range []struct{ args, want string }{
		{"xdna1 tiny:latest", "prompt or --serve"},
		{"xdna1 tiny:latest -n 2Ki", "prompt or --serve"},
		{"xdna1 tiny:latest -n 2KB", "--tokens"},
		{"xdna2 tiny:latest --serve 0", "port"},
		{"intel tiny:latest --serve=65536", "port"},
		{"snapdragon tiny:latest hello --serve=11435", "cannot combine"},
		{"other tiny:latest hello", "backend"},
		{"xdna1 tiny:latest hello -n 0", "positive"},
	} {
		root := newRoot()
		root.SetArgs(append([]string{"npu"}, strings.Fields(test.args)...))
		if err := root.Execute(); err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("%s: expected %q, got %v", test.args, test.want, err)
		}
	}
}

func TestClassifierOverride(t *testing.T) {
	for _, name := range []string{"serve", "cli"} {
		cmd, _, err := newRoot().Find([]string{name})
		if err != nil {
			t.Fatal(err)
		}

		config := gateway.DefaultConfig()
		if err := cmd.ParseFlags([]string{"--classifier-npu", "xdna1"}); err != nil {
			t.Fatal(err)
		}

		if err := cmd.ValidateFlagGroups(); err != nil {
			t.Fatal(err)
		}

		if err := overrideClassifier(cmd, &config); err != nil {
			t.Fatal(err)
		}

		model := config.Model("classifier")
		if model.BaseURL != "" || model.NPU == nil || model.NPU.Backend != npu.XDNA1 || model.NPU.BinDir != "" {
			t.Fatal("invalid runtime-only override")
		}
	}

	cmd := new(app).serve()
	if err := cmd.ParseFlags([]string{"--npu-bin", t.TempDir()}); err != nil {
		t.Fatal(err)
	}

	config := gateway.DefaultConfig()
	if overrideClassifier(cmd, &config) == nil || config.Model("classifier").NPU != nil {
		t.Fatal("a bin directory alone must not select an NPU")
	}
}

func TestManagedClassifier(t *testing.T) {
	config := gateway.DefaultConfig()
	classifier := config.Model("classifier")
	classifier.BaseURL = ""
	classifier.NPU = &npu.Config{Backend: npu.XDNA1, BinDir: t.TempDir(), ContextTokens: 4096}
	for _, explicit := range []bool{false, true} {
		config.ExplicitDefaults = explicit
		for _, ext := range []string{".yaml", ".json"} {
			path := filepath.Join(t.TempDir(), "npu"+ext)
			if err := config.Save(path); err != nil {
				t.Fatal(err)
			}

			loaded, err := gateway.Load(path)
			want := classifier.NPU
			if explicit && ext == ".json" {
				want = new(classifier.NPU.WithDefaults())
			}

			if err != nil || !reflect.DeepEqual(loaded.Model("classifier").NPU, want) || !slices.Equal(ollamaModels(loaded), []string{"qwen2.5:3b"}) {
				t.Fatalf("lost NPU settings or attempted Ollama provisioning: %v", err)
			}
		}
	}

	if _, err := gateway.New(config); err == nil {
		t.Fatal("missing managed service was not rejected")
	}

	classifier.BaseURL = gateway.OllamaURL
	if config.Validate() == nil {
		t.Fatal("accepted both local NPU and HTTP URL")
	}

	classifier.BaseURL = ""
	classifier.Remote = true
	if config.Validate() == nil {
		t.Fatal("accepted a remote NPU classifier")
	}

	classifier.Remote = false
	classifier.KeyEnv = "UNUSED"
	if config.Validate() == nil {
		t.Fatal("accepted credentials for a private NPU")
	}

	classifier.KeyEnv = ""
	answer := config.Model(gateway.DefaultName)
	answer.BaseURL, answer.NPU = "", classifier.NPU
	if config.Validate() == nil {
		t.Fatal("accepted an NPU classifier in an answer pool")
	}
}

func TestManagedClassifierMembership(t *testing.T) {
	for _, name := range []string{"exceptional", "standard", "classification"} {
		config := gateway.DefaultConfig()
		model := *config.Model("classifier")
		model.Name, model.BaseURL = "managed", ""
		model.NPU = &npu.Config{Backend: npu.Intel}
		config.Models = append(config.Models, model)
		group := config.Pool(name)
		if name == "classification" {
			group.Members = append(group.Members, gateway.Member{Model: model.Name, Disabled: true})
			if _, err := gateway.New(config); err != nil {
				t.Fatalf("disabled classifier should not require a service: %v", err)
			}

			continue
		}

		group.Classifications = []gateway.Workload{}
		group.Members = []gateway.Member{{Model: model.Name}}
		if err := config.Validate(); err == nil || !strings.Contains(err.Error(), "require the classification pool") {
			t.Fatalf("missing NPU role check for %s: %v", name, err)
		}
	}
}

func TestSetupWeb(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wizard.yaml")
	for _, existing := range []bool{false, true} {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		opened := make(chan string, 1)
		application := &app{openBrowser: func(address string) error {
			opened <- address
			return errors.New("no browser")
		}}
		var output strings.Builder
		root := application.root()
		root.SetOut(&output)
		root.SetErr(&output)
		root.SetArgs([]string{"-c", path, "setup", "--web"})
		done := make(chan error, 1)
		go func() { done <- root.ExecuteContext(ctx) }()

		var address string
		select {
		case address = <-opened:
		case err := <-done:
			t.Fatalf("setup exited before opening the browser: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}

		base, key, ok := strings.Cut(address, "#")
		if !ok || key == "" || !strings.HasPrefix(base, "http://127.0.0.1:") {
			t.Fatal("expected a private loopback URL")
		}

		var version string
		request := func(method, route, body, token string, status int) string {
			t.Helper()
			req, err := http.NewRequestWithContext(ctx, method, base+route, strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}

			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("If-Match", version)
			response, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}

			defer response.Body.Close()
			data, err := io.ReadAll(response.Body)
			if err != nil || response.StatusCode != status {
				t.Fatalf("%s returned %d: %s (%v)", route, response.StatusCode, data, err)
			}

			version = response.Header.Get("ETag")
			return string(data)
		}
		page := request("GET", "", "", "", http.StatusOK)
		if !strings.Contains(page, "/wizard.js") || strings.Contains(page, "/app.js") {
			t.Fatal("expected only the setup interface")
		}

		theme := strings.Index(page, `src="/theme.js"`)
		if theme < 0 || theme > strings.Index(page, `href="/style.css"`) || !strings.Contains(page, `id="theme"`) {
			t.Fatal("setup must apply the theme before loading styles and offer the theme selector")
		}

		request("GET", "theme.js", "", "", http.StatusOK)
		request("GET", "vendor.js", "", "", http.StatusOK)
		request("GET", "api/profile", "", key, http.StatusNotFound)
		request("POST", "api/setup", "{}", "wrong", http.StatusUnauthorized)
		first := request("POST", "api/setup", "{}", key, http.StatusOK)
		if existing {
			if !strings.Contains(first, `"id":"action"`) {
				t.Fatal("missing existing profile choices")
			}

			request("POST", "api/setup", `{"cancel":true}`, key, http.StatusOK)
		} else {
			if !strings.Contains(first, `"id":"mode"`) {
				t.Fatal("missing quick/full selection")
			}

			const confirmed = `{"answers":[{"id":"mode","value":"quick"},{"id":"source","value":"keep"},{"id":"mapping","value":"speed"},{"id":"confirm","value":"yes"}`
			format := request("POST", "api/setup", confirmed+`]}`, key, http.StatusOK)
			if !strings.Contains(format, `"id":"format"`) || !strings.Contains(format, `"default":"yaml"`) {
				t.Fatal("expected a YAML-first format choice before saving")
			}

			request("POST", "api/setup", confirmed+`,{"id":"format","value":"yaml"}]}`, key, http.StatusOK)
		}

		if err := <-done; err != nil {
			t.Fatal(err)
		}

		if !strings.Contains(output.String(), address) || existing != strings.Contains(output.String(), "Setup canceled") {
			t.Fatal("missing fallback URL or incorrect setup outcome")
		}

		config, err := gateway.Load(path)
		if err != nil || config.Pool("standard").Strategy != "fastest" {
			t.Fatalf("expected the saved mapping: %v", err)
		}
	}
}

func TestSetupProfileFormat(t *testing.T) {
	dir := t.TempDir()
	yamlPath := filepath.Join(dir, "config.yaml")
	jsonPath := filepath.Join(dir, "config.json")
	run := func(want, input string) (string, error) {
		t.Helper()
		path, err := defaultProfile(dir)
		if err != nil || path != want {
			t.Fatalf("expected to discover %s, got %s: %v", want, path, err)
		}

		var out strings.Builder
		root := newRoot()
		root.SetIn(strings.NewReader(input))
		root.SetOut(&out)
		root.SetArgs([]string{"-c", path, "setup"})
		err = root.Execute()
		return out.String(), err
	}
	const confirmed = "quick\nkeep\ncost\nyes\n"
	if text, err := run(yamlPath, confirmed); err != nil || !strings.Contains(text, "canceled") {
		t.Fatalf("EOF at the format choice must cancel: %s (%v)", text, err)
	}

	if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
		t.Fatal("saved before the format choice")
	}

	if text, err := run(yamlPath, confirmed+"json\n"); err != nil || !strings.Contains(text, "Configuration: "+jsonPath) {
		t.Fatalf("expected JSON output: %s (%v)", text, err)
	}

	if text, err := run(jsonPath, "edit\nquick\nkeep\nkeep\nyes\n\n"); err != nil || !strings.Contains(text, "[existing]") {
		t.Fatalf("edit should default to existing format: %s (%v)", text, err)
	}

	original, err := os.ReadFile(jsonPath)
	if err != nil || !json.Valid(original) {
		t.Fatalf("expected the original JSON profile: %v", err)
	}

	if text, err := run(jsonPath, "repair\nyes\nyaml\n"); err != nil || !strings.Contains(text, "Configuration: "+yamlPath) {
		t.Fatalf("expected migration to YAML: %s (%v)", text, err)
	}

	data, err := os.ReadFile(yamlPath)
	if err != nil || json.Valid(data) || !strings.Contains(string(data), "listen:") {
		t.Fatalf("expected YAML output: %v", err)
	}

	if _, err := os.Stat(jsonPath); !os.IsNotExist(err) {
		t.Fatal("old JSON file still active after migration")
	}

	if err := os.WriteFile(jsonPath, original, 0600); err != nil {
		t.Fatal(err)
	}

	if _, err := run(yamlPath, "repair\nyes\njson\n"); !errors.Is(err, os.ErrExist) {
		t.Fatalf("expected destination collision: %v", err)
	}

	for path, want := range map[string][]byte{yamlPath: data, jsonPath: original} {
		if got, err := os.ReadFile(path); err != nil || !slices.Equal(got, want) {
			t.Fatalf("collision changed %s: %v", path, err)
		}
	}
}

func TestGuidedSetup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	run := func(input string) string {
		t.Helper()
		var out strings.Builder
		root := newRoot()
		root.SetIn(strings.NewReader(input))
		root.SetOut(&out)
		root.SetArgs([]string{"-c", path, "setup"})
		if err := root.Execute(); err != nil {
			t.Fatal(err)
		}

		return out.String()
	}
	text := run("quick\nkeep\ncost\n")
	if !strings.Contains(text, "standard -> local (qwen2.5:3b)") || !strings.Contains(text, "Save configuration?") {
		t.Fatal("expected a readable pool assignment and confirmation in the terminal review")
	}

	if !strings.Contains(text, "canceled") {
		t.Fatal("EOF must not confirm a write")
	}

	if text := run("quick\nopenai\n\n\n\n\n/cancel\n"); !strings.Contains(text, "openai: https://api.openai.com/v1") {
		t.Fatal("expected the remote model and endpoint before routing approval")
	}

	local := run("quick\nsglang\n\n\nserved-model\n\ncost\n")
	for _, label := range []string{"LM Studio", "llama.cpp", "vLLM", "SGLang", "http://127.0.0.1:30000/v1", "sglang (served-model)"} {
		if !strings.Contains(local, label) {
			t.Fatalf("missing local provider setup detail %q", label)
		}
	}

	if strings.Contains(local, "Allow remote routing?") || !strings.Contains(local, "Save configuration?") {
		t.Fatal("expected a local-only review")
	}

	t.Setenv("FIREWORKS_API_KEY", "fixture-not-for-display")
	hosted := run("quick\nfireworks\n\naccounts/fireworks/models/example\n\nyes\ncost\n")
	for _, label := range []string{"Groq", "Together AI", "Fireworks AI", "FIREWORKS_API_KEY", "fireworks: https://api.fireworks.ai/inference/v1", "Allow remote routing?", "Save configuration?"} {
		if !strings.Contains(hosted, label) {
			t.Fatalf("missing hosted setup detail %q", label)
		}
	}

	if strings.Contains(hosted, "fixture-not-for-display") || strings.Contains(hosted, "Provider base URL including /v1") {
		t.Fatal("terminal setup revealed a key or offered to change the hosted destination")
	}

	routed := run("quick\nopenrouter\n\norg/example\ndeepinfra/turbo\n\n/cancel\n")
	if !strings.Contains(routed, "openrouter (org/example via deepinfra/turbo): https://openrouter.ai/api/v1") || !strings.Contains(routed, "Allow remote routing?") {
		t.Fatal("terminal approval did not identify the OpenRouter model, provider and URL")
	}

	legacy := run("quick\nxai\n\ngrok-example\n\n/cancel\n")
	if !strings.Contains(legacy, "xAI (deprecated Chat)") || !strings.Contains(legacy, "xai: https://api.grok.com/v1") || !strings.Contains(legacy, "XAI_API_KEY") {
		t.Fatal("terminal setup did not identify xAI's deprecated Chat contract")
	}

	for _, preset := range []struct{ id, endpoint, keyEnv string }{
		{"deepseek", "https://api.deepseek.com", "DEEPSEEK_API_KEY"},
		{"mistral", "https://api.mistral.ai/v1", "MISTRAL_API_KEY"},
	} {
		text := run("quick\n" + preset.id + "\n\nexample\n\n/cancel\n")
		if !strings.Contains(text, preset.id+": "+preset.endpoint) || !strings.Contains(text, preset.keyEnv) || !strings.Contains(text, "Allow remote routing?") {
			t.Fatalf("incomplete terminal approval for %s", preset.id)
		}
	}

	t.Setenv("AZURE_OPENAI_API_KEY", "fixture-not-for-display")
	azure := run("quick\nazure\n\nopenai.azure.com\nmy-resource\nChat-Prod.2\nresponses\n\n/cancel\n")
	if !strings.Contains(azure, "azure (deployment: Chat-Prod.2; APIs: responses): https://my-resource.openai.azure.com/openai/v1") ||
		!strings.Contains(azure, "AZURE_OPENAI_API_KEY") || !strings.Contains(azure, "Allow remote routing?") || strings.Contains(azure, "fixture-not-for-display") {
		t.Fatal("incomplete or unredacted Azure approval")
	}

	if canceled := run("quick\nazure\n\n\n"); !strings.Contains(canceled, "canceled") || strings.Contains(canceled, "Azure resource name") {
		t.Fatal("expected explicit Azure host selection")
	}

	t.Setenv("AWS_BEARER_TOKEN_BEDROCK", "fixture-not-for-display")
	bedrock := run("quick\nbedrock\n\nus-east-1\nus.anthropic.claude-sonnet-4-6\nboth\n\n/cancel\n")
	for _, label := range []string{"Amazon Bedrock", "AWS_BEARER_TOKEN_BEDROCK", "us.anthropic.claude-sonnet-4-6", "chat/completions, responses",
		"US profile: AWS may route across regions", "https://bedrock-runtime.us-east-1.amazonaws.com", "Allow remote routing?"} {
		if !strings.Contains(bedrock, label) || strings.Contains(bedrock, "fixture-not-for-display") {
			t.Fatalf("missing or unredacted Bedrock approval detail: %s", label)
		}
	}

	t.Setenv("GOOGLE_OAUTH_ACCESS_TOKEN", "fixture-not-for-display")
	vertex := run("quick\nvertex\n\ntest-project\nglobal\ngemini-2.5-flash\nboth\n\n/cancel\n")
	for _, label := range []string{"Google Vertex AI", "GOOGLE_OAUTH_ACCESS_TOKEN", "Google may route worldwide", "Allow remote routing?",
		"vertex (model: gemini-2.5-flash; APIs: chat/completions, responses) - Global: Google may route worldwide: https://aiplatform.googleapis.com/v1/projects/test-project/locations/global/publishers/google"} {
		if !strings.Contains(vertex, label) || strings.Contains(vertex, "fixture-not-for-display") {
			t.Fatalf("missing or unredacted Vertex approval detail: %s", label)
		}
	}

	if canceled := run("quick\nvertex\n\ntest-project\n\n"); !strings.Contains(canceled, "canceled") || strings.Contains(canceled, "Exact Google Gemini") {
		t.Fatal("expected explicit Vertex location selection")
	}

	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("setup wrote a partial profile")
	}

	if text := run("1\nkeep\n3\nyes\n\n"); !strings.Contains(text, "[quick-new]") {
		t.Fatal("missing quick setup flow")
	}

	var out strings.Builder
	chat := &conversation{status: &out}
	root := newRoot()
	if err := root.PersistentFlags().Set("config", path); err != nil {
		t.Fatal(err)
	}

	for _, step := range []struct {
		command string
		shown   bool
	}{{"", false}, {"/workflows unhide setup", true}, {"/workflows hide setup", false}} {
		if step.command != "" {
			if err := chat.runCommand(root, step.command); err != nil {
				t.Fatal(err)
			}
		}

		out.Reset()
		if err := chat.runCommand(root, "/workflows list"); err != nil {
			t.Fatal(err)
		}

		if strings.Contains(out.String(), `"setup"`) != step.shown {
			t.Fatalf("unexpected setup visibility after %q", step.command)
		}
	}

	root.SetIn(strings.NewReader("repair\nyes\n\n"))
	if err := chat.runCommand(root, "/setup"); err != nil || !strings.Contains(out.String(), "[repair]") {
		t.Fatalf("interactive setup: %v", err)
	}

	config, err := gateway.Load(path)
	if err != nil {
		t.Fatal(err)
	}

	config.APIKeys = &apikey.Config{Vault: path + ".vault", UnlockFile: path + ".unlock"}
	if err := config.Save(path); err != nil {
		t.Fatal(err)
	}

	const repair = "repair\nyes\n\n"
	if text := run(repair); strings.Count(text, "llmgw_") != 1 || !strings.Contains(text, "Listener key setup (shown once): llmgw_") {
		t.Fatal("guided setup must print the newly issued listener key once")
	}

	if strings.Contains(run(repair), "llmgw_") {
		t.Fatal("guided setup must not issue another key when an active key exists")
	}
}

func TestSetupMultilinePools(t *testing.T) {
	const pools = `---
pools:
  - name: classification
    members: [{model: classifier}]
  - name: standard
    capacity: 2
    members:
      - model: local
...
yes

`
	path := filepath.Join(t.TempDir(), "profile.yaml")
	root := newRoot()
	root.SetArgs([]string{"setup", "-c", path})
	root.SetOut(io.Discard)
	root.SetIn(strings.NewReader("full\nkeep\n" + strings.Repeat("\n", 11) + "cost\n" + pools))
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}

	config, err := gateway.Load(path)
	if err != nil || config.Pool("standard").Capacity != 2 {
		t.Fatalf("expected multiline pool settings to survive confirmation and save: %v", err)
	}
}

func TestSetupPlanner(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "profile.yaml")
	config := gateway.DefaultConfig()
	config.ExplicitDefaults = true
	config.Planner.Compaction.SpecialistEscalation = gateway.SpecialistEscalation{
		Enabled: new(true), Pools: []string{"standard", "exceptional"}, MaxEditsPerRound: 2,
		DeniedSourcePools: []string{"simple"}, AllowedDestinationPools: []string{},
	}
	config.APIKeys = &apikey.Config{Vault: filepath.Join(dir, "vault"), UnlockFile: filepath.Join(dir, "unlock")}
	if err := config.Save(path); err != nil {
		t.Fatal(err)
	}

	root := newRoot()
	root.SetArgs([]string{"-c", path, "setup", "--pool", `{"name":"planner","members":[{"model":"local"}]}`,
		"--planner", `{"mode":"adaptive","workflows":{"standard":"parallel"},"role_routes":{"research":"simple"},"compaction":{"specialist_escalation":{"max_edits":5}}}`,
		"--planner-cache", `{"quota_bytes":"1 mib","lru_percent":75,"idle_ttl":"10 minutes","snapshots_per_plan":"full"}`})
	root.SetOut(io.Discard)
	if err := root.ExecuteContext(t.Context()); err != nil {
		t.Fatal(err)
	}

	updated, err := gateway.Load(path)
	if err != nil {
		t.Fatal(err)
	}

	expected := documents.Config{
		QuotaBytes: 1 << 20, LRUPercent: 75, IdleTTL: units.Duration(10 * time.Minute),
		SnapshotsPerPlan: &documents.SnapshotRetention{Full: true},
	}
	if updated.Pool("planner") == nil || !reflect.DeepEqual(updated.PlannerCache, &expected) {
		t.Fatal("planner settings did not survive YAML conversion")
	}

	if updated.Planner.Mode != "adaptive" || updated.Planner.Workflows[gateway.Standard] != "parallel" || updated.Planner.RoleRoutes["research"] != gateway.Simple {
		t.Fatal("adaptive planner settings did not survive setup")
	}

	want := config.Planner.Compaction.SpecialistEscalation
	want.MaxEdits = 5
	if !reflect.DeepEqual(updated.Planner.Compaction.SpecialistEscalation, want) {
		t.Fatal("setup --planner changed the specialist pool order, restrictions or per-round limit")
	}

	updated.PlannerCache.LRUPercent = 101
	if updated.Validate() == nil {
		t.Fatal("invalid LRU target accepted")
	}
}

func TestSetupConvert(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "source.json")
	target := filepath.Join(dir, "converted.yaml")
	run := func(input string, args ...string) error {
		root := newRoot()
		root.SetOut(io.Discard)
		root.SetArgs(append([]string{"setup", "--config", input}, args...))
		return root.Execute()
	}

	if err := run(source, "--output", target); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing source: %v", err)
	}

	if err := run(source, "--explicit-defaults", "--classifier-url", "http://127.0.0.1:11435/v1"); err != nil {
		t.Fatal(err)
	}

	if err := run(source, "--output", target); err != nil {
		t.Fatal(err)
	}

	if err := run(source, "--output", target, "--allow-remote"); !errors.Is(err, os.ErrExist) {
		t.Fatalf("existing output: %v", err)
	}

	data, err := os.ReadFile(target)
	if err != nil || !strings.Contains(string(data), "# classification:") {
		t.Fatalf("missing YAML defaults: %v", err)
	}

	converted := filepath.Join(dir, "restored.json")
	if err := run(target, "--output", converted); err != nil {
		t.Fatal(err)
	}

	original, err := gateway.Load(source)
	if err != nil {
		t.Fatal(err)
	}

	restored, err := gateway.Load(converted)
	if err != nil || original.AllowRemote || !reflect.DeepEqual(restored, original) {
		t.Fatalf("conversion changed the profile: %v", err)
	}
}

func TestAdminSetup(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	keyPath := filepath.Join(dir, "admin.key")
	settings, err := json.Marshal(map[string]any{
		"mode": "vault", "session_ttl": "9m", "web_port": 0,
		"console_settings_file": filepath.Join(dir, "console.json"), "remember_listener": false,
		"workflow_directory": dir, "workflow_approval_timeout": "8m",
		"vault": apikey.Config{Vault: filepath.Join(dir, "admin.vault"), UnlockFile: filepath.Join(dir, "admin.unlock")},
	})
	if err != nil {
		t.Fatal(err)
	}

	run := func(wantSuccess bool, args ...string) string {
		t.Helper()
		root := newRoot()
		var result strings.Builder
		root.SetIn(strings.NewReader(""))
		root.SetOut(&result)
		root.SetArgs(append([]string{"-c", path}, args...))
		if err := root.ExecuteContext(t.Context()); (err == nil) != wantSuccess {
			t.Fatalf("%s: %v", args[0], err)
		}

		return result.String()
	}
	result := run(true, "setup", "--admin", string(settings), "--explicit-defaults")
	line, _, _ := strings.Cut(result, "\n")
	key, ok := strings.CutPrefix(line, "Admin key (shown once): ")
	if !ok || key == "" {
		t.Fatal("expected the generated credential once")
	}

	data, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(data), key) {
		t.Fatal("admin key should not be stored in the profile")
	}

	config, err := gateway.Load(path)
	if err != nil || config.Admin == nil || time.Duration(config.Admin.SessionTTL) != 9*time.Minute || *config.Admin.WebPort != 0 {
		t.Fatalf("admin settings did not round trip: %v", err)
	}

	if config.Admin.WorkflowDirectory != dir || time.Duration(config.Admin.WorkflowApprovalTimeout) != 8*time.Minute {
		t.Fatal("console workflow settings did not survive setup")
	}

	if config.Admin.ConsoleSettingsFile != filepath.Join(dir, "console.json") {
		t.Fatal("console settings path did not survive setup")
	}
	if config.Admin.RememberListener == nil || *config.Admin.RememberListener {
		t.Fatal("lost explicit preference opt-out")
	}
	if !strings.Contains(string(data), "allow_listener_selection: true") || !*config.Admin.WithDefaults().AllowListenerSelection {
		t.Fatal("missing listener selection default")
	}

	invalid := *config.Admin
	for _, file := range []string{"relative.json", filepath.Join(dir, "wrong.yaml"), invalid.Vault.Vault} {
		invalid.ConsoleSettingsFile = file
		if invalid.Validate(nil) == nil {
			t.Fatal("accepted invalid console settings path")
		}
	}

	invalid = *config.Admin
	invalid.WorkflowDirectory = "relative"
	if invalid.Validate(nil) == nil {
		t.Fatal("accepted a relative console workflow directory")
	}

	invalid = *config.Admin
	invalid.WorkflowApprovalTimeout = -1
	if invalid.Validate(nil) == nil {
		t.Fatal("accepted a negative approval timeout")
	}

	config.APIKeys = &apikey.Config{Vault: filepath.Join(dir, "client.vault"), UnlockFile: filepath.Join(dir, "client.unlock")}
	if err := config.Save(path); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(keyPath, []byte(key), 0600); err != nil {
		t.Fatal(err)
	}

	run(false, "setup", "--admin", `{"mode":"ephemeral"}`)
	run(false, "keys", "init")
	run(true, "keys", "init", "--admin-key-file", keyPath)
	run(true, "setup", "--admin-key-file", keyPath, "--rotate-admin-key")
	run(false, "keys", "list", "--admin-key-file", keyPath)
}

func TestSetup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	run := func(args ...string) {
		t.Helper()
		root := newRoot()
		root.SetOut(io.Discard)
		root.SetArgs(append([]string{"setup", "--config", path}, args...))
		if err := root.Execute(); err != nil {
			t.Fatal(err)
		}
	}
	run("--listen", "127.0.0.1:9090", "--allow-remote", "--classifier-model", "local-tiny")
	const endpoint = `{"name":"external","base_url":"https://example.com/v1","model":"large","priority":30,"capacity":2,"remote":true,"workloads":["complex"],"apis":["responses"]}`
	run("--endpoint", endpoint)
	run("--endpoint", endpoint, "--allow-remote=false", "--worker-model", "local-worker")
	config, err := gateway.Load(path)
	if err != nil || config.AllowRemote || config.Listen != "127.0.0.1:9090" || len(config.Models) != 3 {
		t.Fatalf("update: %+v, %v",
			config,
			err)
	}

	if models := ollamaModels(config); !slices.Equal(models, []string{"local-worker", "local-tiny"}) {
		t.Fatalf("local model list: %v", models)
	}

	run("--remove", "external")
	config, err = gateway.Load(path)
	if err != nil || len(config.Models) != 2 {
		t.Fatal("remove failed")
	}

	const classifier = `{"name":"tiny-2","base_url":"http://127.0.0.1:11434/v1","model":"second-tiny","priority":10,"capacity":1,"workloads":["classification"],"apis":["chat/completions"]}`
	const policy = `{"cooldown":"15m","strategy":"round-robin","schedule":{"timezone":"UTC","days":["Mon","Fri"],"hours":["08:00-18:00"]}}`
	run("--endpoint", classifier, "--escalation", policy)
	config, err = gateway.Load(path)
	if err != nil || config.Pool("exceptional").Strategy != "round-robin" || !slices.Equal(ollamaModels(config), []string{"local-worker", "local-tiny", "second-tiny"}) {
		t.Fatalf("classifier pool or strategy missing: %+v", config)
	}

	const specialist = `{"name":"external","base_url":"https://example.com/v1","model":"large","capacity":1,"remote":true,"exceptional":true,"workloads":["complex"],"apis":["chat/completions"],"cooldown":"1h30m","schedule":{"days":["sat"],"hours":["21:00-03:00"]}}`
	run("--endpoint", specialist)
	run()
	config, err = gateway.Load(path)
	group := config.Pool("exceptional")
	if err != nil || group == nil || group.Defaults.Schedule == nil || time.Duration(group.Defaults.Cooldown) != 15*time.Minute || len(config.Models) != 4 {
		t.Fatalf("setup did not preserve the scheduled pool: %v", err)
	}

	worker := config.Models[3]
	if group.Members[0].Model != worker.Name || time.Duration(worker.Cooldown) != 90*time.Minute || worker.Schedule == nil {
		t.Fatalf("setup lost worker overrides: %+v", worker)
	}

	const model = `{"name":"coder","model":"code","base_url":"http://127.0.0.1:11434/v1","capacity":2,"apis":["chat/completions"]}`
	const pool = `{"name":"fast-code","classifications":["coding"],"members":[{"model":"coder","priority":0}]}`
	const labels = `{"retry_pool":"fast-code","labels":{"coding":{"description":"Write code"}}}`
	run("--model", model, "--pool", pool, "--classification", labels)
	run("--model", model)
	config, err = gateway.Load(path)
	if err != nil || config.Classification.RetryPool != "fast-code" || config.Pool("fast-code").Members[0].Model != "coder" ||
		!slices.Contains(ollamaModels(config), "code") {
		t.Fatalf("custom pool not preserved: %v", err)
	}

	run("--remove-pool", "fast-code", "--classification", `{}`)
	config, err = gateway.Load(path)
	if err != nil || config.Model("coder") == nil || config.Pool("fast-code") != nil || slices.Contains(ollamaModels(config), "code") {
		t.Fatalf("unassigned model should stay registered but not be pulled: %v", err)
	}

	const templates = `{"shared":{"base_url":"http://127.0.0.1:11434/v1","apis":["chat/completions"],"capacity":2,"vision":true}}`
	run("--model-templates", templates, "--model", `{"template":"shared","name":"local","model":"small","vision":false}`)
	run("--worker-model", "updated", "--explicit-defaults")
	run("--model-templates", strings.Replace(templates, `"capacity":2`, `"capacity":3`, 1))
	config, err = gateway.Load(path)
	if err != nil {
		t.Fatal(err)
	}

	if local := config.Model("local"); local.Capacity != 3 || local.Vision || local.Model != "updated" {
		t.Fatalf("template update lost model overrides: %+v", local)
	}
}
