package diagnostics

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/heucuva/llmgw/internal/adminauth"
	"github.com/heucuva/llmgw/internal/apikey"
	"github.com/heucuva/llmgw/internal/gateway"
	"github.com/heucuva/llmgw/internal/telemetry"
)

func TestDoctorEnvironment(t *testing.T) {
	const existing, missing = "DOCTOR_EXISTING", "DOCTOR_NEW"
	const original = "# keep this\r\nDOCTOR_EXISTING=original\r\nOTHER=ignored"
	t.Setenv(existing, "")
	t.Setenv(missing, "")
	cfg := gateway.DefaultConfig()
	cfg.Models[0].KeyEnv, cfg.Models[1].KeyEnv = existing, missing
	path := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(path, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}

	env, err := ReadEnvironment(path, true)
	if err != nil || !slices.Equal(env.Absent(cfg), []string{missing}) {
		t.Fatal("must not prompt for existing key", err)
	}

	if env.Append(cfg, map[string]string{existing: "replace"}) == nil ||
		env.Append(cfg, map[string]string{missing: "two\nlines"}) == nil {
		t.Fatal("invalid append accepted")
	}

	if err := env.Append(cfg, map[string]string{missing: "synthetic#=$"}); err != nil {
		t.Fatal(err)
	}

	if data, err := os.ReadFile(path); err != nil || !bytes.HasPrefix(data, []byte(original)) {
		t.Fatal("existing file changed")
	}

	if env.Append(cfg, map[string]string{missing: "overwrite"}) == nil {
		t.Fatal("stale merge accepted")
	}

	loaded, err := ReadEnvironment(path, false)
	if err != nil {
		t.Fatal(err)
	}

	before := cfg.Fingerprint()
	loaded.Bind(&cfg)
	if !cfg.HasProviderKey(missing) || !cfg.HasProviderKey(existing) ||
		loaded.values[missing] != "synthetic#=$" || cfg.Fingerprint() != before {
		t.Fatal("bound credentials changed profile or did not round trip")
	}
}

func TestDoctorAccessBoundaries(t *testing.T) {
	const limit = 4 << 20
	path := filepath.Join(t.TempDir(), "profile.yaml")
	cfg := gateway.DefaultConfig()
	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}

	admin := AccessChange{Admin: true}
	plan, err := admin.Repair(path, "", limit, nil)
	if err != nil {
		t.Fatal(err)
	}

	approve := func(gateway.Config) error { return nil }
	if _, err := admin.Repair(path, plan.Revision, limit, nil); err == nil {
		t.Fatal("accepted missing authorization")
	}

	backup := path + "." + plan.Revision + ".bak"
	if err := os.WriteFile(backup, []byte("reserved"), 0600); err != nil {
		t.Fatal(err)
	}

	if _, err := admin.Repair(path, plan.Revision, limit, approve); err == nil {
		t.Fatal("overwrote existing backup")
	}

	if _, err := os.Stat(path + ".admin"); !os.IsNotExist(err) {
		t.Fatal("failed backup left a new admin directory")
	}

	cfg.APIKeys = &apikey.Config{Vault: path + ".keys", UnlockFile: path + ".unlock"}
	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}

	if _, err := admin.Repair(path, plan.Revision, limit, approve); err == nil {
		t.Fatal("stale administrator approval accepted")
	}

	if err := os.Mkdir(path+".admin", 0700); err != nil {
		t.Fatal(err)
	}

	if _, err := admin.Repair(path, "", limit, nil); err == nil {
		t.Fatal("offered to reuse existing administrator files")
	}

	access := AccessChange{Users: map[string][]string{"alice": {"models:read"}}}
	listener, err := access.Repair(path, "", limit, nil)
	if err != nil {
		t.Fatal(err)
	}

	access.Users["alice"] = []string{"chat"}
	if _, err := access.Repair(path, listener.Revision, limit, approve); err == nil {
		t.Fatal("approved grants changed after preview")
	}

	vault := adminauth.Config{Mode: adminauth.Vault, Vault: &apikey.Config{Vault: path + ".test-vault", UnlockFile: path + ".test-unlock"}}
	if err := vault.Vault.Init(nil); err != nil {
		t.Fatal(err)
	}

	if err := verifyAdmin(backup, vault); err == nil {
		t.Fatal("unverified key accepted for enrollment")
	}
}

func TestDoctorPrivacy(t *testing.T) {
	const limit = 4 << 20
	path := filepath.Join(t.TempDir(), "canary-profile.yaml")
	config := gateway.DefaultConfig()
	config.Telemetry = &telemetry.Policy{OTLP: "https://canary-collector.invalid"}
	if err := config.Save(path); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(Doctor(path, limit))
	if err != nil || bytes.Contains(body, []byte("canary")) {
		t.Fatal("identifier in redacted bundle")
	}
	plan, err := Repair(path, "", limit, nil)
	if err != nil || len(plan.Changes) < 1 {
		t.Fatal(err)
	}
	if _, err := Repair(path, "stale", limit, nil); err == nil {
		t.Fatal("accepted stale repair")
	}
	if data, err := os.ReadFile(path); err != nil || !bytes.Equal(before, data) {
		t.Fatal("read-only operation modified source")
	}
	if _, err := Repair(path, plan.Revision, limit, func(gateway.Config) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(path + "." + plan.Revision + ".bak"); err != nil || !bytes.Equal(before, data) {
		t.Fatal("missing exact backup")
	}
	if cfg, err := gateway.Load(path); err != nil || cfg.Telemetry != nil {
		t.Fatal("unrepaired profile")
	}
}
