package documents

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/heucuva/llmgw/internal/units"
)

func testCipher(t *testing.T) cipher.AEAD {
	t.Helper()
	var key [32]byte
	rand.Read(key[:])
	block, err := aes.NewCipher(key[:])
	if err != nil {
		t.Fatal(err)
	}

	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		t.Fatal(err)
	}

	return aead
}

func TestScratch(t *testing.T) {
	config := &Config{Directory: t.TempDir(), Persistent: new(true), QuotaBytes: 4096, LRUPercent: 80, IdleTTL: units.Duration(time.Hour)}
	cipher := testCipher(t)
	cache, err := OpenPersistent(config, cipher, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()

	file, err := cache.NewScratch("alice", []byte("private original"))
	if err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(cache.dir, file.entry.id)
	if _, err := cache.Get("alice", file.entry.id); err != ErrMissing || len(cache.Inventory("alice")) != 0 || cache.Usage().Documents != 1 {
		t.Fatal("scratch file exposed as a transcript or not accounted for")
	}

	if err := file.Replace([]byte("private edit")); err != nil {
		t.Fatal(err)
	}

	if raw, err := os.ReadFile(path); err != nil || bytes.Contains(raw, []byte("private")) {
		t.Fatal("scratch data not encrypted on disk")
	}

	if err := file.Replace(make([]byte, config.QuotaBytes)); err != ErrQuota {
		t.Fatal("scratch exceeded the quota")
	}

	if _, err := cache.Put("bob", strings.Repeat("x", 4050)); err != ErrQuota {
		t.Fatal("accepted a checkpoint larger than the space left by the active file")
	}

	if data, err := file.Read(); err != nil || string(data) != "private edit" {
		t.Fatal("failed to recover the edited document")
	}

	if err := file.Close(); err != nil || cache.Usage().Bytes != 0 || cache.Usage().Documents != 0 {
		t.Fatal("scratch document still accounted for after cleanup")
	}

	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("temporary file retained")
	}

	if _, err := file.Read(); err != ErrMissing || file.Replace(nil) != ErrMissing {
		t.Fatal("closed handle remained usable")
	}

	if err := cache.Close(); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(path, []byte("abandoned"), 0600); err != nil {
		t.Fatal(err)
	}

	reopened, err := OpenPersistent(config, cipher, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("abandoned temporary file survived reopening")
	}
}

func TestPersistentCache(t *testing.T) {
	config := &Config{Directory: t.TempDir(), Persistent: new(true), QuotaBytes: 4096, LRUPercent: 80, IdleTTL: units.Duration(time.Hour)}
	config.SnapshotsPerPlan = &SnapshotRetention{Full: true}
	aead := testCipher(t)
	open := func() *Cache {
		cache, err := OpenPersistent(config, aead, nil)
		if err != nil {
			t.Fatal(err)
		}

		t.Cleanup(func() { cache.Close() })
		return cache
	}

	cache := open()
	if _, err := OpenPersistent(config, aead, nil); err == nil {
		t.Fatal("accepted a second writer")
	}

	const owner = "private-owner"
	first, err := cache.PutCheckpoint(owner, "private-content", "private-marker")
	if err != nil || !cache.SetClaimed(owner, first, true) {
		t.Fatalf("save first checkpoint: %v", err)
	}

	second, err := cache.SaveTurn(owner, "private-next", "private-marker", first, "old-id")
	if err != nil || !cache.SetClaimed(owner, second, true) {
		t.Fatalf("save replacement: %v", err)
	}

	session := cache.Session()
	if err := cache.Close(); err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{indexName, first, second} {
		data, err := os.ReadFile(filepath.Join(cache.dir, name))
		if err != nil || bytes.Contains(data, []byte("private-")) || bytes.Contains(data, []byte(session)) {
			t.Fatalf("missing or unencrypted file: %v", err)
		}
	}

	if _, err := OpenPersistent(config, testCipher(t), nil); err == nil {
		t.Fatal("opened with a different key")
	}

	restored := open()
	if usage := restored.Usage(); !usage.Persistent || usage.Documents != 2 || usage.Bytes != restored.used || usage.Quota != 4096 {
		t.Fatalf("unexpected cache totals: %+v", usage)
	}

	if restored.Session() != session || restored.SetClaimed(owner, first, true) || restored.BeginRecovery("old-id") {
		t.Fatal("lost session or accepted replay")
	}

	inventory := restored.Inventory(owner)
	if len(inventory) != 2 || inventory[0].ID != second || inventory[0].Claimed || inventory[1].ID != first || !inventory[1].Consumed {
		t.Fatal("restored inventory omitted the active checkpoint or its consumed predecessor")
	}

	var saved string
	if err := restored.Describe(inventory[1], &saved); err != nil || saved != "private-content" || restored.Inventory(owner)[1] != inventory[1] {
		t.Fatal("inspection of retained history failed or changed its LRU position or expiry")
	}

	if _, err := restored.Inspect(inventory[1]); err != ErrMissing {
		t.Fatal("consumed content became available for file previews")
	}

	if id, err := restored.Checkpoint(owner, "private-marker"); id != second || err != nil {
		t.Fatalf("interrupted claim did not resume: %v", err)
	}

	if _, err := restored.Get("other", second); err != ErrMissing || len(restored.Search("other", "private")) != 0 {
		t.Fatal("sibling key accessed restored content")
	}

	if matches := restored.Search(owner, "private"); len(matches) != 2 || matches[0].ID != second {
		t.Fatal("lost encrypted documents or LRU order")
	}
}

func TestUndeliveredTurn(t *testing.T) {
	config := &Config{Directory: t.TempDir(), Persistent: new(true), QuotaBytes: 4096, LRUPercent: 80, IdleTTL: units.Duration(time.Hour)}
	aead := testCipher(t)
	open := func() *Cache {
		t.Helper()
		cache, err := OpenPersistent(config, aead, nil)
		if err != nil {
			t.Fatal(err)
		}

		t.Cleanup(func() { cache.Close() })
		return cache
	}

	cache := open()
	first, err := cache.PutCheckpoint("owner", "first", "")
	if err != nil || !cache.SetClaimed("owner", first, true) {
		t.Fatal("cannot prepare claimed handoff", err)
	}

	second, err := cache.SaveTurn("owner", "next", "", first, "")
	if err != nil || cache.MarkUndelivered("other", second, "request") != ErrMissing || cache.MarkUndelivered("owner", second, "request") != nil {
		t.Fatal("cannot mark interrupted delivery", err)
	}

	if err := cache.Close(); err != nil {
		t.Fatal(err)
	}

	restored := open()
	if _, _, err := restored.TakeUndelivered("other", "request"); err != ErrMissing {
		t.Fatal("other owner could access saved reply")
	}

	results := make(chan error, 2)
	for range 2 {
		go func() {
			id, data, err := restored.TakeUndelivered("owner", "request")
			if err == nil && (id != second || string(data) != `"next"`) {
				t.Error("redelivered the wrong turn")
			}

			results <- err
		}()
	}

	one, two := <-results, <-results
	if !((one == nil && two == ErrMissing) || (two == nil && one == ErrMissing)) {
		t.Fatalf("expected one delivery, got %v and %v", one, two)
	}

	if err := restored.Close(); err != nil {
		t.Fatal(err)
	}

	reopened := open()
	if _, _, err := reopened.TakeUndelivered("owner", "request"); err != ErrMissing || !reopened.SetClaimed("owner", second, true) {
		t.Fatal("a restart replayed the reply or lost the successor's own continuation")
	}
}

func TestSnapshotSetting(t *testing.T) {
	for _, value := range []string{`1`, `3`, `"full"`} {
		var config Config
		if err := json.Unmarshal([]byte(value), &config.SnapshotsPerPlan); err != nil {
			t.Errorf("decode %s: %v", value, err)
			continue
		}

		encoded, err := json.Marshal(config.WithDefaults().SnapshotsPerPlan)
		if err != nil || string(encoded) != value {
			t.Errorf("round trip %s: got %s, %v", value, encoded, err)
		}
	}

	for _, value := range []string{`0`, `-1`, `1.5`, `"0"`, `"all"`, `true`} {
		var config Config
		if err := json.Unmarshal([]byte(value), &config.SnapshotsPerPlan); err == nil {
			t.Errorf("accepted snapshots_per_plan: %s", value)
		}
	}
}

func TestPlanSnapshots(t *testing.T) {
	for _, test := range []struct {
		name  string
		limit *SnapshotRetention
		want  int
	}{
		{"default", nil, 1},
		{"recent", &SnapshotRetention{Count: 2}, 2},
		{"full", &SnapshotRetention{Full: true}, 4},
	} {
		t.Run(test.name, func(t *testing.T) {
			config := &Config{
				Directory: t.TempDir(), Persistent: new(true), SnapshotsPerPlan: test.limit,
				QuotaBytes: 4096, LRUPercent: 80, IdleTTL: units.Duration(time.Hour),
			}
			aead := testCipher(t)
			open := func() *Cache {
				t.Helper()
				cache, err := OpenPersistent(config, aead, nil)
				if err != nil {
					t.Fatal(err)
				}

				t.Cleanup(func() { cache.Close() })
				return cache
			}
			cache := open()
			other, err := cache.Put("owner", "unrelated plan")
			if err != nil {
				t.Fatal(err)
			}

			var turns []string
			var previous string
			for index := range 4 {
				if index == 2 {
					if err := cache.Close(); err != nil {
						t.Fatal(err)
					}

					cache = open()
				}

				if index == 3 && test.want > 1 {
					if _, err := cache.Get("owner", turns[1]); err != nil {
						t.Fatal(err)
					}
				}

				if previous != "" && !cache.SetClaimed("owner", previous, true) {
					t.Fatal("latest snapshot unavailable")
				}

				id, err := cache.SaveTurn("owner", strings.Repeat("turn", index+1), "", previous, "")
				if err != nil {
					t.Fatal(err)
				}

				turns = append(turns, id)
				previous = id
			}

			if err := cache.Close(); err != nil {
				t.Fatal(err)
			}

			cache = open()
			if _, err := cache.Get("owner", other); err != nil {
				t.Fatal("unrelated plan lost")
			}

			var used int64
			for index, id := range append(turns, other) {
				info, err := os.Stat(filepath.Join(cache.dir, id))
				if index < len(turns)-test.want {
					if !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("superseded snapshot %d still on disk", index)
					}

					continue
				}

				if err != nil {
					t.Fatal(err)
				}

				used += info.Size()
			}

			if usage := cache.Usage(); usage.Documents != test.want+1 || usage.Bytes != used || len(cache.Search("owner", "turn")) != test.want {
				t.Fatalf("wrong retained snapshots: %+v", usage)
			}

			if test.want == len(turns) {
				for _, element := range cache.index {
					entry := element.Value.(*document)
					entry.plan, entry.revision = "", 0
				}

				if err := cache.Close(); err != nil {
					t.Fatal(err)
				}

				config.SnapshotsPerPlan = nil
				upgraded := open()
				if upgraded.Usage().Documents != 2 || upgraded.index[previous] == nil || upgraded.index[other] == nil {
					t.Fatal("upgrade did not retain exactly the live legacy plans")
				}
			}
		})
	}
}

func TestSnapshotCommit(t *testing.T) {
	config := &Config{Directory: t.TempDir(), Persistent: new(true), QuotaBytes: 200, LRUPercent: 80, IdleTTL: units.Duration(time.Hour)}
	config.SnapshotsPerPlan = &SnapshotRetention{Count: -1}
	if config.Validate() == nil {
		t.Fatal("accepted a negative snapshot count")
	}

	config.SnapshotsPerPlan = nil
	aead := testCipher(t)
	cache, err := OpenPersistent(config, aead, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()
	value := strings.Repeat("x", 70)
	other, err := cache.Put("other", value)
	if err != nil || !cache.BeginRecovery("original") {
		t.Fatalf("could not prepare recovery: %v", err)
	}

	first, err := cache.SaveTurn("key", value, "", "", "original")
	cache.EndRecovery("original", first)
	if err != nil || !cache.SetClaimed("key", first, true) {
		t.Fatalf("could not claim recovered snapshot: %v", err)
	}

	index := filepath.Join(cache.dir, indexName)
	backup := index + ".backup"
	if err := os.Rename(index, backup); err != nil {
		t.Fatal(err)
	}

	if err := os.Mkdir(index, 0700); err != nil {
		t.Fatal(err)
	}

	if _, err := cache.SaveTurn("key", value, "", first, ""); err == nil {
		t.Fatal("committed with an unwritable index")
	}

	if err := os.Remove(index); err != nil {
		t.Fatal(err)
	}

	if err := os.Rename(backup, index); err != nil {
		t.Fatal(err)
	}

	if _, err := cache.Get("key", first); err != nil || cache.Usage().Bytes != 200 || !cache.SetClaimed("key", first, false) || !cache.SetClaimed("key", first, true) {
		t.Fatal("failed commit lost the previous snapshot or its retry claim")
	}

	second, err := cache.SaveTurn("key", value, "", first, "")
	if err != nil || cache.Usage().Bytes != 200 || cache.index[other] == nil || cache.BeginRecovery("original") {
		t.Fatalf("replacement displaced unrelated data or lost the recovery marker: %v", err)
	}

	if _, err := cache.SaveTurn("key", value, "", first, ""); err != ErrMissing {
		t.Fatal("retired predecessor was accepted twice")
	}

	if err := cache.Close(); err != nil {
		t.Fatal(err)
	}

	restored, err := OpenPersistent(config, aead, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	if restored.BeginRecovery("original") || !restored.SetClaimed("key", second, true) {
		t.Fatal("lost the recovery marker or latest snapshot on restart")
	}
}

func TestInventory(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cache, err := New(&Config{Directory: t.TempDir(), QuotaBytes: 4096, LRUPercent: 80, IdleTTL: units.Duration(time.Hour)})
		if err != nil {
			t.Fatal(err)
		}
		defer cache.Close()

		first, err := cache.PutCheckpoint("alice", "private", "marker")
		if err != nil {
			t.Fatal(err)
		}

		time.Sleep(time.Minute)
		if _, err := cache.Put("bob", "second"); err != nil {
			t.Fatal(err)
		}

		mine := cache.Inventory("alice")
		if len(mine) != 1 || mine[0].ID != first || !mine[0].Checkpoint || time.Since(mine[0].Accessed) != time.Minute {
			t.Fatalf("unexpected scoped inventory: %+v", mine)
		}

		loads := 0
		for range 2 {
			_, err := cache.FileRanges(mine[0], func(data []byte) ([]FileRange, error) {
				loads++
				return []FileRange{}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
		}

		if data, err := cache.Inspect(mine[0]); err != nil || string(data) != `"private"` || loads != 1 {
			t.Fatalf("unexpected inspection: %d loads, %v", loads, err)
		}

		wrong := mine[0]
		wrong.Owner = "bob"
		var summary string
		if err := cache.Describe(wrong, &summary); err != ErrMissing {
			t.Fatal("described another owner's document")
		}

		if _, err := cache.Inspect(wrong); err != ErrMissing {
			t.Fatal("inspected another owner's document")
		}

		all := cache.Inventory("")
		if len(all) != 2 || all[0].Owner != "bob" || all[1] != mine[0] || all[0].Bytes+all[1].Bytes != cache.Usage().Bytes {
			t.Fatalf("inventory changed LRU order or sizes: %+v", all)
		}

		time.Sleep(time.Until(mine[0].Expires))
		if len(cache.Inventory("alice")) != 0 || len(cache.Inventory("bob")) != 1 {
			t.Fatal("listing extended idle expiration")
		}

		if _, err := cache.Inspect(mine[0]); err != ErrMissing {
			t.Fatal("stale inventory could still open expired content")
		}

		if err := cache.Describe(mine[0], &summary); err != ErrMissing {
			t.Fatal("stale inventory could still describe an expired document")
		}
	})
}

func TestPersistentRetention(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const week = 7 * 24 * time.Hour
		config := &Config{Directory: t.TempDir(), Persistent: new(true), QuotaBytes: 300, LRUPercent: 80, IdleTTL: units.Duration(week)}
		aead := testCipher(t)
		open := func(target string) *Cache {
			t.Helper()
			cache, err := OpenPersistent(config, aead, map[string]string{"planner": target})
			if err != nil {
				t.Fatal(err)
			}

			return cache
		}
		put := func(cache *Cache) string {
			t.Helper()
			id, err := cache.Put("key", strings.Repeat("x", 70))
			if err != nil {
				t.Fatal(err)
			}

			return id
		}

		cache := open("first")
		first, second := put(cache), put(cache)
		put(cache)
		if _, err := cache.Get("key", first); err != nil {
			t.Fatal(err)
		}

		if err := cache.Close(); err != nil {
			t.Fatal(err)
		}

		time.Sleep(week - time.Hour)
		cache = open("first")
		latest := put(cache)
		if cache.used != 200 || cache.index[first] == nil || cache.index[second] != nil {
			t.Fatal("lost quota or LRU state between restarts")
		}

		if err := cache.Close(); err != nil {
			t.Fatal(err)
		}

		time.Sleep(time.Hour)
		cache = open("first")
		if cache.index[first] != nil || cache.index[latest] == nil || cache.used != 100 {
			t.Fatal("downtime did not count toward idle expiry")
		}

		if err := cache.Close(); err != nil {
			t.Fatal(err)
		}

		cache = open("changed")
		defer cache.Close()
		if cache.used != 0 || len(cache.Search("key", "x")) != 0 {
			t.Fatal("incompatible model inherited saved provider state")
		}
	})
}

func TestCheckpointLookup(t *testing.T) {
	cache, err := New(&Config{Directory: t.TempDir(), QuotaBytes: 4096, IdleTTL: units.Duration(time.Minute), LRUPercent: 80, MaxMatches: 1, PreviewSize: 5, LeadPercent: new(0)})
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()
	first, err := cache.PutCheckpoint("key", "first saved report", "same")
	if err != nil {
		t.Fatal(err)
	}

	second, err := cache.PutCheckpoint("key", "other saved report", "same")
	if err != nil {
		t.Fatal(err)
	}

	if matches := cache.Search("key", "saved"); len(matches) != 1 || matches[0].Preview != "saved" || matches[0].ID != second {
		t.Fatal("ignored preview or match settings")
	}

	if _, err := cache.Checkpoint("key", "same"); err == nil || err == ErrMissing {
		t.Fatal("expected an ambiguous match")
	}

	if cache.SetClaimed("other", first, true) || !cache.SetClaimed("key", first, true) || cache.SetClaimed("key", first, true) {
		t.Fatal("claim is not owner-bound and single-use")
	}

	if id, err := cache.Checkpoint("key", "same"); err != nil || id != second {
		t.Fatal("claimed document was still eligible")
	}

	if cache.BeginRecovery(first) || cache.BeginRecovery(second) || !cache.BeginRecovery("absent") || cache.BeginRecovery("absent") {
		t.Fatal("recovery must exclude live documents and concurrent attempts")
	}

	cache.EndRecovery("absent", "")
	if !cache.BeginRecovery("absent") {
		t.Fatal("failed recovery did not release its claim")
	}

	cache.EndRecovery("absent", second)
	if cache.BeginRecovery("absent") {
		t.Fatal("successful recovery was replayed")
	}
}

func TestPlannerDocuments(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		settings := Config{Directory: t.TempDir(), QuotaBytes: 300, LRUPercent: 80, IdleTTL: units.Duration(time.Minute)}
		cache, err := New(&settings)
		if err != nil {
			t.Fatal(err)
		}

		defer cache.Close()
		const owner = "alice-laptop"
		put := func(text string) string {
			t.Helper()
			id, err := cache.Put(owner, strings.Repeat(text, 70))
			if err != nil {
				t.Fatal(err)
			}

			return id
		}

		first, second := put("A"), put("B")
		third := put("C")
		path := filepath.Join(cache.dir, first)
		sealed, err := os.ReadFile(path)
		if err != nil || bytes.Contains(sealed, []byte("AAAAAAAA")) || cache.used != 300 {
			t.Fatalf("unexpected ciphertext or quota accounting: %v", err)
		}

		if _, err := cache.Get("alice-desktop", first); !errors.Is(err, ErrMissing) || len(cache.Search("alice-desktop", "AAAA")) != 0 {
			t.Fatal("sibling API key saw a cached document")
		}

		if cache.SetClaimed("alice-desktop", first, true) || !cache.SetClaimed(owner, first, true) || cache.SetClaimed(owner, first, true) || !cache.SetClaimed(owner, first, false) {
			t.Fatal("expected an exclusive, owner-scoped claim that can be released")
		}

		if matches := cache.Search(owner, "AAAA"); len(matches) != 1 || matches[0].ID != first {
			t.Fatal("owner could not find the document")
		}

		put("D")
		if cache.index[first] == nil || cache.index[second] != nil || cache.index[third] != nil || cache.used != 200 {
			t.Fatal("did not evict to the configured LRU target")
		}

		if _, err := cache.Put(owner, strings.Repeat("Z", 301)); !errors.Is(err, ErrQuota) || cache.used != 200 {
			t.Fatal("oversized write evicted existing documents")
		}

		sealed[0] ^= 1
		if err := os.WriteFile(path, sealed, 0600); err != nil {
			t.Fatal(err)
		}

		if _, err := cache.Get(owner, first); !errors.Is(err, ErrMissing) {
			t.Fatal("accepted a modified document")
		}

		time.Sleep(time.Minute)
		synctest.Wait()
		if entries, err := os.ReadDir(cache.dir); err != nil || len(entries) != 0 {
			t.Fatal("idle expiry left documents on disk")
		}

		put("E")
		if err := cache.Close(); err != nil {
			t.Fatal(err)
		}

		if _, err := os.Stat(cache.dir); !os.IsNotExist(err) {
			t.Fatal("cache directory survived close")
		}
	})
}
