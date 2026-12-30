package apikey

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testConfig(t *testing.T) Config {
	dir := t.TempDir()
	return Config{Vault: filepath.Join(dir, "keys"), UnlockFile: filepath.Join(dir, "secret")}
}

func writeFixture(t *testing.T, config Config, doc document) []byte {
	t.Helper()
	data, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}

	if err := config.atomicWrite(config.Vault, data, true); err != nil {
		t.Fatal(err)
	}

	return data
}

func TestPlannerCipher(t *testing.T) {
	config, other := testConfig(t), testConfig(t)
	for _, settings := range []Config{config, other} {
		if err := settings.Init(nil); err != nil {
			t.Fatal(err)
		}
	}

	var sealed []byte
	for index, settings := range []Config{config, config, other} {
		store, err := settings.Open(nil)
		if err != nil {
			t.Fatal(err)
		}

		planner, err := store.PlannerCipher()
		if err != nil {
			t.Fatal(err)
		}

		if index == 0 {
			sealed = planner.Seal(nil, nil, []byte("saved turn"), nil)
			history, err := store.WorkflowCipher()
			if err != nil {
				t.Fatal(err)
			}

			if _, err := history.Open(nil, nil, sealed, nil); err == nil {
				t.Fatal("workflow history must use a separate key")
			}

			continue
		}

		plain, err := planner.Open(nil, nil, sealed, nil)
		if index == 1 && (err != nil || string(plain) != "saved turn") || index == 2 && err == nil {
			t.Fatalf("unexpected vault isolation on open %d: %v", index, err)
		}
	}
}

func TestVaultVersions(t *testing.T) {
	config := testConfig(t)
	if err := config.Init(nil); err != nil {
		t.Fatal(err)
	}

	doc, err := config.read()
	if err != nil || doc.Version != 2 {
		t.Fatalf("expected new v2 vault: %v", err)
	}

	store, err := config.Open(nil)
	if err != nil {
		t.Fatal(err)
	}

	key, err := doc.unlock(config, nil)
	if err != nil {
		t.Fatal(err)
	}

	defer clear(key)
	doc.Version = 1
	writeFixture(t, config, *doc)
	if _, err := config.Open(nil); err == nil {
		t.Fatal("changing only the version should not authenticate")
	}

	doc.Data, err = seal(key, []byte(`[]`), "llmgw/api-keys/v1")
	if err != nil {
		t.Fatal(err)
	}

	legacy := writeFixture(t, config, *doc)
	if _, err := config.Open(nil); err != nil {
		t.Fatal(err)
	}

	if _, err := store.List(); err != nil {
		t.Fatal(err)
	}

	if _, err := store.Issue("blocked", time.Hour, false); err == nil || !strings.Contains(err.Error(), "keys upgrade") {
		t.Fatal("expected actionable v1 write refusal")
	}

	if err := store.Slot(fileSlot, nil, false); err == nil {
		t.Fatal("legacy slot mutation succeeded")
	}

	if data, err := os.ReadFile(config.Vault); err != nil || !bytes.Equal(data, legacy) {
		t.Fatal("v1 read or refused write changed file")
	}

	doc.Version = 3
	future := writeFixture(t, config, *doc)
	if _, err := config.Open(nil); err == nil || !strings.Contains(err.Error(), "unsupported API key vault v3") {
		t.Fatal("expected unsupported-version error")
	}

	if _, err := store.Issue("blocked", 0, false); err == nil {
		t.Fatal("previously opened store overwrote a future version")
	}

	if data, err := os.ReadFile(config.Vault); err != nil || !bytes.Equal(data, future) {
		t.Fatal("future document changed")
	}
}

func TestVaultUpgrade(t *testing.T) {
	config := testConfig(t)
	passphrase := []byte("recovery test passphrase")
	if err := config.Init(passphrase); err != nil {
		t.Fatal(err)
	}

	store, err := config.Open(nil)
	if err != nil {
		t.Fatal(err)
	}

	legacy, err := store.Issue("original", 0, false)
	if err != nil {
		t.Fatal(err)
	}

	named, err := store.IssueFor("alice", "vscode", time.Hour, false)
	if err != nil {
		t.Fatal(err)
	}

	entries, err := store.List()
	if err != nil || len(entries) != 2 {
		t.Fatal("expected two keys")
	}

	doc, err := config.read()
	if err != nil {
		t.Fatal(err)
	}

	key, err := doc.unlock(config, nil)
	if err != nil {
		t.Fatal(err)
	}

	defer clear(key)
	plain, err := unseal(key, doc.Data, doc.dataPurpose())
	if err != nil {
		t.Fatal(err)
	}

	defer clear(plain)
	doc.Version = 1
	doc.Data, err = seal(key, plain, "llmgw/api-keys/v1")
	if err != nil {
		t.Fatal(err)
	}

	original := writeFixture(t, config, *doc)
	recovery, err := config.Open(passphrase)
	if err != nil {
		t.Fatal(err)
	}

	check := func(handle *Store) {
		t.Helper()
		for index, token := range [][]byte{legacy, named} {
			if entry, err := handle.Authenticate(string(token)); err != nil || entry != entries[index] {
				t.Fatalf("key %d no longer authenticates with the original metadata: %v", index, err)
			}
		}
	}
	check(recovery)
	backupPath := config.Vault + ".v1.bak"
	if err := os.WriteFile(backupPath, []byte("existing"), 0600); err != nil {
		t.Fatal(err)
	}

	if _, err := recovery.Upgrade(); err == nil {
		t.Fatal("replaced a preexisting backup")
	}

	checkFile := func(path string, want []byte) {
		t.Helper()
		if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, want) {
			t.Fatalf("unexpected file change: %s", path)
		}
	}
	checkFile(backupPath, []byte("existing"))
	checkFile(config.Vault, original)
	if err := os.Remove(backupPath); err != nil {
		t.Fatal(err)
	}

	if backup, err := recovery.Upgrade(); err != nil || backup != backupPath {
		t.Fatalf("upgrade failed: %v", err)
	}

	checkFile(backupPath, original)
	if version, err := config.Version(); err != nil || version != 2 {
		t.Fatal("upgrade did not publish v2")
	}

	check(store)
	for _, secret := range [][]byte{nil, passphrase} {
		reopened, err := config.Open(secret)
		if err != nil {
			t.Fatal(err)
		}

		check(reopened)
	}

	upgraded, err := os.ReadFile(config.Vault)
	if err != nil {
		t.Fatal(err)
	}

	if backup, err := store.Upgrade(); err != nil || backup != "" {
		t.Fatal("upgrade should be idempotent")
	}

	checkFile(config.Vault, upgraded)
	checkFile(backupPath, original)
	if err := store.DeleteFor("alice", "vscode"); err != nil {
		t.Fatal(err)
	}
}

func TestUnknownVaultFields(t *testing.T) {
	config := testConfig(t)
	if err := config.Init(nil); err != nil {
		t.Fatal(err)
	}

	store, err := config.Open(nil)
	if err != nil {
		t.Fatal(err)
	}

	doc, err := config.read()
	if err != nil {
		t.Fatal(err)
	}

	key, err := doc.unlock(config, nil)
	if err != nil {
		t.Fatal(err)
	}

	defer clear(key)
	check := func(want []byte) {
		t.Helper()
		if _, err := config.Open(nil); err == nil {
			t.Fatal("accepted unknown fields")
		}

		if _, err := store.Issue("other", 0, false); err == nil {
			t.Fatal("rewrote unknown fields")
		}

		if err := store.Slot(fileSlot, nil, false); err == nil {
			t.Fatal("rekeyed a vault with unknown fields")
		}

		if _, err := store.Upgrade(); err == nil {
			t.Fatal("accepted incompatible upgrade")
		}

		if got, err := os.ReadFile(config.Vault); err != nil || !bytes.Equal(got, want) {
			t.Fatal("unknown fields were lost")
		}
	}
	unknown, err := json.Marshal(struct {
		document
		Future bool `json:"future"`
	}{*doc, true})
	if err != nil {
		t.Fatal(err)
	}

	if err := config.atomicWrite(config.Vault, unknown, true); err != nil {
		t.Fatal(err)
	}

	check(unknown)
	for _, version := range []int{1, 2} {
		doc.Version = version
		doc.Data, err = seal(key, []byte(`[{"future":true}]`), doc.dataPurpose())
		if err != nil {
			t.Fatal(err)
		}

		check(writeFixture(t, config, *doc))
	}
}

func TestSlots(t *testing.T) {
	config := testConfig(t)
	if err := config.Init(nil); err != nil {
		t.Fatal(err)
	}

	store, err := config.Open(nil)
	if err != nil {
		t.Fatal(err)
	}

	if config.Init(nil) == nil || store.Slot(fileSlot, nil, true) == nil {
		t.Fatal("overwrote vault or removed only unlock slot")
	}

	before, err := config.read()
	if err != nil {
		t.Fatal(err)
	}

	previous, err := os.ReadFile(config.UnlockFile)
	if err != nil {
		t.Fatal(err)
	}

	first, second := []byte("first test passphrase"), []byte("second test passphrase")
	if err := store.Slot(passSlot, first, false); err != nil {
		t.Fatal(err)
	}

	recovery, err := config.Open(first)
	if err != nil {
		t.Fatal(err)
	}

	if err := recovery.Slot(fileSlot, nil, false); err != nil {
		t.Fatal(err)
	}

	if _, err := config.Open(nil); err != nil {
		t.Fatal(err)
	}

	if err := store.Slot(passSlot, second, false); err != nil {
		t.Fatal(err)
	}

	if _, err := config.Open(first); err == nil {
		t.Fatal("old passphrase still works")
	}

	if _, err := config.Open(second); err != nil {
		t.Fatal(err)
	}

	after, err := config.read()
	if err != nil {
		t.Fatal(err)
	}

	if _, err := unseal(previous, after.File, fileSlot); err == nil || len(after.Pending) != 0 || !bytes.Equal(before.Data, after.Data) {
		t.Fatal("slot change did not preserve encrypted data or retire the old file")
	}

	after.Data[0] ^= 1
	if err := after.save(config, true); err != nil {
		t.Fatal(err)
	}

	if _, err := config.Open(nil); err == nil {
		t.Fatal("accepted corrupt vault")
	}
}

func TestKeyLifecycle(t *testing.T) {
	config := testConfig(t)
	if err := config.Init(nil); err != nil {
		t.Fatal(err)
	}

	service, err := config.Open(nil)
	if err != nil {
		t.Fatal(err)
	}

	admin, err := config.Open(nil)
	if err != nil {
		t.Fatal(err)
	}

	const name = "example.user"
	token, err := admin.Issue(name, time.Hour, false)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := admin.Issue(name, 0, false); err == nil {
		t.Fatal("duplicate name accepted")
	}

	entries, err := admin.List()
	if err != nil || len(entries) != 1 || entries[0].Name != name || entries[0].Expires.Sub(entries[0].Created) != time.Hour {
		t.Fatalf("bad metadata: %v", err)
	}

	data, err := os.ReadFile(config.Vault)
	if err != nil || bytes.Contains(data, token) || bytes.Contains(data, []byte(name)) {
		t.Fatal("expected encrypted vault")
	}

	check := func(token []byte, want Entry) {
		t.Helper()
		got, err := service.Authenticate(string(token))
		if err != nil || got != want {
			t.Fatalf("wrong authentication result: %v", err)
		}
	}

	check(token, entries[0])
	if err := admin.Slot(fileSlot, nil, false); err != nil {
		t.Fatal(err)
	}

	check(token, entries[0])
	replacement, err := admin.Issue(name, 0, true)
	if err != nil {
		t.Fatal(err)
	}

	check(token, Entry{})
	check(replacement, entries[0])
	if err := admin.Delete(name); err != nil {
		t.Fatal(err)
	}

	check(replacement, Entry{})
	newToken, err := admin.Issue(name, 0, false)
	if err != nil {
		t.Fatal(err)
	}

	if entry, err := service.Authenticate(string(newToken)); err != nil || entry.ID == "" || entry.ID == entries[0].ID {
		t.Fatal("reused identity after deletion")
	}

	if err := admin.records(true, func(rows *[]record) error {
		(*rows)[0].Expires = time.Now().Add(-time.Second)
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	check(newToken, Entry{})
}

func TestKeyNamespaces(t *testing.T) {
	config := testConfig(t)
	if err := config.Init(nil); err != nil {
		t.Fatal(err)
	}

	store, err := config.Open(nil)
	if err != nil {
		t.Fatal(err)
	}

	issue := func(user, name string) string {
		t.Helper()
		token, err := store.IssueFor(user, name, time.Hour, false)
		if err != nil {
			t.Fatal(err)
		}

		return string(token)
	}
	check := func(token, user, name string, count int) Entry {
		t.Helper()
		entry, err := store.Authenticate(token)
		if err != nil || entry.ID == "" || entry.Username != user || entry.Name != name {
			t.Fatalf("wrong owner or key name: %v", err)
		}

		entries, err := store.ListFor(entry)
		if err != nil || len(entries) != count {
			t.Fatalf("expected %d keys, got %d: %v", count, len(entries), err)
		}

		for _, other := range entries {
			if other.Username != user || user == "" && other.ID != entry.ID {
				t.Fatal("cross-user listing")
			}
		}

		return entry
	}
	legacy := issue("", "alice-vscode")
	issue("", "other")
	before := check(legacy, "", "alice-vscode", 1)
	bob := issue("bob", "vscode")
	if store.Assign("alice-vscode", "bob", "vscode") == nil {
		t.Fatal("overwrote a namespaced key")
	}

	if err := store.Assign("alice-vscode", "alice", "vscode"); err != nil {
		t.Fatal(err)
	}

	other := issue("alice", "laptop")
	after := check(legacy, "alice", "vscode", 2)
	if before.ID != after.ID || before.Created != after.Created || before.Expires != after.Expires || check(other, "alice", "laptop", 2).ID == after.ID {
		t.Fatal("assignment changed key metadata or merged key identities")
	}

	if _, err := store.IssueFor("alice", "vscode", 0, false); err == nil {
		t.Fatal("accepted duplicate key for one user")
	}

	replacement, err := store.IssueFor("alice", "vscode", 0, true)
	if err != nil || check(string(replacement), "alice", "vscode", 2) != after {
		t.Fatal("namespaced rotation changed metadata")
	}

	if store.Delete("vscode") == nil {
		t.Fatal("unqualified deletion selected a namespaced key")
	}

	if err := store.DeleteFor("alice", "vscode"); err != nil {
		t.Fatal(err)
	}

	check(bob, "bob", "vscode", 1)
	check(other, "alice", "laptop", 1)
}

func TestConcurrentWriters(t *testing.T) {
	config := testConfig(t)
	if err := config.Init(nil); err != nil {
		t.Fatal(err)
	}

	store, err := config.Open(nil)
	if err != nil {
		t.Fatal(err)
	}

	const count = 8
	results := make(chan error, count)
	for index := range count {
		go func() {
			_, err := store.Issue(fmt.Sprintf("user%d", index), time.Hour, false)
			results <- err
		}()
	}

	for range count {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}

	entries, err := store.List()
	if err != nil || len(entries) != count {
		t.Fatalf("lost updates: got %d, error %v", len(entries), err)
	}
}
